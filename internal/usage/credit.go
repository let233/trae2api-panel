package usage

import (
	"math"
	"sort"
	"time"
)

// ---------------------------------------------------------------- 真实积分 ----
//
// 上游把积分记在**账号**上，不记在请求上：SOLO 的流里只有 token_usage（纯 token 计数），
// 整条流没有任何 credit / billing / quota / remain 字段。2026-10 与 2026-12 两次探针实测
// （panel/internal/upstream/probe_live_test.go 的 TestProbeLiveBilling）都确认了这点，
// 所以「这一次请求扣了多少积分」在上游根本不存在，唯一的上游真值是账号的**已用积分**
// （ent_usage 的 usage.credits_amount，等价于 Total - Remain）。
//
// 本文件的做法：每次额度查询落一条采样（SampleCredit）；窗口积分 = 每账号
// 「窗口末最近采样 used − 窗口起点之前最近采样 used」。差值就是这段时间上游真扣的积分，
// 不含任何单价假设。模型/小时维度没有真实归属，由 Snapshot 按上游 credit_rate 加权分摊
// （见 allocateCredits），展示层必须标明那是分摊值。
//
// 代价：一次额度查询一条记录（默认 5 分钟 × 账号数）。同值重复采样按 creditSampleGap
// 去重，单账号封顶 maxCreditSamples 条，超出按时间丢弃最老的。

const (
	// creditSampleGap 同值采样的最小间隔：额度没动就不必再记一条。
	creditSampleGap = 10 * time.Minute
	// maxCreditSamples 单账号保留的采样条数上限（5 分钟一次 ≈ 14 天）。
	maxCreditSamples = 4000
)

// creditSample 一条额度采样：某时刻该账号的**已用**积分。
type creditSample struct {
	UID  string  `json:"u"`
	T    int64   `json:"t"`           // Unix 秒
	Used float64 `json:"v"`           // 已用积分（美元账号是已用美元）
	Unit string  `json:"n,omitempty"` // "credit" | "usd"
}

// SampleCredit 记一条账号已用积分采样。unit 为 "usd" 的账号只会被记录、不会参与
// 积分窗口（美元额度和积分不是一个口径，混进同一个总数就是错数）。
//
// used 必须来自上游额度接口，不做任何换算：本函数只负责把时间序列留下来。
func (r *Recorder) SampleCredit(uid string, used float64, unit string, at time.Time) {
	if r == nil || uid == "" || math.IsNaN(used) || math.IsInf(used, 0) || used < 0 {
		return
	}
	if unit == "" {
		unit = "credit"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.credits == nil {
		r.credits = make(map[string][]creditSample)
	}
	list := r.credits[uid]
	if n := len(list); n > 0 {
		last := list[n-1]
		// 同值去重的第二条豁免：每个账号第一条采样只是光秃秃的「当前已用」，
		// 单点算不出差值，面板会一直显示「—」。第二条哪怕同值也要留下——它把基线
		// 钉在时间轴上，之后任何一次额度变动都能直接算出真实消耗。
		if last.Used == used && n > 1 && at.Unix()-last.T < int64(creditSampleGap/time.Second) {
			return // 额度没动，10 分钟内不重复记
		}
	}
	list = append(list, creditSample{UID: uid, T: at.Unix(), Used: used, Unit: unit})
	if n := len(list); n > 1 && list[n-1].T < list[n-2].T {
		// 时钟跳变/并发写入可能让序列乱序：窗口查找假设时间递增，排一次序。
		sort.SliceStable(list, func(i, j int) bool { return list[i].T < list[j].T })
	}
	if len(list) > maxCreditSamples {
		list = list[len(list)-maxCreditSamples:]
	}
	r.credits[uid] = list
	r.dirty = true
}

// CreditSamples 返回采样条数（面板/日志用）。
func (r *Recorder) CreditSamples() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, list := range r.credits {
		n += len(list)
	}
	return n
}

// creditWindow 算 [from, to] 内每账号的真实积分消耗。
//
// from 为零值：以该账号的第一条采样为基线（「全部历史」就是从台账开始算）。
// 只返回**能算出区间**的账号：至少两条采样、且基线在终点之前。一个采样都没有、
// 或窗口内只有一条采样的账号不掺和——宁可让界面显示「—」，也不拿 0 冒充真实消耗。
func (r *Recorder) creditWindow(from, to time.Time) map[string]float64 {
	out := map[string]float64{}
	if r == nil {
		return out
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for uid, list := range r.credits {
		if len(list) < 2 {
			continue
		}
		if list[0].Unit == "usd" {
			continue // 美元账号不计入积分
		}
		end := -1
		for i := len(list) - 1; i >= 0; i-- {
			if list[i].T <= to.Unix() {
				end = i
				break
			}
		}
		if end < 0 {
			continue
		}
		base := 0
		if !from.IsZero() {
			base = -1
			for i := end; i >= 0; i-- {
				if list[i].T <= from.Unix() {
					base = i
					break
				}
			}
			// 采样始于窗口中间：只能用第一条当基线（窗口前段算不出来，少算不虚报）。
			if base < 0 {
				base = 0
			}
		}
		if end <= base {
			continue
		}
		d := list[end].Used - list[base].Used
		if d < 0 {
			d = 0 // 续包/赠分会让 used 回落，那不是「负消耗」
		}
		out[uid] = d
	}
	return out
}

// allocateCredits 把窗口实测积分按权重分摊到各聚合行。
//
// 权重 = 上游 credit_rate × (prompt + completion)。credit_rate 是每个模型的计费倍率：
// 同一窗口里 kimi-k3 只用了 2 次请求就比 deepseek-v4.1-flash 的 13 次扣得多，按 token
// 平摊会把结果摊反。分摊值一律带 CreditsAllocated 标记，前端据此显示「分摊」。
func allocateCredits(groups []*aggAcc, sumWeight, total float64) {
	if sumWeight <= 0 || total <= 0 {
		return
	}
	for _, g := range groups {
		if g == nil || g.weight <= 0 {
			continue
		}
		g.Credits = round4(total * g.weight / sumWeight)
		g.CreditsAllocated = true
	}
}

// modelRate 桶里记的倍率；0（上游没给/老桶没记）按 1 算，只影响分摊比例。
func modelRate(rate float64) float64 {
	if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		return 1
	}
	return rate
}

// round4 积分保留 4 位小数：上游额度本身是小数，一次小请求可能只扣 0.0003。
func round4(v float64) float64 { return math.Round(v*1e4) / 1e4 }
