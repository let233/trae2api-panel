// ops.go 账号运维端点：单号刷 token、凭证脱敏预览、批量导入、签到状态、排程状态。
//
// 移植来源：linguo2625469/workbuddy2api-panel PR #183 里那套 TraE 面板运维 API
// （`internal/trae/server/{accounts,admin}.go`）。按本仓管线重写：凭证一律走
// parseCallback → completeLogin（不另造一套换票/落盘），region 由凭证自带 host 判，
// 不做 PR 那种写死 trae.cn / api.trae.com.cn 的写法。
package panel

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
	"traework2api/internal/upstream"
)

// maskSecret 只回前缀 + 长度，绝不回完整 token（与 overview 同口径）。
func maskSecret(s string) string {
	if s == "" {
		return ""
	}
	if len(s) <= 8 {
		return "«" + strconv.Itoa(len(s)) + " 字符»"
	}
	return s[:8] + "…«" + strconv.Itoa(len(s)) + " 字符»"
}

// banIfDead 凭证级失败（401 / 20403 / 没有 refreshToken）就立刻把这个号下线：
// 这类错误重试一万次也不会好，留着只会让签到、保活、刷票每轮都刷同一句报错。
// 返回 true 表示已封禁，调用方应把结果描述成「已下线」而不是「稍后重试」。
func (p *Panel) banIfDead(uid string, err error) bool {
	if !upstream.IsCredentialDead(err) {
		return false
	}
	reason := upstream.BanReason(err)
	if p.cfg.Pool.BanCredential(uid, reason) {
		log.Printf("[ban] uid=%s 已立即下线：%s", uid, reason)
	}
	return true
}

// bannedSuffix 让前端一句话就能知道「不用再点了，得重新登录」。
func bannedSuffix(banned bool) string {
	if !banned {
		return ""
	}
	// 措辞对齐 token-first 模型：能救这个号的动作只有一个——贴一枚新的 Token。
	return "（已自动下线：这枚 Token 上游已经不认，也没有可换的票。到「添加账号」粘贴一枚新的 Token 重新加入即可）"
}

// probeCredential 判断这枚 Token 上游还认不认：先签到状态，再额度快照，任一成功即「活」。
//
// ★ 生死线**不能**用 GetUserInfo：实测同一枚完全可用的 Token，ug 族（签到/额度）回 200，
// GetUserInfo 却回 401 / 20310 "The user is not logged in"——那个接口依赖云端会话态，
// 会话先过期，Token 照样能签到扣额度。拿它当判据会把好号误下线（2026-12 真机踩到：
// 导入 26 个号后有号 ug 200、GetUserInfo 401，被自己的刷新流程当成死号下线了）。
// ProbeCredential 把探活能力暴露给 scheduler（保活时换票被拒先探 Token，别把好号下线）。
func (p *Panel) ProbeCredential(a *auth.Auth) error { return p.probeCredential(a) }

func (p *Panel) probeCredential(a *auth.Auth) error {
	if p.cfg.Upstream == nil {
		return fmt.Errorf("上游客户端未就绪")
	}
	if _, _, _, cErr := p.cfg.Upstream.CheckinStatus(a); cErr == nil {
		return nil
	} else if _, uErr := p.cfg.Upstream.UserEntUsageDetailFast(a); uErr == nil {
		// 签到接口偶发 9074 风控拒绝，额度接口还能通就不能判死。
		return nil
	} else {
		return cErr
	}
}

// verifyToken 拿现有 Token 打一次上游确认（不换票），并把上游回的信息写回 + 落盘。
//
// 这是 token-first 模型的核心动作：**凭证是否有效只看 Token 本身**，与换票无关。
// 返回的 note 直接给前端展示（面板要能说清「这次到底做了什么」）。
func (p *Panel) verifyToken(uid string, a *auth.Auth) (string, error) {
	if err := p.probeCredential(a); err != nil {
		return "", err
	}
	if upUID, nick, ent, ierr := p.cfg.Upstream.GetUserInfo(a); ierr != nil {
		// 探活已经通过；昵称/企业只是锦上添花，这个接口的会话态常先于 Token 失效，失败不致命。
		log.Printf("panel: verify uid=%s GetUserInfo 失败（Token 已确认可用，忽略）: %v", uid, ierr)
	} else {
		if upUID != "" {
			a.UID = upUID
		}
		if nick != "" {
			a.Nickname = nick
		}
		if ent != "" {
			a.EnterpriseID = ent
		}
	}
	// 上游认了这枚 Token → 之前因 401 记下的「连续失效」残留计数可以清掉（不清的话，
	// 面板会一直显示上次的失效原因，用户以为刚贴的 Token 也没用）。
	p.cfg.Pool.ClearSessionDead(uid)
	if err := a.SaveAtomic(); err != nil {
		return "", fmt.Errorf("上游已确认 Token 有效，但落盘失败: %w", err)
	}
	// 顺手把余额写回池里（口径感知走 UserEntUsageDetail，与面板「刷余额」同一入口，
	// 不另写一份换算）：否则用户点完「刷新」看到额度还是旧的，会以为 Token 没生效。
	if u, uerr := p.cfg.Upstream.UserEntUsageDetail(a); uerr == nil {
		p.cfg.Pool.SetBalance(uid, pool.Balance{
			Unit: u.Unit, Remain: u.Remain, Total: u.Total, Used: u.Used,
			UsedUSD: u.UsedUSD, LimitUSD: u.LimitUSD,
			ExpireCredits: u.ExpireCredits,
		}, u.Expire)
	}
	return "Token 已在上游确认有效", nil
}

// refreshCredential 单号「刷新」的统一实现（面板单号按钮与批量动作都走这里）。
//
// 顺序固定为 token-first：
//  1. 有 refreshToken → 先试换票（能换到就更省事，票还会轮换成新的）；
//  2. 没有 RT，或换票被拒 → 用 Token 探上游：认了就把那枚死票清掉（留着只会每轮再撞
//     同一个 20403/20101），账号照常可用；
//  3. 连 Token 都不认 → 才算凭证失效，交给调用方 banIfDead 下线。
//
// 导入来的号（别人机器上的 Trae 备份）refreshToken 几乎必然绑在原设备上，第 2 步是常态，
// 不是异常路径。
func (p *Panel) refreshCredential(uid string, a *auth.Auth) (string, error) {
	var rtErr error
	if strings.TrimSpace(a.RefreshTokenValue()) != "" {
		if err := p.cfg.Upstream.RefreshToken(a); err == nil {
			// 换到新票必须落盘（不落盘 = 进程重启后带着旧 refreshToken 回来，被判 session 失效）。
			if serr := a.SaveAtomic(); serr != nil {
				return "", fmt.Errorf("换到新票但落盘失败: %w", serr)
			}
			p.cfg.Pool.ClearSessionDead(uid)
			log.Printf("panel: refresh token uid=%s", uid)
			return "", nil
		} else {
			rtErr = err
		}
	}
	note, verr := p.verifyToken(uid, a)
	if verr == nil {
		if rtErr != nil {
			// Token 还活着，但这枚 RT 已经换不出票（设备不匹配/被轮换）：清掉，别留雷。
			// 必须走 DropRefreshToken：直接赋空会被 adoptDiskSecretsLocked 从盘上补回来。
			a.DropRefreshToken()
			if serr := a.SaveAtomic(); serr != nil {
				log.Printf("panel: drop dead RT uid=%s 落盘失败: %v", uid, serr)
			}
			log.Printf("panel: refresh uid=%s 换票失败但 Token 仍有效，已丢弃死票: %v", uid, rtErr)
			return "refreshToken 换不出新票（" + publicErr(rtErr) + "），但 Token 本身有效：已丢弃这枚死票，账号照常可用，签到/积分不受影响", nil
		}
		return note + "（这个号只有 Token，没有可换的票）", nil
	}
	if rtErr != nil {
		return "", rtErr
	}
	return "", verr
}

// accountRefreshToken 单号刷 token（只动这一个号，省掉整池保活）。
func (p *Panel) accountRefreshToken(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	note, err := p.refreshCredential(uid, a)
	if err != nil {
		banned := p.banIfDead(uid, err)
		writeErr(w, http.StatusBadGateway, publicErr(err)+bannedSuffix(banned))
		return
	}
	st, _ := p.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "account": st, "expires_at": a.ExpiresAtValue(),
		"verified": true, "note": note,
	})
}

// accountCredential 盘上凭证的脱敏预览（排障用：这份文件到底是谁、什么时候过期）。
func (p *Panel) accountCredential(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	path, err := authPath(p.authDirValue(), uid)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad uid")
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		writeErr(w, http.StatusNotFound, "凭证文件不存在")
		return
	}
	a, err := auth.Parse(raw)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "凭证文件解析失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "uid": a.UID, "nickname": a.Nickname, "realm": a.Realm(),
		"domain": a.Domain, "api_host": a.ApiHost, "file": path,
		"expires_at":    a.ExpiresAtValue(),
		"access_token":  maskSecret(a.JWT()),
		"refresh_token": maskSecret(a.RefreshTokenValue()),
		"machine_id":    a.MachineID, "device_id": a.DeviceID, "device_seed": a.DeviceSeedValue(),
	})
}

// credentialOnDiskNewer 盘中该 uid 已有一份**更新且未过期**的凭证吗。
// 旧备份覆盖刚登录的新会话 = 真实事故（PR #183 accounts.go:139-155 同一条）：旧 token 顶掉
// 新票 → session dead。新件到期时间未知/已过期时无从比较，不拦。
func credentialOnDiskNewer(dir, uid string, newExpire int64) bool {
	if newExpire <= time.Now().Unix() {
		return false
	}
	path, err := authPath(dir, uid)
	if err != nil {
		return false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	a, err := auth.Parse(raw)
	if err != nil {
		return false
	}
	old := a.ExpiresAtValue()
	return old > newExpire && old > time.Now().Unix()
}

// accountImport 单条导入：body 是「回调链接」或「凭证 JSON」，裸文本直接判前缀。
//
// 与面板「添加账号」共用同一条管线 addCredential（**不换票**，见 credential_add.go）；条件是
// Token 必填，refreshToken 有就存、没有也照进——参考项目 add_account 的口径。
func (p *Panel) accountImport(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read body failed")
		return
	}
	trim := strings.TrimSpace(string(raw))
	if trim == "" {
		writeErr(w, http.StatusBadRequest, "请求体为空")
		return
	}
	var cred addCred
	if strings.HasPrefix(trim, "{") {
		a, perr := auth.Parse([]byte(trim))
		if perr != nil {
			writeErr(w, http.StatusBadRequest, "凭证 JSON 解析失败："+perr.Error())
			return
		}
		privKey, pubKey := a.DeviceKeys()
		devID, machID := a.DeviceIdent()
		// 原机设备身份必须原样带上：换了 device_id 或密钥对，之后拿这枚 refreshToken 换票就是 20403。
		cred = addCred{
			Token: a.JWT(), RefreshToken: a.RefreshTokenValue(), Expires: a.ExpiresAtValue(),
			UserID: a.UID, Label: a.Nickname, Host: a.ApiHost,
			DeviceID: devID, MachineID: machID, Priv: privKey, Pub: pubKey, Dev: a.DeviceDescValue(),
		}
	} else {
		cb, cerr := parseCallback(trim)
		if cerr != nil {
			writeErr(w, http.StatusBadRequest, "回调链接解析失败："+cerr.Error())
			return
		}
		cred = addCred{
			Token: cb.Access, RefreshToken: cb.Refresh, Expires: cb.Expires,
			UserID: cb.UID, Label: cb.Nickname, Host: cb.Host,
		}
	}
	// 已知 uid 才做「旧备份不覆盖」预检；未知 uid 由 addCredential 里那道「上游未确认不许
	// 覆盖更新凭证」的闸兜住。
	if cred.UserID != "" && credentialOnDiskNewer(p.authDirValue(), cred.UserID, cred.Expires) {
		log.Printf("panel: import skipped uid=%s（盘中凭证更新）", cred.UserID)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "action": "skipped_existing_newer", "uid": cred.UserID,
			"message": "盘中已有更新的凭证，未覆盖",
		})
		return
	}
	uid, nick, code, err := p.addCredential(cred)
	if err != nil {
		writeErr(w, code, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "action": "imported", "uid": uid, "nickname": nick})
}

// checkinStatus 批量签到状态（**只读**，只查 status 不 claim）：面板点「签到状态」时查一次。
func (p *Panel) checkinStatus(w http.ResponseWriter, r *http.Request) {
	type row struct {
		UID      string `json:"uid"`
		Nickname string `json:"nickname,omitempty"`
		Realm    string `json:"realm,omitempty"`
		Checked  bool   `json:"checked_in"`
		Credits  int64  `json:"credits,omitempty"`
		Enable   bool   `json:"enable"`
		Skipped  string `json:"skipped,omitempty"`
		Error    string `json:"error,omitempty"`
	}
	out := []row{}
	checked, unchecked, failed := 0, 0, 0
	for _, st := range p.cfg.Pool.List() {
		a := p.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			continue
		}
		rw := row{UID: st.UID, Nickname: st.Nickname, Realm: st.Realm}
		switch {
		case a.Realm() == auth.RealmIntl:
			rw.Skipped = "国际版没有签到接口"
		default:
			ci, credits, enable, err := p.cfg.Upstream.CheckinStatus(a)
			switch {
			case err != nil:
				rw.Error = publicErr(err)
				if p.banIfDead(st.UID, err) {
					rw.Error += bannedSuffix(true)
				}
				failed++
			default:
				rw.Checked, rw.Credits, rw.Enable = ci, credits, enable
				if ci {
					checked++
				} else {
					unchecked++
				}
			}
		}
		out = append(out, rw)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "checked": checked, "unchecked": unchecked, "failed": failed, "accounts": out,
	})
}
