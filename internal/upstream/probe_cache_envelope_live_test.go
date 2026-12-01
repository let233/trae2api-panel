package upstream

// probe_env_tmp_test.go 临时诊断（可删）：弄清 llm_utils_chat 加密信封的第一层
// —— 带上 get_detail_param 下发的 RequestPin/RequestAt 后，body 需要什么形态。
//
// 跑：TW2A_PROBE_CACHE=1 go test ./internal/upstream -run TestProbeEnvelope -v -timeout 120s

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"

	"traework2api/internal/auth"
)

func TestProbeEnvelope(t *testing.T) {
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
	plain := []byte(fmt.Sprintf("{\"model\":\"glm-5.2\",\"stream\":true,\"max_tokens\":16,\"messages\":[{\"role\":\"user\",\"content\":\"只回两个字\"}]}"))
	encRaw, _ := base64.StdEncoding.DecodeString(enc)
	t.Logf("enc 解 base64 后 %d 字节", len(encRaw))
	cases := []struct {
		name string
		body []byte
		hdr  map[string]string
	}{
		{"base64(明文JSON)+pin/at", []byte(base64.StdEncoding.EncodeToString(plain)), map[string]string{"x-request-pin": pin, "x-requested-at": at}},
		{"原样 EncryptedStr 当 body +pin/at", []byte(enc), map[string]string{"x-request-pin": pin, "x-requested-at": at}},
		{"二进制 encRaw 当 body +pin/at", encRaw, map[string]string{"x-request-pin": pin, "x-requested-at": at}},
		{"明文 JSON + X-Helios=enc", plain, map[string]string{"x-request-pin": pin, "x-requested-at": at, "X-Helios": enc}},
	}
	for _, cs := range cases {
		req, err := http.NewRequest(http.MethodPost, c.AgentHost+EpChat, bytes.NewReader(cs.body))
		if err != nil {
			t.Fatalf("建请求失败: %v", err)
		}
		SOLOHeaders(req, a, true)
		for k, v := range cs.hdr {
			req.Header.Set(k, v)
		}
		httpc := c.StreamHTTP
		if httpc == nil {
			httpc = c.HTTP
		}
		resp, err := httpc.Do(req)
		if err != nil {
			t.Logf("[%s] 传输失败: %v", cs.name, err)
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		t.Logf("[%s] HTTP %d body=%s", cs.name, resp.StatusCode, truncate(string(raw), 300))
	}
}
