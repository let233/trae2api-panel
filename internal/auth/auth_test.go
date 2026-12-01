package auth

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

// 现有 trae-*.json 的真实结构（敏感字段已脱敏为占位）。
const existingFormat = `{
  "account": {"uid": "1000000000000000", "enterpriseId": "test-ent-id", "nickname": "测试用户"},
  "auth": {
    "accessToken": "at-placeholder", "refreshToken": "rt-placeholder", "expiresAt": 1786805537,
    "domain": "trae.cn", "apiHost": "https://api.trae.com.cn",
    "machineId": "abcdef0123456789abcdef0123456789", "deviceId": "0123456789abcdef0123456789abcdef"
  }
}`

// 域判据必须按域名边界匹配：Contains 会让 trae.ai.attacker.com 也过，
// 而那个值会被当 ApiHost 当基址，token 就发出去了。
func TestIsKnownHostDomainAndRealm(t *testing.T) {
	yes := []string{
		"https://api-sg-central.trae.ai", "api-sg-central.trae.ai", "trae.ai",
		"https://trae.ai:443", "https://a0ai-api-sg.byteintlapi.com",
	}
	no := []string{
		"", "https://trae.ai.attacker.com", "https://byteintlapi.com.evil.io",
		"https://evil.io/?x=trae.ai", "http://127.0.0.1:7864", "https://api.trae.cn",
	}
	for _, s := range yes {
		if !IsKnownHostDomain(s) {
			t.Errorf("IsKnownHostDomain(%q) = false，期望 true", s)
		}
	}
	for _, s := range no {
		if IsKnownHostDomain(s) {
			t.Errorf("IsKnownHostDomain(%q) = true，期望 false", s)
		}
	}
	realm := []struct {
		a    *Auth
		want string
	}{
		{&Auth{Domain: "trae.ai"}, RealmIntl},
		{&Auth{ApiHost: "https://api-sg-central.trae.ai:443"}, RealmIntl},
		{&Auth{Domain: "trae.ai.attacker.com"}, RealmCN},
		{&Auth{Domain: "trae.cn", ApiHost: "https://api.trae.com.cn"}, RealmCN},
	}
	for _, c := range realm {
		if got := c.a.Realm(); got != c.want {
			t.Errorf("Realm(%+v) = %q，期望 %q", c.a, got, c.want)
		}
	}
}

func TestParseExistingFormat(t *testing.T) {
	a, err := Parse([]byte(existingFormat))
	if err != nil {
		t.Fatalf("parse existing format: %v", err)
	}
	if a.UID != "1000000000000000" || a.EnterpriseID != "test-ent-id" || a.Nickname != "测试用户" {
		t.Errorf("account: %+v", a)
	}
	if a.AccessToken != "at-placeholder" || a.RefreshToken != "rt-placeholder" || a.ExpiresAt != 1786805537 {
		t.Errorf("tokens: %+v", a)
	}
	if a.Domain != "trae.cn" || a.ApiHost != "https://api.trae.com.cn" {
		t.Errorf("hosts: %+v", a)
	}
	if len(a.MachineID) != 32 || len(a.DeviceID) != 32 {
		t.Errorf("ids: machine=%q device=%q", a.MachineID, a.DeviceID)
	}
}

func TestParseFlat(t *testing.T) {
	raw := []byte(`{"accessToken":"at","refreshToken":"rt","expiresAt":1753600000,"uid":"u2","nickname":"n2","machineId":"m1","deviceId":"d1"}`)
	a, err := Parse(raw)
	if err != nil || a.UID != "u2" || a.AccessToken != "at" || a.MachineID != "m1" || a.DeviceID != "d1" {
		t.Fatalf("flat: %+v %v", a, err)
	}
}

func TestParseMissingToken(t *testing.T) {
	if _, err := Parse([]byte(`{"uid":"u3"}`)); err == nil {
		t.Fatal("want error for missing accessToken")
	}
	if _, err := Parse([]byte(``)); err == nil {
		t.Fatal("want error for empty storage")
	}
}

func TestSaveAtomicRoundtripPreservesSOLOFields(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "trae-u1.json")
	a := &Auth{
		AccessToken: "at", RefreshToken: "rt", ExpiresAt: 1786805537,
		Domain: "trae.cn", ApiHost: "https://api.trae.com.cn",
		MachineID: "m123", DeviceID: "d456",
		UID: "u1", EnterpriseID: "e1", Nickname: "n1", FilePath: fp,
	}
	if err := a.SaveAtomic(); err != nil {
		t.Fatalf("save: %v", err)
	}
	if _, err := os.Stat(fp + ".tmp"); !os.IsNotExist(err) {
		t.Error("tmp file should not remain")
	}
	// 0600 是 POSIX 语义：Windows 上 os.Chmod 只切只读位，WriteFile(0o600) 落盘一律 0666，
	// 在这里断 0600 只会得到一条永远红的假失败。所以权限只在 POSIX 上断言，
	// Windows 上退化成「文件确实生成了」，不假装验证了权限。
	if fi, err := os.Stat(fp); runtime.GOOS == "windows" {
		if err != nil {
			t.Errorf("stat: %v", err)
		}
	} else if err != nil {
		t.Errorf("stat: %v", err)
	} else if fi.Mode().Perm() != 0o600 {
		t.Errorf("file mode=%v want 0600", fi.Mode().Perm())
	}
	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	b, err := Parse(raw)
	if err != nil {
		t.Fatalf("reparse: %v", err)
	}
	if b.AccessToken != "at" || b.UID != "u1" || b.EnterpriseID != "e1" {
		t.Errorf("roundtrip: %+v", b)
	}
	if b.MachineID != "m123" || b.DeviceID != "d456" || b.ApiHost != "https://api.trae.com.cn" {
		t.Errorf("SOLO fields lost: %+v", b)
	}
}

func TestLoadDir(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "trae-u1.json"), []byte(existingFormat), 0o600)
	os.WriteFile(filepath.Join(dir, "trae-u2.json"), []byte(`{"account":{"uid":"u2"},"auth":{"accessToken":"at2","refreshToken":"r"}}`), 0o600)
	os.WriteFile(filepath.Join(dir, "trae-bad.json"), []byte(`not json`), 0o600)
	os.WriteFile(filepath.Join(dir, "other-ignored.json"), []byte(existingFormat), 0o600)

	list, err := LoadDir(dir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("want 2 trae accounts, got %+v", list)
	}
	if list[0].FilePath == "" {
		t.Error("FilePath not set")
	}
}

func TestLoadDirMissingCreatesIt(t *testing.T) {
	// issue #2：首次启动没有 auths/ 时不该 fatal，建出来当 0 个账号。
	dir := filepath.Join(t.TempDir(), "auths", "nested")
	list, err := LoadDir(dir)
	if err != nil {
		t.Fatalf("目录不存在不该报错: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("空目录应有 0 个账号，got %d", len(list))
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		t.Fatalf("目录没被创建: %v", err)
	}
}

func TestNeedsRefresh(t *testing.T) {
	a := &Auth{ExpiresAt: 0}
	if !a.NeedsRefresh(0) {
		t.Error("zero expiry should need refresh")
	}
	a.ExpiresAt = 9999999999
	if a.NeedsRefresh(0) {
		t.Error("far future should not need refresh")
	}
	a.ExpiresAt = 1
	if !a.NeedsRefresh(24 * 3600 * 1e9) {
		t.Error("past expiry should need refresh")
	}
}

// TestConcurrentRefreshAndReads 在 -race 下验证 token 字段读写并发安全：
// 并发 RefreshToken（写锁）与 JWT/NeedsRefresh/SaveAtomic（读锁/写锁）无数据竞争。
func TestConcurrentRefreshAndReads(t *testing.T) {
	a := &Auth{
		AccessToken:  "at",
		RefreshToken: "rt",
		ExpiresAt:    time.Now().Add(-time.Minute).Unix(),
		FilePath:     filepath.Join(t.TempDir(), "trae-race.json"),
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() { // 模拟 RefreshToken 写路径（改写 token 字段）
			defer wg.Done()
			a.Lock()
			a.AccessToken = "new-at"
			a.RefreshToken = "new-rt"
			a.ExpiresAt = time.Now().Add(time.Hour).Unix()
			a.Unlock()
		}()
		wg.Add(1)
		go func() { // 模拟读路径
			defer wg.Done()
			_ = a.JWT()
			_ = a.RefreshTokenValue()
			_ = a.NeedsRefresh(time.Hour)
		}()
	}
	wg.Add(1)
	go func() { // 模拟并发落盘（写锁）
		defer wg.Done()
		_ = a.SaveAtomic()
	}()
	wg.Wait()
	if a.RefreshTokenValue() == "" {
		t.Error("refresh token should not be empty")
	}
}

// TestNeedsRefreshLocked 验证持锁内部版本与外部版本等价。
func TestNeedsRefreshLocked(t *testing.T) {
	a := &Auth{ExpiresAt: time.Now().Add(-time.Minute).Unix()}
	a.mu.RLock()
	need := a.NeedsRefreshLocked(time.Hour)
	a.mu.RUnlock()
	if !need {
		t.Error("expired token should need refresh under lock")
	}
}

// 旧版 SaveAtomic 会把内存里为空的 refreshToken 覆盖掉盘上的真票，之后保活/签到就
// 天天报「no refreshToken」，而文件里明明有票。落盘前必须先把盘上的秘密捡回来。
func TestSaveAtomicKeepsDiskRefreshToken(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "trae-u9.json")
	first := &Auth{
		AccessToken: "at-old", RefreshToken: "rt-old", ExpiresAt: 1786805537,
		Domain: "trae.cn", ApiHost: "https://api.trae.cn", MachineID: "m", DeviceID: "d",
		UID: "u9", FilePath: fp,
	}
	if err := first.SaveAtomic(); err != nil {
		t.Fatalf("save: %v", err)
	}
	// 模拟「只加载了访问票」的实例：内存里 refreshToken 为空，只有过期时间变了。
	second := &Auth{AccessToken: "at-new", ExpiresAt: 1786809999, UID: "u9", FilePath: fp}
	if err := second.SaveAtomic(); err != nil {
		t.Fatalf("save2: %v", err)
	}
	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	b, err := Parse(raw)
	if err != nil {
		t.Fatalf("reparse: %v", err)
	}
	if b.RefreshToken != "rt-old" {
		t.Errorf("refreshToken on disk = %q, want rt-old (被空值覆盖了)", b.RefreshToken)
	}
	if b.AccessToken != "at-new" || b.ExpiresAt != 1786809999 {
		t.Errorf("新票没写进去: %+v", b)
	}
	if b.DeviceID != "d" || b.MachineID != "m" {
		t.Errorf("设备标识被清空: %+v", b)
	}
	if second.RefreshTokenValue() != "rt-old" {
		t.Errorf("内存里也该捡回 refreshToken，got %q", second.RefreshTokenValue())
	}
}

func TestParseAcceptsAliasesAndPrefixes(t *testing.T) {
	raw := []byte(`{
	  "auth": {
	    "accessToken": "Cloud-IDE-JWT at-value",
	    "rt": "rt-alias",
	    "deviceId": "d1",
	    "machineId": "m1",
	    "deviceKeys": {"privateKeyPem": "PRIV", "publicKeyPem": "PUB"},
	    "device": {"deviceName": "BOX", "deviceModel": "MODEL", "deviceBrand": "BR",
	               "deviceCpu": "CPU", "osName": "Windows 11", "osVersion": "10.0"}
	  },
	  "account": {"uid": "u7"}
	}`)
	a, err := Parse(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if a.RefreshTokenValue() != "rt-alias" {
		t.Errorf("rt alias = %q", a.RefreshTokenValue())
	}
	if a.JWT() != "at-value" {
		t.Errorf("prefix 没剥: %q", a.JWT())
	}
	priv, pub := a.DeviceKeys()
	if priv != "PRIV" || pub != "PUB" {
		t.Errorf("deviceKeys 没认: %q %q", priv, pub)
	}
	dev := a.DeviceDescValue()
	if dev.Name != "BOX" || dev.Brand != "BR" || dev.CPU != "CPU" || dev.OSInfo != "Windows 11" {
		t.Errorf("设备描述没认: %+v", dev)
	}
	if id, mid := a.DeviceIdent(); id != "d1" || mid != "m1" {
		t.Errorf("设备标识没认: %q %q", id, mid)
	}
}

// EnsureDeviceLocked 只能补缺，不能覆盖已有值：换掉密钥对，上游换票就是 20403。
func TestEnsureDeviceLockedNeverOverwrites(t *testing.T) {
	priv, pub, err := GenerateDeviceKeyPair()
	if err != nil {
		t.Fatalf("keypair: %v", err)
	}
	a := &Auth{DeviceID: "keep-id", MachineID: "keep-m", DevicePrivateKey: priv, DevicePublicKey: pub}
	if err := a.EnsureDeviceLocked(); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if a.DeviceID != "keep-id" || a.MachineID != "keep-m" || a.DevicePrivateKey != priv || a.DevicePublicKey != pub {
		t.Fatalf("覆盖了已有设备身份（换密钥 = 上游 20403）")
	}
	b := &Auth{}
	if err := b.EnsureDeviceLocked(); err != nil {
		t.Fatalf("ensure empty: %v", err)
	}
	if b.DeviceID == "" || b.MachineID == "" || b.DevicePrivateKey == "" || b.DevicePublicKey == "" {
		t.Fatalf("没补齐设备身份: %+v", b)
	}
	pub2, err2 := PublicKeyPEMFromPrivate(b.DevicePrivateKey)
	if err2 != nil {
		t.Fatalf("derive pub: %v", err2)
	}
	if pub2 != b.DevicePublicKey {
		t.Error("公钥与私钥不匹配")
	}
}
