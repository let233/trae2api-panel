package panel

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
)

// 三条实测备份的最小样本（字段名/取值形状与真文件一致，token 换成假值）。
//  1. 18-TR-*.txt：纯 JWT + ISO8601 到期
//  2. pool.json：毫秒时间戳 + screenName/region
//  3. trae-accounts-*.json：cloudIdeJwt 带 "Cloud-IDE-JWT " 前缀 + jwtExp 秒
const (
	tokA    = "eyJhbGciOiJIUzI1NiJ9.aaa.bbb"
	tokB    = "eyJhbGciOiJIUzI1NiJ9.ccc.ddd"
	simpleF = `{"accounts":[{"name":"15616793109","token":"` + tokA + `","refreshToken":"rt-simple","enabled":true,"userId":"4184056202816937","phone":"15616793109","tokenExpiresAt":"2026-12-10T12:31:18.000Z","refreshExpiresAt":"2027-05-25T12:31:18.000Z"}]}`
	poolF   = `{"version":"1.4.2","savedAt":"19:34:33","accounts":[{"token":"` + tokB + `","refreshToken":"rt-pool","userId":"u-pool","screenName":"号二","clientId":"ono9krqynydwx5","expiredAt":1796892486000,"credits":2373.65,"region":"cn","deviceId":"dev-x","_meta":{"note":"从文件导入"}},{"screenName":"没票的号","userId":"u-empty"}]}`
	traeF   = `{"accountCount":2,"appVersion":"3.9.5","exportedAt":"2026-12-01T00:14:12+08:00","groups":[],"accounts":[{"name":"11.28-52","cloudIdeJwt":"Cloud-IDE-JWT ` + tokA + `","refreshToken":"rt-trae","hasRefreshToken":true,"jwtExp":1796054400,"jwtExpHours":77,"userId":"u-trae","balance":100,"region":"intl"}]}`
)

// TestParseCredentialFormats 三种备份都要能认出「token / refreshToken / uid / 到期 / 地区」，
// 且 trae 那种带前缀的 accessToken 必须剥掉前缀（否则换票、取用户信息全 401）。
func TestParseCredentialFormats(t *testing.T) {
	wantExp, err := time.Parse(time.RFC3339, "2026-12-10T12:31:18Z")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name       string
		body       string
		access     string
		refresh    string
		uid        string
		expires    int64
		realm      string
		displayNam string
	}{
		{"simple", simpleF, tokA, "rt-simple", "4184056202816937", wantExp.Unix(), auth.RealmCN, "15616793109"},
		{"pool", poolF, tokB, "rt-pool", "u-pool", 1796892486, auth.RealmCN, "号二"},
		{"trae", traeF, tokA, "rt-trae", "u-trae", 1796054400, auth.RealmIntl, "11.28-52"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			entries, skipped, err := parseCredentialFile(c.name+".json", []byte(c.body))
			if err != nil {
				t.Fatalf("解析失败: %v", err)
			}
			// pool 样本里第二条没有 token/refreshToken，必须被记成 skipped 而不是空凭证进池。
			if len(entries) != 1 {
				t.Fatalf("条目数=%d 期望 1（skipped=%v）", len(entries), skipped)
			}
			e := entries[0]
			if e.Access != c.access {
				t.Errorf("access=%q 期望 %q", e.Access, c.access)
			}
			if e.Refresh != c.refresh {
				t.Errorf("refresh=%q 期望 %q", e.Refresh, c.refresh)
			}
			if e.UID != c.uid {
				t.Errorf("uid=%q 期望 %q", e.UID, c.uid)
			}
			if e.Expires != c.expires {
				t.Errorf("expires=%d 期望 %d", e.Expires, c.expires)
			}
			if (e.Realm == auth.RealmIntl) != (c.realm == auth.RealmIntl) {
				t.Errorf("realm=%q 期望 %q", e.Realm, c.realm)
			}
			if e.Name != c.displayNam {
				t.Errorf("name=%q 期望 %q", e.Name, c.displayNam)
			}
		})
	}
	// pool 样本那条空凭证必须出现在 skipped 里，运维才知道「文件里有几条被丢了」。
	if _, skipped, _ := parseCredentialFile("pool.json", []byte(poolF)); len(skipped) != 1 {
		t.Errorf("skipped=%v 期望 1 条", skipped)
	}
}

// TestParseCredentialFileBareArray 裸数组/单对象/本仓嵌套形也要认（用户手搓的备份）。
func TestParseCredentialFileBareArray(t *testing.T) {
	// 第一条只有 refreshToken：加号不再换票（参考项目 add_account 要求 token），这种条目现在
	// 必须被判成 skipped 并说明原因，而不是带着一枚换不出票的 RT 进池。
	arr := `[{"refreshToken":"rt-only","userId":"a"},{"token":"` + tokA + `","refreshToken":"rt-2"}]`
	entries, skipped, err := parseCredentialFile("arr.json", []byte(arr))
	if err != nil || len(entries) != 1 {
		t.Fatalf("裸数组 entries=%d err=%v skipped=%v", len(entries), err, skipped)
	}
	if len(skipped) != 1 || !strings.Contains(skipped[0], "Token") {
		t.Fatalf("只有 refreshToken 的条目应跳过并提 Token：%v", skipped)
	}
	single := `{"auth":{"accessToken":"` + tokA + `","refreshToken":"rt-n","expiresAt":1796054400},"account":{"uid":"u-n","nickname":"嵌套号"}}`
	entries, _, err = parseCredentialFile("own.json", []byte(single))
	if err != nil || len(entries) != 1 {
		t.Fatalf("嵌套形 entries=%d err=%v", len(entries), err)
	}
	if entries[0].UID != "u-n" || entries[0].Refresh != "rt-n" || entries[0].Name != "嵌套号" {
		t.Fatalf("嵌套形字段没取全: %+v", entries[0])
	}
	if _, _, err := parseCredentialFile("bad.json", []byte("not json")); err == nil {
		t.Fatal("非 JSON 应该报错")
	}
}

// TestParseCredFilesDedupesAcrossFiles 两个文件里同一个 refreshToken 只导一次（上游限流下
// 重复换票既浪费又容易触发风控）。
func TestParseCredFilesDedupesAcrossFiles(t *testing.T) {
	files := []credFile{
		{Name: "a.json", Text: simpleF},
		{Name: "b.json", Text: simpleF},
	}
	entries, skipped, errs := parseCredFiles(files)
	if len(entries) != 1 {
		t.Fatalf("去重后 entries=%d 期望 1", len(entries))
	}
	if len(skipped) != 1 || len(errs) != 0 {
		t.Fatalf("skipped=%v errs=%v", skipped, errs)
	}
}

// TestCredentialExportReimportable 导出的文件必须能被自己（以及上游客户端）再导进来：
// 三种格式都跑一遍「导出 → 解析」，token/refresh/uid 必须原样回来。
func TestCredentialExportReimportable(t *testing.T) {
	dir := t.TempDir()
	a := &auth.Auth{UID: "u1", Nickname: "号一", Domain: "trae.cn", ApiHost: "https://api.trae.com.cn",
		AccessToken: tokA, RefreshToken: "rt-1", ExpiresAt: 1796054400}
	b := &auth.Auth{UID: "u2", Nickname: "号二", Domain: "trae.ai", ApiHost: "https://api-sg-central.trae.ai",
		AccessToken: tokB, RefreshToken: "rt-2", ExpiresAt: 1796054400}
	pl := pool.New("")
	pl.Add(a)
	pl.Add(b)
	_ = dir
	p := New(Config{Pool: pl, APIKey: "k", Logs: NewRing(20), Version: "2026.12.1.900"})

	for _, format := range []string{"pool", "trae", "simple", "auths"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/panel/api/accounts/export?format="+format, nil)
		req.Header.Set("Authorization", "Bearer k")
		p.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s export code=%d body=%s", format, rec.Code, rec.Body)
		}
		if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
			t.Errorf("%s 缺 Content-Disposition: %q", format, cd)
		}
		body := rec.Body.String()
		// trae 格式必须带上上游认的前缀（不带就是一份不能用的备份）。
		if format == "trae" && !strings.Contains(body, "Cloud-IDE-JWT "+tokA) {
			t.Errorf("trae 导出缺 cloudIdeJwt 前缀: %s", body[:200])
		}
		entries, _, err := parseCredentialFile("export-"+format+".json", []byte(body))
		if err != nil {
			t.Fatalf("%s 导出结果自己解析不了: %v", format, err)
		}
		if len(entries) != 2 {
			t.Fatalf("%s entries=%d 期望 2", format, len(entries))
		}
		byUID := map[string]credEntry{}
		for _, e := range entries {
			byUID[e.UID] = e
		}
		for _, want := range []struct{ uid, tok, rt, realm string }{
			{"u1", tokA, "rt-1", auth.RealmCN},
			{"u2", tokB, "rt-2", auth.RealmIntl},
		} {
			e, ok := byUID[want.uid]
			if !ok {
				t.Fatalf("%s 导出里没有 %s", format, want.uid)
			}
			if e.Access != want.tok || e.Refresh != want.rt {
				t.Errorf("%s/%s access/refresh 不一致: %+v", format, want.uid, e)
			}
			// auths 格式不带 region 字段，地区由 apiHost 判——这条正好验它没丢。
			if (e.Realm == auth.RealmIntl) != (want.realm == auth.RealmIntl) {
				t.Errorf("%s/%s realm=%q 期望 %q", format, want.uid, e.Realm, want.realm)
			}
		}
	}

	// uids 过滤：只导选中的号。
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/panel/api/accounts/export?format=simple&uids=u2", nil)
	req.Header.Set("Authorization", "Bearer k")
	p.ServeHTTP(rec, req)
	entries, _, err := parseCredentialFile("one.json", []byte(rec.Body.String()))
	if err != nil || len(entries) != 1 || entries[0].UID != "u2" {
		t.Fatalf("uids 过滤失效: entries=%d err=%v body=%s", len(entries), err, rec.Body)
	}
}

// TestAccountsBatchOps 多选批量：一批 uid 逐条执行，单条失败不影响其余，结果逐条回。
func TestAccountsBatchOps(t *testing.T) {
	a := &auth.Auth{UID: "u1", Domain: "trae.cn", AccessToken: tokA, RefreshToken: "rt-1", ExpiresAt: 9999999999, FilePath: t.TempDir() + "/trae-u1.json"}
	b := &auth.Auth{UID: "u2", Domain: "trae.cn", AccessToken: tokB, RefreshToken: "rt-2", ExpiresAt: 9999999999, FilePath: t.TempDir() + "/trae-u2.json"}
	pl := pool.New("")
	pl.Add(a)
	pl.Add(b)
	p := New(Config{Pool: pl, APIKey: "k", Logs: NewRing(20)})

	post := func(body string) (int, []byte) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/panel/api/accounts/batch", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer k")
		p.ServeHTTP(rec, req)
		return rec.Code, rec.Body.Bytes()
	}
	code, raw := post(`{"op":"disable","uids":["u1","u2","u404"]}`)
	if code != 200 {
		t.Fatalf("code=%d body=%s", code, raw)
	}
	var out struct {
		Succ    int `json:"succ"`
		Failed  int `json:"failed"`
		Results []struct {
			UID   string `json:"uid"`
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.Succ != 2 || out.Failed != 1 || len(out.Results) != 3 {
		t.Fatalf("批量结果不对: %+v", out)
	}
	for _, st := range pl.List() {
		if !st.Disabled {
			t.Errorf("%s 没被禁用", st.UID)
		}
	}
	// 反过来启用：禁用中的号 Enable 生效。
	if code, raw := post(`{"op":"enable","uids":["u1","u2"]}`); code != 200 {
		t.Fatalf("enable code=%d body=%s", code, raw)
	}
	for _, st := range pl.List() {
		if st.Disabled {
			t.Errorf("%s 仍被禁用", st.UID)
		}
	}
	// 未知 op / 空选择都要明确报错，而不是静默 200。
	if code, _ := post(`{"op":"blowup","uids":["u1"]}`); code != 400 {
		t.Errorf("未知 op code=%d 期望 400", code)
	}
	if code, _ := post(`{"op":"disable","uids":[]}`); code != 400 {
		t.Errorf("空 uids code=%d 期望 400", code)
	}
}

// TestImportPreviewAndJobWiring 预览端点只解析不回上游；run 在没有上游时明确 503，
// 有上游时起作业并把每条结果记进快照（上游未注入 → 全部 failed，但进度账要对）。
func TestImportPreviewAndJobWiring(t *testing.T) {
	pl := pool.New("")
	p := New(Config{Pool: pl, APIKey: "k", Logs: NewRing(20)})

	body, _ := json.Marshal(map[string]any{
		"files": []credFile{{Name: "18-TR-11-26-1-2500.txt", Text: simpleF}, {Name: "bad.json", Text: "nope"}},
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/panel/api/accounts/import/parse", strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer k")
	p.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("parse code=%d body=%s", rec.Code, rec.Body)
	}
	var prev struct {
		Count  int          `json:"count"`
		Items  []importItem `json:"items"`
		Errors []string     `json:"errors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &prev); err != nil {
		t.Fatal(err)
	}
	if prev.Count != 1 || len(prev.Items) != 1 || len(prev.Errors) != 1 {
		t.Fatalf("预览不对: %+v", prev)
	}
	if !prev.Items[0].HasRT || prev.Items[0].UID != "4184056202816937" {
		t.Fatalf("预览条目字段没取全: %+v", prev.Items[0])
	}

	// 没注入上游 → 503（不能假装开始导入）。
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/panel/api/accounts/import/run", strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer k")
	p.ServeHTTP(rec, req)
	if rec.Code != 503 {
		t.Fatalf("无上游 run code=%d body=%s", rec.Code, rec.Body)
	}

	// 直接把作业跑一遍（不经过 HTTP）：进度账目必须自洽。
	job := &importJob{ID: "job1", At: time.Now(), Running: true, Total: 2, Items: []importItem{
		{Source: "a", State: "pending"}, {Source: "b", State: "pending"},
	}}
	p.runImportJob(job, []credEntry{{Source: "a", Refresh: "rt-1"}, {Source: "b", Refresh: "rt-2"}})
	got := job.snapshot()
	if got["running"] != false || got["done"] != 2 || got["failed"] != 2 || got["imported"] != 0 {
		t.Fatalf("作业快照不对: %+v", got)
	}
	if items, _ := got["items"].([]importItem); len(items) != 2 || items[0].Error == "" {
		t.Fatalf("条目没有失败原因: %+v", got["items"])
	}

	// 未知作业 id 要 404。
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/panel/api/import_jobs/nope", nil)
	req.Header.Set("Authorization", "Bearer k")
	p.ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Fatalf("未知作业 code=%d 期望 404", rec.Code)
	}
}
