'use strict';
/* ── 状态 ─────────────────────────────────────────────────────────── */
/* 密钥放 localStorage，**不是** sessionStorage：sessionStorage 是「每标签页一份、关掉就没」，
   于是每次重开面板都要重输一次——这正是「前端无法本地存储 api_key」的根因。
   WB 仓同处也是 localStorage（LS_KEY），这里对齐。
   注意副作用：面板若经公网隧道访问，这串密钥会长期留在本机浏览器里——「登出」负责清干净。 */
const LS_KEY = 'tw2a_key', LS_THEME = 'tw2a_theme';
/* 密钥的唯一事实源 = localStorage（照 WB 仓：不设模块级缓存，用到就现读）。
   两个存取器保留 try/catch：浏览器禁用存储时 getItem/setItem 会抛 SecurityError，
   不能让它把每次请求带崩（原来散在各处的 try/catch 集中到这里）。
   ponytail: 存储介质必须是 localStorage 不是 sessionStorage，见 LS_KEY 处注释。 */
function storedKey() {
  try { return localStorage.getItem(LS_KEY) || ''; } catch (e) { return ''; }
}
function saveKey(v) {
  try { localStorage.setItem(LS_KEY, v); } catch (e) {}
}
function clearKey() {
  // 两个 store 都清：修复前写进 sessionStorage 的那份遗留值也要带走，登出不留痕。
  try { localStorage.removeItem(LS_KEY); } catch (e) {}
  try { sessionStorage.removeItem(LS_KEY); } catch (e) {}
}
let theme = localStorage.getItem(LS_THEME) || 'auto';   // auto | light | dark
let view = 'accounts';
let cfgLoaded = null;
let logPin = true, logCh = 'all', loginID = '', refTimer = null;
let usageHours = 72;                   // 账号池用量列窗口，由 overview 的 usage_hours 同步
let ready = false;                       // 认证探测通过后才允许拉数据，避免把 401 当加载失败刷 toast

const $ = id => document.getElementById(id);

/* ── 主题 ─────────────────────────────────────────────────────────── */
/* 两态翻转（浅/深），首次访问跟随系统偏好；点击总是切换可见外观，符合直觉。 */
function effTheme() {
  return theme === 'auto' ? (matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark') : theme;
}
function applyTheme() {
  const eff = effTheme();
  document.documentElement.dataset.theme = eff;
  $('icoTheme').innerHTML = eff === 'light'
    ? '<circle cx="8" cy="8" r="3"/><path d="M8 1v2M8 13v2M1 8h2M13 8h2M3.2 3.2l1.4 1.4M11.4 11.4l1.4 1.4M12.8 3.2l-1.4 1.4M4.6 11.4l-1.4 1.4"/>'
    : '<path d="M13.2 9.6A5.6 5.6 0 0 1 6.4 2.8a5.6 5.6 0 1 0 6.8 6.8z"/>';
  $('btnTheme').title = eff === 'light' ? '切换到深色' : '切换到浅色';
}

/* ── 手机抽屉导航（≤760px）─────────────────────────────────────────
   本脚本在 <head> 加载（DOM 未就绪），故：元素惰性查询 + 点击事件委托。 */
function navSet(open) {
  const navEl = document.querySelector('.nav'), scrim = document.getElementById('navScrim');
  if (!navEl || !scrim) return;
  navEl.classList.toggle('open', open);
  scrim.classList.toggle('on', open);
  document.body.classList.toggle('nav-open', open);
  const btn = document.getElementById('btnNav');
  if (btn) btn.setAttribute('aria-expanded', String(open));
}
document.addEventListener('click', e => {
  const t = e.target;
  if (!(t && t.closest)) return;
  if (t.closest('#btnNav')) {
    const n = document.querySelector('.nav');
    navSet(!!(n && !n.classList.contains('open')));
  } else if (t.closest('#navScrim')) {
    navSet(false);
  }
});
addEventListener('keydown', e => { if (e.key === 'Escape') navSet(false); });

/* ── 请求 ─────────────────────────────────────────────────────────── */
async function api(path, opts = {}) {
  const h = Object.assign({}, opts.headers || {});
  const sent = storedKey();               // 本次实际发出的密钥（快照）
  if (sent) h['Authorization'] = 'Bearer ' + sent;
  if (opts.body) h['Content-Type'] = 'application/json';
  const r = await fetch('/panel/api/' + path, Object.assign({}, opts, { headers: h }));
  if (r.status === 401) {
    // 后台轮询发出时还没密钥，这次 401 回来时密钥已填好——不能把弹窗再盖上去。
    if (sent === storedKey()) openKey();
    throw new Error('密钥无效或未填写');
  }
  const d = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(d.error || ('HTTP ' + r.status));
  return d;
}
function toast(msg, cls) {
  const el = document.createElement('div');
  el.className = 'tst ' + (cls || '');
  el.textContent = msg;
  $('toasts').appendChild(el);
  setTimeout(() => el.remove(), 3600);
}
// esc 文本/属性双安全转义。不能只用 div.innerHTML（它转义 <>& 但不转义引号），
// 否则字符串拼进 HTML 属性（如 title="..."）时引号可闭合属性并注入事件处理器。
// 显式替换 5 个字符：& < > " '（& 必须最先，避免二次转义）。
function esc(s) {
  return String(s == null ? '' : s)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}
function tag(cls, text, title) {
  return '<span class="tag ' + cls + '"' + (title ? ' title="' + esc(title) + '"' : '') + '>' + esc(text) + '</span>';
}

/* ── 渲染节流：内容没变就不碰 DOM ────────────────────────────────────
   5s 轮询每一轮都会把整张表重新拼一遍字符串再 innerHTML：绝大多数轮次数据根本
   没变，但浏览器仍要丢掉旧节点、重新解析 HTML、重新布局——账号表/请求记录表
   （最多 1000 行 × 11 列）/日志框的重建就是这样把主线程啃出卡顿的，副作用还包括
   滚动位置跳动、鼠标悬停的 title 消失、文本选中被清空。
   setHTML 记住上一次写进这个容器的字符串，相同就整段跳过（只做一次字符串比较）。
   容器自身的属性不会被 innerHTML 覆盖，用它存记忆值不会因为子节点重建而丢。   */
function setHTML(el, html) {
  if (!el) return false;
  if (el.__html === html) return false;
  el.__html = html;
  el.innerHTML = html;
  return true;
}
// setText 同理：文本相同就跳过，省掉一次文本节点替换与随之而来的重排。
function setText(el, text) {
  if (!el) return;
  const s = String(text);
  if (el.__text === s) return;
  el.__text = s;
  el.textContent = s;
}
/* busy 各视图的「在途请求」计数：5s 轮询赶上一次慢响应（上游慢、归档读盘、代理抖动）
   时会一层层叠起来，后面的响应回来又重绘一遍旧数据——越点越卡就是这么放大的。
   轮询触发的加载（quiet=true）在上一轮未完成时直接跳过，手动刷新不受限。 */
const busy = { overview: 0, usage: 0, logs: 0 };

// copyText 复制到剪贴板。必须留 execCommand 兜底：navigator.clipboard 只在安全上下文
// （https / localhost）可用，而面板经常是从局域网 IP 用 http 打开的——那时 clipboard
// 是 undefined，直接调用会静默失败，用户以为点了没反应。
function copyText(text) {
  const done = () => toast('已复制 ' + text);
  if (navigator.clipboard && window.isSecureContext) {
    navigator.clipboard.writeText(text).then(done, () => fallbackCopy(text, done));
    return;
  }
  fallbackCopy(text, done);
}
function fallbackCopy(text, done) {
  const ta = document.createElement('textarea');
  ta.value = text;
  ta.setAttribute('readonly', '');
  ta.style.cssText = 'position:fixed;top:-1000px;left:-1000px;opacity:0';
  document.body.appendChild(ta);
  ta.select();
  let ok = false;
  try { ok = document.execCommand('copy'); } catch (e) { ok = false; }
  document.body.removeChild(ta);
  if (ok) done(); else toast('复制失败，请手动选中：' + text);
}

/* ── 密钥门 ───────────────────────────────────────────────────────── */
function openKey() {
  const v = $('keyVeil');
  if (v.classList.contains('on')) return;
  $('keyErr').hidden = true;
  v.classList.add('on');
  setTimeout(() => $('keyInput').focus(), 60);
}
async function submitKey() {
  const v = $('keyInput').value.trim();
  if (!v) return;
  saveKey(v);
  try {
    await api('overview');                // 认证探测成功才关弹窗
    $('keyErr').hidden = true;
    $('keyVeil').classList.remove('on');
    start();
  } catch (e) {
    $('keyErr').hidden = false;
  }
}

/* ── 路由 ─────────────────────────────────────────────────────────── */
const TITLES = { accounts: '账号池', models: '模型列表', speed: '模型测速', usage: '用量', packages: '积分构成', config: '配置', logs: '运行日志' };
function go(v) {
  navSet(false);
  view = v;
  document.querySelectorAll('.view').forEach(s => s.hidden = s.id !== 'view-' + v);
  document.querySelectorAll('.nav a').forEach(a => a.classList.toggle('on', a.dataset.view === v));
  $('ttl').textContent = TITLES[v];
  if (!ready) return;                    // 认证探测通过后 start() 会再调一次
  if (v === 'accounts') loadOverview(true);
  if (v === 'models' && !$('mdCols').children.length) loadModels();
  if (v === 'usage') loadUsage(true);
  if (v === 'packages') loadPackages();
  if (v === 'config') loadConfig();
  if (v === 'logs') loadLogs();
}

/* ── 账号池 ───────────────────────────────────────────────────────── */
// 额度口径：上游两套计费体系字段不同名、不可换算（国内积分 / 国际美元）。
//   isUSD(a) true  → 看 used_usd / limit_usd（国际按量计费，credits 恒 0）
//   isUSD(a) false → 看 credits / credits_total（国内积分）
// 未标口径的老数据一律当积分，零回归。
// isUSD 账号是不是美元计费。
//
// 认两个键名是**故意的**：overview（pool.Status）发 credit_unit，「额度构成」接口历史上发过
// unit。两个名字指同一个概念，漏认一个的后果是美元号被判成积分号 → 整张卡显示 0
// （就是用户截图里那个 0，而且静默、不报错）。这里容错 + 接口侧已统一成 credit_unit。
function isUSD(a) {
  return !!(a && (a.credit_unit === 'usd' || a.unit === 'usd'));
}

// fmtUSD 美元金额。国际版 Free plan 是「$1 免费额度」这种量级，已用量实测 $0.00059：
// 固定 2 位小数会把已用显示成 0.00，所以最多给到 6 位、去掉多余尾零，最少保 2 位。
function fmtUSD(v) {
  const n = Number(v);
  if (!Number.isFinite(n)) return '$—';
  const s = n.toFixed(6).replace(/0+$/, '');
  if (s.endsWith('.')) return '$' + n.toFixed(2);
  return '$' + (s.includes('.') && s.split('.')[1].length >= 2 ? s : n.toFixed(2));
}

// usdRemain 剩余美元。
function usdRemain(a) {
  return Math.max(0, Number(a && a.limit_usd || 0) - Number(a && a.used_usd || 0));
}

// credTitle 额度列提示：解释数字是什么、以及「0」是什么。
function credTitle(a) {
  if (isUSD(a)) {
    const limit = Number(a.limit_usd || 0), used = Number(a.used_usd || 0);
    return '国际版按量计费（美元）：已用 ' + fmtUSD(used) + ' / 额度 ' + fmtUSD(limit) +
      '。上游 is_dollar_usage_billing=true，积分字段（credits_limit）恒 0，' +
      '所以这一列不能按积分读——免费号是 $1 免费额度，不是无限。';
  }
  // 国际号还没取到美元数时同理：别提积分——0 会被读成「没额度 / 无限量」。
  if (a && a.realm === 'intl') {
    return '国际版按美元计量：点「刷新」取一次剩余额度（上游积分字段恒 0，不是无限量）。';
  }
  return '剩余 / 总额（上游积分包）';
}
// credCell 额度列单元格：只给一行「剩余 / 总额」；已用量与百分比在悬停提示（credTitle）里，
// 单元格再压一行小字是重复。
function credCell(a) {
  a = a || {}; // 兜底：坏输入宁可渲染成 0/—，也不要抛异常把整张表打空
  if (isUSD(a)) {
    const limit = Number(a.limit_usd || 0);
    return '<div class="n">' + esc(fmtUSD(usdRemain(a))) +
      (limit > 0 ? '<span class="tot">/' + esc(fmtUSD(limit)) + '</span>' : '') + '</div>';
  }
  // 国际版一律按美元计量：还没取到美元数时显示「—」，不退回积分分支的 0——
  // 0 会被读成「没额度 / 无限量」，这正是国际版最容易看错的地方。
  if (a.realm === 'intl') {
    return '<div class="n" style="color:var(--ink-3)">—</div>' +
      '<div class="note">待刷新（美元额度）</div>';
  }
  return '<div class="n">' + (a.credits || 0) +
    (a.credits_total ? '<span class="tot">/' + a.credits_total + '</span>' : '') + '</div>';
}

// expCell 到期列：0 = 上游没给到期信息，不猜。临近/已过期才上标签，正常不动声色。
function expCell(unix) {
  if (!unix) return '<span style="color:var(--ink-3)">—</span>';
  const d = new Date(unix * 1000);
  const days = Math.ceil((d - Date.now()) / 86400000);
  const md = (d.getMonth() + 1) + '-' + String(d.getDate()).padStart(2, '0');
  let s = '<span class="num">' + md + '</span>';
  if (days < 0) s += ' ' + tag('bad', '已过期');
  else if (days <= 3) s += ' ' + tag('warn', '剩 ' + days + ' 天');
  return s;
}

/* 用量列：与用量视图同源（近 usageHours 小时的台账汇总）。无调用记录时不显示假零——
   「0 次」会被读成「调过但失败了，这个号有问题」。 */
function usageCell(u) {
  const none = '<td class="num usage-cell" title="近 ' + usageHours + ' 小时没有调用记录">' +
    '<span style="color:var(--ink-3)">—</span></td>';
  if (!u || !u.requests) return none;
  // token 一律走 fmtTok 换算单位（5.3m/84.3M）：裸千分位数字在窄列里读不出量级。
  const tok = u.total_tokens ? fmtTok(u.total_tokens) : '—';
  const title = '近 ' + usageHours + ' 小时：' + fmtNum(u.requests) + ' 次调用' +
    (u.errors ? '（失败 ' + fmtNum(u.errors) + '）' : '') +
    ' / ' + tok + ' tok / 平均延迟 ' + fmtMs(u.avg_latency_ms) +
    ' / ' + fmtRate(u.avg_tokens_per_second);
  const t = esc(title);
  return '<td class="num usage-cell" title="' + t + '">' +
    '<span class="usage-line" aria-label="' + t + '">' +
    '<span class="usage-item usage-count"><b>' + fmtNum(u.requests) + '</b><em>次</em></span>' +
    '<span class="usage-item usage-total"><b>' + tok + '</b><em>tok</em></span>' +
    '<span class="usage-item usage-latency"><b>' + fmtMs(u.avg_latency_ms) + '</b></span>' +
    '<span class="usage-item usage-rate"><b>' + fmtRate(u.avg_tokens_per_second) + '</b></span>' +
    '</span></td>';
}

/* 相对时间（「最近成功」列）。Go 的零值时间会序列化成 0001-01-01，按"没记录"处理。 */
function ago(t) {
  if (!t) return '—';
  const d = new Date(t);
  if (isNaN(d) || d.getFullYear() < 2000) return '—';
  const s = Math.floor((Date.now() - d) / 1000);
  if (s < 60) return '刚刚';
  const m = Math.floor(s / 60);
  if (m < 60) return m + ' 分钟前';
  const h = Math.floor(m / 60);
  return h < 24 ? h + ' 小时前' : Math.floor(h / 24) + ' 天前';
}

// uid → 今日是否已签。只在用户点「签到状态」后填充（按需拉取，不吃额度）；未拉取时行上无标记。
let checkinState = {};

function renderAccounts(list) {
  accAll = list || [];
  // 选择集跟着真实账号收缩：号被移除后不留幽灵 uid（否则批量操作会带一堆 404 回来）。
  const live = new Set(accAll.map(a => String(a.uid)));
  for (const u of Array.from(accSel)) if (!live.has(u)) accSel.delete(u);
  const pg = accPageRows();
  const tb = $('accBody');
  if (!accAll.length) {
    setHTML(tb, '<tr><td colspan="13"><div class="empty"><div class="big">账号池是空的</div>点右上角「+」粘贴 Token 加号，或在同一个弹窗里切到「导入凭证」批量导入</div></td></tr>');
    renderPager();
    renderSelBar();
    return;
  }
  if (!pg.page.length) {
    setHTML(tb, '<tr><td colspan="13"><div class="empty"><div class="big">没有匹配的账号</div>换个关键词试试</div></td></tr>');
    renderPager();
    renderSelBar();
    return;
  }
  setHTML(tb, pg.page.map(a => {
    const cls = a.disabled ? 'off' : (a.cooling ? 'cool' : '');
    const st = [];
    if (a.disabled) st.push(tag('bad', '已禁用'));
    else if (a.paused) st.push(tag('warn', '暂停选号', '不上对话流量；签到/保活照常'));
    else if (a.cooling) st.push(tag('warn', '冷却中', a.reason));
    else st.push(tag('ok', '可用'));
    if (a.paused && !a.disabled) st.push(tag('mute', '签到照常'));
    // 签到域冷却与网关冷却分开显示：签到接口拥塞不影响对话选号，反之亦然。
    if (!a.disabled && a.checkin_cooling) {
      st.push(tag('warn', '签到冷却', a.checkin_reason || '签到失败，已暂停自动签到'));
    }
    // 今日签到状态：只读查询过一次才显示（按需拉取，不点就没标记，也没额外上游请求）。
    const cs = checkinState[String(a.uid)];
    if (!a.disabled && cs === true) st.push(tag('mute', '今日已签'));
    else if (!a.disabled && cs === false) st.push(tag('warn', '今日未签'));
    // 国际版**没有签到**（EpCheckin* 在国际域全 404）：签到按钮置灰 + 提示。
    // 「刷新」不再置灰：积分/套餐在国际版走 v1 路径（EpEntUsageIntl），能取到到期时间；
    // 免费号返回的 0 积分是真实状态，不是接口不可用。
    const intlOff = a.realm === 'intl' ? ' disabled title="国际版无签到"' : '';
    const acts = ['<button class="xs" data-a="checkin" data-u="' + esc(a.uid) + '"' + intlOff + '>签到</button>',
      '<button class="xs" data-a="balance" data-u="' + esc(a.uid) + '">刷新</button>',
      // 单号刷票：只动这个号，省掉整池保活。
      '<button class="xs" data-a="refresh" data-u="' + esc(a.uid) +
        '" title="只给这个号换一张新 token（不动其它账号）">刷 token</button>',
      // 凭证预览：只回 token 前缀与长度，用来确认「盘上这份是谁、什么时候过期」。
      '<button class="xs" data-a="cred" data-u="' + esc(a.uid) +
        '" title="看盘上这份凭证（脱敏）">凭证</button>',
      // 换指纹 = 手动解 9074（设备维度风控）。设备号直接挂 tooltip：排障时要看得见当前值。
      '<button class="xs" data-a="rotate-device" data-u="' + esc(a.uid) +
        '" title="换一套签到/积分用的设备指纹；当前 ' + esc(a.device_id || '—') +
        (a.device_seed ? '（已换过 ' + a.device_seed + ' 次）' : '') + '">换指纹</button>'];
    if (a.cooling) acts.push('<button class="xs" data-a="clear-cooldown" data-u="' + esc(a.uid) + '">解除冷却</button>');
    if (a.disabled) acts.push('<button class="xs" data-a="enable" data-u="' + esc(a.uid) + '">启用</button>');
    if (!a.disabled) acts.push('<button class="xs danger" data-a="disable" data-u="' + esc(a.uid) + '">禁用</button>');
    if (!a.paused) acts.push('<button class="xs" data-a="pause" data-u="' + esc(a.uid) + '" title="不上对话流量；签到/保活/领权益照常">暂停选号</button>');
    if (a.paused) acts.push('<button class="xs" data-a="unpause" data-u="' + esc(a.uid) + '">恢复选号</button>');
    acts.push('<button class="xs danger" data-a="remove" data-u="' + esc(a.uid) + '">移除</button>');
    const sel = accSel.has(String(a.uid));
    return '<tr class="' + cls + '">' +
      '<td class="c-sel"><input type="checkbox" class="accag" data-u="' + esc(a.uid) + '"' +
        (sel ? ' checked' : '') + ' aria-label="选择账号"></td>' +
      '<td class="mark" aria-hidden="true"><i></i></td>' +
      '<td class="who"><div class="nm">' + (a.realm === 'intl' ? '<span class="tag mute">国际</span> ' : '') + esc(a.nickname || a.uid) + '</div><div class="id">' + esc(a.uid) + '</div></td>' +
      '<td>' + st.join(' ') + '</td>' +
      '<td class="cred" title="' + esc(credTitle(a)) + '">' + credCell(a) + '</td>' +
      '<td>' + expCell(a.expire) + '</td>' +
      '<td>' + expCell(a.token_expires_at) + '</td>' +
      '<td class="num">' + (a.err_count || 0) + '</td>' +
      '<td class="num" title="累计成功 / 失败（自记录起）">' + (a.success_count || 0) +
        ' <span style="color:var(--ink-3)">/</span> <span style="color:var(--bad)">' + (a.err_total || 0) + '</span></td>' +
      '<td class="num">' + (a.in_flight || 0) + '</td>' +
      usageCell(a.usage) +
      '<td class="num" style="color:var(--ink-3)">' + ago(a.last_success) + '</td>' +
      '<td class="c-acts"><div class="acts">' + acts.join('') + '</div></td></tr>';
  }).join(''));
  renderPager();
  renderSelBar();
}

// renderExpiry 积分到期提醒：按「最近到期日」给每号一行，回答「哪天会作废多少、
// 想用完得日均消耗多少」。数据只用 overview 已经带回来的 credits / expire，
// 不额外打上游——这一步是纯本地汇总。
// 美元计费账号（International，credits 恒 0）不入表：两个单位不可换算。
// 默认只露最近到期的 3 个号，其余收成一行可展开（同 WorkBuddy 面板）——号多了
// 这张表会把整屏撑满，而真正要看的就是排在最前的那几个。
const EXP_HEAD = 3;
let expOpen = false; // 「其余 N 个账号」是否展开；轮询每轮重建 tbody，靠它恢复
function renderExpiry(list) {
  const rows = [];
  for (const a of (list || [])) {
    if (isUSD(a)) continue;
    const remain = Number(a.credits || 0);
    const exp = Number(a.expire || 0);
    if (!exp || remain <= 0) continue;
    // 该日到期额：expire 那天真正作废的积分。多包账号总余额往往远大于它
    // （实测某号 4334 分里只有 126 分当天到期），拿总余额当「该日到期」会
    // 把人误导成「今天必须烧完 4334 分」。0/缺失时回退总余额（老数据）。
    const due = Number(a.expire_credits || 0) > 0 ? Number(a.expire_credits) : remain;
    // 四舍五入到「天」：向上取整会把 5 小时后到期的说成明天（和日期列矛盾），
    // 纯向下又会把「整 3 天」说成 2 天；按最近的整天报最接近用户直觉。
    const days = Math.max(0, Math.round((exp * 1000 - Date.now()) / 86400000));
    rows.push({ name: a.nickname || a.uid, uid: a.uid, remain, due, exp, days });
  }
  rows.sort((x, y) => x.exp - y.exp);
  const tb = $('expBody');
  if (!tb) return;
  const rowHtml = (r, hidden) => '<tr' + (hidden ? ' data-exp-row="rest" hidden' : '') +
    '><td class="who"><div class="nm">' + esc(r.name) + '</div><div class="id">' + esc(r.uid) + '</div></td>' +
    '<td>' + new Date(r.exp * 1000).toLocaleDateString('zh-CN') + '</td>' +
    '<td class="num">' + (r.days === 0 ? '今天' : r.days === 1 ? '明天' : r.days + ' 天') + '</td>' +
    '<td class="num" title="该日到期 ' + fmtNum(r.due) + ' 分；账号总余额 ' + fmtNum(r.remain) + ' 分">' + fmtNum(r.due) + '</td>' +
    '<td class="num">' + fmtNum(Math.ceil(r.due / Math.max(1, r.days))) + '</td></tr>';
  const rest = rows.slice(EXP_HEAD);
  setHTML(tb, !rows.length
    ? '<tr><td colspan="5"><div class="empty">暂无到期信息（上游没给 expire，或余额已为 0）</div></td></tr>'
    : rows.slice(0, EXP_HEAD).map(r => rowHtml(r, false)).join('') +
      (rest.length
        ? '<tr class="pk-group-summary"><td colspan="5"><button type="button" class="pk-group-toggle"' +
          ' data-exp-rest="' + rest.length + '" aria-expanded="' + (expOpen ? 'true' : 'false') + '"></button></td></tr>' +
          rest.map(r => rowHtml(r, !expOpen)).join('')
        : ''));
  applyExpToggle();
  if ($('expNote')) {
    const total = rows.reduce((s, r) => s + r.due, 0);
    setText($('expNote'), rows.length ? rows.length + ' 个账号 · 该日到期合计 ' + fmtNum(total) : '—');
  }
}

// applyExpToggle 按 expOpen 把收纳行落到展开/收起，并改写按钮文案。
// 渲染重建 innerHTML 后必须调一次，否则轮询会把用户的展开收回。
function applyExpToggle() {
  const body = $('expBody');
  if (!body) return;
  const btn = body.querySelector('button[data-exp-rest]');
  if (!btn) return;
  const n = btn.dataset.expRest;
  body.querySelectorAll('tr[data-exp-row="rest"]').forEach(row => { row.hidden = !expOpen; });
  btn.setAttribute('aria-expanded', String(expOpen));
  btn.textContent = (expOpen ? '收起其余 ' : '其余 ') + n + ' 个账号' + (expOpen ? '' : '，展开');
}

async function loadOverview(quiet) {
  if (quiet && busy.overview) return; // 上一轮没回来就跳过这一轮（手动刷新不受限）
  busy.overview++;
  try {
    const d = await api('overview');
    const list = d.accounts || [];
    if (d.usage_hours) usageHours = d.usage_hours;
    $('sTotal').textContent = d.total;
    $('sHealthy').textContent = d.healthy;
    $('sCooling').textContent = d.cooling;
    $('sDisabled').textContent = d.disabled;
    const cSum = list.reduce((s, a) => s + (isUSD(a) ? 0 : (a.credits || 0)), 0);
    const cTot = list.reduce((s, a) => s + (isUSD(a) ? 0 : (a.credits_total || 0)), 0);
    $('sCredits').textContent = cSum + (cTot ? '/' + cTot : '');
    // 国际版额度是美元，单独一张卡，不并进「积分合计」——两个口径不可换算，
    // 相加只会得到一个既不是积分也不是美元的假数。没有美元账号就整卡隐藏。
    const usdAccounts = list.filter(isUSD);
    const usdLimit = usdAccounts.reduce((s, a) => s + Number(a.limit_usd || 0), 0);
    const usdUsed = usdAccounts.reduce((s, a) => s + Number(a.used_usd || 0), 0);
    const usdBox = $('sCreditsUsdBox');
    if (usdBox) {
      usdBox.hidden = usdAccounts.length === 0;
      if (usdAccounts.length) {
        $('sCreditsUsd').textContent = fmtUSD(Math.max(0, usdLimit - usdUsed)) + '/' + fmtUSD(usdLimit);
        usdBox.title = usdAccounts.length + ' 个国际账号（按量计费，美元）· 已用 ' + fmtUSD(usdUsed);
      }
    }
    $('sCheckin').textContent = list.filter(a => a.checkin_cooling && !a.disabled).length;
    // 排程现状：只报下一次（时点是本地小时）。「已关」与「未排」都显示 —。
    const sch = d.schedule || {};
    $('sSchedule').textContent = sch.checkin_next
      ? new Date(sch.checkin_next).toTimeString().slice(0, 5) : (sch.checkin_enabled === false ? '已关' : '—');
    $('sSchedule').parentElement.title = '签到 ' + (sch.checkin_enabled ? (sch.checkin_hours || []).join('/') + ' 时' : '已关') +
      ' · 保活 ' + (sch.keepalive_enabled ? (sch.keepalive_hours || []).join('/') + ' 时' : '已关') +
      (sch.balance_interval_sec ? ' · 余额每 ' + Math.round(sch.balance_interval_sec / 60) + ' 分' : '');
    $('navSub').textContent = 'v' + d.version;
    $('navVer').textContent = 'v' + d.version;
    $('navState').textContent = d.healthy > 0 ? '服务正常' : (d.total ? '无可用账号' : '待添加账号');
    $('navPulse').className = 'pulse' + (d.healthy > 0 ? '' : (d.total ? ' warn' : ' bad'));
    // 空密钥 + 绑全接口 = 面板对全网开放（不是「本机免鉴权」），这里必须分开说。
    $('accNote').textContent = d.auth_required
      ? '已启用密钥鉴权'
      : (d.auth_scope === 'open' ? '⚠ 免密钥访问（已绑全接口）' : '本机免鉴权');
    // 上游基址现状（overview 的 agent_host*）：上游换域名时这里是第一现场，不必翻 [domains] 日志行。
    $('agHostNote').textContent = d.agent_host_cn
      ? '基址 ' + d.agent_host_cn + ' / ' + (d.agent_host_intl || '—') +
        '（' + (d.agent_host_source || '?') + (d.agent_host_discovered_at ? ' ' + d.agent_host_discovered_at : '') + '）'
      : '';
    const up = Math.floor(d.uptime_sec || 0);
    $('subMeta').textContent = '运行 ' + (up >= 86400 ? Math.floor(up / 86400) + ' 天 ' : '') +
      Math.floor(up % 86400 / 3600) + ' 时 ' + Math.floor(up % 3600 / 60) + ' 分';
    renderExpiry(list);
    renderAccounts(list);
  } catch (e) { if (!quiet) toast(e.message, 'err'); } finally { busy.overview--; }
}

/* ── 模型 ─────────────────────────────────────────────────────────── */
/* 思考列：上游这条接口**没有** low/medium/high 档位列表（2026-09 实测 15 个官方模型：
   kimi 三兄弟给 model_extra_config.Thinking.Type=enabled，Doubao 三条给 reasoning_effort_config={"support_thinking":false}，
   其余 12 条两个字段都没有；顶层再无其它 effort/thinking 键）。
   所以不编档位：有什么说什么，原值塞进 title，什么都没有就明说「上游未给」。 */
function thinkCell(m) {
  const raw = [];
  if (m.thinking) raw.push('thinking=' + m.thinking);
  if (m.reasoning_effort_config) raw.push(m.reasoning_effort_config);
  if (!raw.length) {
    return '<span class="tag mute" title="上游没给思考字段，也没有 low/medium/high 档位列表">上游未给</span>';
  }
  const sw = m.reasoning_effort_config ? switchLabel(m.reasoning_effort_config) : '';
  // 长文案（support_thinking 那句每行都一样）只进 title：一列 92 行重复同一句话是纯噪音。
  const tip = '上游原值：' + raw.join(' · ') + (sw ? ' · ' + sw : '');
  // 档位（medium/HIGH/low）与开关（enabled/disabled）是两回事：照原值显示，不互相换算。
  const t = String(m.thinking || '');
  const label = t === 'enabled' ? '思考：开' : t === 'disabled' ? '思考：关' : t;
  // 只有开关没有档位（26 条 thinking 缺省 + support_thinking=false）：上游明确说不能思考，
  // 就照实标一句；形状不认识时留破折号，不猜。
  if (!label) {
    if (sw.indexOf('不支持') === 0) return '<span class="tag mute" title="' + esc(tip) + '">不支持思考</span>';
    return '<span style="color:var(--ink-3)" title="' + esc(tip) + '">—</span>';
  }
  return '<span class="tag ' + (t === 'disabled' ? 'mute' : 'ok') +
    '" title="' + esc(tip) + '">' + esc(label) + '</span>';
}
/* support_thinking:true/false → 支持/不支持；形状不认识就原样显示，不猜。
   上游哪天在这段 JSON 里加了档位列表之类的其它键，就把它原样补在后面，别被这个标签吞掉。 */
function switchLabel(cfg) {
  const m = /"support_thinking"\s*:\s*(true|false)/.exec(cfg);
  if (!m) return cfg;
  const label = (m[1] === 'true' ? '支持' : '不支持') + '（support_thinking=' + m[1] + '）';
  const rest = cfg.replace(/"support_thinking"\s*:\s*(?:true|false)\s*,?/, '').replace(/^\{\s*|\s*\}$/g, '').trim();
  return rest ? label + ' ' + cfg : label;
}

/* ── 模型列表：按通道分列（一个通道一列）──────────────────────────────────
   上游按 function 分组（solo_work_lite=Work / solo_coder=Coder），这里直接把分组
   变成列。筛选/排序仍全部在前端完成：模型目录一次拉全，改条件零延迟，也不会因为
   调一次筛选就打一次上游——/panel/api/models 是直连上游的实时查询，很贵。
   条件之间是 AND；每个条件为空即不参与判定。 */
let mdAll = [];
let mdFilter = { q: '', realm: '', fn: '', sort: 'default' };
// 通道（function）展示名：solo_work_lite = Work、solo_coder = Coder。
const FN_LABEL = { solo_work_lite: 'Work', solo_coder: 'Coder' };
function fnLabel(fn) { return FN_LABEL[fn] || fn || '—'; }
// MD_COLS 列的顺序与标题。上游只给这两个 function 值，别的（含空）一律进「未归类」列：
// 不按未知值动态造列，否则上游多返回一个枚举值就会多出一列空列。
const MD_COLS = [
  { key: 'solo_work_lite', title: 'Work' },
  { key: 'solo_coder', title: 'Coder' },
];
/* 模型开关与别名映射：这两项是**网关入口**的判据（关掉的模型 /v1/models 不列、调用直接
   400；映射让客户端拿任意名字也能打到指定模型），所以本地存的是一份待提交的真值——
   mdSet.disabled（裸名，小写）与 mdSet.aliases（客户端名 → 真实模型）。
   ready=false 表示后端没提供这套接口（老版本/未接线），此时不显示开关与表单。 */
let mdSet = { ready: false, disabled: [], aliases: {} };
// mdKey 模型条目 → 开关/别名用的公开名：去掉域前缀（cn:/intl:）、**保留 -max 后缀**，转小写。
// 与 Go 侧 modelKey 同口径：cn:glm-5.2 与 cn:glm-5.2-max 是两条独立条目，各有各的开关。
function mdKey(id) {
  return String(id || '').trim().replace(/^(cn|intl):/, '').toLowerCase();
}
// mdSearchText 参与关键字搜索的字段（ID / 展示名 / 能力）。
function mdSearchText(m) {
  return [m.id, m.name, m.capability, mdCaps(m).map(c => c[1]).join(' ')].filter(Boolean).join(' ').toLowerCase();
}
// mdMatch 单个模型是否满足全部筛选条件。
function mdMatch(m, f) {
  f = f || mdFilter;
  if (f.q) {
    const text = mdSearchText(m);
    // 空格分词后逐个匹配：多关键词是 AND，便于「cn work」这类组合查询。
    for (const kw of f.q.toLowerCase().split(/\s+/).filter(Boolean)) {
      if (!text.includes(kw)) return false;
    }
  }
  if (f.realm && !String(m.id || '').startsWith(f.realm + ':')) return false;
  if (f.fn && m.function !== f.fn) return false;
  return true;
}
// mdSortList 按当前排序条件返回新数组（不改动入参，保持上游原始顺序可回溯）。
function mdSortList(list, f) {
  f = f || mdFilter;
  const out = list.slice();
  const num = v => { const n = Number(v || 0); return Number.isFinite(n) ? n : 0; };
  if (f.sort === 'context') out.sort((a, b) => num(b.context_length) - num(a.context_length));
  else if (f.sort === 'output') out.sort((a, b) => num(b.max_output_tokens) - num(a.max_output_tokens));
  else if (f.sort === 'name') out.sort((a, b) => String(a.id || '').localeCompare(String(b.id || '')));
  return out;
}
// mdCaps 能力胶囊（挂在模型名下那排）：渲染与搜索共用一份定义，
// 否则搜「视觉」搜不到——那一列已经不显示上游枚举了。
function mdCaps(m) {
  const out = [];
  // 限免排最前：「现在白用」比推理/视觉更值得先看到。判据是上游基准倍率为 0
  // （Go 侧已把 rate==0 转成 free，nil = 上游没给，不算限免）。
  if (m.free) out.push(['free', '限免', '上游基准倍率 0.00×：现在调用不扣积分（促销结束后上游会恢复原倍率）']);
  if (m.capability === 'reasoning_model') out.push(['ok', '推理']);
  if (m.supports_image) out.push(['warn', '视觉']);
  if (m.max) out.push(['mute', 'Max 上下文']);
  if (m.paid_only) out.push(['warn', '需订阅', '上游 identity_list 里没有 Free 身份：免费号调它必回 1005「plan 权益不足」']);
  if (m.legacy) out.push(['warn', '上代', m.legacy_reason || '客户端已隐藏，本仓仍放行']);
  return out;
}
// mdRowHtml 单个模型卡片（纯渲染，便于独立测试）。
// 列已经代表通道，卡片里就不再重复「通道」标签；能力/状态做成胶囊挂在模型名下：
// 一列上游枚举（reasoning_model）每行都长一样，拆成能扫的胶囊才有信息量。
function mdRowHtml(m) {
  const tip = m.name ? ' title="' + esc(m.name) + '"' : '';
  const caps = mdCaps(m);
  // 胶囊并进 meta 行：卡片本身已经三行，再单起一行胶囊只是把列表拉长，
  // 一列 40 个模型时光「一行一条」就多滚一屏。
  const capHtml = caps.length ? caps.map(c => tag(c[0], c[1], c[2])).join(' ') : '';
  // 倍率：上游基准积分倍率（客户端选择器同源）。没有就是上游没给，显示 — 而不是编一个数。
  // 0 是「限免」的合法值，不能用真值判断（否则限免行会掉成 —，唯一的信息正好被抹掉）。
  const rate = m.credit_rate != null
    ? '<span class="md-rate">' + m.credit_rate.toFixed(2) + '×</span>'
    : '<span class="md-rate mute">—</span>';
  const ctx = m.context_length ? Math.round(m.context_length / 1000) + 'K' : '—';
  const outp = m.max_output_tokens ? Math.round(m.max_output_tokens / 1000) + 'K' : '—';
  const ctxTip = m.context_length_max
    ? ' title="声明口径 max ' + fmtNum(m.context_length_max) + '（这里显示的是 __dev 实际请求口径）"' : '';
  // data-copy 而不是把 id 塞进 onclick：事件用委托接（见 wiring），卡片重渲染一百次
  // 也不用重新绑定；顺带躲开拼接字符串时对 id 里引号的转义问题。
  // 开关放在卡片头上（钩子 + 状态一处），关掉的卡片整块压暗：一列四十张卡片，
  // 光靠一个「已关闭」小字不够，扫一眼要能看出哪些不提供。
  return '<div class="md-item' + (m.disabled ? ' off' : '') + '" data-copy="' + esc(m.id) + '"' + tip + '>' +
    '<div class="md-item-head"><span class="md-item-id">' + esc(m.id) + '</span>' +
      '<span class="md-copy">点击复制</span>' + rate + mdSwitchHtml(m) + '</div>' +
    (m.name ? '<div class="md-item-name">' + esc(m.name) + '</div>' : '') +
    '<div class="md-item-meta">' + thinkCell(m) +
      '<span class="md-sep">·</span><span' + ctxTip + '>上下文 ' + ctx + '</span>' +
      '<span class="md-sep">·</span><span>输出 ' + outp + '</span>' +
      (capHtml ? '<span class="md-sep">·</span>' + capHtml : '') + '</div>' +
    mdMapInputHtml(m) +
  '</div>';
}
// mdMapInputHtml 卡片里的别名输入框（纯渲染）。
// 映射直接挂在「要映射到的那个模型」上：用户的心智是「让 gpt-4o 用这个模型」，
// 不是「去维护一张 k→v 表」。所以一行映射表换成了每个模型卡片自己的输入框，
// 填完回车/失焦即保存，不用再去别处找表单。
// 每条模型（含 -max 档）各挂各的：gpt-4o → glm-5.2 与 gpt-4o → glm-5.2-max 是两个目标，
// 归到裸名会把大窗口档的映射写到普通档上去。
function mdMapInputHtml(m) {
  if (!m) return '';
  const key = mdKey(m.id);
  if (!key) return '';
  const names = mdAliasNamesFor(key);
  return '<div class="md-item-map"><span class="md-map-lbl">别名</span>' +
    '<input class="md-map-in' + (names.length ? ' has' : '') + '" data-md-map="' + esc(key) +
    '" value="' + esc(names.join(', ')) + '" placeholder="客户端可用的名字，逗号分隔" ' +
    'autocomplete="off" spellcheck="false"></div>';
}
// mdGroupByFunction 按通道把模型分到各列。**不做跨通道去重**：同一模型两条线都可用时
// 两列各出现一次，这正是「这条线现在有哪些模型」要回答的事；去重会让 Coder 线上那份消失。
function mdGroupByFunction(list) {
  const cols = MD_COLS.map(c => ({ key: c.key, title: c.title, items: [] }));
  const rest = { key: '', title: '未归类', items: [] };
  for (const m of list) {
    const hit = cols.find(c => c.key === m.function);
    (hit || rest).items.push(m);
  }
  if (rest.items.length) cols.push(rest);
  return cols;
}
// mdColumnHtml 一列：列头（标题 + 上游 function 原值 + 计数）+ 卡片列表。
// 「未归类」列不显示 function 原值（它是空的），否则列头会挂一个空的小灰字。
function mdColumnHtml(col) {
  const body = col.items.length
    ? col.items.map(m => mdRowHtml(m)).join('')
    : '<div class="empty">该通道下没有模型</div>';
  return '<section class="md-col">' +
    '<header class="md-col-head"><span class="md-col-title">' + esc(col.title) + '</span>' +
      (col.key ? '<span class="md-col-hint">' + esc(col.key) + '</span>' : '') +
      '<span class="grow"></span>' +
      '<span class="md-col-count">' + col.items.length + '</span></header>' +
    '<div class="md-col-body">' + body + '</div></section>';
}
// mdSwitchHtml 开关本体（纯渲染，便于独立测试）。
// 做成带滑块的真开关而不是一枚「可用/已关闭」小胶囊：胶囊只读出状态，看不出能点；
// 这个开关的默认状态是「开」，形状本身就在说「这里可以关掉」。
// 每条模型一个真开关，-max 档也是：网关按公开名（保留 -max）判定，大窗口档与普通档
// 是两个独立条目，关掉一个不影响另一个。
function mdSwitchHtml(m) {
  const key = mdKey(m && m.id);
  if (!key) return '';
  const off = !!m.disabled;
  const tier = /-max$/.test(key) ? '（大窗口档，与普通档各自独立）' : '';
  return '<button type="button" class="md-tgl ' + (off ? 'off' : 'on') + '" role="switch" ' +
    'aria-checked="' + (off ? 'false' : 'true') + '" data-md-toggle="' + esc(key) + '" title="' +
    (off ? '已关闭：/v1/models 不再列出，调用直接报错。点一下恢复'
      : '可用：点一下关闭（API 调用被拒，/v1/models 也不再列出）') + tier + '">' +
    '<span class="md-tgl-knob"></span><span class="md-tgl-txt">' +
    (off ? '已关闭' : '可用') + '</span></button>';
}
// mdApplyDisabled 把公开名列表摊到 mdAll 上（渲染读的是 m.disabled），并记下待提交的列表。
function mdApplyDisabled(list) {
  mdSet.disabled = (list || []).slice();
  for (const m of mdAll) m.disabled = mdSet.disabled.indexOf(mdKey(m.id)) >= 0;
}
// mdSetLoad 收服务端回的真值。改完保存再读回来显示的才是**真正生效**的那份：
// 服务端会归一化（键小写、丢空项、丢自映射），前端拿返回值刷一遍就不会两边对不上。
function mdSetLoad(s) {
  mdSet.ready = true;
  mdSet.aliases = Object.assign({}, (s && s.aliases) || {});
  mdApplyDisabled((s && s.disabled) || []);
}
// toggleModel 点开关：先改本地状态（界面立刻响应），再整份提交；失败整体回滚并说明没生效。
// 只改那几张卡片的节点（mdPatchModel），**不要** renderModels：整列重建会把每列的
// 滚动位置清零，用户在列表中部点一下开关就被弹回列表顶部。
async function toggleModel(key, off) {
  if (!key) return;
  const before = mdSet.disabled.slice();
  const next = before.filter(n => n !== key);
  if (off) next.push(key);
  mdApplyDisabled(next);
  mdPatchModel(key);
  try {
    const d = await api('models/settings', {
      method: 'POST',
      body: JSON.stringify({ disabled: next, aliases: mdSet.aliases }),
    });
    mdSetLoad(d.settings);
    mdPatchModel(key);
    toast(off ? '已关闭 ' + key : '已开启 ' + key, 'ok');
  } catch (e) {
    mdApplyDisabled(before); // 没落盘就不能让界面显示成已生效
    mdPatchModel(key);
    toast(e.message, 'err');
  }
}
// mdAliasRows 别名表 → [{from,to}]（按客户端名排序，位置稳定）。渲染与统计共用一份口径。
function mdAliasRows(aliases) {
  const a = aliases || {};
  return Object.keys(a).sort().map(k => ({ from: k, to: String(a[k] == null ? '' : a[k]) }));
}
// mdAliasNamesFor 指向某个模型的客户端名（就是卡片输入框里显示的初值）。
// 比较用小写：服务端存键时统一小写、值保持原样，所以这里对值也比小写。
function mdAliasNamesFor(key) {
  const b = String(key || '').toLowerCase();
  return mdAliasRows(mdSet.aliases)
    .filter(r => String(r.to).trim().toLowerCase() === b)
    .map(r => r.from);
}
// mdAliasFromText 卡片输入框文本 → 新的整张别名表：先摘掉指向本模型的旧键，再把这次
// 填的名字挂上去。逗号/顿号/分号/空格/换行都算分隔符（从别处粘一串过来最常见）。
// 自映射（gpt-4o 指回 gpt-4o 自己）在这里就丢掉——服务端也会丢，先丢是为了保存后
// 回读时界面不会「凭空少一条」让人以为没存上。
function mdAliasFromText(aliases, key, txt) {
  const b = String(key || '').toLowerCase();
  const out = {};
  for (const r of mdAliasRows(aliases)) {
    if (String(r.to).trim().toLowerCase() === b) continue;
    out[r.from] = r.to;
  }
  for (const part of String(txt || '').split(/[\s,;，；、]+/)) {
    const k = part.trim().toLowerCase();
    if (!k || k === b) continue;
    out[k] = key;
  }
  return out;
}
// setModelAliases 保存卡片上的映射。整份提交：服务端是整份替换，只传改动的键会把开关和
// 其他模型的映射一起清掉。成功后一律用回读值重画——服务端会小写键、丢空项，
// 界面必须跟真正生效的那份一致。
async function setModelAliases(key, txt) {
  if (!key) return;
  const before = mdSet.aliases;
  try {
    const d = await api('models/settings', {
      method: 'POST',
      body: JSON.stringify({ disabled: mdSet.disabled, aliases: mdAliasFromText(before, key, txt) }),
    });
    mdSetLoad(d.settings);
    // 就地回写这一张卡的输入框：整列重建会把滚动位置和焦点一起丢掉。
    mdPatchModel(key, mdAliasNamesFor(key));
    const names = mdAliasNamesFor(key);
    toast(names.length ? key + ' 的别名：' + names.join(', ') : key + ' 的别名已清空', 'ok');
  } catch (e) {
    mdSet.aliases = before; // 没落盘就不能让界面显示成已保存
    mdPatchModel(key, mdAliasNamesFor(key));
    toast(e.message, 'err');
  }
}
/* 下面几个是「就地改卡片」的零件：点一次开关就把整列重建，会把用户弹回列表顶部
   （每列 .md-col-body 都是独立滚动容器，innerHTML 一换 scrollTop 就归零），
   输入焦点和正在编辑的输入框也会跟着丢。所以开关和别名保存只改需要变的节点。 */
function mdSetToggleDom(btn, off) {
  btn.classList.toggle('on', !off);
  btn.classList.toggle('off', off);
  btn.setAttribute('aria-checked', off ? 'false' : 'true');
  btn.title = off
    ? '已关闭：/v1/models 不再列出，调用直接报错。点一下恢复'
    : '可用：点一下关闭（API 调用被拒，/v1/models 也不再列出）';
  const txt = btn.querySelector('.md-tgl-txt');
  if (txt) txt.textContent = off ? '已关闭' : '可用';
}
// mdPatchModel 把一个公开名的影响面就地画到 DOM 上。key 带着 -max，所以只命中那一条：
// 关掉大窗口档不会把普通档的卡片一起压暗（它们是两个独立开关）。
// 注意同一个模型可能在两条通道各有一张卡（不做跨通道去重），所以还是遍历匹配。
// aliasNames 传数组时顺带重写那张卡的别名输入框：保存后用服务端回读值覆盖用户输入，
// 键小写、丢自映射这些归一化当场可见。
function mdPatchModel(key, aliasNames) {
  const box = $('mdCols');
  const b = String(key || '').toLowerCase();
  if (!box || !b) return;
  for (const card of box.querySelectorAll('.md-item')) {
    const id = card.getAttribute('data-copy') || '';
    if (String(mdKey(id)).toLowerCase() !== b) continue;
    const m = mdAll.find(x => x.id === id);
    if (!m) continue;
    card.classList.toggle('off', !!m.disabled);
    const btn = card.querySelector('.md-tgl[data-md-toggle]');
    if (btn) mdSetToggleDom(btn, !!m.disabled);
    if (aliasNames) {
      const inp = card.querySelector('.md-map-in[data-md-map]');
      if (inp) {
        inp.value = aliasNames.join(', ');
        inp.defaultValue = inp.value;
        inp.classList.toggle('has', aliasNames.length > 0);
      }
    }
  }
  mdCountRefresh();
}
// mdColScrollSnap/mdColScrollApply 整列重建（换筛选、重新拉上游）前后保住滚动位置：
// 列用通道键标识，未归类列没有键就用序号兜底。
function mdColScrollSnap(box) {
  const snap = {};
  if (!box || !box.querySelectorAll) return snap;
  let i = 0;
  for (const col of box.querySelectorAll('.md-col')) {
    const hint = col.querySelector('.md-col-hint');
    const body = col.querySelector('.md-col-body');
    if (body && body.scrollTop) snap[hint ? hint.textContent : '#' + i] = body.scrollTop;
    i++;
  }
  return snap;
}
function mdColScrollApply(box, snap) {
  if (!box || !box.querySelectorAll || !snap) return;
  let i = 0;
  for (const col of box.querySelectorAll('.md-col')) {
    const hint = col.querySelector('.md-col-hint');
    const body = col.querySelector('.md-col-body');
    const y = snap[hint ? hint.textContent : '#' + i];
    if (body && y) body.scrollTop = y;
    i++;
  }
}
function renderModels() {
  const box = $('mdCols');
  const list = mdSortList(mdAll.filter(m => mdMatch(m)));
  const snap = mdColScrollSnap(box);
  if (!list.length) {
    box.innerHTML = '<div class="empty">' +
      (mdAll.length ? '没有符合当前筛选条件的模型' : '上游未返回模型') + '</div>';
  } else {
    box.innerHTML = mdGroupByFunction(list).map(col => mdColumnHtml(col)).join('');
  }
  mdColScrollApply(box, snap);
  mdCountRefresh(list);
}
// mdCountRefresh 顶部计数行（模型数/通道分布/限免/已关闭/别名）。
// 独立成函数是因为就地改卡片时不能整列重建，但计数必须跟着变。
function mdCountRefresh(list) {
  const lst = list || mdSortList(mdAll.filter(m => mdMatch(m)));
  const filtered = lst.length !== mdAll.length;
  // 通道计数按**全量**算，不跟着筛选走：它是「这条线有多少模型」的目录信息。
  const split = mdGroupByFunction(mdAll).filter(c => c.key)
    .map(c => c.title + ' ' + c.items.length).join(' · ');
  // 限免是瞬时状态（促销一结束倍率就回原值），计数行也点一下，不用逐卡找胶囊。
  const freeCount = mdAll.filter(m => m.free).length;
  // 已关闭计数按公开名去重：同一个模型可能在两条通道各有一张卡（同一个开关），
  // 但 -max 档是另一条、另一个开关，要单独算一个。
  const offSet = {};
  for (const m of mdAll) if (m.disabled) offSet[mdKey(m.id)] = 1;
  const offCount = Object.keys(offSet).length;
  const aliasCount = mdAliasRows(mdSet.aliases).length;
  $('mdCount').textContent = !mdAll.length ? ''
    : (filtered ? '命中 ' + lst.length + ' / ' + mdAll.length + ' 个模型'
      : mdAll.length + ' 个模型')
      + (split ? ' · ' + split : '')
      + (freeCount ? ' · ' + freeCount + ' 个限免' : '')
      + (offCount ? ' · ' + offCount + ' 个已关闭' : '')
      + (aliasCount ? ' · ' + aliasCount + ' 个别名' : '');
  $('mdCount').className = filtered ? 'note src-off' : 'note';
}
function resetModelFilter() {
  mdFilter = { q: '', realm: '', fn: '', sort: 'default' };
  $('mdQ').value = ''; $('mdRealm').value = ''; $('mdSort').value = 'default';
  renderModels();
}
async function loadModels() {
  const box = $('mdCols');
  box.innerHTML = '<div class="empty">正在向上游查询…</div>';
  try {
    // 开关/映射与目录并行拉：两者互不依赖，串起来等于白等一个来回。
    // settings 单独 catch：老后端没有这个接口时模型列表照常显示，只是不给开关。
    const [d, st] = await Promise.all([api('models'), api('models/settings').catch(() => null)]);
    mdAll = d.data || [];
    if (st) mdSetLoad(st);
    else { mdSet.ready = false; mdSet.disabled = []; mdSet.aliases = {}; }
    if (!mdAll.length) {
      $('mdCount').textContent = '';
      $('mdNote').textContent = '上游未返回模型';
      renderModels();
      return;
    }
    $('mdNote').textContent = '实时查询上游 · 路由层缓存 1 小时';
    renderModels();
  } catch (e) {
    mdAll = [];
    box.innerHTML = '<div class="empty">' + esc(e.message) + '</div>';
    $('mdCount').textContent = '';
    $('mdNote').textContent = '查询失败';
  }
}

/* ── 模型测速（照 Trae2api-cn 的「模型连通性测试」）─────────────────────────
   一条铁律：测的是**线上链路**。后端打的是本进程自己的 /v1/chat/completions
   （见 cmd/server/modeltest.go），不是直连上游 —— 所以这里的数字包含鉴权、地区
   前缀、模型改写、账号轮询与 SSE 聚合的真实开销，那正是用户关心的那一段。
   执行是**串行**的：并发测速会互相抢账号、抢带宽，测出来的差异不能归因到模型。 */
let spRows = [];
let spBusy = false;
// spParseModels 模型输入框 → 去重后的数组。逗号/分号/顿号/空格/换行都算分隔符：
// 从模型列表页复制过来的一串通常混着换行和逗号。
function spParseModels(txt) {
  const seen = {};
  const out = [];
  for (const part of String(txt || '').split(/[\s,;，；、]+/)) {
    const m = part.trim();
    if (!m || seen[m]) continue;
    seen[m] = 1;
    out.push(m);
  }
  return out;
}
function spModeLabel(mode) { return mode === 'tool' ? '工具调用' : '文本回复'; }
// spRowHtml 单行结果。详情列把「首字/总耗时」之外的证据都摊开：
// 拿到的正文（证明模型真的回了话）、命中的工具名，或错误原文。
// spMaxNote 把网关的 Max 回执翻成一句人话。
// 勾了 Max 不等于生效：只有上游声明了 __max 变体、网关真的改写了出站 model 才算；
// 反过来网关没留回执时写「未确认」——不能替上游猜一个结论出来。
function spMaxNote(r) {
  const m = r.max;
  if (!m) return '';
  if (m.state === 'applied') {
    return '<div class="mx ok">Max 生效' + (m.model ? ' · 出站 ' + esc(m.model) : '') + '</div>';
  }
  if (m.state === 'ignored') return '<div class="mx no">Max 未生效 · 上游没声明更大窗口，按默认档发出</div>';
  return '<div class="mx unk">Max 未确认 · 网关没留下出站证据</div>';
}
function spRowHtml(r) {
  let res;
  if (r.state === 'wait') res = tag('mute', '排队中');
  else if (r.state === 'run') res = tag('warn', '测试中');
  else res = r.ok ? tag('ok', '通过') : tag('bad', '失败');
  return '<tr><td class="who"><div class="nm">' + esc(r.model) + '</div></td>' +
    '<td>' + tag('mute', spModeLabel(r.mode)) + '</td>' +
    '<td>' + res + '</td>' +
    '<td class="num">' + (r.ttft ? r.ttft + ' ms' : '—') + '</td>' +
    '<td class="num">' + (r.elapsed ? r.elapsed + ' ms' : '—') + '</td>' +
    '<td class="det">' + spMaxNote(r) + (r.detail || '') +
      (r.reasoning ? '<div class="rsn">思考 ' + r.reasoning + '</div>' : '') + '</td></tr>';
}
function spPaint() {
  $('spBody').innerHTML = spRows.map(r => spRowHtml(r)).join('');
  const done = spRows.filter(r => r.state === 'done').length;
  const passed = spRows.filter(r => r.state === 'done' && r.ok).length;
  $('spProgress').textContent = spRows.length
    ? done + '/' + spRows.length + ' 完成' + (done ? '，通过 ' + passed : '') : '';
  $('spSummary').textContent = !spRows.length ? '未运行'
    : (done === spRows.length ? '完成：' + passed + ' / ' + spRows.length + ' 通过' : '运行中…');
}
async function runSpeedTest() {
  if (spBusy) return;
  const models = spParseModels($('spModels').value);
  if (!models.length) { toast('先填要测的模型'); $('spModels').focus(); return; }
  const modes = [];
  if ($('spModeText').checked) modes.push('text');
  if ($('spModeTool').checked) modes.push('tool');
  if (!modes.length) { toast('至少选一种测试类型'); return; }
  const timeout = Math.min(600, Math.max(10, Number($('spTimeout').value) || 120));
  const max = $('spMax').checked;
  const effort = $('spEffort').value;
  // 笛卡尔积先全部铺成「排队中」再逐条改：界面上的进度表和最终结果表是同一张。
  spRows = [];
  for (const m of models) for (const mode of modes) spRows.push({ model: m, mode: mode, state: 'wait' });
  $('spWrap').hidden = false;
  spBusy = true; $('spRun').disabled = true;
  spPaint();
  try {
    for (let i = 0; i < spRows.length; i++) {
      const r = spRows[i];
      r.state = 'run'; spPaint();
      const t0 = Date.now();
      try {
        const d = await api('models/test', {
          method: 'POST',
          body: JSON.stringify({ model: r.model, mode: r.mode, timeout: timeout, max: max, effort: effort }),
        });
        r.ok = !!d.ok;
        r.ttft = d.ttft_ms || 0;
        r.reasoning = esc(d.reasoning || '');
        // 网关的 Max 回执（没有就是没发/没拿到）：面板只转述，不自己判断。
        r.max = d.max_state ? { state: d.max_state, model: d.upstream_model || '' } : null;
        r.elapsed = d.elapsed_ms || (Date.now() - t0);
        if (!d.ok) r.detail = esc(d.error || '未知错误');
        else if (d.tool) r.detail = '工具 ' + esc(d.tool);
        else r.detail = esc(d.reply || '');
      } catch (e) {
        r.ok = false; r.elapsed = Date.now() - t0; r.detail = esc(e.message);
      }
      r.state = 'done'; spPaint();
    }
  } finally {
    spBusy = false; $('spRun').disabled = false; spPaint();
  }
  const passed = spRows.filter(r => r.ok).length;
  toast('测速完成：' + passed + '/' + spRows.length + ' 通过', passed === spRows.length ? 'ok' : 'err');
}
// spFillFromModels 把模型列表页已拉到的模型填进输入框：省掉手打十几个名字。
async function spFillFromModels() {
  // 直接落在测速页时 mdAll 还是空的：这里顺手拉一次，而不是把用户赶去另一个页签。
  // 两个视图用的是同一份数据（同一次 /models 响应），不会多打一次上游。
  if (!mdAll.length) await loadModels();
  if (!mdAll.length) { toast('上游没返回模型，先在「模型列表」页看看'); return; }
  $('spModels').value = mdAll.map(m => m.id).join('\n');
  toast('已填入 ' + mdAll.length + ' 个模型');
}

/* ── 模型选择器（测速页的可搜索下拉）─────────────────────────────────
   为什么不直接用 <datalist>：它不能搜中文展示名、不能显示倍率/通道，点选后还会把
   输入框整段替换成模型名——而这里要的是「选一个就往测试列表里加一个」，连选五个
   不用回头再打一遍字。也不引第三方组件：整个面板零依赖，为这一个控件加个库不值。 */
let spPickRows = [], spPickIdx = 0;

function spPickFilter(q) {
  const kw = String(q || '').trim().toLowerCase();
  const out = [];
  for (const m of mdAll) {
    const id = String(m.id || '');
    const nm = String(m.name || '');
    if (kw && id.toLowerCase().indexOf(kw) < 0 && nm.toLowerCase().indexOf(kw) < 0) continue;
    out.push(m);
    if (out.length >= 80) break;   // 55 个模型本来就一屏能滚完，80 只是上界
  }
  return out;
}

// spPickPaint 只重画列表，不动输入框：输入框是用户正在打字的地方。
function spPickPaint() {
  const box = $('spPickList');
  if (!spPickRows.length) {
    box.innerHTML = '<div class="pick-empty">没有匹配的模型' +
      (mdAll.length ? '' : '（列表还没加载）') + '</div>';
  } else {
    box.innerHTML = spPickRows.map((m, i) =>
      '<div class="pick-item' + (i === spPickIdx ? ' on' : '') + '" data-pick="' + esc(m.id) + '">' +
        '<span class="id">' + esc(m.id) + '</span>' +
        '<span class="meta">' + (m.credit_rate != null ? m.credit_rate.toFixed(2) + '×' : '—') + '</span>' +
      '</div>').join('');
  }
  box.hidden = false;
}

async function spPickShow() {
  if (!mdAll.length) await loadModels();   // 懒加载：与「填入列表中的模型」共用一次响应
  spPickRows = spPickFilter($('spPick').value);
  if (spPickIdx >= spPickRows.length) spPickIdx = 0;
  spPickPaint();
}

function spPickHide() { $('spPickList').hidden = true; }

function spPickAdd(id) {
  const cur = $('spModels').value.split(/[\n,]+/).map(s => s.trim()).filter(Boolean);
  if (cur.indexOf(id) >= 0) { toast(id + ' 已在测试列表里'); return; }
  cur.push(id);
  $('spModels').value = cur.join('\n');
  $('spPick').value = '';
  toast('已加入 ' + id);
  // 加完就收起：列表留在屏幕上会把下面的 textarea 和「开始测试」压住，
  // 而且清空查询后它会把 55 个模型全铺开，看着像出了错。再打字会自动重开。
  spPickHide();
}


/* ── 时间范围控件 + 请求记录（抄自 WorkBuddy 面板，逐字对齐）───────────────────
   搬的是整块：请求记录卡（指标行 + 筛选栏 + 10 列表）+ 时间范围控件。两仓的 CSS 同源
   （WB 那 344 条选择器本仓全有），所以 HTML/类名可以原样用，不需要配样式。
   数据侧本仓已就绪：/panel/api/request_logs 返回 metrics+entries，筛选参数与归档读盘
   共用 reqlog.Filter（见 internal/panel/panel.go）。 */
/* ── 时间范围控件（用量 / 请求记录共用）────────────────────────────────
   预设项：今天 / 近 24 小时 / 近 3 天 / 近 7 天 / 近 30 天 / 全部历史 / 自定义。

   为什么区间一律由前端算好再发：
     - 「今天」必须是**浏览器本地时区**的 00:00 起。服务端时区未必与浏览器一致
       （容器常挂 TZ=Asia/Shanghai，而浏览器可能在任何时区），让服务端算"今天"
       会在跨时区时切错日子。
     - 「自定义」本来就是用户挑的具体时刻，没有任何服务端推导空间。

   滚动预设（近 N 小时/天）则保留 hours 参数：服务端按整点对齐的滚动窗口与旧
   行为逐位一致，前端自己减 N 小时会多算/少算一个边界桶。 */
const TRANGE_PRESETS = [
  ['today', '今天'],
  ['24', '近 24 小时'],
  ['72', '近 3 天'],
  ['168', '近 7 天'],
  ['720', '近 30 天'],
  ['0', '全部历史'],
  ['custom', '自定义…'],
];
const TRANGE_DEFAULT = '72';
const trangeStates = new Map(); // hostId → { preset, from: Date|null, to: Date|null }

// dtLocalValue / dtLocalParse 与 <input type=datetime-local> 的取值格式互转
// （YYYY-MM-DDTHH:mm，本地时区；ES 里"带时间的日期串"按本地解析，正是我们要的）。
function dtLocalValue(d) {
  const p = n => String(n).padStart(2, '0');
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + 'T' +
    p(d.getHours()) + ':' + p(d.getMinutes());
}
function dtLocalParse(s) {
  if (!s) return null;
  const d = new Date(s);
  return isNaN(d.getTime()) ? null : d;
}

// trangeMidnight 今天 00:00（本地时区）。
function trangeMidnight() {
  const d = new Date();
  d.setHours(0, 0, 0, 0);
  return d;
}

function trangeState(id) {
  if (!trangeStates.has(id)) {
    // 「自定义」的初始值给一段有意义的默认：今天 00:00 → 现在。
    trangeStates.set(id, { preset: TRANGE_DEFAULT, from: trangeMidnight(), to: new Date() });
  }
  return trangeStates.get(id);
}

// trangeRender 画出控件骨架（幂等：重复调用会保留当前状态）。
function trangeRender(id) {
  const host = $(id);
  if (!host) return;
  const st = trangeState(id);
  const custom = st.preset === 'custom';
  host.innerHTML =
    '<select class="tr-preset" aria-label="时间范围">' +
    TRANGE_PRESETS.map(([v, label]) =>
      '<option value="' + v + '"' + (v === st.preset ? ' selected' : '') + '>' + esc(label) + '</option>').join('') +
    '</select>' +
    '<span class="tr-custom"' + (custom ? '' : ' hidden') + '>' +
    '<input type="datetime-local" class="tr-from" value="' + esc(st.from ? dtLocalValue(st.from) : '') + '" aria-label="起始时间">' +
    '<span class="tr-sep">→</span>' +
    '<input type="datetime-local" class="tr-to" value="' + esc(st.to ? dtLocalValue(st.to) : '') + '" aria-label="结束时间">' +
    '</span>';
  const preset = host.querySelector('.tr-preset');
  if (preset) preset.onchange = () => {
    st.preset = preset.value;
    // 从别的预设切到自定义时，把区间重置为"今天 00:00 → 现在"，
    // 免得用户上次留下的半年区间被无声沿用。
    if (st.preset === 'custom' && (!st.from || !st.to)) { st.from = trangeMidnight(); st.to = new Date(); }
    trangeRender(id);
    trangeEmit(id);
  };
  const fromEl = host.querySelector('.tr-from');
  const toEl = host.querySelector('.tr-to');
  const readCustom = () => {
    st.from = dtLocalParse(fromEl.value);
    st.to = dtLocalParse(toEl.value);
    // 起止颠倒就地标红（不静默纠正：用户可能正输到一半）。
    const bad = st.from && st.to && st.from > st.to;
    fromEl.classList.toggle('tr-bad', !!bad);
    toEl.classList.toggle('tr-bad', !!bad);
    if (bad) return;
    trangeEmit(id);
  };
  if (fromEl) fromEl.onchange = readCustom;
  if (toEl) toEl.onchange = readCustom;
}

const trangeHandlers = new Map();
// trangeBind 渲染控件并登记变化回调。**不**在绑定时触发回调：各视图的首次加载
// 由 go() 统一驱动，这里再触发一次会让打开页面时打两遍接口。
function trangeBind(id, onChange, preset) {
  trangeHandlers.set(id, onChange);
  if (preset) trangeState(id).preset = preset;
  trangeRender(id);
}
function trangeEmit(id) {
  const fn = trangeHandlers.get(id);
  if (fn) fn();
}

// trangeQuery 把当前选择翻译成查询参数：一律发 from/to（归档是线性日志，前端算区间更直观）。
// 「全部历史」不发任何参数。
// （原来还带一个 rolling 参数走 hours 分支，但唯一的调用点永远传 false —— 死开关，已删。）
function trangeQuery(id) {
  const st = trangeState(id);
  const q = new URLSearchParams();
  const sec = d => Math.floor(d.getTime() / 1000);
  if (st.preset === 'custom') {
    if (st.from) q.set('from', sec(st.from));
    if (st.to) q.set('to', sec(st.to));
    return q;
  }
  if (st.preset === 'today') {
    q.set('from', sec(trangeMidnight()));
    return q;
  }
  if (st.preset === '0') return q;
  q.set('from', sec(new Date(Date.now() - Number(st.preset) * 3600 * 1000)));
  return q;
}

function fmtMs(ms) {
  ms = Number(ms || 0);
  if (!ms) return '—';
  if (ms >= 1000) return (ms / 1000).toFixed(2) + 's';
  return Math.round(ms) + 'ms';
}

function fmtBytes(bytes) {
  const n = Number(bytes || 0);
  if (n < 1024) return n + ' B';
  if (n < 1024 * 1024) return (n / 1024).toFixed(1) + ' KB';
  return (n / 1024 / 1024).toFixed(1) + ' MB';
}

function trimFixed(s) {
  if (!String(s).includes('.')) return String(s);
  return String(s).replace(/0+$/, '').replace(/\.$/, '');
}

function cacheRateText(hit, miss) {
  const h = Number(hit || 0), m = Number(miss || 0), total = h + m;
  if (!total) return '—';
  return String(Math.round(h / total * 1000) / 10) + '%';
}

function usStat(v, k, cls) {
  return '<div class="stat ' + (cls || '') + '"><div class="v">' + esc(v) +
         '</div><div class="k">' + esc(k) + '</div></div>';
}

function renderRequestMetrics(m, entries) {
  m = m || {};
  const a = m.archive || {};
  setHTML($('reqStats'),
    usStat(fmtTok(m.completed), '已完成') +
    usStat(m.success_rate == null ? '—' : Number(m.success_rate).toFixed(1) + '%', '完成成功率') +
    usStat(m.http_success_rate == null ? '—' : Number(m.http_success_rate).toFixed(1) + '%', 'HTTP 成功率') +
    usStat(fmtMs(m.avg_duration_ms), '平均耗时') +
    usStat(String(m.in_flight || 0), '进行中') +
    usStat(fmtTok(a.files), '归档文件'));
  setText($('reqNote'), a.enabled
    ? 'JSONL 归档 ' + fmtBytes(a.bytes) + (a.dropped_writes ? ' · 丢弃 ' + a.dropped_writes + ' 条' : '') +
      (a.last_error ? ' · 错误：' + a.last_error : '')
    : '仅内存指标，JSONL 归档已关闭');

  reqEntries = entries || [];
  renderRequestTable();
}

// reqSearchText 缓存每条的「可搜索文本」：输入框每敲一下都要对上千条重跑一遍
// join+toLowerCase，条目对象在同一批数据里是不变的，按对象身份记一次即可。
// 缓存挂在函数自身上而不是外层常量：这个函数会被单测整段抠出去在 node 里跑，
// 依赖闭包外的 const 就抠不动（一次 ReferenceError 就是一条前端断言消失）。
function reqSearchText(e) {
  const memo = reqSearchText.memo || (reqSearchText.memo = new WeakMap());
  if (e && typeof e === 'object') {
    const hit = memo.get(e);
    if (hit !== undefined) return hit;
  }
  const text = [e && e.client_ip, e && e.user_agent, e && e.model, e && e.account, e && e.request_id]
    .filter(Boolean).join(' ').toLowerCase();
  if (e && typeof e === 'object') memo.set(e, text);
  return text;
}
function reqMatch(e, f) {
  f = f || reqFilter;
  if (f.outcome && String(e && e.outcome || '') !== f.outcome) return false;
  if (f.q) {
    const text = reqSearchText(e);
    for (const kw of f.q.toLowerCase().split(/\s+/).filter(Boolean)) {
      if (!text.includes(kw)) return false;
    }
  }
  return true;
}

function reqOutcomeTag(e) {
  const outcome = String(e && e.outcome || '');
  const label = { success: '成功', http_error: 'HTTP 错误', stream_error: '流错误', interrupted: '中断' }[outcome] || outcome || '—';
  const cls = outcome === 'success' ? 'ok'
    : outcome === 'interrupted' ? 'warn'
    : outcome ? 'bad' : 'mute';
  return '<span class="tag ' + cls + '">' + esc(String(e && e.status || '—') + ' ' + label) + '</span>';
}

function reqTokenCell(e) {
  const total = Number(e && e.total_tokens || 0) ||
    (Number(e && e.prompt_tokens || 0) + Number(e && e.completion_tokens || 0));
  return total ? fmtTok(total) : '—';
}

// 「声明/调用」：声明 >0 而调用为 0 的轮次在对端看来就是工具停摆，标黄才捞得出来。
function reqToolsCell(e) {
  const declared = Number(e && e.tools_declared || 0);
  if (!declared) return '<span class="muted">—</span>';
  const calls = Number(e && e.tool_calls || 0);
  const body = declared + ' / ' + calls;
  return calls ? body : '<span class="tag warn">' + body + '</span>';
}

/* 「缓存」列：前缀缓存的命中率（命中 token / prompt token）。两个数都缺时显示 —，
   「没有样本」与「命中 0」在面板上必须分得开。命中量 = 上游实测 + 本地估算
   （cache_local_tokens，见 server/local_cache.go），title 里标明是哪一份。 */
function reqCacheCell(e) {
  const hit = Number((e && e.cache_hit_tokens) || 0);
  const miss = Number((e && e.cache_miss_tokens) || 0);
  const lo = Number((e && e.cache_local_tokens) || 0);
  if (!hit && !miss) return '<span class="muted">—</span>';
  const src = lo > 0 ? '（本地估算：同会话已发前缀复用）' : '（上游实测）';
  return '<span title="命中 ' + fmtNum(hit) + ' tok / 未命中 ' + fmtNum(miss) + ' tok' + src + '">' +
    esc(cacheRateText(hit, miss)) + '</span>';
}

/* 请求记录整表重建的代价：每行 11 个单元格 + 一个整行 title，最多 1000 行。
   轮询（5s）与筛选输入（150ms 防抖）都会重跑一遍，值钱的是「别重复拼同样的字符串」：
   - reqRowCache 按「这行用到的字段」做签名，命中就直接复用上次拼好的 HTML；
   - 对象身份不再是跨轮询稳定的（每轮 JSON.parse 出新对象），所以缓存键必须是字段签名，
     不能用 WeakMap。
   签名里字段变了（新一条记录、状态/耗时变化）自然 miss，视图内容与旧实现逐字符一致。 */
const reqRowCache = new Map();
const REQ_ROW_CACHE_MAX = 4000;
function reqRowSig(e) {
  if (!e) return '';
  return [e.time, e.status, e.outcome, e.model, e.account, e.client_ip, e.user_agent,
    e.duration_ms, e.total_tokens, e.prompt_tokens, e.completion_tokens,
    e.tools_declared, e.tool_calls, e.cache_hit_tokens, e.cache_miss_tokens,
    e.cache_local_tokens, e.request_id].join('\u0001');
}
// reqRowHtml 单行 HTML（原 renderRequestTable 的内联实现，抽出来只为能被缓存复用）。
function reqRowHtml(e) {
  const when = e && e.time ? new Date(e.time).toLocaleTimeString('zh-CN', { hour12: false }) : '—';
  const ip = e && e.client_ip ? e.client_ip : '';
  const ua = e && e.user_agent ? e.user_agent : '';
  const rid = e && e.request_id ? e.request_id : '';
  return '<tr title="' + esc(requestLogText(e)) + '">' +
      '<td class="num">' + esc(when) + '</td>' +
      '<td>' + reqOutcomeTag(e) + '</td>' +
      '<td>' + esc(e && e.model || '—') + '</td>' +
      '<td>' + esc(e && e.account || '—') + '</td>' +
      '<td>' + (ip ? '<span class="clip ip" title="' + esc(ip) + '">' + esc(ip) + '</span>' : '<span class="muted">—</span>') + '</td>' +
      '<td>' + (ua ? '<span class="clip" title="' + esc(ua) + '">' + esc(ua) + '</span>' : '<span class="muted">—</span>') + '</td>' +
      '<td class="num">' + fmtMs(e && e.duration_ms) + '</td>' +
      '<td class="num">' + reqTokenCell(e) + '</td>' +
      '<td>' + reqToolsCell(e) + '</td>' +
      '<td class="num">' + reqCacheCell(e) + '</td>' +
      '<td>' + (rid ? '<span class="clip rid" title="' + esc(rid) + '">' + esc(rid) + '</span>' : '<span class="muted">—</span>') + '</td>' +
      '</tr>';
}

// reqTableSigs 上一次真正渲染过的行签名数组。轮询每 5s 回来一次，而请求记录大部分轮次
// 一字未变：先比签名数组，完全一致就整条跳过（连 1000 行的字符串都不拼）。
// 初值必须是 null 而不是 []：否则首轮「没有记录」的空表会和 [] 相等，占位文案永远不渲染。
let reqTableSigs = null;
function renderRequestTable() {
  const list = reqEntries.filter(e => reqMatch(e));
  const tb = $('reqBody');
  if (!tb) return;
  const sigs = new Array(list.length);
  let same = reqTableSigs !== null && sigs.length === reqTableSigs.length;
  for (let i = 0; i < list.length; i++) {
    const sig = reqRowSig(list[i]);
    sigs[i] = sig;
    if (same && reqTableSigs[i] !== sig) same = false;
  }
  if (same) return;
  reqTableSigs = sigs;
  setHTML(tb, list.map(e => {
    const sig = reqRowSig(e);
    let html = reqRowCache.get(sig);
    if (html === undefined) {
      html = reqRowHtml(e);
      if (reqRowCache.size >= REQ_ROW_CACHE_MAX) reqRowCache.clear();
      reqRowCache.set(sig, html);
    }
    return html;
  }).join('') || '<tr><td colspan="11" class="empty">' +
      (reqEntries.length ? '没有符合当前筛选条件的请求记录' : '暂无请求记录') + '</td></tr>');

  const filtered = list.length !== reqEntries.length;
  // 归档里的旧条目没有来源字段（该功能上线前写入）：这时提示开关/历史原因，
  // 而不是让人以为筛选坏了。
  const hasSource = reqEntries.some(e => e && (e.client_ip || e.user_agent));
  setText($('reqCount'), !reqEntries.length ? ''
    : (filtered ? '命中 ' + list.length + ' / ' + reqEntries.length + ' 条' : reqEntries.length + ' 条') +
      (hasSource ? '' : ' · 来源未记录'));
  $('reqCount').className = (filtered || !hasSource) ? 'note src-off' : 'note';
}

function requestLogText(e) {
  const when = e && e.time ? new Date(e.time).toLocaleTimeString('zh-CN', { hour12: false }) : '—';
  const outcomeLabel = { success: '成功', http_error: 'HTTP 错误', stream_error: '流错误', interrupted: '中断' };
  const token = Number(e && e.total_tokens || 0) ||
    (Number(e && e.prompt_tokens || 0) + Number(e && e.completion_tokens || 0));
  const cacheRate = cacheRateText(e && e.cache_hit_tokens, e && e.cache_miss_tokens);
  return [
    when,
    String(e && e.status || '—') + ' ' + (outcomeLabel[e && e.outcome] || (e && e.outcome) || '—'),
    e && e.model || '—',
    e && e.account || '—',
    e && e.client_ip || '—',
    e && e.user_agent || '—',
    fmtMs(e && e.duration_ms),
    fmtTok(token) + ' tok',
    cacheRate === '—' ? '' : '缓存命中 ' + cacheRate,
    e && e.request_id || '—',
  ].filter(Boolean).join(' | ');
}

/* 请求记录筛选控件（与 WB 同款：搜索防抖 150ms——最多 1000 行重渲染，不必每键一次）。 */
let reqQTimer = null;
let reqFilter = { q: '', outcome: '' };
let reqEntries = [];
function bindRequestLogControls() {
  if ($('reqQ')) $('reqQ').oninput = () => {
    clearTimeout(reqQTimer);
    reqQTimer = setTimeout(() => { reqFilter.q = $('reqQ').value.trim(); renderRequestTable(); }, 150);
  };
  if ($('reqOutcome')) $('reqOutcome').onchange = () => {
    reqFilter.outcome = $('reqOutcome').value;
    renderRequestTable();
  };
  if ($('reqLimit')) $('reqLimit').onchange = loadLogs;
  if ($('btnReqReload')) $('btnReqReload').onclick = loadLogs;
  // 时间范围默认「全部历史」：请求记录的历史行为就是"取最近 N 条"，默认收窄会让
  // 打开页面时看到的条数凭空变少。
  if ($('reqRange')) trangeBind('reqRange', loadLogs, '0');
}

/* ── 日志（频道：全部/任务/对话/系统）─────────────────────────────── */
/* logLineHtml 单行日志 HTML。
   loadLogs 每 5s 跑一次，原实现每轮把整个日志框 innerHTML 重写一遍：几百行文本重新
   解析、重新布局，滚动条跳动、鼠标选中被清空——读日志时那种"卡一下"就是这么来的。
   现在按条目键求公共前缀，只 append 新增的尾巴（见 loadLogs）。 */
function logLineHtml(e) {
  const lvl = /error|失败|错误/.test(e.text) ? ' e' : /warn|冷却|熔断/.test(e.text) ? ' w' : '';
  const ts = e.ts ? new Date(e.ts).toLocaleTimeString('zh-CN', { hour12: false }) : '';
  const ch = logCh === 'all'
    ? '<i class="lch c-' + esc(e.ch) + '">' + esc({ task: '任务', chat: '对话', sys: '系统' }[e.ch] || e.ch) + '</i>'
    : '';
  return '<span class="ln' + lvl + '">' + ch + esc(ts + ' ' + e.text) + '</span>';
}
// logKeys 上一次渲染进日志框的条目键（顺序敏感）；logRendered 表示框里当前是「日志行」
// 而不是占位文案——占位状态不能 append，必须整块换掉。
let logKeys = [];
let logRendered = false;
async function loadLogs(quiet) {
  if (quiet && busy.logs) return; // 上一轮还没回来，叠请求只会让两边都慢
  busy.logs++;
  const box = $('logBox');
  const atEnd = box.scrollTop + box.clientHeight >= box.scrollHeight - 24;
  const limit = ($('reqLimit') && $('reqLimit').value) || 100;
  // 时间范围由归档侧过滤（不是前端筛已拉取的条目）：区间落在更早的时间段时，
  // 「最近 N 条」里根本不会有那些记录，必须让服务端按时间取。
  const rq = trangeQuery('reqRange');
  rq.set('limit', limit);
  try {
    const [d, requestRows] = await Promise.all([
      api('logs'),
      api('request_logs?' + rq.toString()).catch(() => ({ metrics: {}, entries: [] })),
    ]);
    // 条目一律用服务端这一次返回的 entries：本仓 /panel/api/request_logs 在归档关闭时
    // 会**自己**回落到进程内最近事件并按同一套条件筛选（见 internal/panel/panel.go）。
    // 与 WB 面板唯一的差别就在这里——WB 的后端在归档关闭时不回落（回空），所以它必须
    // 自己改读 metrics.recent；本仓读了就会把筛选条件之外的请求显示出来。
    const metrics = requestRows.metrics || {};
    const recent = requestRows.entries || [];
    renderRequestMetrics(metrics, recent);
    const all = d.entries || [];
    const entries = all.filter(e => logCh === 'all' || e.ch === logCh);
    const keys = entries.map(e => (e.ts || '') + '\u0001' + (e.ch || '') + '\u0001' + (e.text || ''));
    let common = 0;
    while (common < logKeys.length && common < keys.length && logKeys[common] === keys[common]) common++;
    if (!entries.length) {
      // 占位文案也算一次「全量内容」：没日志时反复重写同一条文案没有意义。
      setHTML(box, '<span style="color:var(--ink-3)">暂无日志</span>');
      logKeys = [];
      logRendered = false;
    } else if (logRendered && common === logKeys.length) {
      // 纯追加：新列表以已渲染的列表开头，只重绘尾巴（通常 1~3 行）。
      if (common < keys.length) {
        box.insertAdjacentHTML('beforeend', entries.slice(common).map(logLineHtml).join(''));
        box.__html = null; // 追加绕过了 setHTML 的记忆值，作废它，避免下次误判「没变」
        logKeys = keys;
      }
    } else {
      // 换频道 / 条目被裁掉 / 首轮：整块重建一次（此后就只走追加）。
      box.__html = null;
      box.innerHTML = entries.map(logLineHtml).join('');
      logRendered = true;
      logKeys = keys;
    }
    if (logPin && atEnd) box.scrollTop = box.scrollHeight;
    const counts = {};
    for (const e of all) counts[e.ch] = (counts[e.ch] || 0) + 1;
    $('logNote').textContent = logCh === 'all'
      ? '任务 ' + (counts.task || 0) + ' · 对话 ' + (counts.chat || 0) + ' · 系统 ' + (counts.sys || 0)
      : ({ task: '任务', chat: '对话', sys: '系统' }[logCh] || logCh) + ' ' + entries.length + ' 行';
  } catch (e) { /* 概览已提示 */ } finally { busy.logs--; }
}

/* ── 用量 ─────────────────────────────────────────────────────────── */
/* 口径：窗口（hours）是**唯一**筛选，卡片汇总/按模型/按账号/时序全部按它聚合，切窗口
   时所有数字一起变。失败尝试也计入请求数——重试放大正是靠这一列才在面板里看得见。
   这里只放网关自己记的调用用量；积分余额是上游查询值，不进这张表混算。 */
let usHours = '72';

function fmtNum(n) { return Number(n || 0).toLocaleString('en-US'); }
/* 延迟一律走 fmtMs（≥1000ms 换算成秒）：fmtLat 曾经只给裸毫秒——「74700 ms」
   这种数在表里读不出量级，与 token 列同一个毛病。 */
function fmtRate(v) { return v > 0 ? (v >= 100 ? Math.round(v) : v.toFixed(1)) + ' tok/s' : '—'; }

/* usPct 占比文案（0 值不显示 "0.0%"，直接 —，避免一行全是零）。 */
/* fmtCredits 真实积分。上游流里既没有积分字段也没有单请求账单，唯一真值是**账号已用
   额度**（窗口内差值，credits_measured）；模型/时段维度没有真值，按上游 credit_rate ×
   token 权重分摊（credits_allocated，界面标「分摊」）。两者都没有 = 还没有额度采样，
   显示 — 而不是 0：0 会被读成「这个模型不花积分」。 */
function creditText(n) {
  if (!(n > 0)) return '0';
  const s = n >= 10 ? n.toFixed(2) : n >= 0.01 ? n.toFixed(3) : n.toFixed(4);
  return s.replace(/\.?0+$/, '');
}
function fmtCreditText(a) {
  const n = Number((a && a.credits) || 0);
  if (!(a && (a.credits_measured || a.credits_allocated))) return '—';
  if (!Number.isFinite(n)) return '—';
  return creditText(n);
}
function fmtCredits(a) {
  const n = Number((a && a.credits) || 0);
  const measured = !!(a && a.credits_measured);
  const allocated = !!(a && a.credits_allocated);
  if (!Number.isFinite(n)) return '<span style="color:var(--ink-3)" title="积分值不是数字（台账里没这个字段）">—</span>';
  if (!measured && !allocated) {
    return '<span style="color:var(--ink-3)" title="还没有额度采样：积分取账号已用额度的差值，需要至少一次额度查询（默认 5 分钟一次）">—</span>';
  }
  const tip = measured
    ? '账号额度实测差值：窗口末已用积分 − 窗口起点已用积分（上游真值）'
    : '分摊值：窗口实测积分按上游 credit_rate × token 权重分摊（上游不报单模型积分）';
  const mark = measured ? '' : '<span class="note">分摊</span>';
  if (!(n > 0)) return '<span title="窗口内额度没有消耗（或续包/赠分把 used 冲回去了）">0' + mark + '</span>';
  return '<span title="' + esc(tip) + '">' + creditText(n) + mark + '</span>';
}

function usPct(part, total) {
  const t = Number(total || 0);
  if (!t) return '—';
  return (Number(part || 0) / t * 100).toFixed(1) + '%';
}

/* usKpi 用量页的指标卡。比账号池的 .stat 多两样：语义色轨（cls）与副标题（sub，
   放「占比 / 均速率」这类解释性数字）；bar 是卡片内的构成条 HTML，只有需要时才传。 */
function usKpi(v, k, cls, sub, bar) {
  return '<div class="kpi ' + (cls || '') + '">' +
    '<div class="k">' + esc(k) + '</div>' +
    '<div class="v">' + esc(v) + '</div>' +
    (bar || '') +
    (sub ? '<div class="s">' + esc(sub) + '</div>' : '') +
    '</div>';
}

/* usMixBar prompt/completion 占比条。宽度按百分比而不是固定像素：表列宽随窗口变化。 */
function usMixBar(prompt, completion, total) {
  const t = Number(total || 0);
  if (!t) return '';
  const pp = Math.max(0, Math.min(100, Number(prompt || 0) / t * 100));
  const pc = Math.max(0, Math.min(100, Number(completion || 0) / t * 100));
  return '<span class="us-mix" title="prompt ' + pp.toFixed(1) + '% · completion ' + pc.toFixed(1) + '%">' +
    '<i class="p" style="width:' + pp.toFixed(2) + '%"></i>' +
    '<i class="c" style="width:' + pc.toFixed(2) + '%"></i>' +
    '</span>';
}

/* 前缀缓存三态。none=没有样本；zero=有样本但一轮前缀都没复用；on=有命中。
   数字从哪来：**本地算**。上游 SOLO 的明文通道不报缓存字段——跨 3 个版本二进制、6 个模型、
   3 档 TLS 指纹、同账号会话粘性实测，cache_read_input_tokens / cache_creation_input_tokens
   恒 0，回包 metadata.prompt_cache_pool_record 恒 null、session_id 每次新生成；body 里塞
   session_id / prompt_completion_id / prompt_cache_key，加 x-prompt-cache-key 头也全无效
   （缓存池只在客户端加密体通道里，带 x-request-pin 时明文 body 会被拒）。
   所以命中量由网关自己算：同账号同会话上一轮已发过、本轮原样重发的那段 messages 前缀
   （server/local_cache.go），落在 cache_local_tokens / cache_local_samples。
   上游真回了缓存字段时两者相加；tip 里分开写，标明哪一份是本地估算。
   zero 态给 0.0% 而不是「未启用」：本地样本说明确实量了，只是这几轮没有共享前缀。 */
function cacheTotals(a) {
  const upHit = Number((a && a.cache_hit_tokens) || 0);
  const upN = Number((a && a.cache_samples) || 0);
  const loHit = Number((a && a.cache_local_tokens) || 0);
  const loN = Number((a && a.cache_local_samples) || 0);
  return { hit: upHit + loHit, samples: upN + loN, upHit: upHit, upN: upN, loHit: loHit, loN: loN };
}
function cacheMissTip() {
  return '上游 SOLO 明文通道不报缓存字段（cache_read/cache_creation 实测恒 0，prompt_cache_pool_record 恒 null），' +
    '命中量由网关本地估算：同账号同会话上一轮已发过、本轮原样重发的 messages 前缀。' +
    '新会话第一轮没有可比对象，不出样本（显示 —），不会假装 0%。';
}
function cacheSourceNote(t) {
  if (t.loN && t.upN) return '上游实测 + 本地估算';
  if (t.loN) return '本地估算（同会话已发前缀复用）';
  return '上游实测';
}
function cacheState(a) {
  const t = cacheTotals(a);
  if (!t.samples) return 'none';
  const write = Number((a && a.cache_write_tokens) || 0);
  return (t.hit || write) ? 'on' : 'zero';
}

/* fmtHit 缓存命中率：命中 token / prompt token，只在有样本时给数。 */
function fmtHit(a) {
  const st = cacheState(a);
  if (st === 'none') return '<span style="color:var(--ink-3)" title="' + esc(cacheMissTip()) + '">—</span>';
  const t = cacheTotals(a);
  const pt = Number((a && a.prompt_tokens) || 0);
  if (!pt) return '<span style="color:var(--ink-3)" title="prompt token 为 0，算不出比例">—</span>';
  const write = Number((a && a.cache_write_tokens) || 0);
  const ws = Number((a && a.cache_write_samples) || 0);
  const r = Math.max(0, Math.min(1, t.hit / pt)) * 100;
  const tip = '命中 ' + fmtNum(t.hit) + ' / prompt ' + fmtNum(pt) + ' tok（' + t.samples + ' 个样本 · ' +
    cacheSourceNote(t) + '）' + (ws ? ' · 上游写入 ' + fmtNum(write) + ' tok' : '');
  return '<span title="' + esc(tip) + '">' + r.toFixed(1) + '%</span>';
}

// cacheKpiValue / cacheKpiSub：用量页「缓存命中」卡，口径同 fmtHit（本地估算）。
function cacheKpiValue(a) {
  const st = cacheState(a);
  if (st === 'none') return '—';
  const pt = Number((a && a.prompt_tokens) || 0);
  if (!pt) return '—';
  const t = cacheTotals(a);
  return (Math.max(0, Math.min(1, t.hit / pt)) * 100).toFixed(1) + '%';
}
function cacheKpiSub(a) {
  const st = cacheState(a);
  if (st === 'none') return '还没有可比样本（新会话第一轮不算）';
  const t = cacheTotals(a);
  return '命中 ' + fmtNum(t.hit) + ' tok / prompt ' + fmtNum(Number((a && a.prompt_tokens) || 0)) +
    ' tok · ' + cacheSourceNote(t);
}

/* 用量明细：账号 / 模型两个维度共用一张表 + 页内切换（TRAE 只有这两维，没有 WB 的「按域」）。 */
const US_DIMS = {
  account: { key: 'by_account', title: '账号', withPerf: true },
  model: { key: 'by_model', title: '模型', withPerf: false },
};
const US_DIM_TABS = [['account', '按账号'], ['model', '按模型']];

// usSortRows 按当前排序字段降序（默认合计 Token，最大者最相关）。
function usSortRows(rows, sort) {
  const out = rows.slice();
  const num = v => { const n = Number(v || 0); return Number.isFinite(n) ? n : 0; };
  const val = a => sort === 'requests' ? num(a.requests)
    : sort === 'errors' ? num(a.errors)
      : sort === 'latency' ? num(a.avg_latency_ms)
        : num(a.total_tokens);
  out.sort((a, b) => val(b) - val(a));
  return out;
}

function usDimHead(dim) {
  const m = US_DIMS[dim] || US_DIMS.account;
  return '<tr><th class="mark" aria-hidden="true"></th><th>' + esc(m.title) + '</th>' +
    '<th class="num">请求</th><th class="num">失败</th>' +
    '<th class="num">Prompt</th><th class="num">Completion</th><th class="num">合计</th>' +
    '<th class="num" title="命中 token / prompt token。上游 SOLO 明文通道不报缓存字段（实测恒 0），' +
    '命中量由网关本地估算：同账号同会话上一轮已发过、本轮原样重发的 messages 前缀；' +
    '新会话第一轮没有可比对象，不出样本（显示 —）。">缓存命中（本地估算）</th>' +
    '<th class="num" title="真实积分：上游流里没有积分字段也没有单请求账单，唯一真值是账号已用额度。' +
    '账号维度与总计=窗口内额度差值（实测，含同一个号在别的客户端上的消耗）；' +
    '模型/时段维度=本网关有流量账号的实测积分按上游 credit_rate×token 权重分摊（标「分摊」）。' +
    '还没有额度采样时显示 —。">积分</th>' +
    (m.withPerf ? '<th class="num">均延迟</th><th class="num">均速率</th>' : '') +
    '</tr>';
}

/* usTabsHtml 维度切换按钮（带条数徽标）。整段 innerHTML 重写而不是逐个改 class：
   容器的 click 监听是委托式的，换掉子节点不会丢事件。 */
function usTabsHtml(dims, active, counts) {
  return dims.map(([k, label]) => {
    const n = counts ? counts[k] : null;
    return '<button data-dim="' + k + '"' + (k === active ? ' class="on"' : '') + '>' +
      esc(label) + (n == null ? '' : '<span class="cnt">' + n + '</span>') + '</button>';
  }).join('');
}

/* usRow 一行。withPerf 控制延迟/速率两列；列开关显式传入，避免调用方改动后与表头错列。 */
function usRow(name, sub, a, withPerf) {
  return '<tr><td class="mark" aria-hidden="true"></td>' +
    '<td>' + esc(name) + (sub ? '<div class="note">' + esc(sub) + '</div>' : '') + '</td>' +
    '<td class="num">' + fmtTok(a.requests) + '</td>' +
    '<td class="num">' + (a.errors ? '<span style="color:var(--warn)">' + fmtTok(a.errors) + '</span>' : '—') + '</td>' +
    '<td class="num">' + fmtTok(a.prompt_tokens) + '</td>' +
    '<td class="num">' + fmtTok(a.completion_tokens) + '</td>' +
    '<td class="num">' + fmtTok(a.total_tokens) +
    usMixBar(a.prompt_tokens, a.completion_tokens, a.total_tokens) + '</td>' +
    '<td class="num">' + fmtHit(a) + '</td>' +
    '<td class="num">' + fmtCredits(a) + '</td>' +
    (withPerf
      ? '<td class="num">' + fmtMs(a.avg_latency_ms) + '</td>' +
        '<td class="num">' + fmtRate(a.avg_tokens_per_second) + '</td>'
      : '') +
    '</tr>';
}
function usEmpty(tb, cols, msg) {
  setHTML(tb, '<tr><td colspan="' + cols + '"><div class="empty">' + esc(msg) + '</div></td></tr>');
}

/* ── 用量时序图（抄自 WorkBuddy 面板那张 SVG，砍掉缓存命中率线）────────────
   纯 SVG 手写，不引图表库：面板通篇零第三方依赖。
   三个函数都保持**纯函数**（只吃参数、只返字符串），源码里有一条 node 断言测试盯着它们。 */

/* 解析时间片标签："2026-09-25T15"（小时桶）/ "2026-09-25"（日桶）。
   手写而不用 Date.parse：缺分钟的时刻（"…T15"）在部分引擎里直接 NaN，
   而 NaN 会传染整张图。返回 null 让调用方丢掉这个点。 */
function usagePointTime(t) {
  const m = /^(\d{4})-(\d{2})-(\d{2})(?:T(\d{2}))?$/.exec(String(t || ''));
  if (!m) return null;
  // 标签用匹配到的**字符串**（保住前导零），数值只在算 ms 时转换。
  const mo = m[2], d = m[3], h = m[4] || null;
  return {
    ms: Date.UTC(+m[1], +m[2] - 1, +m[3], h ? +h : 0), // 只用来算横向相对位置，不做时区换算
    label: h ? mo + '-' + d + ' ' + h + ':00' : mo + '-' + d,
  };
}

/* 坐标轴刻度用的紧凑数字：1234 → 1.2k、1200000 → 1.2M。 */
function fmtShortTok(v) {
  if (v >= 1e6) return (v / 1e6).toFixed(1) + 'M';
  if (v >= 1e3) return (v / 1e3).toFixed(v >= 1e4 ? 0 : 1) + 'k';
  return String(Math.round(v));
}

/* 堆叠柱：输入在下、输出在上；命中率折线（有缓存数据的片才画）；三条网格线 + 首/中/尾刻度。 */
function usageChartSVG(series) {
  const pts = [];
  for (const p of series || []) {
    const t = usagePointTime(p && p.t);
    if (!t) continue;
    const pt = Number(p.prompt_tokens || 0), ct = Number(p.completion_tokens || 0);
    const ct2 = cacheTotals(p);
    const st = cacheState(p);
    pts.push({
      ms: t.ms, label: t.label, pt, ct, tt: Number(p.total_tokens || 0) || pt + ct,
      // 命中率只在 on 态的片上算：没样本（新会话第一轮）与 zero（有样本但没复用）都断线，
      // 不把「没有前缀复用」画成一条贴基线的 0% 折线。
      rate: st === 'on' && pt > 0 ? Math.min(1, ct2.hit / pt) : null,
    });
  }
  if (!pts.length) return '<div class="us-empty">这个窗口内还没有调用。</div>';

  const W = 760, H = 180, PL = 46, PR = 12, PT = 12, PB = 28;
  const iw = W - PL - PR, ih = H - PT - PB;
  const t0 = pts[0].ms, span = Math.max(1, pts[pts.length - 1].ms - t0);
  const max = Math.max(1, ...pts.map(p => p.tt));
  const x = ms => PL + (ms - t0) / span * iw;
  const y = v => PT + ih - (v / max) * ih;

  // 柱宽取「最小真实间隔」的 70%，夹在 2~26px：窗口拉到 30 天会变细但看得见。
  let gap = span;
  for (let i = 1; i < pts.length; i++) gap = Math.min(gap, pts[i].ms - pts[i - 1].ms);
  const bw = Math.max(2, Math.min(26, (gap / span) * iw * 0.7));

  let grid = '';
  for (let g = 0; g <= 2; g++) {
    const yy = y(max * g / 2);
    grid += '<line class="ax" x1="' + PL + '" x2="' + (W - PR) + '" y1="' + yy.toFixed(1) +
      '" y2="' + yy.toFixed(1) + '"/><text class="lbl" x="' + (PL - 6) + '" y="' + (yy + 3).toFixed(1) +
      '" text-anchor="end">' + fmtShortTok(max * g / 2) + '</text>';
  }

  let bars = '';
  for (const p of pts) {
    // 夹进绘图区：首尾柱子的半个柱宽会探出 PL / W-PR，压在 y 轴刻度或右边界上。
    const bx = Math.min(W - PR - bw, Math.max(PL, x(p.ms) - bw / 2)).toFixed(1);
    const hp = (p.pt / max) * ih, hc = (p.ct / max) * ih;
    if (hp > 0) {
      bars += '<rect class="bar-p" x="' + bx + '" y="' + y(p.pt).toFixed(1) + '" width="' + bw.toFixed(1) +
        '" height="' + hp.toFixed(1) + '" rx="1.5"/>';
    }
    if (hc > 0) {
      // 中间留 1px 缝：同色堆叠时分不出哪段是输入哪段是输出
      bars += '<rect class="bar-c" x="' + bx + '" y="' + (y(p.tt) + 1).toFixed(1) + '" width="' + bw.toFixed(1) +
        '" height="' + Math.max(0, hc - 1).toFixed(1) + '" rx="1.5"/>';
    }
  }

  let axis = '<line class="ax" x1="' + PL + '" x2="' + (W - PR) + '" y1="' + (PT + ih) + '" y2="' + (PT + ih) + '"/>';
  for (const m of [pts[0], pts[Math.floor(pts.length / 2)], pts[pts.length - 1]]) {
    axis += '<text class="lbl" x="' + x(m.ms).toFixed(1) + '" y="' + (PT + ih + 16) +
      '" text-anchor="middle">' + m.label + '</text>';
  }

  // 命中率折线：0% 贴基线、100% 贴顶线；空档处断开成多段。单点不成线，但仍给个圆点。
  let hit = '', seg = [];
  const flush = () => {
    if (seg.length > 1) hit += '<polyline class="hitline" points="' + seg.join(' ') + '"/>';
    seg = [];
  };
  for (const p of pts) {
    if (p.rate === null) {
      flush();
      continue;
    }
    const cx = x(p.ms).toFixed(1), cy = (PT + ih - p.rate * ih).toFixed(1);
    seg.push(cx + ',' + cy);
    hit += '<circle class="hitdot" cx="' + cx + '" cy="' + cy + '" r="2"><title>缓存命中率 ' +
      Math.round(p.rate * 100) + '%</title></circle>';
  }
  flush();

  return '<svg viewBox="0 0 ' + W + ' ' + H + '" role="img" aria-label="token 时序">' +
    grid + bars + hit + axis + '</svg>';
}

function renderUsageChart(series) {
  const host = $('usChart');
  if (!host) return;
  // 图是 SVG 字符串拼出来的：序列没变就别重拼（轮询每 5s 会调它一次）。
  const sig = JSON.stringify(series || []);
  if (sig !== usChartSig) {
    usChartSig = sig;
    host.__html = null;
    setHTML(host, usageChartSVG(series));
  }
  const s = series || [];
  // 整个窗口都没有命中（本地样本为 0 或一轮没复用）时明说一句：断线是没数据，不是没画。
  const anyHit = s.some(p => cacheState(p) === 'on');
  setText($('usChartNote'), !s.length ? ''
    : '堆叠柱：输入 + 输出，共 ' + s.length + ' 个时间片' +
      (anyHit ? '' : ' · 这个窗口没有前缀复用，不画命中率线'));
}
let usChartSig = null;

/* renderUsageDim 用量明细（账号/模型维度切换 + 排序），数据一次拉全，切换零请求。 */
let usDim = 'account', usSort = 'total', usageData = null;
function renderUsageDim() {
  const d = usageData || {};
  const m = US_DIMS[usDim] || US_DIMS.account;
  const rows = usSortRows(d[m.key] || [], usSort);
  setHTML($('usDimTabs'), usTabsHtml(US_DIM_TABS, usDim, {
    account: (d.by_account || []).length,
    model: (d.by_model || []).length,
  }));
  setHTML($('usDimHead'), usDimHead(usDim));
  setHTML($('usDimBody'), rows.map(x =>
    usRow(usDim === 'account' ? (x.extra || String(x.key || '').slice(0, 8)) : x.key,
      usDim === 'account' ? String(x.key || '').slice(0, 8) : '',
      x, m.withPerf)
  ).join('') || '<tr><td colspan="' + (m.withPerf ? 11 : 9) + '"><div class="empty">这个窗口内还没有调用</div></td></tr>');
  setText($('usDimNote'), rows.length + ' 行 · 请求数含失败尝试');
}

function renderUsage(d) {
  usageData = d || {};
  const t = usageData.totals || {};
  const total = Number(t.total_tokens || 0);
  const pt = Number(t.prompt_tokens || 0);
  const ct = Number(t.completion_tokens || 0);
  const reqs = Number(t.requests || 0);
  const errs = Number(t.errors || 0);
  const okRate = reqs ? (reqs - errs) / reqs * 100 : null;
  // 构成条要的是合法 CSS 宽度，usPct 在无样本时返回 "—"，不能直接拼进 style。
  const pctW = (part) => total ? Math.max(0, Math.min(100, Number(part || 0) / total * 100)).toFixed(2) + '%' : '0%';
  // 七张卡：主指标用强调色，completion 用成功色（与图表里的绿柱呼应），
  // 失败/延迟只在有值时上语义色——全绿全黄的仪表盘等于没有重点。
  // 「缓存命中」三态（无样本 — / 有样本 0.0% / 有命中百分比）见 cacheState；命中量是
  // 上游实测 + 本地估算（同会话已发前缀复用），口径由 cacheSourceNote 写进 title。
  setHTML($('usStats'),
    usKpi(fmtTok(reqs), '请求数', 'c-accent', errs ? '其中失败 ' + fmtNum(errs) + ' 次' : '全部成功') +
    usKpi(fmtTok(total), '总 token', 'c-accent',
      'prompt ' + usPct(pt, total) + ' · completion ' + usPct(ct, total),
      '<div class="kbar"><i style="width:' + pctW(pt) + ';background:var(--accent)"></i>' +
      '<i style="width:' + pctW(ct) + ';background:var(--ok)"></i></div>') +
    usKpi(fmtTok(pt), 'prompt', 'c-soft', '占比 ' + usPct(pt, total)) +
    usKpi(fmtTok(ct), 'completion', 'c-ok', '占比 ' + usPct(ct, total)) +
    usKpi(String(errs), '失败尝试', errs ? 'c-warn' : 'c-mute',
      okRate == null ? '—' : (errs ? '成功率 ' + okRate.toFixed(1) + '%' : '成功率 100%')) +
    usKpi(fmtMs(t.avg_latency_ms), '平均延迟', 'c-soft',
      t.avg_tokens_per_second ? '吐字 ' + fmtRate(t.avg_tokens_per_second) : '无速率样本') +
    usKpi(fmtCreditText(t), '实测积分', 'c-warn',
      t.credits_measured ? '账号已用额度差值（上游真值，含其他客户端消耗）' : '还没有额度采样（额度查询每 5 分钟一次）') +
    usKpi(cacheKpiValue(t), '缓存命中', 'c-soft', cacheKpiSub(t)));

  // 卡片、明细表与时序图全部按所选窗口统计（切窗口数字随之变化）。
  const win = usHours === '0' ? '全部历史' : '近 ' + usHours + ' 小时'
    + (usHours === '168' ? '（7 天）' : usHours === '720' ? '（30 天）' : '');
  const note = win + ' · ' + fmtNum(usageData.buckets) + ' 个分桶' +
    (usageData.since ? ' · 数据自 ' + String(usageData.since).replace('T', ' ') : '') +
    (usageData.file_bytes ? ' · 文件 ' + (usageData.file_bytes / 1024).toFixed(1) + ' KB' : '');
  setText($('usNote'), note);
  $('usNote').title = note; // 窄屏单行截断时靠悬停看全

  renderUsageDim();

  // 按小时：同一份 series（窗口与卡片一致），列口径与 WB 的「按小时」一致（TRAE 无逐请求积分）。
  const series = usageData.series || [];
  if (series.length) {
    // 时段标签走 usagePointTime（图表同一套）：直接塞分桶键会显示成 "2026-10-03T14"。
    setHTML($('usSeriesBody'), series.map(p => usRow(
      (usagePointTime(p.t) || {}).label || p.t, p.scope === 'day' ? '日' : '小时', p)).join(''));
  } else usEmpty($('usSeriesBody'), 9, '这个窗口内还没有调用');
  setText($('usSeriesNote'), usHours === '0' ? '全部历史（含折叠日桶）' : '按小时分片');
  renderUsageChart(series);
}

async function loadUsage(quiet) {
  if (quiet && busy.usage) return; // 上一轮没回来就跳过这一轮（手动刷新不受限）
  busy.usage++;
  try {
    const d = await api('usage?hours=' + encodeURIComponent(usHours));
    renderUsage(d);
  } catch (e) {
    if (!quiet) toast('读取用量失败：' + e.message, 'err');
  } finally { busy.usage--; }
}

/* ── 配置 ─────────────────────────────────────────────────────────── */
const CFG_MAP = {
  // 服务
  listen: ['listen'], auth_dir: ['auth_dir'], state_file: ['state_file'],
  // 排程（时点/开关/余额周期全部热生效）
  checkin_hours: ['schedule', 'checkin_hours'], keepalive_hours: ['schedule', 'keepalive_hours'],
  checkin_enabled: ['schedule', 'checkin_enabled'], keepalive_enabled: ['schedule', 'keepalive_enabled'],
  balance_refresh_enabled: ['schedule', 'balance_refresh_enabled'],
  balance_refresh_minutes: ['schedule', 'balance_refresh_minutes'],
  // 冷却与熔断
  plan_credit: ['cooldown', 'plan_credit'], soft_rate: ['cooldown', 'soft_rate'],
  soft_rate_max: ['cooldown', 'soft_rate_max'],
  breaker_threshold: ['pool', 'breaker_threshold'], breaker_cooldown: ['pool', 'breaker_cooldown'],
  breaker_cooldown_max: ['pool', 'breaker_cooldown_max'],
  degrade_threshold: ['pool', 'degrade_threshold'], degrade_cooldown: ['pool', 'degrade_cooldown'],
  degrade_cooldown_max: ['pool', 'degrade_cooldown_max'],
  // 选号
  max_in_flight: ['pool', 'max_in_flight'], idle_weight_per_hour: ['pool', 'idle_weight_per_hour'],
  idle_weight_max: ['pool', 'idle_weight_max'], expiring_soon: ['pool', 'expiring_soon'],
  // 日志
  request_client_info: ['logging', 'request_client_info'],
  // 会话粘性 / 提示词 / 上游
  session_sticky_enabled: ['session_sticky', 'enabled'], session_sticky_ttl: ['session_sticky', 'ttl'],
  session_sticky_gc_interval: ['session_sticky', 'gc_interval'],
  prompt_mode: ['prompt', 'mode'], prompt_text: ['prompt', 'text'],
  default_model: ['default_model'], timeout_seconds: ['upstream', 'timeout_seconds'],
  api_key: ['api_key'],
  header_timeout_seconds: ['upstream', 'header_timeout_seconds'],
  idle_timeout_seconds: ['upstream', 'idle_timeout_seconds'],
  user_agent: ['upstream', 'user_agent'], client_version: ['upstream', 'client_version'],
  client_id: ['upstream', 'client_id'],
  // 域名自动跟进 / 基址钉死 / Max 出站面（全部热生效，保存即改）
  host_discovery: ['upstream', 'host_discovery'], host_discovery_hours: ['upstream', 'host_discovery_hours'],
  agent_host: ['upstream', 'agent_host'], agent_host_intl: ['upstream', 'agent_host_intl'],
  max_function: ['upstream', 'max_function'],
};
// ARRAY_FIELDS 逗号分隔提交成 JSON 数组（后端是 []int）；BOOL_FIELDS 用 select 的
// "true"/"false" 提交成 JSON 布尔——直接把字符串塞进 json 会让后端 Unmarshal 失败。
const ARRAY_FIELDS = ['checkin_hours', 'keepalive_hours'];
const BOOL_FIELDS = ['checkin_enabled', 'keepalive_enabled', 'balance_refresh_enabled', 'session_sticky_enabled',
  'host_discovery'];
function dig(obj, path) { return path.reduce((o, k) => (o == null ? undefined : o[k]), obj); }
function put(obj, path, val) {
  let o = obj;
  for (let i = 0; i < path.length - 1; i++) {
    if (typeof o[path[i]] !== 'object' || o[path[i]] === null) o[path[i]] = {};
    o = o[path[i]];
  }
  o[path[path.length - 1]] = val;
}
/* Go 时长字段即时校验：非空必须是 ParseDuration 语法（30m / 2h / 600s / 1h30m）。
   与后端 config.go normalize() 的 time.ParseDuration 同口径，脏值就地标红，
   不再等到保存被拒。 */
const DURATION_RE = /^(\d+(\.\d+)?(ns|us|µs|ms|s|m|h))+$/;
const DURATION_FIELDS = ['plan_credit', 'soft_rate', 'soft_rate_max', 'breaker_cooldown',
  'breaker_cooldown_max', 'degrade_cooldown', 'degrade_cooldown_max',
  'session_sticky_ttl', 'session_sticky_gc_interval', 'expiring_soon'];
const DURATION_TIP = '格式应为 Go 时长：30m / 2h / 600s / 1h30m';
// promptCount 提示词正文字数提示：空着说明会回落到内置默认，有内容时报字数。
// 用 Array.from 数，中文按字算而不是按 UTF-16 码元算。
function promptCount() {
  const ta = $('cfgForm').elements['prompt_text'];
  const el = $('promptCount');
  if (!ta || !el) return;
  const n = Array.from(ta.value.trim()).length;
  el.textContent = n ? n + ' 字' : '留空 = 内置默认';
}

function markDurationFields() {
  for (const name of DURATION_FIELDS) {
    const el = $('cfgForm').elements[name];
    if (!el) continue;
    const v = el.value.trim();
    const bad = v !== '' && !DURATION_RE.test(v);
    el.classList.toggle('invalid', bad);
    el.title = bad ? DURATION_TIP : '';
  }
}

async function loadConfig() {
  try {
    const d = await api('config');
    cfgLoaded = d.config;
    $('cfgPath').textContent = d.path || '';
    const f = $('cfgForm');
    for (const [name, path] of Object.entries(CFG_MAP)) {
      const el = f.elements[name];
      if (!el) continue;
      const v = dig(cfgLoaded, path);
      if (el.type === 'checkbox') el.checked = !!v;
      else if (Array.isArray(v)) el.value = v.join(', ');
      else if (BOOL_FIELDS.includes(name)) el.value = v ? 'true' : 'false';
      else el.value = v == null ? '' : v;
    }
    markDurationFields();
    promptCount();
    $('cfgNote').textContent = '';
  } catch (e) { toast('读取配置失败：' + e.message, 'err'); }
}
function collectConfig() {
  const f = $('cfgForm');
  for (const [name, path] of Object.entries(CFG_MAP)) {
    const el = f.elements[name];
    if (!el) continue;
    // 复选框必须按 checked 提交（照 WB 面板）：el.value 恒为 "on"，用值判断会把「勾上」
    // 也写成 false；而且不勾时 value 非空，会绕过下面「空 = 沿用现值」的判断，
    // 于是开关永远存成 false —— 这正是 TRAE 原先没有 checkbox 分支时的坑。
    if (el.type === 'checkbox') { put(cfgLoaded, path, !!el.checked); continue; }
    const raw = el.value.trim();
    // api_key 例外：空也要提交（清空 = 关鉴权）；其他字段留空表示"沿用现值"。
    if (name === 'api_key') { put(cfgLoaded, path, raw); continue; }
    // prompt_text 同理：清空要能真的存成空串，否则 normalizePrompt 看不到「空」，
    // 用户想退回内置默认时怎么删都删不掉。
    if (name === 'prompt_text') { put(cfgLoaded, path, raw); continue; }
    if (raw === '') continue;                       // 空 = 沿用现值
    if (ARRAY_FIELDS.includes(name)) {
      put(cfgLoaded, path, raw.split(/[,，\s]+/).filter(Boolean).map(Number));
    } else if (BOOL_FIELDS.includes(name)) {
      put(cfgLoaded, path, raw === 'true');
    } else {
      put(cfgLoaded, path, el.type === 'number' ? Number(raw) : raw);
    }
  }
  return cfgLoaded;
}

/* ── 积分构成 ─────────────────────────────────────────────────────── */
/* 一个账号的余额是若干积分包之和。包按来源命名（老用户福利 / 每月登录赠送 / 签到奖励…），
   面额从 100 到 4000 不等、按次发放，且各自带到期时间。所以只看聚合值看不出「余额为什么
   差这么多」——差别只在包里。这里把逐包明细摊开，并给每个来源一个稳定配色，跨账号对比
   时同色即同类。取数走 /panel/api/packages（逐账号实时查上游）。 */

// 数字格式化：积分/token 通用紧凑写法（1.2k / 3.4M）。
function fmtTok(n) {
  n = Number(n || 0);
  if (n >= 1e9) return (n / 1e9).toFixed(2) + 'B';
  if (n >= 1e6) return (n / 1e6).toFixed(2) + 'M';
  if (n >= 1e3) return (n / 1e3).toFixed(1) + 'k';
  return String(n);
}

const PK_COLORS = ['#4f8cff', '#25b08b', '#e8a33d', '#c96bd6', '#e2607a',
  '#5aa9e6', '#8fbf3f', '#b58b5a', '#7d8fa8', '#d4785c'];
const PK_ACCOUNT_COLORS = ['#4f8cff', '#25b08b', '#e8a33d', '#c96bd6',
  '#e2607a', '#20a4a4', '#8fbf3f', '#d4785c',
  '#7c83db', '#c48a2f', '#b45f8c', '#5aa9e6'];
const PK_DAY_MS = 24 * 3600 * 1000;

function pkColor(i) { return PK_COLORS[i % PK_COLORS.length]; }

// pkAccountColorMap 按 UID 稳定分配颜色：排序后分配，账号刷新/重排不会换色。
function pkAccountColorMap(list) {
  const uids = (list || []).filter(a => a && !a.error && a.uid).map(a => String(a.uid)).sort();
  const colors = new Map();
  uids.forEach((uid, i) => colors.set(uid, PK_ACCOUNT_COLORS[i % PK_ACCOUNT_COLORS.length]));
  return colors;
}

/* pkBySource 把包按来源归并，得到「来源 → 面额/余额/个数」。这是对比的关键视图：
   两个号的差异一定体现在某几个来源的面额上。分组键带 group，避免同名不同类被并成一类。

   口径感知：美元包用 pkSize/pkRemain 取数累加到同一组字段，**不混进积分字段**
   （一个账号的包必然同口径，币种由账号决定，所以不会出现混币种的聚合）。 */
function pkBySource(packs) {
  const m = new Map();
  for (const p of packs || []) {
    const k = (p.group || '') + '|' + (p.name || '(未命名)');
    const e = m.get(k) || {
      key: k, name: p.name || p.group || '(未命名)', n: 0,
      unit: p.unit || 'credit',
      remain: 0, size: 0, used: 0, minExpire: 0, minStart: 0,
    };
    e.n += 1;
    e.remain += pkRemain(p);
    e.size += pkSize(p);
    e.used += Number(pkIsUSD(p) ? (p.used_usd || 0) : (p.used || 0));
    const ex = Number(p.expire || 0);
    if (ex > 0 && (!e.minExpire || ex < e.minExpire)) e.minExpire = ex;
    const st = Number(p.start || 0);
    if (st > 0 && (!e.minStart || st < e.minStart)) e.minStart = st;
    m.set(k, e);
  }
  return [...m.values()].sort((a, b) => b.size - a.size);
}

// pkExpiryMs 包到期毫秒时间戳：到期分布与明细排序共用这一份。0 = 上游没给到期，返回 null（不猜）。
function pkExpiryMs(p) {
  const s = Number(p && p.expire);
  return Number.isFinite(s) && s > 0 ? s * 1000 : null;
}

// pkCreditOpacity 越临近到期越不透明（urgency 可视化）。
function pkCreditOpacity(days) {
  if (days == null || !Number.isFinite(Number(days))) return 1;
  return 0.25 + 0.75 * Math.max(0, Math.min(29, Number(days) - 1)) / 29;
}

function pkExpiryText(expiresAt) {
  if (!expiresAt) return '无到期时间';
  const diff = expiresAt - Date.now();
  if (diff <= 0) return '已到期';
  const minutes = Math.max(1, Math.ceil(diff / 60000));
  if (minutes < 60) return '剩余 ' + minutes + ' 分钟';
  const hours = Math.ceil(diff / 3600000);
  if (hours < 24) return '剩余 ' + hours + ' 小时';
  return '剩余 ' + Math.ceil(diff / PK_DAY_MS) + ' 天';
}

function pkExpiryDateTime(expiresAt) {
  if (!expiresAt) return '—';
  return new Date(expiresAt).toLocaleString('zh-CN', {
    timeZone: 'Asia/Shanghai', hour12: false,
    year: 'numeric', month: '2-digit', day: '2-digit',
    hour: '2-digit', minute: '2-digit',
  });
}

// pkAccountSegments 账号内先按总余额约束逐包金额（上游可能重复记录），再按到期时间排序。
//
// 只做**积分**口径：到期分布图是按包面额加总画出来的，把美元数加进去会得到一个
// 既不是积分也不是美元的假和。美元账号直接返回空数组，由 summarizeCreditDays 单列计数。
function pkAccountSegments(a, now) {
  if (isUSD(a)) return [];
  let balance = Math.max(0, Number(a.remain || 0));
  const out = [];
  for (const p of a.packages || []) {
    const remain = Number(p.remain || 0);
    if (!Number.isFinite(remain) || remain <= 0 || balance <= 0) continue;
    const amount = Math.min(balance, remain);
    const expiresAt = pkExpiryMs(p);
    out.push({
      amount,
      expiresAt,
      days: expiresAt == null ? null : Math.max(0, Math.ceil((expiresAt - now) / PK_DAY_MS)),
      source: p.name || '积分',
      uid: String(a.uid || ''),
      accountName: a.nickname || String(a.uid || '').slice(0, 8) || '未命名账号',
    });
    balance -= amount;
  }
  return out.sort((x, y) => {
    if (x.expiresAt == null && y.expiresAt != null) return 1;
    if (x.expiresAt != null && y.expiresAt == null) return -1;
    return (x.expiresAt || 0) - (y.expiresAt || 0);
  });
}

// summarizeCreditDays 按精确剩余天数逐行聚合；无有效到期时间的余额不进图，也不猜到期日。
function summarizeCreditDays(list, now) {
  const buckets = new Map();
  let unavailable = 0;
  let usdCount = 0;
  for (const a of list || []) {
    // 美元账号不进积分图，也不算「未获取余额」——它的余额是拿到了，只是不是积分。
    if (isUSD(a)) { usdCount++; continue; }
    if (a.error || !Number.isFinite(Number(a.remain))) { unavailable++; continue; }
    for (const segment of pkAccountSegments(a, now)) {
      if (segment.days == null) continue;
      let row = buckets.get(segment.days);
      if (!row) { row = { days: segment.days, credits: 0, segments: [] }; buckets.set(segment.days, row); }
      row.credits += segment.amount;
      row.segments.push(segment);
    }
  }
  const rows = [...buckets.values()].sort((a, b) => a.days - b.days);
  for (const row of rows) {
    row.segments.sort((a, b) =>
      (a.expiresAt || Infinity) - (b.expiresAt || Infinity) ||
      a.accountName.localeCompare(b.accountName) ||
      a.source.localeCompare(b.source));
  }
  return { rows, accountCount: (list || []).length, unavailable, usdCount };
}

function renderExpiryDistribution(list, now) {
  const summary = summarizeCreditDays(list, now);
  const colors = pkAccountColorMap(list);
  const rows = summary.rows.map(row => {
    const total = row.credits || 1;
    const nodes = row.segments.map(segment => {
      const color = colors.get(segment.uid) || 'var(--accent)';
      const title = segment.source + '\n' + fmtTok(segment.amount) + ' 积分\n到期时间 ' +
        pkExpiryDateTime(segment.expiresAt) + '（' + pkExpiryText(segment.expiresAt) + '）\n' +
        segment.accountName;
      return '<span class="pk-expiry-seg" style="--seg-color:' + color +
        ';opacity:' + pkCreditOpacity(segment.days).toFixed(5) +
        ';flex:' + Math.max(0.008, segment.amount / total).toFixed(4) +
        ' 1 0" title="' + esc(title) + '" aria-label="' + esc(title) + '"></span>';
    }).join('');
    return '<div class="pk-expiry-row"><span>' + esc(row.days === 0 ? '已到期' : row.days + ' 天') +
      '</span><div class="pk-expiry-track">' + nodes + '</div><b>' + esc(fmtTok(row.credits)) +
      '</b></div>';
  }).join('');
  const foot = summary.accountCount + ' 个账号' +
    (summary.unavailable ? ' · ' + summary.unavailable + ' 个未获取余额' : '') +
    (summary.usdCount ? ' · ' + summary.usdCount + ' 个国际账号按美元计费，不计入本图（见逐包明细）' : '');
  const legend = (list || []).filter(a =>
    a && !a.error && a.uid && pkAccountSegments(a, now).some(s => s.days != null)
  ).map(a => '<span><i style="background:' + (colors.get(String(a.uid)) || 'var(--accent)') +
    '"></i>' + esc(a.nickname || String(a.uid).slice(0, 8)) + '</span>').join('');
  const hdr = '<div class="pk-expiry-hdr"><span>剩余天数</span><span style="text-align:center">各账号该批剩余</span><b>剩余积分</b></div>';
  $('pkExpiry').innerHTML = (rows
    ? hdr + '<div class="pk-expiry-chart">' + rows + '</div>'
    : '<div class="pk-expiry-empty">暂无可汇总积分</div>') +
    (legend ? '<div class="pk-expiry-legend">' + legend + '</div>' : '') +
    '<div class="pk-expiry-foot">' + esc(foot) + '</div>';
}

// pkDetailCompare 单账号逐包明细排序：到期时间升序，同一到期按面额降序。
function pkDetailCompare(a, b) {
  const sizeOf = p => { const n = pkSize(p); return Number.isFinite(n) ? n : 0; };
  const ea = pkExpiryMs(a), eb = pkExpiryMs(b);
  if (ea == null && eb != null) return 1;
  if (ea != null && eb == null) return -1;
  if (ea != null && eb != null && ea !== eb) return ea - eb;
  return sizeOf(b) - sizeOf(a);
}

// pkDetailGroups 正余额包先按到期时间挑默认展示项，其余正余额包与已用完包分别折叠。
const PK_DEFAULT_DETAIL_LIMIT = 5;
// ── 额度包的口径读取 ──
// 包数组来自 /panel/api/packages：国内包填 remain/used/size（积分），国际包填
// remain_usd/used_usd/limit_usd（美元）。各取各的，绝不互相兜底——把 0 当值会让
// 国际包被判成「已用完」，把美元当积分会让数字失去意义。
function pkIsUSD(p) { return !!(p && p.unit === 'usd'); }
function pkRemain(p) { return Number(pkIsUSD(p) ? (p.remain_usd || 0) : (p.remain || 0)); }
function pkSize(p) { return Number(pkIsUSD(p) ? (p.limit_usd || 0) : (p.size || 0)); }
function pkAmount(p, v) { return pkIsUSD(p) ? fmtUSD(v) : fmtTok(v); }

function pkDetailGroups(packs, limit) {
  const active = [], used = [];
  let usedSize = 0, restSize = 0, restRemain = 0;
  for (const p of packs || []) {
    if (pkRemain(p) > 0) { active.push(p); continue; }
    used.push(p);
    const size = pkSize(p);
    if (Number.isFinite(size)) usedSize += size;
  }
  active.sort(pkDetailCompare);
  used.sort(pkDetailCompare);
  const n = Number.isFinite(Number(limit)) && Number(limit) > 0 ? Math.floor(Number(limit)) : PK_DEFAULT_DETAIL_LIMIT;
  const visible = active.slice(0, n);
  const rest = active.slice(visible.length);
  for (const p of rest) {
    restSize += pkSize(p);
    restRemain += pkRemain(p);
  }
  return { visible, rest, used, restSize, restRemain, usedSize };
}

function renderPackages(d) {
  const list = (d.accounts || []);
  const now = Date.now();
  renderExpiryDistribution(list, now);
  if (!list.length) {
    $('pkSummary').innerHTML = '<div class="empty">没有账号</div>';
    $('pkDetail').innerHTML = '';
    $('pkNote').textContent = '—';
    return;
  }

  // 包名 → 稳定色号（跨账号一致，方便肉眼对齐）
  const names = [];
  for (const a of list) for (const s of pkBySource(a.packages || [])) {
    if (!names.includes(s.key)) names.push(s.key);
  }
  const sizeOf = n => Math.max(0, ...list.map(a => {
    const f = pkBySource(a.packages || []).find(s => s.key === n);
    return f ? f.size : 0;
  }));
  names.sort((x, y) => sizeOf(y) - sizeOf(x));
  const colorOf = n => pkColor(names.indexOf(n));

  // 「占最高 N%」只在同口径内比较：美元数与积分数不可比，所以按口径各算一个基准
  // （选号本来也是按 realm 分组的，同组内单位必然一致）。
  const maxRemainOf = usd => Math.max(1, ...list
    .filter(a => !a.error && isUSD(a) === usd)
    .map(a => (usd ? usdRemain(a) : Number(a.remain || 0))));

  $('pkSummary').innerHTML = list.map(a => {
    if (a.error) {
      return '<div class="pk-card"><div class="who"><span class="nm">' +
        esc(a.nickname || String(a.uid || '').slice(0, 8)) + '</span>' +
        '<span class="realm">' + esc(a.realm || '') + '</span></div>' +
        '<div class="err">查询失败：' + esc(a.error) + '</div></div>';
    }
    const usd = isUSD(a);
    const srcs = pkBySource(a.packages || []);
    // 美元号的面额/剩余都是小数，格式与合计口径都要跟着换
    const money = v => (usd ? fmtUSD(v) : fmtTok(v));
    const total = Math.max(usd ? 0.000001 : 1, usd ? Number(a.limit_usd || 0) : Number(a.size || 0));
    // 构成条：按各来源的**面额**占比（美元号在 cut 之后才是 0，见 pkSize 的说明）
    const bar = srcs.map(s =>
      '<i style="width:' + (Math.min(100, s.size / total * 100)).toFixed(2) + '%;background:' +
      colorOf(s.key) + '" title="' + esc(s.name) + ' ' + money(s.size) + '"></i>').join('');
    const legend = srcs.map(s =>
      '<span><i style="background:' + colorOf(s.key) + '"></i>' +
      esc(s.name) + ' x' + s.n + ' · ' + money(s.size) + '</span>').join('');
    // 主数字 = 剩余；副行按口径给各自有意义的那个数
    const remainVal = usd ? usdRemain(a) : Number(a.remain || 0);
    const totalVal = usd ? Number(a.limit_usd || 0) : Number(a.size || 0);
    const usedVal = usd ? Number(a.used_usd || 0) : Math.max(0, totalVal - remainVal);
    const usedPct = totalVal > 0 ? (usedVal / totalVal * 100) : null;
    const maxRemain = maxRemainOf(usd);
    const sub = usd
      ? '共 ' + money(totalVal) + ' · ' + (a.packages || []).length + ' 个包 · 已用 ' +
        (usedPct == null ? '—' : usedPct.toFixed(usedPct < 1 ? 2 : 1) + '%')
      : '共 ' + money(totalVal) + ' · ' + (a.packages || []).length +
        ' 个包 · 占最高 ' + (remainVal / maxRemain * 100).toFixed(0) + '%';
    return '<div class="pk-card">' +
      '<div class="who"><span class="nm">' + esc(a.nickname || String(a.uid || '').slice(0, 8)) + '</span>' +
      '<span class="realm">' + esc(a.realm || '') + (usd ? ' · 按量计费' : '') + '</span></div>' +
      '<div class="big">' + money(remainVal) + '</div>' +
      '<div class="sub">' + sub + '</div>' +
      '<div class="mixbar">' + bar + '</div>' +
      '<div class="pk-legend">' + legend + '</div>' +
      '</div>';
  }).join('');

  $('pkNote').textContent = list.length + ' 个账号 · 实时查询上游';

  // 逐包明细：每个账号一个表，包的**面额**列是重点
  $('pkDetail').innerHTML = list.map(a => {
    if (a.error) return '';
    const groups = pkDetailGroups(a.packages || [], PK_DEFAULT_DETAIL_LIMIT);
    const rowOf = (p, rowGroup) => {
      const k = (p.group || '') + '|' + (p.name || '(未命名)');
      const sub = p.group && p.group !== p.name ? p.group : '';
      const usd = pkIsUSD(p);
      return '<tr' + (rowGroup ? ' class="pk-hidden-row" data-pk-row="' + rowGroup + '" hidden' : '') +
        '><td class="mark" aria-hidden="true"><i style="background:' + colorOf(k) + '"></i></td>' +
        '<td>' + esc(p.name || p.group || '(未命名)') +
        (sub ? '<div class="note">' + esc(sub) + '</div>' : '') + '</td>' +
        '<td class="num">' + pkAmount(p, pkSize(p)) + '</td>' +
        '<td class="num">' + pkAmount(p, pkRemain(p)) + '</td>' +
        '<td class="num">' + pkAmount(p, usd ? (p.used_usd || 0) : (p.used || 0)) + '</td>' +
        '<td class="num">' + (p.start ? esc(pkExpiryDateTime(Number(p.start) * 1000).slice(0, 10)) : '—') + '</td>' +
        '<td class="num">' + (p.expire ? esc(pkExpiryDateTime(Number(p.expire) * 1000).slice(0, 10)) : '—') + '</td>' +
        '</tr>';
    };
    const groupSummary = (group, label, count, size, remain) =>
      '<tr class="pk-group-summary"><td colspan="7"><button type="button" class="pk-group-toggle"' +
      ' data-pk-group="' + group + '" data-count="' + count + '" data-size="' + size +
      '" data-remain="' + remain + '" data-unit="' + (isUSD(a) ? 'usd' : 'credit') +
      '" aria-expanded="false">' + label + '，展开</button></td></tr>';
    const anyUSD = (a.packages || []).some(pkIsUSD);
    const amt = v => (anyUSD ? fmtUSD(v) : fmtTok(v));
    const rows = groups.visible.map(p => rowOf(p, '')).join('');
    const restSummary = groups.rest.length
      ? groupSummary('rest', '其余未用完 ' + groups.rest.length + ' 个包（面额合计 ' +
        amt(groups.restSize) + ' · 剩余 ' + amt(groups.restRemain) + '）',
        groups.rest.length, groups.restSize, groups.restRemain) +
      groups.rest.map(p => rowOf(p, 'rest')).join('')
      : '';
    const usedSummary = groups.used.length
      ? groupSummary('used', '已用完 ' + groups.used.length + ' 个包（面额合计 ' +
        amt(groups.usedSize) + '）', groups.used.length, groups.usedSize, 0) +
      groups.used.map(p => rowOf(p, 'used')).join('')
      : '';
    // 余额汇总按账号口径显示：美元号给 $已用 / $额度 + 剩余占比，积分号照旧。
    const headAmount = isUSD(a)
      ? '已用 ' + fmtUSD(a.used_usd || 0) + ' / 额度 ' + fmtUSD(a.limit_usd || 0) +
        ' · 剩余 ' + fmtUSD(usdRemain(a)) +
        (Number(a.limit_usd || 0) > 0 ? '（' + (usdRemain(a) / Number(a.limit_usd) * 100).toFixed(1) + '%）' : '')
      : '余额 ' + fmtTok(a.remain) + ' / 总额 ' + fmtTok(a.size);
    return '<div class="box"><header><h3>' +
      esc(a.nickname || String(a.uid || '').slice(0, 8)) + ' · ' + esc(a.realm || '') +
      (isUSD(a) ? ' · 按量计费(美元)' : '') +
      '</h3><span class="grow"></span><span class="note">' + headAmount +
      ' · 可用 ' + (groups.visible.length + groups.rest.length) + ' 个包' +
      (groups.used.length ? ' / 已用完 ' + groups.used.length + ' 个' : '') +
      ' · 默认展示最早到期 ' + PK_DEFAULT_DETAIL_LIMIT + ' 条</span>' +
      '</header><div class="tbl-wrap"><table class="acc"><thead><tr>' +
      '<th class="mark" aria-hidden="true"></th><th>包名 / 来源</th>' +
      '<th class="num">面额</th><th class="num">剩余</th><th class="num">已用</th>' +
      '<th class="num">发放</th><th class="num">到期</th>' +
      '</tr></thead><tbody>' + rows + restSummary + usedSummary + '</tbody></table></div></div>';
  }).join('');
}

async function loadPackages() {
  $('pkSummary').innerHTML = '<div class="empty">查询中…（逐账号向上游实时查询）</div>';
  $('pkDetail').innerHTML = '';
  $('pkExpiry').innerHTML = '<div class="pk-expiry-empty">查询中…</div>';
  try {
    const d = await api('packages');
    renderPackages(d);
  } catch (e) {
    $('pkSummary').innerHTML = '<div class="empty">读取失败：' + esc(e.message) + '</div>';
    $('pkExpiry').innerHTML = '<div class="pk-expiry-empty">读取失败：' + esc(e.message) + '</div>';
  }
}

/* ── 添加账号（凭证直加：Token 是主凭证，不换票）───────────────────── */
// 与参考项目 src/auth.py:1760 add_account 同一口径：粘一串 cloudIdeJwt 就能落盘进池，
// refreshToken 有就存、没有也照加。原来这里只有「换票」一条路（login/refresh 拿 RT 去
// ExchangeToken），那批 refreshToken 早已轮换失效的号因此一个都加不进来——所以换成直加。
let addRealm = 'cn';
let addTab = 'token';

// syncAddBtn 一屏只有一个主按钮，文案/可用性跟着 tab 与当前状态走：
// token=加入账号；browser=用回调加入（要先拿到 loginID）；import=开始导入（要先解析出账号）。
function syncAddBtn() {
  const btn = $('btnAddFinish');
  const hint = $('addFootHint');
  if (addTab === 'token') {
    btn.textContent = '加入账号';
    btn.disabled = false;
    if (hint) hint.textContent = '粘贴 Token 即可加入，无需换票';
  } else if (addTab === 'browser') {
    btn.textContent = '用回调加入';
    btn.disabled = !loginID;
    if (hint) hint.textContent = loginID ? '拿到回调链接后贴进来，同样不换票' : '正在取授权链接…';
  } else {
    btn.textContent = impParsing ? '解析中…' : '开始导入';
    btn.disabled = impParsing || impCount === 0;
    if (hint) hint.textContent = impCount ? impCount + ' 个账号待确认导入' : '支持四种备份格式，可多选文件或直接粘贴';
  }
}

function switchAddTab(tab) {
  addTab = tab;
  document.querySelectorAll('#addTabs .tab').forEach(b => b.classList.toggle('on', b.dataset.tab === tab));
  $('addTabToken').hidden = tab !== 'token';
  $('addTabBrowser').hidden = tab !== 'browser';
  $('addTabImport').hidden = tab !== 'import';
  syncAddBtn();
  // 浏览器授权那条要先拿到授权链接（loginID）才有得提交；导入面板先绑好拖放。
  if (tab === 'browser') startBrowserLogin();
  if (tab === 'import') bindImportDrop();
}

// openAdd(tab) 带 tab 参数：加号菜单/「导入凭证」按钮直接落在对应 tab，
// 不用先加号再切页。导入 tab 还要把上一次的预览清掉。
function openAdd(tab) {
  loginID = '';
  $('addToken').value = '';
  $('addRefreshToken').value = '';
  $('addUserId').value = '';
  $('addLabel').value = '';
  $('callback').value = '';
  $('addErr').hidden = true;
  $('addUrl').textContent = '';
  $('btnCopyUrl').hidden = true;
  $('btnOpenUrl').hidden = true;
  $('addLoad').hidden = true;
  $('addReady').hidden = true;
  resetImport();
  switchAddTab(tab === 'import' ? 'import' : 'token');
  $('addVeil').classList.add('on');
  if (addTab === 'token') $('addToken').focus();
}

// startBrowserLogin 懒加载：只有切到「浏览器授权」tab 才去要授权链接，
// 走凭证直加的人不必吃一次无谓的上游请求（失败还会顶一条报错出来）。
function startBrowserLogin() {
  if (loginID) return;
  $('addLoad').hidden = false;
  $('addReady').hidden = true;
  $('addErr').hidden = true;
  api('login/start', { method: 'POST', body: JSON.stringify({ realm: addRealm }) }).then(d => {
    loginID = d.id;
    $('addUrl').textContent = d.url;
    $('addUrl').title = d.url; // 单行截断，悬停看全
    $('addLoad').hidden = true;
    $('addReady').hidden = false;
    $('btnCopyUrl').hidden = false;
    $('btnOpenUrl').hidden = false;
    switchAddTab(addTab); // loginID 到手，主按钮按 tab 放出来
  }).catch(e => {
    $('addLoad').hidden = true;
    $('addErr').hidden = false;
    $('addErr').textContent = e.message;
  });
}

function addErr(msg) {
  $('addErr').hidden = false;
  $('addErr').textContent = msg;
}

function addDone(d) {
  // 加完立刻关弹窗：成功提示交给 toast（弹窗关了也看得见），省一次「关闭」点击。
  toast('已加入：' + (d.nickname || d.uid), 'ok');
  $('addVeil').classList.remove('on');
  loadOverview(true);
}

// addByToken 凭证直加：一条 POST /panel/api/accounts/add，后端落盘 + 进池，全程不换票。
async function addByToken() {
  const token = $('addToken').value.trim();
  if (!token) { toast('先粘贴 Token（cloudIdeJwt，eyJ 开头的那一长串）', 'err'); $('addToken').focus(); return; }
  const btn = $('btnAddFinish');
  btn.disabled = true;
  try {
    const d = await api('accounts/add', {
      method: 'POST',
      body: JSON.stringify({
        token,
        refreshToken: $('addRefreshToken').value.trim(),
        userId: $('addUserId').value.trim(),
        clientId: $('addClientId').value.trim(),
        label: $('addLabel').value.trim(),
        realm: addRealm,
      }),
    });
    addDone(d);
  } catch (e) {
    addErr(e.message);
  } finally { btn.disabled = false; }
}

// finishAdd 浏览器授权收尾：把回调里的 userJwt.Token 交上去，后端同样直接落盘（不换票）。
async function finishAdd() {
  if (!loginID) { addErr('授权链接还没拿到，稍等或重开弹窗'); return; }
  const cb = $('callback').value.trim();
  if (!cb) { toast('先粘贴登录后的回调地址', 'err'); $('callback').focus(); return; }
  const btn = $('btnAddFinish');
  btn.disabled = true;
  try {
    const d = await api('login/finish', {
      method: 'POST',
      body: JSON.stringify({ id: loginID, callback: cb }),
    });
    addDone(d);
  } catch (e) {
    addErr(e.message);
  } finally { btn.disabled = false; }
}

/* ── 启动 ─────────────────────────────────────────────────────────── */
function start() {
  ready = true;
  go(view);                              // 认证已通过，加载当前视图
  if (refTimer) clearInterval(refTimer);
  refTimer = setInterval(() => {
    if (document.hidden) return;
    if (view === 'accounts') loadOverview(true);
    if (view === 'usage') loadUsage(true);
    if (view === 'logs') loadLogs(true);
  }, 5000);
}

function boot() {
  applyTheme();

  $('btnTheme').onclick = () => {
    theme = effTheme() === 'light' ? 'dark' : 'light';
    localStorage.setItem(LS_THEME, theme);
    applyTheme();
  };
  $('btnRefresh').onclick = () => {
    if (view === 'accounts') loadOverview();
    if (view === 'models') loadModels();
    if (view === 'usage') loadUsage();
    if (view === 'packages') loadPackages();
    if (view === 'config') loadConfig();
    if (view === 'logs') loadLogs();
  };
  $('btnAdd').onclick = () => openAdd('token');
  // 登出：API-key 门没有服务端半边（withAuth 只是 Bearer 比对，无会话/无 cookie），
  // 所以「登出」就是本浏览器不再保留密钥——清掉 + 重载（重载同时清掉 5s 轮询与已渲染的行）。
  $('btnLogout').onclick = () => {
    if (!confirm('登出将清除本浏览器保存的密钥；持有密钥的人仍可调用接口。确认登出？')) return;
    clearKey();
    location.reload();
  };
  document.querySelectorAll('#addTabs .tab').forEach(b => {
    b.onclick = () => switchAddTab(b.dataset.tab);
  });
  // 换地区只影响「这次往哪儿加」：国内号打 api.trae.cn，国际号打 api-sg-central.trae.ai。
  // 不要重开弹窗——那会把已经粘进去的 Token 清空（老版本就是这么坑的）。
  document.querySelectorAll('#addVeil input[name="addRealm"]').forEach(r => {
    r.onchange = () => {
      addRealm = r.value;
      loginID = '';
      $('addErr').hidden = true;
      if (addTab === 'browser') startBrowserLogin();
    };
  });
  const closeAdd = () => $('addVeil').classList.remove('on');
  $('btnAddClose').onclick = closeAdd;
  $('btnAddX').onclick = closeAdd;
  $('btnCopyUrl').onclick = () => {
    if (navigator.clipboard) navigator.clipboard.writeText($('addUrl').textContent).catch(() => {});
  };
  // 新标签页打开：点击是用户手势，弹窗拦截不挡；noopener 不给新页面 window.opener 句柄。
  $('btnOpenUrl').onclick = () => window.open($('addUrl').textContent, '_blank', 'noopener');
  // 一个主按钮按 tab 语义走：token=凭证直加，browser=交回调，import=开始导入。
  $('btnAddFinish').onclick = () => {
    if (addTab === 'token') addByToken();
    else if (addTab === 'browser') finishAdd();
    else runImp();
  };
  $('callback').addEventListener('keydown', e => { if (e.key === 'Enter') finishAdd(); });
  // Token 是多行长文本，Enter 要能换行；Ctrl/Cmd+Enter 直接提交。
  $('addToken').addEventListener('keydown', e => {
    if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) { e.preventDefault(); addByToken(); }
  });
  $('btnKey').onclick = submitKey;
  $('keyInput').addEventListener('keydown', e => { if (e.key === 'Enter') submitKey(); });

  document.querySelectorAll('.nav a').forEach(a => a.onclick = e => {
    e.preventDefault();
    go(a.dataset.view);
    history.replaceState(null, '', '#' + a.dataset.view);
  });

/* 签到结果如实回报：本次 +N 分（分账号列出来），已签/冷却/失败分开说。
   以前这里拿「积分包合计」冒充签到收益，签失败也像成功。 */
function checkinMsg(rs, accounts) {
  const ok = rs.filter(r => r.status === 'ok' && r.credits > 0);
  const already = rs.filter(r => r.status === 'already').length;
  if (!rs.length) {
    // 冷却中的账号会被自动签到跳过（避免对拥塞的上游连打），这不是成功也不是失败。
    const cool = (accounts || []).filter(a => a.checkin_cooling && !a.disabled).length;
    return cool ? '本次没有账号可签：' + cool + ' 个在签到冷却中，下一轮补签会再试'
      : '本次没有账号需要签到';
  }
  const total = ok.reduce((s, r) => s + (r.credits || 0), 0);
  let msg;
  if (ok.length) {
    msg = '签到完成：' + ok.map(r => (r.nickname || r.uid) + ' +' + r.credits).join('、') + '（合计 +' + total + ' 分）';
  } else if (already) {
    msg = '今天 ' + already + ' 个账号都已签过，本次没有新增积分';
  } else {
    msg = '签到完成，本次没有新增积分';
  }
  if (ok.length && already) msg += '，另有 ' + already + ' 个今天已签';
  // 活动/权益领取的结论（每天一次）：只报「哪条、什么结果」，接口没给可信到账额度。
  const grants = rs.map(r => r.grants).filter(Boolean);
  if (grants.length) msg += '｜活动：' + grants.join('；');
  return msg;
}

  $('btnCheckinAll').onclick = async () => {
    try {
      const d = await api('checkin', { method: 'POST', body: '{}' });
      toast(checkinMsg(d.checkin || [], d.accounts || []), 'ok');
    } catch (e) { toast(e.message, 'err'); }
    loadOverview(true);
  };
  $('btnBalanceAll').onclick = async () => {
    try {
      const d = await api('balance', { method: 'POST', body: '{}' });
      if (d.failed) toast('刷新完成，' + d.failed + ' 个账号失败', 'err');
      else toast('积分已刷新', 'ok');
    } catch (e) { toast(e.message, 'err'); }
    loadOverview(true);
  };
  $('btnKeepalive').onclick = async () => {
    try {
      await api('keepalive', { method: 'POST', body: '{}' });
      toast('token 已刷新（保活）', 'ok');
    } catch (e) { toast(e.message, 'err'); }
    loadOverview(true);
  };
  $('btnRotateDeviceAll').onclick = async () => {
    if (!confirm('给全部账号换一套设备指纹？签到/积分身份会变成全新的（服务端按设备重新计数）。')) return;
    try {
      const d = await api('accounts/rotate-device-all', { method: 'POST', body: '{}' });
      if (d.rotated_failed) toast('已换指纹，' + d.rotated_failed + ' 个失败（看运行日志）', 'err');
      else toast('已全部换指纹', 'ok');
    } catch (e) { toast(e.message, 'err'); }
    loadOverview(true);
  };
  /* ── 搜索 / 分页 / 多选 / 批量 / 导入导出 ── */
  // 顶部原来还有个「+▾」的二级菜单（导入 / 导出），两半挤在一个图标位上很难看，已经去掉：
  // 添加账号就是顶部那一个「添加账号」按钮，导入在账号池工具栏有独立按钮，
  // 导出是账号池工具栏的「导出」。三条入口各自独立，不需要二级菜单。


  $('accQ').oninput = () => { accQ = $('accQ').value; accPage = 1; renderAccounts(accAll); };
  const pgGo = p => { accPage = p; renderAccounts(accAll); };
  $('pgFirst').onclick = () => pgGo(1);
  $('pgPrev').onclick = () => pgGo(accPage - 1);
  $('pgNext').onclick = () => pgGo(accPage + 1);
  $('pgLast').onclick = () => pgGo(accPageRows().pages);
  $('pgSize').onchange = () => {
    accSize = Number($('pgSize').value) || 20;
    accPage = 1;
    renderAccounts(accAll);
  };
  $('btnExport').onclick = () => exportCreds(accSel.size ? Array.from(accSel) : []);
  $('accSelAll').onchange = () => {
    const on = $('accSelAll').checked;
    for (const a of accPageRows().page) {
      if (on) accSel.add(String(a.uid)); else accSel.delete(String(a.uid));
    }
    renderAccounts(accAll);
  };
  $('accBody').addEventListener('change', ev => {
    const cb = ev.target.closest('input.accag');
    if (!cb) return;
    if (cb.checked) accSel.add(String(cb.dataset.u)); else accSel.delete(String(cb.dataset.u));
    renderSelBar();
  });
  $('selBar').addEventListener('click', ev => {
    const b = ev.target.closest('button[data-b]');
    if (!b) return;
    const op = b.dataset.b;
    if (op === 'clear') { accSel.clear(); renderAccounts(accAll); return; }
    if (op === 'export') { exportCreds(Array.from(accSel)); return; }
    const uids = Array.from(accSel);
    const n = uids.length;
    const ask = op === 'remove'
      ? '移除 ' + n + ' 个账号：池状态与 auths/ 下的凭证文件都会删除，且不可恢复。确认移除？'
      : (op === 'disable' ? '禁用 ' + n + ' 个账号后它们不再参与选号，也不再签到/保活（全下线）。确认？'
        : (op === 'pause' ? '暂停 ' + n + ' 个账号的选号（签到/保活/领权益照常）？' : ''));
    runBatch(op, uids, ask);
  });
  // 导入已收进「添加账号」弹窗的第三个 tab：工具栏按钮与加号菜单都只是 openAdd('import')。
  $('btnImport').onclick = () => openAdd('import');
  // 一键勾选已禁用号：跨页把当前筛选范围内的禁用号全勾上，之后可批量启用/移除。
  $('btnPickDisabled').onclick = pickDisabled;
  // 签到状态：只读查一次（不领取、不吃额度），结果落在行上的「今日已签/未签」标记里。
  $('btnCheckinState').onclick = async () => {
    const b = $('btnCheckinState');
    b.disabled = true;
    try {
      const d = await api('checkin_status');
      checkinState = {};
      for (const r of (d.accounts || [])) checkinState[String(r.uid)] = !!r.checked_in;
      const parts = ['已签 ' + d.checked, '未签 ' + d.unchecked];
      if (d.failed) parts.push('查询失败 ' + d.failed);
      const skipped = (d.accounts || []).filter(r => r.skipped).length;
      if (skipped) parts.push('无签到接口 ' + skipped);
      $('accNote').textContent = '签到状态：' + parts.join(' · ');
    } catch (e) { toast(e.message, 'err'); }
    finally { b.disabled = false; loadOverview(true); }
  };
  $('accBody').addEventListener('click', async ev => {
    const b = ev.target.closest('button[data-a]');
    if (!b) return;
    const u = b.dataset.u, a = b.dataset.a;
    if (a === 'remove' && !confirm('移除账号将删除池状态与 auths/ 下的凭证文件，且不可恢复。确认移除？')) return;
    if (a === 'disable' && !confirm('禁用后该账号不再参与选号，且不再签到/保活（全下线）。确认禁用？')) return;
    if (a === 'pause' && !confirm('暂停选号后该账号不上对话流量，但签到/保活/领权益照常。确认暂停？')) return;
    if (a === 'unpause' && !confirm('恢复该账号的选号（立刻可被选上）？')) return;
    if (a === 'enable' && !confirm('重新启用该账号，让它立刻参与选号？')) return;
    if (a === 'rotate-device' && !confirm('换一套签到/积分设备指纹？服务端按设备记账，换号即重新计数（9074 风控时用它脱开旧标记）。')) return;
    // 凭证预览是只读 GET（服务端只回 token 前缀与长度），不走下面那条 POST 通用路径。
    if (a === 'cred') {
      try {
        const d = await api('accounts/' + encodeURIComponent(u) + '/json');
        alert('盘上这份凭证（脱敏）：\n' + JSON.stringify(d, null, 2));
      } catch (e) { toast(e.message, 'err'); }
      return;
    }
    b.disabled = true;
    try {
      const r = await api('accounts/' + encodeURIComponent(u) + '/' + a, { method: 'POST', body: '{}' });
      if (a === 'checkin') {
        let m = r.status === 'already' ? '今天已经签过了'
          : (r.earned ? '签到完成 +' + r.earned + ' 分' : '签到完成，本次没有新增积分');
        if (r.grants) m += '｜活动：' + r.grants;
        toast(m, 'ok');
      } else if (a === 'balance') {
        // 单号刷新：按账号自己的口径回报，美元号不能回一个 0 积分。
        const acc = r.account;
        toast('额度已刷新' + (acc
          ? (isUSD(acc)
            ? '，已用 ' + fmtUSD(acc.used_usd || 0) + ' / 额度 ' + fmtUSD(acc.limit_usd || 0)
            : '，积分包 ' + acc.credits + (acc.credits_total ? '/' + acc.credits_total : ''))
          : ''), 'ok');
      } else if (a === 'clear-cooldown') toast('已解除冷却', 'ok');
      else if (a === 'refresh') toast('这个号的 token 已换新' + (r.expires_at
        ? '，到期 ' + new Date(r.expires_at * 1000).toLocaleString() : ''), 'ok');
      else if (a === 'rotate-device') toast('已换设备指纹' + (r.device_id ? '：' + r.device_id : ''), 'ok');
      else if (a === 'disable') toast('已禁用', 'ok');
      else if (a === 'enable') toast('已启用', 'ok');
      else if (a === 'pause') toast('已暂停选号（签到照常）', 'ok');
      else if (a === 'unpause') toast('已恢复选号', 'ok');
      else toast('已移除', 'ok');
    } catch (e) { toast(e.message, 'err'); }
    finally { b.disabled = false; loadOverview(true); }
  });

  $('btnModels').onclick = loadModels;
  // 模型筛选控件：输入框防抖 120ms（长列表不必逐字符重排），下拉即时。
  let mdQTimer = null;
  $('mdQ').addEventListener('input', () => {
    clearTimeout(mdQTimer);
    mdQTimer = setTimeout(() => { mdFilter.q = $('mdQ').value.trim(); renderModels(); }, 120);
  });
  // mdFn 下拉已取消：通道变成了列，再留一个通道筛选会给出「筛完只剩一列还空着」的怪状态。
  for (const [id, key] of [['mdRealm', 'realm'], ['mdSort', 'sort']]) {
    const el = $(id);
    if (!el) continue;
    el.onchange = () => { mdFilter[key] = el.value; renderModels(); };
  }
  $('mdReset').onclick = resetModelFilter;

  // 模型测速：串行跑，跑的过程中按钮禁用（并发测速会互相抢账号，数据没意义）。
  $('spRun').onclick = runSpeedTest;
  $('spFillModels').onclick = spFillFromModels;

  // 模型卡片：点一下就把模型名拿走。用委托而不是给每张卡片绑 onclick——
  // 列表每次筛选都整块重渲染，绑在元素上的处理器会被一起丢掉。
  $('mdCols').addEventListener('click', (e) => {
    // 开关先判：卡片本身也带 data-copy，晚一步判就会「点开关顺手把模型名复制走」。
    const sw = e.target.closest('[data-md-toggle]');
    if (sw) { toggleModel(sw.dataset.mdToggle, !sw.classList.contains('off')); return; }
    // 卡片里现在有输入框（别名）和按钮，点它们不能顺手复制模型名。
    if (e.target.closest('input, button, textarea')) return;
    const el = e.target.closest('[data-copy]');
    if (el) copyText(el.dataset.copy);
  });
  // 卡片上的别名输入框：回车或失焦即保存（change 在两者都触发，不用另接 keydown）。
  // 只在值真的变了才提交——点进点出不该打一次保存、弹一次「已保存」。
  $('mdCols').addEventListener('change', (e) => {
    const inp = e.target.closest('[data-md-map]');
    if (!inp || inp.value === inp.defaultValue) return;
    inp.defaultValue = inp.value; // 先记下，避免连点两次提交同一份
    setModelAliases(inp.dataset.mdMap, inp.value);
  });
  // 回车别冒泡成别的快捷键（比如全局搜索），保存交给 change。
  $('mdCols').addEventListener('keydown', (e) => {
    if (e.key === 'Enter' && e.target.closest('[data-md-map]')) { e.preventDefault(); e.target.blur(); }
  });

  // 测速页的模型选择器
  $('spPick').addEventListener('focus', () => { spPickShow(); });
  $('spPick').addEventListener('input', () => {
    spPickIdx = 0;
    spPickRows = spPickFilter($('spPick').value);
    spPickPaint();
  });
  $('spPick').addEventListener('keydown', (e) => {
    if ($('spPickList').hidden) { spPickShow(); return; }
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      if (spPickRows.length) {
        spPickIdx = (spPickIdx + 1) % spPickRows.length;
        spPickPaint();
      }
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      if (spPickRows.length) {
        spPickIdx = (spPickIdx - 1 + spPickRows.length) % spPickRows.length;
        spPickPaint();
      }
    } else if (e.key === 'Enter') {
      e.preventDefault();
      const m = spPickRows[spPickIdx];
      if (m) spPickAdd(m.id);
    } else if (e.key === 'Escape' || e.key === 'Tab') {
      spPickHide();
    }
  });
  $('spPickList').addEventListener('mousedown', (e) => {
    // mousedown 而不是 click：click 触发前输入框会先 blur，某些浏览器里列表已经被关掉。
    const el = e.target.closest('[data-pick]');
    if (!el) return;
    e.preventDefault();
    spPickAdd(el.dataset.pick);
  });
  document.addEventListener('click', (e) => {
    if (!e.target.closest('.pick')) spPickHide();
  });

  $('btnPk').onclick = loadPackages;
  // 到期提醒的「其余 N 个账号」折叠：委托式（行是渲染时生成的，绑在 tbody 上不会丢）。
  $('expBody').addEventListener('click', ev => {
    if (!ev.target.closest('button[data-exp-rest]')) return;
    expOpen = !expOpen;
    applyExpToggle();
  });
  // 逐包明细的「其余未用完 / 已用完」折叠：委托式，行是渲染时生成的也不丢事件。
  $('pkDetail').addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-pk-group]');
    if (!btn) return;
    const body = btn.closest('tbody');
    if (!body) return;
    const group = btn.dataset.pkGroup;
    const expanded = btn.getAttribute('aria-expanded') === 'true';
    body.querySelectorAll('tr[data-pk-row="' + group + '"]').forEach(row => { row.hidden = expanded; });
    const count = btn.dataset.count || '0';
    const size = btn.dataset.size || '0';
    const remain = btn.dataset.remain || '0';
    // 口径跟着账号走：美元号的分组金额不能按积分格式化（会把 $0.99941 印成 0）。
    const money = btn.dataset.unit === 'usd' ? fmtUSD : fmtTok;
    btn.setAttribute('aria-expanded', String(!expanded));
    if (group === 'rest') {
      btn.textContent = expanded
        ? '其余未用完 ' + count + ' 个包（面额合计 ' + money(size) + ' · 剩余 ' +
          money(remain) + '），展开'
        : '收起其余未用完 ' + count + ' 个包';
    } else {
      btn.textContent = expanded
        ? '已用完 ' + count + ' 个包（面额合计 ' + money(size) + '），展开'
        : '收起已用完 ' + count + ' 个包';
    }
  });

  $('btnUsageReload').onclick = () => loadUsage();
  $('usDimTabs').addEventListener('click', ev => {
    const b = ev.target.closest('button[data-dim]');
    if (!b) return;
    usDim = b.dataset.dim;
    renderUsageDim();
  });
  $('usSort').onchange = () => { usSort = $('usSort').value; renderUsageDim(); };
  $('usChips').addEventListener('click', ev => {
    const b = ev.target.closest('button[data-h]');
    if (!b) return;
    usHours = b.dataset.h;
    document.querySelectorAll('#usChips .chip').forEach(c => c.classList.toggle('on', c === b));
    loadUsage();
  });

  $('logChips').addEventListener('click', ev => {
    const b = ev.target.closest('button[data-ch]');
    if (!b) return;
    logCh = b.dataset.ch;
    document.querySelectorAll('#logChips .chip').forEach(c => c.classList.toggle('on', c === b));
    loadLogs();
  });
  $('btnLogPin').onclick = () => {
    logPin = !logPin;
    $('btnLogPin').textContent = '自动滚动：' + (logPin ? '开' : '关');
  };
  bindRequestLogControls();

  $('cfgForm').addEventListener('input', ev => {
    if (DURATION_FIELDS.includes(ev.target.name)) markDurationFields();
    if (ev.target.name === 'prompt_text') promptCount();
  });
  // 填入内置默认：正文直接写进文本框，用户改完再保存（不再要求先放文件到服务器上）。
  $('promptDefault').onclick = async () => {
    const ta = $('cfgForm').elements['prompt_text'];
    try {
      const d = await api('prompt/default');
      ta.value = d.text || '';
      promptCount();
      toast('已填入内置默认提示词，记得保存', 'ok');
    } catch (e) { toast('取内置提示词失败：' + e.message, 'err'); }
  };
  $('btnCfgReload').onclick = loadConfig;
  $('cfgForm').addEventListener('submit', async ev => {
    ev.preventDefault();
    if (DURATION_FIELDS.some(n => $('cfgForm').elements[n].classList.contains('invalid'))) {
      toast('有时长字段格式不对，已标红', 'err');
      return;
    }
    const btn = $('btnCfgSave');
    btn.disabled = true;
    try {
      const d = await api('config', { method: 'POST', body: JSON.stringify(collectConfig()) });
      // 密钥改了：本页立刻换上新的，否则下一次轮询就 401 把钥匙门弹出来。
      const nk = cfgLoaded.api_key || '';
      if (nk !== storedKey()) saveKey(nk);
      // 后端已没有「需重启」的字段（RestartFields 已删除），这里只剩成功提示。
      const f = d.restart_required || [];
      $('cfgNote').textContent = f.length ? ('已保存。需重启后生效：' + f.join('、')) : '已保存，全部字段已即时生效。';
      toast('配置已保存', 'ok');
    } catch (e) { toast('保存失败：' + e.message, 'err'); }
    finally { btn.disabled = false; }
  });

  const h = (location.hash || '#accounts').slice(1);
  go(TITLES[h] ? h : 'accounts');

  // 启动探测：需要密钥时由 401 拉出密钥门（本机免鉴权则静默通过）。
  api('overview').then(() => start()).catch(e => {
    if (!String(e.message).includes('密钥')) toast(e.message, 'err');
  });
}

/* ── 账号池：分页 / 多选 / 批量 / 凭证导入导出 ─────────────────────
   overview 一次就返回全量账号（不走服务端分页），所以分页、搜索、多选全在这层做：
   每 5 秒轮询重绘 tbody 时，选中集合 accSel 与页码 accPage 都留在模块级，不会被刷掉。 */
let accAll = [];        // 最近一次 overview 的账号全量
let accPage = 1;        // 当前页（1 起）
let accSize = 20;       // 每页条数
let accQ = '';          // 账号池搜索词
const accSel = new Set(); // 选中的 uid（跨页、跨轮询保持）
const IMP_LIMIT = 50;   // 一次最多导入的文件数（服务端同限）

function accMatched() {
  const q = accQ.trim().toLowerCase();
  if (!q) return accAll;
  return accAll.filter(a =>
    (String(a.nickname || '') + ' ' + a.uid + ' ' + (a.realm || '')).toLowerCase().includes(q));
}

// 页码收敛到合法区间后返回本页切片。渲染、分页器、全选框都走这一份计算，避免三处各算一次。
function accPageRows() {
  const rows = accMatched();
  const pages = Math.max(1, Math.ceil(rows.length / accSize));
  if (accPage > pages) accPage = pages;
  if (accPage < 1) accPage = 1;
  const begin = (accPage - 1) * accSize;
  return { rows: rows, pages: pages, begin: begin, page: rows.slice(begin, begin + accSize) };
}

function renderPager() {
  const r = accPageRows();
  $('pgInfo').textContent = accPage + ' / ' + r.pages;
  $('pgTotal').textContent = r.rows.length
    ? '共 ' + r.rows.length + ' 个' + (r.rows.length !== accAll.length ? '（筛自 ' + accAll.length + '）' : '')
    : '无账号';
  $('pgFirst').disabled = accPage <= 1;
  $('pgPrev').disabled = accPage <= 1;
  $('pgNext').disabled = accPage >= r.pages;
  $('pgLast').disabled = accPage >= r.pages;
}

// pickDisabled 一键勾选已禁用号：跨页、按当前搜索范围取，先清空旧选择再勾，
// 免得把之前零散选中的号一起带进批量「启用/移除」。
function pickDisabled() {
  const off = accMatched().filter(a => a.disabled).map(a => String(a.uid));
  if (!off.length) { toast('当前范围内没有已禁用的账号', 'err'); return; }
  accSel.clear();
  for (const u of off) accSel.add(u);
  renderAccounts(accAll);
  toast('已勾选 ' + off.length + ' 个禁用账号', 'ok');
}

function renderSelBar() {
  $('selBar').hidden = accSel.size === 0;
  $('selCount').textContent = '已选 ' + accSel.size + ' 个';
  const page = accPageRows().page;
  const box = $('accSelAll');
  const hit = page.filter(a => accSel.has(String(a.uid))).length;
  box.checked = page.length > 0 && hit === page.length;
  box.indeterminate = hit > 0 && hit < page.length;
}

const BATCH_LABEL = {
  checkin: '签到', balance: '刷新额度', refresh: '刷 token', 'rotate-device': '换指纹',
  pause: '暂停选号', unpause: '恢复选号', 'clear-cooldown': '解除冷却',
  disable: '禁用', enable: '启用', remove: '移除',
};

let batchBusy = false;   // 一批没跑完不许再点（服务端串行，重入只会排队乱序）

// 批量动作走 POST accounts/batch。客户端按 10 个一组分片：一个请求里串行换票太久会
// 让按钮看起来「没反应」，分片后既能报进度，单个请求也不会长到被中间层切掉。
async function runBatch(op, uids, ask) {
  if (!uids.length) { toast('先选中账号', 'err'); return; }
  if (batchBusy) { toast('上一批还在跑，稍等', 'err'); return; }
  if (ask && !confirm(ask)) return;
  const lb = BATCH_LABEL[op] || op;
  const CH = 10;
  let succ = 0, failed = 0;
  const bad = [];
  batchBusy = true;
  $('selBar').querySelectorAll('button[data-b]').forEach(b => { b.disabled = true; });
  try {
    for (let i = 0; i < uids.length; i += CH) {
      const part = uids.slice(i, i + CH);
      if (uids.length > CH) toast(lb + '：' + Math.min(i + CH, uids.length) + ' / ' + uids.length, 'ok');
      const d = await api('accounts/batch', { method: 'POST', body: JSON.stringify({ op: op, uids: part }) });
      succ += d.succ || 0;
      failed += d.failed || 0;
      for (const r of (d.results || [])) if (!r.ok) bad.push(r);
    }
    if (failed) {
      const head = bad.slice(0, 3).map(r => r.uid + '：' + (r.error || '失败')).join('；');
      toast(lb + '：成功 ' + succ + ' / 失败 ' + failed + '（' + head + (bad.length > 3 ? ' …' : '') + '）', 'err');
    } else {
      toast(lb + '完成：' + succ + ' 个', 'ok');
    }
  } catch (e) {
    toast(lb + '中途中止（已成功 ' + succ + '）：' + e.message, 'err');
  } finally {
    batchBusy = false;
    $('selBar').querySelectorAll('button[data-b]').forEach(b => { b.disabled = false; });
    loadOverview(true);
  }
}

function saveBlob(name, text) {
  const blob = new Blob([text], { type: 'application/json;charset=utf-8' });
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url; a.download = name;
  document.body.appendChild(a); a.click(); a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 4000);
}

// 导出拿的是服务端原始响应（要 Content-Disposition 里的文件名），所以不走 api()。
async function exportCreds(uids) {
  const fmt = $('expFmt').value || 'pool';
  const h = {};
  const k = storedKey();
  if (k) h['Authorization'] = 'Bearer ' + k;
  const q = '?format=' + encodeURIComponent(fmt) +
    (uids && uids.length ? '&uids=' + encodeURIComponent(uids.join(',')) : '');
  let r;
  try { r = await fetch('/panel/api/accounts/export' + q, { headers: h }); }
  catch (e) { toast('导出失败：' + e.message, 'err'); return; }
  if (r.status === 401) { openKey(); toast('密钥无效或未填写', 'err'); return; }
  if (!r.ok) {
    const d = await r.json().catch(() => ({}));
    toast(d.error || ('导出失败 HTTP ' + r.status), 'err');
    return;
  }
  const text = await r.text();
  const m = /filename="([^"]+)"/.exec(r.headers.get('Content-Disposition') || '');
  saveBlob(m ? m[1] : ('trae-accounts-' + fmt + '.json'), text);
  let n = 0;
  try { n = (JSON.parse(text).accounts || []).length; } catch (e) {}
  toast('已导出 ' + (n || 0) + ' 个账号（' + fmt + '）', 'ok');
}

/* 导入（「添加账号」的第三个 tab）：选文件/粘贴即自动解析预览（不落盘），
   主按钮「开始导入」再走后台作业逐条落盘。加号菜单与工具栏「导入凭证」都只是 openAdd('import')。 */
let impJobTimer = null;
let impSeq = 0;          // 解析请求序号：连着选两次文件时只认最后一次的结果
let impCount = 0;        // 解析出的账号数（0 时主按钮禁用）
let impParsing = false;
let impDebounce = null;  // 粘贴输入的防抖计时器

// 只说「四种格式」，不列文件名：用户手上是哪种自己清楚，列一长串反而看不清重点。
const IMP_HINT = '支持四种凭证备份格式，可多选文件；选好就自动解析';

function impShowFiles() {
  const fs = $('impFiles').files;
  const n = fs ? fs.length : 0;
  $('impFilesInfo').textContent = n
    ? '已选 ' + n + ' 个文件：' + Array.from(fs).slice(0, 4).map((f) => f.name).join('、') + (n > 4 ? ' …' : '')
    : IMP_HINT;
}

// 拖放区：点一下开选择框，拖文件进来直接填进 input（Chromium 允许直接赋 files）。
// 选/拖完立刻 autoParse —— 不再有「解析预览」这一下点击。
function bindImportDrop() {
  const zone = $('impZone');
  const input = $('impFiles');
  if (!zone || !input || zone.dataset.bound) {
    return;
  }
  zone.dataset.bound = '1';
  zone.onclick = () => input.click();
  zone.onkeydown = (e) => {
    if (e.key === 'Enter' || e.key === ' ') {
      e.preventDefault();
      input.click();
    }
  };
  input.onchange = () => { impShowFiles(); parseImp(); };
  zone.ondragover = (e) => {
    e.preventDefault();
    zone.classList.add('over');
  };
  zone.ondragleave = () => zone.classList.remove('over');
  zone.ondrop = (e) => {
    e.preventDefault();
    zone.classList.remove('over');
    const files = e.dataTransfer && e.dataTransfer.files;
    if (!files || !files.length) {
      return;
    }
    try {
      input.files = files;
    } catch (_) {
      return;
    }
    impShowFiles();
    parseImp();
  };
  // 粘贴走防抖：边打字边解析会把每个中间态都送上去，500ms 静默后再解析一次。
  $('impPaste').oninput = () => {
    if (impDebounce) clearTimeout(impDebounce);
    impDebounce = setTimeout(() => { impDebounce = null; parseImp(); }, 500);
  };
}

// resetImport 打开弹窗时清场：文件、粘贴、预览表、进度、按钮全归零。
function resetImport() {
  if (impDebounce) { clearTimeout(impDebounce); impDebounce = null; }
  impSeq++;
  impParsing = false;
  const f = $('impFiles');
  if (f) f.value = '';
  if ($('impFilesInfo')) $('impFilesInfo').textContent = IMP_HINT;
  if ($('impPaste')) $('impPaste').value = '';
  if ($('impProg')) { $('impProg').hidden = true; $('impBar').style.width = '0%'; }
  clearImpPreview();
}

// clearImpPreview 只清预览结果（不动已选文件），解析前与无输入时复用。
function clearImpPreview() {
  impCount = 0;
  $('impSum').hidden = true;
  $('impSum').innerHTML = '';
  $('impStat').textContent = '';
  $('impErr').textContent = '';
  $('impTable').hidden = true;
  $('impBody').innerHTML = '';
  syncAddBtn();
}

function impStateTag(it) {
  const st = String(it.state || '');
  if (st === 'ok') return tag('ok', '已导入');
  if (st === 'failed') return tag('bad', '失败');
  if (st === 'skipped') return tag('mute', '跳过');
  if (st === 'running') return tag('warn', '进行中');
  return tag('mute', '待导入');
}

function impRow(it) {
  const exp = it.expires_at ? new Date(it.expires_at * 1000).toLocaleString() : '—';
  return '<tr><td class="imp-src">' + esc(it.source || '') + '</td>' +
    '<td>' + esc(it.nickname || it.name || '—') + '</td>' +
    '<td class="id">' + esc(it.new_uid || it.uid || '—') + '</td>' +
    '<td>' + esc(it.realm || 'cn') + '</td>' +
    '<td>' + (it.has_refresh ? tag('ok', '有') : tag('mute', '无')) + '</td>' +
    // 设备密钥：refreshToken 与签发它的那台设备绑定，缺密钥的号换票必被拒（20403）。
    // 这里就显形，别让用户以为导入成功、结果每次签到都失败。
    '<td>' + (it.has_device_key ? tag('ok', '有') : tag('warn', '无')) + '</td>' +
    '<td class="num">' + esc(exp) + '</td>' +
    '<td>' + impStateTag(it) + (it.error ? ' <span class="imp-err">' + esc(it.error) + '</span>' : '') + '</td></tr>';
}

async function readImpInput() {
  const out = [];
  for (const f of Array.from($('impFiles').files || [])) {
    out.push({ name: f.name, text: await f.text() });
  }
  const pasted = $('impPaste').value.trim();
  if (pasted) out.push({ name: '粘贴内容', text: pasted });
  return out;
}

// parseImp 自动解析：文件一选好、粘贴一停手就跑。只做预览，不落盘。
async function parseImp() {
  const files = await readImpInput();
  if (!files.length) { clearImpPreview(); return; }
  if (files.length > IMP_LIMIT) { toast('一次最多 ' + IMP_LIMIT + ' 个文件', 'err'); return; }
  const seq = ++impSeq;
  impParsing = true;
  $('impErr').textContent = '';
  $('impStat').textContent = '解析中…';
  syncAddBtn();
  try {
    const d = await api('accounts/import/parse', { method: 'POST', body: JSON.stringify({ files: files }) });
    if (seq !== impSeq) return;              // 有更新的一次解析在跑，这份旧结果直接丢
    const items = d.items || [];
    const skip = d.skipped || [], errs = d.errors || [];
    $('impBody').innerHTML = items.map(impRow).join('');
    $('impTable').hidden = items.length === 0;
    const parts = ['解析到 ' + items.length + ' 个账号'];
    if (skip.length) parts.push('跳过 ' + skip.length);
    if (errs.length) parts.push('无法解析 ' + errs.length + ' 个文件');
    $('impStat').textContent = parts.join(' · ');
    $('impSum').hidden = false;
    // 缺设备密钥的号换票必被上游拒（20403）：先在这儿说清楚，别等导入完一排红色失败。
    const noKey = items.filter((it) => !it.has_device_key).length;
    $('impSum').innerHTML = '<div>' + esc(parts.join(' · ')) + '</div>' +
      (skip.length ? '<div class="hint">跳过：' + esc(skip.slice(0, 8).join('、')) + (skip.length > 8 ? ' …' : '') + '</div>' : '') +
      (noKey ? '<div class="hint imp-warn">其中 ' + noKey + ' 条没带原机设备密钥（deviceKeys）——Token 照样能用（加号/签到/积分都不看它），只是日后拿这些 refreshToken 去换票会被上游拒（20403）。' +
        '要救它们只能用装着该号的 Trae CN 客户端导出带密钥的凭据，或者重新登录。</div>' : '') +
      (errs.length ? '<div class="hint imp-err">错误：' + esc(errs.slice(0, 8).join('、')) + (errs.length > 8 ? ' …' : '') + '</div>' : '');
    impCount = items.length;
    if (!items.length) toast('没有解析出任何凭证', 'err');
  } catch (e) {
    if (seq !== impSeq) return;
    impCount = 0;
    $('impStat').textContent = '';
    $('impErr').textContent = '解析失败：' + e.message;
  } finally {
    if (seq === impSeq) { impParsing = false; syncAddBtn(); }
  }
}

async function runImp() {
  const files = await readImpInput();
  if (!files.length) { toast('先选文件或粘贴内容', 'err'); return; }
  if (files.length > IMP_LIMIT) { toast('一次最多 ' + IMP_LIMIT + ' 个文件', 'err'); return; }
  const b = $('btnAddFinish');
  b.disabled = true;
  $('impErr').textContent = '';
  $('impStat').textContent = '正在建立导入作业…';
  try {
    const d = await api('accounts/import/run', { method: 'POST', body: JSON.stringify({ files: files }) });
    $('impProg').hidden = false;
    $('impBar').style.width = '0%';
    impPoll(d.id);
  } catch (e) {
    toast('导入失败：' + e.message, 'err');
    $('impStat').textContent = '';
    syncAddBtn();
  }
}

// 作业进度：服务端串行换票（每个号一次上游往返），1.2 秒一拉足够，结束即停表。
function impPoll(id) {
  if (impJobTimer) { clearInterval(impJobTimer); impJobTimer = null; }
  const tick = async () => {
    let d;
    try { d = await api('import_jobs/' + encodeURIComponent(id)); }
    catch (e) {
      clearInterval(impJobTimer); impJobTimer = null;
      $('impStat').textContent = '作业查询失败：' + e.message;
      syncAddBtn();
      return;
    }
    const items = d.items || [];
    $('impBody').innerHTML = items.map(impRow).join('');
    $('impTable').hidden = items.length === 0;
    $('impBar').style.width = (d.total ? Math.round(d.done / d.total * 100) : 0) + '%';
    const parts = [d.done + ' / ' + d.total, '成功 ' + (d.imported || 0)];
    if (d.skipped) parts.push('跳过 ' + d.skipped);
    if (d.failed) parts.push('失败 ' + d.failed);
    $('impStat').textContent = (d.running ? '导入中… ' : '已结束 ') + parts.join(' · ');
    if (!d.running) {
      clearInterval(impJobTimer); impJobTimer = null;
      toast('导入完成：成功 ' + (d.imported || 0) +
        (d.failed ? '，失败 ' + d.failed : '') + (d.skipped ? '，跳过 ' + d.skipped : ''),
        d.failed ? 'err' : 'ok');
      loadOverview(true);
    }
  };
  tick();
  impJobTimer = setInterval(tick, 1200);
}

document.addEventListener('DOMContentLoaded', boot);
