// model_settings.go 模型列表页的开关与映射表单。
//
// 这两项是**网关入口**的判据（/v1/models 列不列、调用放不放行、客户端名字映射到谁），
// 所以面板只管收集与保存，判定全部在 internal/server（见 model_settings.go 那边）。
package panel

import (
	"encoding/json"
	"io"
	"net/http"
)

// ModelSettings 面板提交/回显的形状（与 config.json 的 models 段、server.ModelSettings 同形）。
//
//	disabled 关掉的模型（裸名：不带 cn:/intl: 前缀与 -max 后缀，大小写不敏感）
//	aliases  客户端模型名 → 真实模型
type ModelSettings struct {
	Disabled []string          `json:"disabled"`
	Aliases  map[string]string `json:"aliases"`
}

// modelSettingsGet 当前生效的开关/映射，作为模型页表单的初值。
func (p *Panel) modelSettingsGet(w http.ResponseWriter, r *http.Request) {
	if p.cfg.ModelSettings == nil {
		writeErr(w, http.StatusNotImplemented, "model settings unavailable")
		return
	}
	writeJSON(w, http.StatusOK, p.cfg.ModelSettings())
}

// modelSettingsSave 保存模型开关/映射：落盘 config.json 并立即生效（不用重启）。
// 返回保存后的实际值而不是入参：服务端会归一化（小写、丢空项、丢自映射），
// 前端拿返回值刷一遍界面，就不会出现「本地显示的和真正生效的不一样」。
func (p *Panel) modelSettingsSave(w http.ResponseWriter, r *http.Request) {
	if p.cfg.SaveModelSettings == nil || p.cfg.ModelSettings == nil {
		writeErr(w, http.StatusNotImplemented, "model settings unavailable")
		return
	}
	// 设置就这么点大，1MB 只是防呆上限：别让一个粘贴错的文件把内存吃掉。
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read body: "+err.Error())
		return
	}
	var in ModelSettings
	if err := json.Unmarshal(raw, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	warn, err := p.cfg.SaveModelSettings(in)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if warn == nil {
		warn = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"settings": p.cfg.ModelSettings(),
		"warnings": warn,
	})
}

// modelCatalog 模型页的目录：优先全量目录（含已关闭项），没有就退回网关视图。
func (p *Panel) modelCatalog() []map[string]any {
	if p.cfg.ModelCatalog != nil {
		return p.cfg.ModelCatalog()
	}
	if p.cfg.Models != nil {
		return p.cfg.Models()
	}
	return nil
}
