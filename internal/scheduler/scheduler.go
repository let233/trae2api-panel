// Package scheduler 定时任务：每日签到 + token 保活 + 周期余额刷新。
// 签到成功后重新查积分，积分 > 0 的冷却账号自动解冻（只在这一条路径上解冻，见
// RunBalanceRefresh 的说明）。
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
	"traework2api/internal/upstream"
)

// Config 调度器依赖。
//
// 时点集合、开关与余额周期都能热改（面板保存后直接调 Apply，无需重启）：字段由
// Apply 换入，正在跑的循环收到 reconfig 信号后重建下一次触发时刻与 ticker，
// 不会继续拿旧配置跑。
type Config struct {
	Pool     *pool.Pool
	Upstream *upstream.Client

	CheckinHours   []int // 每日签到时点，默认 [9]
	KeepaliveHours []int // token 保活时点，默认 [3]

	CheckinEnabled   bool // 默认 true
	KeepaliveEnabled bool // 默认 true

	// BalanceRefreshInterval > 0 时按它周期刷余额（0 = 不启动）。
	BalanceRefreshInterval time.Duration

	// ProbeCredential 判断一枚 Token 上游还认不认（panel.probeCredential：签到状态 → 额度快照）。
	//
	// 保活用它做「token-first」兜底：换票被拒时先探 Token，Token 还活着就只丢那枚死票，
	// 不把账号下线。导入来的号（票绑在别人设备上）换票必败，没有这一步就是每天自毁一批好号
	// ——2026-12 真机踩到过：导入 26 个号后首轮保活把 3 个 ug 族仍然 200 的号下线了。
	// 为 nil 时退回旧行为（换票被拒即下线）。
	ProbeCredential func(a *auth.Auth) error
}

// 面板签到可辨识的账号状态。
var (
	ErrNotFound = errors.New("account not found")
	ErrDisabled = errors.New("account disabled")
)

// Scheduler 调度器。
type Scheduler struct {
	cfg Config
	mu  sync.RWMutex
	// checkinLock / refreshLock 单飞锁：整点时点、每小时补签 ticker、面板按钮、启动补跑
	// 都可能同时进来。同一账号被两路送进 claim = 秒级二次 claim，而上游原注释说
	// 「秒级内的第二次 claim 会延长限流窗口」——所以同一任务同时只允许一轮。
	checkinLock sync.Mutex
	refreshLock sync.Mutex
	// grantMu / lastGrant 活动领取的日闸：补签扫描每小时都会走到 CheckinUID，
	// 不设闸就是每小时 3 次上游请求/号。按本地日期记，跨天自动放行。
	grantMu   sync.Mutex
	lastGrant map[string]string

	// reconfig 配置热改信号：Apply 换完字段后非阻塞地发一个，正在跑的
	// 主循环/余额循环/补签循环据此重建下一次触发时刻与 ticker。
	reconfig chan struct{}
}

// New 构建。
func New(cfg Config) *Scheduler {
	if len(cfg.CheckinHours) == 0 {
		cfg.CheckinHours = []int{9}
	}
	if len(cfg.KeepaliveHours) == 0 {
		cfg.KeepaliveHours = []int{3}
	}
	return &Scheduler{cfg: cfg, lastGrant: map[string]string{}, reconfig: make(chan struct{}, 1)}
}

// allHours 当前启用的全部触发时点（两个任务都关掉时为空 → 主循环无事可做）。
func (s *Scheduler) allHours() []int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []int
	if s.cfg.CheckinEnabled {
		out = append(out, s.cfg.CheckinHours...)
	}
	if s.cfg.KeepaliveEnabled {
		out = append(out, s.cfg.KeepaliveHours...)
	}
	return out
}

// Status 排程现状：面板显示「下次签到/保活几点」。时点是本地小时，关掉的任务不排。
type Status struct {
	CheckinEnabled     bool   `json:"checkin_enabled"`
	CheckinHours       []int  `json:"checkin_hours"`
	CheckinNext        string `json:"checkin_next,omitempty"` // RFC3339
	KeepaliveEnabled   bool   `json:"keepalive_enabled"`
	KeepaliveHours     []int  `json:"keepalive_hours"`
	KeepaliveNext      string `json:"keepalive_next,omitempty"`
	BalanceIntervalSec int    `json:"balance_interval_sec,omitempty"`
}

// Status 返回当前排程（只读快照）。上次执行不在服务端留痕（日志里有），这里只报下一次。
func (s *Scheduler) Status() Status {
	now := time.Now()
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := Status{
		CheckinEnabled:     s.cfg.CheckinEnabled,
		CheckinHours:       s.cfg.CheckinHours,
		KeepaliveEnabled:   s.cfg.KeepaliveEnabled,
		KeepaliveHours:     s.cfg.KeepaliveHours,
		BalanceIntervalSec: int(s.cfg.BalanceRefreshInterval / time.Second),
	}
	if st.CheckinEnabled {
		if t := nextFire(now, s.cfg.CheckinHours); !t.IsZero() {
			st.CheckinNext = t.Format(time.RFC3339)
		}
	}
	if st.KeepaliveEnabled {
		if t := nextFire(now, s.cfg.KeepaliveHours); !t.IsZero() {
			st.KeepaliveNext = t.Format(time.RFC3339)
		}
	}
	return st
}

// nextFire 返回 now 之后最近的一个整点触发时间；hours 为本地小时（0-23）。
func nextFire(now time.Time, hours []int) time.Time {
	var earliest time.Time
	for _, h := range hours {
		t := time.Date(now.Year(), now.Month(), now.Day(), h, 0, 0, 0, now.Location())
		if !t.After(now) {
			// 日历日 +1（Date 会归一 DST），不是 +24h：春季跳表那天 +24h 会把时点漂到
			// 隔壁小时（3/7 03:00 EST + 24h = 3/8 04:00 EDT），那一档就被静默跳过。
			t = time.Date(now.Year(), now.Month(), now.Day()+1, h, 0, 0, 0, now.Location())
		}
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	return earliest
}

// Apply 热改排程（时点、开关、余额周期、依赖）。面板保存配置后直接调，
// 无需重启：字段换入后给正在跑的循环发一个 reconfig 信号，让它们按新配置重建。
func (s *Scheduler) Apply(cfg Config) {
	if len(cfg.CheckinHours) == 0 {
		cfg.CheckinHours = []int{9}
	}
	if len(cfg.KeepaliveHours) == 0 {
		cfg.KeepaliveHours = []int{3}
	}
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
	s.notifyReconfig()
}

// notifyReconfig 非阻塞地发一个热改信号（容量 1，多次改只留一个，不必排队）。
func (s *Scheduler) notifyReconfig() {
	select {
	case s.reconfig <- struct{}{}:
	default:
	}
}

// balanceInterval 当前余额刷新周期（0 = 不刷）。
func (s *Scheduler) balanceInterval() time.Duration {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.BalanceRefreshInterval
}

// checkinEnabled 当前签到开关。
func (s *Scheduler) checkinEnabled() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.CheckinEnabled
}

// Run 启动全部后台循环，阻塞直到 ctx 取消。
//
// 三条循环（整点主循环、余额周期、签到补签）都在这里拉起，并且都会监听 reconfig：
// 面板改排程时 Apply 一发信号，它们立刻按新配置重建，不会继续拿旧配置跑。
func (s *Scheduler) Run(ctx context.Context) {
	go s.runBalanceLoop(ctx)
	go s.runCheckinRetryLoop(ctx)
	s.runHourlyLoop(ctx)
}

// runHourlyLoop 整点主循环：按当前启用的时点等到下一档，到点执行签到/保活。
//
// 从**计划时点**推进而不是每轮 time.Now()：任务耗时跨过相邻两档时点时，用墙上时间
// 重算 nextFire 会看到「下一档已经过去」，直接跳到次日，把中间那档静默吞掉。
func (s *Scheduler) runHourlyLoop(ctx context.Context) {
	for {
		hours := s.allHours()
		if len(hours) == 0 {
			// 两个任务都关了：没有时点要等。躺到热改或退出，别空转 nextFire。
			select {
			case <-ctx.Done():
				return
			case <-s.reconfig:
				continue
			}
		}
		next := nextFire(time.Now(), hours)
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.reconfig:
			// 时点/开关热改：重算下一次触发时刻，别用旧时点继续等。
			timer.Stop()
		case <-timer.C:
			fired := next
			timer.Stop()
			hours = s.allHours()
			if len(hours) == 0 {
				continue
			}
			next = nextFire(fired, hours)
			h := fired.Hour()
			s.mu.RLock()
			doCheckin := s.cfg.CheckinEnabled && contains(s.cfg.CheckinHours, h)
			doKeepalive := s.cfg.KeepaliveEnabled && contains(s.cfg.KeepaliveHours, h)
			s.mu.RUnlock()
			if doCheckin {
				s.RunCheckinNow()
			}
			if doKeepalive {
				s.RunRefreshNow()
			}
		}
	}
}

// checkinRefreshSkew 签到前预刷新窗口：access token 剩不到这么久就先换一张。
const checkinRefreshSkew = 2 * time.Hour

// checkinGap / checkinGapJitter 多账号签到之间的间隔（基准 + 0..jitter 抖动）。
// 上游按设备/时段限流，背靠背连签容易吃到 9074「当前参与用户太多」——star620/TraeTools
// 用的是同一手（账号间 3~6s 随机间隔）。三条号也就多花 ~10s，且这是小时级任务。
// 变量而非常量：测试要把它置 0，不然每条用例白等十几秒。
var checkinGap, checkinGapJitter = 3 * time.Second, 3 * time.Second

// checkinPace 两个账号之间该等多久；<=0 表示不等（测试）。
func checkinPace() time.Duration {
	if checkinGap <= 0 {
		return 0
	}
	d := checkinGap
	if checkinGapJitter > 0 {
		d += time.Duration(rand.Int64N(int64(checkinGapJitter)))
	}
	return d
}

// bumpCheckinDevice 换一套 ug 族设备指纹（9074 限流 / 9095 设备维度已签时用）。
// 失败只记日志：换指纹是补救动作，它失败不该把这次签到的结论改掉。
func (s *Scheduler) bumpCheckinDevice(uid string) {
	seed, ok, err := s.cfg.Pool.BumpDeviceSeed(uid)
	switch {
	case !ok:
		log.Printf("checkin device bump %s: 账号不在池里", uid)
	case err != nil:
		log.Printf("checkin device bump %s: seed=%d 落盘失败: %v", uid, seed, err)
	default:
		log.Printf("checkin device bump %s: 已换设备指纹 seed=%d", uid, seed)
	}
}

// banIfDead 遇到凭证级失效（401 / 换票被拒 / 没有 refreshToken）就立刻下线这个号。
//
// 保活、签到换票、签到重试三条路径共用同一处置：这类错重试一百次结论都一样，
// 留在池里只会每天多打一次上游、多刷一条同样的日志。
func (s *Scheduler) banIfDead(uid string, err error, where string) {
	if !upstream.IsCredentialDead(err) {
		return
	}
	if s.cfg.Pool.BanCredential(uid, upstream.BanReason(err)) {
		log.Printf("%s: uid=%s 凭证失效 — 已立即下线（重新登录后手工启用）", where, uid)
	}
}

// isSessionDead 上游判定的「凭证失效」（401/1001 家族）：签到路径据此换票重试一次。
func isSessionDead(err error) bool {
	var ue *upstream.Error
	return errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead
}

// checkinRetryInterval 补签扫描间隔。
//
// 上游 claim 的 9074（「当前参与用户太多」）此前误判为纯时段性拥塞；2026-10-02 实测：
// 零星设备头会被系统性拒绝（三天 ~150 次全灭），完整客户端伪装头（headers.go ug 族）
// 修复后一次通过。每小时重扫保留作波动保险。
// 变量而非常量只为测试能把它调小。
var checkinRetryInterval = time.Hour

// checkinRetryDue 补签扫描此刻是否该放行。
//
// 上游签到日切是自然日 00:00，而补签 loop 原本每小时**无条件**扫一遍，于是日切
// 之后的第一次扫描就把签到做掉了（进程 :30 分启动 → 00:30 五个号全部 ok +100）。
// 后果是 checkin_hours 形同虚设：9 点那轮跑过去只能拿到 already checked in，
// 签到包的到期时刻还跟着提前了 8 个半小时（FEFO 下这 100 分更早进入优先消耗）。
// 补签的语义是「计划时点没签上之后的兜底」，不是「提前签」——所以计划时点之前
// 一律不放行。取最早一档：多档配置（如 [9,21]）下过了首档就该补。
func (s *Scheduler) checkinDue(now time.Time) bool {
	s.mu.RLock()
	hours := append([]int(nil), s.cfg.CheckinHours...)
	s.mu.RUnlock()
	if len(hours) == 0 {
		return true // 没配置计划时点 = 不设闸，行为同旧版
	}
	return now.Hour() >= slices.Min(hours)
}

// runCheckinRetryLoop 当天补签：每小时扫一遍，没签上的账号在下一个整点还有机会。
//
// 反复扫是安全的：CheckinUID 先查 status，已签的账号直接跳过（幂等），签到域冷却中的账号
// 也会被 byUrgency 跳过——上游拥塞时不会退化成连打。
// 「进程起来先扫一遍」不在这里做：`catchUpCheckin` 已经负责启动补跑，重复调用会对上游连打两次。
// 只在该签的时段扫：checkinRetryDue 挡掉计划时点之前的轮次，否则上游日切一过
// （00:00）补签就把计划时点抢了，配置里写的几点从此不再生效。
// ponytail: 固定 1 小时。要更密/更疏就把它做成配置项。
// 监听 reconfig：开关一关就立刻停止补签，不用等下一个小时。
func (s *Scheduler) runCheckinRetryLoop(ctx context.Context) {
	t := time.NewTicker(checkinRetryInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.reconfig:
			// 配置热改：开关/时点变了，下一轮按新配置判（不必等满一小时）。
		case <-t.C:
			if s.checkinEnabled() && s.checkinDue(time.Now()) {
				s.RunCheckinNow()
			}
		}
	}
}

// runBalanceLoop 周期刷新余额；周期由配置决定（<=0 时不 tick，只等热改）。
//
// 监听 reconfig：周期或开关一改就重建 ticker；从「开着」改成「关闭」时停掉 ticking
// 但保持存活，等用户再打开时能立刻恢复——退出 loop 就再也没人能把它拉起来了。
func (s *Scheduler) runBalanceLoop(ctx context.Context) {
	var ticker *time.Ticker
	var ch <-chan time.Time
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	if d := s.balanceInterval(); d > 0 {
		ticker = time.NewTicker(d)
		ch = ticker.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.reconfig:
			if ticker != nil {
				ticker.Stop()
				ticker = nil
			}
			if d := s.balanceInterval(); d > 0 {
				ticker = time.NewTicker(d)
				ch = ticker.C
			} else {
				ch = nil
			}
		case <-ch:
			s.RunBalanceRefresh()
		}
	}
}

// entUsageOf 拉一次额度并写进池子，返回**口径感知**的快照。
//
// 用 UserEntUsageDetail 而不是老接口 UserEntUsage：国际版是**美元**计费、积分恒 0
// （2026-10-15 实测 is_dollar_usage_billing=true、basic_usage_limit=1、basic_usage_amount=0.00059），
// 老接口把国际号的额度一律读成 0，面板就显示成「无额度」——那不是上游的真实状态。
func (s *Scheduler) entUsageOf(uid string, a *auth.Auth) (upstream.EntUsage, error) {
	u, err := s.cfg.Upstream.UserEntUsageDetailFast(a) // 走独立 BalanceCli，不被 chat SSE 堵死
	if err != nil {
		return u, err
	}
	s.cfg.Pool.SetBalance(uid, pool.Balance{
		Unit: u.Unit, Remain: u.Remain, Total: u.Total, Used: u.Used,
		UsedUSD: u.UsedUSD, LimitUSD: u.LimitUSD,
		ExpireCredits: u.ExpireCredits,
	}, u.Expire)
	return u, nil
}

// RunBalanceRefresh 刷新全部账号的积分与到期时间；返回查询失败的账号数。
//
// 与签到的区别：只读余额，不刷 token、**不解冻**。"余额 > 0 就解冻"是签到那一步的语义
// （用户手动签到就是为了解冻），套到周期刷新上会让熔断/降权/计划冷却每 5 分钟被清一次，
// 等于这些机制不存在。
func (s *Scheduler) RunBalanceRefresh() int {
	failed := 0
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled {
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			continue
		}
		if _, err := s.entUsageOf(st.UID, a); err != nil {
			failed++
			continue
		}
	}
	if failed > 0 {
		log.Printf("balance refresh: %d 个账号查询失败", failed)
	}
	return failed
}

func contains(hours []int, h int) bool {
	for _, v := range hours {
		if v == h {
			return true
		}
	}
	return false
}

// RunCheckinNow 立即对所有账号执行签到 + 积分刷新 + 解冻。
// 冷却中的账号也参与（签到就是为了解冻它们）；禁用的跳过。
//
// 返回逐账号结果（面板据此回报「本次 +N 分 / 已签 / 失败原因」）与失败列表（日志与 HTTP 状态码用）。
func (s *Scheduler) RunCheckinNow() ([]CheckinResult, []error) {
	// 单飞：整点、补签 ticker、面板按钮、启动补跑四路并发时只放一轮进来。
	if !s.checkinLock.TryLock() {
		log.Printf("[checkin] 上一轮还在跑，跳过这一轮")
		return nil, nil
	}
	defer s.checkinLock.Unlock()
	results := []CheckinResult{} // 非 nil：面板拿到的是 [] 而不是 null
	var errs []error
	for i, uid := range s.byUrgency() {
		if i > 0 {
			time.Sleep(checkinPace()) // 第一个不等；最后一个签完也不用再等
		}
		res, err := s.CheckinUID(uid)
		results = append(results, res)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", uid, err))
		}
	}
	return results, errs
}

// byUrgency 探一轮余额，按最早到期时间升序返回待签 uid；无到期信息的排最后。
// 探失败不剔除账号（仍要去签，失败原因由 CheckinUID 报出来），只是没有紧迫度信息。
// ponytail: 每账号多一次只读探询换准确排序；号多了改成复用上一轮落盘的 expire。
func (s *Scheduler) byUrgency() []string {
	type row struct {
		uid    string
		expire int64
	}
	rows := make([]row, 0)
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled {
			continue
		}
		// 签到域冷却中的账号跳过本轮：上游拥塞时反复重试只会更堵。
		if s.cfg.Pool.CheckinCooling(st.UID) {
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		// 判据是 **Token**，不是 refreshToken：签到只吃 Cloud-IDE-JWT（ug 族接口不签名），
		// 只有 Token 的号（Trae2api-cn 里 add_account 的标准形态）照样能签到。
		if a == nil || strings.TrimSpace(a.JWT()) == "" {
			continue
		}
		// 国际号没有签到接口（EpCheckin* 在国际域全 404），本就不该进签到队列。
		// 这也是为了避免白发一次探询、并把它排除在「待签」计数之外——真正的兜底在
		// CheckinUID（所有入口都汇到那里），这里挡不住面板单号按钮那条直调路径。
		if a.Realm() == auth.RealmIntl {
			continue
		}
		expire := int64(0)
		if u, err := s.entUsageOf(st.UID, a); err == nil {
			expire = u.Expire
		}
		rows = append(rows, row{uid: st.UID, expire: expire})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i].expire, rows[j].expire
		if a == 0 {
			return false // 无到期信息排最后
		}
		if b == 0 {
			return true
		}
		return a < b
	})
	uids := make([]string, 0, len(rows))
	for _, r := range rows {
		uids = append(uids, r.uid)
	}
	return uids
}

// CheckinResult 单个账号的签到结果，给面板如实回报用：
// 用户签完得知道「本次拿了多少分」，而不是只看到一句「签到完成」。
type CheckinResult struct {
	UID      string `json:"uid"`
	Nickname string `json:"nickname,omitempty"`
	Status   string `json:"status"`            // ok | already | skipped（上游未开）| failed
	Credits  int64  `json:"credits,omitempty"` // 本次到账（仅 ok 非 0，取上游 status 告知的可领额度）
	Reason   string `json:"reason,omitempty"`  // 失败原因原文
	// Grants 本轮活动/权益领取的逐条结论（每天只跑一次，见 grantOnce）。
	// 只报「哪条、什么结果」，不报积分——领取接口没有可信的到账额度。
	Grants string `json:"grants,omitempty"`
}

// grantOnce 每个账号每天领一次活动/权益，返回给人看的一句话结论（空=跳过或没得领）。
// 失败不写日闸：网络/解析问题下一轮还能再试。
func (s *Scheduler) grantOnce(uid string, a *auth.Auth) string {
	day := time.Now().Format("2006-01-02")
	s.grantMu.Lock()
	done := s.lastGrant[uid] == day
	s.grantMu.Unlock()
	if done {
		return ""
	}
	notes, err := s.cfg.Upstream.ClaimActivities(a)
	if err != nil {
		log.Printf("[grant] %s: %v", uid, err)
		return ""
	}
	s.grantMu.Lock()
	s.lastGrant[uid] = day
	s.grantMu.Unlock()
	if len(notes) == 0 {
		return ""
	}
	out := strings.Join(notes, "；")
	log.Printf("[grant] %s: %s", uid, out)
	return out
}

// CheckinUID 签到并按剩余积分解冻单个账号。禁用返回 ErrDisabled。
// 返回的 CheckinResult 说明这次到底发生了什么（含本次拿到的积分），错误路径同样带结果。
func (s *Scheduler) CheckinUID(uid string) (CheckinResult, error) {
	res := CheckinResult{UID: uid}
	st, ok := s.cfg.Pool.Status(uid)
	if !ok {
		return res, ErrNotFound
	}
	res.Nickname = st.Nickname
	if st.Disabled {
		return res, ErrDisabled
	}
	a := s.cfg.Pool.AuthByUID(uid)
	// 只认 Token：签到走 ug 接口，Authorization 就是这枚 Cloud-IDE-JWT，与换票无关。
	if a == nil || strings.TrimSpace(a.JWT()) == "" {
		return res, fmt.Errorf("这个号没有可用的 Token（cloudIdeJwt），无法签到：到面板「添加账号」粘贴新的 Token")
	}
	// 国际号：没有签到接口（国际域 EpCheckin* 全 404，2026-10-02 实测），按「上游未开」跳过，
	// **不当失败**。守卫放这一处而不是各调用方：签到入口有三个（面板单号按钮直接调、
	// 批量/补签扫描经 byUrgency、启动补跑），放调用方只会漏掉下一个——原先只在 byUrgency
	// 跳过，面板单号按钮就仍回 502「国际版没有签到/积分接口」。
	if a.Realm() == auth.RealmIntl {
		res.Status = "skipped"
		res.Reason = "国际版没有签到接口"
		// 顺手刷一次余额与到期时间（国际版有 v1 额度接口），这一轮不白跑。
		// 走 entUsageOf 才会把美元口径写进去：老接口对国际号恒读成 0 积分。
		if _, err := s.entUsageOf(uid, a); err != nil {
			log.Printf("ent-usage(intl) %s: %v", uid, err)
		}
		return res, nil
	}
	// 签到前把 access token 换新的：9 点签到离上一次保活（凌晨 3 点）有段距离，拿一张
	// 已过期的票只会白跑一轮（照 wild-work：2h 内到期就先刷）。刷失败不在这里报错——真有
	// 问题会让下面的 status 调用如实暴露，那条错误信息比「刷新失败」更贴题。
	// 但**真刷了就得落盘**：上游此时已轮换 refreshToken，盘上留旧票的话，进程在下次成功
	// 刷新前重启 → 该号被判 session 失效并自动禁用（要人工重登）。
	// token-only 号没有 refreshToken 可换：预刷新整段跳过（它对换票的报错只会把人误导成
	// 「签到失败」）。Token 真过期时下面的 status 会如实回 401，走「换票重试」那条路，
	// 那时没有 RT 就是确定性失效，照常下线并提示去重贴 Token。
	if a.RefreshTokenValue() == "" {
	} else if refreshed, err := s.cfg.Upstream.RefreshTokenIfNeeded(a, checkinRefreshSkew); err != nil {
		log.Printf("checkin refresh %s: %v", uid, err)
		s.banIfDead(uid, err, "checkin refresh")
	} else if refreshed {
		if serr := a.SaveAtomic(); serr != nil {
			log.Printf("checkin refresh %s: 新票落盘失败: %v", uid, serr)
		}
	}
	checkedIn, reward, enable, serr := s.cfg.Upstream.CheckinStatus(a)
	// token 被别处轮换/提前吊销 → status 报 session 失效：换一张新票再查一次，别把
	// 「票过期」记成签到失败（这条只重试一次，重试前必须真的换到了新票）。
	if isSessionDead(serr) {
		if rerr := s.cfg.Upstream.RefreshToken(a); rerr != nil {
			log.Printf("checkin token refresh %s: %v", uid, rerr)
			s.banIfDead(uid, rerr, "checkin token refresh")
		} else {
			// RefreshToken 一定轮换了票，同样必须落盘（理由同上）。
			if serr := a.SaveAtomic(); serr != nil {
				log.Printf("checkin token refresh %s: 新票落盘失败: %v", uid, serr)
			}
			if checkedIn, reward, enable, serr = s.cfg.Upstream.CheckinStatus(a); serr == nil {
				log.Printf("checkin status %s: status ok after token refresh", uid)
			}
		}
	}
	var checkinErr error
	switch {
	case serr != nil:
		checkinErr = serr
		log.Printf("checkin status %s: %v", uid, serr)
	case checkedIn:
		res.Status = "already"
		log.Printf("checkin %s: already checked in", uid)
	case !enable:
		// 上游把签到关了这个账号（enable=false）：什么都没做，如实报出来。
		res.Status = "skipped"
		log.Printf("checkin %s: upstream disabled (enable=false)", uid)
	default:
		claimErr := s.claimWithRetry(a)
		switch {
		case claimErr == nil:
			// 交给下面的复核判定
		case errors.Is(claimErr, upstream.ErrCheckinAlready):
			// 9095「今日已签到」**不能**当「本账号已签」：上游这条信息是**设备维度**的，
			// 同一台设备可能已经替另一个账号签过（Trae2api-cn 原注释：只有 status 能定论）。
			// 不换设备的话下一轮还会回 9095——所以顺手换一套指纹，再由复核给结论。
			s.bumpCheckinDevice(uid)
			log.Printf("checkin %s: claim 9095（设备维度已签）→ 换设备指纹，以 status 复核", uid)
		default:
			checkinErr = claimErr
			log.Printf("checkin claim %s: %v", uid, claimErr)
			// 9074「当前参与用户太多」同样是设备维度限流：换一套指纹让**下一轮**脱开旧标记。
			// 这里刻意不立刻重试——上游原注释说秒级内第二次 claim 会延长限流窗口
			// （Trae2api-cn trae_client.py），补签扫描/手动点击自然带新身份再试。
			if upstream.IsCheckinRateLimited(claimErr) {
				s.bumpCheckinDevice(uid)
			}
		}
		// 复核（claim 成功与 9095 两条路径都要走）：只有 status 说 checked_in 才算签上。
		// claim 回 code 0 不等于真签上（上游偶发只回执不落账）；9095 更是设备维度信息。
		if checkinErr == nil {
			if verified, _, _, verr := s.cfg.Upstream.CheckinStatus(a); verr != nil {
				checkinErr = fmt.Errorf("签到复核失败：%w", verr)
				log.Printf("checkin verify %s: %v", uid, verr)
			} else if !verified {
				checkinErr = &upstream.BusinessError{Message: "签到复核未通过：上游仍报未签到"}
				log.Printf("checkin verify %s: status still checked_in=false", uid)
			} else {
				res.Status, res.Credits = "ok", reward
				log.Printf("checkin %s: ok +%d", uid, reward)
			}
		}
	}
	if res.Status == "" {
		res.Status = "failed"
	}
	if checkinErr != nil {
		res.Reason = checkinErr.Error()
	}
	// 活动/权益领取：签到判定之后顺手做（每天一次）。只在签上了/今天已签时做——
	// 签到失败说明上游这会儿不好用（多半是 9074 拥塞），再打三条领取接口只会更堵。
	if checkinErr == nil && (res.Status == "ok" || res.Status == "already") {
		res.Grants = s.grantOnce(uid, a)
	}
	u, err := s.entUsageOf(uid, a)
	if err != nil {
		log.Printf("ent-usage %s: %v", uid, err)
		return res, err
	}
	// 先落余额与到期时间（签到后的新值），再谈解冻/冷却。
	// 「签到解冻」（ReenableIfCredits 在 remain>0 时清网关冷却）**只在成功路径上做**：
	// 失败路径也调它，等于一次失败签到顺手把 12h 计划冷却冲掉。它不碰签到域冷却，
	// 所以下面那条路径不会把签到冷却冲掉。
	//
	// 这里传积分口径的 u.Remain：签到只存在于国内路径（国际版在本函数开头就 return 了），
	// 所以拿到的必然是积分口径，美元号的 0 不会走进来。
	if checkinErr == nil {
		s.cfg.Pool.ReenableIfCredits(uid, u.Remain)
		s.cfg.Pool.ClearCheckinCooldown(uid)
		return res, nil
	}
	// 签到失败：记一次签到域冷却，避免下一轮对拥塞的上游反复重试
	// （9074「当前参与用户太多」是上游拥塞，重试只会更堵）。
	// 只挡签到轮次，不进网关选号——对话额度跟签到接口拥塞无关。
	if d, ok := checkinCooldown(checkinErr); ok {
		s.cfg.Pool.CooldownCheckin(uid, d, checkinErr.Error())
	}
	return res, checkinErr
}

// checkinCooldown 按签到失败类型决定冷却时长。
// 业务失败（HTTP 200 + 非 0 业务码）不会因重试而改变，短冷却只为不再连打上游；
// plan 权益不足要等很久，给长冷却。
func checkinCooldown(err error) (time.Duration, bool) {
	var be *upstream.BusinessError
	if errors.As(err, &be) {
		if be.Code == 1005 {
			return 12 * time.Hour, true
		}
		return 5 * time.Minute, true
	}
	var ue *upstream.Error
	if errors.As(err, &ue) && ue.Kind == upstream.ErrSoftRate {
		return time.Minute, true
	}
	return 0, false
}

// claimWithRetry 只在网络层失败时重试一次。
// 业务失败与 HTTP 错误不会因重试而改变，重试只会成倍增加上游请求、触发风控。
func (s *Scheduler) claimWithRetry(a *auth.Auth) error {
	err := s.cfg.Upstream.CheckinClaim(a)
	if err == nil || !isNetworkError(err) {
		return err
	}
	time.Sleep(time.Second)
	return s.cfg.Upstream.CheckinClaim(a)
}

// isNetworkError 判断是否传输层失败：http.Client 会把传输错误包成 *url.Error，
// 而 HTTP 4xx/5xx 与业务失败走的是 *upstream.Error / *upstream.BusinessError。
func isNetworkError(err error) bool {
	var uerr *url.Error
	return errors.As(err, &uerr)
}

// CatchUp 启动补跑：已过当天最早的签到时点就补签一次。
// 排程定在 9 点而进程 10 点才起来是常态，不补跑等于当天整天不签。
//
// 不记台账：CheckinUID 先探上游状态，已签到不会重复 claim，
// 代价是进程当天反复重启时会多几次只读探询。
func (s *Scheduler) CatchUp() {
	s.mu.RLock()
	enabled := s.cfg.CheckinEnabled
	hours := append([]int(nil), s.cfg.CheckinHours...)
	s.mu.RUnlock()
	if !enabled || len(hours) == 0 {
		return
	}
	if !s.checkinDue(time.Now()) {
		return
	}
	log.Printf("checkin catch-up: 已过 %d 点签到小时，补跑一轮", slices.Min(hours))
	if _, errs := s.RunCheckinNow(); len(errs) != 0 {
		log.Printf("checkin catch-up: %d 个账号失败", len(errs))
	}
}

// probeToken 有注入就用注入的探活，没有则视为「探不了」（退回旧行为：换票被拒即下线）。
func (s *Scheduler) probeToken(a *auth.Auth) error {
	if s.cfg.ProbeCredential == nil {
		return errors.New("no probe")
	}
	return s.cfg.ProbeCredential(a)
}

// RunRefreshNow 立即对所有账号刷新 token（保活：不看剩余有效期，每天无条件刷一遍）。
//
// 为什么不按 RefreshSkew 只刷快过期的：access token 活 14 天，按「过期前 24h」刷等于
// refresh token 链十天半个月没人碰；上游一旦让它过期就只能重登（掉线）。
// 凭证级失效（401 / 换票被拒）**立即**禁用账号：这类票已经废了，再刷多少次都是同一个
// 401，早一轮下线就少一轮无效上游调用，也让面板上的「需重登」尽早显形。
func (s *Scheduler) RunRefreshNow() {
	// 单飞：与签到同理，保活不该被两路同时跑（同一账号两次 ExchangeToken 会互相轮换掉票）。
	if !s.refreshLock.TryLock() {
		log.Printf("[keepalive] 上一轮还在跑，跳过这一轮")
		return
	}
	defer s.refreshLock.Unlock()
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled {
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.RefreshTokenValue() == "" {
			continue
		}
		if err := s.cfg.Upstream.RefreshToken(a); err != nil {
			log.Printf("refresh %s: %v", st.UID, err)
			if upstream.IsCredentialDead(err) {
				// token-first：换票被拒不等于凭证失效，先问 Token 本身还活不活。
				if pErr := s.probeToken(a); pErr == nil {
					log.Printf("refresh %s: Token 仍有效，只丢弃这枚换不动的 refreshToken", st.UID)
					a.DropRefreshToken()
					if serr := a.SaveAtomic(); serr != nil {
						log.Printf("refresh %s drop RT save: %v", st.UID, serr)
					}
				} else if s.cfg.Pool.BanCredential(st.UID, upstream.BanReason(err)) {
					log.Printf("refresh %s: 凭证失效 — 已立即下线（重新登录后手工启用）", st.UID)
				}
			}
			continue
		}
		s.cfg.Pool.ClearSessionDead(st.UID)
		if err := a.SaveAtomic(); err != nil {
			log.Printf("refresh %s save: %v", st.UID, err)
		}
	}
}
