package server

import (
	"testing"
	"time"

	"traework2api/internal/upstream"
	"traework2api/internal/usage"
)

// TestReqTraceAddUsage 请求记录的用量累加口径。
//
// 抓的是「算错会让面板显示假数」的三件事：
//  1. 换号重试的多次尝试 token 相加（一条请求的记录 = 各次尝试之和）；
//  2. 上游没报的维度保持原值（面板显示「—」，不能被后一次尝试清成 0）；
//  3. 游标上**没有积分字段**：上游不报单请求积分，也没有单请求账单，请求行不臆造
//     分摊数（账号级真值在用量台账里，见 usage/credit.go）。
func TestReqTraceAddUsage(t *testing.T) {
	tr := &reqTrace{ID: "r1", Start: time.Now()}
	tr.addUsage("cn:glm-5.2", usage.Delta{
		PromptTokens: 1000, HasPromptTokens: true,
		CompletionTokens: 200, HasCompletion: true,
		TotalTokens: 1200, HasTotal: true,
		CacheHitTokens: 800, HasCacheHit: true,
	})
	if tr.PromptTokens != 1000 || tr.CompletionTokens != 200 || tr.TotalTokens != 1200 {
		t.Fatalf("首次尝试 token 记错: %+v", tr)
	}
	if tr.CacheHitTokens != 800 {
		t.Fatalf("首次尝试缓存命中记错: %d", tr.CacheHitTokens)
	}

	// 第二次尝试：只报了 completion（上游常在错误响应里回半截 usage）——没报的维度不能被清零。
	tr.addUsage("cn:glm-5.2", usage.Delta{CompletionTokens: 300, HasCompletion: true})
	if tr.PromptTokens != 1000 || tr.CompletionTokens != 500 {
		t.Fatalf("二次尝试应累加到 prompt=1000 completion=500，实得 %+v", tr)
	}
	if tr.CacheHitTokens != 800 {
		t.Fatalf("第二次没报缓存，命中量应保持 800，实得 %d", tr.CacheHitTokens)
	}
	// 第二次没报 total：按 pt+ct 兜底加进去（1200 + 300），与 usage.Add 同口径。
	if tr.TotalTokens != 1500 {
		t.Fatalf("缺 total 的尝试应按 pt+ct 兜底，实得 %d", tr.TotalTokens)
	}

	// nil 游标（未开请求记录时 traceFrom 返回 nil）不能 panic。
	var nilTrace *reqTrace
	nilTrace.addUsage("cn:glm-5.2", usage.Delta{PromptTokens: 1, HasPromptTokens: true})
}

// TestReqTraceCacheMiss 缓存未命中量 = prompt − 命中（上游只报命中量）。
// prompt 缺失或命中超过 prompt 时都不猜，回 0 = 面板不显示命中率。
func TestReqTraceCacheMiss(t *testing.T) {
	cases := []struct {
		name  string
		trace reqTrace
		want  int64
	}{
		{"正常", reqTrace{PromptTokens: 1000, CacheHitTokens: 800}, 200},
		{"无缓存信息", reqTrace{PromptTokens: 1000}, 1000},
		{"无 prompt 不猜", reqTrace{CacheHitTokens: 800}, 0},
		{"命中超过 prompt 夹到 0", reqTrace{PromptTokens: 100, CacheHitTokens: 300}, 0},
	}
	for _, c := range cases {
		if got := c.trace.cacheMissTokens(); got != c.want {
			t.Errorf("%s: cacheMissTokens()=%d，期望 %d", c.name, got, c.want)
		}
	}
}

// TestNoteUsageRecordsCacheAndRate 上游 token_usage 帧 → 用量台账的字段口径。
//
// 抓的是三件事：
//  1. cache_read_input_tokens 与 cache_creation_input_tokens 都要进桶（命中量、写入量分列，
//     面板才分得清「没启用前缀缓存」与「没观测到」）；
//  2. 模型倍率（credit_rate）随请求快照进桶，积分分摊靠它加权——没有倍率按 1 参与；
//  3. 倍率查询按裸名归一，cn: 前缀与 -max 档要能对上同一条目录。
func TestNoteUsageRecordsCacheAndRate(t *testing.T) {
	rate := 0.35
	h := newModelSettingsHandler(t, upstream.ModelInfo{ID: "glm-5.2", Realm: "cn", Rate: &rate})
	rec := usage.New("")
	h.cfg.Usage = rec

	h.noteUsage("u1", "cn:glm-5.2", time.Now().Add(-20*time.Millisecond), true, map[string]any{
		"prompt_tokens": 1000, "completion_tokens": 200, "total_tokens": 1200,
		"cache_read_input_tokens": 640, "cache_creation_input_tokens": 128,
	}, nil, nil)

	tot := rec.Snapshot(1, nil).Totals
	if tot.PromptTokens != 1000 || tot.CompletionTok != 200 {
		t.Fatalf("token 记错: %+v", tot)
	}
	if tot.CacheHitTokens != 640 || tot.CacheSamples != 1 {
		t.Fatalf("命中量/样本数记错: hit=%d samples=%d", tot.CacheHitTokens, tot.CacheSamples)
	}
	if tot.CacheWriteTokens != 128 || tot.CacheWriteSamples != 1 {
		t.Fatalf("写入量/样本数记错: write=%d samples=%d", tot.CacheWriteTokens, tot.CacheWriteSamples)
	}

	// 上游没报缓存字段时不能写 0：样本数保持 0 才让面板显示「—」。
	h.noteUsage("u1", "cn:glm-5.2", time.Now(), true, map[string]any{
		"prompt_tokens": 10, "completion_tokens": 1,
	}, nil, nil)
	tot2 := rec.Snapshot(1, nil).Totals
	if tot2.CacheHitTokens != 640 || tot2.CacheSamples != 1 {
		t.Fatalf("没报缓存的请求不该改动命中样本: hit=%d samples=%d", tot2.CacheHitTokens, tot2.CacheSamples)
	}

	// 倍率：cn: 前缀与 -max 档都要解析到同一条目录。
	if r, ok := h.modelRate("glm-5.2"); !ok || r != rate {
		t.Fatalf("裸名倍率解析失败: %v %v", r, ok)
	}
	if r, ok := h.modelRate("cn:glm-5.2-max"); !ok || r != rate {
		t.Fatalf("Max 档应按裸名解析到同一倍率: %v %v", r, ok)
	}
	if _, ok := h.modelRate("cn:不存在的模型"); ok {
		t.Fatal("目录里没有的模型不该编出倍率")
	}
}
