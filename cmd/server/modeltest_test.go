package main

import (
	"net/http"
	"testing"
)

// parseMaxEvidence 是面板「Max 是否生效」的唯一信息来源，纯解析、无网络：
// 每种形态都要落到确定的状态，读不懂时宁可不说话（unverified/空）。
func TestParseMaxEvidence(t *testing.T) {
	for _, c := range []struct {
		name             string
		raw              string
		requested        bool
		state, model, fn string
	}{
		{"已改写", "applied; model=glm-5.4__max; function=chat_v3", true, "applied", "glm-5.4__max", "chat_v3"},
		{"上游无更大窗口", "ignored", true, "ignored", "", ""},
		{"没发 Max 也没头", "", false, "", "", ""},
		{"发了 Max 没头", "", true, "unverified", "", ""},
		{"顺序颠倒也认", "applied; function=solo_agent; model=x__max", true, "applied", "x__max", "solo_agent"},
		{"大小写归一", "APPLIED; Model=X__max; Function=chat_v3", true, "applied", "X__max", "chat_v3"},
		{"多余空格", "  applied ;  model = m__max ; function = f  ", true, "applied", "m__max", "f"},
		{"坏片段跳过", "applied; model; =x; model=m__max", true, "applied", "m__max", ""},
		{"只有状态", "weird", true, "weird", "", ""},
	} {
		h := http.Header{}
		if c.raw != "" {
			h.Set(maxEvidenceHeader, c.raw)
		}
		state, model, fn := parseMaxEvidence(h, c.requested)
		if state != c.state || model != c.model || fn != c.fn {
			t.Errorf("%s: got (%q,%q,%q) want (%q,%q,%q)", c.name, state, model, fn, c.state, c.model, c.fn)
		}
	}
}

// 头名是网关与面板之间的契约字面量，改名等于断链：这里钉死。
func TestMaxEvidenceHeaderName(t *testing.T) {
	if maxEvidenceHeader != "X-Trae2api-Max-Context" {
		t.Fatalf("头名被改了: %q（internal/server 里写头的那一处也必须同步）", maxEvidenceHeader)
	}
}
