package panel

import (
	"os"
	"os/exec"
	"testing"
)

// TestCacheNeverShowsZeroPercent 「缓存命中」列的三态口径与数据来源。
//
// 用户真报过的现象：面板一直 0.0%，看着像观测坏了。实测（跨 3 个版本、6 个模型、3 档
// TLS 指纹、同账号会话粘性）上游明文通道 cache_read_input_tokens 恒 0、回包 metadata
// prompt_cache_pool_record 恒 null、session_id 每次新生成 —— 缓存池只在客户端加密体通道里。
// 所以命中量改为**本地估算**（server/local_cache.go：同账号同会话上一轮已发过、本轮原样
// 重发的前缀），口径写进 title：有样本但一轮没复用 → 0.0%（真的量到了 0），
// 新会话第一轮没有可比对象 → —（不是 0%）。
func TestCacheNeverShowsZeroPercent(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("无 node，跳过缓存列断言")
	}
	raw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	driver := `
const assert = require('assert');
` + extractJSFunc(t, src, "cacheTotals") + "\n" +
		extractJSFunc(t, src, "cacheMissTip") + "\n" +
		extractJSFunc(t, src, "cacheSourceNote") + "\n" +
		extractJSFunc(t, src, "cacheState") + "\n" +
		extractJSFunc(t, src, "fmtHit") + "\n" +
		extractJSFunc(t, src, "cacheKpiValue") + "\n" +
		extractJSFunc(t, src, "cacheKpiSub") + "\n" +
		extractJSFunc(t, src, "fmtNum") + "\n" +
		extractJSFunc(t, src, "esc") + `
// 没有样本（新会话第一轮 / 没接本地估算的旧台账）：—，绝不是 0.0%
assert.strictEqual(cacheState({ prompt_tokens: 5688 }), 'none');
assert.ok(fmtHit({ prompt_tokens: 5688 }).includes('—'), '无样本应显示 —');
// 有本地样本但一轮都没复用：0.0%，title 里必须写清「本地估算」
const zero = { cache_local_samples: 63, cache_local_tokens: 0, prompt_tokens: 5688 };
assert.strictEqual(cacheState(zero), 'zero');
const zeroCell = fmtHit(zero);
assert.ok(zeroCell.includes('0.0%'), '有样本无复用应照算 0.0%: ' + zeroCell);
assert.ok(zeroCell.includes('本地估算'), 'title 要标明口径是本地估算: ' + zeroCell);
// 本地命中 900 / prompt 1500 → 60.0%
assert.ok(fmtHit({ cache_local_samples: 4, cache_local_tokens: 900, prompt_tokens: 1500 }).includes('60.0%'), '本地命中率应照算');
// 上游实测与本地估算相加，来源说明两个都写
const mix = cacheTotals({ cache_hit_tokens: 100, cache_samples: 2, cache_local_tokens: 200, cache_local_samples: 3 });
assert.strictEqual(mix.hit, 300);
assert.strictEqual(mix.samples, 5);
assert.ok(cacheSourceNote(mix).includes('上游实测') && cacheSourceNote(mix).includes('本地估算'), '混合来源要两个都说');
assert.strictEqual(cacheSourceNote({ upN: 0, loN: 3 }), '本地估算（同会话已发前缀复用）');
// 上游报了写入但没命中：仍算在用缓存（on）
assert.strictEqual(cacheState({ cache_write_tokens: 40, cache_local_samples: 1 }), 'on');
// KPI 卡同口径
assert.strictEqual(cacheKpiValue(zero), '0.0%');
assert.strictEqual(cacheKpiValue({}), '—');
assert.ok(cacheKpiSub({ cache_local_samples: 2, cache_local_tokens: 500, prompt_tokens: 1000 }).includes('本地估算'), 'KPI 副标题要写清口径');
`
	out, err := exec.Command(node, "-e", driver).CombinedOutput()
	if err != nil {
		t.Fatalf("node 断言失败: %v\n%s", err, out)
	}
}
