// accounts_io.go 账号凭证的批量入口与出口：多格式解析、后台导入作业、多选批量操作、导出。
//
// 导入认三种真实备份形状（都来自上游客户端/别的面板导出）：
//  1. {"accounts":[{name,token,refreshToken,userId,phone,tokenExpiresAt,refreshExpiresAt}]}   ← 18-TR-*.txt
//  2. {"version":"1.4.2","savedAt":...,"accounts":[{token,refreshToken,userId,expiredAt(ms),clientId,...}]} ← pool.json
//  3. {"accountCount":N,"appVersion":...,"accounts":[{cloudIdeJwt:"Cloud-IDE-JWT eyJ...",refreshToken,jwtExp,userId,...}]} ← trae-accounts-*.json
//
// 另外兼容本仓自己的嵌套凭证（auth/account 两键，见 auth.Parse）、裸数组与单账号对象。
//
// 归一化只做「取字段 + 去前缀 + 时间换算」，换票/取用户信息/落盘/进池仍然全部复用
// completeLogin（与「添加账号」「粘贴导入」同一条管线），不另造一套。
package panel

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
	"traework2api/internal/scheduler"
	"traework2api/internal/upstream"
)

// ---------- 归一化 ----------

// credEntry 一条待导入凭证（字段已去掉各家前缀、时间已换成 Unix 秒）。
type credEntry struct {
	Source  string
	Name    string
	UID     string
	Realm   string // cn / intl / 空（空=按 host 或默认国内）
	Host    string // 国际版的 api host
	Refresh string
	Access  string
	Expires int64

	// 设备身份。refreshToken 只在**签发票的那台设备**上有效：device_id 与设备密钥对
	// 任何一项换了，上游换票就回 20403。老导出文件里没有这几项，那些号只能重登。
	DeviceID  string
	MachineID string
	Priv      string // 设备私钥 PEM（换票签名用）
	Pub       string // 设备公钥 PEM（DeviceInfo 里要报给上游）
	Dev       auth.DeviceDesc
}

// credFile 前端上传的一个文件。
type credFile struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

// accessPrefixes 备份里 accessToken 可能带的前缀（trae 桌面版导出的 cloudIdeJwt 就带）。
var accessPrefixes = []string{"Cloud-IDE-JWT ", "cloud-ide-jwt ", "Cloud-IDE-JWT", "Bearer ", "bearer "}

func stripAccessPrefix(s string) string {
	s = strings.TrimSpace(s)
	for _, p := range accessPrefixes {
		if strings.HasPrefix(s, p) {
			return strings.TrimSpace(strings.TrimPrefix(s, p))
		}
	}
	return s
}

// pickStr 在字段并集里按顺序取第一个非空字符串。
func pickStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch t := v.(type) {
		case string:
			if s := strings.TrimSpace(t); s != "" {
				return s
			}
		case float64:
			if t != 0 {
				return strconv.FormatInt(int64(t), 10)
			}
		case json.Number:
			return t.String()
		}
	}
	return ""
}

// pickTime 把各家不同的时间字段换算成 Unix 秒（0 = 未知）。
func pickTime(m map[string]any, keys ...string) int64 {
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		if t := toUnix(v); t > 0 {
			return t
		}
	}
	return 0
}

func toUnix(v any) int64 {
	switch t := v.(type) {
	case float64:
		return normUnix(int64(t))
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return normUnix(n)
		}
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return 0
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return normUnix(n)
		}
		// ISO8601：2026-12-10T12:31:18.000Z / 2026-12-01T00:14:12+08:00
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
			if ts, err := time.Parse(layout, s); err == nil {
				return ts.Unix()
			}
		}
	}
	return 0
}

// normUnix 毫秒/微秒/纳秒统一降成秒（备份里 expiredAt 是毫秒，jwtExp 是秒）。
func normUnix(n int64) int64 {
	switch {
	case n <= 0:
		return 0
	case n > 1e17: // 纳秒
		return n / 1e9
	case n > 1e14: // 微秒
		return n / 1e6
	case n > 1e12: // 毫秒
		return n / 1e3
	}
	return n
}

// realmOfHost host 属于国际域就返回 intl，否则空（交给默认国内）。
func realmOfHost(host string) (realm, apiHost string) {
	if host == "" {
		return "", ""
	}
	if d, h := intlHost(host); d != "" {
		return auth.RealmIntl, h
	}
	return "", ""
}

// entryFromMap 把一个账号对象归一化。
func entryFromMap(m map[string]any, source string) credEntry {
	e := credEntry{Source: source}
	e.Name = pickStr(m, "name", "screenName", "screen_name", "nickname", "nickName", "phone")
	e.UID = pickStr(m, "userId", "user_id", "uid", "userID", "UserID")
	e.Refresh = pickStr(m, "refreshToken", "refresh_token", "refresh", "RefreshToken")
	e.Access = stripAccessPrefix(pickStr(m, "token", "accessToken", "access_token", "cloudIdeJwt",
		"cloud_ide_jwt", "jwt", "access", "Token"))
	e.Expires = pickTime(m, "tokenExpiresAt", "expiresAt", "expires_at", "expiredAt", "expired_at",
		"jwtExp", "token_expire_at", "TokenExpireAt", "expire")
	fillEntryDevice(m, &e)
	// 地区：优先显式 host/apiHost，其次 region/userRegion/aiRegion 里的字面值。
	host := pickStr(m, "host", "apiHost", "api_host", "domain", "apiDomain")
	if r, h := realmOfHost(host); r != "" {
		e.Realm, e.Host = r, h
	} else if host != "" {
		e.Realm = auth.RealmCN
	}
	if e.Realm == "" {
		switch strings.ToLower(pickStr(m, "region", "userRegion", "aiRegion", "area")) {
		case "intl", "sg", "us", "global", "ai":
			e.Realm = auth.RealmIntl
		case "cn", "china", "0":
			e.Realm = auth.RealmCN
		}
	}
	if e.Realm == "" {
		// 没有任何地区线索时按国内版处理：国际版必须有显式 host/region 依据，
		// 猜错会把换票打到错的域上，而默认国内不会错（大多数凭证就是国内号）。
		e.Realm = auth.RealmCN
	}
	if e.Realm == auth.RealmIntl && e.Host == "" {
		e.Host = upstream.UgHostIntl
	}
	return e
}

// fillEntryDevice 从导入条目里抠出**原机身份**：device_id、machine_id、设备密钥对、设备描述。
//
// 同一件事各导出器写法不同：有的平铺在顶层，有的塞进 deviceKeys / device / deviceInfo 子对象，
// 两种都认。这里抠不全也没关系——`EnsureDeviceLocked` 会补，但补出来的密钥不是原机的，
// 换票会回 20403，所以能抠到多少算多少。
func fillEntryDevice(m map[string]any, e *credEntry) {
	read := func(mm map[string]any) {
		if e.DeviceID == "" {
			e.DeviceID = pickStr(mm, "deviceId", "device_id", "DeviceID")
		}
		if e.MachineID == "" {
			e.MachineID = pickStr(mm, "machineId", "machine_id", "MachineID")
		}
		if e.Priv == "" {
			e.Priv = pickStr(mm, "devicePrivateKey", "device_private_key", "privateKey",
				"privateKeyPem", "private_key_pem", "privateKeyPEM")
		}
		if e.Pub == "" {
			e.Pub = pickStr(mm, "devicePublicKey", "device_public_key", "publicKey",
				"publicKeyPem", "public_key_pem", "publicKeyPEM")
		}
		if e.Dev.Name == "" {
			e.Dev.Name = pickStr(mm, "deviceName", "device_name")
		}
		if e.Dev.Model == "" {
			e.Dev.Model = pickStr(mm, "deviceModel", "device_model")
		}
		if e.Dev.Brand == "" {
			e.Dev.Brand = pickStr(mm, "deviceBrand", "device_brand")
		}
		if e.Dev.CPU == "" {
			e.Dev.CPU = pickStr(mm, "deviceCpu", "deviceCPU", "device_cpu")
		}
		if e.Dev.OSInfo == "" {
			e.Dev.OSInfo = pickStr(mm, "osInfo", "osName", "os_info")
		}
		if e.Dev.OSVer == "" {
			e.Dev.OSVer = pickStr(mm, "osVersion", "os_version")
		}
	}
	read(m)
	for _, k := range []string{"deviceKeys", "device_keys", "device", "deviceInfo"} {
		if sub, ok := m[k].(map[string]any); ok {
			read(sub)
		}
	}
}

// unusableReason 判定一条凭证「导进来也只会一直报错」，返回给人看的原因。
//
// 判据按参考项目 add_account 的 token-only 口径：**有 Token 就能用**，refreshToken 可有可无。
// 原先是反的——只有 accessToken 的条目被挡（trae 桌面版导出的 cloudIdeJwt 正是这种），
// 于是测试账号里 4 个「只有 cloudIdeJwt」的号一个都进不来，而它们其实能正常签到查积分。
func unusableReason(e credEntry) string {
	if strings.TrimSpace(stripAccessPrefix(e.Access)) != "" {
		return ""
	}
	if strings.TrimSpace(e.Refresh) != "" {
		return "只有 refreshToken 没有 Token：加号不再用 refreshToken 换票，请贴 cloudIdeJwt"
	}
	return "既没有 Token 也没有 refreshToken"
}

// parseCredentialFile 把一个文件解析成若干条凭证，返回 entries 与「跳过原因」。
//
// 解析完统一过一遍可用性闸门（见 unusableReason），所有格式分支共用这一处判定。
func parseCredentialFile(name string, raw []byte) ([]credEntry, []string, error) {
	entries, skipped, err := parseCredentialFileRaw(name, raw)
	if err != nil {
		return nil, nil, err
	}
	keep := entries[:0]
	for _, e := range entries {
		if reason := unusableReason(e); reason != "" {
			skipped = append(skipped, e.Source+"（"+reason+"）")
			continue
		}
		keep = append(keep, e)
	}
	return keep, skipped, nil
}

func parseCredentialFileRaw(name string, raw []byte) ([]credEntry, []string, error) {
	text := strings.TrimSpace(string(raw))
	text = strings.TrimPrefix(text, "\ufeff")
	text = strings.TrimSpace(strings.TrimPrefix(text, "\xef\xbb\xbf"))
	if text == "" {
		return nil, nil, fmt.Errorf("文件为空")
	}

	// 裸数组：[{...},{...}]
	if strings.HasPrefix(text, "[") {
		var arr []map[string]any
		d := json.NewDecoder(strings.NewReader(text))
		d.UseNumber()
		if err := d.Decode(&arr); err != nil {
			return nil, nil, fmt.Errorf("JSON 数组解析失败：%v", err)
		}
		out := make([]credEntry, 0, len(arr))
		skipped := []string{}
		for i, m := range arr {
			e := entryFromMap(m, fmt.Sprintf("%s#%d", name, i+1))
			if e.Refresh == "" && e.Access == "" {
				skipped = append(skipped, e.Source+"（无 token/refreshToken）")
				continue
			}
			out = append(out, e)
		}
		return out, skipped, nil
	}
	if !strings.HasPrefix(text, "{") {
		return nil, nil, fmt.Errorf("不认识的格式（既不是 JSON 对象也不是数组）")
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &top); err != nil {
		return nil, nil, fmt.Errorf("JSON 解析失败：%v", err)
	}
	// 本仓嵌套形（auth + account 两键）：直接交给 auth.Parse，字段口径与落盘文件一致。
	if _, hasAuth := top["auth"]; hasAuth {
		a, err := auth.Parse([]byte(text))
		if err != nil {
			return nil, nil, fmt.Errorf("凭证解析失败：%v", err)
		}
		e := credEntry{
			Source: name, Name: a.Nickname, UID: a.UID,
			Refresh: a.RefreshTokenValue(), Access: a.JWT(), Expires: a.ExpiresAtValue(),
		}
		if a.Realm() == auth.RealmIntl {
			e.Realm, e.Host = auth.RealmIntl, a.ApiHost
		}
		if e.Refresh == "" && e.Access == "" {
			return nil, []string{name + "（无 token/refreshToken）"}, nil
		}
		return []credEntry{e}, nil, nil
	}
	// accounts 数组（三种备份都是这个形状）。
	if jr, ok := top["accounts"]; ok {
		var arr []map[string]any
		d := json.NewDecoder(strings.NewReader(string(jr)))
		d.UseNumber()
		if err := d.Decode(&arr); err != nil {
			return nil, nil, fmt.Errorf("accounts 不是数组：%v", err)
		}
		out := make([]credEntry, 0, len(arr))
		skipped := []string{}
		for i, m := range arr {
			src := fmt.Sprintf("%s#%d", name, i+1)
			var e credEntry
			if _, hasAuth := m["auth"]; hasAuth {
				// 数组元素本身是本仓嵌套形（导出 format=auths 的形状）：逐条走 auth.Parse。
				blob, _ := json.Marshal(m)
				if a, aerr := auth.Parse(blob); aerr == nil {
					e = credEntry{
						Source: src, Name: a.Nickname, UID: a.UID,
						Refresh: a.RefreshTokenValue(), Access: a.JWT(), Expires: a.ExpiresAtValue(),
					}
					if a.Realm() == auth.RealmIntl {
						e.Realm, e.Host = auth.RealmIntl, a.ApiHost
					}
				}
			} else {
				e = entryFromMap(m, src)
			}
			if e.Refresh == "" && e.Access == "" {
				skipped = append(skipped, e.Source+"（无 token/refreshToken）")
				continue
			}
			out = append(out, e)
		}
		return out, skipped, nil
	}
	// 单个账号对象。
	var single map[string]any
	d := json.NewDecoder(strings.NewReader(text))
	d.UseNumber()
	if err := d.Decode(&single); err != nil {
		return nil, nil, fmt.Errorf("JSON 解析失败：%v", err)
	}
	e := entryFromMap(single, name)
	if e.Refresh == "" && e.Access == "" {
		return nil, nil, fmt.Errorf("没有 refreshToken/token 字段")
	}
	return []credEntry{e}, nil, nil
}

// parseCredFiles 解析前端传上来的一批文件，顺带在批内去重（同一个 refreshToken 只留一条）。
func parseCredFiles(files []credFile) (entries []credEntry, skipped, errs []string) {
	entries = []credEntry{}
	skipped = []string{}
	errs = []string{}
	seen := map[string]bool{}
	for _, f := range files {
		name := strings.TrimSpace(f.Name)
		if name == "" {
			name = "粘贴内容"
		}
		list, skip, err := parseCredentialFile(name, []byte(f.Text))
		skipped = append(skipped, skip...)
		if err != nil {
			errs = append(errs, name+"："+err.Error())
			continue
		}
		for _, e := range list {
			key := e.Refresh
			if key == "" {
				key = e.Access
			}
			if seen[key] {
				skipped = append(skipped, e.Source+"（批内重复）")
				continue
			}
			seen[key] = true
			entries = append(entries, e)
		}
	}
	return entries, skipped, errs
}

// ---------- 后台导入作业 ----------

// importItem 单条进度（前端轮询直接渲染这张表）。
type importItem struct {
	Source string `json:"source"`
	Name   string `json:"name,omitempty"`
	UID    string `json:"uid,omitempty"`
	Realm  string `json:"realm,omitempty"`
	HasRT  bool   `json:"has_refresh"`
	// HasKey 表示条目带着原机设备密钥对：缺它这枚 refreshToken 换不动票（20403），
	// 预览里必须显形，否则用户会以为导入成功、结果每次签到都失败。
	HasKey   bool   `json:"has_device_key"`
	Expires  int64  `json:"expires_at,omitempty"`
	State    string `json:"state"`
	Action   string `json:"action,omitempty"`
	NewUID   string `json:"new_uid,omitempty"`
	Nickname string `json:"nickname,omitempty"`
	Error    string `json:"error,omitempty"`
}

// importJob 一次导入的作业快照。
type importJob struct {
	mu       sync.Mutex
	ID       string
	At       time.Time
	Finished time.Time
	Running  bool
	Total    int
	Done     int
	OK       int
	Skipped  int
	Failed   int
	Items    []importItem
}

func (j *importJob) snapshot() map[string]any {
	j.mu.Lock()
	defer j.mu.Unlock()
	items := make([]importItem, len(j.Items))
	copy(items, j.Items)
	out := map[string]any{
		"ok": true, "id": j.ID, "running": j.Running, "total": j.Total, "done": j.Done,
		"imported": j.OK, "skipped": j.Skipped, "failed": j.Failed, "items": items,
		"started_at": j.At.Unix(),
	}
	if !j.Finished.IsZero() {
		out["finished_at"] = j.Finished.Unix()
	}
	return out
}

// importOne 一条导入 → addCredential（落盘 → 进池），**不换票**。
//
// 与面板「添加账号」是同一条管线：Token 是主凭证，refreshToken 有就一起存、没有也照进
// （参考项目 add_account 同样只要求 token）。原机 device_id / machine_id / 设备密钥对原样带过去，
// 保住 refreshToken 之后的换票闭环——换了密钥上游会回 20403。
func (p *Panel) importOne(e credEntry) (uid, nick string, code int, err error) {
	host := e.Host
	if host == "" && e.Realm == auth.RealmIntl {
		host = upstream.UgHostIntl
	}
	return p.addCredential(addCred{
		Token: e.Access, RefreshToken: e.Refresh, UserID: e.UID, Label: e.Name,
		Realm: e.Realm, Host: host, Expires: e.Expires,
		DeviceID: e.DeviceID, MachineID: e.MachineID, Priv: e.Priv, Pub: e.Pub, Dev: e.Dev,
	})
}

// runImportJob 逐条串行导入（上游换票有风控，并发只会一起被拒）。
func (p *Panel) runImportJob(job *importJob, entries []credEntry) {
	defer func() {
		job.mu.Lock()
		job.Running = false
		job.Finished = time.Now()
		job.mu.Unlock()
	}()
	for i := range entries {
		e := entries[i]
		job.mu.Lock()
		job.Items[i].State = "running"
		job.mu.Unlock()
		// 盘上已有更新且未过期的凭证：不覆盖（与单条导入同一道闸）。
		if e.UID != "" && credentialOnDiskNewer(p.authDirValue(), e.UID, e.Expires) {
			job.mu.Lock()
			job.Items[i].State = "skipped"
			job.Items[i].Action = "skipped_existing_newer"
			job.Items[i].Error = "盘中已有更新的凭证，未覆盖"
			job.Skipped++
			job.Done++
			job.mu.Unlock()
			continue
		}
		uid, nick, _, err := p.importOne(e)
		job.mu.Lock()
		job.Done++
		if err != nil {
			job.Items[i].State = "failed"
			job.Items[i].Error = publicErr(err)
			job.Failed++
			job.mu.Unlock()
			log.Printf("panel: import failed source=%s: %v", e.Source, err)
			continue
		}
		job.Items[i].State = "ok"
		job.Items[i].Action = "imported"
		job.Items[i].NewUID = uid
		job.Items[i].Nickname = nick
		job.OK++
		job.mu.Unlock()
	}
	job.mu.Lock()
	total, okN, skipN, failN := job.Total, job.OK, job.Skipped, job.Failed
	job.mu.Unlock()
	log.Printf("panel: import job %s done total=%d ok=%d skipped=%d failed=%d",
		job.ID, total, okN, skipN, failN)
}

// ---------- HTTP：解析预览 / 起作业 / 查进度 ----------

// readCredFiles 收前端的一批文件（或一段粘贴文本），上限 8MB。
func readCredFiles(w http.ResponseWriter, r *http.Request) ([]credFile, bool) {
	var req struct {
		Files []credFile `json:"files"`
		Text  string     `json:"text"`
		Name  string     `json:"name"`
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "读取请求体失败")
		return nil, false
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		writeErr(w, http.StatusBadRequest, "请求体为空")
		return nil, false
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return nil, false
	}
	files := req.Files
	if len(files) == 0 && strings.TrimSpace(req.Text) != "" {
		name := strings.TrimSpace(req.Name)
		if name == "" {
			name = "粘贴内容"
		}
		files = []credFile{{Name: name, Text: req.Text}}
	}
	if len(files) == 0 {
		writeErr(w, http.StatusBadRequest, "没有收到文件内容")
		return nil, false
	}
	if len(files) > 50 {
		writeErr(w, http.StatusBadRequest, "一次最多 50 个文件")
		return nil, false
	}
	return files, true
}

// accountImportParse 只解析不回上游：前端选完文件先给一张「认出多少号」的预览表。
func (p *Panel) accountImportParse(w http.ResponseWriter, r *http.Request) {
	files, ok := readCredFiles(w, r)
	if !ok {
		return
	}
	entries, skipped, errs := parseCredFiles(files)
	items := make([]importItem, 0, len(entries))
	for _, e := range entries {
		items = append(items, importItem{
			Source: e.Source, Name: e.Name, UID: e.UID, Realm: e.Realm,
			HasRT: e.Refresh != "", HasKey: e.Priv != "", Expires: e.Expires, State: "pending",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "count": len(items), "items": items,
		"skipped": skipped, "errors": errs,
	})
}

// accountImportRun 起一个后台导入作业并立刻返回 id（前端轮询进度）。
func (p *Panel) accountImportRun(w http.ResponseWriter, r *http.Request) {
	files, ok := readCredFiles(w, r)
	if !ok {
		return
	}
	if p.cfg.Upstream == nil || p.cfg.Pool == nil {
		writeErr(w, http.StatusServiceUnavailable, "上游或账号池不可用")
		return
	}
	entries, skipped, errs := parseCredFiles(files)
	if len(entries) == 0 {
		msg := "没有解析出任何凭证"
		if len(errs) > 0 {
			msg += "：" + strings.Join(errs, "；")
		}
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	id, err := randHex(8)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "random failed")
		return
	}
	items := make([]importItem, 0, len(entries))
	for _, e := range entries {
		items = append(items, importItem{
			Source: e.Source, Name: e.Name, UID: e.UID, Realm: e.Realm,
			HasRT: e.Refresh != "", HasKey: e.Priv != "", Expires: e.Expires, State: "pending",
		})
	}
	job := &importJob{ID: id, At: time.Now(), Running: true, Total: len(entries), Items: items}
	p.importMu.Lock()
	if p.imports == nil {
		p.imports = map[string]*importJob{}
	}
	// 作业表只留最近 20 个，避免长时间运行的进程攒住旧结果。
	if len(p.imports) >= 20 {
		ids := make([]string, 0, len(p.imports))
		for k := range p.imports {
			ids = append(ids, k)
		}
		sort.Strings(ids)
		for _, k := range ids[:len(p.imports)-19] {
			delete(p.imports, k)
		}
	}
	p.imports[id] = job
	p.importMu.Unlock()
	go p.runImportJob(job, entries)
	log.Printf("panel: import job %s started total=%d", id, len(entries))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "id": id, "total": len(entries),
		"skipped": skipped, "errors": errs,
	})
}

// importJobStatus 轮询作业进度。
func (p *Panel) importJobStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p.importMu.Lock()
	job := p.imports[id]
	p.importMu.Unlock()
	if job == nil {
		writeErr(w, http.StatusNotFound, "作业不存在或已过期")
		return
	}
	writeJSON(w, http.StatusOK, job.snapshot())
}

// ---------- 多选批量操作 ----------

// accountsBatch 多选批量动作：一次请求处理一批 uid，逐条回结果（单条失败不影响其余）。
func (p *Panel) accountsBatch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Op   string   `json:"op"`
		UIDs []string `json:"uids"`
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "读取请求体失败")
		return
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	op := strings.TrimSpace(req.Op)
	if op == "" {
		writeErr(w, http.StatusBadRequest, "缺少 op")
		return
	}
	if len(req.UIDs) == 0 {
		writeErr(w, http.StatusBadRequest, "没有选中账号")
		return
	}
	if len(req.UIDs) > 500 {
		writeErr(w, http.StatusBadRequest, "一次最多 500 个账号")
		return
	}
	if p.cfg.Pool == nil {
		writeErr(w, http.StatusServiceUnavailable, "账号池不可用")
		return
	}
	type result struct {
		UID    string `json:"uid"`
		OK     bool   `json:"ok"`
		Action string `json:"action,omitempty"`
		Error  string `json:"error,omitempty"`
	}
	results := make([]result, 0, len(req.UIDs))
	okCount, failCount := 0, 0
	for _, uid := range req.UIDs {
		if !validUID(uid) {
			results = append(results, result{UID: uid, Error: "非法 uid"})
			failCount++
			continue
		}
		var err error
		action := op
		switch op {
		case "disable":
			if _, exists := p.cfg.Pool.Status(uid); !exists {
				err = scheduler.ErrNotFound
				break
			}
			p.cfg.Pool.Disable(uid, "disabled from panel (batch)")
		case "enable":
			if _, exists := p.cfg.Pool.Status(uid); !exists {
				err = scheduler.ErrNotFound
				break
			}
			if !p.cfg.Pool.Enable(uid) {
				err = scheduler.ErrNotFound
			}
		case "pause":
			if !p.cfg.Pool.Pause(uid, "paused from panel (batch)") {
				err = scheduler.ErrNotFound
			}
		case "unpause":
			if !p.cfg.Pool.Unpause(uid) {
				err = scheduler.ErrNotFound
			}
		case "clear-cooldown":
			if !p.cfg.Pool.ClearCooldown(uid) {
				action = "noop"
			}
		case "rotate-device":
			err = p.rotateDevice(uid)
		case "refresh":
			a := p.cfg.Pool.AuthByUID(uid)
			if a == nil {
				err = scheduler.ErrNotFound
				break
			}
			// 与单号按钮同一实现（token-first：换票失败但 Token 仍有效时不算失败）。
			if _, err = p.refreshCredential(uid, a); err != nil {
				// 凭证级失败（401/20403/Token 也不认）不再留着重试：立即下线。
				p.banIfDead(uid, err)
				break
			}
			if serr := a.SaveAtomic(); serr != nil {
				err = errors.New("换到新票但落盘失败")
			} else {
				p.cfg.Pool.ClearSessionDead(uid)
			}
		case "balance":
			err = p.refreshBalance(uid)
		case "checkin":
			if p.cfg.Scheduler == nil {
				err = errors.New("调度器不可用")
				break
			}
			var res scheduler.CheckinResult
			res, err = p.cfg.Scheduler.CheckinUID(uid)
			if err == nil {
				action = "checkin:" + res.Status
			}
		case "remove":
			path, perr := authPath(p.authDirValue(), uid)
			if perr != nil {
				err = errors.New("bad uid")
				break
			}
			if _, found := p.cfg.Pool.Remove(uid); !found {
				if _, statErr := os.Stat(path); statErr != nil {
					err = scheduler.ErrNotFound
					break
				}
			}
			if rerr := os.Remove(path); rerr != nil && !os.IsNotExist(rerr) {
				err = errors.New("删除凭证文件失败")
			}
		default:
			writeErr(w, http.StatusBadRequest, "不支持的 op："+op)
			return
		}
		if err != nil {
			results = append(results, result{UID: uid, Error: publicErr(err)})
			failCount++
			continue
		}
		results = append(results, result{UID: uid, OK: true, Action: action})
		okCount++
	}
	log.Printf("panel: batch op=%s total=%d ok=%d failed=%d", op, len(req.UIDs), okCount, failCount)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "op": op, "total": len(req.UIDs),
		"succ": okCount, "failed": failCount, "results": results,
	})
}

// ---------- 导出 ----------

// exportAccount 导出一条账号（含明文凭证，只有面板鉴权后能拿到）。
type exportAccount struct {
	st   pool.Status
	a    *auth.Auth
	seed int64
}

func (p *Panel) collectExport(uids []string) []exportAccount {
	out := []exportAccount{}
	if p.cfg.Pool == nil {
		return out
	}
	pick := map[string]bool{}
	for _, u := range uids {
		pick[u] = true
	}
	for _, st := range p.cfg.Pool.List() {
		if len(pick) > 0 && !pick[st.UID] {
			continue
		}
		a := p.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			continue
		}
		out = append(out, exportAccount{st: st, a: a, seed: a.DeviceSeedValue()})
	}
	return out
}

// accountsExport 导出凭证 JSON，形状可再次被本面板导入（四种格式任选）。
func (p *Panel) accountsExport(w http.ResponseWriter, r *http.Request) {
	format := r.URL.Query().Get("format")
	if format == "" {
		format = "pool"
	}
	var uids []string
	for _, u := range strings.Split(r.URL.Query().Get("uids"), ",") {
		if u = strings.TrimSpace(u); u != "" && validUID(u) {
			uids = append(uids, u)
		}
	}
	items := p.collectExport(uids)
	if len(items) == 0 {
		writeErr(w, http.StatusNotFound, "没有可导出的账号")
		return
	}
	now := time.Now()
	stamp := now.Format("20060102-150405")
	accounts := make([]map[string]any, 0, len(items))
	var doc map[string]any
	switch format {
	case "pool":
		for _, it := range items {
			priv, pub := it.a.DeviceKeys()
			accounts = append(accounts, map[string]any{
				"token":            it.a.JWT(),
				"refreshToken":     it.a.RefreshTokenValue(),
				"userId":           it.st.UID,
				"enabled":          !it.st.Disabled,
				"clientId":         p.clientID(),
				"expiredAt":        it.a.ExpiresAtValue() * 1000,
				"refreshExpiredAt": nil,
				"phone":            it.st.Nickname,
				"screenName":       it.st.Nickname,
				"machineCode":      it.a.MachineID,
				"credits":          it.st.Credits,
				"creditsUsed":      it.st.CreditsTotal - it.st.Credits,
				"creditsLimit":     it.st.CreditsTotal,
				"region":           it.st.Realm,
				"host":             it.a.ApiHost,
				"deviceId":         it.a.DeviceID,
				"deviceKeys":       map[string]any{"privateKey": priv, "publicKey": pub},
				"_meta": map[string]any{
					"note":       "从 trae2api 面板导出",
					"importedAt": now.Format("2006-01-02 15:04:05"),
				},
			})
		}
		doc = map[string]any{
			"version": "1.4.2", "savedAt": now.Format("15:04:05"),
			"exportedAt": now.Format(time.RFC3339), "accounts": accounts,
		}
	case "trae":
		for _, it := range items {
			exp := it.a.ExpiresAtValue()
			priv, pub := it.a.DeviceKeys()
			dev := it.a.DeviceDescValue()
			accounts = append(accounts, map[string]any{
				"name":            it.st.Nickname,
				"userId":          it.st.UID,
				"cloudIdeJwt":     "Cloud-IDE-JWT " + it.a.JWT(),
				"refreshToken":    it.a.RefreshTokenValue(),
				"hasRefreshToken": it.a.RefreshTokenValue() != "",
				"jwtExp":          exp,
				"jwtExpHours":     hoursUntil(exp),
				"jwtSource":       "panel",
				"deviceId":        it.a.DeviceID,
				"deviceIdMasked":  nil,
				// 换票闭环：这几项缺任何一项，导回来的文件都换不动票。
				"machineId":        it.a.MachineID,
				"deviceKeys":       map[string]any{"privateKey": priv, "publicKey": pub},
				"deviceName":       dev.Name,
				"deviceModel":      dev.Model,
				"deviceBrand":      dev.Brand,
				"deviceCpu":        dev.CPU,
				"osInfo":           dev.OSInfo,
				"osVersion":        dev.OSVer,
				"domain":           it.a.Domain,
				"apiHost":          it.a.ApiHost,
				"balance":          it.st.Credits,
				"remainingCredits": it.st.Credits,
				"creditsExpireAt":  it.st.Expire,
				"cooldownType":     coolType(it.st),
				"cooldownReason":   it.st.Reason,
				"cooldownUntil":    cooldownUntil(it.st),
				"tags":             []string{},
				"addedAt":          now.Format("2006-01-02 15:04:05"),
				"checkedToday":     false,
				"jwtAutoRefresh":   false,
			})
		}
		doc = map[string]any{
			"accountCount": len(accounts), "appVersion": p.cfg.Version,
			"exportedAt": now.Format(time.RFC3339), "groups": []any{},
			"accounts": accounts,
		}
	case "simple":
		for _, it := range items {
			accounts = append(accounts, map[string]any{
				"name":             it.st.Nickname,
				"token":            it.a.JWT(),
				"refreshToken":     it.a.RefreshTokenValue(),
				"enabled":          !it.st.Disabled,
				"userId":           it.st.UID,
				"phone":            it.st.Nickname,
				"tokenExpiresAt":   isoOrNil(it.a.ExpiresAtValue()),
				"refreshExpiresAt": nil,
				"domain":           it.a.Domain,
				"apiHost":          it.a.ApiHost,
			})
		}
		doc = map[string]any{"accounts": accounts}
	case "auths":
		// 本仓原生形状：每个账号一份 {auth:{...},account:{...}}，可直接喂 auth.Parse。
		inner := make([]map[string]any, 0, len(items))
		for _, it := range items {
			inner = append(inner, map[string]any{
				"auth": map[string]any{
					"accessToken": it.a.JWT(), "refreshToken": it.a.RefreshTokenValue(),
					"expiresAt": it.a.ExpiresAtValue(), "domain": it.a.Domain, "apiHost": it.a.ApiHost,
					"machineId": it.a.MachineID, "deviceId": it.a.DeviceID, "deviceSeed": it.seed,
				},
				"account": map[string]any{
					"uid": it.st.UID, "enterpriseId": it.a.EnterpriseID, "nickname": it.st.Nickname,
				},
			})
		}
		doc = map[string]any{"accounts": inner}
	default:
		writeErr(w, http.StatusBadRequest, "未知导出格式："+format)
		return
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "生成导出内容失败")
		return
	}
	log.Printf("panel: export format=%s accounts=%d", format, len(items))
	name := "trae-accounts-" + format + "-" + stamp + ".json"
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+name+"\"")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func hoursUntil(unix int64) int64 {
	if unix <= 0 {
		return 0
	}
	h := (unix - time.Now().Unix()) / 3600
	if h < 0 {
		return 0
	}
	return h
}

func coolType(st pool.Status) any {
	if st.Cooling {
		return st.Reason
	}
	return nil
}

func cooldownUntil(st pool.Status) int64 {
	if st.Cooling && !st.Until.IsZero() {
		return st.Until.Unix()
	}
	return 0
}

func isoOrNil(unix int64) any {
	if unix <= 0 {
		return nil
	}
	return time.Unix(unix, 0).UTC().Format("2006-01-02T15:04:05.000Z")
}
