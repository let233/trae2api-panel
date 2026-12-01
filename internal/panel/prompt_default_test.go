package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"traework2api/internal/pool"
)

// promptReq 带钥匙的面板请求：面板端点在 APIKey 非空时一律要 Bearer。
func promptReq(method, path, key string) *http.Request {
	r := httptest.NewRequest(method, path, nil)
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	return r
}

// TestPromptDefaultEndpoint 内置默认提示词是只读端点：面板「填入内置默认」按钮取它填文本框。
// 没有注入（DefaultPrompt == nil）时说清楚不可用，而不是回空串让按钮静默什么都没有。
func TestPromptDefaultEndpoint(t *testing.T) {
	p := New(Config{Pool: pool.New(""), APIKey: "k"})
	w := httptest.NewRecorder()
	p.ServeHTTP(w, promptReq("GET", "/panel/api/prompt/default", "k"))
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("未注入时应为 501，得到 %d", w.Code)
	}

	p2 := New(Config{Pool: pool.New(""), APIKey: "k", DefaultPrompt: func() string { return "内置默认稿" }})
	w = httptest.NewRecorder()
	p2.ServeHTTP(w, promptReq("GET", "/panel/api/prompt/default", "k"))
	if w.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
	}
	var got struct {
		OK   bool   `json:"ok"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("json: %v", err)
	}
	if !got.OK || got.Text != "内置默认稿" {
		t.Fatalf("resp=%+v", got)
	}

	// 没钥匙：面板鉴权生效，别把默认稿裸奔出去。
	w = httptest.NewRecorder()
	p2.ServeHTTP(w, promptReq("GET", "/panel/api/prompt/default", ""))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("无钥匙应为 401，得到 %d", w.Code)
	}
}

// TestConfigPageHasNoPromptFilePath 提示词正文改写后，配置页不该再出现文件路径字段：
// 留着它会让用户以为「不填路径就没法改提示词」，而这正是要拆掉的那层间接。
func TestConfigPageHasNoPromptFilePath(t *testing.T) {
	p := New(Config{Pool: pool.New(""), APIKey: "k"})
	for _, path := range []string{"/panel/", "/panel/app.js"} {
		w := httptest.NewRecorder()
		p.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 {
			t.Fatalf("%s code=%d", path, w.Code)
		}
		if body := w.Body.String(); strings.Contains(body, "prompt_file") {
			t.Fatalf("%s 仍然引用 prompt_file：配置页应该只认 prompt_text", path)
		}
	}
}
