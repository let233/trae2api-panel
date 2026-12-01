// local_cache.go 本地前缀缓存命中估算。
//
// 为什么要在网关里算：SOLO 的明文通道**不报**缓存字段。实测（2026-12，跨 3 个版本
// 二进制、6 个模型、3 档 TLS 指纹、会话粘性同账号）cache_read_input_tokens /
// cache_creation_input_tokens 恒为 0，回包里 metadata.prompt_cache_pool_record 恒
// null、session_id 每次新生成；body 里塞 session_id / prompt_completion_id /
// prompt_cache_key，加 x-prompt-cache-key / x-prompt-completion-id 头，全部无效。
// 缓存池只在客户端加密体通道里（带 x-request-pin / x-requested-at 时明文被拒），
// 网关拿不到。于是「命中量」只能本地算。
//
// 口径（保守、可核对，不做花活）：
//   - 只比 messages 的**有序前缀**：逐条规范化 JSON（解码再编码，键序/空白归一）字节
//     相等才算命中，任何一条不同就断在那一轮，后面的不算；
//   - 命中量 = 本轮 prompt_tokens × (共享前缀字节 / 本轮 messages 总字节)，再夹到
//     上一轮 prompt_tokens（上一轮没发过的 token 不可能命中）与本轮 prompt 之内；
//   - 会话键取 session.ExtractKey（conversation_id / prompt_cache_key / 内容派生），
//     并要求同一账号：跨账号没有共享前缀，那是另一条缓存池；
//   - 新会话、会话键为空、上游没报 prompt token → 不产出样本（has=false），面板显示
//     「—」而不是 0%——「没有可比对象」和「命中 0」是两件事。
//
// 快照按 (账号, 会话键) 存最近一轮，TTL 30 分钟、上限 2048 条：超过一轮会话间隔的
// 复用，上游前缀缓存早失效了，本地也不该算命中。
package server

import (
	"bytes"
	"encoding/json"
	"sync"
	"time"
)

const (
	// localCacheTTL 上一轮快照的有效期：超过它就不再算「还能命中的前缀」。
	localCacheTTL = 30 * time.Minute
	// localCacheMax 快照条数上限（按会话数增长，超出按最旧淘汰）。
	localCacheMax = 2048
)

// localHit 一次请求的本地命中估算结果。has=false 表示没有可比上一轮（无样本）。
type localHit struct {
	tokens int64
	has    bool
}

// prefixEntry 一轮请求的快照：messages 逐条规范化字节 + 本轮 messages 字节总量 +
// 上游报的 prompt token 数（算比例与上限都要它）。
type prefixEntry struct {
	msgs   [][]byte
	total  int64
	prompt int64
	at     time.Time
}

// prefixCache 按 (账号, 会话键) 保存最近一轮请求的 messages 快照。
type prefixCache struct {
	mu  sync.Mutex
	m   map[string]*prefixEntry
	now func() time.Time
}

func newPrefixCache() *prefixCache {
	return &prefixCache{m: map[string]*prefixEntry{}, now: time.Now}
}

// observe 记录本轮 messages，并在有可比上一轮时给出命中量。
//
// 返回 (hit, has)。has=false 表示没有可比对象（新会话 / 会话键空 / prompt 未知），
// 不是「0 命中」——调用方据此不产出缓存样本。
func (c *prefixCache) observe(uid, sessKey string, body []byte, prompt int64) (int64, bool) {
	if c == nil || sessKey == "" || prompt <= 0 {
		return 0, false
	}
	msgs, total, ok := normalizeMessages(body)
	if !ok {
		return 0, false
	}
	now := c.timeNow()
	key := uid + "\x00" + sessKey

	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.m[key]
	var hit int64
	has := false
	if prev != nil && now.Sub(prev.at) <= localCacheTTL && prev.prompt > 0 && prev.total > 0 {
		has = true
		if k, sharedBytes := sharedPrefix(prev.msgs, msgs); k > 0 {
			hit = prompt * sharedBytes / total
			if hit > prev.prompt {
				hit = prev.prompt
			}
			if hit > prompt {
				hit = prompt
			}
		}
	}
	if len(c.m) >= localCacheMax {
		c.evictLocked(now)
	}
	c.m[key] = &prefixEntry{msgs: msgs, total: total, prompt: prompt, at: now}
	return hit, has
}

func (c *prefixCache) timeNow() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// evictLocked 先清过期，仍超上限就按时间淘汰最旧的（只到上限为止，不做全表扫描以外的事）。
func (c *prefixCache) evictLocked(now time.Time) {
	for k, e := range c.m {
		if now.Sub(e.at) > localCacheTTL {
			delete(c.m, k)
		}
	}
	for len(c.m) >= localCacheMax {
		oldK := ""
		var oldest time.Time
		for k, e := range c.m {
			if oldK == "" || e.at.Before(oldest) {
				oldK, oldest = k, e.at
			}
		}
		if oldK == "" {
			return
		}
		delete(c.m, oldK)
	}
}

// normalizeMessages 把 body 的 messages 逐条解成规范化 JSON 字节。
//
// 先解码再编码是有意的：客户端每轮重发同一段历史时，缩进、键序、数字写法可能变
// （尤其是换客户端/换版本），字节直接比会假 miss；解码后按 Go 的 map 排序编码，
// 同一颗 JSON 树恒定得到同一串字节。
func normalizeMessages(body []byte) ([][]byte, int64, bool) {
	if len(body) == 0 {
		return nil, 0, false
	}
	var wrap struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &wrap); err != nil || len(wrap.Messages) == 0 {
		return nil, 0, false
	}
	msgs := make([][]byte, 0, len(wrap.Messages))
	var total int64
	for _, raw := range wrap.Messages {
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, 0, false
		}
		b, err := json.Marshal(v)
		if err != nil {
			return nil, 0, false
		}
		msgs = append(msgs, b)
		total += int64(len(b))
	}
	if total == 0 {
		return nil, 0, false
	}
	return msgs, total, true
}

// sharedPrefix 返回 cur 与 prev 逐条相等的条数，以及 **cur 那一侧**该前缀的消息字节数
// （比例的分母是本轮总量，分子必须是本轮字节，否则新旧两条长度不同会算歪）。
func sharedPrefix(prev, cur [][]byte) (int, int64) {
	n := len(prev)
	if len(cur) < n {
		n = len(cur)
	}
	var shared int64
	i := 0
	for ; i < n; i++ {
		if !bytes.Equal(prev[i], cur[i]) {
			break
		}
		shared += int64(len(cur[i]))
	}
	return i, shared
}

// localPrefixHit 供对话成功路径调用：算本轮本地前缀命中，顺带把本轮快照存下来
// （下一轮要跟它比）。返回 nil 表示无样本——上游没报 prompt token / 没有会话键 /
// 这是该会话第一轮。三种都写「—」，绝不写 0%。
func (h *Handler) localPrefixHit(uid, sessKey string, body []byte, upstreamUsage map[string]any) *localHit {
	if h == nil || h.lcache == nil {
		return nil
	}
	pt, has := numField(upstreamUsage, "prompt_tokens")
	if !has || pt <= 0 {
		return nil
	}
	hit, ok := h.lcache.observe(uid, sessKey, body, pt)
	if !ok {
		return nil
	}
	if hit < 0 {
		hit = 0
	}
	return &localHit{tokens: hit, has: true}
}
