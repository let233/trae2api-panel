package main

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestDefault(t *testing.T) {
	c := Default()
	if c.Listen != ":7864" {
		t.Errorf("listen=%s", c.Listen)
	}
	if c.DefaultModel != "glm-5.2" {
		t.Errorf("default_model=%s", c.DefaultModel)
	}
	if err := c.normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if c.PlanCreditDur.Hours() != 12 {
		t.Errorf("plan_credit=%v", c.PlanCreditDur)
	}
	if c.SoftRateDur.Seconds() != 60 {
		t.Errorf("soft_rate=%v", c.SoftRateDur)
	}
}

func TestLoadFile(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "c.json")
	os.WriteFile(fp, []byte(`{"listen":":9999","default_model":"kimi-k2.7-code","schedule":{"checkin_hours":[7]},"pool":{"breaker_threshold":5}}`), 0o600)
	c, err := Load(fp)
	if err != nil {
		t.Fatal(err)
	}
	// 未在 JSON 里出现的键保留默认（开关缺省 true）；出现的键被覆盖。
	if c.Listen != ":9999" || c.DefaultModel != "kimi-k2.7-code" ||
		!slices.Equal(c.Schedule.CheckinHours, []int{7}) || c.Pool.BreakerThreshold != 5 ||
		!c.Schedule.CheckinEnabled {
		t.Errorf("c=%+v", c)
	}
	// APIKey 不读 json
	if c.APIKey != "" {
		t.Errorf("api_key should not come from json, got %q", c.APIKey)
	}
}

func TestLoadMissingFileFallsBackToDefaults(t *testing.T) {
	c, err := Load("/nonexistent/config.json")
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":7864" {
		t.Errorf("listen=%s", c.Listen)
	}
}

// 密钥的单一来源是 config.json：环境变量不再参与（面板改的就是文件里那一项）。
func TestAPIKeyOnlyFromFile(t *testing.T) {
	t.Setenv("TW2A_API_KEY", "env-key")
	fp := filepath.Join(t.TempDir(), "config.json")
	os.WriteFile(fp, []byte(`{"api_key":"file-key","listen":":7864"}`), 0o600)
	c, err := Load(fp)
	if err != nil {
		t.Fatal(err)
	}
	if c.APIKey != "file-key" {
		t.Errorf("api_key=%q（要取文件里的，env 不覆盖）", c.APIKey)
	}
}

func TestEnvOverride(t *testing.T) {
	t.Setenv("TW2A_LISTEN", ":7777")
	t.Setenv("TW2A_DEFAULT_MODEL", "qwen-3.7-plus")
	t.Setenv("TW2A_SOFT_RATE", "30s")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":7777" || c.DefaultModel != "qwen-3.7-plus" {
		t.Errorf("c=%+v", c)
	}
	if c.SoftRateDur.Seconds() != 30 {
		t.Errorf("soft_rate=%v", c.SoftRateDur)
	}
}

func TestParseBodyTakesSubmittedKeyAndHotFields(t *testing.T) {
	base := Default()
	base.APIKey = "secret-key"
	next, err := ParseBody(base, []byte(`{"api_key":"panel-key","listen":":9999","default_model":"kimi-k2.6","schedule":{"checkin_hours":[7]},"upstream":{"timeout_seconds":30}}`))
	if err != nil {
		t.Fatal(err)
	}
	if next.APIKey != "panel-key" || next.DefaultModel != "kimi-k2.6" ||
		!slices.Equal(next.Schedule.CheckinHours, []int{7}) || next.Upstream.TimeoutSeconds != 30 {
		t.Fatalf("%+v", next)
	}
	if _, err := ParseBody(base, []byte(`{"schedule":{"checkin_hours":[99]}}`)); err == nil {
		t.Fatal("hour 99 should fail")
	}
	if _, err := ParseBody(base, []byte(`{"upstream":{"timeout_seconds":0}}`)); err == nil {
		t.Fatal("timeout 0 should fail")
	}
	fp := filepath.Join(t.TempDir(), "config.json")
	if err := SaveFile(fp, next); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(fp)
	// 面板填的密钥要落盘：文件是唯一来源，不落盘等于刷新后配置和实际不一致。
	if !strings.Contains(string(raw), "panel-key") {
		t.Fatalf("面板填的 api_key 没写进文件: %s", raw)
	}
	// 0600 是 POSIX 语义：Windows 上 WriteFile(0o600) 落盘恒为 0666（os.Chmod 只能切只读位），
	// 在这里断 0600 只会得到一条永远红的假失败。权限断言只在 POSIX 上成立。
	if fi, _ := os.Stat(fp); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("perm %o", fi.Mode().Perm())
	}
}

func TestBadDuration(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "c.json")
	os.WriteFile(fp, []byte(`{"cooldown":{"plan_credit":"not-a-duration"}}`), 0o600)
	if _, err := Load(fp); err == nil {
		t.Fatal("want error for bad duration")
	}
}

// 排程时点现在有运行时 setter（scheduler.Apply），保存即生效，没有「需重启」清单了。
func TestScheduleFieldsAreHotNoRestartMarker(t *testing.T) {
	base := Default()
	next, err := ParseBody(base, []byte(`{"schedule":{"keepalive_hours":[3,15]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := next.Schedule.KeepaliveHours; !slices.Equal(got, []int{3, 15}) {
		t.Fatalf("keepalive_hours=%v", got)
	}
	// 同值不产生差异，热切分不会空转。
	same, err := ParseBody(base, []byte(`{"schedule":{"keepalive_hours":[3]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(same.Schedule.KeepaliveHours, []int{3}) {
		t.Fatalf("same value changed: %v", same.Schedule.KeepaliveHours)
	}
}

// 首次运行写出的配置：0600、随机 sk- 密钥（默认监听 0.0.0.0，空 key 等于裸暴露）、
// 结构与 wb 对齐。env 会覆盖 api_key，测试里必须清掉，否则断言的是环境而不是代码。
func TestWriteDefault(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "sub", "config.json")
	key, err := WriteDefault(fp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key, "sk-") || len(key) < 20 {
		t.Fatalf("生成的密钥不像 sk-：%q", key)
	}
	fi, err := os.Stat(fp)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("权限=%v，期望 0600", fi.Mode().Perm())
	}
	c, err := Load(fp)
	if err != nil {
		t.Fatal(err)
	}
	if c.APIKey != key {
		t.Fatalf("文件里的密钥 %q != 返回的 %q", c.APIKey, key)
	}
	if c.Pool.BreakerThreshold != 3 || len(c.Schedule.CheckinHours) != 1 || !c.SessionSticky.Enabled {
		t.Fatalf("默认值不对: %+v", c)
	}
	// 已存在时 O_EXCL 拒绝覆盖（绝不改写用户配置），此时不该返回密钥。
	if again, err := WriteDefault(fp); err == nil {
		t.Fatal("已存在时不该覆盖")
	} else if again != "" {
		t.Fatalf("拒绝覆盖时不该返回密钥: %q", again)
	}
	// 两次生成的密钥必须不同（crypto/rand，不是固定值）。
	if err := os.Remove(fp); err != nil {
		t.Fatal(err)
	}
	if key2, err := WriteDefault(fp); err != nil || key2 == key {
		t.Fatalf("重新生成的密钥重复或失败: %q %v", key2, err)
	}
}

// 未搬过来的 wb 键（活动任务/global/upstash 等）被当未知字段忽略，不报错、不生效。
func TestUnportedWorkbuddyKeysIgnored(t *testing.T) {
	c, err := Load(writeTempConfig(t, `{
	  "listen": ":7864",
	  "schedule": {"travel_hours":[9],"blackcat_enabled":true,"checkin_hours":[9,21]},
	  "global": {"enabled": true, "chat_base": "https://x"},
	  "upstash": {"url": "rediss://x", "token": "t"},
	  "features": {"sanitize_blacklist_fingerprints": true},
	  "pool": {"max_in_flight_global": 2, "cost_explore_interval": "30m", "breaker_threshold": 4}
	}`))
	if err != nil {
		t.Fatalf("未知键不该导致加载失败: %v", err)
	}
	if len(c.Schedule.CheckinHours) != 2 || c.Pool.BreakerThreshold != 4 {
		t.Fatalf("已支持的键应生效: %+v", c)
	}
	// 排程开关缺省 true（键缺席保留默认）。
	if !c.Schedule.CheckinEnabled || !c.Schedule.KeepaliveEnabled {
		t.Fatalf("开关缺省应为 true: %+v", c.Schedule)
	}
}

func writeTempConfig(t *testing.T, body string) string {
	t.Helper()
	fp := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(fp, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return fp
}

// TestRequestClientInfoDefaultOn 「记录调用来源」缺省开，与同族的 workbuddy2api-panel 一致。
// 两仓默认值相反时行为会莫名其妙地不同（同一份逻辑，一边有 src/ua 一边没有），用户直接
// 报过「请求记录不会取来源 IP 和 User-Agent」。这条同时钉住语义：JSON 显式写 false 才关。
func TestRequestClientInfoDefaultOn(t *testing.T) {
	if !Default().Logging.RequestClientInfo {
		t.Fatal("Default() 应缺省开启调用来源记录（对齐 WB 仓）")
	}
	dir := t.TempDir()
	// 键缺席 → 保留默认 true
	fp := filepath.Join(dir, "on.json")
	os.WriteFile(fp, []byte(`{"listen":":9999"}`), 0o600)
	if c, err := Load(fp); err != nil {
		t.Fatal(err)
	} else if !c.Logging.RequestClientInfo {
		t.Error("JSON 里没写 logging.request_client_info 时应保留缺省 true")
	}
	// 显式 false → 必须被尊重（隐私开关不能被默认值悄悄覆盖）
	fp2 := filepath.Join(dir, "off.json")
	os.WriteFile(fp2, []byte(`{"logging":{"request_client_info":false}}`), 0o600)
	c2, err := Load(fp2)
	if err != nil {
		t.Fatal(err)
	}
	if c2.Logging.RequestClientInfo {
		t.Error("显式 false 应关闭来源记录，不能被缺省值覆盖")
	}
}

// listen 的空主机 / 0.0.0.0 / :: 都算「绑全接口」——空密钥时面板就此对全网开放，
// 前端提示必须区分开（原来一律显示「本机免鉴权」）。解析失败按最坏情况算。
func TestBindsAllInterfaces(t *testing.T) {
	for _, tc := range []struct {
		addr string
		want bool
	}{
		{":7864", true},
		{"0.0.0.0:7864", true},
		{"[::]:7864", true},
		{"127.0.0.1:7864", false},
		{"localhost:7864", false},
		{"[::1]:7864", false},
		{"我坏了", true},
	} {
		if got := bindsAllInterfaces(tc.addr); got != tc.want {
			t.Errorf("bindsAllInterfaces(%q)=%v 期望 %v", tc.addr, got, tc.want)
		}
	}
}

// TestNormalizePromptInlineText 提示词正文直接写在配置里：text 优先，file 只是旧配置的兜底，
// 两者都空则用内置默认。用户改提示词不该要求先往服务器上放文件。
func TestNormalizePromptInlineText(t *testing.T) {
	// custom + text：原样成为 PromptText
	c := Default()
	c.Prompt.Mode, c.Prompt.Text = "custom", "你是测试助手"
	if err := c.normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if c.PromptText != "你是测试助手" {
		t.Errorf("PromptText=%q", c.PromptText)
	}

	// append 同口径
	c = Default()
	c.Prompt.Mode, c.Prompt.Text = "append", "追加一句"
	if err := c.normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if c.PromptText != "追加一句" {
		t.Errorf("append PromptText=%q", c.PromptText)
	}

	// custom + 空 text + 空 file = 内置默认（非空）
	c = Default()
	c.Prompt.Mode, c.Prompt.Text, c.Prompt.File = "custom", "", ""
	if err := c.normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if strings.TrimSpace(c.PromptText) == "" {
		t.Error("空配置应该回落到内置默认提示词")
	}

	// passthrough：不解析正文，PromptText 保持空（出站不注入）
	c = Default()
	c.Prompt.Mode, c.Prompt.Text = "passthrough", "这段不该生效"
	if err := c.normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if c.PromptText != "" {
		t.Errorf("passthrough 不该带 PromptText，得到 %q", c.PromptText)
	}

	// 非法 mode 仍然报错
	c = Default()
	c.Prompt.Mode = "bogus"
	if err := c.normalize(); err == nil {
		t.Error("非法 mode 应该报错")
	}
}

// TestNormalizePromptMigratesFile 老配置只有 prompt.file：读到正文并当场迁进 prompt.text，
// 这样用户下一次在面板上保存就把正文固化了，不必再维护那个文件。
func TestNormalizePromptMigratesFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "prompt.md")
	if err := os.WriteFile(p, []byte("来自文件的提示词"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := Default()
	c.Prompt.Mode, c.Prompt.File = "custom", p
	if err := c.normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if c.PromptText != "来自文件的提示词" {
		t.Errorf("PromptText=%q", c.PromptText)
	}
	if c.Prompt.Text != "来自文件的提示词" {
		t.Errorf("应该迁移进 prompt.text，得到 %q", c.Prompt.Text)
	}

	// text 非空时 file 完全不参与（text 优先）
	c = Default()
	c.Prompt.Mode, c.Prompt.Text, c.Prompt.File = "custom", "正文优先", p
	if err := c.normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if c.PromptText != "正文优先" {
		t.Errorf("text 应该优先，得到 %q", c.PromptText)
	}

	// file 不可读：只有它兜底时才报错
	c = Default()
	c.Prompt.Mode, c.Prompt.File = "custom", filepath.Join(dir, "nope.md")
	if err := c.normalize(); err == nil {
		t.Error("file 不可读应该报错")
	}
	if c.Prompt.Mode != "custom" {
		t.Errorf("mode 被改动了：%q", c.Prompt.Mode)
	}
}
