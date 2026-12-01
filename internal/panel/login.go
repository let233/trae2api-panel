package panel

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/upstream"
)

const loginTTL = 15 * time.Minute

// traeCallback 缺省回调地址：TRAE 授权页认它自己 IDE 的这条。
//
// 实测过的四条（换别的地址页面直接「登录失败 / 网络错误，请刷新页面重试」）：
//   - https://<面板隧道域名>/panel/oauth/callback/<id>  ✗
//   - http://127.0.0.1:7864/panel/oauth/callback/test   ✗
//   - http://127.0.0.1:18080/panel/oauth/callback/test  ✗（端口对、路径不对也不行）
//   - http://127.0.0.1:18080/authorize                  ✓ 只有这条进得来登录页
//
// 判据是**整条 URL 精确匹配**，2026-10-04 用无头浏览器渲染授权页实测（同一条链接只换
// auth_callback_url，看页面是登录页还是「登录失败 网络错误」）：
//
//	http://127.0.0.1:18080/authorize                                    ✓
//	https://127.0.0.1:18080/authorize                                   ✗（只换了 scheme）
//	http://127.0.0.1:18080/panel/oauth/callback/<id>/authorize          ✗（host+端口对，路径不对）
//	https://trae.misakano.kdns.fr/authorize                             ✗（路径对，host 不对）
//	https://trae.misakano.kdns.fr/panel/oauth/callback/<id>/authorize   ✗
//
// 另跑一次对照证明「改 URL 就拒」不成立（只动无关的 login_trace_id 仍进登录页），所以上面
// 几条的差异确实来自回调地址本身。
//
// 结论：公网回跳在架构上做不到——回调必须是**浏览器那台机器**的 127.0.0.1:18080/authorize，
// 面板在服务器上，永远不可能是那个 host。所以面板的加号主入口是**凭证直加**（见 credential_add.go：
// 粘 Token 直接落盘，与参考项目 src/auth.py:1760 add_account 同一条管线），浏览器回跳链接只是
// 第二条输入通道——两条路都走 addCredential，都不换票。
//
// 注：c3h3-ci/ai-proxy 的「授权页可向任意可达地址交付 token」来自它另一条登录入口
// （账号密码登录把凭证 POST 到它自己的回调域 mon.zijieapi.com），**不适用于**这里的
// IDE 授权页 auth_callback_url，别照搬。
const traeCallback = "http://127.0.0.1:18080/authorize"

var errLoginSession = errors.New("登录链接已失效，请回面板重新点「登录账号」")

type loginSession struct {
	Machine string
	Device  string
	At      time.Time
	// 设备身份（密钥对 + 描述）。只为**导入**准备：导入的是别人机器上签发的 refreshToken，
	// 只有带上它原来那对密钥才换得动票（换密钥 ⇒ 上游回 20403）。
	// 浏览器登录不走这里——新登录由 EnsureDeviceLocked 现生成密钥，把 RT 绑到本机。
	Dev  auth.DeviceDesc
	Priv string
	Pub  string
}

type callbackCreds struct {
	Refresh  string
	Access   string
	UID      string
	Nickname string
	Ent      string
	Expires  int64
	Host     string // 回调里的 host 参数：OAuth host，国际版靠它认（api-sg-central.trae.ai）
}

// intlHost 回调里的 host 参数是不是国际 OAuth host；是就返回 (domain, apiHost)，
// 不是（国内回调 / 老回调 / 测试里的假上游）返回空串，由调用方决定回落。
// 判据与 auth.Realm() 同一套（trae.ai / byteintlapi.com 家族），按域名边界匹配：
// 这个值会直接当换票/取用户信息的基址，子串匹配等于把 token 交给 trae.ai.attacker.com。
func intlHost(host string) (string, string) {
	if auth.IsKnownHostDomain(host) {
		return "trae.ai", host
	}
	return "", ""
}

// loginRealmHosts 定下这次登录的 domain 与 API base：国内默认 trae.cn + OAuthHost，
// 国际号按回调里带的 host 走它自己的域名。
//
// 抽出来是为了只算一次：早前换票前写一遍、落盘前又硬写一遍 "trae.cn"，后一遍会把国际号
// 的域名顶掉，GetUserInfo 打到国内域名上就成了「上游没返回可用 UserID」。
func loginRealmHosts(host, cnBase string) (domain, apiHost string) {
	if domain, apiHost := intlHost(host); domain != "" {
		return domain, apiHost
	}
	if strings.TrimSpace(cnBase) == "" {
		cnBase = upstream.OAuthHost
	}
	return "trae.cn", cnBase
}

func randHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// clientID 当前生效的换票 client_id（面板热改值 → 内置 TRAE.stable）。
func (p *Panel) clientID() string {
	if p.cfg.Upstream == nil {
		return upstream.ClientID
	}
	return p.cfg.Upstream.ClientIDValue()
}

// loginURL 按地区生成登录链接：国际版同参数换域（www.trae.ai）+ 国际版客户端版本号。
// ponytail: 参数集与国内版逐项一致——实测国际版登录页认这套（client_id 两边相同）。
func loginURL(machine, device, realm, clientID string) (string, error) {
	trace, err := randHex(8)
	if err != nil {
		return "", err
	}
	q := url.Values{}
	q.Set("login_version", "1")
	// auth_from 与 client_id 必须同档：trae 档（IDE/TRAE.stable）签出来的票才归
	// ono9krqynydwx5 管；写成 solo 就是「SOLO 线签发的票」，换票恒 10101。
	// 参数集照 D:\c\trae_cn逆向 trae/auth.py 的 build_login_url（auth_from="trae"）。
	q.Set("auth_from", "trae")
	q.Set("login_channel", "native_ide")
	q.Set("plugin_version", "2.3.108162") // TRON_BUILD，逆向实测值
	q.Set("auth_type", "local")
	// 与换票用同一个 client_id：登录页签出来的票就绑在这个 client 上，
	// 两边不一致 → 刚登录完换票就 10101「ClientID 不匹配」。
	if strings.TrimSpace(clientID) == "" {
		clientID = upstream.ClientID
	}
	q.Set("client_id", clientID)
	q.Set("redirect", "0")
	q.Set("login_trace_id", trace)
	q.Set("auth_callback_url", traeCallback)
	q.Set("machine_id", machine)
	q.Set("device_id", device)
	q.Set("x_device_id", device)
	q.Set("x_machine_id", machine)
	q.Set("x_device_brand", "PC")
	q.Set("x_device_type", "PC")
	q.Set("x_os_version", "1.0")
	host, ver := "https://www.trae.cn", upstream.IdeVersion
	if realm == auth.RealmIntl {
		host, ver = "https://www.trae.ai", upstream.IdeVersionIntl
	}
	q.Set("x_app_version", ver)
	q.Set("x_app_type", "trae")
	q.Set("x_env", "prod")
	q.Set("loginScope", "toc|tob")
	q.Set("doubao_passport", "1") // auth_from=trae 时客户端会带：走豆包通行证登录页
	return host + "/authorization?" + q.Encode(), nil
}

func (p *Panel) loginStart(w http.ResponseWriter, r *http.Request) {
	machine, err := randHex(16)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "random failed")
		return
	}
	device, err := randHex(16)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "random failed")
		return
	}
	id, err := randHex(16)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "random failed")
		return
	}
	// 面板可以带 {"realm":"intl"} 要一条国际版链接（缺省国内版）。
	realm := auth.RealmCN
	if raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<12)); len(raw) > 0 {
		var reqBody struct {
			Realm string `json:"realm"`
		}
		if json.Unmarshal(raw, &reqBody) == nil && reqBody.Realm == auth.RealmIntl {
			realm = auth.RealmIntl
		}
	}
	link, err := loginURL(machine, device, realm, p.clientID())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "login url failed")
		return
	}
	p.loginMu.Lock()
	if p.logins == nil {
		p.logins = map[string]loginSession{}
	}
	now := time.Now()
	for k, s := range p.logins {
		if now.Sub(s.At) > loginTTL {
			delete(p.logins, k)
		}
	}
	p.logins[id] = loginSession{Machine: machine, Device: device, At: now}
	p.loginMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "url": link})
}

func (p *Panel) loginFinish(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<16+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read body failed")
		return
	}
	if len(raw) > 1<<16 {
		writeErr(w, http.StatusRequestEntityTooLarge, "callback too long")
		return
	}
	var req struct {
		ID       string `json:"id"`
		Callback string `json:"callback"`
	}
	if json.Unmarshal(raw, &req) != nil || req.ID == "" {
		writeErr(w, http.StatusBadRequest, "missing login id")
		return
	}
	cb, err := parseCallback(req.Callback)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "callback missing refreshToken")
		return
	}
	uid, nick, code, err := p.completeLogin(req.ID, cb)
	if err != nil {
		writeErr(w, code, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "nickname": nick})
}

// completeLogin 浏览器授权流程的收尾：把回跳参数里的 Token 直接落盘（不换票）→ 进池 → 删会话。
//
// 换票这一步按参考项目整段删掉了。src/auth.py:1760 的 add_account 从不拿 refreshToken 换票：
// 回跳参数 userJwt.Token 本身就是 Cloud-IDE-JWT，是凭证本体；refreshToken 只是随行保存的可选
// 字段。本仓原来必换票（v3 DeviceProof），结果「只有 Token」和「RT 已轮换」的号一律加不进来——
// 测试账号 26 个号里有 4 个只有 cloudIdeJwt，ExchangeToken 必然回 401 / 20101。
func (p *Panel) completeLogin(id string, cb callbackCreds) (uid, nick string, code int, err error) {
	p.loginMu.Lock()
	sess, ok := p.logins[id]
	if ok && time.Since(sess.At) > loginTTL {
		delete(p.logins, id)
		ok = false
	}
	p.loginMu.Unlock()
	if !ok {
		return "", "", http.StatusBadRequest, errLoginSession
	}
	uid, nick, code, err = p.addCredential(addCred{
		Token:        cb.Access,
		RefreshToken: cb.Refresh,
		UserID:       cb.UID,
		Label:        cb.Nickname,
		Host:         cb.Host,
		Expires:      cb.Expires,
		// 导入带过来的原机身份：空值会被 EnsureDeviceLocked 补成真机信息，
		// 有值则原样保留——换票时换了密钥上游会回 20403。
		MachineID: sess.Machine,
		DeviceID:  sess.Device,
		Priv:      sess.Priv,
		Pub:       sess.Pub,
		Dev:       sess.Dev,
	})
	if err != nil {
		// 上游确认失败不是错误（Token 过期时 GetUserInfo 必然失败），只有真拒绝才走到这里；
		// 具体原因 addCredential 已经写成面板上看得懂的话。
		return "", "", code, err
	}
	p.loginMu.Lock()
	delete(p.logins, id)
	p.loginMu.Unlock()
	return uid, nick, code, nil
}

func parseCallback(raw string) (callbackCreds, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return callbackCreds{}, fmt.Errorf("empty")
	}
	u, err := url.Parse(raw)
	if err != nil || u.RawQuery == "" {
		return callbackCreds{}, fmt.Errorf("bad callback")
	}
	q := u.Query()
	var cb callbackCreds
	cb.Refresh = q.Get("refreshToken")
	// 当前 SOLO 网页流程会把同一个 refreshToken 直接放在裸 `data` 参数里（不是 JSON 包一层）：
	// refreshToken 参数优先（老回调），没有就取 data。照 240xu/trae2api-more 的
	// ParseCallback（其 PORTING 记为 2026-08-31 生产实测）。
	if cb.Refresh == "" {
		cb.Refresh = q.Get("data")
	}
	cb.Host = q.Get("host")
	if ui := parseJSONParam(q.Get("userInfo")); ui != nil {
		cb.UID = asString(ui["UserID"])
		cb.Nickname = asString(ui["ScreenName"])
		cb.Ent = asString(ui["TenantID"])
	}
	if jwt := parseJSONParam(q.Get("userJwt")); jwt != nil {
		cb.Access = asString(jwt["Token"])
		if cb.Refresh == "" {
			cb.Refresh = asString(jwt["RefreshToken"])
		}
		cb.Expires = asInt64(jwt["TokenExpireAt"])
		if cb.Expires > 1e12 {
			cb.Expires /= 1000
		}
	}
	if cb.Refresh == "" && cb.Access == "" {
		return callbackCreds{}, fmt.Errorf("missing refresh")
	}
	return cb, nil
}

func parseJSONParam(raw string) map[string]any {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if m := decodeObj(raw); m != nil {
		return m
	}
	if u, err := url.QueryUnescape(raw); err == nil {
		return decodeObj(u)
	}
	return nil
}

func decodeObj(raw string) map[string]any {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil
	}
	return m
}

func asString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	default:
		return ""
	}
}

func asInt64(v any) int64 {
	switch t := v.(type) {
	case json.Number:
		n, _ := t.Int64()
		return n
	default:
		return 0
	}
}
