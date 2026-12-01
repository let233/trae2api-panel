package panel

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
	"traework2api/internal/upstream"
)

// jwtFor 造一枚形状与真实 cloudIdeJwt 相同的票据：header.payload.sig，payload 里
// data.id 就是 userId（实测结构，见 credential_add.go 顶部）。exp 为秒级到期时刻。
func jwtFor(uid string, exp int64) string {
	head := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	body := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(
		`{"data":{"id":%q,"tenant_id":"tenant-1","type":"user"},"exp":%d,"iat":1}`, uid, exp)))
	return head + "." + body + ".sig"
}

// addFakeUpstream 假上游：只实现 GetUserInfo，**ExchangeToken 被调用一次就算失败**。
// 加号已经不再换票（参考项目 src/auth.py:1760 add_account 的口径），这条断言就是防止
// 哪天有人把换票偷偷加回来——那会让「只有 Token / RT 已失效」的号整批加不进来。
func addFakeUpstream(t *testing.T, infoUID string) (*upstream.Client, *httptest.Server, *atomic.Int32) {
	t.Helper()
	var exchanges atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/ExchangeToken"):
			exchanges.Add(1)
			http.Error(w, "加号不该换票", http.StatusTeapot)
		case strings.HasSuffix(r.URL.Path, "/GetUserInfo"):
			if infoUID == "" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprintf(w, `{"Result":{"UserID":%q,"ScreenName":"nick","EnterpriseID":"ent"}}`, infoUID)
		// ug 族探活（probeCredential 用）：Token 存活的真正判据，加号/刷新都靠这两条。
		// infoUID=="" 的用例代表「上游不认这枚 Token」，探活就返 401（这才是旧语义里
		// GetUserInfo 404 想表达的东西）。
		case strings.HasSuffix(r.URL.Path, "/checkin_credits/status"):
			if infoUID == "" {
				http.Error(w, `{"ResponseMetadata":{"Error":{"Code":"20310","Message":"The user is not logged in"}}}`, http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"code":0,"checked_in":false,"credits":100,"enable":true,"message":"success"}`)
		case strings.HasSuffix(r.URL.Path, "/ide_user_ent_usage"):
			if infoUID == "" {
				http.Error(w, `{"ResponseMetadata":{"Error":{"Code":"20310","Message":"The user is not logged in"}}}`, http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"code":0,"balance_summary":[{"source":1,"total_balance":2000}],"is_credits_billing":true,"is_dollar_usage_billing":false}`)
		default:
			http.NotFound(w, r)
		}
	}))
	up := upstream.New()
	up.HTTP = srv.Client()
	up.OAuthHost = srv.URL
	up.UgHost = srv.URL
	return up, srv, &exchanges
}

func newAddPanel(t *testing.T, infoUID string) (*Panel, *pool.Pool, string, *atomic.Int32) {
	t.Helper()
	up, srv, exchanges := addFakeUpstream(t, infoUID)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	pl := pool.New("")
	p := New(Config{Pool: pl, Upstream: up, AuthDir: dir, APIKey: "k", Logs: NewRing(20)})
	return p, pl, dir, exchanges
}

func addReq(t *testing.T, p *Panel, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/panel/api/accounts/add", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer k")
	p.ServeHTTP(rec, req)
	return rec
}

// TestAddAccountTokenOnly 只有 Token 的号必须加得进来——这是整条需求的核心。
func TestAddAccountTokenOnly(t *testing.T) {
	p, pl, dir, exchanges := newAddPanel(t, "u-token-only")
	token := jwtFor("u-token-only", time.Now().Add(72*time.Hour).Unix())
	rec := addReq(t, p, fmt.Sprintf(`{"token":%q,"label":"手加的号"}`, token))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var out struct {
		UID  string `json:"uid"`
		Nick string `json:"nickname"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.UID != "u-token-only" {
		t.Fatalf("uid=%q", out.UID)
	}
	if out.Nick != "nick" {
		// 上游 GetUserInfo 成功时应以上游昵称为准（Label 只作兜底）。
		t.Fatalf("nickname=%q 期望上游昵称", out.Nick)
	}
	if n := exchanges.Load(); n != 0 {
		t.Fatalf("调了 %d 次 ExchangeToken，加号不该换票", n)
	}
	if pl.AuthByUID("u-token-only") == nil {
		t.Fatal("没有进池")
	}
	path := filepath.Join(dir, "trae-u-token-only.json")
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("auths 没落盘: %v", err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("perm %o", fi.Mode().Perm())
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), token) {
		t.Fatal("盘上没有 Token")
	}
	if strings.Contains(string(raw), "refreshToken\":\"ey") {
		t.Fatalf("无中生有写了 refreshToken: %s", raw)
	}
}

// TestAddAccountBareToken 面板/命令行直接贴一串裸 Token。
func TestAddAccountBareToken(t *testing.T) {
	p, pl, _, exchanges := newAddPanel(t, "u-bare")
	rec := addReq(t, p, "  "+jwtFor("u-bare", time.Now().Add(time.Hour).Unix())+"\n")
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if pl.AuthByUID("u-bare") == nil {
		t.Fatal("没有进池")
	}
	if exchanges.Load() != 0 {
		t.Fatal("换票了")
	}
}

// TestAddAccountCallbackURL 授权页回跳链接：解析 userJwt.Token 后同样直存。
func TestAddAccountCallbackURL(t *testing.T) {
	p, pl, _, _ := newAddPanel(t, "")
	token := jwtFor("u-cb", time.Now().Add(time.Hour).Unix())
	jwtParam := fmt.Sprintf(`{"Token":%q,"RefreshToken":"rt-cb","TokenExpireAt":1786805537000}`, token)
	info := `{"UserID":"u-cb","ScreenName":"回调昵称","TenantID":"tenant-9"}`
	link := "http://127.0.0.1:18080/authorize?userJwt=" + urlQ(jwtParam) + "&userInfo=" + urlQ(info)
	rec := addReq(t, p, link)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	a := pl.AuthByUID("u-cb")
	if a == nil {
		t.Fatal("没有进池")
	}
	if a.RefreshTokenValue() != "rt-cb" {
		t.Errorf("refreshToken 应随行保存: %q", a.RefreshTokenValue())
	}
	if a.ExpiresAtValue() == 0 {
		t.Error("TokenExpireAt 毫秒应换算成秒存下来")
	}
	if a.Nickname != "回调昵称" {
		t.Errorf("nickname=%q", a.Nickname)
	}
}

func urlQ(s string) string {
	r := strings.NewReplacer("\"", "%22", "{", "%7B", "}", "%7D", ":", "%3A", ",", "%2C", " ", "%20")
	return r.Replace(s)
}

// TestAddAccountRejections 空 Token / 认不出 UID 都要给一句人能看懂的话。
func TestAddAccountRejections(t *testing.T) {
	p, _, _, _ := newAddPanel(t, "u-x")
	for _, body := range []string{`{"token":"   "}`, "", `{"token":"not-a-jwt"}`} {
		rec := addReq(t, p, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body=%q code=%d", body, rec.Code)
		}
	}
}

// TestAddAccountUidFromUserID 没有可解 payload 的票据（老备份/私有格式）必须能靠手填 UID 加进来。
func TestAddAccountUidFromUserID(t *testing.T) {
	p, pl, _, _ := newAddPanel(t, "")
	rec := addReq(t, p, `{"token":"opaque-token","userId":"u-manual"}`)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if pl.AuthByUID("u-manual") == nil {
		t.Fatal("没有进池")
	}
}

// TestAddAccountRefusesNewerOnDisk 上游没确认当前 Token 时，不许顶掉盘上更新的凭证。
func TestAddAccountRefusesNewerOnDisk(t *testing.T) {
	p, _, dir, _ := newAddPanel(t, "")
	uid := "u-gate"
	old := &auth.Auth{
		UID: uid, AccessToken: "old-token", FilePath: filepath.Join(dir, "trae-"+uid+".json"),
		ExpiresAt: time.Now().Add(720 * time.Hour).Unix(),
	}
	if err := old.SaveAtomic(); err != nil {
		t.Fatal(err)
	}
	newer := jwtFor(uid, time.Now().Add(time.Hour).Unix())
	rec := addReq(t, p, fmt.Sprintf(`{"token":%q}`, newer))
	if rec.Code != http.StatusConflict {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "trae-"+uid+".json"))
	if strings.Contains(string(raw), newer) {
		t.Fatal("覆盖了盘上更新的凭证")
	}
}

// TestParseCallbackDataParam 当前 SOLO 网页流程把 refreshToken 直接放裸 data 参数里，
// 老回调才用 refreshToken 参数——两条都要认。
func TestParseCallbackDataParam(t *testing.T) {
	cb, err := parseCallback("http://127.0.0.1:18080/authorize?data=rt-from-data&host=api-sg-central.trae.ai")
	if err != nil || cb.Refresh != "rt-from-data" {
		t.Fatalf("data 参数没被认：refresh=%q err=%v", cb.Refresh, err)
	}
	if cb.Host != "api-sg-central.trae.ai" {
		t.Errorf("host 丢了: %q", cb.Host)
	}
	cb2, err := parseCallback("http://127.0.0.1:18080/authorize?refreshToken=rt-old&data=rt-new")
	if err != nil || cb2.Refresh != "rt-old" {
		t.Fatalf("refreshToken 应优先于 data：%q err=%v", cb2.Refresh, err)
	}
}
