// model_settings_test.go 模型开关与别名映射的判定：关掉的模型不列、不解析、不能调，
// 映射表优先于真名解析与内置别名表；每条模型（含 -max 大窗口档）各有独立开关。
package server

import (
	"strings"
	"testing"
	"time"

	"traework2api/internal/pool"
	"traework2api/internal/upstream"
)

// newModelSettingsHandler 造一个只看模型表、不打上游的 Handler。
//
// 直接写 dynamicModelsCache 而不是塞假 Upstream：查表走的就是这份缓存，
// 打上游那条路要账号、要 HTTP，测「关了还能不能调」用不着它们。
func newModelSettingsHandler(t *testing.T, ids ...upstream.ModelInfo) *Handler {
	t.Helper()
	dynamicModelsCache.Lock()
	prevIDs, prevFetched, prevFail := dynamicModelsCache.ids, dynamicModelsCache.fetched, dynamicModelsCache.lastFail
	dynamicModelsCache.ids = ids
	dynamicModelsCache.fetched = time.Now()
	dynamicModelsCache.lastFail = time.Time{}
	dynamicModelsCache.Unlock()
	t.Cleanup(func() {
		dynamicModelsCache.Lock()
		dynamicModelsCache.ids, dynamicModelsCache.fetched, dynamicModelsCache.lastFail = prevIDs, prevFetched, prevFail
		dynamicModelsCache.Unlock()
	})
	return NewHandler(Config{Pool: pool.New("")})
}

func testModelCatalog() []upstream.ModelInfo {
	return []upstream.ModelInfo{
		// Max 档是 modelEntries 拿 MaxModelName 拼出来的公开 twin（id 形如 cn:glm-5.2-max），
		// 种子给 MaxModelName + 更大的 ContextMax 才走真实路径——别再另手写一条 __max 条目，
		// 那会变成同 ID 两条，面板上看到两个同名开关。
		{ID: "glm-5.2", Realm: "cn", ContextWindow: 200000, ContextMax: 1000000,
			MaxModelName: "glm-5.2__max", Function: "solo_work_lite"},
		{ID: "kimi-k3", Realm: "cn", ContextWindow: 200000, Function: "solo_coder"},
	}
}

func modelIDs(list []map[string]any) []string {
	out := make([]string, 0, len(list))
	for _, e := range list {
		if id, ok := e["id"].(string); ok {
			out = append(out, id)
		}
	}
	return out
}

// TestModelDisabledHiddenFromList 关掉的模型不能出现在 /v1/models 里：
// 客户端问「有哪些模型」就是在问「我还能调哪些」，列出来的必须都能调。
func TestModelDisabledHiddenFromList(t *testing.T) {
	h := newModelSettingsHandler(t, testModelCatalog()...)
	if got := modelIDs(h.modelList()); len(got) != 3 {
		t.Fatalf("默认应有 3 个模型，实得 %v", got)
	}

	// 大小写与空格不该影响判定：面板存的就是公开名，用户手填的可能带噪声。
	h.ApplyModelSettings(ModelSettings{Disabled: []string{"  GLM-5.2 "}})
	list := modelIDs(h.modelList())
	for _, id := range list {
		if id == "cn:glm-5.2" {
			t.Fatalf("关掉的模型还在 /v1/models 里: %v", list)
		}
	}
	// 关普通档不连累大窗口档：cn:glm-5.2-max 还在。
	if len(list) != 2 || list[0] != "cn:glm-5.2-max" || list[1] != "cn:kimi-k3" {
		t.Fatalf("只该去掉普通档，实得 %v", list)
	}

	// 反向同理：只关大窗口档，普通档照旧列出。
	h.ApplyModelSettings(ModelSettings{Disabled: []string{"glm-5.2-max"}})
	list = modelIDs(h.modelList())
	if len(list) != 2 || list[0] != "cn:glm-5.2" || list[1] != "cn:kimi-k3" {
		t.Fatalf("只该去掉大窗口档，实得 %v", list)
	}

	// 两条都关才都消失。
	h.ApplyModelSettings(ModelSettings{Disabled: []string{"glm-5.2", "glm-5.2-max"}})
	if list = modelIDs(h.modelList()); len(list) != 1 || list[0] != "cn:kimi-k3" {
		t.Fatalf("两条都关后应只剩 kimi-k3，实得 %v", list)
	}
}

// TestModelCatalogKeepsDisabled 面板目录要保留关掉的模型并打上标记：
// 全隐藏掉的话那个开关就再也点不回来了。
func TestModelCatalogKeepsDisabled(t *testing.T) {
	h := newModelSettingsHandler(t, testModelCatalog()...)
	h.ApplyModelSettings(ModelSettings{Disabled: []string{"glm-5.2"}})
	cat := h.ModelCatalog()
	if len(cat) != 3 {
		t.Fatalf("目录应保留全部 3 个模型，实得 %v", modelIDs(cat))
	}
	// 只标被关的那一条（普通档），大窗口档不跟着变灰——它有自己的开关。
	for _, e := range cat {
		id, _ := e["id"].(string)
		want := id == "cn:glm-5.2"
		if got, _ := e["disabled"].(bool); got != want {
			t.Errorf("%s disabled=%v，期望 %v", id, got, want)
		}
	}
}

// TestModelDisabledRejectsCalls 关掉的模型无论从哪条入径（裸名/带域前缀/内部名后缀/
// 大小写不同）都必须被拒，而且错误文案要说清是「关了」而不是「没这个模型」。
func TestModelDisabledRejectsCalls(t *testing.T) {
	h := newModelSettingsHandler(t, testModelCatalog()...)
	h.ApplyModelSettings(ModelSettings{Disabled: []string{"glm-5.2"}})

	// 入站名先过 resolveModel 再进 mapModel（请求路径就是这么走的），所以这里也照做。
	for _, in := range []string{"glm-5.2", "cn:glm-5.2", "GLM-5.2", "glm-5.2__dev"} {
		realm, bare := resolveModel(in)
		got, err := h.mapModel(bare, realm, false)
		if err == nil {
			t.Fatalf("mapModel(%q) 应被拒，实得 %q", in, got)
		}
		if !strings.Contains(err.Error(), "is disabled") {
			t.Errorf("mapModel(%q) 错误文案应是 disabled: %v", in, err)
		}
	}
	// 没关的照常放行。
	if got, err := h.mapModel("kimi-k3", "cn", false); err != nil || got != "kimi-k3" {
		t.Fatalf("未关闭模型应正常解析: %q %v", got, err)
	}
	// 普通档被关，大窗口档仍可调：mapModel 收到的是剥过后缀的 base + maxOn=true。
	if got, err := h.mapModel("glm-5.2", "cn", true); err != nil || got != "glm-5.2" {
		t.Fatalf("关普通档不该连累大窗口档: %q %v", got, err)
	}
	// 直接写 -max 名也放行（resolveKnownModel 里它是独立条目）。
	if got, err := h.mapModel("glm-5.2-max", "cn", false); err != nil || got != "glm-5.2-max" {
		t.Fatalf("大窗口档应正常解析: %q %v", got, err)
	}
}

// TestModelMaxTierIndependentSwitch 大窗口档的开关：无论从哪条入径（-max 名、
// max_context:true），都只该撞上 -max 那一个键，不能拿普通档的开关顶替。
func TestModelMaxTierIndependentSwitch(t *testing.T) {
	h := newModelSettingsHandler(t, testModelCatalog()...)
	h.ApplyModelSettings(ModelSettings{Disabled: []string{"glm-5.2-max"}})

	// 两种写法落在同一档：客户端写 cn:glm-5.2-max，或写 glm-5.2 + max_context。
	for _, c := range []struct {
		model, realm string
		maxOn        bool
	}{
		{"glm-5.2-max", "cn", false},
		{"glm-5.2", "cn", true},
	} {
		if got, err := h.mapModel(c.model, c.realm, c.maxOn); err == nil {
			t.Fatalf("mapModel(%q, maxOn=%v) 应被拒，实得 %q", c.model, c.maxOn, got)
		} else if !strings.Contains(err.Error(), "is disabled") {
			t.Errorf("错误文案应是 disabled: %v", err)
		}
	}
	// 普通档照常。
	if got, err := h.mapModel("glm-5.2", "cn", false); err != nil || got != "glm-5.2" {
		t.Fatalf("关大窗口档不该连累普通档: %q %v", got, err)
	}
	// 目录里只有那一条标灰。
	cat := h.ModelCatalog()
	if len(cat) != 3 {
		t.Fatalf("目录应保留全部 3 个模型，实得 %v", modelIDs(cat))
	}
	for _, e := range cat {
		id, _ := e["id"].(string)
		if got, _ := e["disabled"].(bool); got != (id == "cn:glm-5.2-max") {
			t.Errorf("%s disabled=%v", id, got)
		}
	}
}

// TestModelAliasMapsClientName 映射表让客户端拿任意名字打到指定模型，
// 且优先于真名解析与内置别名表（用户显式写了发给谁，就该听用户的）。
func TestModelAliasMapsClientName(t *testing.T) {
	h := newModelSettingsHandler(t, testModelCatalog()...)
	h.ApplyModelSettings(ModelSettings{Aliases: map[string]string{"gpt-4o": "glm-5.2"}})

	for _, in := range []string{"gpt-4o", "GPT-4O"} {
		got, err := h.mapModel(in, "cn", false)
		if err != nil || got != "glm-5.2" {
			t.Fatalf("mapModel(%q) = %q %v，期望 glm-5.2", in, got, err)
		}
	}
	// 映射目标自己被关掉时，映射不能变成绕过开关的后门。
	h.ApplyModelSettings(ModelSettings{
		Disabled: []string{"glm-5.2"},
		Aliases:  map[string]string{"gpt-4o": "glm-5.2"},
	})
	if got, err := h.mapModel("gpt-4o", "cn", false); err == nil {
		t.Fatalf("映射到已关闭模型应被拒，实得 %q", got)
	}
}

// TestModelSettingsNormalize 归一化：裸名去空格转小写、丢空项；别名键小写、
// 丢空值与自映射（gpt-4o → gpt-4o 等于没配，留着只会让面板显示一堆假映射）。
func TestModelSettingsNormalize(t *testing.T) {
	h := newModelSettingsHandler(t, testModelCatalog()...)
	h.ApplyModelSettings(ModelSettings{
		Disabled: []string{" CN:GLM-5.2 ", "", "  "},
		Aliases: map[string]string{
			"GPT-4o": "glm-5.2",
			"claude": "Claude",
			"empty":  "  ",
			"":       "kimi-k3",
			"kimi":   "kimi-k3",
		},
	})
	got := h.ModelSettings()
	// 手抄进来的 "cn:glm-5.2" 去域前缀后与面板存的公开名是同一个键，落盘只留一个。
	if len(got.Disabled) != 1 || got.Disabled[0] != "glm-5.2" {
		t.Fatalf("公开名归一化失败: %#v", got.Disabled)
	}
	if len(got.Aliases) != 2 {
		t.Fatalf("别名应只剩 2 条（自映射/空值丢掉）: %#v", got.Aliases)
	}
	if got.Aliases["gpt-4o"] != "glm-5.2" || got.Aliases["kimi"] != "kimi-k3" {
		t.Fatalf("别名键未转小写或值丢失: %#v", got.Aliases)
	}
}

// TestModelKeyPerTier 开关键口径：去域前缀、**保留** -max 后缀、转小写。
// 这条决定了 cn:glm-5.2 与 cn:glm-5.2-max 是两个独立开关。
func TestModelKeyPerTier(t *testing.T) {
	cases := map[string]string{
		"cn:glm-5.2":     "glm-5.2",
		"cn:glm-5.2-max": "glm-5.2-max",
		"intl:GPT-5.2":   "gpt-5.2",
		"glm-5.3":        "glm-5.3",
		" GLM-5.3-MAX ":  "glm-5.3-max",
		"":               "",
	}
	for in, want := range cases {
		if got := modelKey(in); got != want {
			t.Errorf("modelKey(%q) = %q，期望 %q", in, got, want)
		}
	}
	// max_context:true 与 <名>-max 落在同一个键上；真名本身带 -max 的条目（Qwen3.8-Max）
	// 其 Max 档是 -max-max，不跟别的键撞。
	if got := modelSwitchKey("cn:glm-5.2", true); got != "glm-5.2-max" {
		t.Errorf("modelSwitchKey(cn:glm-5.2, true) = %q", got)
	}
	// 真名带 -max 的条目：入参的 -max 是名字本身，Max 档是 -max-max。
	if got := modelSwitchKey("cn:qwen3.8-max", true); got != "qwen3.8-max-max" {
		t.Errorf("modelSwitchKey(cn:qwen3.8-max, true) = %q", got)
	}
	if got := modelSwitchKey("cn:glm-5.2-max", false); got != "glm-5.2-max" {
		t.Errorf("modelSwitchKey(cn:glm-5.2-max, false) = %q", got)
	}
}

// TestModelBareNameSharedSwitch 别名/计费口径用的裸名：去域前缀、去 -max 后缀。
// 与开关键相反——别名映射按裸名归组（gpt-4o → glm-5.2 同时管住大窗口档的卡片显示）。
func TestModelBareNameSharedSwitch(t *testing.T) {
	// 注意这里**不**转小写：条目 id 的大小写是上游给的，归一化留给 modelDisabled 做
	// （它查表前自己 lowercase），两处都转只会让人看不出「谁负责大小写」。
	cases := map[string]string{
		"cn:glm-5.2":     "glm-5.2",
		"intl:GPT-5.2":   "GPT-5.2",
		"cn:glm-5.2-max": "glm-5.2",
		"glm-5.3":        "glm-5.3",
		"":               "",
	}
	for in, want := range cases {
		if got := modelBareName(in); got != want {
			t.Errorf("modelBareName(%q) = %q，期望 %q", in, got, want)
		}
	}
}
