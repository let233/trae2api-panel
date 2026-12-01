package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
	"traework2api/internal/upstream"
)

// refreshReq 打单号刷新端点。
func refreshReq(t *testing.T, p *Panel, uid string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/panel/api/accounts/"+uid+"/refresh", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer k")
	p.ServeHTTP(rec, req)
	return rec
}

// TestRefreshTokenOnlyAccountIsNotFailure 「点刷新」对只有 Token 的号必须成功。
//
// 这是 token-first 模型最容易退回去的地方：旧实现一开始就 RefreshToken，没有 RT 直接
// 报 "no refreshToken" 并把这个号**下线**。Trae2api-cn 的 add_account 里根本没有 RT，
// 照旧实现点一次刷新就等于自毁账号。
func TestRefreshTokenOnlyAccountIsNotFailure(t *testing.T) {
	p, pl, _, exchanges := newAddPanel(t, "u-to-1")
	token := jwtFor("u-to-1", time.Now().Add(72*time.Hour).Unix())
	if rec := addReq(t, p, fmt.Sprintf(`{"token":%q}`, token)); rec.Code != 200 {
		t.Fatalf("加号失败 code=%d body=%s", rec.Code, rec.Body)
	}
	rec := refreshReq(t, p, "u-to-1")
	if rec.Code != 200 {
		t.Fatalf("token-only 号刷新 code=%d body=%s", rec.Code, rec.Body)
	}
	var out struct {
		OK   bool   `json:"ok"`
		Note string `json:"note"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.OK || !strings.Contains(out.Note, "上游确认") {
		t.Fatalf("note=%q（应说明用 Token 向上游确认过）", out.Note)
	}
	if st, _ := pl.Status("u-to-1"); st.Disabled {
		t.Fatalf("账号被下线了: %+v", st)
	}
	if n := exchanges.Load(); n != 0 {
		t.Fatalf("调了 %d 次 ExchangeToken（没有 RT，不该换票）", n)
	}
}

// TestRefreshDeadRTKeepsUsableAccount 导入号常带一枚「绑在别人设备上」的 refreshToken：
// 换票必然被拒，但 Token 本身能签到、能查积分。这种情况下必须**保住账号**，只把那枚
// 死票清掉——按旧实现会立刻下线，用户手里明明还有能用的 Token。
func TestRefreshDeadRTKeepsUsableAccount(t *testing.T) {
	p, pl, dir, exchanges := newAddPanel(t, "u-dead-rt")
	exp := time.Now().Add(72 * time.Hour).Unix()
	token := jwtFor("u-dead-rt", exp)
	body := fmt.Sprintf(`{"token":%q,"refreshToken":"RT-FROM-ANOTHER-DEVICE"}`, token)
	if rec := addReq(t, p, body); rec.Code != 200 {
		t.Fatalf("加号失败 code=%d body=%s", rec.Code, rec.Body)
	}
	rec := refreshReq(t, p, "u-dead-rt")
	if rec.Code != 200 {
		t.Fatalf("Token 还有效时刷新 code=%d body=%s", rec.Code, rec.Body)
	}
	var out struct {
		OK   bool   `json:"ok"`
		Note string `json:"note"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Note, "丢弃") {
		t.Fatalf("note=%q（应说明死票已被丢弃）", out.Note)
	}
	if n := exchanges.Load(); n != 1 {
		t.Fatalf("ExchangeToken 调用 %d 次，期望 1 次（先试换票，失败再探 Token）", n)
	}
	if st, _ := pl.Status("u-dead-rt"); st.Disabled {
		t.Fatalf("Token 有效却把账号下线了: %+v", st)
	}
	// 死票必须从盘上清掉：留着它每轮保活都会再撞一次 20403，把日志刷成噪音。
	raw, err := os.ReadFile(filepath.Join(dir, "trae-u-dead-rt.json"))
	if err != nil {
		t.Fatal(err)
	}
	a, err := auth.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if a.RefreshTokenValue() != "" {
		t.Fatalf("盘上还留着死票: %q", a.RefreshTokenValue())
	}
	if a.JWT() != token {
		t.Fatal("Token 被改动了")
	}
}

// TestProbeIgnoresGetUserInfoSessionExpiry 回归 2026-12 真机踩到的坑：
// 同一枚 Token，ug 族（签到/额度）回 200，GetUserInfo 回 401 / 20310 "The user is not
// logged in"。旧实现拿 GetUserInfo 当生死线，于是导入后的一次刷新把**好号**下线了。
func TestProbeIgnoresGetUserInfoSessionExpiry(t *testing.T) {
	var exchanges atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/ExchangeToken"):
			exchanges.Add(1)
			http.Error(w, "不该换票", http.StatusTeapot)
		case strings.HasSuffix(r.URL.Path, "/GetUserInfo"):
			// 会话态已过期，但 Token 本身可用。
			http.Error(w, `{"ResponseMetadata":{"Error":{"Code":"20310","Message":"The user is not logged in,"}}}`, http.StatusUnauthorized)
		case strings.HasSuffix(r.URL.Path, "/checkin_credits/status"):
			fmt.Fprint(w, `{"code":0,"checked_in":false,"credits":100,"enable":true,"message":"success"}`)
		case strings.HasSuffix(r.URL.Path, "/ide_user_ent_usage"):
			fmt.Fprint(w, `{"code":0,"balance_summary":[{"source":1,"total_balance":2400}],"is_credits_billing":true,"is_dollar_usage_billing":false}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	up := upstream.New()
	up.HTTP = srv.Client()
	up.OAuthHost = srv.URL
	up.UgHost = srv.URL
	dir := t.TempDir()
	pl := pool.New("")
	p := New(Config{Pool: pl, Upstream: up, AuthDir: dir, APIKey: "k", Logs: NewRing(20)})
	token := jwtFor("u-session-dead", time.Now().Add(72*time.Hour).Unix())
	if rec := addReq(t, p, fmt.Sprintf(`{"token":%q}`, token)); rec.Code != 200 {
		t.Fatalf("加号失败 code=%d body=%s", rec.Code, rec.Body)
	}
	rec := refreshReq(t, p, "u-session-dead")
	if rec.Code != 200 {
		t.Fatalf("GetUserInfo 401 不该判死，刷新 code=%d body=%s", rec.Code, rec.Body)
	}
	if st, _ := pl.Status("u-session-dead"); st.Disabled {
		t.Fatalf("ug 族仍然 200 的号被下线了: %+v", st)
	}
	if n := exchanges.Load(); n != 0 {
		t.Fatalf("调了 %d 次 ExchangeToken", n)
	}
}
