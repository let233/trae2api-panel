// credential_add.go 加号（添加账号）的唯一入库管线。
//
// 参考实现 https://github.com/autumnsentiment/Trae2api-cn（下称「参考项目」）：
//   - src/auth.py:1760 `def add_account(creds: dict, label: str = ”) -> str:`：token 必需，
//     user_id 缺省取 user_id/userId/web_id，都没有就退到 token 前缀；记 token / refresh_token /
//     user_id / label / client_id 后**直接落库，全程不调用任何换票接口**。
//   - src/main.py:2220 的手动加号表单：Token（Cloud-IDE-JWT）* 必填，Refresh Token / User ID /
//     Client ID / 备注全部可选。
//   - src/main.py:14733 `POST /authorize` 与 14773 `POST /api/web-auth`：解析出 token 后同样
//     直接落库，不换票。
//   - 全项目唯一的 refreshToken→token 兜底在 src/web_login.py:174 `exchange_refresh_token()`，
//     只在「手里只有 RT、没有 token」时才走 ExchangeToken，且**不带 DeviceProof**。
//
// 本仓原来的加号是 completeLogin → upstream.RefreshToken（v3 DeviceProof 换票），换不动就整条
// 失败。2026-12-01 用测试账号实测：那批号的 refreshToken 早已轮换失效（ExchangeToken 回
// 401 / 20101 refresh token is invalid），而 cloudIdeJwt 本身照样能用（签到 status、积分
// ide_user_ent_usage 都是 200）——换票成不成功根本不是「这个号能不能用」的判据。
// 所以按参考实现改成 Token 直存：**Token 是主凭证，refreshToken 只是随行保存的可选字段**。
package panel

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strings"

	"traework2api/internal/auth"
	"traework2api/internal/upstream"
)

// accessClaims 从 Cloud-IDE-JWT 的 payload 里读出来的身份。
//
// 实测（2026-12-01，测试账号 26 个号）：payload 形如
//
//	{"data":{"id":"1738742989587609","source":"refresh_token","source_id":"...",
//	 "tenant_id":"7o2d894p7dr0o4","type":"user"},"exp":1797178562,"iat":1795968962}
//
// data.id 就是 userId，tenant_id 是租户（参考项目的 TenantID 同源），exp 是秒级到期时刻。
// 有这三项就不再需要任何上游请求就能把号落盘，这正是参考项目 add_account 的做法。
type accessClaims struct {
	UID    string
	Tenant string
	Exp    int64
}

// parseAccessToken 解 Cloud-IDE-JWT 的 payload。解不出来不算错误——老票据/非标准票据照样
// 能存，只要调用方给了 User ID（参考项目同样是「user_id 可选、取不到就退到 token 前缀」）。
func parseAccessToken(token string) accessClaims {
	var out accessClaims
	token = stripAccessPrefix(token)
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return out
	}
	// base64url 无 padding；导出工具偶尔会补 '='，两种都认。
	payload := strings.TrimRight(parts[1], "=")
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		if raw, err = base64.RawStdEncoding.DecodeString(payload); err != nil {
			return out
		}
	}
	var doc struct {
		Exp  int64 `json:"exp"`
		Data struct {
			ID       string `json:"id"`
			UserID   string `json:"user_id"`
			TenantID string `json:"tenant_id"`
		} `json:"data"`
		UID    string `json:"uid"`
		UserID string `json:"user_id"`
		Sub    string `json:"sub"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return out
	}
	out.Exp = normUnix(doc.Exp)
	out.Tenant = strings.TrimSpace(doc.Data.TenantID)
	for _, cand := range []string{doc.Data.ID, doc.Data.UserID, doc.UID, doc.UserID, doc.Sub} {
		if s := strings.TrimSpace(cand); s != "" {
			out.UID = s
			break
		}
	}
	return out
}

// addCred 一条待入库的凭证。字段与参考项目 add_account 的 creds 一一对应，另加本仓落盘
// 需要的设备身份（导入别处备份时带过来，保证 refreshToken 换票闭环不断）。
type addCred struct {
	Token        string // 主凭证：Cloud-IDE-JWT（可带前缀）
	RefreshToken string // 可选
	UserID       string // 可选，缺省从 Token 里解
	ClientID     string // 可选，只用于日志（换票 ClientID 走全局配置）
	Label        string // 备注/昵称
	Realm        string // cn / intl / 空（空=按 Host 或默认国内）
	Host         string // 国际版的 OAuth/UG host
	Expires      int64  // 可选，Token 到期秒；0 = 用 Token 里的 exp

	DeviceID  string
	MachineID string
	Priv      string
	Pub       string
	Dev       auth.DeviceDesc
}

// realmHosts 定这次加号的 domain / apiHost。国际号按显式 host 走，缺省用国际 UG 网关；
// 国内号用配置里的 OAuth host（测试注入的假上游靠它接上）。
func (p *Panel) realmHosts(realm, host string) (string, string) {
	if strings.TrimSpace(host) == "" && realm == auth.RealmIntl {
		host = upstream.UgHostIntl
	}
	base := upstream.OAuthHost
	if p.cfg.Upstream != nil {
		base = p.cfg.Upstream.DefaultApiHost()
	}
	return loginRealmHosts(host, base)
}

// addCredential 把一条凭证存进 auths 目录并进池——**不换票**。
//
// 与参考项目 add_account 的差异只有两处，都是为了本仓的落盘格式：
//  1. uid 来源多一层 JWT payload（参考项目用 user_id 参数或 token 前缀），因为 auths 文件名
//     要用它，猜错的代价是覆盖别人的凭证文件；
//  2. 落盘后顺手打一次 GetUserInfo 补昵称/企业 ID，**失败不阻断**（Token 过期时它必然失败，
//     而那正是这批测试号的状态）。
func (p *Panel) addCredential(c addCred) (uid, nick string, code int, err error) {
	token := stripAccessPrefix(c.Token)
	if token == "" {
		return "", "", http.StatusBadRequest,
			errors.New("Token 必填：粘贴 cloudIdeJwt / Cloud-IDE-JWT 那一长串（eyJ 开头的），这里不再用 refreshToken 换票")
	}
	claims := parseAccessToken(token)
	uid = strings.TrimSpace(c.UserID)
	if uid == "" {
		uid = claims.UID
	}
	if !validUID(uid) {
		return "", "", http.StatusBadRequest,
			errors.New("认不出账号 UID：Token 里没有可用的账号 id，请填「User ID」再提交")
	}
	exp := c.Expires
	if exp <= 0 {
		exp = claims.Exp
	}
	a := &auth.Auth{
		AccessToken:      token,
		RefreshToken:     strings.TrimSpace(c.RefreshToken),
		ExpiresAt:        exp,
		UID:              uid,
		EnterpriseID:     claims.Tenant,
		Nickname:         strings.TrimSpace(c.Label),
		DeviceID:         strings.TrimSpace(c.DeviceID),
		MachineID:        strings.TrimSpace(c.MachineID),
		DevicePrivateKey: c.Priv,
		DevicePublicKey:  c.Pub,
		DeviceName:       c.Dev.Name,
		DeviceModel:      c.Dev.Model,
		DeviceBrand:      c.Dev.Brand,
		DeviceCPU:        c.Dev.CPU,
		OSInfo:           c.Dev.OSInfo,
		OSVersion:        c.Dev.OSVer,
	}
	a.Domain, a.ApiHost = p.realmHosts(c.Realm, c.Host)
	// 设备身份：ug 族（签到/积分）的请求头是从 device_id + DeviceSeed 派生的，缺了签到就 1001。
	// 已有值不覆盖——导入的原机身份是 refreshToken 换票闭环的一部分。
	if err := a.EnsureDeviceLocked(); err != nil {
		return "", "", http.StatusInternalServerError, errors.New("生成设备身份失败: " + err.Error())
	}
	// 上游确认：**只做「能取就取」**，取不到（Token 已过期、网络抖动、假上游）照常入库，
	// 与参考项目的 add_account 同一口径。
	//
	// 确认口径是 ug 族探活（probeCredential：签到状态 → 额度快照），不是 GetUserInfo：
	// 实测那接口的会话态会先于 Token 失效，Token 还能签到扣额度时它已经 401/20310 了，
	// 拿它当判据会把好号判成「未确认」（还会触发下面的 409 闸门，白丢一次加号）。
	verified := false
	if p.cfg.Upstream != nil {
		if perr := p.probeCredential(a); perr != nil {
			log.Printf("panel: add probe failed uid=%s host=%s: %v", uid, a.ApiHost, perr)
		} else {
			verified = true
			// 昵称/企业是锦上添花，失败就保持 Token 里解出来的值。
			if u2, n2, e2, infoErr := p.cfg.Upstream.GetUserInfo(a); infoErr != nil {
				log.Printf("panel: add GetUserInfo failed uid=%s host=%s: %v", uid, a.ApiHost, infoErr)
			} else {
				if strings.TrimSpace(u2) != "" && u2 != uid {
					// 上游给的 UID 才是权威（Token 里的 data.id 与其同源，正常情况下一致）。
					log.Printf("panel: add uid mismatch token=%s upstream=%s，以上游为准", uid, u2)
					uid = u2
					a.UID = u2
				}
				if n2 != "" {
					a.Nickname = n2
				}
				if e2 != "" {
					a.EnterpriseID = e2
				}
			}
		}
	}
	nick = a.Nickname
	// 未经上游确认的 uid 不许顶掉一份**更新**的凭证：uid 在 /panel/api/overview 里直接列着，
	// 没有这道闸就能拿一串伪造的 Token 覆盖任意账号的 auths 文件（原凭证不可找回）。
	// 只拦「盘上那份更新且还没过期」的情况——正常的重加/换号不会被挡。
	if !verified && credentialOnDiskNewer(p.authDirValue(), uid, exp) {
		return "", "", http.StatusConflict, errors.New("这个 UID 盘中已有一份更新的凭证且上游没确认当前 Token，未覆盖")
	}
	path, err := authPath(p.authDirValue(), uid)
	if err != nil {
		return "", "", http.StatusBadRequest, errors.New("bad uid")
	}
	if err := os.MkdirAll(p.authDirValue(), 0o755); err != nil {
		return "", "", http.StatusInternalServerError, errors.New("auth dir failed")
	}
	a.FilePath = path
	if err := a.SaveAtomic(); err != nil {
		log.Printf("panel: add save failed uid=%s: %v", uid, err)
		return "", "", http.StatusInternalServerError, errors.New("写入 auths 失败")
	}
	if p.cfg.Pool != nil {
		p.cfg.Pool.Add(a)
	}
	log.Printf("panel: account added uid=%s realm=%s verified=%v has_refresh=%v client_id=%s",
		uid, a.Realm(), verified, a.RefreshTokenValue() != "", strings.TrimSpace(c.ClientID))
	return uid, nick, http.StatusOK, nil
}

// addRequest 加号请求体：字段名与参考项目的加号表单一一对应。
type addRequest struct {
	Token        string `json:"token"`
	RefreshToken string `json:"refreshToken"`
	UserID       string `json:"userId"`
	ClientID     string `json:"clientId"`
	Label        string `json:"label"`
	Realm        string `json:"realm"`
	Host         string `json:"host"`
	Expires      int64  `json:"expiresAt"`
}

func (r addRequest) cred() addCred {
	return addCred{
		Token: r.Token, RefreshToken: r.RefreshToken, UserID: r.UserID,
		ClientID: r.ClientID, Label: r.Label, Realm: r.Realm, Host: r.Host, Expires: r.Expires,
	}
}

// accountAdd 加号端点（POST /panel/api/accounts/add）：三种输入都收，全部走同一条 addCredential。
//
//	{"token":"eyJ...","refreshToken":"...","userId":"...","label":"..."}  ← 面板表单
//	http://127.0.0.1:18080/authorize?userJwt=...                          ← 授权页回调链接
//	eyJhbGciOiJSUzI1NiIs...                                               ← 裸 Token
func (p *Panel) accountAdd(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read body failed")
		return
	}
	if len(raw) > 1<<20 {
		writeErr(w, http.StatusRequestEntityTooLarge, "内容过长")
		return
	}
	trim := strings.TrimSpace(string(raw))
	if trim == "" {
		writeErr(w, http.StatusBadRequest, "请求体为空")
		return
	}
	var req addRequest
	switch {
	case strings.HasPrefix(trim, "{"):
		if err := json.Unmarshal(raw, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON")
			return
		}
	case strings.HasPrefix(trim, "http://"), strings.HasPrefix(trim, "https://"):
		cb, perr := parseCallback(trim)
		if perr != nil {
			writeErr(w, http.StatusBadRequest, "回调链接解析失败："+perr.Error())
			return
		}
		req = addRequest{
			Token: cb.Access, RefreshToken: cb.Refresh, UserID: cb.UID,
			Label: cb.Nickname, Host: cb.Host, Expires: cb.Expires,
		}
	default:
		req = addRequest{Token: trim}
	}
	uid, nick, code, err := p.addCredential(req.cred())
	if err != nil {
		writeErr(w, code, publicErr(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "nickname": nick})
}
