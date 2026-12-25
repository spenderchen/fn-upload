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

const maxRecent = 10

// Config 由 cmd/config_callback 写入 $TRIM_PKGVAR/config.json
type Config struct {
	UploadDir  string `json:"upload_dir"`
	Port       int    `json:"port"`
	ShowRecent bool   `json:"show_recent"`
}

type RecentItem struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	Time   string `json:"time"`
	Region string `json:"region"`
}

type App struct {
	varDir  string
	geo     *Geo
	dirPath string
	dirErr  error

	mu     sync.Mutex
	cfg    Config
	recent []RecentItem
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
	if a.dirErr != nil {
		log.Printf("上传目录不可用: %s (%v)", a.dirPath, a.dirErr)
	} else {
		log.Printf("上传目录: %s", a.dirPath)
	}

	log.Printf("快传收件箱已启动，端口 %d", a.cfg.Port)
	if a.cfg.ShowRecent {
		log.Printf("最近上传列表: 显示")
	} else {
		log.Printf("最近上传列表: 隐藏")
	}

	go a.watch()

	addr := fmt.Sprintf(":%d", a.cfg.Port)
	log.Printf("监听 %s", addr)
	if err := http.ListenAndServe(addr, a.routes()); err != nil {
		log.Printf("服务退出: %v", err)
		os.Exit(1)
	}
}

func (a *App) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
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
	})
	mux.HandleFunc("/api/info", a.handleInfo)
	mux.HandleFunc("/api/upload", a.handleUpload)
	mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

// ---------- 配置与最近列表 ----------

func (a *App) loadConfig() {
	c := Config{Port: 8756, ShowRecent: true}
	if raw, err := os.ReadFile(filepath.Join(a.varDir, "config.json")); err == nil {
		_ = json.Unmarshal(raw, &c)
	}
	if c.Port < 1 || c.Port > 65535 {
		c.Port = 8756
	}
	a.cfg = c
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
		add(filepath.Join(dest, "..", "shares", "upload"))
		add(filepath.Join(dest, "shares", "upload"))
		// 由安装路径推断所在卷：/vol1/@appcenter/<app> -> /vol1/@appshare/upload
		if m := volRe.FindStringSubmatch(filepath.Clean(dest)); m != nil {
			add(filepath.Join("/", m[1], "@appshare", "upload"))
		}
	}
	if g, err := filepath.Glob("/vol*/@appshare/upload"); err == nil {
		out = append(out, g...)
	}
	add("/vol1/@appshare/upload")
	add("/vol2/@appshare/upload")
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
	dir := a.cfg.UploadDir
	if dir == "" {
		return a.defaultUploadDir()
	}
	if !filepath.IsAbs(dir) {
		// 旧的错误配置（相对路径）会被误写到应用数据目录，这里按默认处理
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

// refreshDir 记录当前上传目录，并做一次真实写测试，便于在页面上暴露权限问题
func (a *App) refreshDir() {
	dir := a.uploadDir()
	a.dirPath = dir
	a.dirErr = nil
	if err := os.MkdirAll(dir, 0o777); err != nil {
		a.dirErr = err
		return
	}
	f, err := os.CreateTemp(dir, ".fnup-probe-*")
	if err != nil {
		a.dirErr = err
		return
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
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
			log.Printf("配置已更新：上传目录=%s 最近列表=%v（端口变更需重启）", a.dirPath, a.cfg.ShowRecent)
		}

		if _, err := os.Stat(flagPath); err == nil {
			a.mu.Lock()
			a.recent = nil
			_ = os.Remove(a.recentPath())
			a.mu.Unlock()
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
	if len(items) > maxRecent {
		items = items[:maxRecent]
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
	if len(a.recent) > maxRecent {
		a.recent = a.recent[:maxRecent]
	}
	a.saveRecentLocked()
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
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (a *App) handleInfo(w http.ResponseWriter, r *http.Request) {
	recent := []RecentItem{}
	if a.cfg.ShowRecent {
		recent = a.recentSnapshot()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"region":      a.geo.Region(clientIP(r)),
		"show_recent": a.cfg.ShowRecent,
		"recent":      recent,
		"dir":         a.dirPath,
		"dir_ok":      a.dirErr == nil,
	})
}

func (a *App) handleUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "msg": "方法不支持"})
		return
	}

	region := a.geo.Region(clientIP(r))
	dir := a.uploadDir()
	if err := os.MkdirAll(dir, 0o777); err != nil {
		a.dirErr = err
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
		item := RecentItem{
			Name:   filepath.Base(full),
			Size:   n,
			Time:   time.Now().Format(time.RFC3339),
			Region: region,
		}
		saved = append(saved, item)
		a.addRecent(item)
		log.Printf("上传成功 ip=%s region=%s file=%s size=%d", clientIP(r), region, item.Name, n)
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
