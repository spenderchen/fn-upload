package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

//go:embed web/index.html
var webFS embed.FS

//go:embed web/console.html
var consoleFS embed.FS

//go:embed web/favicon.svg web/favicon.ico web/favicon.png
var faviconFS embed.FS

const (
	defaultRecentLimit = 10
	maxRecentLimit     = 20
	// 最近记录在磁盘上最多保留 20 条，页面按用户配置数量显示
	storageRecentLimit = 20
	// 与 fpk manifest、conf/resource 声明的共享文件夹名保持一致
	shareName = "upload"

	defaultConsolePort = 8757

	// 右上角系统标识徽章：飞牛版为蓝底白字 fnOS
	brandName  = "fnOS"
	brandTheme = "fnos"

	// 当前应用版本（与 fpk manifest 保持一致）与 GitHub 更新地址
	appVersion        = "1.2.7"
	updateRepoSlug    = "spenderchen/fn-upload"
	updateReleasesURL = "https://github.com/" + updateRepoSlug + "/releases"
	updateLatestAPI   = "https://api.github.com/repos/" + updateRepoSlug + "/releases/latest"
)

// 文件名脱敏模式
const (
	nameMaskNone  = "none"  // 不脱敏
	nameMaskSmart = "smart" // 智能：按文件名长度隐藏中段
	nameMaskKeep2 = "keep2" // 保留前 2 后 2
	nameMaskKeep4 = "keep4" // 保留前 4 后 4
	nameMaskExt   = "ext"   // 仅保留扩展名
)

// IP 显示模式
const (
	ipOff   = "off"   // 不显示 IP（默认）
	ipFull  = "full"  // 完整显示
	ipEdge  = "edge"  // 隐藏中段，保留首尾（IPv4 192.*.*.138）
	ipThird = "third" // 只隐藏第三段（192.168.*.138）
)

// Config 由 scripts/postinst 写入 $SYNOPKG_PKGVAR/config.json，控制台也可热更新
type Config struct {
	UploadDir        string `json:"upload_dir"`
	Port             int    `json:"port"`
	ConsolePort      int    `json:"console_port"`
	ShowRecent       bool   `json:"show_recent"`
	ShowBrand        bool   `json:"show_brand"` // 右上角系统标识徽章
	RecentLimit      int    `json:"recent_limit"`
	NameMask         string `json:"name_mask"`
	ShowRegionTop    bool   `json:"show_region_top"`
	ShowRegionRecent bool   `json:"show_region_recent"`
	// ShowIPTop/ShowIPRecent 分别控制顶部与上传列表的 IP 显示模式；
	// ShowIP 为旧版字段，仅用于迁移到 ShowIPTop
	ShowIP       string `json:"show_ip"`
	ShowIPTop    string `json:"show_ip_top"`
	ShowIPRecent string `json:"show_ip_recent"`
}

type RecentItem struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	Time   string `json:"time"`
	Region string `json:"region"`
	IP     string `json:"ip,omitempty"` // 仅当列表 IP 显示开启时记录真实 IP
}

type App struct {
	varDir string
	geo    *Geo

	cfgMu  sync.RWMutex
	cfg    Config
	mu     sync.Mutex // 保护 recent
	recent []RecentItem

	// 上传目录状态：配置热更新、权限事后授予、上传成功都会刷新
	dirMu     sync.Mutex
	dirPath   string
	dirErr    error
	lastProbe time.Time
}

func main() {
	dataDir := flag.String("data", os.Getenv("FNUP_DATA"), "可写数据目录")
	flag.Parse()
	if *dataDir == "" {
		*dataDir = "."
	}
	if abs, err := filepath.Abs(*dataDir); err == nil {
		*dataDir = abs
	}
	_ = os.MkdirAll(*dataDir, 0o777)

	a := &App{varDir: *dataDir, geo: NewGeo()}
	a.loadConfig()
	a.loadRecent()
	a.refreshDir()

	log.Printf("环境 TRIM_APPDEST=%q TRIM_PKGVAR=%q TRIM_USERNAME=%q TRIM_DATA_SHARE_PATHS=%q",
		os.Getenv("TRIM_APPDEST"), os.Getenv("TRIM_PKGVAR"), os.Getenv("TRIM_USERNAME"), os.Getenv("TRIM_DATA_SHARE_PATHS"))
	for _, c := range shareCandidates() {
		_, err := os.Stat(c)
		log.Printf("共享目录候选 %s => %v", c, err)
	}
	if dir, err := a.dirSnapshot(); err != nil {
		log.Printf("上传目录不可用: %s (%v)", dir, err)
	} else {
		log.Printf("上传目录: %s", dir)
	}

	cfg := a.configSnapshot()
	log.Printf("快传收件箱已启动，端口 %d", cfg.Port)
	if cfg.ShowRecent {
		log.Printf("最近上传列表: 显示")
	} else {
		log.Printf("最近上传列表: 隐藏")
	}

	go a.watch()

	// 上传页与控制台使用两个端口；若被配置成同一端口则共用一个监听器
	uploadMux := a.uploadRoutes()
	if cfg.ConsolePort == cfg.Port {
		uploadMux = a.combinedRoutes()
		log.Printf("上传/控制台共用端口 %d", cfg.Port)
		if err := http.ListenAndServe(fmt.Sprintf(":%d", cfg.Port), uploadMux); err != nil {
			log.Printf("服务退出: %v", err)
			os.Exit(1)
		}
		return
	}

	consoleMux := a.consoleRoutes()
	consoleAddr := fmt.Sprintf(":%d", cfg.ConsolePort)
	log.Printf("控制台监听 %s", consoleAddr)
	go func() {
		if err := http.ListenAndServe(consoleAddr, consoleMux); err != nil {
			log.Printf("控制台服务退出: %v", err)
		}
	}()

	addr := fmt.Sprintf(":%d", cfg.Port)
	log.Printf("上传页监听 %s", addr)
	if err := http.ListenAndServe(addr, uploadMux); err != nil {
		log.Printf("服务退出: %v", err)
		os.Exit(1)
	}
}

func (a *App) uploadRoutes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", a.handleIndex)
	mux.HandleFunc("/api/info", a.handleInfo)
	mux.HandleFunc("/api/upload", a.handleUpload)
	a.registerFavicon(mux)
	return mux
}

// registerFavicon 注册站点图标（上传端口与控制台端口共用同一套内嵌资源）
func (a *App) registerFavicon(mux *http.ServeMux) {
	mux.HandleFunc("/favicon.ico", a.handleFavicon)
	mux.HandleFunc("/favicon.svg", a.handleFavicon)
	mux.HandleFunc("/favicon.png", a.handleFavicon)
}

func (a *App) handleFavicon(w http.ResponseWriter, r *http.Request) {
	name, ctype := "favicon.ico", "image/x-icon"
	switch r.URL.Path {
	case "/favicon.svg":
		name, ctype = "favicon.svg", "image/svg+xml"
	case "/favicon.png":
		name, ctype = "favicon.png", "image/png"
	}
	data, err := faviconFS.ReadFile("web/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(data)
}

// combinedRoutes 仅在上传端口与控制台端口配置为同一个时使用
func (a *App) combinedRoutes() *http.ServeMux {
	mux := a.uploadRoutes()
	a.registerConsole(mux)
	return mux
}

// consoleRoutes 是控制台独立端口上的路由（不提供上传页）
func (a *App) consoleRoutes() *http.ServeMux {
	mux := http.NewServeMux()
	a.registerConsole(mux)
	a.registerFavicon(mux)
	return mux
}

func (a *App) registerConsole(mux *http.ServeMux) {
	mux.HandleFunc("/console/", a.handleConsolePage)
	mux.HandleFunc("/console", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/console/", http.StatusMovedPermanently)
	})
	mux.HandleFunc("/console/api/config", a.handleConsoleConfig)
	mux.HandleFunc("/console/api/clear", a.handleConsoleClear)
	mux.HandleFunc("/console/api/update", a.handleConsoleUpdate)
}

func (a *App) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/index.html" {
		http.NotFound(w, r)
		return
	}
	page, err := webFS.ReadFile("web/index.html")
	if err != nil {
		http.Error(w, "page missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(page)
}

func (a *App) handleConsolePage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/console/" && r.URL.Path != "/console/index.html" {
		http.NotFound(w, r)
		return
	}
	page, err := consoleFS.ReadFile("web/console.html")
	if err != nil {
		http.Error(w, "page missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(page)
}

// ---------- 配置与最近列表 ----------

func (a *App) loadConfig() {
	c := Config{
		Port:             8756,
		ConsolePort:      defaultConsolePort,
		ShowRecent:       true,
		ShowBrand:        true,
		RecentLimit:      defaultRecentLimit,
		NameMask:         nameMaskNone,
		ShowRegionTop:    true,
		ShowRegionRecent: true,
		ShowIPTop:        ipOff,
		ShowIPRecent:     ipOff,
	}
	if raw, err := os.ReadFile(filepath.Join(a.varDir, "config.json")); err == nil {
		_ = json.Unmarshal(raw, &c)
		// 旧版只有 show_ip（顶部）；缺少 show_ip_top 时迁移，避免把旧设置重置为关闭
		var keys map[string]json.RawMessage
		if json.Unmarshal(raw, &keys) == nil {
			if _, ok := keys["show_ip_top"]; !ok {
				c.ShowIPTop = c.ShowIP
			}
		}
	}
	c.normalize()
	a.cfgMu.Lock()
	a.cfg = c
	a.cfgMu.Unlock()
}

// normalize 补齐旧版配置缺失的新字段，并约束取值范围
func (c *Config) normalize() {
	if c.Port < 1 || c.Port > 65535 {
		c.Port = 8756
	}
	if c.ConsolePort < 1 || c.ConsolePort > 65535 {
		c.ConsolePort = defaultConsolePort
	}
	if c.RecentLimit < 1 {
		c.RecentLimit = defaultRecentLimit
	}
	if c.RecentLimit > maxRecentLimit {
		c.RecentLimit = maxRecentLimit
	}
	switch c.NameMask {
	case nameMaskSmart, nameMaskKeep2, nameMaskKeep4, nameMaskExt, nameMaskNone:
	default:
		c.NameMask = nameMaskNone
	}
	validIP := func(m string) string {
		switch m {
		case ipFull, ipEdge, ipThird:
			return m
		default:
			return ipOff
		}
	}
	c.ShowIP = validIP(c.ShowIP)
	c.ShowIPTop = validIP(c.ShowIPTop)
	c.ShowIPRecent = validIP(c.ShowIPRecent)
}

// saveConfig 原子写入配置文件；调用方需保证 c 已规范化
func (a *App) saveConfig(c Config) error {
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(a.varDir, "config.json.tmp")
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(a.varDir, "config.json"))
}

func (a *App) configSnapshot() Config {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.cfg
}

// shareCandidates 返回飞牛 data-share 声明的共享目录候选路径。
// 官方环境变量 TRIM_DATA_SHARE_PATHS 最可靠；其次按安装布局与卷名探测。
func shareCandidates() []string {
	var out []string
	add := func(p string) {
		if p != "" {
			out = append(out, filepath.Clean(p))
		}
	}
	if paths := os.Getenv("TRIM_DATA_SHARE_PATHS"); paths != "" {
		// 多路径以冒号分隔，取第一个；共享名与 data-share 声明一致（upload）
		for _, p := range strings.Split(paths, ":") {
			add(p)
		}
	}
	if dest := os.Getenv("TRIM_APPDEST"); dest != "" {
		add(filepath.Join(dest, "..", "shares", shareName))
		add(filepath.Join(dest, "shares", shareName))
		// 由安装路径推断所在卷：/vol1/@appcenter/<app> -> /vol1/@appshare/upload
		if m := volRe.FindStringSubmatch(filepath.Clean(dest)); m != nil {
			add(filepath.Join("/", m[1], "@appshare", shareName))
		}
	}
	if g, err := filepath.Glob("/vol*/@appshare/" + shareName); err == nil {
		out = append(out, g...)
	}
	add("/vol1/@appshare/" + shareName)
	add("/vol2/@appshare/" + shareName)
	return out
}

var volRe = regexp.MustCompile(`^(vol\d+)/`)

// shareDir 返回第一个真实存在的共享目录（os.Stat 会跟随软链接）
func shareDir() string {
	for _, p := range shareCandidates() {
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			return p
		}
	}
	return ""
}

func (a *App) uploadDir() string {
	dir := a.configSnapshot().UploadDir
	if dir == "" {
		return a.defaultUploadDir()
	}
	if !filepath.IsAbs(dir) {
		// 相对路径属于错误配置（例如只填了 upload），按默认共享目录处理
		return a.defaultUploadDir()
	}
	return filepath.Clean(dir)
}

func (a *App) defaultUploadDir() string {
	if s := shareDir(); s != "" {
		if fi, err := os.Stat(s); err == nil && fi.IsDir() {
			return filepath.Clean(s)
		}
	}
	return filepath.Join(a.varDir, "uploads")
}

// refreshDir 强制重新探测当前上传目录（配置热更新时调用）
func (a *App) refreshDir() {
	a.recheckDir(true)
}

// recheckDir 对当前上传目录做一次真实写测试。
// force=false 时按 3 秒限流：用户事后在 DSM 授予权限后，无需改配置，
// 下一次打开页面即可自动恢复，不会一直显示启动时的旧错误。
func (a *App) recheckDir(force bool) {
	a.dirMu.Lock()
	if !force && time.Since(a.lastProbe) < 3*time.Second {
		a.dirMu.Unlock()
		return
	}
	a.lastProbe = time.Now()
	a.dirMu.Unlock()

	dir := a.uploadDir()
	var dirErr error
	if err := os.MkdirAll(dir, 0o777); err != nil {
		dirErr = err
	} else if f, err := os.CreateTemp(dir, ".fnup-probe-*"); err != nil {
		dirErr = err
	} else {
		name := f.Name()
		_ = f.Close()
		_ = os.Remove(name)
	}

	a.dirMu.Lock()
	a.dirPath = dir
	a.dirErr = dirErr
	a.dirMu.Unlock()
}

func (a *App) dirSnapshot() (string, error) {
	a.dirMu.Lock()
	defer a.dirMu.Unlock()
	return a.dirPath, a.dirErr
}

// markDir 用真实写操作的结果更新目录状态（上传成功/失败后调用）
func (a *App) markDir(dir string, err error) {
	a.dirMu.Lock()
	a.dirPath = dir
	a.dirErr = err
	a.dirMu.Unlock()
}

func (a *App) recentPath() string {
	return filepath.Join(a.varDir, "recent.json")
}

// watch 轮询配置与清空标记，让设置保存后无需依赖服务重启也能生效
func (a *App) watch() {
	cfgPath := filepath.Join(a.varDir, "config.json")
	flagPath := filepath.Join(a.varDir, "clear_recent.flag")

	last, _ := os.ReadFile(cfgPath)
	for {
		time.Sleep(2 * time.Second)

		if raw, err := os.ReadFile(cfgPath); err == nil && !bytes.Equal(raw, last) {
			last = raw
			a.loadConfig()
			a.refreshDir()
			dir, _ := a.dirSnapshot()
			log.Printf("配置已更新：上传目录=%s 最近列表=%v（端口变更需重启）", dir, a.configSnapshot().ShowRecent)
		}

		if _, err := os.Stat(flagPath); err == nil {
			a.clearRecent()
			_ = os.Remove(flagPath)
			log.Printf("已清空最近上传记录")
		} else if _, err := os.Stat(a.recentPath()); os.IsNotExist(err) {
			a.mu.Lock()
			a.recent = nil
			a.mu.Unlock()
		}
	}
}

func (a *App) loadRecent() {
	raw, err := os.ReadFile(a.recentPath())
	if err != nil {
		return
	}
	var items []RecentItem
	if json.Unmarshal(raw, &items) != nil {
		return
	}
	if len(items) > storageRecentLimit {
		items = items[:storageRecentLimit]
		a.recent = items
		a.mu.Lock()
		a.saveRecentLocked()
		a.mu.Unlock()
		return
	}
	a.recent = items
}

func (a *App) saveRecentLocked() {
	raw, err := json.MarshalIndent(a.recent, "", "  ")
	if err != nil {
		return
	}
	tmp := a.recentPath() + ".tmp"
	if os.WriteFile(tmp, raw, 0o644) == nil {
		_ = os.Rename(tmp, a.recentPath())
	}
}

func (a *App) addRecent(item RecentItem) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.recent = append([]RecentItem{item}, a.recent...)
	if len(a.recent) > storageRecentLimit {
		a.recent = a.recent[:storageRecentLimit]
	}
	a.saveRecentLocked()
}

// clearRecent 立即清空内存与磁盘上的上传记录
func (a *App) clearRecent() {
	a.mu.Lock()
	a.recent = nil
	_ = os.Remove(a.recentPath())
	a.mu.Unlock()
}

func (a *App) recentSnapshot() []RecentItem {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]RecentItem{}, a.recent...)
}

// ---------- 访客 IP ----------

func clientIP(r *http.Request) net.IP {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	// 直接访问方是内网地址（反向代理）时才采信转发头
	if ip != nil && isPrivateIP(ip) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			first := strings.TrimSpace(strings.Split(xff, ",")[0])
			if p := net.ParseIP(first); p != nil {
				return p
			}
		}
		if xr := strings.TrimSpace(r.Header.Get("X-Real-IP")); xr != "" {
			if p := net.ParseIP(xr); p != nil {
				return p
			}
		}
	}
	return ip
}

// ---------- HTTP 处理 ----------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (a *App) handleInfo(w http.ResponseWriter, r *http.Request) {
	cfg := a.configSnapshot()
	ip := clientIP(r)

	// 顶部归属地开关关闭时完全不发起在线查询
	region := ""
	if cfg.ShowRegionTop {
		region = a.geo.Region(ip)
	}
	ipText := ""
	if cfg.ShowIPTop != ipOff {
		ipText = maskIP(ip, cfg.ShowIPTop)
	}

	recent := []RecentItem{}
	if cfg.ShowRecent {
		items := a.recentSnapshot()
		if len(items) > cfg.RecentLimit {
			items = items[:cfg.RecentLimit]
		}
		for _, it := range items {
			it.Name = maskName(it.Name, cfg.NameMask)
			if !cfg.ShowRegionRecent {
				it.Region = ""
			}
			// 列表 IP 按该位置的模式脱敏；关闭或历史记录无 IP 时不返回
			if cfg.ShowIPRecent == ipOff || it.IP == "" {
				it.IP = ""
			} else {
				it.IP = maskIPText(it.IP, cfg.ShowIPRecent)
			}
			recent = append(recent, it)
		}
	}

	// 限流复检：即使启动/改配置时目录不可写，事后在 DSM 授权后也能自动恢复
	a.recheckDir(false)
	dir, dirErr := a.dirSnapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"region":       region,
		"ip":           ipText,
		"show_recent":  cfg.ShowRecent,
		"show_brand":   cfg.ShowBrand,
		"brand_name":   brandName,
		"brand_theme":  brandTheme,
		"recent":       recent,
		"dir":          dir,
		"dir_ok":       dirErr == nil,
		"console_port": cfg.ConsolePort,
		"settings": map[string]any{
			"name_mask":          cfg.NameMask,
			"recent_limit":       cfg.RecentLimit,
			"show_region_top":    cfg.ShowRegionTop,
			"show_region_recent": cfg.ShowRegionRecent,
			"show_ip_top":        cfg.ShowIPTop,
			"show_ip_recent":     cfg.ShowIPRecent,
		},
	})
}

func (a *App) handleUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "msg": "方法不支持"})
		return
	}

	cfg := a.configSnapshot()
	// 仅当列表展示归属地时才查询并记录；关闭后不向第三方接口发请求
	region := ""
	if cfg.ShowRegionRecent {
		region = a.geo.Region(clientIP(r))
	}
	dir := a.uploadDir()
	if err := os.MkdirAll(dir, 0o777); err != nil {
		a.markDir(dir, err)
		log.Printf("创建上传目录失败 %s: %v", dir, err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "msg": "上传目录不可写：" + dir + "。若选择的是个人文件夹，请到「应用设置 → 可访问文件」添加该文件夹并授予读写权限"})
		return
	}

	reader, err := r.MultipartReader()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "请求不是有效的文件上传"})
		return
	}

	saved := make([]RecentItem, 0, 4)
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "读取上传数据失败"})
			return
		}
		name := part.FileName()
		if name == "" {
			_ = part.Close()
			continue
		}
		safe := sanitizeName(name)
		full, f, err := createUnique(dir, safe)
		if err != nil {
			_ = part.Close()
			a.markDir(dir, err)
			log.Printf("创建文件失败 %s: %v", safe, err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "msg": "服务器写入失败，请检查磁盘空间与目录权限"})
			return
		}
		n, copyErr := io.Copy(f, part)
		closeErr := f.Close()
		_ = part.Close()
		if copyErr != nil || closeErr != nil {
			_ = os.Remove(full)
			log.Printf("写入文件失败 %s: %v %v", full, copyErr, closeErr)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "msg": "写入过程中断，请重试"})
			return
		}
		realName := filepath.Base(full)
		item := RecentItem{
			Name:   realName,
			Size:   n,
			Time:   time.Now().Format(time.RFC3339),
			Region: region,
		}
		// 仅当上传列表开启 IP 显示时，才把上传者 IP 落入 recent.json
		if cfg.ShowIPRecent != ipOff {
			if ip := clientIP(r); ip != nil {
				item.IP = ip.String()
			}
		}
		// 磁盘与 recent.json 始终保存真实文件名；仅在返回页面时按设置脱敏
		display := item
		display.Name = maskName(realName, cfg.NameMask)
		if !cfg.ShowRegionRecent {
			display.Region = ""
		}
		if cfg.ShowIPRecent == ipOff {
			display.IP = ""
		} else if item.IP != "" {
			display.IP = maskIPText(item.IP, cfg.ShowIPRecent)
		}
		saved = append(saved, display)
		a.addRecent(item)
		log.Printf("上传成功 region=%s file=%s size=%d ip_saved=%v", region, realName, n, item.IP != "")
	}

	if len(saved) > 0 {
		// 上传成功即证明目录当前可写，立即清除历史错误状态（无需等待限流复检）
		a.markDir(dir, nil)
	}

	if len(saved) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "没有选择文件"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "files": saved, "region": region})
}

func sanitizeName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	var b strings.Builder
	for _, r := range name {
		if r < 32 || r == 127 {
			continue
		}
		b.WriteRune(r)
	}
	name = strings.TrimSpace(b.String())
	name = strings.TrimLeft(name, ".")
	if name == "" {
		name = "未命名文件"
	}
	if len([]rune(name)) > 150 {
		ext := filepath.Ext(name)
		if len([]rune(ext)) > 20 {
			ext = ""
		}
		base := []rune(strings.TrimSuffix(name, ext))
		name = string(base[:150-len([]rune(ext))]) + ext
	}
	return name
}

// maskName 按所选模式对文件名中段打码；扩展名始终保留，磁盘上的真实文件名不变。
// 规则按主文件名（不含扩展名）的字符数计算，中文按单个字符计。
func maskName(name, mode string) string {
	if mode == nameMaskNone || mode == "" {
		return name
	}
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	rs := []rune(base)
	n := len(rs)

	switch mode {
	case nameMaskSmart:
		switch {
		case n <= 2:
			return name // 1-2 个字符不隐藏
		case n == 3:
			return string(rs[0]) + "*" + string(rs[2]) + ext
		case n == 4:
			return string(rs[0:2]) + "**" + string(rs[2:4]) + ext
		case n == 5:
			return string(rs[0]) + "***" + string(rs[4]) + ext
		default:
			return string(rs[0]) + strings.Repeat("*", n-2) + string(rs[n-1]) + ext
		}
	case nameMaskKeep2:
		switch {
		case n <= 2:
			return name
		case n == 3:
			return string(rs[0]) + "*" + string(rs[2]) + ext
		default:
			return string(rs[:2]) + strings.Repeat("*", n-4) + string(rs[n-2:]) + ext
		}
	case nameMaskKeep4:
		switch {
		case n <= 4:
			return name
		case n <= 8:
			// 长度不足以同时保留前后 4 位时，退化为只保留首尾
			return string(rs[0]) + strings.Repeat("*", n-2) + string(rs[n-1]) + ext
		default:
			return string(rs[:4]) + strings.Repeat("*", n-8) + string(rs[n-4:]) + ext
		}
	case nameMaskExt:
		if n == 0 {
			return ext
		}
		return strings.Repeat("*", n) + ext
	}
	return name
}

// maskIPText 对已落盘的 IP 字符串做脱敏；无法解析时返回空串
func maskIPText(raw, mode string) string {
	if raw == "" || mode == ipOff {
		return ""
	}
	return maskIP(net.ParseIP(strings.TrimSpace(raw)), mode)
}

// maskIP 按模式格式化访问者 IP。
// edge：保留首尾（IPv4 192.*.*.138；IPv6 首组+末组）
// third：IPv4 仅隐藏第三段（192.168.*.138）；IPv6 保留前后各两组
func maskIP(ip net.IP, mode string) string {
	if ip == nil || mode == ipOff {
		return ""
	}
	if mode == ipFull {
		return ip.String()
	}
	if v4 := ip.To4(); v4 != nil {
		p := v4
		switch mode {
		case ipEdge:
			return fmt.Sprintf("%d.*.*.%d", p[0], p[3])
		case ipThird:
			return fmt.Sprintf("%d.%d.*.%d", p[0], p[1], p[3])
		}
		return ip.String()
	}
	p16 := ip.To16()
	g := make([]string, 8)
	for i := 0; i < 8; i++ {
		g[i] = fmt.Sprintf("%x", p16[2*i:2*i+2])
	}
	switch mode {
	case ipEdge:
		return g[0] + ":*:*:*:*:*:*:" + g[7]
	case ipThird:
		return g[0] + ":" + g[1] + ":*:*:*:*:" + g[6] + ":" + g[7]
	}
	return ip.String()
}

// ---------- 控制台 API ----------

func (a *App) handleConsoleConfig(w http.ResponseWriter, r *http.Request) {
	// 控制台仅内网开放、无密码（见 README 安全说明），所有接口不缓存
	w.Header().Set("X-Content-Type-Options", "nosniff")
	switch r.Method {
	case http.MethodGet:
		cfg := a.configSnapshot()
		dir, dirErr := a.dirSnapshot()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                 true,
			"port":               cfg.Port,
			"console_port":       cfg.ConsolePort,
			"upload_dir":         cfg.UploadDir,
			"dir":                dir,
			"dir_ok":             dirErr == nil,
			"show_recent":        cfg.ShowRecent,
			"show_brand":         cfg.ShowBrand,
			"brand_name":         brandName,
			"brand_theme":        brandTheme,
			"recent_count":       len(a.recentSnapshot()),
			"recent_limit":       cfg.RecentLimit,
			"name_mask":          cfg.NameMask,
			"show_region_top":    cfg.ShowRegionTop,
			"show_region_recent": cfg.ShowRegionRecent,
			"show_ip_top":        cfg.ShowIPTop,
			"show_ip_recent":     cfg.ShowIPRecent,
			"version":            appVersion,
			"update_url":         updateReleasesURL,
		})
	case http.MethodPost:
		var in struct {
			RecentLimit      int    `json:"recent_limit"`
			NameMask         string `json:"name_mask"`
			ShowBrand        bool   `json:"show_brand"`
			ShowRegionTop    bool   `json:"show_region_top"`
			ShowRegionRecent bool   `json:"show_region_recent"`
			ShowIPTop        string `json:"show_ip_top"`
			ShowIPRecent     string `json:"show_ip_recent"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "请求格式错误"})
			return
		}
		if in.RecentLimit < 1 || in.RecentLimit > maxRecentLimit {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "最近上传数量需在 1-20 之间"})
			return
		}
		switch in.NameMask {
		case nameMaskNone, nameMaskSmart, nameMaskKeep2, nameMaskKeep4, nameMaskExt:
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "文件名脱敏方式无效"})
			return
		}
		validIPMode := func(m string) bool {
			switch m {
			case ipOff, ipFull, ipEdge, ipThird:
				return true
			}
			return false
		}
		if !validIPMode(in.ShowIPTop) || !validIPMode(in.ShowIPRecent) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "IP 显示模式无效"})
			return
		}

		cfg := a.configSnapshot()
		cfg.RecentLimit = in.RecentLimit
		cfg.NameMask = in.NameMask
		cfg.ShowBrand = in.ShowBrand
		cfg.ShowRegionTop = in.ShowRegionTop
		cfg.ShowRegionRecent = in.ShowRegionRecent
		cfg.ShowIPTop = in.ShowIPTop
		cfg.ShowIPRecent = in.ShowIPRecent
		cfg.ShowIP = in.ShowIPTop // 同步旧字段，兼容旧版升级脚本迁移
		cfg.normalize()
		if err := a.saveConfig(cfg); err != nil {
			log.Printf("控制台保存配置失败: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "msg": "配置写入失败，请检查数据目录权限"})
			return
		}
		// 关闭列表 IP 显示时，立即清除已落盘的历史 IP
		if cfg.ShowIPRecent == ipOff {
			a.mu.Lock()
			changed := false
			for i := range a.recent {
				if a.recent[i].IP != "" {
					a.recent[i].IP = ""
					changed = true
				}
			}
			if changed {
				a.saveRecentLocked()
			}
			a.mu.Unlock()
		}
		// 立即生效；watch 轮询到同一文件也会再加载一次（幂等）
		a.loadConfig()
		log.Printf("控制台已更新显示设置：brand=%v name_mask=%s recent_limit=%d region_top=%v region_recent=%v ip_top=%s ip_recent=%s",
			cfg.ShowBrand, cfg.NameMask, cfg.RecentLimit, cfg.ShowRegionTop, cfg.ShowRegionRecent, cfg.ShowIPTop, cfg.ShowIPRecent)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "msg": "已保存并立即生效"})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "msg": "方法不支持"})
	}
}

func (a *App) handleConsoleClear(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "msg": "方法不支持"})
		return
	}
	a.clearRecent()
	_ = os.Remove(filepath.Join(a.varDir, "clear_recent.flag"))
	log.Printf("控制台清空了最近上传记录")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "msg": "上传信息已清空（已上传文件不会被删除）"})
}

// ---------- 版本更新检查（GitHub Releases） ----------

const updateCheckTTL = 10 * time.Minute

var (
	updateCacheMu   sync.Mutex
	updateCacheAt   time.Time
	updateCacheData map[string]any
)

// normalizeVersion 去掉 v 前缀与构建号/预发布后缀，返回 major.minor.patch。
// 例如 "v1.2.7-0001" -> [1,2,7]，"1.2" -> [1,2,0]
func normalizeVersion(v string) [3]int {
	v = strings.TrimSpace(strings.TrimPrefix(v, "v"))
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	var out [3]int
	for i, part := range strings.Split(v, ".") {
		if i >= 3 {
			break
		}
		n := 0
		for _, ch := range part {
			if ch < '0' || ch > '9' {
				break
			}
			n = n*10 + int(ch-'0')
		}
		out[i] = n
	}
	return out
}

// compareVersion 返回 -1（a 旧）、0（相同）、1（a 新）
func compareVersion(a, b string) int {
	va, vb := normalizeVersion(a), normalizeVersion(b)
	for i := 0; i < 3; i++ {
		if va[i] > vb[i] {
			return 1
		}
		if va[i] < vb[i] {
			return -1
		}
	}
	return 0
}

// handleConsoleUpdate 代理查询 GitHub 最新 Release。
// 应用内无法自动安装（需在系统应用中心手动升级），检查结果仅用于提示与跳转。
func (a *App) handleConsoleUpdate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "msg": "方法不支持"})
		return
	}

	now := time.Now()
	updateCacheMu.Lock()
	if updateCacheData != nil && now.Sub(updateCacheAt) < updateCheckTTL {
		data := updateCacheData
		updateCacheMu.Unlock()
		writeJSON(w, http.StatusOK, data)
		return
	}
	updateCacheMu.Unlock()

	fail := func(msg string) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":          false,
			"current":     appVersion,
			"latest":      "",
			"has_update":  false,
			"url":         updateReleasesURL,
			"release_url": updateReleasesURL,
			"msg":         msg,
		})
	}

	client := &http.Client{Timeout: 6 * time.Second}
	req, err := http.NewRequest(http.MethodGet, updateLatestAPI, nil)
	if err != nil {
		fail("检查请求创建失败，请直接访问 GitHub Releases")
		return
	}
	req.Header.Set("User-Agent", "cn-upload-inbox/"+appVersion)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := client.Do(req)
	if err != nil {
		log.Printf("检查更新失败: %v", err)
		fail("无法连接 GitHub 检查更新，请直接访问 GitHub Releases")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fail(fmt.Sprintf("GitHub 接口返回异常（%d），请直接访问 GitHub Releases", resp.StatusCode))
		return
	}

	var rel struct {
		TagName string `json:"tag_name"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil || rel.TagName == "" {
		fail("更新信息解析失败，请直接访问 GitHub Releases")
		return
	}

	latest := strings.TrimPrefix(strings.TrimSpace(rel.TagName), "v")
	hasUpdate := compareVersion(appVersion, latest) < 0
	result := map[string]any{
		"ok":          true,
		"current":     appVersion,
		"latest":      latest,
		"has_update":  hasUpdate,
		"url":         updateReleasesURL,
		"release_url": updateReleasesURL,
		"msg":         "当前已是最新版本",
	}
	if rel.HTMLURL != "" {
		result["release_url"] = rel.HTMLURL
	}
	if hasUpdate {
		result["msg"] = "发现新版本 " + latest
	}

	// 仅缓存成功结果，失败不缓存，便于网络恢复后重试
	updateCacheMu.Lock()
	updateCacheData = result
	updateCacheAt = now
	updateCacheMu.Unlock()
	writeJSON(w, http.StatusOK, result)
}

func createUnique(dir, name string) (string, *os.File, error) {
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 0; i < 5000; i++ {
		candidate := name
		if i > 0 {
			candidate = fmt.Sprintf("%s (%d)%s", base, i, ext)
		}
		full := filepath.Join(dir, candidate)
		f, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
		if err == nil {
			return full, f, nil
		}
		if !os.IsExist(err) {
			return "", nil, err
		}
	}
	return "", nil, fmt.Errorf("重名文件过多")
}
