package server

import (
	"encoding/json"
	"testing"
	"time"
)

// mkBody 组一个 chat body：messages 为 [role, content] 对。
func mkBody(t *testing.T, msgs [][2]string) []byte {
	t.Helper()
	arr := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		arr = append(arr, map[string]any{"role": m[0], "content": m[1]})
	}
	b, err := json.Marshal(map[string]any{"model": "glm-5.2", "messages": arr})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestLocalPrefixCacheObserve 本地前缀命中的口径：
//
//	新会话 / 无会话键 / 无 prompt token → 无样本（has=false），不是 0 命中；
//	第二轮扩展了会话 → 命中量 = prompt × 共享前缀字节占比，且不超过上一轮 prompt；
//	前缀被改写 → 有样本、命中 0；跨账号不共享；超过 TTL 不复用。
func TestLocalPrefixCacheObserve(t *testing.T) {
	c := newPrefixCache()
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.Local)
	c.now = func() time.Time { return base }

	first := mkBody(t, [][2]string{
		{"system", "你是助手，回答要短。"},
		{"user", "第一问：把 1 加到 10 的步骤写出来"},
	})
	if _, has := c.observe("u1", "sess-a", first, 1000); has {
		t.Fatal("第一轮没有可比上一轮，不该产出样本")
	}
	// 一模一样重发：全部命中，上限是上一轮 prompt
	hit, has := c.observe("u1", "sess-a", first, 1000)
	if !has || hit != 1000 {
		t.Fatalf("完全重发应命中 1000，得 hit=%d has=%v", hit, has)
	}
	// 扩展会话：上一轮 messages 是前缀 → 命中按前缀字节占比折算，且不超过上一轮 prompt
	second := mkBody(t, [][2]string{
		{"system", "你是助手，回答要短。"},
		{"user", "第一问：把 1 加到 10 的步骤写出来"},
		{"assistant", "1 到 10 逐次相加：1+2+3+…+10=55。"},
		{"user", "第二问：再乘 2 是多少"},
	})
	hit, has = c.observe("u1", "sess-a", second, 2000)
	if !has {
		t.Fatal("扩展会话应有样本")
	}
	if hit <= 0 || hit > 1000 {
		t.Fatalf("命中量应落在 (0, 上一轮 prompt]，得 %d", hit)
	}
	// 只换掉 system 也一样：第一条 messages 就不重合 → 命中 0，但仍是样本
	changed := mkBody(t, [][2]string{
		{"system", "另一套系统提示。"},
		{"user", "第一问：把 1 加到 10 的步骤写出来"},
	})
	if hit, has := c.observe("u1", "sess-a", changed, 800); !has || hit != 0 {
		t.Fatalf("前缀不重合应为 0 命中但有样本，得 hit=%d has=%v", hit, has)
	}
	// 跨账号：另一账号没有自己的快照
	if _, has := c.observe("u2", "sess-a", changed, 800); has {
		t.Fatal("不同账号不该共享前缀缓存")
	}
	// 空会话键 / 无 prompt token：都不出样本
	if _, has := c.observe("u1", "", changed, 800); has {
		t.Fatal("没有会话键不该估算")
	}
	if _, has := c.observe("u1", "sess-a", changed, 0); has {
		t.Fatal("prompt token 未知不该估算")
	}
	// TTL 过期：上一轮快照不再算可用前缀
	c.now = func() time.Time { return base.Add(localCacheTTL + time.Minute) }
	if _, has := c.observe("u1", "sess-a", changed, 800); has {
		t.Fatal("超过 TTL 不该再复用上一轮快照")
	}
}

// TestNormalizeMessagesIgnoresFormatting 客户端换缩进/键序时不能假 miss：规范化后再比。
func TestNormalizeMessagesIgnoresFormatting(t *testing.T) {
	a := []byte(`{"messages":[{"role":"user","content":"问题"}]}`)
	b := []byte("{\"messages\": [ {\"content\": \"问题\",\n  \"role\": \"user\"} ]}")
	am, at, ok1 := normalizeMessages(a)
	bm, bt, ok2 := normalizeMessages(b)
	if !ok1 || !ok2 || at != bt || len(am) != len(bm) {
		t.Fatalf("同一棵树的不同 JSON 写法应归一: ok=%v/%v len=%d/%d", ok1, ok2, at, bt)
	}
	if string(am[0]) != string(bm[0]) {
		t.Fatalf("归一后应逐字节相同: %s vs %s", am[0], bm[0])
	}
}
