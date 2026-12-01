package upstream

// probe_cache_key_live_test.go 临时诊断（可删）：验证上游是否认 body.prompt_cache_key
// （OpenAI 前缀缓存键，参考 workbuddy2api-panel internal/upstream/cache_key.go）。
// 同一账号 + 同一 prompt_cache_key + 同一长前缀连发两轮，看 cache_read_input_tokens。
//
// 跑：TW2A_PROBE_CACHE=1 go test ./internal/upstream -run TestProbePromptCacheKey -v -timeout 500s

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"traework2api/internal/auth"
)

func TestProbePromptCacheKey(t *testing.T) {
	if os.Getenv("TW2A_PROBE_CACHE") == "" {
		t.Skip("置 TW2A_PROBE_CACHE=1 才跑（需要真实凭据与网络，吃额度）")
	}
	dir := os.Getenv("TW2A_AUTH_DIR")
	if dir == "" {
		dir = "../../auths"
	}
	as, err := auth.LoadDir(dir)
	if err != nil || len(as) == 0 {
		t.Fatalf("加载账号失败: %v (dir=%s)", err, dir)
	}
	idx := 0
	if s := os.Getenv("TW2A_PROBE_ACCOUNT"); s != "" {
		fmt.Sscanf(s, "%d", &idx)
	}
	if idx >= len(as) {
		idx = 0
	}
	a := as[idx]
	c := New()
	model := "glm-5.2"
	if s := os.Getenv("TW2A_PROBE_CACHE_MODEL"); s != "" {
		model = s
	}
	key := os.Getenv("TW2A_PROBE_CACHE_KEY")
	if key == "" {
		key = "3f6d1c2a-7b45-4c8e-9a11-2d5e7c0b9f31"
	}
	prefix := cachePrefix(4000)
	want := map[string]bool{"prompt_tokens": true, "cache_read_input_tokens": true, "cache_creation_input_tokens": true}
	t.Logf("account=%s model=%s key=%s prefix≈%d tok", a.UID, model, key, 4000)

	for r := 1; r <= 3; r++ {
		obj := map[string]any{
			"model":            model,
			"stream":           true,
			"max_tokens":       16,
			"prompt_cache_key": key,
			"messages": []any{
				map[string]any{"role": "system", "content": prefix},
				map[string]any{"role": "user", "content": fmt.Sprintf("第 %d 问：只回两个字", r)},
			},
		}
		body, _ := json.Marshal(obj)
		req, err := http.NewRequest(http.MethodPost, c.agentBaseFor(a)+EpChat, bytes.NewReader(PrepareBody(body)))
		if err != nil {
			t.Fatalf("建请求失败: %v", err)
		}
		SOLOHeaders(req, a, true)
		httpc := c.StreamHTTP
		if httpc == nil {
			httpc = c.HTTP
		}
		resp, err := httpc.Do(req)
		if err != nil {
			t.Logf("r%d 传输失败: %v", r, err)
			continue
		}
		if resp.StatusCode >= 400 {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			t.Logf("r%d HTTP %d body=%s", r, resp.StatusCode, truncate(string(raw), 240))
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		got := map[string]float64{}
		meta := ""
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if payload == "" || payload == "[DONE]" {
				continue
			}
			var m any
			if json.Unmarshal([]byte(payload), &m) != nil {
				continue
			}
			if meta == "" && strings.Contains(payload, "session_id") {
				meta = truncate(payload, 240)
			}
			walkNums(m, want, got)
		}
		t.Logf("r%d HTTP %d prompt=%.0f cache_read=%.0f cache_write=%.0f", r, resp.StatusCode, got["prompt_tokens"], got["cache_read_input_tokens"], got["cache_creation_input_tokens"])
		if meta != "" {
			t.Logf("   meta: %s", meta)
		}
	}
}
