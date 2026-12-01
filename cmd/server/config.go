// config.go 加载 JSON 配置 + TW2A_* 环境变量覆盖。
//
// 结构对齐 workbuddy2api-panel（同段同键，两个面板可以对照着读）。差异只保留真实的那些：
//   - trae 没有对应能力的 wb 键**不写进来**（schedule.travel/activity/blackcat_*、global、
//     upstash、features、pool.max_in_flight_global/cost_explore_interval、
//     upstream.device_token*/cli_version）。空壳字段改了没反应，比没有更误导。
//   - trae 扩展键：default_model、cooldown.plan_credit。
//
// APIKey 只来自 config.json 的 api_key（面板可改、如实回显）。首次运行生成的配置里 api_key 是随机
// 生成的 sk-… 密钥（空 key + 默认监听 0.0.0.0 等于把网关裸暴露，随机优于空值）
// （wb 会随机生成一个落盘；这里不静默往磁盘写密钥，要开鉴权就改文件或在面板里填）。
package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"traework2api/internal/prompt"
	"traework2api/internal/safefile"
)

// Config 顶层配置。
type Config struct {
	Listen    string `json:"listen"`     // ":7864"
	APIKey    string `json:"api_key"`    // 空 = 不鉴权（仅本机用）；单一来源就是这一项
	AuthDir   string `json:"auth_dir"`   // "./auths"
	StateFile string `json:"state_file"` // "./data/state.json"
	// DefaultModel trae 扩展：wb 无此键（它按 /v1/models 列表路由）。请求缺 model 时用它。
	DefaultModel string `json:"default_model"` // "glm-5.2"

	// Models 网关入口的模型开关与映射（面板「模型列表」页改，热生效）。
	//   disabled 关掉的模型，记**裸名**（不带 cn:/intl: 前缀、不带 -max 后缀、大小写不敏感）：
	//            关掉后 /v1/models 不再列出，调用它直接 400，也不烧上游。
	//   aliases  客户端模型名 → 真实模型，优先于内置别名表（claude-* / gpt-4o 那张）。
	Models struct {
		Disabled []string          `json:"disabled"`
		Aliases  map[string]string `json:"aliases"`
	} `json:"models"`

	Cooldown struct {
		// PlanCredit trae 扩展：1005 权益不足的硬冷却时长（wb 固定成"到次日 04:00"，没有键）。
		PlanCredit string `json:"plan_credit"` // "12h"
		// SoftRate 软限流（429/404）冷却基数；SoftRateMax 是反复触发时指数退避的封顶。
		SoftRate    string `json:"soft_rate"`     // "60s"
		SoftRateMax string `json:"soft_rate_max"` // "2h"
	} `json:"cooldown"`

	Schedule struct {
		// CheckinHours 每日签到时点；KeepaliveHours token 保活时点（每日无条件全账号刷一遍，均在 0-23）。
		CheckinHours   []int `json:"checkin_hours"`   // [9]
		KeepaliveHours []int `json:"keepalive_hours"` // [3]
		// 开关缺省 true：键缺席保留默认，空数组仍回落默认时点——「禁用」只走开关，语义不混。
		CheckinEnabled   bool `json:"checkin_enabled"`
		KeepaliveEnabled bool `json:"keepalive_enabled"`
		// BalanceRefresh* 两次签到之间也刷新积分（面板/状态观测更准），不做签到、不刷 token。
		BalanceRefreshEnabled bool `json:"balance_refresh_enabled"`
		BalanceRefreshMinutes int  `json:"balance_refresh_minutes"`
	} `json:"schedule"`

	Upstream struct {
		// TimeoutSeconds 短 RPC（refresh/签到/积分/取模型）总时长上限。
		TimeoutSeconds int `json:"timeout_seconds"`
		// HeaderTimeoutSeconds 聊天首字节前上限（长推理预留，不限制整流时长）；<=0 回落 TimeoutSeconds。
		HeaderTimeoutSeconds int `json:"header_timeout_seconds"`
		// IdleTimeoutSeconds 聊天 SSE 流内空闲上限（持续吐数据不掐）；<=0 回落 300。
		IdleTimeoutSeconds int `json:"idle_timeout_seconds"`
		// UserAgent 出站 UA 覆盖；空 = 内置客户端 UA 家族
		// （CN "…TraeCN/1.107.1 Chrome/…"，INTL "…Trae/1.107.1 Chrome/…"）。
		UserAgent string `json:"user_agent"`
		// ClientVersion Trae 客户端版本段（出站 UA 版本段与 X-Ide-Version）；空 = 内置默认
		// （两区各自常量，见 internal/upstream/constants.go）。
		ClientVersion string `json:"client_version"`
		// ClientID 换票用的 client_id（ExchangeToken 的 body 与 DeviceProof 签名都含它，
		// refreshToken 与它严格绑定：换一个档位就 10101「不匹配」）。空 = 内置
		// ono9krqynydwx5（TRAE.stable）。面板里可改，热生效。
		ClientID string `json:"client_id"`
		// DeviceBrand / OsVersion 出站 X-Device-Brand / X-OS-Version 覆盖。官方客户端这两个头
		// 读的是真机；留空用内置兜底值（等于所有账号共用一台不存在的机器）。
		DeviceBrand string `json:"device_brand"`
		OsVersion   string `json:"os_version"`
		// TLSFingerprint 出站 TLS ClientHello 指纹档位：chrome_133（默认）/ chrome_131 /
		// chrome_120 / go。请求头是 HTTP 层的，TLS 握手在它之前就完成了 —— 用 crypto/tls
		// 发包，JA3/JA4 是脚本栈形态（无 GREASE、单 group），做过握手指纹的风控先看这一层。
		// go = 回退原生握手（怀疑被 TLS 层针对时用）。热生效。
		TLSFingerprint string `json:"tls_fingerprint"`
		// HostDiscovery 是否按 TNC 域名下发自动跟进 agent 基址（默认开，见
		// internal/upstream/domains.go）。关掉 = 只用 agent_host / 内置常量。
		HostDiscovery bool `json:"host_discovery"`
		// HostDiscoveryHours 自动跟进的刷新周期（小时，默认 6）。改了需重启（ticker 启动时定）。
		HostDiscoveryHours int `json:"host_discovery_hours"`
		// AgentHost / AgentHostIntl 显式钉死 agent 基址。**优先级以实现为准**：自动发现出来的
		// 基址优先于这里（见 internal/upstream/domains.go 的解析顺序），这里在「没发现到」时
		// 才生效；把 host_discovery 关掉即可完全按这里的值走。热生效。
		AgentHost     string `json:"agent_host"`
		AgentHostIntl string `json:"agent_host_intl"`
		// MaxFunction 开启 Max 上下文时出站 function 换成哪个上游面（默认 chat_v3）。
		// 换面的原因见 internal/server/handler.go 的 Config.MaxFunction 注释：
		// Max 的大窗口只在 chat_v3 / solo_agent* 上被声明，面板默认面 solo_work_lite 没有。
		// 热生效。
		MaxFunction string `json:"max_function"`
	} `json:"upstream"`

	Pool struct {
		MaxInFlight int `json:"max_in_flight"` // 单账号在途上限；0 = 不限
		// 熔断（罚号失败：429/5xx/传输层）：连败达阈出池 breaker_cooldown，反复触发指数退避到 max。
		BreakerThreshold   int    `json:"breaker_threshold"`    // 3
		BreakerCooldown    string `json:"breaker_cooldown"`     // "10m"
		BreakerCooldownMax string `json:"breaker_cooldown_max"` // "2h"
		// 降权（不罚号失败：4xx 参数/404 等）：连败达阈临时出池，时长固定不叠加（超 max 才钳制）。
		DegradeThreshold   int    `json:"degrade_threshold"`    // 5
		DegradeCooldown    string `json:"degrade_cooldown"`     // "10m"
		DegradeCooldownMax string `json:"degrade_cooldown_max"` // "2h"
		// 闲置补偿：每小时没用到的账号在选号时加分，封顶 idle_weight_max（防冷号永远轮不到）。
		IdleWeightPerHour float64 `json:"idle_weight_per_hour"` // 0.5
		IdleWeightMax     float64 `json:"idle_weight_max"`      // 5
		// ExpiringSoon 快过期窗口（如 "168h"）：窗口内到期的积分优先消耗；空 = 禁用分桶。
		ExpiringSoon string `json:"expiring_soon"`
	} `json:"pool"`

	SessionSticky struct {
		Enabled    bool   `json:"enabled"`     // 同一会话粘同一账号（上游 prompt 缓存命中）
		TTL        string `json:"ttl"`         // "30m"
		GCInterval string `json:"gc_interval"` // "5m"
	} `json:"session_sticky"`

	Prompt struct {
		Mode string `json:"mode"` // passthrough（默认）/ custom / append
		// Text 提示词正文，直接写在配置里（面板上是文本框）。留空 = 内置默认提示词。
		// 放在配置里而不是只认文件路径：面板能改的东西不该要求用户先 ssh 上去放个文件。
		Text string `json:"text"`
		// File 旧版的文件路径，仅在 Text 为空时兜底读一次（读到就迁移进 Text）。
		// 保留字段是为了老配置不静默失灵；新配置不用它。
		File string `json:"file,omitempty"`
	} `json:"prompt"`

	// Logging 请求记录（运行日志页的「请求记录」）。
	// request_client_info 是否在记录里带调用来源（IP/UA）——热改，无需重启。
	// 归档（request_archive_*）跨重启保留请求记录；目录为空时默认为 state_file 同级的
	// requests/（改 state_file 目录即跟着搬，与用量台账同口径）。归档段需重启生效。
	Logging struct {
		RequestClientInfo           bool   `json:"request_client_info"`
		RequestArchiveEnabled       bool   `json:"request_archive_enabled"`
		RequestArchiveDir           string `json:"request_archive_dir"`
		RequestArchiveRetentionDays int    `json:"request_archive_retention_days"`
		RequestArchiveMaxMB         int    `json:"request_archive_max_mb"`
	} `json:"logging"`

	// PromptText 解析后的提示词文本（custom/append 模式使用）。
	PromptText string `json:"-"`

	// 解析后
	PlanCreditDur       time.Duration `json:"-"`
	SoftRateDur         time.Duration `json:"-"`
	SoftRateMaxDur      time.Duration `json:"-"`
	BreakerCooldownDur  time.Duration `json:"-"`
	BreakerCooldownMaxD time.Duration `json:"-"`
	DegradeCooldownDur  time.Duration `json:"-"`
	DegradeCooldownMaxD time.Duration `json:"-"`
	SessionTTL          time.Duration `json:"-"`
	SessionGCInterval   time.Duration `json:"-"`
	BalanceRefreshInt   time.Duration `json:"-"` // 0 = 不启动（enabled=false）
	ExpiringSoonDur     time.Duration `json:"-"` // 0 = 禁用
}

// Default 返回默认配置。
func Default() *Config {
	c := &Config{
		Listen:       ":7864",
		APIKey:       "",
		AuthDir:      "./auths",
		StateFile:    "./data/state.json",
		DefaultModel: "glm-5.2",
	}
	c.Cooldown.PlanCredit = "12h"
	c.Cooldown.SoftRate = "60s"
	c.Cooldown.SoftRateMax = "2h"
	c.Schedule.CheckinHours = []int{9}
	c.Schedule.KeepaliveHours = []int{3}
	// 开关「缺省 true」靠这几行：Load 先取 Default() 再被 JSON 覆盖，键缺席即保留 true。
	c.Schedule.CheckinEnabled = true
	c.Schedule.KeepaliveEnabled = true
	c.Schedule.BalanceRefreshEnabled = true
	c.Schedule.BalanceRefreshMinutes = 5
	c.Upstream.TimeoutSeconds = 120
	// 域名自动跟进缺省开：上游换域名时面板自己能跟上（见 internal/upstream/domains.go）。
	// 与 schedule 那几个开关同一套「缺省 true 靠这里赋值、JSON 显式 false 才关」的写法。
	c.Upstream.HostDiscovery = true
	c.Upstream.HostDiscoveryHours = 6
	c.Pool.MaxInFlight = 3
	c.Pool.BreakerThreshold = 3
	c.Pool.BreakerCooldown = "10m"
	c.Pool.BreakerCooldownMax = "2h"
	c.Pool.DegradeThreshold = 5
	c.Pool.DegradeCooldown = "10m"
	c.Pool.DegradeCooldownMax = "2h"
	c.Pool.IdleWeightPerHour = 0.5
	c.Pool.IdleWeightMax = 5
	c.Pool.ExpiringSoon = "168h"
	c.SessionSticky.Enabled = true
	c.SessionSticky.TTL = "30m"
	c.SessionSticky.GCInterval = "5m"
	c.Prompt.Mode = "passthrough"
	// 请求归档保留/上限：写在这里（而不是只在 normalize 里补），否则 Default() 与
	// ParseBody 的结果不一致，每次保存都白切一次归档写线程。
	c.Logging.RequestArchiveRetentionDays = 7
	c.Logging.RequestArchiveMaxMB = 64
	// 记录调用来源（IP/UA）缺省开：与同族的 workbuddy2api-panel 一致（那边也是显式 true）。
	// 「显式 false 才关闭」靠这里赋值实现——JSON 里键缺席时字段保留本值，写 false 则覆盖。
	c.Logging.RequestClientInfo = true
	return c
}

// Load 从 path 读配置，再用 TW2A_* env 覆盖。path 为空或不存在时用默认 + env。
func Load(path string) (*Config, error) {
	c := Default()
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				// 配置文件可选：不存在 → 纯默认 + env
				c = Default()
			} else {
				return nil, fmt.Errorf("read config: %w", err)
			}
		} else if err := json.Unmarshal(raw, c); err != nil {
			return nil, fmt.Errorf("parse config: %w", err)
		}
	}
	applyEnv(c)
	if err := c.normalize(); err != nil {
		return nil, err
	}
	return c, nil
}

// WriteDefault 在 path 落一份推荐配置（首次运行自动生成，省掉手工复制样例）。api_key 用
// crypto/rand 随机生成：默认监听 0.0.0.0 配空 key 会把网关裸暴露给局域网，随机密钥是安全默认。
// 返回生成的 key 供启动日志透出。已存在时 O_EXCL 原子拒绝覆盖——绝不改写用户配置，
// 所以老配置里空着 api_key 就继续空着（改文件或在面板里填都行）。
func WriteDefault(path string) (string, error) {
	raw := make([]byte, 18)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("gen api_key: %w", err)
	}
	key := "sk-" + base64.RawURLEncoding.EncodeToString(raw)
	c := Default()
	c.APIKey = key
	if err := c.normalize(); err != nil {
		return "", err
	}
	out, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal config: %w", err)
	}
	out = append(out, '\n')
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", fmt.Errorf("mkdir config dir: %w", err)
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("write config: %w", err)
	}
	if _, err := f.Write(out); err != nil {
		_ = f.Close()
		_ = os.Remove(path) // 半截 JSON 会让紧接着的 Load 直接 Fatalf，宁可当没生成过
		return "", fmt.Errorf("write config: %w", err)
	}
	if err := f.Close(); err != nil { // 不查 Close：缓冲没落盘也当写成功
		_ = os.Remove(path)
		return "", fmt.Errorf("close config: %w", err)
	}
	return key, nil
}

func applyEnv(c *Config) {
	if v := os.Getenv("TW2A_LISTEN"); v != "" {
		c.Listen = v
	}
	if v := os.Getenv("TW2A_AUTH_DIR"); v != "" {
		c.AuthDir = v
	}
	if v := os.Getenv("TW2A_STATE_FILE"); v != "" {
		c.StateFile = v
	}
	if v := os.Getenv("TW2A_DEFAULT_MODEL"); v != "" {
		c.DefaultModel = v
	}
	if v := os.Getenv("TW2A_PLAN_CREDIT"); v != "" {
		c.Cooldown.PlanCredit = v
	}
	if v := os.Getenv("TW2A_SOFT_RATE"); v != "" {
		c.Cooldown.SoftRate = v
	}
	if v := os.Getenv("TW2A_SOFT_RATE_MAX"); v != "" {
		c.Cooldown.SoftRateMax = v
	}
	if v := os.Getenv("TW2A_CHECKIN_HOURS"); v != "" {
		envHours("TW2A_CHECKIN_HOURS", v, &c.Schedule.CheckinHours)
	}
	if v := os.Getenv("TW2A_KEEPALIVE_HOURS"); v != "" {
		envHours("TW2A_KEEPALIVE_HOURS", v, &c.Schedule.KeepaliveHours)
	}
	if v := os.Getenv("TW2A_TIMEOUT_SECONDS"); v != "" {
		envInt("TW2A_TIMEOUT_SECONDS", v, &c.Upstream.TimeoutSeconds)
	}
	if v := os.Getenv("TW2A_HEADER_TIMEOUT_SECONDS"); v != "" {
		envInt("TW2A_HEADER_TIMEOUT_SECONDS", v, &c.Upstream.HeaderTimeoutSeconds)
	}
	if v := os.Getenv("TW2A_IDLE_TIMEOUT_SECONDS"); v != "" {
		envInt("TW2A_IDLE_TIMEOUT_SECONDS", v, &c.Upstream.IdleTimeoutSeconds)
	}
	if v := os.Getenv("TW2A_USER_AGENT"); v != "" {
		c.Upstream.UserAgent = v
	}
	if v := os.Getenv("TW2A_CLIENT_VERSION"); v != "" {
		c.Upstream.ClientVersion = v
	}
	if v := os.Getenv("TW2A_TLS_FINGERPRINT"); v != "" {
		c.Upstream.TLSFingerprint = v
	}
	if v := os.Getenv("TW2A_MAX_IN_FLIGHT"); v != "" {
		envInt("TW2A_MAX_IN_FLIGHT", v, &c.Pool.MaxInFlight)
	}
	if v := os.Getenv("TW2A_EXPIRING_SOON"); v != "" {
		c.Pool.ExpiringSoon = v
	}
	if v := os.Getenv("TW2A_PROMPT_MODE"); v != "" {
		c.Prompt.Mode = v
	}
	if v := os.Getenv("TW2A_PROMPT_FILE"); v != "" {
		c.Prompt.File = v
	}
	// 正文优先于文件（normalizePrompt 的优先级一致）；FILE 留着给老部署。
	if v := os.Getenv("TW2A_PROMPT_TEXT"); v != "" {
		c.Prompt.Text = v
	}
}

// parseHours 解析 env 里的时点列表（"9,21" / "9 21" / "[9 21]" 都收）。
// envInt / envHours 环境变量覆盖的解析：合法才生效，非法记一行——静默回落默认值会让运维
// 以为覆盖生效了（配置文件那边策略是 fail fast，env 这里至少要说一句）。
func envInt(name, v string, dst *int) {
	n, err := strconv.Atoi(v)
	if err != nil {
		log.Printf("[config] %s=%q 不是整数，已忽略（用默认值 %d）", name, v, *dst)
		return
	}
	*dst = n
}

func envHours(name, v string, dst *[]int) {
	hours, err := parseHours(v)
	if err != nil {
		log.Printf("[config] %s=%q 不是合法时点列表，已忽略（用默认值 %v）", name, v, *dst)
		return
	}
	*dst = hours
}

func parseHours(v string) ([]int, error) {
	fields := strings.FieldsFunc(v, func(r rune) bool {
		return r == ',' || r == ' ' || r == '[' || r == ']'
	})
	out := make([]int, 0, len(fields))
	for _, f := range fields {
		n, err := strconv.Atoi(f)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

// bindsAllInterfaces listen 是否绑到所有网卡（空主机 / 0.0.0.0 / ::）。
// 解析失败时按最坏情况算：宁可多提示一句，也不让「本机免鉴权」的说明误导运维。
func bindsAllInterfaces(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return true
	}
	return host == "" || host == "0.0.0.0" || host == "::"
}

// normalize 补齐缺省、解析时长、校验范围。非法值一律 fail fast（启动/保存即报错），
// 只有"未设置"才回落默认，避免静默改变行为。
func (c *Config) normalize() error {
	var err error
	if c.PlanCreditDur, err = time.ParseDuration(c.Cooldown.PlanCredit); err != nil {
		return fmt.Errorf("cooldown.plan_credit: %w", err)
	}
	if c.SoftRateDur, err = time.ParseDuration(c.Cooldown.SoftRate); err != nil {
		return fmt.Errorf("cooldown.soft_rate: %w", err)
	}
	if c.Cooldown.SoftRateMax == "" {
		c.Cooldown.SoftRateMax = "2h"
	}
	if c.SoftRateMaxDur, err = time.ParseDuration(c.Cooldown.SoftRateMax); err != nil {
		return fmt.Errorf("cooldown.soft_rate_max: %w", err)
	}
	if c.BreakerCooldownDur, err = time.ParseDuration(c.Pool.BreakerCooldown); err != nil {
		return fmt.Errorf("pool.breaker_cooldown: %w", err)
	}
	if c.BreakerCooldownMaxD, err = time.ParseDuration(c.Pool.BreakerCooldownMax); err != nil {
		return fmt.Errorf("pool.breaker_cooldown_max: %w", err)
	}
	if c.DegradeCooldownDur, err = time.ParseDuration(c.Pool.DegradeCooldown); err != nil {
		return fmt.Errorf("pool.degrade_cooldown: %w", err)
	}
	if c.DegradeCooldownMaxD, err = time.ParseDuration(c.Pool.DegradeCooldownMax); err != nil {
		return fmt.Errorf("pool.degrade_cooldown_max: %w", err)
	}
	if c.SessionTTL, err = time.ParseDuration(c.SessionSticky.TTL); err != nil {
		return fmt.Errorf("session_sticky.ttl: %w", err)
	}
	if c.SessionGCInterval, err = time.ParseDuration(c.SessionSticky.GCInterval); err != nil {
		return fmt.Errorf("session_sticky.gc_interval: %w", err)
	}
	if c.Pool.ExpiringSoon != "" {
		if c.ExpiringSoonDur, err = time.ParseDuration(c.Pool.ExpiringSoon); err != nil {
			return fmt.Errorf("pool.expiring_soon: %w", err)
		}
	}
	if c.Pool.BreakerThreshold <= 0 {
		c.Pool.BreakerThreshold = 3
	}
	if c.Pool.DegradeThreshold <= 0 {
		c.Pool.DegradeThreshold = 5
	}
	if c.Pool.IdleWeightMax <= 0 {
		c.Pool.IdleWeightMax = 5
	}
	if c.Pool.MaxInFlight < 0 {
		// 负数不是「不限」：池以 >0 为限流判据，夹成 0 等于把非法值静默变成最宽松档。
		log.Printf("config: pool.max_in_flight=%d 非法（负数），回退默认 3", c.Pool.MaxInFlight)
		c.Pool.MaxInFlight = 3
	}
	// 显式 0/负数直接报错（面板填 0 就该得到"必须 > 0"，而不是被静默改成 120）；
	// 键缺席时 Default() 已给 120，所以老配置不会因此启动失败。
	if c.Upstream.TimeoutSeconds <= 0 {
		return fmt.Errorf("upstream.timeout_seconds must be > 0")
	}
	// 首字节缺省回落短超时（保"首字节前换号"语义）；流内空闲缺省走内置大值。
	if c.Upstream.HeaderTimeoutSeconds <= 0 {
		c.Upstream.HeaderTimeoutSeconds = c.Upstream.TimeoutSeconds
	}
	if c.Upstream.IdleTimeoutSeconds <= 0 {
		c.Upstream.IdleTimeoutSeconds = 300
	}
	// 域名刷新周期：0 是「没填」而不是「立即/关闭」，与 timeout 那组同理，缺省补 6 小时。
	if c.Upstream.HostDiscoveryHours <= 0 {
		c.Upstream.HostDiscoveryHours = 6
	}
	// Max 面缺省补 chat_v3：MAX_FUNCTION 空串是「没填」，不是「不换面」——
	// 不换面就等于 Max 永远不生效（面板默认面上游没声明大窗口），那是个静默失效的坑。
	if strings.TrimSpace(c.Upstream.MaxFunction) == "" {
		c.Upstream.MaxFunction = "chat_v3"
	}
	if c.DefaultModel == "" {
		c.DefaultModel = "glm-5.2"
	}
	// models 开关/映射：清掉空项与自映射。空串会变成面板上一个没有名字的开关，
	// 自映射（a → a）则只会让「映射优先」那条分支白白抢在真名解析前面。
	if len(c.Models.Disabled) > 0 {
		out := c.Models.Disabled[:0]
		for _, d := range c.Models.Disabled {
			if d = strings.TrimSpace(d); d != "" {
				out = append(out, d)
			}
		}
		c.Models.Disabled = out
	}
	for k, v := range c.Models.Aliases {
		k2, v2 := strings.TrimSpace(k), strings.TrimSpace(v)
		if k2 == "" || v2 == "" || strings.EqualFold(k2, v2) {
			delete(c.Models.Aliases, k)
			continue
		}
		if k2 != k {
			delete(c.Models.Aliases, k)
			c.Models.Aliases[k2] = v2
		}
	}
	if c.Logging.RequestArchiveRetentionDays <= 0 {
		c.Logging.RequestArchiveRetentionDays = 7
	}
	if c.Logging.RequestArchiveMaxMB <= 0 {
		c.Logging.RequestArchiveMaxMB = 64
	}
	if c.Listen == "" {
		c.Listen = ":7864"
	}
	if !strings.HasPrefix(c.Listen, ":") && !strings.Contains(c.Listen, ":") {
		// 裸端口补成 ":7864" = 监听**所有网卡**，不是仅本机。默认绑定不动（线上靠它），
		// 只把后果说清楚——运维以为「7864」是本机端口时，面板其实是全网可达的。
		log.Printf("config: listen=%q 是裸端口 → 按所有网卡监听（:%s）；要仅本机请显式写 127.0.0.1:%s",
			c.Listen, c.Listen, c.Listen)
		c.Listen = ":" + c.Listen
	}
	// 空数组/null 会覆盖掉 Default() 的时点（键缺席才保留），在此补齐：
	// 空 = 未配置 → 回落默认；「禁用」一律走 *_enabled=false。
	if len(c.Schedule.CheckinHours) == 0 {
		c.Schedule.CheckinHours = []int{9}
	}
	if len(c.Schedule.KeepaliveHours) == 0 {
		c.Schedule.KeepaliveHours = []int{3}
	}
	if c.Schedule.BalanceRefreshEnabled {
		if c.Schedule.BalanceRefreshMinutes <= 0 {
			c.Schedule.BalanceRefreshMinutes = 5
		}
		c.BalanceRefreshInt = time.Duration(c.Schedule.BalanceRefreshMinutes) * time.Minute
	} else {
		c.BalanceRefreshInt = 0
	}
	if err := c.validateScheduleHours(); err != nil {
		return err
	}
	return c.normalizePrompt()
}

// normalizePrompt 校验 prompt.mode 并确定 PromptText（custom/append 用）。
// mode 非法 → 报错（不静默回落某一分支）。
//
// 正文来源优先级：prompt.text > prompt.file（旧配置）> 内置默认。text 优先是因为面板
// 直接编辑文本才是可用形态；file 兜底只是为了老配置换版本时不至于静默失去提示词。
func (c *Config) normalizePrompt() error {
	switch m := strings.ToLower(strings.TrimSpace(c.Prompt.Mode)); m {
	case "", "passthrough":
		c.Prompt.Mode = "passthrough"
	case "custom":
		c.Prompt.Mode = "custom"
	case "append":
		c.Prompt.Mode = "append"
	default:
		return fmt.Errorf("prompt.mode: %q 不是合法值（passthrough / custom / append）", c.Prompt.Mode)
	}
	c.PromptText = ""
	if c.Prompt.Mode != "custom" && c.Prompt.Mode != "append" {
		return nil
	}
	if txt := c.Prompt.Text; strings.TrimSpace(txt) != "" {
		c.PromptText = txt
		return nil
	}
	// 旧配置兜底：file 读到的正文当场迁进 Text，下一次保存就固化进配置。
	if f := strings.TrimSpace(c.Prompt.File); f != "" {
		text, err := prompt.Load(c.Prompt.Mode, f)
		if err != nil {
			return err
		}
		c.PromptText, c.Prompt.Text = text, text
		return nil
	}
	// 两者都空 = 内置默认（与面板「留空用内置默认」的口径一致）。
	text, err := prompt.Load(c.Prompt.Mode, "")
	if err != nil {
		return err
	}
	c.PromptText = text
	return nil
}

// validateScheduleHours 校验排程时点落在 0-23，错误信息指向正确的开关。
func (c *Config) validateScheduleHours() error {
	if err := checkHourRange("schedule.checkin_hours", "checkin_enabled", c.Schedule.CheckinHours); err != nil {
		return err
	}
	return checkHourRange("schedule.keepalive_hours", "keepalive_enabled", c.Schedule.KeepaliveHours)
}

func checkHourRange(field, switchKey string, hours []int) error {
	for _, h := range hours {
		if h < 0 || h > 23 {
			return fmt.Errorf("%s: %d 不是合法小时（0-23）；如要关闭该任务请设 schedule.%s=false", field, h, switchKey)
		}
	}
	return nil
}

// Clone 复制配置（含切片），供面板读写，避免改到进程内原件。
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	cp := *c
	cp.Schedule.CheckinHours = append([]int(nil), c.Schedule.CheckinHours...)
	cp.Schedule.KeepaliveHours = append([]int(nil), c.Schedule.KeepaliveHours...)
	// models 段必须深拷：它是唯一一张会被面板增量改写的表，浅拷会让「保存前」的
	// 快照与「保存后」的配置共用同一个切片/映射，回滚与回显都会看到以后的值。
	cp.Models.Disabled = append([]string(nil), c.Models.Disabled...)
	if c.Models.Aliases != nil {
		cp.Models.Aliases = make(map[string]string, len(c.Models.Aliases))
		for k, v := range c.Models.Aliases {
			cp.Models.Aliases[k] = v
		}
	}
	return &cp
}

// ParseBody 把面板提交的 JSON 合并进当前配置（含 api_key：面板可以改密钥，改完立即生效）。
func ParseBody(base *Config, raw []byte) (*Config, error) {
	if base == nil {
		base = Default()
	}
	c := base.Clone()
	if err := json.Unmarshal(raw, c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if err := c.normalize(); err != nil {
		return nil, err
	}
	return c, nil
}

// 所有配置项都热生效：保存即改，没有「改了要重启」的字段。
//
// 每个子系统都提供了运行时 setter，保存路径（cmd/server/main.go 的 SaveConfig 闭包）里逐个下发：
// 池限制、运行期设置、出站身份/超时、会话粘性与 GC、排程时点/开关/余额周期、请求归档、
// 使用台账、池状态文件、凭证目录、域名自动跟进、监听地址。所以这里不再有需要「提示重启」的清单。

// SaveFile 原子写入配置。api_key 就写面板/文件当前的值——单一来源，不搞第二份。
func SaveFile(path string, c *Config) error {
	out := *c
	raw, err := json.MarshalIndent(&out, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	// 走 safefile：临时文件 fsync 后才 rename；Docker 里 config.json 常常是单文件
	// bind mount，rename 覆盖会 EBUSY，这时它会降级成原地覆写（否则面板改任何设置
	// 都报 "rename /app/config.json.tmp /app/config.json: device or resource busy"）。
	return safefile.Write(path, raw, 0o600)
}
