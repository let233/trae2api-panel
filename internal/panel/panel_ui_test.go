package panel

import (
	"os"
	"strings"
	"testing"
)

// 「加号菜单 / 账号多选 / 分页 / 凭证导入导出」全在前端，后端只提供接口。
// 这个测试守住两端接得上：HTML 有插座、app.js 有接线，避免以后改一边漏一边。
func TestPanelServesImportExportUI(t *testing.T) {
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	js, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	// 顶部只有一个「添加账号」按钮，没有「+▾」二级菜单：导入在账号池工具栏有独立按钮，
	// 导出是工具栏的「导出」。导入已并入「添加账号」弹窗的第三个 tab（没有独立弹层，
	// 也没有「解析预览」按钮——选完文件/粘贴停手即自动解析），主按钮统一是弹窗 footer 的 #btnAddFinish。
	wantHTML := []string{
		`class="tb-accent" id="btnAdd"`, `id="btnAddX"`, `class="tabbar" id="addTabs"`,
		`id="addFootHint"`,
		`class="tbar"`, `id="btnImport"`, `id="btnExport"`, `id="expFmt"`, `id="accQ"`,
		`id="btnPickDisabled"`,
		`id="selBar"`, `id="selCount"`, `id="accSelAll"`,
		`id="accPager"`, `id="pgFirst"`, `id="pgPrev"`, `id="pgInfo"`,
		`id="pgNext"`, `id="pgLast"`, `id="pgSize"`, `id="pgTotal"`,
		`data-tab="import">导入凭证`, `id="addTabImport"`,
		`id="impFiles" type="file" multiple`, `id="impPaste"`,
		`id="impStat"`, `id="impSum"`, `id="impProg"`, `id="impBar"`, `id="impTable"`, `id="impBody"`,
		`支持四种凭证备份格式`,
	}
	for _, w := range wantHTML {
		if !strings.Contains(string(html), w) {
			t.Errorf("index.html 缺少 %s", w)
		}
	}
	// 已下线的「加号菜单」不能再出现：它就是用户要求去掉的那个二级菜单。
	for _, bad := range []string{`id="addSplit"`, `id="btnAddMenu"`, `id="addMenu"`, `data-m="login"`, `data-m="export-all"`,
		`id="impVeil"`, `id="btnImpParse"`, `id="btnImpRun"`,
		`id="btnImpClose"`, `id="btnImpDone"`, "18-TR-*.txt", "trae-accounts-*.json"} {
		if strings.Contains(string(html), bad) {
			t.Errorf("index.html 仍有已下线的 %s", bad)
		}
	}
	wantJS := []string{
		"accounts/import/parse", "accounts/import/run", "import_jobs/",
		"accounts/batch", "accounts/export",
		"function accPageRows(", "function renderPager(", "function renderSelBar(",
		"function exportCreds(", "function impPoll(", "colspan=\"13\"",
		"function parseImp(", "function pickDisabled(", "btnPickDisabled",
	}
	for _, w := range wantJS {
		if !strings.Contains(string(js), w) {
			t.Errorf("app.js 缺少 %s", w)
		}
	}
}
