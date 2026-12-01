package panel

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestToggleKeepsListInPlace 点开关**不能**整列重建。
// 每列的 .md-col-body 是独立滚动容器，innerHTML 一换 scrollTop 就归零——用户在一列
// 中部点一下「关闭」，列表自己弹回顶部。这条是照着实测 bug 写的回归：
// 探针（testdata/model_toggle_probe.js）里 box.innerHTML 只是计数，一旦被赋值就说明
// 又走了整列重建。同时盯住另外两件事：只有被点的模型（含它的 -max 卡）变了状态，
// 顶部计数行刷新了。
func TestToggleKeepsListInPlace(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("无 node，跳过开关就地更新断言")
	}
	raw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	probe, err := os.ReadFile(filepath.Join("testdata", "model_toggle_probe.js"))
	if err != nil {
		t.Fatal(err)
	}
	// 只抠 toggle 链路真正调用到的函数：多抠的会在假 DOM 上炸，少抠的直接 ReferenceError。
	funcs := extractJSFunc(t, src, "mdKey") + "\n" +
		extractJSFunc(t, src, "mdApplyDisabled") + "\n" +
		extractJSFunc(t, src, "mdSetLoad") + "\n" +
		extractJSFunc(t, src, "mdSetToggleDom") + "\n" +
		extractJSFunc(t, src, "mdPatchModel") + "\n" +
		extractJSFunc(t, src, "toggleModel") + "\n"
	driver := strings.Replace(string(probe), "/*__FUNCS__*/", funcs, 1)
	out, err := exec.Command(node, "-e", driver).CombinedOutput()
	if err != nil {
		t.Fatalf("node 断言失败: %v\n%s", err, out)
	}
}
