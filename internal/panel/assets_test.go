package panel

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"traework2api/internal/pool"
)

// TestThemePreheat：首帧主题靠 theme.js 在 <style> 之前同步改 data-theme。
// 少了它或挪到 <style> 之后，浅色用户刷新会先闪一帧深色。
func TestThemePreheat(t *testing.T) {
	html := string(indexHTMLRaw)
	i := strings.Index(html, `src="theme.js"`)
	if i < 0 {
		t.Fatal("index.html 没有引用 theme.js")
	}
	if s := strings.Index(html, "<style>"); s < 0 || i > s {
		t.Error("theme.js 必须在 <style> 之前同步加载")
	}
	if strings.Contains(html, "<script>") {
		t.Error("页面不能有内联脚本：CSP script-src 'self' 会拦掉，主题就永远停在深色")
	}
	if a := strings.Index(html, `src="app.js"`); a < 0 || a > strings.Index(html, "</body>") {
		t.Error("app.js 应放在 </body> 之前，别让它阻塞首帧")
	}
	// 键名与判定规则必须与 app.js 同源，否则预热一套、app.js 再翻一套 = 二次闪烁。
	app, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`LS_THEME\s*=\s*'([^']+)'`).FindSubmatch(app)
	if m == nil {
		t.Fatal("app.js 里找不到 LS_THEME")
	}
	if !strings.Contains(string(themeJS), "'"+string(m[1])+"'") {
		t.Errorf("theme.js 读的 localStorage 键与 app.js 的 LS_THEME(%q) 不一致", m[1])
	}
}

// TestAssetURLCarriesFingerprint：脚本 URL 带内容指纹，缓存回放旧 app.js 时 URL 必然不同。
func TestAssetURLCarriesFingerprint(t *testing.T) {
	html := string(indexHTML)
	for _, want := range []string{"src=\"app.js?v=" + fingerprint(appJS) + "\"", "src=\"theme.js?v=" + fingerprint(themeJS) + "\""} {
		if !strings.Contains(html, want) {
			t.Errorf("注入后的页面缺少 %s", want)
		}
	}
}

// TestStatsStripSingleRow：KPI 条靠 auto-fit 排成一行，写死列数会让多出来的格
// （国际额度的美元格）单独掉到第二行，破坏与基准一致的「单行等分 + 细分割线」。
func TestStatsStripSingleRow(t *testing.T) {
	html := string(indexHTMLRaw)
	i := strings.Index(html, ".stats {")
	if i < 0 {
		t.Fatal("index.html 里找不到 .stats 规则")
	}
	rule := html[i : i+strings.Index(html[i:], "}")]
	if !strings.Contains(rule, "auto-fit") {
		t.Errorf(".stats 应使用 auto-fit 自适应列数，实际规则：%s", rule)
	}
}

// TestScriptCachePolicy：脚本 URL 带内容指纹时按「永不失效」下发（强缓存），
// 不带或指纹过期退回 no-cache + ETag（每次重验证，命中即 304），页面保持 no-store。
// 三档各写一条断言，是因为这里任何一档配错都会变成「新 HTML 配旧 JS」。
func TestScriptCachePolicy(t *testing.T) {
	p := New(Config{Pool: pool.New(""), Version: "test"})
	fp := fingerprint(appJS)

	do := func(path string, hdr map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.RemoteAddr = "127.0.0.1:53124"
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, r)
		return rec
	}

	fresh := do("/panel/app.js?v="+fp, nil)
	if fresh.Code != http.StatusOK {
		t.Fatalf("带指纹的脚本 code=%d", fresh.Code)
	}
	if got := fresh.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Errorf("带当前指纹应强缓存，实得 Cache-Control=%q", got)
	}
	if got := fresh.Header().Get("ETag"); got != `"`+fp+`"` {
		t.Errorf("ETag=%q，期望内容指纹 %q", got, fp)
	}
	if fresh.Body.String() != string(appJS) {
		t.Error("脚本正文与嵌入内容不一致")
	}

	for _, path := range []string{"/panel/app.js", "/panel/app.js?v=0000000000000000"} {
		rec := do(path, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s code=%d", path, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
			t.Errorf("%s 应退回 no-cache（指纹缺失/过期都会让旧页面拿到新代码），实得 %q", path, got)
		}
	}

	// 条件请求：正文不重传，只回 304。弱校验写法与多值写法都要认。
	for _, inm := range []string{`"` + fp + `"`, `W/"` + fp + `"`, `"other", "` + fp + `"`} {
		rec := do("/panel/app.js?v="+fp, map[string]string{"If-None-Match": inm})
		if rec.Code != http.StatusNotModified {
			t.Errorf("If-None-Match=%q 应得 304，实得 %d", inm, rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("304 不该带正文，实得 %d 字节", rec.Body.Len())
		}
	}
	if rec := do("/panel/app.js?v="+fp, map[string]string{"If-None-Match": `"stale"`}); rec.Code != http.StatusOK {
		t.Errorf("指纹不符的 If-None-Match 应得 200，实得 %d", rec.Code)
	}

	// gzip 变体：预压一次，按 Accept-Encoding 选；ETag 带 -gzip 后缀区分表示。
	gzRec := do("/panel/app.js?v="+fp, map[string]string{"Accept-Encoding": "gzip, deflate, br"})
	if got := gzRec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Accept-Encoding 含 gzip 时应下发压缩体，实得 Content-Encoding=%q", got)
	}
	if got := gzRec.Header().Get("ETag"); got != "\""+fp+"-gzip\"" {
		t.Errorf("gzip 变体 ETag=%q，期望 %q", got, fp+"-gzip")
	}
	if got := gzRec.Header().Get("Vary"); !strings.Contains(got, "Accept-Encoding") {
		t.Errorf("Vary 应包含 Accept-Encoding，实得 %q", got)
	}
	zr, err := gzip.NewReader(bytes.NewReader(gzRec.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip 变体解压失败：%v", err)
	}
	plain, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gzip 变体读取失败：%v", err)
	}
	if string(plain) != string(appJS) {
		t.Error("解压后的脚本与嵌入内容不一致")
	}
	if gzRec.Body.Len() >= len(appJS) {
		t.Errorf("压缩后 %d 字节，不小于原始 %d 字节", gzRec.Body.Len(), len(appJS))
	}
	if rec := do("/panel/app.js?v="+fp, map[string]string{"Accept-Encoding": "gzip", "If-None-Match": "\"" + fp + "-gzip\""}); rec.Code != http.StatusNotModified {
		t.Errorf("gzip 变体的条件请求应得 304，实得 %d", rec.Code)
	}
	if rec := do("/panel/app.js?v="+fp, map[string]string{"Accept-Encoding": "gzip;q=0"}); rec.Header().Get("Content-Encoding") != "" {
		t.Errorf("q=0 是「明确不要 gzip」，实得 Content-Encoding=%q", rec.Header().Get("Content-Encoding"))
	}

	// theme.js 走同一出口，别只测 app.js。
	if rec := do("/panel/theme.js?v="+fingerprint(themeJS), nil); rec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Errorf("theme.js 也要强缓存，实得 %q", rec.Header().Get("Cache-Control"))
	}

	// 页面自己必须每次重新取：新的指纹 URL 是它带的。
	if rec := do("/panel/", nil); rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("/panel/ 页面应保持 no-store，实得 %q", rec.Header().Get("Cache-Control"))
	}
}
