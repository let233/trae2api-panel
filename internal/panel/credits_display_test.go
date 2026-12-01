package panel

import (
	"os"
	"os/exec"
	"testing"
)

// fmtCredits / fmtCreditText 是纯函数（只吃聚合对象、只返字符串），抠出来喂 node 断言。
//
// 抓的是「显示层会让人读错」的那几件事：
//   - 没有额度采样（credits_measured/credits_allocated 都为 false）不许显示 0——0 会被
//     读成「这个模型不花积分」，而上游其实没给过任何真值；
//   - 有真值时小值不许被砍成 0，整数不许拖小数点；
//   - 分摊值必须带「分摊」标记，不能和账号额度的实测值混成一种读数；
//   - 坏输入不许渲染出 NaN/undefined。
func TestFmtCredits(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("无 node，跳过纯函数断言")
	}
	raw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	driver := `
const assert = require('assert');
const esc = s => String(s == null ? '' : s);
` + extractJSFunc(t, src, "creditText") + "\n" +
		extractJSFunc(t, src, "fmtCreditText") + "\n" +
		extractJSFunc(t, src, "fmtCredits") + `
const strip = s => s.replace(/<[^>]+>/g, '');
// 没有采样 -> 占位，不是 0
assert.strictEqual(strip(fmtCredits({})), '—', '没有额度采样不能显示 0');
assert.strictEqual(strip(fmtCredits({ credits: 5 })), '—', '没有标记的数值也不认');
assert.strictEqual(strip(fmtCredits(null)), '—');
assert.strictEqual(strip(fmtCredits(undefined)), '—');
assert.strictEqual(strip(fmtCredits({ credits: 'abc', credits_measured: true })), '—');
// 实测值：4 位小数看得见，整数不拖点
assert.strictEqual(strip(fmtCredits({ credits: 40.6215, credits_measured: true })), '40.62');
assert.strictEqual(strip(fmtCredits({ credits: 29, credits_measured: true })), '29');
assert.strictEqual(strip(fmtCredits({ credits: 0.9214, credits_measured: true })), '0.921');
assert.strictEqual(strip(fmtCredits({ credits: 0.0043, credits_measured: true })), '0.0043');
assert.strictEqual(strip(fmtCredits({ credits: 0, credits_measured: true })), '0', '实测 0 就该显示 0');
// 分摊值：数值可以一样，但必须带「分摊」
assert.strictEqual(strip(fmtCredits({ credits: 1.5, credits_allocated: true })), '1.5分摊');
assert.strictEqual(strip(fmtCredits({ credits: 0.0043, credits_allocated: true })), '0.0043分摊');
// KPI 用的纯文本口径
assert.strictEqual(fmtCreditText({}), '—');
assert.strictEqual(fmtCreditText({ credits: 5.8574, credits_measured: true }), '5.857');
assert.strictEqual(fmtCreditText({ credits: 12.345, credits_allocated: true }), '12.35');
for (const a of [{}, { credits: 0, credits_measured: true }, { credits: 0.0043, credits_allocated: true }, { credits: 'abc', credits_measured: true }]) {
  const s = strip(fmtCredits(a)) + fmtCreditText(a);
  assert.ok(!/NaN|undefined|Infinity/.test(s), '坏渲染: ' + JSON.stringify(a) + ' -> ' + s);
}
`
	out, err := exec.Command(node, "-e", driver).CombinedOutput()
	if err != nil {
		t.Fatalf("node 断言失败: %v\n%s", err, out)
	}
}
