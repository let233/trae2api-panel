package upstream

// probe_cache_tmp_test.go 临时诊断（可删）：查上游前缀缓存（prompt cache pool）的启用条件。
// 直连上游、明文 body，按变量逐个试：session_id / prompt_completion_id / metadata / prompt_cache_pool_record，
// 每档发两发同前缀请求，打印回显 metadata 与 cache_read_input_tokens。
//
// 跑：TW2A_PROBE_CACHE=1 go test ./internal/upstream -run TestProbeCacheDirect -v -timeout 500s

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

func cachePrefix(tokens int) string {
	line := "The quick brown fox jumps over the lazy dog. 0123456789 abcdefghijklmnopqrstuvwxyz\n"
	n := tokens / 12
	if n < 10 {
		n = 10
	}
	return strings.Repeat(line, n)
}

func walkNums(v any, want map[string]bool, out map[string]float64) {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			if want[k] {
				if f, ok := x.(float64); ok {
					out[k] = f
				}
			}
			walkNums(x, want, out)
		}
	case []any:
		for _, x := range t {
			walkNums(x, want, out)
		}
	}
}

const cacheFixedSID = "11111111-2222-3333-4444-555555555555"

func cacheVariants(r int) []struct {
	name  string
	extra map[string]any
	hdr   map[string]string
} {
	pid := float64(r)
	return []struct {
		name  string
		extra map[string]any
		hdr   map[string]string
	}{
		{"baseline", nil, nil},
		{"body.session_id", map[string]any{"session_id": cacheFixedSID}, nil},
		{"body.prompt_completion_id", map[string]any{"prompt_completion_id": pid}, nil},
		{"body.metadata{session_id,prompt_completion_id}", map[string]any{
			"metadata": map[string]any{"session_id": cacheFixedSID, "prompt_completion_id": pid},
		}, nil},
		{"body.prompt_cache_pool_record", map[string]any{
			"prompt_cache_pool_record": map[string]any{"id": cacheFixedSID},
		}, nil},
		{"hdr.x-prompt-completion-id", nil, map[string]string{"x-prompt-completion-id": fmt.Sprintf("%.0f", pid)}},
		{"hdr.x-prompt-cache-key", nil, map[string]string{"x-prompt-cache-key": cacheFixedSID}},
	}
}

func TestProbeCacheDirect(t *testing.T) {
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
	a := as[0]
	c := New()
	model := "glm-5.2"
	if s := os.Getenv("TW2A_PROBE_CACHE_MODEL"); s != "" {
		model = s
	}
	prefix := cachePrefix(2000)
	want := map[string]bool{"prompt_tokens": true, "cache_read_input_tokens": true, "cache_creation_input_tokens": true, "cached_tokens": true}

	variants := cacheVariants(1)
	if only := os.Getenv("TW2A_PROBE_CACHE_ONLY"); only != "" {
		keep := variants[:0]
		for _, v := range variants {
			if v.name == only {
				keep = append(keep, v)
			}
		}
		variants = keep
	}
	for _, v := range variants {
		for r := 1; r <= 2; r++ {
			vs := cacheVariants(r)
			var cur struct {
				name  string
				extra map[string]any
				hdr   map[string]string
			}
			for _, x := range vs {
				if x.name == v.name {
					cur.name, cur.extra, cur.hdr = x.name, x.extra, x.hdr
				}
			}
			obj := map[string]any{
				"model":      model,
				"stream":     true,
				"max_tokens": 16,
				"messages": []any{
					map[string]any{"role": "system", "content": prefix},
					map[string]any{"role": "user", "content": fmt.Sprintf("第 %d 问：只回两个字", r)},
				},
			}
			for k, val := range cur.extra {
				obj[k] = val
			}
			body, _ := json.Marshal(obj)
			req, err := http.NewRequest(http.MethodPost, c.agentBaseFor(a)+EpChat, bytes.NewReader(PrepareBody(body)))
			if err != nil {
				t.Fatalf("建请求失败: %v", err)
			}
			SOLOHeaders(req, a, true)
			for k, val := range cur.hdr {
				req.Header.Set(k, val)
			}
			httpc := c.StreamHTTP
			if httpc == nil {
				httpc = c.HTTP
			}
			resp, err := httpc.Do(req)
			if err != nil {
				t.Logf("[%s] r%d 传输失败: %v", cur.name, r, err)
				continue
			}
			if resp.StatusCode >= 400 {
				raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				t.Logf("[%s] r%d HTTP %d body=%s", cur.name, r, resp.StatusCode, truncate(string(raw), 200))
				continue
			}
			rc, status := resp.Body, resp.StatusCode
			raw, _ := io.ReadAll(io.LimitReader(rc, 4<<20))
			rc.Close()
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
					meta = truncate(payload, 220)
				}
				walkNums(m, want, got)
			}
			t.Logf("[%s] r%d HTTP %d prompt=%.0f cache_read=%.0f cache_write=%.0f",
				cur.name, r, status, got["prompt_tokens"], got["cache_read_input_tokens"], got["cache_creation_input_tokens"])
			if meta != "" {
				t.Logf("   meta: %s", meta)
			}
		}
	}
}
