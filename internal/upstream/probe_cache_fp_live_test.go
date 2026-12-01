package upstream

// probe_cache_fp_live_test.go 临时诊断：出站 TLS 指纹是否决定上游前缀缓存。
//
// 背景：2026-10-21 的真实抓包里 cache_read_input_tokens 是 4352/4387（几乎全命中），
// 现在同一前缀两连发恒为 0。10 月底之后出站形状改过一大轮（aha ClientHello、头顺序、
// UA 大小写、br/zstd），所以先按「换回旧握手是能命中吗」这一个变量试。
//
// 跑：TW2A_PROBE_CACHE=1 go test ./internal/upstream -run TestProbeCacheFingerprint -v -timeout 400s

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

func TestProbeCacheFingerprint(t *testing.T) {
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
	model := "glm-5.2"
	if s := os.Getenv("TW2A_PROBE_CACHE_MODEL"); s != "" {
		model = s
	}
	prefix := cachePrefix(6000)
	want := map[string]bool{"prompt_tokens": true, "cache_read_input_tokens": true, "cache_creation_input_tokens": true}

	for _, fp := range []string{"aha", "chrome_133", "go"} {
		if err := SetTLSFingerprint(fp); err != nil {
			t.Logf("[%s] 切换失败: %v", fp, err)
			continue
		}
		t.Logf("[%s] 当前档位 = %s", fp, TLSFingerprintName())
		c := New()
		for r := 1; r <= 2; r++ {
			obj := map[string]any{
				"model":      model,
				"stream":     true,
				"max_tokens": 16,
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
				t.Logf("[%s] r%d 传输失败: %v", fp, r, err)
				continue
			}
			if resp.StatusCode >= 400 {
				raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
				resp.Body.Close()
				t.Logf("[%s] r%d HTTP %d body=%s", fp, r, resp.StatusCode, truncate(string(raw), 160))
				continue
			}
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			resp.Body.Close()
			got := map[string]float64{}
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
				walkNums(m, want, got)
			}
			t.Logf("[%s] r%d prompt=%.0f cache_read=%.0f cache_write=%.0f",
				fp, r, got["prompt_tokens"], got["cache_read_input_tokens"], got["cache_creation_input_tokens"])
		}
	}
}
