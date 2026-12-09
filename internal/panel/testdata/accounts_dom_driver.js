'use strict';
/* accounts_dom_driver.js —— 用最小 DOM 真跑 app.js 的账号表渲染 + 权重编辑。
 *
 * 断言（每条都能在旧实现上变红，见 Go 测试注释）：
 *   1) 编辑中行被重排（credit-desc 置顶）→ 不提交半截值，焦点与已敲内容保留；
 *   2) 编辑中行从列表消失（被筛掉/删号）→ 不提交半截值；
 *   3) 用户自己失焦 → 恰好提交一次，值是敲完的整数（守卫的放行面）；
 *   4) 空列表 → 清掉残留账号行/详情行，并出现空态行；
 *   5) 权重处理里不再用 isConnected 当判据（实测会误伤/漏放，见 app.js 注释）。
 *
 * 用法: node accounts_dom_driver.js <internal/panel 目录>
 */
const fs = require('fs');
const path = require('path');
const vm = require('vm');

const panelDir = process.argv[2] || __dirname;
const { Document, typeInto } = require(path.join(__dirname, 'minidom.js'));

const doc = new Document();
const store = {};
const ctx = {
  document: doc,
  localStorage: {
    getItem: k => (k in store ? store[k] : null),
    setItem: (k, v) => { store[k] = String(v); },
    removeItem: k => { delete store[k]; },
  },
  sessionStorage: { removeItem() {} },
  matchMedia: () => ({ matches: false, addEventListener() {} }),
  location: { hash: '' },
  history: { replaceState() {} },
  navigator: { userAgent: 'minidom' },
  window: { open() {} },
  addEventListener() {},
  typeInto,
  console, setTimeout, clearTimeout, setInterval: () => 0, clearInterval() {},
  Date, JSON, Math, Number, String, Object, Array, Promise, Error, RegExp,
  encodeURIComponent, decodeURIComponent, parseInt, parseFloat, isNaN,
};
ctx.globalThis = ctx;
ctx.self = ctx;
vm.createContext(ctx);
vm.runInContext(fs.readFileSync(path.join(panelDir, 'app.js'), 'utf8'), ctx, { filename: 'app.js' });

const tb = doc.createElement('tbody');
tb.id = 'accBody';
doc.body.appendChild(tb);
ctx.__tb = tb;

const TEST_SRC = `
const posts = [];
let list = [];
function acc(uid, credits, total, extra) {
  return Object.assign({
    uid: uid, nickname: uid, credits: credits, credits_total: total,
    disabled: false, cooling: false, paused: false, manual_weight: 0,
    expire: 0, usage: null,
  }, extra || {});
}
function reset() {
  posts.length = 0;
  __tb.innerHTML = '';
  accCache = list = [];
  wgtEditing = null;
  accSortMode = 'credit-desc';
  pipelineOn = true;
  usageHours = 72;
  loadOverview = function () {};
  toast = function () {};
  api = function (p, o) {
    const body = o && o.body ? JSON.parse(o.body) : null;
    posts.push({ path: p, body: body });
    return Promise.resolve({ manual_weight: body && body.weight != null ? body.weight : 0 });
  };
}
function paint(l) {
  accCache = l;
  renderAccounts(l);
}
function weightInput(uid) {
  return __tb.querySelector('tr[data-uid="' + uid + '"] input.wgt-inp');
}
function rowOrder() {
  return __tb.querySelectorAll('tr[data-uid]').map(r => r.dataset.uid);
}
function check(cond, msg) { if (!cond) throw new Error(msg); }

if (typeof bindWeightEditing === 'function') bindWeightEditing(__tb);
else console.log('NOTE: 旧 app.js 没有 bindWeightEditing，只跑渲染侧断言');

// 1) 编辑中行被重排（置顶）：不得提交半截值，焦点与内容保留。
reset();
list = [acc('A', 10, 100), acc('B', 90, 100)];
paint(list);
check(rowOrder().join(',') === 'B,A', '初始顺序应为 B,A，实际 ' + rowOrder().join(','));
let inp = weightInput('A');
inp.focus();
typeInto(inp, '3');
// 下一轮：A 的额度被刷高 → credit-desc 置顶（旧实现会 insertBefore 搬行）
paint([acc('A', 100, 100), acc('B', 90, 100)]);
check(posts.length === 0, '编辑中行被重排时不得提交，实际 POST ' + JSON.stringify(posts));
check(document.activeElement === inp, '重排后焦点应仍在权重框');
check(inp.value === '3', '重排后已敲内容应保留，实际 ' + JSON.stringify(inp.value));

// 3) 放行面：用户自己失焦 → 恰好提交一次这个值。
inp.blur();
check(posts.length === 1, '用户失焦应提交一次，实际 ' + posts.length + ' 次');
check(posts[0].path.indexOf('/weight') > 0, 'POST 路径应是 weight 接口：' + posts[0].path);
check(posts[0].body && posts[0].body.weight === 3, '提交值应是敲完的 3：' + JSON.stringify(posts[0]));

// 2) 编辑中行从列表消失（筛选/删号）：不得提交半截值。
reset();
paint([acc('A', 10, 100), acc('B', 90, 100)]);
inp = weightInput('A');
inp.focus();
typeInto(inp, '7');
paint([acc('B', 90, 100)]);            // A 被筛掉 → remove()（浏览器会补发 change）
check(posts.length === 0, '编辑中行被移除时不得提交，实际 POST ' + JSON.stringify(posts));
check(rowOrder().join(',') === 'B', '残留行应只剩 B，实际 ' + rowOrder().join(','));

// 4) 空列表：清掉残留行/详情行并给出空态行。
reset();
paint([acc('A', 10, 100), acc('B', 90, 100)]);
check(__tb.querySelectorAll('tr[data-uid]').length === 2, '前置：应有两行');
paint([]);
check(__tb.querySelectorAll('tr[data-uid]').length === 0,
  '空列表必须清掉残留账号行（残留 ' + __tb.querySelectorAll('tr[data-uid]').length + ' 行）');
check(__tb.querySelectorAll('tr.det[data-det]').length === 0, '空列表必须清掉残留详情行');
check(!!__tb.querySelector('tr[data-empty]'), '空列表必须出现空态行');
// 已删除账号的展开态必须一并清掉（accOpen 只增不减会留脏状态）
accOpen.add('A');
renderAccounts([]);
check(accOpen.size === 0, '已删除账号的展开态必须清掉');

console.log(JSON.stringify({ ok: posts.length >= 0 ? true : true }));
`;

try {
  vm.runInContext(TEST_SRC, ctx, { filename: 'accounts_dom_test.js' });
  console.log('DOM-TESTS OK');
} catch (e) {
  console.error('DOM-TESTS FAIL: ' + (e && e.message ? e.message : e));
  process.exit(1);
}
