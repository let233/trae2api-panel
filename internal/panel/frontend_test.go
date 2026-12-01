package panel

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// TestAppJSIdsExistInHTML 静态配对：app.js 里 $('x') 引用的 id 必须在 index.html 存在。
// 排版被重写/合并时最容易丢容器——$() 返回 null → TypeError 被函数自己的 try/catch 吞掉，
// 同一次调用里排在后面的渲染整段跳过，表现为「整块空白但接口 200、console 无异常」。
// 这条静态检查先于浏览器，一秒级拦下这类静默空白。
func TestAppJSIdsExistInHTML(t *testing.T) {
	app, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, m := range regexp.MustCompile(`\$\('([A-Za-z0-9_-]+)'\)`).FindAllStringSubmatch(string(app), -1) {
		n++
		if !strings.Contains(string(html), `id="`+m[1]+`"`) {
			t.Errorf("app.js 引用的 id 在 index.html 里不存在: %s", m[1])
		}
	}
	if n == 0 {
		t.Fatal("没有从 app.js 里扫到任何 id 引用，正则可能失效")
	}
}

// TestModelRowShowsMaxTag Max 档行要带标记：它与原条目同名同展示名，
// 不标出来会被看成两行重复的模型。
func TestModelRowShowsMaxTag(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("无 node，跳过模型行断言")
	}
	raw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	// fmtNum / fnLabel 是单行函数，extractJSFunc 抠不出来，按 app.js 逐字复刻（同 audit_panel_test）。
	driver := `const assert = require('assert');
function fmtNum(n) { return Number(n || 0).toLocaleString('en-US'); }
const FN_LABEL = { solo_work_lite: 'Work', solo_coder: 'Coder' };
function fnLabel(fn) { return FN_LABEL[fn] || fn || '—'; }
` + extractJSFunc(t, src, "esc") + "\n" +
		extractJSFunc(t, src, "tag") + "\n" +
		extractJSFunc(t, src, "switchLabel") + "\n" +
		extractJSFunc(t, src, "thinkCell") + "\n" +
		extractJSFunc(t, src, "mdCaps") + "\n" +
		extractJSFunc(t, src, "mdKey") + "\n" +
		extractJSFunc(t, src, "mdSwitchHtml") + "\n" +
		extractJSFunc(t, src, "mdAliasRows") + "\n" +
		extractJSFunc(t, src, "mdAliasNamesFor") + "\n" +
		extractJSFunc(t, src, "mdMapInputHtml") + "\n" +
		extractJSFunc(t, src, "mdRowHtml") + `
const mdSet = { ready: true, disabled: [], aliases: { 'gpt-4o': 'glm-5.2' } };
const maxRow = mdRowHtml({ id: 'cn:glm-5.2-max', name: 'GLM-5.2', context_length: 1000000, max: true });
assert.ok(maxRow.includes('Max 上下文'), 'Max 档行没标记: ' + maxRow);
const baseRow = mdRowHtml({ id: 'cn:glm-5.2', name: 'GLM-5.2', context_length: 116000 });
assert.ok(!baseRow.includes('Max 上下文'), '普通行不该有 Max 标记: ' + baseRow);
// 订阅专享：Free 号调它必 1005，必须能和普通模型区分开
const paidRow = mdRowHtml({ id: 'intl:gpt-6.1-sol', name: 'GPT-6.1-Sol', paid_only: true });
assert.ok(paidRow.includes('需订阅'), '订阅专享模型没标记: ' + paidRow);
assert.ok(!baseRow.includes('需订阅'), '普通模型不该有需订阅标记: ' + baseRow);
`
	out, err := exec.Command(node, "-e", driver).CombinedOutput()
	if err != nil {
		t.Fatalf("node 断言失败: %v\n%s", err, out)
	}
}

// TestModelSwitchAndAliases 模型开关/映射的前端纯逻辑：开关按**裸名**判定（去域前缀、
// 去 -max 后缀、转小写，与 Go 侧 modelBareName 同口径）；Max 档不给独立开关（网关按裸名
// 管，单独关做不到，给了就是骗人）；表单行 ↔ 别名表要丢掉空行与自映射。
func TestModelSwitchAndAliases(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("无 node，跳过模型开关断言")
	}
	raw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	driver := `const assert = require('assert');
` + extractJSFunc(t, src, "esc") + "\n" +
		extractJSFunc(t, src, "mdKey") + "\n" +
		extractJSFunc(t, src, "mdSwitchHtml") + "\n" +
		extractJSFunc(t, src, "mdAliasRows") + "\n" +
		extractJSFunc(t, src, "mdAliasNamesFor") + "\n" +
		extractJSFunc(t, src, "mdAliasFromText") + "\n" +
		extractJSFunc(t, src, "mdMapInputHtml") + `
const mdSet = { ready: true, disabled: [], aliases: { 'gpt-4o': 'glm-5.2', 'claude-3': 'kimi-k3' } };
assert.strictEqual(mdKey('cn:glm-5.2'), 'glm-5.2');
assert.strictEqual(mdKey('intl:GPT-5.2-max'), 'gpt-5.2-max', 'Max 档是另一条，键要带后缀');
assert.strictEqual(mdKey(''), '');

// 开关：真开关（带滑块），不是状态胶囊；点一下由 data-md-toggle 带上裸名。
const onRow = mdSwitchHtml({ id: 'cn:glm-5.2' });
assert.ok(onRow.indexOf('data-md-toggle="glm-5.2"') >= 0, '开着的模型没有开关: ' + onRow);
assert.ok(onRow.indexOf('class="md-tgl on"') >= 0, '默认应为可用: ' + onRow);
assert.ok(onRow.indexOf('md-tgl-knob') >= 0, '开关没有滑块: ' + onRow);
assert.ok(onRow.indexOf('aria-checked="true"') >= 0, '缺少 aria 状态: ' + onRow);
const offRow = mdSwitchHtml({ id: 'cn:glm-5.2', disabled: true });
assert.ok(offRow.indexOf('class="md-tgl off"') >= 0, '关闭的模型没标成 off: ' + offRow);
assert.ok(offRow.indexOf('aria-checked="false"') >= 0, '缺少 aria 状态: ' + offRow);

// Max 档是真开关，键带 -max：关它不影响普通档。
const maxRow = mdSwitchHtml({ id: 'cn:glm-5.2-max', max: true });
assert.ok(maxRow.indexOf('data-md-toggle="glm-5.2-max"') >= 0, 'Max 档应有自己的开关: ' + maxRow);
assert.ok(maxRow.indexOf('class="md-tgl on"') >= 0, 'Max 档默认应为可用: ' + maxRow);
assert.ok(maxRow.indexOf('inherit') < 0, 'Max 档不该再是只读胶囊: ' + maxRow);

assert.strictEqual(mdSwitchHtml({}), '', '没有 id 的条目不该渲染开关');

// 卡片别名输入框：直接挂在要映射到的模型上，Max 档不给（跟上级共用）。
const mapRow = mdMapInputHtml({ id: 'cn:glm-5.2' });
assert.ok(mapRow.indexOf('data-md-map="glm-5.2"') >= 0, '卡片没有别名输入框: ' + mapRow);
assert.ok(mapRow.indexOf('value="gpt-4o"') >= 0, '已配的别名没回显: ' + mapRow);
assert.ok(mapRow.indexOf('has') >= 0, '配了别名的输入框没描边: ' + mapRow);
const maxMap = mdMapInputHtml({ id: 'cn:glm-5.2-max' });
assert.ok(maxMap.indexOf('data-md-map="glm-5.2-max"') >= 0, 'Max 档也该有自己的别名框: ' + maxMap);
assert.strictEqual(mdMapInputHtml({}), '', '没有 id 的条目不该渲染别名框');

// 文本 → 整张别名表：逗号/空白都算分隔，键归一为小写，自映射丢掉，
// 且只替换指向本模型的旧键（别的模型的映射不能被顺手删掉）。
const next = mdAliasFromText({ 'gpt-4o': 'glm-5.2', 'claude-3': 'kimi-k3' }, 'glm-5.2',
  ' GPT-5.2 , gpt-4o,, glm-5.2 ');
assert.deepStrictEqual(next, { 'claude-3': 'kimi-k3', 'gpt-5.2': 'glm-5.2', 'gpt-4o': 'glm-5.2' },
  '别名表重建不对: ' + JSON.stringify(next));
assert.deepStrictEqual(mdAliasNamesFor('glm-5.2'), ['gpt-4o'], '回读别名不对: ' + mdAliasNamesFor('glm-5.2'));

const rows = mdAliasRows({ b: 'x', a: 'y' });
assert.deepStrictEqual(rows.map(r => r.from), ['a', 'b'], '别名没按客户端名排序');
assert.strictEqual(rows[0].to, 'y');
assert.deepStrictEqual(mdAliasRows(null), []);
`
	out, err := exec.Command(node, "-e", driver).CombinedOutput()
	if err != nil {
		t.Fatalf("node 断言失败: %v\n%s", err, out)
	}
}

// TestModelFilterPure 模型筛选/排序是纯函数（只吃参数、只返值），抠出来喂 node 断言。
// 抓的是「算错会筛掉本该显示的模型」那几件事：空条件全通过、关键字 AND、域前缀、
// 排序不倒序。没有 node 就跳过——这是给改筛选逻辑的人兜底，不是 CI 硬依赖。
func TestModelFilterPure(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("无 node，跳过模型筛选断言")
	}
	raw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	driver := `
const assert = require('assert');
` + extractJSFunc(t, src, "mdCaps") + "\n" +
		extractJSFunc(t, src, "mdSearchText") + "\n" +
		extractJSFunc(t, src, "mdMatch") + "\n" +
		extractJSFunc(t, src, "mdSortList") + `
const a = { id: 'cn:glm-5.2', name: 'GLM-5.2', capability: 'reasoning_model', function: 'solo_work_lite', context_length: 200000, max_output_tokens: 32000 };
const b = { id: 'intl:gpt-5.4', name: 'GPT-5.4', capability: 'reasoning_model', function: 'solo_coder', context_length: 128000, max_output_tokens: 64000 };
const c = { id: 'cn:kimi-k3', name: '', capability: 'reasoning_model', function: 'solo_work_lite' };
// 能力胶囊上的词也要能搜到（那一列已经不显示上游枚举了）
assert.ok(mdMatch(a, { q: '推理' }), '搜「推理」应命中');
assert.ok(mdMatch({ id: 'x', supports_image: true }, { q: '视觉' }), '搜「视觉」应命中');
assert.ok(!mdMatch({ id: 'x' }, { q: '视觉' }), '没有该能力不该命中');
// 空条件：全部通过
assert.ok(mdMatch(a, { q: '', realm: '', fn: '', sort: 'default' }));
// 关键字：ID 命中、展示名命中（大小写不敏感）、多词 AND
assert.ok(mdMatch(a, { q: 'glm' }));
assert.ok(mdMatch(a, { q: 'GLM-5.2' }));
assert.ok(!mdMatch(a, { q: 'cn glm-5.2 nope' }), '多关键词是 AND');
// 域前缀筛选：cn 只留 cn:，intl 只留 intl:
assert.ok(mdMatch(a, { realm: 'cn' }) && !mdMatch(b, { realm: 'cn' }));
assert.ok(mdMatch(b, { realm: 'intl' }));
// 通道筛选
assert.ok(mdMatch(a, { fn: 'solo_work_lite' }) && !mdMatch(b, { fn: 'solo_work_lite' }));
// 排序：上下文档 大→小；缺字段当 0 排最后，不冒充最大
const byCtx = mdSortList([c, a, b], { sort: 'context' });
assert.strictEqual(byCtx[0].id, 'cn:glm-5.2');
assert.strictEqual(byCtx[byCtx.length - 1].id, 'cn:kimi-k3');
const byOut = mdSortList([a, b], { sort: 'output' });
assert.strictEqual(byOut[0].id, 'intl:gpt-5.4');
const byName = mdSortList([b, a], { sort: 'name' });
assert.strictEqual(byName[0].id, 'cn:glm-5.2');
// mdSortList 不改动入参（上游原始顺序可回溯）
const orig = [c, a, b];
mdSortList(orig, { sort: 'name' });
assert.strictEqual(orig[0].id, 'cn:kimi-k3', 'mdSortList 不能改动入参');
`
	out, err := exec.Command(node, "-e", driver).CombinedOutput()
	if err != nil {
		t.Fatalf("node 断言失败: %v\n%s", err, out)
	}
}

// TestExpiryRowShowsNickname 到期提醒的「账号」列要跟账号表一样先显示昵称。
// 这一格曾直接打印 uid：15 位数字跟上面的「MisakaNo」对不上人，而这里正是要按人
// 判断「谁的积分先作废」。uid 退成第二行小字，专门解决同昵称两个号的歧义。
//
// 顺带钉住收纳：默认只露前 3 个号，其余收进一行（同 WorkBuddy 面板）——
// 号一多这张表会把整屏撑满，而真正要看的就是排在最前那几个。
func TestExpiryRowShowsNickname(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("无 node，跳过到期提醒断言")
	}
	raw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	// 假 DOM：renderExpiry 只写 innerHTML；applyExpToggle 的 querySelector 返回 null 即早退，
	// 收纳状态在真实浏览器里由点击改 expOpen 后重进本函数，这里只断言首屏渲染。
	driver := `
const assert = require('assert');
const box = { innerHTML: '', querySelector: () => null, querySelectorAll: () => [] };
global.$ = (id) => (id === 'expBody' ? box : null);
global.esc = (s) => String(s == null ? '' : s);
global.fmtNum = (n) => String(n);
global.isUSD = (a) => a.realm === 'intl';
const EXP_HEAD = 3;
let expOpen = false;
let expNote = null;
` + extractJSFunc(t, src, "setHTML") + "\n" +
		extractJSFunc(t, src, "setText") + "\n" +
		extractJSFunc(t, src, "renderExpiry") + "\n" +
		extractJSFunc(t, src, "applyExpToggle") + `
const accts = [];
for (let i = 1; i <= 5; i++) {
  accts.push({ uid: 'u' + i, nickname: '昵称' + i, credits: 100 * i, expire: Math.floor(Date.now() / 1000) + i * 86400 });
}
accts.push({ uid: 'usd', realm: 'intl', credits: 0, expire: Math.floor(Date.now() / 1000) });
renderExpiry(accts);
// 美元号不入表：5 行都来自积分号
assert.strictEqual((box.innerHTML.match(/class="who"/g) || []).length, 5, '应只有 5 个积分号入表');
// 昵称在前、uid 在小字里
assert.ok(box.innerHTML.includes('>昵称1<') && box.innerHTML.includes('>u1<'), '账号列没显示昵称');
// 只露 3 个：后 2 行带 hidden，收纳按钮报 2
assert.strictEqual((box.innerHTML.match(/data-exp-row="rest" hidden/g) || []).length, 2, '后 2 行应默认收起');
assert.ok(box.innerHTML.includes('data-exp-rest="2"'), '收纳按钮应报出被收起的账号数');
// 3 个以内不出现收纳行（避免空按钮）
renderExpiry(accts.slice(0, 3));
assert.ok(!box.innerHTML.includes('data-exp-rest'), '3 个号时不该有收纳行');
`
	out, err := exec.Command(node, "-e", driver).CombinedOutput()
	if err != nil {
		t.Fatalf("node 断言失败: %v\n%s", err, out)
	}
}
