// 面板静态资源与安全响应头。go:embed 打进二进制，无外部构建。
package panel

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
)

//go:embed index.html
var indexHTMLRaw []byte

//go:embed theme.js
var themeJS []byte

//go:embed app.js
var appJS []byte

// fingerprint 内容指纹（sha256 前 8 字节）。脚本 URL 因此绑到内容上：反代/扩展/离线缓存
// 回放旧 app.js 时，新页面要的 URL 必然不同，不会出现「新 HTML 配旧 JS」的半截页面。
func fingerprint(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// indexHTML 运行时把无查询串的 script src 换成带指纹的 URL（源码里保持可读、diff 干净）。
var indexHTML = func() []byte {
	s := strings.ReplaceAll(string(indexHTMLRaw), "src=\"theme.js\"", "src=\"theme.js?v="+fingerprint(themeJS)+"\"")
	s = strings.ReplaceAll(s, "src=\"app.js\"", "src=\"app.js?v="+fingerprint(appJS)+"\"")
	return []byte(s)
}()

// asset 一份可下发的静态字节：原始体 + gzip 体 + 内容指纹。
//
// 压缩只在包初始化时算一次。面板脚本 ~150KB、页面 ~100KB，未压缩下发是首屏最大的一笔
// 等待（弱网/反代尤其明显）；而同一份字节每请求压一遍又是纯烧 CPU，所以两者都要：
// 预压一次，按 Accept-Encoding 选变体。
type asset struct {
	body []byte
	gz   []byte // nil = 压缩失败，退回原始体
	fp   string
}

func newAsset(b []byte) *asset {
	a := &asset{body: b, fp: fingerprint(b)}
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return a
	}
	if _, err = zw.Write(b); err != nil {
		return a
	}
	if err = zw.Close(); err != nil {
		return a
	}
	a.gz = buf.Bytes()
	return a
}

var (
	indexAsset = newAsset(indexHTML)
	appAsset   = newAsset(appJS)
	themeAsset = newAsset(themeJS)
)

// 脚本只允许同源，样式允许内联（色条宽度），禁止被嵌套。
const csp = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"connect-src 'self'; img-src 'self' data:; form-action 'none'; " +
	"frame-ancestors 'none'; base-uri 'none'"

func setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy", csp)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
}

// assetCacheControl 脚本的缓存策略。URL 里的 v 就是内容指纹：同一个 v 永远是同一份字节，
// 所以带当前指纹的 URL 可以按「永不失效」下发（强缓存）；不带 v（有人直接开 /panel/app.js）
// 或 v 已过期（旧页面、旧 CDN 回源）时退回 no-cache：每次使用都拿 ETag 问一次服务端，
// 命中的是 304 空响应 —— 既不会用上旧代码，也不用重传正文。
// 页面本身（/panel/）保持 no-store：指纹 URL 是它算出来的，它必须每次都是新的。
func assetCacheControl(r *http.Request, fp string) string {
	if r.URL.Query().Get("v") == fp {
		return "public, max-age=31536000, immutable"
	}
	return "no-cache"
}

// etagMatches 判断 If-None-Match 是否命中当前指纹。允许 W/ 弱前缀、逗号分隔的多值、
// 以及 * —— 各家代理给的条件写法不统一，漏一种就白白重传一次整份脚本。
func etagMatches(r *http.Request, fp string) bool {
	inm := r.Header.Get("If-None-Match")
	if inm == "" {
		return false
	}
	tag := "\"" + fp + "\""
	for _, part := range strings.Split(inm, ",") {
		part = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(part), "W/"))
		if part == "*" || part == tag {
			return true
		}
	}
	return false
}

// acceptsGzip 客户端是否接受 gzip。只认明确列出的 gzip；q=0 视为「明确不要」——
// 一些采集器会发 Accept-Encoding: gzip;q=0 表示只要原始体。
func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		fields := strings.Split(part, ";")
		if !strings.EqualFold(strings.TrimSpace(fields[0]), "gzip") {
			continue
		}
		for _, p := range fields[1:] {
			k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
				continue
			}
			if q, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && q <= 0 {
				return false
			}
		}
		return true
	}
	return false
}

// writeAsset 静态资源的唯一出口：安全头 → 缓存策略 → 选表示（原始/gzip）→ ETag → 304。
//
// ETag 按表示分开（gzip 变体带 -gzip 后缀）：缓存按 URL 存，两种表示共用一个 ETag 会让
// 「拿 gzip 的 ETag 换到未压缩体」这类刷新组合校验不通过，白掉一次完整重传。
// Vary: Accept-Encoding 让中间缓存按编码分键。
func writeAsset(w http.ResponseWriter, r *http.Request, a *asset, contentType string, noStore bool) {
	setSecurityHeaders(w)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Vary", "Accept-Encoding")
	fp := a.fp
	body := a.body
	if len(a.gz) > 0 && acceptsGzip(r) {
		fp += "-gzip"
		body = a.gz
		w.Header().Set("Content-Encoding", "gzip")
	}
	if noStore {
		w.Header().Set("Cache-Control", "no-store")
	} else {
		w.Header().Set("Cache-Control", assetCacheControl(r, a.fp))
	}
	w.Header().Set("ETag", "\""+fp+"\"")
	// no-store 的页面不该发生条件请求；真收到也照常给正文，别让 304 变成「页面可缓存」的信号。
	if !noStore && etagMatches(r, fp) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (p *Panel) index(w http.ResponseWriter, r *http.Request) {
	writeAsset(w, r, indexAsset, "text/html; charset=utf-8", true)
}

func (p *Panel) appScript(w http.ResponseWriter, r *http.Request) {
	writeAsset(w, r, appAsset, "text/javascript; charset=utf-8", false)
}

func (p *Panel) themeScript(w http.ResponseWriter, r *http.Request) {
	writeAsset(w, r, themeAsset, "text/javascript; charset=utf-8", false)
}
