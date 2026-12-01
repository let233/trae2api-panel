package usage

import (
	"math"
	"path/filepath"
	"testing"
	"time"
)

// TestCreditSamplesIngest 额度采样的入库口径。
//
// 抓的是三件事：
//   - 空 uid / NaN / 负数一律不收（一次坏采样会把某个账号的「积分」永远算成垃圾值）；
//   - 同值且在 creditSampleGap 内不重复记（额度查询 5 分钟一次，值没变就是新采样没有信息）；
//   - 乱序到达也要按时间排好（额度刷新是并发触发的，落盘/算窗口都依赖有序）。
func TestCreditSamplesIngest(t *testing.T) {
	r := New(filepath.Join(t.TempDir(), "usage.json"))
	now := time.Now()

	r.SampleCredit("", 1, "credit", now)
	r.SampleCredit("u1", math.NaN(), "credit", now)
	r.SampleCredit("u1", -1, "credit", now)
	if r.CreditSamples() != 0 {
		t.Fatalf("坏采样不该入库，实得 %d", r.CreditSamples())
	}

	r.SampleCredit("u1", 5, "", now) // unit 空按 credit
	// 第二条同值采样要留下：单点算不出差值，第二条才是基线。
	r.SampleCredit("u1", 5, "credit", now.Add(time.Minute))
	if r.CreditSamples() != 2 {
		t.Fatalf("第二条采样即使是同值也要保留，实得 %d", r.CreditSamples())
	}
	r.SampleCredit("u1", 5, "credit", now.Add(2*time.Minute)) // 已有基线，同值且间隔内 → 跳过
	if r.CreditSamples() != 2 {
		t.Fatalf("有基线后同值应去重，实得 %d", r.CreditSamples())
	}
	r.SampleCredit("u1", 5, "credit", now.Add(11*time.Minute)) // 同值但超过间隔 → 保留
	if r.CreditSamples() != 3 {
		t.Fatalf("超过间隔的同值采样应保留，实得 %d", r.CreditSamples())
	}

	// 乱序插入：更早的采样要排到前面。
	r.SampleCredit("u1", 3, "credit", now.Add(-time.Hour))
	got := r.credits["u1"]
	if len(got) != 4 {
		t.Fatalf("应有 4 条采样，实得 %d", len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i].T < got[i-1].T {
			t.Fatalf("采样未按时间排序: %+v", got)
		}
	}
	if got[0].Used != 3 {
		t.Fatalf("最早的采样应排在第一，实得 %+v", got[0])
	}
}

// TestCreditWindowDelta 窗口积分 = 窗口末最近采样 − 窗口起点前最近采样。
func TestCreditWindowDelta(t *testing.T) {
	r := New(filepath.Join(t.TempDir(), "usage.json"))
	now := time.Now()
	from := now.Add(-time.Hour)

	r.SampleCredit("u1", 10, "credit", now.Add(-2*time.Hour)) // 窗口起点之前 → 基线
	r.SampleCredit("u1", 25, "credit", now)                   // 窗口末
	// 只有一条采样：算不出差值，不能当成「用了 25」。
	r.SampleCredit("u2", 7, "credit", now)
	// 续包/赠分：额度回升，差值夹到 0（不给人看负数）。
	r.SampleCredit("u3", 20, "credit", now.Add(-2*time.Hour))
	r.SampleCredit("u3", 5, "credit", now)
	// 美元账号不参与积分口径（单位不同，混进来就是量纲错误）。
	r.SampleCredit("u4", 1, "usd", now.Add(-2*time.Hour))
	r.SampleCredit("u4", 3, "usd", now)

	got := r.creditWindow(from, now)
	if v, ok := got["u1"]; !ok || math.Abs(v-15) > 1e-9 {
		t.Fatalf("u1 窗口积分应为 15，实得 %v (ok=%v)", v, ok)
	}
	if _, ok := got["u2"]; ok {
		t.Fatal("只有一条采样的账号不该出现在窗口结果里")
	}
	if v, ok := got["u3"]; !ok || v != 0 {
		t.Fatalf("额度回升应夹到 0，实得 %v (ok=%v)", v, ok)
	}
	if _, ok := got["u4"]; ok {
		t.Fatal("usd 账号不该参与积分差值")
	}
}

// TestSnapshotCreditsMeasuredAndAllocated 快照里的积分口径。
//
// totals / by_account = 额度差值真值；by_model / series = 按 credit_rate×token 加权的分摊，
// 分摊值必须带 CreditsAllocated 标记（前端要标「分摊」），并且各片之和回到真值。
func TestSnapshotCreditsMeasuredAndAllocated(t *testing.T) {
	r := New(filepath.Join(t.TempDir(), "usage.json"))
	now := time.Now()
	r.Add(now, "u1", "cn:glm-5.2", Delta{
		PromptTokens: 100, HasPromptTokens: true,
		CompletionTokens: 50, HasCompletion: true,
		TotalTokens: 150, HasTotal: true,
		Rate: 2, HasRate: true,
	}, true)
	r.Add(now, "u1", "cn:kimi-k3", Delta{
		PromptTokens: 100, HasPromptTokens: true,
		CompletionTokens: 50, HasCompletion: true,
		TotalTokens: 150, HasTotal: true,
	}, true)

	r.SampleCredit("u1", 0, "credit", now.Add(-2*time.Hour))
	r.SampleCredit("u1", 10, "credit", now)

	snap := r.Snapshot(0, nil)
	if !snap.Totals.CreditsMeasured || snap.Totals.CreditsAllocated {
		t.Fatalf("总计应是实测口径: %+v", snap.Totals)
	}
	if math.Abs(snap.Totals.Credits-10) > 1e-9 {
		t.Fatalf("总计积分应为 10，实得 %v", snap.Totals.Credits)
	}

	var sum float64
	for _, m := range snap.ByModel {
		if !m.CreditsAllocated || m.CreditsMeasured {
			t.Fatalf("模型行应是分摊口径: %+v", m)
		}
		sum += m.Credits
	}
	if math.Abs(sum-10) > 1e-3 {
		t.Fatalf("分摊之和应回到真值 10，实得 %v", sum)
	}
	// 倍率高的模型分摊得多：glm-5.2 rate=2 × 150 tok = 300，kimi 无倍率按 1 × 150 = 150。
	for _, m := range snap.ByModel {
		if m.Key == "cn:glm-5.2" && m.Credits <= 6.5 {
			t.Fatalf("2 倍率模型应分摊到 2/3，实得 %v", m.Credits)
		}
	}

	for _, a := range snap.ByAccount {
		if a.Key != "u1" {
			continue
		}
		if !a.CreditsMeasured || a.CreditsAllocated {
			t.Fatalf("账号行应是实测口径: %+v", a)
		}
		if math.Abs(a.Credits-10) > 1e-9 {
			t.Fatalf("账号积分应为 10，实得 %v", a.Credits)
		}
	}

	// 没有采样时不许冒充 0：两个标记都为 false，前端显示「—」。
	empty := New(filepath.Join(t.TempDir(), "empty.json"))
	empty.Add(now, "u1", "cn:glm-5.2", Delta{PromptTokens: 10, HasPromptTokens: true}, true)
	es := empty.Snapshot(0, nil)
	if es.Totals.CreditsMeasured || es.Totals.CreditsAllocated {
		t.Fatalf("没有额度采样时不该给积分: %+v", es.Totals)
	}
}
