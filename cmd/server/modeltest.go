package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"traework2api/internal/panel"
)

// ── 面板「模型测速」执行体 ────────────────────────────────────────────────
//
// 一条铁律：**必须打本进程自己的 /v1/chat/completions**，不许在面板里绕过网关
// 直连上游。理由不是洁癖——绕过网关测出来的数不反映线上任何一段真实路径：
// 鉴权（api_key）、地区前缀（cn:/intl:）、模型改写（__max → max_context）、
// 账号轮询与冷却、SSE 聚合，全都被跳过了。那样得到的是一个漂亮但无意义的延迟，
// 而面板要回答的问题是「用户照这个名字调，到底能不能出字、多久出首字」。
//
// listen 与 api_key 都在每次调用时从 cfg 现读（面板改配置后立刻生效）。

// probeClient 专职测速探针：不走环境代理（否则本机回环请求会绕出去），
// 也不设 Client.Timeout —— 单次测试可能被设到 600 秒，超时统一由 context 管。
var probeClient = &http.Client{
	Transport: &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: 0,
	},
}

// panelModelTest 返回 panel.Config.TestModel。
func panelModelTest(cfg *Config) func(ctx context.Context, req panel.ModelTestRequest) panel.ModelTestResult {
	return func(ctx context.Context, req panel.ModelTestRequest) panel.ModelTestResult {
		out := panel.ModelTestResult{Model: req.Model, Mode: req.Mode}
		start := time.Now()

		timeout := time.Duration(req.Timeout) * time.Second
		if timeout <= 0 {
			timeout = 120 * time.Second
		}
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		body := map[string]any{
			"model":  req.Model,
			"stream": true,
			"messages": []map[string]string{
				{"role": "user", "content": probePrompt(req.Mode)},
			},
		}
		if req.Max {
			body["max_context"] = true
		}
		// 思考强度原样透传：上游认 reasoning_effort，面板只负责别替用户默认。
		if req.Effort != "" {
			body["reasoning_effort"] = req.Effort
		}
		if req.Mode == "tool" {
			body["tools"] = probeTools()
			body["tool_choice"] = "auto"
		}
		raw, err := json.Marshal(body)
		if err != nil {
			out.Error = "构造请求体失败: " + err.Error()
			out.ElapsedMS = elapsedMS(start)
			return out
		}

		hreq, err := http.NewRequestWithContext(ctx, http.MethodPost,
			selfBaseURL(cfg.Listen)+"/v1/chat/completions", bytes.NewReader(raw))
		if err != nil {
			out.Error = "构造请求失败: " + err.Error()
			out.ElapsedMS = elapsedMS(start)
			return out
		}
		hreq.Header.Set("Content-Type", "application/json")
		hreq.Header.Set("Accept", "text/event-stream")
		if k := strings.TrimSpace(cfg.APIKey); k != "" {
			hreq.Header.Set("Authorization", "Bearer "+k)
		}

		resp, err := probeClient.Do(hreq)
		if err != nil {
			out.Error = transportError(ctx, timeout, err)
			out.ElapsedMS = elapsedMS(start)
			return out
		}
		defer resp.Body.Close()

		// 先读头再判状态码：Max 决策发生在出站之前，上游回 200 还是 4xx 都已经写下了。
		out.MaxState, out.UpstreamModel, out.UpstreamFunction = parseMaxEvidence(resp.Header, req.Max)

		if resp.StatusCode != http.StatusOK {
			out.Error = fmt.Sprintf("HTTP %d：%s", resp.StatusCode, readErrorBody(resp.Body))
			out.ElapsedMS = elapsedMS(start)
			return out
		}

		var reply, tool, reasoning string
		if strings.Contains(resp.Header.Get("Content-Type"), "event-stream") {
			reply, tool, reasoning = readProbeStream(resp.Body, &out, start)
		} else {
			reply, tool, reasoning = readProbeJSON(resp.Body, &out, start)
		}

		out.ElapsedMS = elapsedMS(start)
		out.Reply = clipRunes(reply, 240)
		// 思考内容只留一截：测速要的是「有思考、开头长什么样」，不是整段推理。
		out.Reasoning = clipRunes(reasoning, 400)
		if tool != "" {
			out.Tool = tool
		}
		if out.Error == "" && out.Reply == "" && out.Tool == "" {
			out.Error = "没有拿到任何输出（既没有正文也没有工具调用）"
		}
		out.OK = out.Error == ""
		return out
	}
}

func probePrompt(mode string) string {
	if mode == "tool" {
		return "请调用 panel_ping 工具，参数 n 填 1。不要输出解释文字。"
	}
	return "只回复两个字：收到"
}

// probeTools 探针工具的 schema 故意极小：能被调用就说明工具链路通，
// 参数多一个字段都只是给上游增加失败面。
func probeTools() []map[string]any {
	return []map[string]any{{
		"type": "function",
		"function": map[string]any{
			"name":        "panel_ping",
			"description": "面板测速探针，被调用即代表工具调用链路可用。",
			"parameters": map[string]any{
				"type":       "object",
				"properties": map[string]any{"n": map[string]any{"type": "integer", "description": "任意整数"}},
				"required":   []string{"n"},
			},
		},
	}}
}

// probeChunk 流式增量。只解我们关心的几样：错误、正文、思考、工具调用名。
//
// reasoning_content 和 reasoning 两个键都认：OpenAI 兼容层各家叫法不统一，
// 只认一个的话「开了思考却显示没有思考」会被当成上游故障去查。
type probeChunk struct {
	Error   *struct{ Message string } `json:"error"`
	Usage   any                       `json:"usage"`
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []struct {
				Function struct{ Name string } `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
}

// readProbeStream 边读 SSE 边记首字（TTFTMS）—— 首字与总耗时必须分开：
// 首字慢看账号排队/上游冷启动，总耗时慢看输出长度，合成一个数就只能猜。
//
// 首字计在**第一个到达的增量**上（连思考增量也算）：用户等待结束的时刻是屏幕上
// 开始出现东西，而不是正文开始出现。返回正文、工具名、思考三样。
func readProbeStream(r io.Reader, out *panel.ModelTestResult, start time.Time) (string, string, string) {
	var sb, rb strings.Builder
	var tool string
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		chunk := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if chunk == "" {
			continue
		}
		if chunk == "[DONE]" {
			break
		}
		var ev probeChunk
		if json.Unmarshal([]byte(chunk), &ev) != nil {
			continue
		}
		if ev.Error != nil && strings.TrimSpace(ev.Error.Message) != "" {
			out.Error = strings.TrimSpace(ev.Error.Message)
			return sb.String(), tool, rb.String()
		}
		if ev.Usage != nil {
			out.Usage = ev.Usage
		}
		for _, ch := range ev.Choices {
			for _, tc := range ch.Delta.ToolCalls {
				if n := strings.TrimSpace(tc.Function.Name); n != "" && tool == "" {
					tool = n
					markTTFT(out, start)
				}
			}
			if rc := ch.Delta.ReasoningContent + ch.Delta.Reasoning; rc != "" {
				markTTFT(out, start)
				rb.WriteString(rc)
			}
			if c := ch.Delta.Content; c != "" {
				markTTFT(out, start)
				sb.WriteString(c)
			}
		}
	}
	return sb.String(), tool, rb.String()
}

// readProbeJSON 兜底：某些网关/错误页面会退回非流式 JSON（stream:true 被忽略）。
func readProbeJSON(r io.Reader, out *panel.ModelTestResult, start time.Time) (string, string, string) {
	var body struct {
		Error   *struct{ Message string } `json:"error"`
		Usage   any                       `json:"usage"`
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				Reasoning        string `json:"reasoning"`
				ToolCalls        []struct {
					Function struct{ Name string } `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	raw, err := io.ReadAll(io.LimitReader(r, 4<<20))
	if err != nil {
		out.Error = "读取响应失败: " + err.Error()
		return "", "", ""
	}
	if json.Unmarshal(raw, &body) != nil {
		out.Error = "响应不是合法 JSON：" + clipRunes(string(raw), 200)
		return "", "", ""
	}
	if body.Error != nil && strings.TrimSpace(body.Error.Message) != "" {
		out.Error = strings.TrimSpace(body.Error.Message)
		return "", "", ""
	}
	out.Usage = body.Usage
	if len(body.Choices) == 0 {
		return "", "", ""
	}
	markTTFT(out, start) // 非流式：拿到完整响应即首字
	var tool string
	for _, tc := range body.Choices[0].Message.ToolCalls {
		if n := strings.TrimSpace(tc.Function.Name); n != "" {
			tool = n
			break
		}
	}
	return body.Choices[0].Message.Content, tool,
		body.Choices[0].Message.ReasoningContent + body.Choices[0].Message.Reasoning
}

func markTTFT(out *panel.ModelTestResult, start time.Time) {
	if out.TTFTMS == 0 {
		out.TTFTMS = elapsedMS(start)
	}
}

func elapsedMS(start time.Time) int64 { return time.Since(start).Milliseconds() }

// transportError 把 context 超时翻成人话：面板上「超时」和「连不上」是两件事，
// 前者该调大超时或换模型，后者说明监听地址/密钥配错了。
func transportError(ctx context.Context, timeout time.Duration, err error) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("超时：%d 秒内没有完成", int(timeout.Seconds()))
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return fmt.Sprintf("超时：%d 秒内没有完成", int(timeout.Seconds()))
	}
	return "请求本机网关失败: " + err.Error()
}

// readErrorBody 把网关的错误体压成一行（可能是 {"error":{"message":...}} 或纯文本）。
func readErrorBody(r io.Reader) string {
	raw, _ := io.ReadAll(io.LimitReader(r, 64<<10))
	txt := strings.TrimSpace(string(raw))
	var e struct {
		Error struct{ Message string } `json:"error"`
		Msg   string                   `json:"message"`
	}
	if json.Unmarshal(raw, &e) == nil {
		if m := strings.TrimSpace(e.Error.Message); m != "" {
			return m
		}
		if m := strings.TrimSpace(e.Msg); m != "" {
			return m
		}
	}
	if txt == "" {
		return "（空响应体）"
	}
	return clipRunes(txt, 400)
}

// selfBaseURL 把 listen 变成可回连的本机 URL。
// 绑 0.0.0.0/::/空 时打 127.0.0.1 —— 那两个地址不能直接当目的地连接。
func selfBaseURL(listen string) string {
	listen = strings.TrimSpace(listen)
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		host, port = "", listen
		if p, ok := strings.CutPrefix(listen, ":"); ok {
			port = p
		}
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]", "*":
		host = "127.0.0.1"
	}
	if port == "" {
		port = "7864"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// clipRunes 按 rune 截断（不是字节）：上游返回的中文被按字节切会切出半个字，
// 面板上就是一堆乱码。
func clipRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[:n]) + "…"
}

// maxEvidenceHeader 由网关在出站前写入（internal/server/handler.go 里的同名常量）。
// 这里只读它——面板不能自己推断：勾了 Max 是意图、上游 200 是上游收下了这个模型名，
// 两个都不是「窗口真的变大了」的证据。
const maxEvidenceHeader = "X-Trae2api-Max-Context"

// parseMaxEvidence 拆 "applied; model=glm-5.4__max; function=chat_v3" 或 "ignored"。
//
// requested 只在没拿到头时区分两种空：没发 Max（三字段全空，面板不显示）与发了 Max
// 但网关没回话（unverified，面板显示「未确认」——编一个结论比不显示更坏）。
func parseMaxEvidence(h http.Header, requested bool) (state, model, fn string) {
	v := strings.TrimSpace(h.Get(maxEvidenceHeader))
	if v == "" {
		if requested {
			return "unverified", "", ""
		}
		return "", "", ""
	}
	parts := strings.Split(v, ";")
	state = strings.ToLower(strings.TrimSpace(parts[0]))
	for _, p := range parts[1:] {
		k, val, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "model":
			model = strings.TrimSpace(val)
		case "function":
			fn = strings.TrimSpace(val)
		}
	}
	return state, model, fn
}
