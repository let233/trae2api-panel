package upstream

// probe_cache_cfg_tmp_test.go 临时诊断（可删）：模型表里带 cache 字样的字段全打出来。

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"traework2api/internal/auth"
)

func TestProbeCacheCfg(t *testing.T) {
	if os.Getenv("TW2A_PROBE_CACHE") == "" {
		t.Skip("置 TW2A_PROBE_CACHE=1 才跑")
	}
	dir := os.Getenv("TW2A_AUTH_DIR")
	if dir == "" {
		dir = "../../auths"
	}
	as, err := auth.LoadDir(dir)
	if err != nil || len(as) == 0 {
		t.Fatalf("加载账号失败: %v", err)
	}
	c := New()
	body, _ := json.Marshal(map[string]any{
		"function": Function, "config_names": nil, "need_prompt": false,
		"current_config_info": nil, "poly_prompt": true, "mode_type": nil, "agent_type": nil,
	})
	req, err := http.NewRequest(http.MethodPost, c.AgentHost+EpModels, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("建请求失败: %v", err)
	}
	SOLOHeaders(req, as[0], false)
	data, err := c.doJSON(req)
	if err != nil {
		t.Fatalf("get_detail_param 失败: %v", err)
	}
	var top map[string]any
	if err := json.Unmarshal(data, &top); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	list, _ := top["config_info_list"].([]any)
	for _, it := range list {
		cfg, _ := it.(map[string]any)
		name, _ := cfg["config_name"].(string)
		if name != "glm-5.2" && name != "kimi-k3" {
			continue
		}
		hit := []string{}
		keys := make([]string, 0, len(cfg))
		for k, v := range cfg {
			keys = append(keys, k)
			if strings.Contains(strings.ToLower(k), "cache") {
				b, _ := json.Marshal(v)
				hit = append(hit, k+"="+truncate(string(b), 120))
			}
		}
		b, _ := json.Marshal(cfg)
		t.Logf("%s keys(%d)=%v", name, len(cfg), keys)
		t.Logf("  cache 相关: %v", hit)
		t.Logf("  raw(前 900): %s", truncate(string(b), 900))
	}
}
