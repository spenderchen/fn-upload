package main

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// 在线 IP 归属地查询（vore.top 为主，百度 opendata 为备），带内存缓存。
// 只取归属地文本用于展示，不保存访客 IP。

const geoCacheTTL = 12 * time.Hour
const geoCacheMax = 5000

var geoClient = &http.Client{Timeout: 3 * time.Second}

type geoEntry struct {
	region string
	exp    time.Time
}

type Geo struct {
	mu sync.Mutex
	m  map[string]geoEntry
}

func NewGeo() *Geo {
	return &Geo{m: make(map[string]geoEntry)}
}

// Region 返回展示用的归属地文本，例如「广东 深圳」「局域网」「未知地区」
func (g *Geo) Region(ip net.IP) string {
	if ip == nil {
		return "未知地区"
	}
	if isPrivateIP(ip) {
		return "局域网"
	}
	key := ip.String()
	g.mu.Lock()
	if e, ok := g.m[key]; ok && time.Now().Before(e.exp) {
		g.mu.Unlock()
		return e.region
	}
	g.mu.Unlock()

	region := lookupVore(ip)
	if region == "" && ip.To4() != nil {
		region = lookupBaidu(ip)
	}
	if region == "" {
		region = "未知地区"
	}

	g.mu.Lock()
	if len(g.m) >= geoCacheMax {
		g.m = make(map[string]geoEntry, geoCacheMax)
	}
	g.m[key] = geoEntry{region: region, exp: time.Now().Add(geoCacheTTL)}
	g.mu.Unlock()
	return region
}

func httpGetJSON(rawURL string, out any) bool {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (fn-upload)")
	req.Header.Set("Accept", "application/json")
	resp, err := geoClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return false
	}
	return json.Unmarshal(body, out) == nil
}

// vore.top：支持 IPv4 / IPv6
func lookupVore(ip net.IP) string {
	var r struct {
		Code   int `json:"code"`
		IPdata struct {
			Info1 string `json:"info1"`
			Info2 string `json:"info2"`
		} `json:"ipdata"`
		Adcode struct {
			P string `json:"p"`
			C string `json:"c"`
		} `json:"adcode"`
		Detail *struct {
			Country string `json:"country"`
		} `json:"detail"`
	}
	if !httpGetJSON("https://api.vore.top/api/IPdata?ip="+url.QueryEscape(ip.String()), &r) {
		return ""
	}
	if r.Code != 200 {
		return ""
	}
	country := ""
	if r.Detail != nil {
		country = strings.TrimSpace(r.Detail.Country)
	}
	if country != "" && country != "中国" {
		return country
	}
	prov := strings.TrimSpace(r.Adcode.P)
	city := strings.TrimSpace(r.Adcode.C)
	if prov == "" {
		prov = trimAdminSuffix(r.IPdata.Info1)
	}
	if city == "" {
		city = trimAdminSuffix(r.IPdata.Info2)
	}
	switch {
	case prov == "":
		return ""
	case city == "" || city == prov:
		return prov
	default:
		return prov + " " + city
	}
}

// 百度 opendata：仅 IPv4，location 形如「江苏省南京市 电信」
func lookupBaidu(ip net.IP) string {
	var r struct {
		Data []struct {
			Location string `json:"location"`
		} `json:"data"`
	}
	u := "https://opendata.baidu.com/api.php?query=" + url.QueryEscape(ip.String()) +
		"&co=&resource_id=6006&oe=utf8&format=json"
	if !httpGetJSON(u, &r) || len(r.Data) == 0 {
		return ""
	}
	loc := strings.TrimSpace(r.Data[0].Location)
	if loc == "" {
		return ""
	}
	if i := strings.IndexAny(loc, " \t"); i > 0 {
		loc = loc[:i] // 去掉运营商
	}
	prov, rest := "", loc
	if i := strings.Index(rest, "省"); i >= 0 {
		prov = rest[:i]
		rest = rest[i+len("省"):]
	}
	city := ""
	if i := strings.Index(rest, "市"); i > 0 {
		city = rest[:i]
	} else {
		city = rest
	}
	city = trimAdminSuffix(city)
	switch {
	case prov == "":
		return city
	case city == "" || city == prov:
		return prov
	default:
		return prov + " " + city
	}
}

func trimAdminSuffix(s string) string {
	s = strings.TrimSpace(s)
	for _, suffix := range []string{"特别行政区", "自治区", "省", "市", "地区"} {
		if strings.HasSuffix(s, suffix) && len(s) > len(suffix) {
			return strings.TrimSuffix(s, suffix)
		}
	}
	return s
}

func isPrivateIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		switch {
		case ip4[0] == 0, ip4[0] == 10, ip4[0] == 127:
			return true
		case ip4[0] == 169 && ip4[1] == 254:
			return true
		case ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31:
			return true
		case ip4[0] == 192 && ip4[1] == 168:
			return true
		case ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127:
			return true
		case ip4[0] >= 224:
			return true
		}
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
}
