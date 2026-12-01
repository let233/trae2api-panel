package panel

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// ── 模型测速（照 Trae2api-cn 的「模型测试」页）────────────────────────────
//
// 面板自己**不碰**上游协议：真正跑测试的是 web 侧注入的 Config.TestModel，
// 它打的是本进程自己的 /v1/chat/completions —— 所以一次测速 = 一次真实调用，
// 鉴权、地区前缀、模型改写、账号轮询、SSE 聚合与线上完全同一条路。
//
// 为什么不在这里直接调 upstream：绕过网关能测出一个更好看的数，但它不反映线上
// 任何一段真实路径（少鉴权、少改写、少轮询），对「这个模型现在能不能用、多久
// 出首字」这个问题毫无价值。参考项目 /api/model-test 同理，跑的是它自己的完整链路。

// ModelTestRequest 一次测速请求。字段与前端 /panel/api/models/test 的 body 一致。
type ModelTestRequest struct {
	// Model 要测的模型名，可带地区前缀（cn:glm-5.2 / intl:gpt-6.1-sol），
	// 不带就按网关的裸名兜底规则走。
	Model string `json:"model"`
	// Mode text（默认）= 只验证能不能出正文；tool = 验证工具调用能不能被触发。
	Mode string `json:"mode"`
	// Timeout 秒；<=0 用 120，上限 600（超过就按 600，不让面板把服务端连接挂死）。
	Timeout int `json:"timeout"`
	// Max 开 Max 上下文（等价 max_context:true）。
	Max bool `json:"max"`
	// Effort 思考强度 minimal/low/medium/high；空 = 不指定，由上游按模型默认走。
	// 同一句话在 low 和 high 下的首字耗时能差几倍，测速不带上它就没有可比性。
	Effort string `json:"effort"`
}

// ModelTestResult 一次测速结果。ok=false 不是错误码——测试失败本身就是结果，
// 用 HTTP 200 + ok:false 回，前端才能把「模型不通」和「面板接口挂了」区分开。
type ModelTestResult struct {
	OK bool `json:"ok"`
	// Model 回显实际请求的名字（前端可能只填了裸名）。
	Model     string `json:"model"`
	Mode      string `json:"mode"`
	ElapsedMS int64  `json:"elapsed_ms"`
	// TTFTMS 首字延迟（首个正文增量或首个工具调用到达的时刻）；总耗时在 ElapsedMS。
	// 两者分开是因为「首字慢」和「总耗时慢」是两类问题：前者看账号/上游排队，
	// 后者看输出长度。合成一个数就只能猜。
	TTFTMS int64 `json:"ttft_ms,omitempty"`
	// Reply 正文（已截断）；Tool 触发到的工具名；Reasoning 思考内容（已截断，
	// 只在开了思考强度且上游真的回了 reasoning_content 时非空）。
	Reply     string `json:"reply,omitempty"`
	Tool      string `json:"tool,omitempty"`
	Reasoning string `json:"reasoning,omitempty"`
	Usage     any    `json:"usage,omitempty"`
	Error     string `json:"error,omitempty"`
	// MaxState / UpstreamModel / UpstreamFunction 是网关写下的出站事实
	// （X-Trae2api-Max-Context 头）：applied = 已按上游声明的 __max 变体改写、
	// ignored = 上游没声明更大窗口按默认档发出、unverified = 发了 Max 但没拿到回执。
	// 没发 Max 的请求三个字段都空。面板只转述，不替上游判断「生效」。
	MaxState         string `json:"max_state,omitempty"`
	UpstreamModel    string `json:"upstream_model,omitempty"`
	UpstreamFunction string `json:"upstream_function,omitempty"`
}

// modelTest POST /panel/api/models/test —— 跑一次真实调用并返回耗时。
func (p *Panel) modelTest(w http.ResponseWriter, r *http.Request) {
	if p.cfg.TestModel == nil {
		writeErr(w, http.StatusNotImplemented, "模型测速不可用：web 侧没有注入测速执行体")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "读取请求体失败: "+err.Error())
		return
	}
	var req ModelTestRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return
	}
	req.Model = strings.TrimSpace(req.Model)
	if req.Model == "" {
		writeErr(w, http.StatusBadRequest, "model 必填：要测哪个模型？")
		return
	}
	switch strings.ToLower(strings.TrimSpace(req.Mode)) {
	case "", "text":
		req.Mode = "text"
	case "tool":
		req.Mode = "tool"
	default:
		writeErr(w, http.StatusBadRequest, "mode 只能是 text 或 tool")
		return
	}
	// 思考强度只认上游那四个词。空值保留（= 不指定），别替用户默认成 low——
	// 默认值会静默改变测出来的数，用户以为是模型慢了。
	switch strings.ToLower(strings.TrimSpace(req.Effort)) {
	case "", "minimal", "low", "medium", "high":
		req.Effort = strings.ToLower(strings.TrimSpace(req.Effort))
	default:
		writeErr(w, http.StatusBadRequest, "effort 只能是 minimal/low/medium/high 或留空")
		return
	}
	if req.Timeout <= 0 {
		req.Timeout = 120
	}
	if req.Timeout > 600 {
		req.Timeout = 600
	}
	res := p.cfg.TestModel(r.Context(), req)
	// 执行体没填就补上：前端渲染要靠这两个字段对上行。
	if res.Model == "" {
		res.Model = req.Model
	}
	if res.Mode == "" {
		res.Mode = req.Mode
	}
	writeJSON(w, http.StatusOK, res)
}
