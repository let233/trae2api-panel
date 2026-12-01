package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"traework2api/internal/pool"
)

// modelTestPanel 返回带测速执行体（可为 nil）的面板。
//
// 刻意**不**接真的上游：面板侧只负责解析/校验/透传，一次测速的真实开销由
// cmd/server 的 modeltest.go 负责。注入假执行体才能把「面板有没有把 mode/timeout
// 原样传下去」和「上游快不快」这两件事分开断言。
func modelTestPanel(t *testing.T, fn func(req ModelTestRequest) ModelTestResult) *Panel {
	t.Helper()
	cfg := Config{Pool: pool.New(""), APIKey: "k", Version: "test"}
	if fn != nil {
		cfg.TestModel = func(_ context.Context, r ModelTestRequest) ModelTestResult { return fn(r) }
	}
	return New(cfg)
}

func postModelTest(t *testing.T, p *Panel, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("POST", "/panel/api/models/test", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer k")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	return w
}

// TestModelTestRouteWithoutExecutor：没注入执行体时必须 501，而不是 200 + 空结果——
// 后者会让面板显示「全部通过」却什么都没测。
func TestModelTestRouteWithoutExecutor(t *testing.T) {
	w := postModelTest(t, modelTestPanel(t, nil), "{\"model\":\"cn:glm-5.2\"}")
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("没执行体时应 501，实际 %d: %s", w.Code, w.Body.String())
	}
}

// TestModelTestValidation：model 必填、mode 只收 text/tool。这两条是前端唯一能
// 触发 4xx 的路径；模型不通、超时一律 200 + ok:false。
func TestModelTestValidation(t *testing.T) {
	called := 0
	p := modelTestPanel(t, func(req ModelTestRequest) ModelTestResult {
		called++
		return ModelTestResult{OK: true}
	})
	for _, c := range []struct{ name, body string }{
		{"空 model", "{\"model\":\"  \"}"},
		{"坏 mode", "{\"model\":\"glm-5.2\",\"mode\":\"vision\"}"},
		{"坏 effort", "{\"model\":\"glm-5.2\",\"effort\":\"insane\"}"},
		{"不是 JSON", "{"},
	} {
		w := postModelTest(t, p, c.body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s：应 400，实际 %d: %s", c.name, w.Code, w.Body.String())
		}
	}
	if called != 0 {
		t.Fatalf("参数不合法时不该调用执行体，被调了 %d 次", called)
	}
}

// TestModelTestDefaultsAndClamp：mode 缺省补 text、超时 0 → 120、超上限 → 600。
// 夹紧放在面板侧是因为执行体只负责跑，它不该替前端猜「填了 9999 是什么意思」。
func TestModelTestDefaultsAndClamp(t *testing.T) {
	var got ModelTestRequest
	p := modelTestPanel(t, func(req ModelTestRequest) ModelTestResult {
		got = req
		return ModelTestResult{OK: true, ElapsedMS: 42, Reply: "收到"}
	})

	if w := postModelTest(t, p, "{\"model\":\"cn:glm-5.2\"}"); w.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d: %s", w.Code, w.Body.String())
	}
	if got.Mode != "text" || got.Timeout != 120 {
		t.Fatalf("缺省值不对: mode=%q timeout=%d", got.Mode, got.Timeout)
	}

	postModelTest(t, p, "{\"model\":\"cn:glm-5.2\",\"mode\":\"tool\",\"timeout\":9999}")
	if got.Mode != "tool" || got.Timeout != 600 {
		t.Fatalf("超时应夹到 600: mode=%q timeout=%d", got.Mode, got.Timeout)
	}

	// effort 空着就空着：不替用户默认成 low，否则两次测速的数字不可比。
	if got.Effort != "" {
		t.Fatalf("没填 effort 时应保持空，实际 %q", got.Effort)
	}
	postModelTest(t, p, "{\"model\":\"cn:glm-5.2\",\"effort\":\"HIGH\"}")
	if got.Effort != "high" {
		t.Fatalf("effort 应归一成小写，实际 %q", got.Effort)
	}

	// 结果原样回给前端，并且补上 model/mode（执行体没填时前端要靠它渲染那行）。
	var res ModelTestResult
	if err := json.Unmarshal(postModelTest(t, p, "{\"model\":\"intl:gpt-6.1-sol\",\"mode\":\"tool\"}").Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.Model != "intl:gpt-6.1-sol" || res.Mode != "tool" || res.ElapsedMS != 42 || res.Reply != "收到" {
		t.Fatalf("回包不对: %+v", res)
	}
}

// TestModelTestMaxEvidencePassThrough 网关的 Max 回执必须原样到前端：面板自己不判断
// 「生效与否」，否则显示的就是把猜测当结论（勾了 Max ≠ 上游给了更大窗口）。
func TestModelTestMaxEvidencePassThrough(t *testing.T) {
	p := modelTestPanel(t, func(ModelTestRequest) ModelTestResult {
		return ModelTestResult{OK: true, MaxState: "applied",
			UpstreamModel: "glm-5.4__max", UpstreamFunction: "chat_v3"}
	})
	w := postModelTest(t, p, `{"model":"cn:glm-5.4","max":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", w.Code, w.Body)
	}
	var out struct {
		MaxState         string `json:"max_state"`
		UpstreamModel    string `json:"upstream_model"`
		UpstreamFunction string `json:"upstream_function"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("回包不是 JSON: %v", err)
	}
	if out.MaxState != "applied" || out.UpstreamModel != "glm-5.4__max" || out.UpstreamFunction != "chat_v3" {
		t.Errorf("回执没透传: %+v", out)
	}
}

// TestModelTestNoMaxEvidenceOmitted 没发 Max 时三个字段必须缺席（json omitempty）：
// 前端据此区分「没测 Max」与「测了未生效」，留空串会把两者混成一样。
func TestModelTestNoMaxEvidenceOmitted(t *testing.T) {
	p := modelTestPanel(t, func(ModelTestRequest) ModelTestResult { return ModelTestResult{OK: true} })
	w := postModelTest(t, p, `{"model":"cn:glm-5.4"}`)
	if strings.Contains(w.Body.String(), "max_state") {
		t.Errorf("没发 Max 却回了 max_state: %s", w.Body)
	}
}

// TestModelTestFailureIsNotHTTPError：模型不通是**结果**，不是接口错误。
// 用 4xx/5xx 表达的话，前端就没法区分「这个模型挂了」和「面板接口挂了」。
func TestModelTestFailureIsNotHTTPError(t *testing.T) {
	p := modelTestPanel(t, func(req ModelTestRequest) ModelTestResult {
		return ModelTestResult{OK: false, Error: "HTTP 404：model not found", ElapsedMS: 12}
	})
	w := postModelTest(t, p, "{\"model\":\"cn:nope\"}")
	if w.Code != http.StatusOK {
		t.Fatalf("测速失败也应 200，实际 %d", w.Code)
	}
	var res ModelTestResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.OK || !strings.Contains(res.Error, "model not found") {
		t.Fatalf("失败结果不对: %+v", res)
	}
}
