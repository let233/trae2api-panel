// model_settings.go 面板「模型列表」页能改的两件网关设置：
//
//	disabled 逐个关掉模型：关掉的模型 /v1/models 不再列出，调用它直接 400；
//	aliases  客户端模型名 → 真实模型 的映射表（映射表里写死的，优先于内置别名表）。
//
// 为什么放在网关入口而不是上游：上游的模型表是账号能力，开关是**使用者的意图**。
// 关掉的模型不该烧上游、不该冷却账号，也不该出现在客户端的选择器里——三件事都在
// 入口这一层，所以判据也只放在这一层。
package server

import (
	"fmt"
	"sort"
	"strings"
)

// ModelSettings 面板提交/回显的形状（JSON 与 config.json 的 models 段同形）。
//
// Disabled 记的是**公开模型名**（不带 realm: 前缀，**保留 -max 后缀**），大小写不敏感。
//
// 两条口径都是故意的：
//   - 不带 realm 前缀：同一个名字在两个地区各有一条时，一个开关同时管住（开关是「我不想
//     让别人用这个名字」，不是一个地区一票）。代价是拿不到「只关国际版」这种颗粒度，
//     那属于人格化路由，不在开关的语义里。
//   - 保留 -max 后缀：Max 档是独立一条（acme 的 glm-5.2-max），关掉大窗口档不影响普通档，
//     反之亦然。早期版本按裸名判、一个开关管两条，用户要的正是把这个拆开。
type ModelSettings struct {
	Disabled []string          `json:"disabled"`
	Aliases  map[string]string `json:"aliases"`
}

// modelSettings 归一化后的查表结构（判据用，不含原始大小写）。
type modelSettings struct {
	disabled map[string]bool
	aliases  map[string]string
}

// normalize 归一化：裸名去空白 + 小写；别名键同样小写，值保持原样（出站要用真名）。
// 自映射（gpt-4o → gpt-4o）丢掉：它只会让「别名优先」那条分支白白抢在真名解析前面。
func (s ModelSettings) normalize() modelSettings {
	out := modelSettings{
		disabled: make(map[string]bool, len(s.Disabled)),
		aliases:  make(map[string]string, len(s.Aliases)),
	}
	for _, d := range s.Disabled {
		// 存进来的可能是面板给的公开名，也可能是用户手改 config 时从模型列表抄的
		// "cn:glm-5.2" —— 去前缀后统一按公开名记，两种写法指向同一个开关。
		_, bare := resolveModel(strings.ToLower(strings.TrimSpace(d)))
		if bare = strings.ToLower(strings.TrimSpace(bare)); bare != "" {
			out.disabled[bare] = true
		}
	}
	for k, v := range s.Aliases {
		k, v = strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(v)
		if k == "" || v == "" || k == strings.ToLower(v) {
			continue
		}
		out.aliases[k] = v
	}
	return out
}

// modelSettings 当前生效的设置。未设置过（老进程/单测）时返回空表：
// nil map 读起来是零值，不用到处判空。
func (h *Handler) modelSettings() modelSettings {
	if s := h.mst.Load(); s != nil {
		return *s
	}
	return modelSettings{disabled: map[string]bool{}, aliases: map[string]string{}}
}

// ApplyModelSettings 立即套用（面板保存时调用，无需重启）。
// 整份替换而不是增量：面板提交的就是全量，增量会让「删掉一条」变成删不掉的幽灵。
func (h *Handler) ApplyModelSettings(s ModelSettings) {
	n := s.normalize()
	h.mst.Store(&n)
}

// ModelSettings 回显当前设置（面板表单初值）。顺序按提交时的原样保留不了，
// 所以 Disabled 从 set 里回读后排序，保证同一个设置每次回显都一模一样。
func (h *Handler) ModelSettings() ModelSettings {
	s := h.modelSettings()
	out := ModelSettings{Disabled: make([]string, 0, len(s.disabled)), Aliases: make(map[string]string, len(s.aliases))}
	for k := range s.disabled {
		out.Disabled = append(out.Disabled, k)
	}
	sort.Strings(out.Disabled)
	for k, v := range s.aliases {
		out.Aliases[k] = v
	}
	return out
}

// modelDisabled 这个模型名是否已被面板关掉（大小写不敏感，公开名口径：
// 不带 realm 前缀、保留 -max 后缀）。
func (h *Handler) modelDisabled(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return false
	}
	return h.modelSettings().disabled[name]
}

// pickModel 校验「最终要发上游的名字」有没有被关掉，并原样返回。
//
// 三种入径（真名 / 客户端别名 / 默认档）都要过这一关：否则「关掉 glm-5.2」之后，
// gpt-4o 还能顺着内置别名表调到它，开关就成了只管 /v1/models 的摆设。
// 4201/未知这类错误保持原来的形状，这里是唯一新增的拒绝。
// disabledName 报错文案里用的名字：Max 档补回后缀，跟 /v1/models 列的那个 id 对齐，
// 否则用户看到的「被关掉的名字」跟面板上勾掉的那条对不上。
func disabledName(base string, maxOn bool) string {
	if maxOn && !strings.HasSuffix(strings.ToLower(base), maxSuffix) {
		return base + maxSuffix
	}
	return base
}

func (h *Handler) pickModel(canon, asked string, maxOn bool) (string, error) {
	// 判的是**这一发实际要用的那个档**，而且只判它自己那一档：canon 带 -max 就是 Max 档
	// 的键（它在 resolveKnownModel 里是独立条目），否则 maxOn 时补上后缀再判。
	// 不再拿裸名互相覆盖——那是旧的「一个开关管两条」，关掉普通档会连累大窗口档。
	if h.modelDisabled(modelSwitchKey(canon, maxOn)) {
		return "", fmt.Errorf("model %q is disabled", disabledName(asked, maxOn))
	}
	return canon, nil
}

// modelSwitchKey 一发请求落在哪个开关上：模型公开名（去 realm）+ Max 档后缀。
//
// maxOn 就无条件补后缀，不判「已经有 -max 了」。因为入参 canon 的 -max 在请求路径上
// 已经剥过一层（handler 先看 -max 名对应的普通档是否已知，已知就剥后缀并置 maxOn），
// 这里剩下的 -max 只可能是真名的一部分：Qwen3.8-Max 的真名是 qwen3.8-max，它的 Max
// 档公开名是 qwen3.8-max-max，补一层正好。
func modelSwitchKey(canon string, maxOn bool) string {
	key := modelKey(canon)
	if maxOn {
		key += maxSuffix
	}
	return key
}
