'use strict';
// model_toggle_probe.js —— 模型开关「就地更新」的探针。
// 由 TestToggleKeepsListInPlace 把 app.js 里的相关函数抠出来填进下面的占位注释处，
// 再喂给 node 跑。假 DOM 只实现被测代码真正用到的几个成员，不引 jsdom。
// 关心两件事：点开关不整列重建（否则列表被弹回顶部），以及 -max 档是**独立**开关
// （关普通档不该把大窗口档那张卡一起压暗）。
const assert = require('assert');
/*__FUNCS__*/

let renders = 0;
let countCalls = 0;

function mkCls(init) {
  const o = { toggle(n, v) { o[n] = !!v; }, contains(n) { return !!o[n]; } };
  Object.assign(o, init || {});
  return o;
}
function mkBtn(off) {
  const txt = { textContent: off ? '已关闭' : '可用' };
  const btn = {
    classList: mkCls({ on: !off, off: !!off }),
    attrs: {},
    title: '',
    setAttribute(k, v) { btn.attrs[k] = v; },
    querySelector(sel) { return sel === '.md-tgl-txt' ? txt : null; },
  };
  return { btn: btn, txt: txt };
}
function mkCard(id, off, withBtn) {
  const pair = withBtn ? mkBtn(off) : null;
  const inp = { value: '', defaultValue: '', classList: mkCls({}) };
  const card = {
    attrs: { 'data-copy': id },
    classList: mkCls({ off: !!off }),
    getAttribute(k) { return card.attrs[k]; },
    querySelector(sel) {
      if (sel === '.md-tgl[data-md-toggle]') return pair ? pair.btn : null;
      if (sel === '.md-map-in[data-md-map]') return inp;
      return null;
    },
    btn: pair ? pair.btn : null,
    txt: pair ? pair.txt : null,
    inp: inp,
  };
  return card;
}

const plain = mkCard('cn:glm-5.2', false, true);
const maxCard = mkCard('cn:glm-5.2-max', false, true);
const other = mkCard('cn:kimi-k3', false, true);
const cards = [plain, maxCard, other];
const box = {
  set innerHTML(v) { renders++; },
  get innerHTML() { return ''; },
  querySelectorAll(sel) { return sel === '.md-item' ? cards : []; },
};
const countEl = { textContent: '', className: '' };
const mdAll = [{ id: 'cn:glm-5.2' }, { id: 'cn:glm-5.2-max' }, { id: 'cn:kimi-k3' }];
const mdSet = { ready: true, disabled: [], aliases: {} };

let nextDisabled = ['glm-5.2'];
function mdCountRefresh() { countCalls++; }
function $(id) { return id === 'mdCols' ? box : countEl; }
async function api() { return { settings: { disabled: nextDisabled, aliases: {} } }; }
function toast() {}

(async () => {
  // 关普通档：只该动这一张卡，-max 那张是另一个开关，一张都不许跟着变。
  await toggleModel('glm-5.2', true);
  assert.strictEqual(renders, 0, '点开关触发了整列重建（会把用户弹回列表顶部）');
  assert.ok(countCalls >= 1, '开关变了但顶部计数行没刷新');
  assert.strictEqual(plain.classList.off, true, '被关掉的卡片没压暗');
  assert.strictEqual(plain.btn.classList.off, true, '开关没切到 off');
  assert.strictEqual(plain.btn.classList.on, false, '开关还留着 on');
  assert.strictEqual(plain.btn.attrs['aria-checked'], 'false', 'aria 状态没跟着变');
  assert.strictEqual(plain.txt.textContent, '已关闭', '开关文字没变');
  assert.strictEqual(maxCard.classList.off, false, '普通档关掉后 -max 卡被连累了');
  assert.strictEqual(maxCard.btn.classList.off, false, '-max 开关被连累了');
  assert.strictEqual(other.classList.off, false, '别的模型被顺手改了');

  // 再关大窗口档：只动它自己，普通档保持已关闭、别的模型照旧可用。
  nextDisabled = ['glm-5.2', 'glm-5.2-max'];
  await toggleModel('glm-5.2-max', true);
  assert.strictEqual(renders, 0, '关 -max 时整列被重建了');
  assert.strictEqual(maxCard.classList.off, true, '-max 卡没压暗');
  assert.strictEqual(maxCard.btn.classList.off, true, '-max 开关没切到 off');
  assert.strictEqual(maxCard.btn.attrs['aria-checked'], 'false', '-max aria 没跟着变');
  assert.strictEqual(plain.btn.classList.off, true, '普通档的开关状态被改回去了');
  assert.strictEqual(other.classList.off, false, '别的模型被顺手改了');

  // 反向：只开大窗口档，普通档仍是关闭的。
  nextDisabled = ['glm-5.2'];
  await toggleModel('glm-5.2-max', false);
  assert.strictEqual(maxCard.btn.classList.on, true, '-max 没恢复可用');
  assert.strictEqual(plain.btn.classList.off, true, '开 -max 把普通档一起开了');
  console.log('ok');
})().then(() => process.exit(0)).catch(e => { console.error(e.message); process.exit(1); });
