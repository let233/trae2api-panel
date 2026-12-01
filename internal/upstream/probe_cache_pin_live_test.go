package upstream

// probe_cache_pinuse_tmp_test.go 临时诊断（可删）：带 get_detail_param 下发的 RequestPin/RequestAt
// 声明头，看明文 body 能不能被接受、能不能命中前缀缓存。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"traework2api/internal/auth"
)

func probeModelParams(c *Client, a *auth.Auth, model string) (string, string, string) {
	body, _ := json.Marshal(map[string]any{
		"function": Function, "config_names": nil, "need_prompt": false,
		"current_config_info": nil, "poly_prompt": true, "mode_type": nil, "agent_type": nil,
	})
	req, _ := http.NewRequest(http.MethodPost, c.AgentHost+EpModels, bytes.NewReader(body))
	SOLOHeaders(req, a, false)
	data, err := c.doJSON(req)
	if err != nil {
		return "", "", ""
	}
	var top map[string]any
	if json.Unmarshal(data, &top) != nil {
		return "", "", ""
	}
	list, _ := top["config_info_list"].([]any)
	for _, it := range list {
		cfg, _ := it.(map[string]any)
		if name, _ := cfg["config_name"].(string); name != model {
			continue
		}
		mdl, _ := cfg["model_detail_list"].([]any)
		if len(mdl) == 0 {
			continue
		}
		mm, _ := mdl[0].(map[string]any)
		raw, _ := mm["encrypted_model_params"].(string)
		var p map[string]any
		if json.Unmarshal([]byte(raw), &p) != nil {
			return "", "", ""
		}
		pin, _ := p["RequestPin"].(string)
		at, _ := p["RequestAt"].(string)
		enc, _ := p["EncryptedStr"].(string)
		return pin, at, enc
	}
	return "", "", ""
}

func TestProbeCachePin(t *testing.T) {
	if os.Getenv("TW2A_PROBE_CACHE") == "" {
		t.Skip("置 TW2A_PROBE_CACHE=1 才跑（吃额度）")
	}
	dir := os.Getenv("TW2A_AUTH_DIR")
	if dir == "" {
		dir = "../../auths"
	}
	as, err := auth.LoadDir(dir)
	if err != nil || len(as) == 0 {
		t.Fatalf("加载账号失败: %v", err)
	}
	a := as[0]
	c := New()
	pin, at, enc := probeModelParams(c, a, "glm-5.2")
	t.Logf("pin=%s at=%s enc_len=%d", pin, at, len(enc))
	if pin == "" {
		t.Fatalf("没拿到 RequestPin")
	}
	prefix := cachePrefix(1500)
	variants := []struct {
		name string
		hdr  map[string]string
	}{
		{"pin+at", map[string]string{"x-request-pin": pin, "x-requested-at": at}},
		{"pin-only", map[string]string{"x-request-pin": pin}},
		{"at-only", map[string]string{"x-requested-at": at}},
	}
	for _, v := range variants {
		for r := 1; r <= 1; r++ {
			obj := map[string]any{
				"model": "glm-5.2", "stream": true, "max_tokens": 16,
				"messages": []any{
					map[string]any{"role": "system", "content": prefix},
					map[string]any{"role": "user", "content": fmt.Sprintf("探针 %d：只回两个字", r)},
				},
			}
			body, _ := json.Marshal(obj)
			req, err := http.NewRequest(http.MethodPost, c.AgentHost+EpChat, bytes.NewReader(PrepareBody(body)))
			if err != nil {
				t.Fatalf("建请求失败: %v", err)
			}
			SOLOHeaders(req, a, true)
			for k, val := range v.hdr {
				req.Header.Set(k, val)
			}
			httpc := c.StreamHTTP
			if httpc == nil {
				httpc = c.HTTP
			}
			resp, err := httpc.Do(req)
			if err != nil {
				t.Logf("[%s] 传输失败: %v", v.name, err)
				continue
			}
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			if resp.StatusCode >= 400 {
				t.Logf("[%s] HTTP %d body=%s", v.name, resp.StatusCode, truncate(string(raw), 300))
				continue
			}
			first := ""
			for _, line := range strings.Split(string(raw), "\\n") {
				if strings.Contains(line, "session_id") || strings.Contains(line, "token_usage") {
					first += truncate(strings.TrimSpace(line), 200) + " | "
				}
			}
			t.Logf("[%s] HTTP %d %s", v.name, resp.StatusCode, truncate(first, 500))
			_ = time.Now
		}
	}
}
