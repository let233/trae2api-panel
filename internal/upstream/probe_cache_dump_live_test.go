package upstream

// probe_dump_tmp_test.go 临时诊断（可删）：把 get_detail_param 下发的 encrypted_model_params 落盘，
// 供离线做密码分析（形状 / 长度 / 前后缀）。

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"testing"

	"traework2api/internal/auth"
)

func TestProbeDumpEnc(t *testing.T) {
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
	for _, model := range []string{"glm-5.2", "kimi-k3"} {
		body, _ := json.Marshal(map[string]any{
			"function": Function, "config_names": nil, "need_prompt": false,
			"current_config_info": nil, "poly_prompt": true, "mode_type": nil, "agent_type": nil,
		})
		req, _ := http.NewRequest(http.MethodPost, c.AgentHost+EpModels, bytes.NewReader(body))
		SOLOHeaders(req, as[0], false)
		data, err := c.doJSON(req)
		if err != nil {
			t.Fatalf("取模型表失败: %v", err)
		}
		var top map[string]any
		json.Unmarshal(data, &top)
		list, _ := top["config_info_list"].([]any)
		for _, it := range list {
			cfg, _ := it.(map[string]any)
			if n, _ := cfg["config_name"].(string); n != model {
				continue
			}
			mdl, _ := cfg["model_detail_list"].([]any)
			if len(mdl) == 0 {
				continue
			}
			mm, _ := mdl[0].(map[string]any)
			raw, _ := mm["encrypted_model_params"].(string)
			var p map[string]any
			json.Unmarshal([]byte(raw), &p)
			pin, _ := p["RequestPin"].(string)
			at, _ := p["RequestAt"].(string)
			enc, _ := p["EncryptedStr"].(string)
			bin, _ := base64.StdEncoding.DecodeString(enc)
			t.Logf("%s pin=%s at=%s b64len=%d binlen=%d mod16=%d mod8=%d", model, pin, at, len(enc), len(bin), len(bin)%16, len(bin)%8)
			head := bin
			if len(head) > 64 {
				head = head[:64]
			}
			tail := bin
			if len(tail) > 32 {
				tail = tail[len(tail)-32:]
			}
			t.Logf("  head=%s", hex.EncodeToString(head))
			t.Logf("  tail=%s", hex.EncodeToString(tail))
			os.WriteFile("/tmp/enc_"+model+".b64", []byte(enc), 0o644)
			os.WriteFile("/tmp/enc_"+model+".json", []byte(raw), 0o644)
		}
	}
}
