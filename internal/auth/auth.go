// Package auth 解析 TRAE SOLO auth 文件（嵌套形：auth + account），
// 提供原子写回与目录扫描。
package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"traework2api/internal/safefile"
)

// validCredFile 判断一份凭证文件内容是否可用（LoadDir 与 SaveAtomic 共用同一口径）。
func validCredFile(b []byte) bool { _, err := Parse(b); return err == nil }

// Auth 归一化后的账号凭证。
//
// 并发模型：mu 保护可变字段（AccessToken/RefreshToken/ExpiresAt），
// 写路径（upstream.RefreshToken）持写锁整段执行 ExchangeToken；
// 读路径（NeedsRefresh/JWT/RefreshTokenValue）持读锁读取快照，
// 杜绝与写并发时的数据竞争（-race 实测确认）。
// 其余字段（Domain/ApiHost/MachineID/DeviceID/UID/...）加载后不变，直接读。
type Auth struct {
	mu sync.RWMutex

	AccessToken  string // Cloud-IDE-JWT 头用
	RefreshToken string // 每次 ExchangeToken 轮换
	// dropRefreshOnSave 只在**本次落盘**生效：DropRefreshToken 置位后，保存时不许从盘上
	// 把刚扔掉的 refreshToken 补回来（见 DropRefreshToken 与 adoptDiskSecretsLocked）。
	dropRefreshOnSave bool
	ExpiresAt         int64  // Unix 秒（accessToken 过期时刻）
	Domain            string // "trae.cn"
	ApiHost           string // "https://api.trae.com.cn"（ExchangeToken host）
	MachineID         string // x-machine-id
	DeviceID          string // x-device-id
	// DeviceSeed ug 族（签到/积分）伪设备指纹的种子：0 = 按 uid 派生的原始身份，
	// 非 0 = 换过指纹（把种子拌进派生输入）。★ 与 DeviceID 不是一回事：DeviceID 是登录
	// 时拿到的客户端设备号（对话路径用），ug 族用的是这里派生的那套。
	DeviceSeed int64
	// DevicePrivateKey / DevicePublicKey 是**换票用的设备密钥对**（EC P-256，PKCS8 / SPKI PEM）。
	// 客户端 1.107.x 起 ExchangeToken 要 DeviceProof，上游把 refreshToken 绑在这套设备上：
	// 换密钥或换 device_id 一律 20403 Token device not match（实测）。所以它与 RefreshToken
	// 必须同生共死——登录时生成、每次换票复用、随凭证一起落盘和导出。
	// ★ 与 DeviceSeed 不是一回事：DeviceSeed 是 ug 族（签到/积分）的伪指纹种子。
	DevicePrivateKey string
	DevicePublicKey  string
	DeviceName       string // DeviceName：Windows 下是 net user 的 Full Name
	DeviceModel      string // DeviceModel：BIOS SystemProductName
	DeviceBrand      string // DeviceBrand：BIOS SystemManufacturer
	DeviceCPU        string // DeviceCPU：ProcessorNameString
	OSInfo           string // OSInfo："Windows 11"
	OSVersion        string // OSVersion：注册表 ProductName
	UID              string
	EnterpriseID     string
	Nickname         string
	FilePath         string // 落盘路径；refresh 后原子写回
}

// Lock 供同进程内其他包（upstream.RefreshToken）在改写 Auth 字段期间加写锁。
func (a *Auth) Lock() { a.mu.Lock() }

// Unlock 释放 a.Lock 获取的写锁。
func (a *Auth) Unlock() { a.mu.Unlock() }

// RLock 供读路径持有读锁（与写锁互斥，读读不互斥）。
func (a *Auth) RLock() { a.mu.RLock() }

// RUnlock 释放 a.RLock 获取的读锁。
func (a *Auth) RUnlock() { a.mu.RUnlock() }

// JWT 返回当前 accessToken 的读锁快照，防与 RefreshToken 写并发竞态。
func (a *Auth) JWT() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	// 上游发的是裸 JWT，但各种导出文件爱加 "Cloud-IDE-JWT "/"Bearer " 前缀，
	// 直接塞进 Authorization 头会变成 "Bearer Cloud-IDE-JWT eyJ..." 被拒，一律剥掉。
	return stripTokenPrefix(a.AccessToken)
}

// 地区（realm）：国内版与国际版是同一套 API 的两套域 + 两套身份版本组。
const (
	RealmCN   = "cn"
	RealmIntl = "intl"
)

// knownHostDomains 国际版已知域。判据必须按**域名边界**匹配：用 strings.Contains 时
// `https://trae.ai.attacker.com` 也过关，而这个 host 会被写进 a.ApiHost 当换票/取用户
// 信息的基址——真实 token 就发到那台机器上了（面板密钥泄露即全号外泄）。
var knownHostDomains = []string{"trae.ai", "byteintlapi.com"}

// IsKnownHostDomain 判断 s（URL 或裸 host，可带端口）是否落在国际版已知域里。
func IsKnownHostDomain(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s // 回调里的 host 参数可能不带 scheme
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	for _, d := range knownHostDomains {
		if h == d || strings.HasSuffix(h, "."+d) {
			return true
		}
	}
	return false
}

// Realm 从凭证自带的 Domain/ApiHost 判地区。老 auth 文件没有这两个字段（或写成
// trae.cn 口径）一律按国内版；国际版是登录回调里的 host 参数写进来的。
func (a *Auth) Realm() string {
	if IsKnownHostDomain(a.Domain) || IsKnownHostDomain(a.ApiHost) {
		return RealmIntl
	}
	return RealmCN
}

// RefreshTokenValue 返回当前 refreshToken 的读锁快照，防与 RefreshToken 写并发竞态。
func (a *Auth) RefreshTokenValue() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.RefreshToken
}

// DeviceSeedValue 读 ug 族设备指纹种子（同 JWT/RefreshTokenValue 的读锁口径）。
func (a *Auth) DeviceSeedValue() int64 {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.DeviceSeed
}

// SetDeviceSeed 换一套 ug 族设备指纹（调用方负责随后 SaveAtomic 落盘）。
func (a *Auth) SetDeviceSeed(seed int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.DeviceSeed = seed
}

// DeviceDescValue 取换票用的设备描述；空字段一律用真机兜底。
// DeviceInfo 要求 12 项齐全，缺一项就会被判设备不一致，所以这一层不做「空就空着」。
func (a *Auth) DeviceDescValue() DeviceDesc {
	host := HostDeviceDesc()
	return DeviceDesc{
		Name:   firstNonEmpty(a.DeviceName, host.Name),
		Model:  firstNonEmpty(a.DeviceModel, host.Model),
		Brand:  firstNonEmpty(a.DeviceBrand, host.Brand),
		CPU:    firstNonEmpty(a.DeviceCPU, host.CPU),
		OSInfo: firstNonEmpty(a.OSInfo, host.OSInfo),
		OSVer:  firstNonEmpty(a.OSVersion, host.OSVer),
	}
}

// EnsureDeviceLocked 保证账号带齐换票所需的设备身份：device_id / machine_id / 密钥对 /
// 设备描述。缺什么补什么，已有的**绝不覆盖**（换了就等于把 refreshToken 作废）。
// 调用方必须已持有 a.mu（RefreshToken 全程持写锁），并负责随后 SaveAtomic 落盘。
func (a *Auth) EnsureDeviceLocked() error {
	if strings.TrimSpace(a.DeviceID) == "" {
		a.DeviceID = NewDeviceID()
	}
	if strings.TrimSpace(a.MachineID) == "" {
		m, err := NewNonce(16)
		if err != nil {
			return err
		}
		a.MachineID = m
	}
	if strings.TrimSpace(a.DevicePrivateKey) == "" || strings.TrimSpace(a.DevicePublicKey) == "" {
		if strings.TrimSpace(a.DevicePrivateKey) != "" {
			// 只有私钥（别处导出经常只留私钥）：公钥从私钥推出来，别重新生成把私钥换掉。
			pub, err := PublicKeyPEMFromPrivate(a.DevicePrivateKey)
			if err != nil {
				// 私钥是坏的（不是合法 PEM/PKCS8/SEC1）：它本来也签不出能过校验的 proof，
				// 留着只会让每次换票都 20403，不如换成新的一对，走「重新登录」那条路。
				priv2, pub2, genErr := GenerateDeviceKeyPair()
				if genErr != nil {
					return genErr
				}
				a.DevicePrivateKey, a.DevicePublicKey = priv2, pub2
			} else {
				a.DevicePublicKey = pub
			}
		} else {
			priv, pub, err := GenerateDeviceKeyPair()
			if err != nil {
				return err
			}
			a.DevicePrivateKey, a.DevicePublicKey = priv, pub
		}
	}
	host := HostDeviceDesc()
	if a.DeviceName == "" {
		a.DeviceName = host.Name
	}
	if a.DeviceModel == "" {
		a.DeviceModel = host.Model
	}
	if a.DeviceBrand == "" {
		a.DeviceBrand = host.Brand
	}
	if a.DeviceCPU == "" {
		a.DeviceCPU = host.CPU
	}
	if a.OSInfo == "" {
		a.OSInfo = host.OSInfo
	}
	if a.OSVersion == "" {
		a.OSVersion = host.OSVer
	}
	return nil
}

// DeviceKeys 读设备密钥对（换票签名 + DeviceInfo 用），没有则空串。
// 导出账号时必须带上这两把钥匙：只导 refreshToken 的话，导回去也换不动票（20403）。
func (a *Auth) DeviceKeys() (priv, pub string) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.DevicePrivateKey, a.DevicePublicKey
}

// DeviceIdent 读换票复用的机器标识。
func (a *Auth) DeviceIdent() (deviceID, machineID string) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.DeviceID, a.MachineID
}

// ExpiresAtValue 读 accessToken 到期时刻（Unix 秒），同 JWT 的读锁口径（面板「Token 到期」列）。
func (a *Auth) ExpiresAtValue() int64 {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.ExpiresAt
}

// NeedsRefresh 报告 token 是否将在 within 内过期（或已过期/无 expiry）。
func (a *Auth) NeedsRefresh(within time.Duration) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.NeedsRefreshLocked(within)
}

// NeedsRefreshLocked 是 NeedsRefresh 的持锁内部版本；调用方必须已持有 a.mu（读或写锁）。
func (a *Auth) NeedsRefreshLocked(within time.Duration) bool {
	if a.ExpiresAt <= 0 {
		return true
	}
	return time.Now().Add(within).Unix() >= a.ExpiresAt
}

// parseNested 兼容现有 trae-*.json 嵌套形：
//
//	{"account":{...},"auth":{...}}
func parseNested(raw []byte) (*Auth, error) {
	var n struct {
		Auth struct {
			AccessToken  string `json:"accessToken"`
			RefreshToken string `json:"refreshToken"`
			ExpiresAt    int64  `json:"expiresAt"`
			Domain       string `json:"domain"`
			ApiHost      string `json:"apiHost"`
			MachineID    string `json:"machineId"`
			DeviceID     string `json:"deviceId"`
			DeviceSeed   int64  `json:"deviceSeed"`
			// 设备身份（新版换票必需）；键名与本包写回的一致，别处导出用别名见 fillDeviceFromJSON。
			DevicePrivateKey string `json:"devicePrivateKey"`
			DevicePublicKey  string `json:"devicePublicKey"`
			DeviceName       string `json:"deviceName"`
			DeviceModel      string `json:"deviceModel"`
			DeviceBrand      string `json:"deviceBrand"`
			DeviceCPU        string `json:"deviceCpu"`
			OSInfo           string `json:"osInfo"`
			OSVersion        string `json:"osVersion"`
		} `json:"auth"`
		Account struct {
			UID          string `json:"uid"`
			EnterpriseID string `json:"enterpriseId"`
			Nickname     string `json:"nickname"`
		} `json:"account"`
	}
	if err := json.Unmarshal(raw, &n); err != nil {
		return nil, fmt.Errorf("storage_parse_error: %w", err)
	}
	return &Auth{
		AccessToken:      n.Auth.AccessToken,
		RefreshToken:     n.Auth.RefreshToken,
		ExpiresAt:        n.Auth.ExpiresAt,
		Domain:           n.Auth.Domain,
		ApiHost:          n.Auth.ApiHost,
		MachineID:        n.Auth.MachineID,
		DeviceID:         n.Auth.DeviceID,
		DeviceSeed:       n.Auth.DeviceSeed,
		DevicePrivateKey: n.Auth.DevicePrivateKey,
		DevicePublicKey:  n.Auth.DevicePublicKey,
		DeviceName:       n.Auth.DeviceName,
		DeviceModel:      n.Auth.DeviceModel,
		DeviceBrand:      n.Auth.DeviceBrand,
		DeviceCPU:        n.Auth.DeviceCPU,
		OSInfo:           n.Auth.OSInfo,
		OSVersion:        n.Auth.OSVersion,
		UID:              n.Account.UID,
		EnterpriseID:     n.Account.EnterpriseID,
		Nickname:         n.Account.Nickname,
	}, nil
}

// parseFlat 兼容扁平形（CPA 面板手建等）：
//
//	{"accessToken":...,"uid":...,"machineId":...,"deviceId":...}
func parseFlat(raw []byte) (*Auth, error) {
	var f struct {
		AccessToken      string `json:"accessToken"`
		RefreshToken     string `json:"refreshToken"`
		ExpiresAt        int64  `json:"expiresAt"`
		Domain           string `json:"domain"`
		ApiHost          string `json:"apiHost"`
		MachineID        string `json:"machineId"`
		DeviceID         string `json:"deviceId"`
		DeviceSeed       int64  `json:"deviceSeed"`
		DevicePrivateKey string `json:"devicePrivateKey"`
		DevicePublicKey  string `json:"devicePublicKey"`
		DeviceName       string `json:"deviceName"`
		DeviceModel      string `json:"deviceModel"`
		DeviceBrand      string `json:"deviceBrand"`
		DeviceCPU        string `json:"deviceCpu"`
		OSInfo           string `json:"osInfo"`
		OSVersion        string `json:"osVersion"`
		UID              string `json:"uid"`
		EnterpriseID     string `json:"enterpriseId"`
		Nickname         string `json:"nickname"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("storage_parse_error: %w", err)
	}
	return &Auth{
		AccessToken:      f.AccessToken,
		RefreshToken:     f.RefreshToken,
		ExpiresAt:        f.ExpiresAt,
		Domain:           f.Domain,
		ApiHost:          f.ApiHost,
		MachineID:        f.MachineID,
		DeviceID:         f.DeviceID,
		DeviceSeed:       f.DeviceSeed,
		DevicePrivateKey: f.DevicePrivateKey,
		DevicePublicKey:  f.DevicePublicKey,
		DeviceName:       f.DeviceName,
		DeviceModel:      f.DeviceModel,
		DeviceBrand:      f.DeviceBrand,
		DeviceCPU:        f.DeviceCPU,
		OSInfo:           f.OSInfo,
		OSVersion:        f.OSVersion,
		UID:              f.UID,
		EnterpriseID:     f.EnterpriseID,
		Nickname:         f.Nickname,
	}, nil
}

// Parse 兼容两种磁盘形态：
//
//	嵌套形 {"auth":{...},"account":{...}}  （登录脚本产出，现有 trae-*.json）
//	扁平形 {"accessToken":...,"uid":...}   （手建）
func Parse(raw []byte) (*Auth, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("empty auth storage")
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, fmt.Errorf("storage_parse_error: %w", err)
	}
	var (
		a   *Auth
		err error
	)
	if _, nested := probe["auth"]; nested {
		a, err = parseNested(raw)
	} else {
		a, err = parseFlat(raw)
	}
	if err != nil {
		return nil, err
	}
	// 设备身份的键名各家导出不统一（devicePrivateKey / privateKey / privateKeyPem /
	// deviceKeys:{...} 都见过）。只补**空**字段，解析时不做任何推断或生成——
	// 生成要留给 EnsureDeviceLocked，因为乱生成密钥会把 refreshToken 直接作废。
	section := map[string]json.RawMessage(probe)
	if rawAuth, ok := probe["auth"]; ok {
		var inner map[string]json.RawMessage
		if json.Unmarshal(rawAuth, &inner) == nil {
			section = inner
		}
	}
	a.fillDeviceFromJSON(section)
	// 本包只认 refreshToken 这一个键名，别处导出的文件可能是 refresh_token / refresh / rt。
	// 少了这一步，解析出来的账号 refreshToken 为空 —— 面板上明明能看到票，签到却报
	// "no refreshToken"（而且一旦 SaveAtomic，盘上那份票还会被空值覆盖掉）。
	if strings.TrimSpace(a.RefreshToken) == "" {
		a.RefreshToken = rawString(section, "refreshToken", "refresh_token", "refresh", "rt", "RefreshToken")
	}
	if strings.TrimSpace(a.AccessToken) == "" {
		a.AccessToken = stripTokenPrefix(rawString(section, "accessToken", "access_token", "token", "jwt", "cloudIdeJwt"))
	}
	if strings.TrimSpace(a.MachineID) == "" {
		a.MachineID = rawString(section, "machineId", "machine_id")
	}
	if strings.TrimSpace(a.DeviceID) == "" {
		a.DeviceID = rawString(section, "deviceId", "device_id")
	}
	// 只含 refreshToken 的文件同样是可用账号：签到/保活会用它换回 access token。
	// 两个都没有才判无效——否则这种账号会被静默丢掉，面板上凭空少一个号。
	if strings.TrimSpace(a.AccessToken) == "" && strings.TrimSpace(a.RefreshToken) == "" {
		return nil, fmt.Errorf("parse_error: missing accessToken and refreshToken")
	}
	return a, nil
}

// SaveAtomic 以嵌套形原子写回 FilePath（tmp + rename，0600），保持登录脚本可读格式。
// 加锁外壳：防止与 RefreshToken 并发读写 token 字段导致写回半更新。
func (a *Auth) SaveAtomic() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.saveAtomicLocked()
}

// saveAtomicLocked 是 SaveAtomic 的持锁内部版本；调用方必须已持有 a.mu。
func (a *Auth) saveAtomicLocked() error {
	if a.FilePath == "" {
		return fmt.Errorf("no FilePath set")
	}
	// 落盘前先跟盘上那份对齐：内存里为空的字段**不许**把盘上非空的值抹掉。
	// 这层保险挡的是真事故：用别的键名（refresh_token / rt）导进来的文件解析出空票，
	// 一次签到成功后 SaveAtomic 就把盘上唯一的那枚 refreshToken 覆盖成 ""，从此这个号
	// 永久「no refreshToken」，而用户翻文件明明看得到票。
	a.adoptDiskSecretsLocked()
	doc := map[string]any{
		"auth": map[string]any{
			"accessToken":  a.AccessToken,
			"refreshToken": a.RefreshToken,
			"expiresAt":    a.ExpiresAt,
			"domain":       a.Domain,
			"apiHost":      a.ApiHost,
			"machineId":    a.MachineID,
			"deviceId":     a.DeviceID,
			"deviceSeed":   a.DeviceSeed,
			// 设备身份必须与 refreshToken 一起落盘：丢了密钥 = 这枚票再也换不动（20403）。
			"devicePrivateKey": a.DevicePrivateKey,
			"devicePublicKey":  a.DevicePublicKey,
			"deviceName":       a.DeviceName,
			"deviceModel":      a.DeviceModel,
			"deviceBrand":      a.DeviceBrand,
			"deviceCpu":        a.DeviceCPU,
			"osInfo":           a.OSInfo,
			"osVersion":        a.OSVersion,
		},
		"account": map[string]any{
			"uid":          a.UID,
			"enterpriseId": a.EnterpriseID,
			"nickname":     a.Nickname,
		},
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	// safefile 用同目录唯一临时名（.<base>.*）：同一个文件可能被**两个不同的 *Auth 对象**写
	// （面板登录新建的对象 vs 池里已有对象），a.mu 是对象级锁保护不到；固定名 ".tmp" 时两边
	// 会互相截断，rename 上去就是半截 JSON，重启 LoadDir 静默跳过 → 账号无声消失。
	// safefile.WriteKeep：上一代留成 .bak，临时文件 fsync 后才 rename。
	return safefile.WriteKeep(a.FilePath, raw, 0o600)
}

// adoptDiskSecretsLocked 用盘上文件补内存里为空的 refreshToken / 设备身份；已有值优先。
// 必须在 saveAtomicLocked 开头、持 a.mu 的情况下调用。
// DropRefreshToken 显式清空 refreshToken，并让随后的落盘**不**从盘上把它复活。
//
// 用途：导入号带来的那枚 refreshToken 常常绑在原设备上（换票必 20403），而 Token 本身
// 还能签到。这种「死票 + 活 Token」的号必须能把票摘掉，否则每轮保活都撞同一个错，
// 而 adoptDiskSecretsLocked 的保护逻辑又会把它从盘上补回来（那层保护只该防"内存里为空的
// 字段抹掉盘上的值"，不该防"用户明确要求扔掉这枚票"）。
func (a *Auth) DropRefreshToken() {
	a.Lock()
	defer a.Unlock()
	a.RefreshToken = ""
	a.dropRefreshOnSave = true
}

func (a *Auth) adoptDiskSecretsLocked() {
	raw, err := os.ReadFile(a.FilePath)
	if err != nil {
		return
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(raw, &doc) != nil {
		return
	}
	section := doc
	if inner, ok := doc["auth"]; ok {
		var m map[string]json.RawMessage
		if json.Unmarshal(inner, &m) == nil {
			section = m
		}
	}
	pick := func(dst *string, keys ...string) {
		if strings.TrimSpace(*dst) == "" {
			if v := rawString(section, keys...); v != "" {
				*dst = v
			}
		}
	}
	// refreshToken 例外：调用方**显式**清空（DropRefreshToken）时不许从盘上补回来，
	// 否则那枚已换不出票的死票会一直活到下一次重启。其余字段仍按「不抹掉盘上非空值」补。
	if !a.dropRefreshOnSave {
		pick(&a.RefreshToken, "refreshToken", "refresh_token", "refresh", "rt")
	}
	pick(&a.AccessToken, "accessToken", "access_token", "token", "jwt", "cloudIdeJwt")
	pick(&a.DevicePrivateKey, "devicePrivateKey", "device_private_key", "privateKey", "privateKeyPem")
	pick(&a.DevicePublicKey, "devicePublicKey", "device_public_key", "publicKey", "publicKeyPem")
	pick(&a.DeviceID, "deviceId", "device_id")
	pick(&a.MachineID, "machineId", "machine_id")
	pick(&a.DeviceName, "deviceName", "device_name")
	pick(&a.DeviceModel, "deviceModel", "device_model")
	pick(&a.DeviceBrand, "deviceBrand", "device_brand")
	pick(&a.DeviceCPU, "deviceCpu", "device_cpu")
	pick(&a.OSInfo, "osInfo", "os_name")
	pick(&a.OSVersion, "osVersion", "os_version")
}

// LoadDir 扫描 dir 下 trae-*.json。解析失败的文件跳过并留日志（静默跳过 = 账号凭空消失）。
//
// 不用 filepath.Glob：目录名里带 [ ] * ? 时 Glob 会把它们当模式，展开出空集或**别的目录**的
// 文件（实测 auths[1]/ 下 1 个账号被读成 0 个）。公开的目录名不该被当模式解析。
func LoadDir(dir string) ([]*Auth, error) {
	entries, err := os.ReadDir(dir)
	// 首次启动没有 auths/ 是常态，不是故障：建出来当 0 个账号，别 fatal 掉整个服务
	// （issue #2：`load auths: open ./auths: The system cannot find the file specified.`）。
	if errors.Is(err, fs.ErrNotExist) {
		if mkErr := os.MkdirAll(dir, 0o755); mkErr != nil {
			return nil, mkErr
		}
		log.Printf("[auth] 目录 %s 不存在，已自动创建（往里放 trae-<uid>.json 即接入账号）", dir)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*Auth
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, "trae-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		f := filepath.Join(dir, name)
		// 读不出来时回落到 <file>.bak（上一代好副本），别让一个坏文件等于这个号消失。
		raw, rerr := safefile.Read(f, validCredFile)
		if rerr != nil {
			log.Printf("[auth] 账号文件 %s 读不出来，跳过: %v", f, rerr)
			continue
		}
		a, err := Parse(raw)
		if err != nil {
			log.Printf("[auth] 账号文件 %s 解析失败，跳过: %v", f, err)
			continue
		}
		if strings.TrimSpace(a.AccessToken) == "" {
			log.Printf("[auth] %s 只有 refreshToken：下一轮签到/保活会取回 access token", f)
		}
		if strings.TrimSpace(a.UID) == "" {
			// 池按 uid 建索引：uid 为空的两个文件会**互相覆盖**，只剩一个号。
			// 文件名本来就带 uid（trae-<uid>.json），拿它兜底。
			a.UID = strings.TrimSuffix(strings.TrimPrefix(name, "trae-"), ".json")
			log.Printf("[auth] %s 里没有 uid，按文件名补成 %q（否则同为空 uid 的账号会互相覆盖）", f, a.UID)
		}
		a.FilePath = f
		out = append(out, a)
	}
	return out, nil
}

// fillDeviceFromJSON 从任意形状的凭证对象里补设备字段（只补空值）。
//
// 认的别名：私钥 devicePrivateKey / privateKey / privateKeyPem / devicePrivateKeyPem，
// 公钥 devicePublicKey / publicKey / publicKeyPem；也认嵌套 deviceKeys / device 对象。
// 找不到就返回，让 EnsureDeviceLocked 在真正换票时再决定要不要生成。
func (a *Auth) fillDeviceFromJSON(m map[string]json.RawMessage) {
	if len(m) == 0 {
		return
	}
	pick := func(keys ...string) string {
		for _, k := range keys {
			raw, ok := m[k]
			if !ok {
				continue
			}
			var s string
			if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
				return s
			}
		}
		return ""
	}
	if a.DevicePrivateKey == "" {
		a.DevicePrivateKey = pick("devicePrivateKey", "privateKey", "privateKeyPem", "devicePrivateKeyPem", "devicePk")
	}
	if a.DevicePublicKey == "" {
		a.DevicePublicKey = pick("devicePublicKey", "publicKey", "publicKeyPem", "devicePub")
	}
	if a.DeviceName == "" {
		a.DeviceName = pick("deviceName")
	}
	if a.DeviceModel == "" {
		a.DeviceModel = pick("deviceModel")
	}
	if a.DeviceBrand == "" {
		a.DeviceBrand = pick("deviceBrand")
	}
	if a.DeviceCPU == "" {
		a.DeviceCPU = pick("deviceCpu", "deviceCPU")
	}
	if a.OSInfo == "" {
		a.OSInfo = pick("osInfo", "osName")
	}
	if a.OSVersion == "" {
		a.OSVersion = pick("osVersion")
	}
	// 嵌套形：{"deviceKeys":{"privateKey":...}} / {"device":{"id":..,"privateKeyPem":..}}
	for _, key := range []string{"deviceKeys", "device", "deviceInfo"} {
		raw, ok := m[key]
		if !ok {
			continue
		}
		var inner map[string]json.RawMessage
		if json.Unmarshal(raw, &inner) != nil {
			continue
		}
		if a.DeviceID == "" {
			a.DeviceID = rawString(inner, "deviceId", "id", "DeviceID")
		}
		if a.MachineID == "" {
			a.MachineID = rawString(inner, "machineId", "MachineID")
		}
		a.fillDeviceFromJSON(inner)
	}
}

// rawString 取对象里的字符串值（大小写两套键名都试）。
// tokenPrefixes 是备份文件里 accessToken 常见的前缀（trae 桌面版导出的 cloudIdeJwt 带前缀）。
// 带前缀的 token 直接塞进 Authorization 头会被上游当格式错误拒掉，落盘前统一剥掉。
var tokenPrefixes = []string{"Cloud-IDE-JWT ", "cloud-ide-jwt ", "Cloud-IDE-JWT", "Bearer ", "bearer "}

// stripTokenPrefix 剥掉上面那些前缀；不像前缀就原样返回。
func stripTokenPrefix(s string) string {
	for _, p := range tokenPrefixes {
		if strings.HasPrefix(s, p) {
			return strings.TrimSpace(strings.TrimPrefix(s, p))
		}
	}
	return s
}

func rawString(m map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		if raw, ok := m[k]; ok {
			var s string
			if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return ""
}
