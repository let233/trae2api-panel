// Package usage 记录并聚合逐请求 token 用量，供面板「用量」视图展示。
//
// 与 pool 里账号累计计数器的区别：那些是**每账号一个总量**，没有时间维度，也
// 无法按模型下钻；本包按 (时间片, 账号, 模型) 分桶累计，因此能回答「今天各模型
// 各用了多少」「这一小时涨得多快」，且长期保留。
//
// 保留策略（分片粒度自动降级，总量因此有界）：
//   - 近 hourlyKeep 小时内：小时桶（细粒度，看尖峰）
//   - 更早：折叠为日桶，**永久保留**（看长期趋势）
//
// 落盘：与 state.json 同目录的 usage.json，原子替换 + 防抖刷新（默认 30s），重启不丢。
// 桶数上界 ≈ 账号数 × 模型数 × (hourlyKeep + 已过天数)，实测单桶约 80 字节。
//
// ponytail: 未搬 workbuddy 的 realm 维度——trae 池只有一个域，多一维全是空值。
package usage

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"traework2api/internal/safefile"
)

// hourlyKeep 小时桶的保留时长；超出后折叠为日桶。
const hourlyKeep = 90 * 24 * time.Hour

// flushInterval 防抖落盘间隔。
const flushInterval = 30 * time.Second

// maxBuckets 桶数硬上限。超过时立即触发一次折叠，避免异常流量把内存/文件撑爆。
const maxBuckets = 400_000

// hourLayout / dayLayout 分片键的时间格式（本地时区，与用户直觉一致）。
const (
	hourLayout = "2006-01-02T15"
	dayLayout  = "2006-01-02"
)

// bucket 一个 (时间片, 账号, 模型) 的累计量。
// JSON 字段名刻意取短，因为桶数量会随时间增长。
type bucket struct {
	Scope string  `json:"s"` // "h:2006-01-02T15" 或 "d:2006-01-02"
	UID   string  `json:"u"`
	Model string  `json:"m"`
	Req   int64   `json:"q"`  // 请求数（含失败）
	Err   int64   `json:"e"`  // 失败数
	PT    int64   `json:"p"`  // prompt tokens
	CT    int64   `json:"c"`  // completion tokens
	TT    int64   `json:"t"`  // total tokens（上游给什么用什么的合计）
	LatMs int64   `json:"l"`  // 延迟累计（ms）
	LatN  int64   `json:"ln"` // 延迟样本数
	TPS   float64 `json:"v"`  // 吐字速率累计
	TPSN  int64   `json:"vn"` // 速率样本数
	// CH/CHN：缓存命中 token 与「报了缓存字段的样本数」。样本数是命中率能否算的依据——
	// 上游没给 cache 字段时不能拿 0 当 0% 命中（见 Agg.CacheSamples）。
	CH  int64 `json:"ch,omitempty"`
	CHN int64 `json:"chn,omitempty"`
	// CW/CWN：缓存**写入** token 与「报了写入字段的样本数」。上游 SOLO 用
	// cache_creation_input_tokens 报写入量，与命中量成对出现；分开存才说得清
	// 「命中 0 但确实报了缓存字段」——那正是本通道的常态（见 credit.go 头注释）。
	CW  int64 `json:"cw,omitempty"`
	CWN int64 `json:"cwn,omitempty"`
	// LH/LHN：**本地估算**的前缀命中 token 与样本数（同账号同会话上一轮已发过、本轮
	// 原样重发的 messages 前缀，算法见 server/local_cache.go）。上游 SOLO 明文通道不报
	// 缓存字段，CH/CHN 因此长期是 0；面板上有数的命中率来自这一列。与 CH 分开存，
	// 展示层才能标注「本地估算」，不冒充上游实测。
	LH  int64 `json:"lh,omitempty"`
	LHN int64 `json:"lhn,omitempty"`
	// RATE 写入该模型时上游给的计费倍率（credit_rate）。积分分摊按 RATE×token 加权：
	// 同一份 token 在不同模型上扣的积分不同，按 token 平摊会把比例摊反。0 = 上游没给。
	RATE float64 `json:"r,omitempty"`
	// OKAt 本片最后一次成功的时间（Unix 秒，0 = 本片没成功过）。面板「最近成功」列的
	// 依据：只有时间戳能回答"这个号最后一次干活是什么时候"，累计数答不了。
	OKAt int64 `json:"k,omitempty"`
}

// file 落盘结构。
type file struct {
	Version int      `json:"version"`
	Saved   string   `json:"saved"`
	Buckets []bucket `json:"buckets"`
	// Credits 账号额度采样，真实积分的唯一来源（见 credit.go）。version 1 的文件没有。
	Credits []creditSample `json:"credits,omitempty"`
}

// fileVersion 落盘格式版本：
//
//	2 起带 Credits 采样数组；
//	3 起积分采样只记**上游小数已用量**。此前版本记的是 Total-Remain 的整数差，
//	  一条小请求只扣 0.0003 分，会被截成 0；把这种 0 当基线会把后续窗口差值整体抬高，
//	  所以读到 <3 的台账直接丢弃采样、从带小数的那一次重新开始（宁短一段也不虚报）。
const fileVersion = 3

// Recorder 并发安全的用量记录器。
type Recorder struct {
	mu      sync.Mutex
	path    string
	buckets map[string]*bucket        // key: scope|uid|model
	credits map[string][]creditSample // uid -> 账号已用积分采样（时间升序）
	dirty   bool
	started time.Time

	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
}

// New 创建记录器。path 为空时禁用落盘（纯内存，测试用）。
func New(path string) *Recorder {
	r := &Recorder{
		path:    path,
		buckets: make(map[string]*bucket),
		credits: make(map[string][]creditSample),
		started: time.Now(),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	if path != "" {
		if err := r.load(); err != nil {
			log.Printf("[usage] 读取 %s 失败（从零开始）: %v", path, err)
		}
	}
	return r
}

// Start 启动后台防抖落盘与折叠。Stop 前一直运行。
func (r *Recorder) Start() {
	go func() {
		defer close(r.done)
		t := time.NewTicker(flushInterval)
		defer t.Stop()
		for {
			select {
			case <-r.stop:
				r.flush(true)
				return
			case <-t.C:
				r.mu.Lock()
				n := len(r.buckets)
				r.mu.Unlock()
				if n > maxBuckets {
					r.Rollup(time.Now())
				}
				r.flush(false)
			}
		}
	}()
}

// Stop 停止后台循环并做最后一次落盘。
func (r *Recorder) Stop() {
	if r == nil {
		return
	}
	r.stopOnce.Do(func() { close(r.stop) })
	<-r.done
}

// Delta 一次请求尝试的用量增量。
type Delta struct {
	PromptTokens     int64
	HasPromptTokens  bool
	CompletionTokens int64
	HasCompletion    bool
	TotalTokens      int64
	HasTotal         bool
	LatencyMs        int64
	HasLatency       bool
	TokensPerSecond  float64
	HasTPS           bool
	// CacheHitTokens：上游 usage 里的缓存命中 token（SOLO 是 cache_read_input_tokens）。
	// 命中率 = 命中 / prompt；HasCacheHit=false 表示这次上游没报，不能当成 0% 命中。
	CacheHitTokens int64
	HasCacheHit    bool
	// CacheWriteTokens：上游缓存**写入**量（cache_creation_input_tokens）。与命中量一样，
	// HasCacheWrite=false 表示这次没报，不是 0。
	CacheWriteTokens int64
	HasCacheWrite    bool
	// LocalHitTokens：本网关**本地估算**的前缀命中 token——同一账号、同一会话上一轮
	// 已经发过、本轮原样重发的那段 messages（算法见 server/local_cache.go）。上游 SOLO
	// 明文通道从不报缓存字段（跨版本/跨模型/跨指纹实测恒 0），这一列才是面板上有数的
	// 来源。HasLocalHit=false 表示本次没有可比上一轮（新会话 / 无会话键 / 上游没报
	// prompt token），那是「无样本」，不是 0% 命中。
	LocalHitTokens int64
	HasLocalHit    bool
	// Rate：这家的上游计费倍率（credit_rate），只用于积分分摊权重；HasRate=false 时
	// 该桶按 1 参与分摊。
	Rate    float64
	HasRate bool
}

// Add 记录一次请求尝试。
//
// ok=false 表示该次尝试失败（传输错误 / 上游 >=400 / 流内业务错误）。失败尝试
// 通常没有 usage，但**仍要计入请求数与失败数**——重试放大正是靠这一列才看得出来。
func (r *Recorder) Add(now time.Time, uid, model string, d Delta, ok bool) {
	if r == nil {
		return
	}
	if model == "" {
		model = "(unknown)"
	}
	scope := "h:" + now.Format(hourLayout)
	key := scope + "|" + uid + "|" + model

	r.mu.Lock()
	defer r.mu.Unlock()

	b := r.buckets[key]
	if b == nil {
		b = &bucket{Scope: scope, UID: uid, Model: model}
		r.buckets[key] = b
	}
	b.Req++
	if !ok {
		b.Err++
	} else {
		b.OKAt = now.Unix()
	}
	if d.HasPromptTokens {
		b.PT += d.PromptTokens
	}
	if d.HasCompletion {
		b.CT += d.CompletionTokens
	}
	if d.HasTotal {
		b.TT += d.TotalTokens
	} else if d.HasPromptTokens || d.HasCompletion {
		// 上游没给 total：用 pt+ct 兜底，保证总量口径连续。
		b.TT += d.PromptTokens + d.CompletionTokens
	}
	if d.HasLatency {
		b.LatMs += d.LatencyMs
		b.LatN++
	}
	if d.HasTPS {
		b.TPS += d.TokensPerSecond
		b.TPSN++
	}
	if d.HasCacheHit {
		b.CH += d.CacheHitTokens
		b.CHN++
	}
	if d.HasCacheWrite {
		b.CW += d.CacheWriteTokens
		b.CWN++
	}
	// 倍率是模型属性：后写入的覆盖前面的（上游改了倍率，以最近一次为准）。
	if d.HasRate && d.Rate > 0 {
		b.RATE = d.Rate
	}
	if d.HasLocalHit {
		b.LH += d.LocalHitTokens
		b.LHN++
	}
	r.dirty = true
}

// Rollup 把超出 hourlyKeep 的小时桶折叠为日桶（按本地日历日）。
// 幂等：同一小时反复折叠不会重复计数（先累加再删源桶）。
func (r *Recorder) Rollup(now time.Time) {
	if r == nil {
		return
	}
	cutoff := now.Add(-hourlyKeep)

	r.mu.Lock()
	defer r.mu.Unlock()

	type move struct{ from, to string }
	var moves []move
	for k, b := range r.buckets {
		if !strings.HasPrefix(b.Scope, "h:") {
			continue
		}
		ts, err := time.ParseInLocation(hourLayout, strings.TrimPrefix(b.Scope, "h:"), time.Local)
		if err != nil || !ts.Before(cutoff) {
			continue
		}
		day := "d:" + ts.Format(dayLayout)
		moves = append(moves, move{from: k, to: day + "|" + b.UID + "|" + b.Model})
	}
	for _, m := range moves {
		src := r.buckets[m.from]
		if src == nil {
			continue
		}
		dst := r.buckets[m.to]
		if dst == nil {
			cp := *src
			cp.Scope = strings.SplitN(m.to, "|", 2)[0]
			dst = &cp
			r.buckets[m.to] = dst
		} else {
			dst.Req += src.Req
			dst.Err += src.Err
			dst.PT += src.PT
			dst.CT += src.CT
			dst.TT += src.TT
			dst.CH += src.CH
			dst.CHN += src.CHN
			dst.CW += src.CW
			dst.CWN += src.CWN
			dst.LH += src.LH
			dst.LHN += src.LHN
			if dst.RATE == 0 {
				dst.RATE = src.RATE
			}
			dst.LatMs += src.LatMs
			dst.LatN += src.LatN
			dst.TPS += src.TPS
			dst.TPSN += src.TPSN
			if src.OKAt > dst.OKAt {
				dst.OKAt = src.OKAt
			}
		}
		delete(r.buckets, m.from)
	}
	if len(moves) > 0 {
		r.dirty = true
		log.Printf("[usage] 折叠 %d 个小时桶为日桶（保留 %v 细粒度）", len(moves), hourlyKeep)
	}
}

// ---------------------------------------------------------------- 持久化 ----

func (r *Recorder) load() error {
	raw, err := os.ReadFile(r.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var f file
	if err := json.Unmarshal(raw, &f); err != nil {
		// 坏了就从零开始，但先把坏文件挪到一边：直接落盘会把它覆盖成空，
		// 那是唯一能追查「为什么坏」的东西（留一份 .corrupt）。
		if rerr := os.Rename(r.path, r.path+".corrupt"); rerr != nil {
			log.Printf("[usage] 坏台账备份失败: %v", rerr)
		} else {
			log.Printf("[usage] 台账解析失败，坏文件已备份为 %s.corrupt", r.path)
		}
		return err
	}
	for i := range f.Buckets {
		b := f.Buckets[i]
		r.buckets[b.Scope+"|"+b.UID+"|"+b.Model] = &b
	}
	if f.Version < 3 {
		// 老版本采样是整数口径（见 fileVersion 注释），不能当基线，丢弃重来。
		f.Credits = nil
	}
	for _, s := range f.Credits {
		if s.UID == "" {
			continue
		}
		r.credits[s.UID] = append(r.credits[s.UID], s)
	}
	for uid := range r.credits {
		list := r.credits[uid]
		sort.SliceStable(list, func(i, j int) bool { return list[i].T < list[j].T })
	}
	log.Printf("[usage] 已恢复 %d 个用量桶、%d 条积分采样（%s）", len(r.buckets), r.CreditSamples(), r.path)
	return nil
}

// SetPath 热改用量台账文件：先把现有桶落进旧路径，再切到新路径并读入。
// 面板保存 state_file 后调用，无需重启。新文件读不出来时从零开始（坏文件已备份），
// 但路径仍切到新值，后续落盘继续写新文件，不会把用户改的路径悄悄改回去。
func (r *Recorder) SetPath(path string) error {
	if r == nil || path == "" || path == r.path {
		return nil
	}
	r.flush(true)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.path = path
	r.buckets = make(map[string]*bucket)
	r.credits = make(map[string][]creditSample)
	r.dirty = false
	if err := r.load(); err != nil {
		log.Printf("[usage] 新台账 %s 读取失败（已备份坏文件，从零开始）: %v", path, err)
	}
	log.Printf("[usage] 台账文件已热切换为 %s（%d 个桶）", path, len(r.buckets))
	return nil
}

// sortedUIDs 采样表的 uid 有序列表（落盘按 uid 排列，文件内容稳定）。
func sortedUIDs(credits map[string][]creditSample) []string {
	uids := make([]string, 0, len(credits))
	for uid := range credits {
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	return uids
}

// flush 把内存快照落盘（force=false 时只在有变更时写）。
//
// 全程持锁，直到 rename 结束——写 tmp 与替换必须与其它 flush 互斥：tmp 是**固定名**
// （path + ".tmp"），两个落盘线程（30s 后台 ticker 与面板「刷新」触发的 Save）共写同一个
// 文件时，先 rename 的那个会把对方写了一半的内容装上去，重启时 load() 解析失败 → 整个
// 用量/积分台账从零开始。auth.saveAtomicLocked / pool.saveLocked / SaveFile 也都是持锁
// （各自的锁）到 rename 的，唯此处漏了。
// ponytail: 代价是 Add 在落盘期间阻塞（KB 级、30s 一次）；真要高吞吐再换唯一 tmp 名，
// 不必现在引入。
func (r *Recorder) flush(force bool) {
	if r == nil || r.path == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.dirty && !force {
		return
	}
	snap := file{Version: fileVersion, Saved: time.Now().Format(time.RFC3339), Buckets: make([]bucket, 0, len(r.buckets))}
	for _, b := range r.buckets {
		snap.Buckets = append(snap.Buckets, *b)
	}
	// 积分采样按 uid 排序落盘：文件内容稳定，diff/排查时不会每次抖动。
	for _, uid := range sortedUIDs(r.credits) {
		snap.Credits = append(snap.Credits, r.credits[uid]...)
	}

	raw, err := json.Marshal(snap)
	if err != nil {
		log.Printf("[usage] 序列化失败: %v", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o755); err != nil {
		log.Printf("[usage] 建目录失败: %v", err)
		return
	}
	// safefile：临时文件 fsync 后才 rename；单文件 bind mount 下 rename 会 EBUSY，
	// 它会降级成原地覆写（台账不能因为挂载方式写不进去）。
	if err := safefile.Write(r.path, raw, 0o600); err != nil {
		log.Printf("[usage] 落盘失败: %v", err)
		return
	}
	// 只有真写成了才清 dirty：先清的话，落盘失败后台 ticker 看到 dirty=false 就不再重试，
	// 台账只剩内存里的那份，空闲期掉电/被 kill 就丢量。
	r.dirty = false
}

// Save 立即落盘（面板「刷新」或关闭前调用）。
func (r *Recorder) Save() { r.flush(true) }

// ---------------------------------------------------------------- 聚合 ----

// Agg 一组累计量。
type Agg struct {
	Requests      int64   `json:"requests"`
	Errors        int64   `json:"errors"`
	PromptTokens  int64   `json:"prompt_tokens"`
	CompletionTok int64   `json:"completion_tokens"`
	TotalTokens   int64   `json:"total_tokens"`
	AvgLatencyMs  float64 `json:"avg_latency_ms"`
	AvgTPS        float64 `json:"avg_tokens_per_second"`
	// 缓存命中 token 与「报了缓存字段的样本数」：前端只在 CacheSamples>0 的片上画命中率，
	// 缺失的片把线断开——0% 命中与「上游没报」是两件事。omitempty 让老桶不带这两个键。
	CacheHitTokens int64 `json:"cache_hit_tokens,omitempty"`
	CacheSamples   int64 `json:"cache_samples,omitempty"`
	// CacheWriteTokens/CacheWriteSamples 缓存**写入**量与样本数（上游
	// cache_creation_input_tokens）。和命中量成对看：写入一直是 0、命中一直是 0，
	// 说明这条通道根本没启用前缀缓存，而不是我们读错字段。
	CacheWriteTokens  int64 `json:"cache_write_tokens,omitempty"`
	CacheWriteSamples int64 `json:"cache_write_samples,omitempty"`
	// CacheLocalTokens/CacheLocalSamples：**本地估算**的前缀命中量与样本数。上游明文
	// 通道不报缓存字段（实测恒 0），面板上的命中率实际来自这里；单独成列是为了在展示
	// 层标明口径是「本地估算（同会话前缀复用）」，不与上游实测混成一个数。
	CacheLocalTokens  int64 `json:"cache_local_tokens,omitempty"`
	CacheLocalSamples int64 `json:"cache_local_samples,omitempty"`
	// Credits 积分消耗。**不是单价估算**：上游流里没有积分字段，也没有单请求账单，
	// 唯一真值是账号额度（见 credit.go）。所以口径分两种，由下面两个标记区分：
	//   CreditsMeasured  = 账号维度/总计：窗口内该账号额度差值，真值。
	//   CreditsAllocated = 模型/时段维度：把上面的真值按 credit_rate×token 权重分摊。
	// 两者都为 false = 还没有额度采样，展示层显示「—」，不填 0。
	Credits          float64 `json:"credits,omitempty"`
	CreditsMeasured  bool    `json:"credits_measured,omitempty"`
	CreditsAllocated bool    `json:"credits_allocated,omitempty"`
}

// aggAcc 是聚合过程中的累加器：Agg 只放已算好的结果，均值需要样本数才能
// 正确加权（不能对每桶的均值再取平均），所以样本数留在这里。
type aggAcc struct {
	Agg
	latSum     int64
	latSamples int64
	tpsSum     float64
	tpsSamples int64
	// weight 积分分摊权重 = Σ credit_rate × (prompt + completion)。只在算分摊比例时用，
	// 不进 Agg（没有独立含义，露出到面板只会被误读成一个指标）。
	weight float64
}

func (g *aggAcc) add(b *bucket) {
	g.Requests += b.Req
	g.Errors += b.Err
	g.PromptTokens += b.PT
	g.CompletionTok += b.CT
	g.TotalTokens += b.TT
	g.CacheHitTokens += b.CH
	g.CacheSamples += b.CHN
	g.CacheWriteTokens += b.CW
	g.CacheWriteSamples += b.CWN
	g.CacheLocalTokens += b.LH
	g.CacheLocalSamples += b.LHN
	// 只累积分摊权重，不在这里算积分：真实积分来自账号额度采样（见 Snapshot），
	// 桶这一层没有真值可加。
	g.weight += modelRate(b.RATE) * float64(b.PT+b.CT)
	g.latSum += b.LatMs
	g.latSamples += b.LatN
	g.tpsSum += b.TPS
	g.tpsSamples += b.TPSN
}

func (g *aggAcc) finish() Agg {
	a := g.Agg
	if g.latSamples > 0 {
		a.AvgLatencyMs = float64(g.latSum) / float64(g.latSamples)
	}
	if g.tpsSamples > 0 {
		a.AvgTPS = g.tpsSum / float64(g.tpsSamples)
	}
	return a
}

// KeyedAgg 按某个维度聚合的一行。
type KeyedAgg struct {
	Key   string `json:"key"`
	Extra string `json:"extra,omitempty"` // 账号行放昵称
	Agg
	// Life 是全历史口径（不含窗口，仅按账号填）：账号池的「成功 / 失败」问的是"这个号一共
	// 成过几次"，窗口一滑掉就看不见坏号了。LastOK 同理，是最后一次成功的时间。
	Life   *Agg      `json:"life,omitempty"`
	LastOK time.Time `json:"last_ok,omitempty"`
}

// Point 时序上的一个点。
type Point struct {
	T     string `json:"t"`
	Scope string `json:"scope"` // "hour" | "day"
	Agg
}

// Snapshot 面板一次拉取的全部用量视图数据。
type Snapshot struct {
	Totals    Agg        `json:"totals"`
	ByAccount []KeyedAgg `json:"by_account"`
	ByModel   []KeyedAgg `json:"by_model"`
	Series    []Point    `json:"series"`
	Buckets   int        `json:"buckets"`
	FileBytes int64      `json:"file_bytes"`
	Since     string     `json:"since,omitempty"`
	Generated string     `json:"generated"`
}

// Snapshot 聚合**所选窗口内**的桶，产出面板一次拉取的全部用量视图数据。
//
// hours>0：窗口 = [当前整点-(hours-1)小时, now]，卡片汇总/按账号/按模型/时序
// **全部**按同一窗口口径统计——切窗口时所有数字随之变化（不做「卡片是全部历史、
// hours 只管时序」的双口径，那界面上会被读成「筛选没生效」）。
// 小时桶按整点入窗；日桶（Rollup 折叠出的长期数据）按日起点入窗，故小时窗口
// 天然不含更早的日桶。
// hours<=0：全部历史（含已折叠日桶），供「全部历史」选项看长期趋势。
//
// nicks 是 uid→昵称映射，仅用于展示。
func (r *Recorder) Snapshot(hours int, nicks map[string]string) Snapshot {
	if r == nil {
		return Snapshot{Generated: time.Now().Format(time.RFC3339)}
	}
	windowed := hours > 0
	if windowed && hours > 24*60 {
		hours = 24 * 60
	}

	r.mu.Lock()
	bs := make([]bucket, 0, len(r.buckets))
	for _, b := range r.buckets {
		bs = append(bs, *b)
	}
	r.mu.Unlock()

	var total aggAcc
	acctAgg := map[string]*aggAcc{}
	modelAgg := map[string]*aggAcc{}
	acctLife := map[string]*aggAcc{} // 按账号全历史（不受窗口影响）
	acctLastOK := map[string]time.Time{}

	hourSeries := map[string]*aggAcc{}
	daySeries := map[string]*aggAcc{}

	var hourFrom time.Time
	if windowed {
		nowHour := time.Now().Truncate(time.Hour)
		hourFrom = nowHour.Add(-time.Duration(hours-1) * time.Hour)
	}

	// 数据起点（全库最早分片）：不受窗口影响，表示「记录自何时开始」。scope 字典序
	// 即时间序（"d:" 恒早于 "h:"——日桶只来自 90 天前的小时折叠）。
	since := ""
	matched := 0
	// 时间片解析缓存：桶按 (scope, 账号, 模型) 三维建 key，同一个 scope 下往往有
	// 几十上百个桶。每个桶都 time.ParseInLocation 一次纯属重复劳动（面板每 5s 拉一次
	// 快照，桶上万时解析本身就是一次明显的 CPU 开销）。同一次快照内按 scope 记忆，
	// 脏 scope 单独记「解析失败」，与逐桶解析的结果完全一致。
	scopeTS := make(map[string]time.Time, 64)
	scopeBad := make(map[string]bool, 8)
	for i := range bs {
		b := &bs[i]
		// 全历史口径先累加，再做窗口过滤：窗口内的 continue 不能把累计数一起丢掉。
		if acctLife[b.UID] == nil {
			acctLife[b.UID] = &aggAcc{}
		}
		acctLife[b.UID].add(b)
		if b.OKAt > 0 {
			if t := time.Unix(b.OKAt, 0); t.After(acctLastOK[b.UID]) {
				acctLastOK[b.UID] = t
			}
		}
		if b.Scope < since || since == "" {
			since = b.Scope
		}
		if windowed {
			ts, ok := scopeTS[b.Scope]
			if !ok {
				if scopeBad[b.Scope] {
					continue
				}
				var err error
				if strings.HasPrefix(b.Scope, "h:") {
					ts, err = time.ParseInLocation(hourLayout, strings.TrimPrefix(b.Scope, "h:"), time.Local)
				} else {
					ts, err = time.ParseInLocation(dayLayout, strings.TrimPrefix(b.Scope, "d:"), time.Local)
				}
				// 解析失败的脏桶不进窗口聚合（也不该出现在任何口径里）。
				if err != nil {
					scopeBad[b.Scope] = true
					continue
				}
				scopeTS[b.Scope] = ts
			}
			if ts.Before(hourFrom) {
				continue
			}
		}
		matched++
		total.add(b)

		if acctAgg[b.UID] == nil {
			acctAgg[b.UID] = &aggAcc{}
		}
		acctAgg[b.UID].add(b)

		if modelAgg[b.Model] == nil {
			modelAgg[b.Model] = &aggAcc{}
		}
		modelAgg[b.Model].add(b)

		if strings.HasPrefix(b.Scope, "h:") {
			scope := strings.TrimPrefix(b.Scope, "h:")
			if hourSeries[scope] == nil {
				hourSeries[scope] = &aggAcc{}
			}
			hourSeries[scope].add(b)
		} else {
			scope := strings.TrimPrefix(b.Scope, "d:")
			if daySeries[scope] == nil {
				daySeries[scope] = &aggAcc{}
			}
			daySeries[scope].add(b)
		}
	}

	// ---- 积分：账号额度差值（真值）+ 按倍率加权的分摊 ----
	// 窗口模式用窗口下界做起点；「全部历史」用零值，即以台账第一条采样为基线。
	creditFrom := time.Time{}
	if windowed {
		creditFrom = hourFrom
	}
	measured := r.creditWindow(creditFrom, time.Now())
	var realTotal float64
	for _, v := range measured {
		realTotal += v
	}
	if len(measured) > 0 {
		total.Credits = round4(realTotal)
		total.CreditsMeasured = true
		groups := make([]*aggAcc, 0, len(acctAgg)+len(modelAgg)+len(hourSeries)+len(daySeries))
		for _, g := range acctAgg {
			groups = append(groups, g)
		}
		for _, g := range modelAgg {
			groups = append(groups, g)
		}
		for _, g := range hourSeries {
			groups = append(groups, g)
		}
		for _, g := range daySeries {
			groups = append(groups, g)
		}
		// 分摊基数只算**本网关有流量**的账号：账号额度是账号级真值，同一个号可能在别处
		// 的客户端里也在烧（实测过：6 分钟内网关只发了几次请求，却有 5 个号的 used 在涨），
		// 把那部分摊到我们的模型行上会让「模型积分」凭空变大。总计照样是全账号真值。
		var trafficTotal float64
		for uid, v := range measured {
			if g := acctAgg[uid]; g != nil && g.weight > 0 {
				trafficTotal += v
			}
		}
		allocateCredits(groups, total.weight, trafficTotal)
		// 账号维度有真值，就用真值覆盖分摊值——这个维度不该给近似。
		for uid, v := range measured {
			if g := acctAgg[uid]; g != nil {
				g.Credits = round4(v)
				g.CreditsMeasured = true
				g.CreditsAllocated = false
			}
		}
	}

	snap := Snapshot{
		Totals: total.finish(),
		ByAccount: keyed(acctAgg, func(k string) (string, string) {
			return k, nicks[k]
		}),
		ByModel:   keyed(modelAgg, func(k string) (string, string) { return k, "" }),
		Buckets:   matched,
		Generated: time.Now().Format(time.RFC3339),
	}

	for i := range snap.ByAccount {
		uid := snap.ByAccount[i].Key
		if g := acctLife[uid]; g != nil {
			life := g.finish()
			snap.ByAccount[i].Life = &life
		}
		snap.ByAccount[i].LastOK = acctLastOK[uid]
	}

	// 日点（升序）+ 小时点（升序）拼成一条连续时序。
	dayKeys := make([]string, 0, len(daySeries))
	for k := range daySeries {
		dayKeys = append(dayKeys, k)
	}
	sort.Strings(dayKeys)
	for _, k := range dayKeys {
		snap.Series = append(snap.Series, Point{T: k, Scope: "day", Agg: daySeries[k].finish()})
	}
	hourKeys := make([]string, 0, len(hourSeries))
	for k := range hourSeries {
		hourKeys = append(hourKeys, k)
	}
	sort.Strings(hourKeys)
	for _, k := range hourKeys {
		snap.Series = append(snap.Series, Point{T: k, Scope: "hour", Agg: hourSeries[k].finish()})
	}

	if r.path != "" {
		if fi, err := os.Stat(r.path); err == nil {
			snap.FileBytes = fi.Size()
		}
	}
	// since 去掉 scope 前缀（"h:2026-09-16T13" → "2026-09-16T13"）给前端展示；
	// 无任何桶时保持空（无数据不伪造起点）。
	snap.Since = strings.TrimPrefix(strings.TrimPrefix(since, "h:"), "d:")
	return snap
}

func keyed(m map[string]*aggAcc, label func(string) (string, string)) []KeyedAgg {
	out := make([]KeyedAgg, 0, len(m))
	for k, v := range m {
		key, extra := label(k)
		out = append(out, KeyedAgg{Key: key, Extra: extra, Agg: v.finish()})
	}
	// 按总量降序；同量按 key 升序，保证输出稳定（前端 diff 不抖）。
	sort.Slice(out, func(i, j int) bool {
		if out[i].TotalTokens != out[j].TotalTokens {
			return out[i].TotalTokens > out[j].TotalTokens
		}
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// Describe 返回一行人类可读的占用摘要（启动日志用）。
func (r *Recorder) Describe() string {
	if r == nil {
		return "disabled"
	}
	r.mu.Lock()
	n := len(r.buckets)
	r.mu.Unlock()
	var sz int64
	if r.path != "" {
		if fi, err := os.Stat(r.path); err == nil {
			sz = fi.Size()
		}
	}
	return fmt.Sprintf("%d 桶，文件 %d 字节", n, sz)
}
