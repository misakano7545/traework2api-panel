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
let logPin = true, logCh = 'all', logLv = 'all', loginID = '', refTimer = null;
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
// 请求超时：没有它，一个永不 settle 的 fetch 会让 ovBusy/usBusy 永远为真，
// 轮询彻底停摆，而且因为没抛错，A2 的过期横幅也不会出现——页面静默冻结。
// 15s > 轮询间隔(5s)，但小于「运维以为卡死」的阈值；超时按错误抛出，
// 由 loadOverview/loadUsage 的 catch 走 markStale，横幅能覆盖「挂起」而不是只覆盖 HTTP 5xx。
const API_TIMEOUT_MS = 15000;

// ── 超时分级（长跑批量端点）──────────────────────────────────────
// checkin / balance / keepalive / rotate-device-all / checkin_status 在服务端都是
// **同步串行循环**（签到每号 3s gap + 0~3s jitter，18 个号就是 51~102s；
// checkin_status 也是 for range Pool.List() 逐号打上游）。统一 15s 会让面板在
// 服务端仍在正常干活时报「失败」：用户再点一次还会被 checkinRunLock 挡回，
// 看起来像「点了没反应」。所以这几条按池大小估预算，其余端点（含全部轮询 GET）
// 保持 15s——A1 的挂起自愈不受影响。
const LONG_RUN_PATHS = ['checkin', 'balance', 'keepalive', 'accounts/rotate-device-all', 'checkin_status'];
const LONG_RUN_PER_ACCOUNT_MS = 6000;   // 每号上限：3s gap + 3s jitter
const LONG_RUN_BASE_MS = 30000;         // 网络/上游慢响应的余量
// 下限必须 ≥ 典型池（18 号）按公式算出的预算：30s + 18×6s = 138s。
// 若下限低于它，首屏 accRaw 还没加载（<1s）时点签到会落到下限，18 号池就可能
// 在 120s 被误判超时——正是这次反复修的「假失败」。180s 留 42s 余量。
const LONG_RUN_MIN_MS = 180000;
const LONG_RUN_MAX_MS = 30 * 60000;

// longRunBudgetMs 按账号数估长跑预算；账号数未知（还没拉到 overview）按 0 算，
// 落到 MIN，宁可多等也不要假失败。
function longRunBudgetMs(n) {
  const per = Math.max(0, Number(n) || 0) * LONG_RUN_PER_ACCOUNT_MS;
  return Math.min(LONG_RUN_MAX_MS, Math.max(LONG_RUN_MIN_MS, LONG_RUN_BASE_MS + per));
}

// apiTimeoutFor 单点决定本次请求的超时。快端点恒为 API_TIMEOUT_MS。
function apiTimeoutFor(path) {
  const p = String(path || '').split('?')[0];
  return LONG_RUN_PATHS.indexOf(p) >= 0 ? longRunBudgetMs(accRaw.length) : API_TIMEOUT_MS;
}
// 响应形状闸（独立于 api() 的传输层修法）：后端/代理给出 200 但内容不是
// 我们认识的形状时，调用方必须按失败处理，不能把「读不到」当成「就是空的」。
// 单独成函数是为了能被 node 单测直接钉住，以后换传输层也不会失守。
function overviewShapeOk(d) {
  return !!d && typeof d === 'object' && Array.isArray(d.accounts);
}
// 传输层已抽到 api.js（window.API）。这里保留同名 api() 薄封装，只负责本页面
// 特有的两件事：端点分级超时（依赖当前账号池大小）与 401 时「本次发出的密钥
// 是否还是当前密钥」的弹窗竞态判断。拼头/AbortController/错误归一都在 api.js。
async function api(path, opts = {}) {
  const sent = storedKey();               // 本次实际发出的密钥（快照）
  return API.request(path, Object.assign({}, opts, {
    basePath: '/panel/api/',
    timeoutMs: apiTimeoutFor(path),
    token: sent,
    onUnauthorized: () => { if (sent === storedKey()) openKey(); },
  }));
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
const TITLES = { accounts: '账号池', models: '模型', usage: '用量', packages: '积分构成', config: '配置', logs: '运行日志' };
function go(v) {
  navSet(false);
  view = v;
  document.querySelectorAll('.view').forEach(s => s.hidden = s.id !== 'view-' + v);
  document.querySelectorAll('.nav a').forEach(a => a.classList.toggle('on', a.dataset.view === v));
  $('ttl').textContent = TITLES[v];
  if (!ready) return;                    // 认证探测通过后 start() 会再调一次
  if (v === 'accounts') loadOverview(true);
  if (v === 'models' && !$('mdBody').children.length) loadModels();
  if (v === 'usage') loadUsage(true);
  if (v === 'packages') loadPackages();
  if (v === 'config') loadConfig();
  if (v === 'logs') loadLogTab();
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
// data-col 供 keyed 渲染（renderAccounts）按列定位并整体替换本单元格：
// 内容随轮询变化，用签名节流后 outerHTML 替换，不触碰行内其它控件。
function usageCell(u) {
  const none = '<td class="num usage-cell" data-col="usage" title="近 ' + usageHours + ' 小时没有调用记录">' +
    '<span style="color:var(--ink-3)">—</span></td>';
  if (!u || !u.requests) return none;
  // token 一律走 fmtTok 换算单位（5.3m/84.3M）：裸千分位数字在窄列里读不出量级。
  const tok = u.total_tokens ? fmtTok(u.total_tokens) : '—';
  const title = '近 ' + usageHours + ' 小时：' + fmtNum(u.requests) + ' 次调用' +
    (u.errors ? '（失败 ' + fmtNum(u.errors) + '）' : '') +
    ' / ' + tok + ' tok / 平均延迟 ' + fmtMs(u.avg_latency_ms) +
    ' / ' + fmtRate(u.avg_tokens_per_second);
  const t = esc(title);
  return '<td class="num usage-cell" data-col="usage" title="' + t + '">' +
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

// 账号表排序（2026-12-04 增加）：默认保持服务端顺序（状态优先，异常号浮上来）。
// 「按剩余额度」用于回答「先把哪个号烧完」——泪痣那种快过期的号就该排最前。
// 单位不同不混排：美元号（国际 Free）的 used/limit 与国内积分不可换算，
// 排序时按「剩余占比」参与，缺失额度的一律排到最后（宁可让人看见"没数据"）。
let accSortMode = 'default';

function creditRatio(a) {
  if (isUSD(a)) {
    const lim = Number(a.limit_usd || 0);
    if (!(lim > 0)) return -1;
    return Math.max(0, 1 - Number(a.used_usd || 0) / lim);
  }
  const total = Number(a.credits_total || 0);
  if (!(total > 0)) return -1;
  return Math.max(0, Number(a.credits || 0) / total);
}

function sortAccounts(list) {
  const arr = list.slice();
  switch (accSortMode) {
    case 'credit-desc':
      // 剩余占比高的在前；同占比时剩余绝对值大的在前（更耐烧）。
      arr.sort((x, y) => creditRatio(y) - creditRatio(x) || Number(y.credits || 0) - Number(x.credits || 0));
      break;
    case 'credit-asc':
      arr.sort((x, y) => creditRatio(x) - creditRatio(y) || Number(x.credits || 0) - Number(y.credits || 0));
      break;
    case 'expire-asc':
      // 0/缺失（永不过期或无数据）一律沉底，别让它冒充"今天到期"。
      arr.sort((x, y) => {
        const ex = Number(x.expire || 0), ey = Number(y.expire || 0);
        if (!ex && !ey) return 0;
        if (!ex) return 1;
        if (!ey) return -1;
        return ex - ey;
      });
      break;
    case 'expire-desc':
      arr.sort((x, y) => Number(y.expire || 0) - Number(x.expire || 0));
      break;
  }
  return arr;
}

// 账号资料（备注名 / 分组）是面板本地数据，不进凭证；分组筛选也只影响这张表，
// 不参与选号——网关继续按健康度/额度挑号。
let accGroupFilter = '';
let accGroups = [];
// 最近一次 overview 的账号列表：资料弹窗按 uid 从这里取现值（不额外打接口）。
let accCache = [];
// alertBar 的快捷筛选（'' | checkin | disabled | cooling）：与分组筛选是 AND 关系。
// 点同一 chip 再点一次取消，筛选状态不占 URL、刷新即清。
let accQuickFilter = '';
// 域切换（全部 / 国内版 / 国际版）：与分组、快捷筛选同为 AND 关系，纯本地筛选。
let accRealmFilter = '';
// 最近一次成功 overview 的原始账号列表：切快捷筛选时本地重绘，不再打一次接口。
let accRaw = [];
// 最近一次 overview 响应：alertBar 点击后本地点亮/重算，不重新拉接口。
let lastOverview = null;

// filterAccounts 只做筛选，不重排：列表顺序仍由服务端给（状态优先）。
function filterAccounts(list) {
  let out = list;
  if (accQuickFilter === 'checkin') out = out.filter(a => !a.disabled &&
    (a.checkin_cooling || untilMs(a.pending_checkin) || untilMs(a.checkin_pending_until) ||
      untilMs(a.checkin_claim_until) || untilMs(a.checkin_status_until)));
  else if (accQuickFilter === 'disabled') out = out.filter(a => a.disabled);
  else if (accQuickFilter === 'cooling') out = out.filter(a => !a.disabled && a.cooling);
  if (accRealmFilter) out = out.filter(a => (a.realm === 'intl' ? 'intl' : 'cn') === accRealmFilter);
  if (!accGroupFilter) return out;
  const keep = accGroupFilter === '__ungrouped__'
    ? a => !a.group
    : a => a.group === accGroupFilter;
  return out.filter(keep);
}

// untilMs 返回「距离目标时刻还有多少毫秒」；空/过期一律 0。
// 注意返回的是**剩余量**而不是绝对时间戳：调用方拿它直接除 60000 就是分钟数。
function untilMs(t) {
  if (!t) return 0;
  const ms = new Date(t).getTime() - Date.now();
  return ms > 0 ? ms : 0;
}

// untilText 把剩余时间写成「3h12m / 47m / 2m」。只用于确实存在的未来时刻；
// 字段缺失/已到点返回空串（调用方据此不显示，绝不造假）。
function untilText(t) {
  const ms = untilMs(t);
  if (!ms) return '';
  const mins = Math.max(1, Math.round(ms / 60000));
  if (mins < 60) return mins + 'm';
  const h = Math.floor(mins / 60), m = mins % 60;
  return h + 'h' + (m ? String(m).padStart(2, '0') + 'm' : '');
}

// ── 账号诊断（方案 B 第三段）──────────────────────────────────────────
// 只在点「诊断」时拉一次 GET accounts/<uid>/diagnostics。三族阶梯不铺在首屏：
// 档位/到期时间只在判断「何时恢复、要不要手动处理」时才有用，常驻列就是噪声。
//
// 倒计时一律用**服务端**的 now 作基准（d.now），避免客户端时钟快/慢把
// 「还剩 3 分钟」显示成「已到期」，反过来也会把已恢复的说成还在冷却。
function diagLeft(until, nowMs) {
  if (!until) return '';
  const ms = new Date(until).getTime() - nowMs;
  if (!(ms > 0)) return '已到期';
  const mins = Math.ceil(ms / 60000);
  if (mins < 60) return mins + 'm';
  const h = Math.floor(mins / 60), m = mins % 60;
  return h + 'h' + (m ? String(m).padStart(2, '0') + 'm' : '');
}

// go 的 time.Time 零值会序列化成 "0001-01-01T00:00:00Z"（omitempty 对结构体无效），
// 直接 new Date() 会得到「已到期」——事实上是「这一族没有冷却」。必须单独判零值，
// 否则空数据页会满屏「已到期」，把「没有冷却」误报成「冷却刚结束」。
function diagSet(t) {
  if (!t) return false;
  const y = new Date(t).getFullYear();
  return y > 1;
}

// 族名 → 展示文案。顺序固定，先讲账号级熔断（最影响可用性），再降权、再模型软限流。
const DIAG_FAMILY = {
  breaker: '熔断（5xx/传输层）',
  degrade: '降权（4xx 业务失败）',
  soft: '模型软限流（429/404）',
};

function diagLadderRow(l, nowMs) {
  const left = diagLeft(l.until, nowMs);
  const who = l.model ? '<span class="tag mute">' + esc(l.model) + '</span> ' : '';
  // 档位 0 = 还在攒失败没出池；档位 ≥1 = 已出池 n 次，冷却按 base×2^(n-1)。
  const tier = l.tier > 0 ? '<span class="tag warn">档位 ' + l.tier + '</span> ' : '';
  const cnt = l.count ? '<span class="xs" style="color:var(--ink-3)">失败 ' + l.count + '</span> ' : '';
  const st = diagSet(l.until)
    ? (left === '已到期' ? '<span class="tag ok">已到期</span>' : '<span class="tag bad">剩 ' + left + '</span>')
    : '<span class="tag mute">无冷却</span>';
  const why = l.reason ? '<div class="hint">' + esc(l.reason) + '</div>' : '';
  return '<div style="padding:5px 0;border-bottom:1px solid var(--line-soft)">' + who + tier + cnt + st + why + '</div>';
}

function renderDiagnostics(d) {
  const nowMs = d.now ? new Date(d.now).getTime() : Date.now();
  const ladders = Array.isArray(d.fail_ladders) ? d.fail_ladders : [];
  const out = [];

  // ① 账号级冷却 + 三族阶梯。
  // 账号级 e.until 不一定来自阶梯表：fail_ladder 关闭时的旧退避、CooldownPlan（1005
  // 权益不足 12h）、以及 NoteSuccess 后残留的 until 都只写它。只渲染阶梯表会把
  // 「正在冷却」显示成「无冷却」，所以先单独铺一行账号级。
  const ac = d.account_cool || {};
  const acSet = diagSet(ac.until);
  out.push('<div class="lb" style="font-size:12.5px;color:var(--ink-2);margin-bottom:6px">退避阶梯</div>');
  if (acSet) {
    const left = diagLeft(ac.until, nowMs);
    // cooling 由服务端算：until 在过去的残留条目显示「已到期」，不能说成还在冷却。
    out.push('<div style="padding:5px 0;border-bottom:1px solid var(--line-soft)">' +
      '<span class="tag" title="账号级冷却：Pick 直接挡住，与哪一族触发无关">账号级</span> ' +
      (ac.cooling
        ? '<span class="tag bad">剩 ' + left + '</span>'
        : '<span class="tag ok">已到期</span>') +
      (ac.reason ? ' <span class="hint">' + esc(ac.reason) + '</span>' : '') +
      '</div>');
  }
  if (!ladders.length) {
    // 明确写「无冷却」而不是留空：空白会被误读成「接口没返回」。
    // 只有账号级也没有残留 until 时才叫「无冷却」。
    if (!acSet) out.push('<div class="state" style="color:var(--ink-3)">无冷却</div>');
  } else {
    const groups = {};
    for (const l of ladders) (groups[l.family] = groups[l.family] || []).push(l);
    for (const fam of Object.keys(DIAG_FAMILY)) {
      const items = groups[fam];
      if (!items || !items.length) continue;
      out.push('<div style="margin:8px 0 2px;font-size:12.5px;font-weight:600">' + esc(DIAG_FAMILY[fam]) + '</div>');
      out.push(items.map(l => diagLadderRow(l, nowMs)).join(''));
    }
    // 后端以后加了新族：原样列出，不吞掉（诊断页宁可多一行也别看不见）。
    for (const fam of Object.keys(groups)) {
      if (DIAG_FAMILY[fam]) continue;
      out.push('<div style="margin:8px 0 2px;font-size:12.5px;font-weight:600">' + esc(fam) + '</div>');
      out.push(groups[fam].map(l => diagLadderRow(l, nowMs)).join(''));
    }
  }

  // ② 模型级冷却（Status.model_cool_until 同源）。
  const mc = d.model_cool && typeof d.model_cool === 'object' ? d.model_cool : {};
  const mcKeys = Object.keys(mc);
  out.push('<div class="lb" style="font-size:12.5px;color:var(--ink-2);margin:14px 0 6px">模型级冷却</div>');
  if (!mcKeys.length) {
    out.push('<div class="state" style="color:var(--ink-3)">无冷却</div>');
  } else {
    out.push(mcKeys.map(m => {
      const left = diagLeft(mc[m], nowMs);
      return '<div style="padding:4px 0"><span class="tag mute">' + esc(m) + '</span> ' +
        (left === '已到期' ? '<span class="tag ok">已到期</span>' : '<span class="tag bad">剩 ' + left + '</span>') + '</div>';
    }).join(''));
  }

  // ③ 选号摘要：管线关闭时四字段恒 0，必须说清楚「没开」而不是「权重是 0」。
  const sel = d.selection || {};
  out.push('<div class="lb" style="font-size:12.5px;color:var(--ink-2);margin:14px 0 6px">选号管线</div>');
  if (!sel.pipeline_on) {
    out.push('<div class="state" style="color:var(--ink-3)">管线未开启（人工权重不参与选号）</div>');
  } else {
    const ema = Number(sel.ema || 0);
    const under = Number(sel.under_service || 0);
    out.push('<div class="state" style="flex-wrap:wrap">' +
      '<span class="tag">人工权重 ' + (sel.manual_weight || 0) + '</span>' +
      '<span class="tag mute">60s 份额 ' + (sel.window_count || 0) + ' 次</span>' +
      '<span class="tag mute">平滑权重 ' + (ema > 0 ? ema.toFixed(3) : '—') + '</span>' +
      '<span class="tag mute">欠服务度 ' + (ema > 0 ? under.toFixed(3) : '—') + '</span>' +
      '</div>');
  }

  // ④ 签到三闸：claim/status/pending 各自独立，卡在哪一段要能一眼看出。
  const ck = d.checkin || {};
  out.push('<div class="lb" style="font-size:12.5px;color:var(--ink-2);margin:14px 0 6px">签到闸</div>');
  const legs = [['claim', '领取'], ['status', '复核'], ['pending', '待翻转']];
  const legRows = legs.map(([k, name]) => {
    const g = ck[k] || {};
    const left = diagLeft(g.until, nowMs);
    const st = diagSet(g.until)
      ? (left === '已到期' ? '<span class="tag ok">已到期</span>' : '<span class="tag warn">剩 ' + left + '</span>')
      : '<span class="tag mute">无</span>';
    const why = g.reason ? ' <span class="hint">' + esc(g.reason) + '</span>' : '';
    return '<div style="padding:3px 0">' + esc(name) + ' ' + st + why + '</div>';
  }).join('');
  // 三闸都没设时不重复列三行「无」：一句话说清，行只在有闸时展开。
  out.push(ck.cooling ? legRows : '<div class="state" style="color:var(--ink-3)">三闸均无冷却</div>');

  return out.join('');
}

// 诊断弹窗请求序号：菜单里连点两个账号时，两个 GET 并发在飞。没有序号时
// 「先发的后到」会把后点的账号内容覆盖成前一个（diagWho 也一起错），用户看到的
// 是 A 的标题配 B 的数据或反之。每次 open/close 都推进序号，响应回来只认自己那一版。
let diagSeq = 0;

// closeDiag 收起诊断弹窗，并让所有在飞的诊断响应作废（序号推进）：
// 否则点开→立刻关掉→响应回来仍会写进隐藏弹窗，下次打开先闪一下上一账号的数据。
function closeDiag() {
  const veil = $('diagVeil');
  if (!veil) return;
  veil.dataset.seq = String(++diagSeq);
  veil.classList.remove('on');
}

async function openDiag(uid) {
  const veil = $('diagVeil');
  if (!veil) return;
  const body = $('diagBody');
  const seq = ++diagSeq;
  // 序号写到弹窗上：关闭动作（closeDiag）只需推进这个值即可让在飞的响应作废，
  // 不必去追踪每一个 pending promise。
  veil.dataset.seq = String(seq);
  veil.dataset.uid = uid;
  $('diagWho').textContent = uid;
  body.innerHTML = '<div class="state">读取中…</div>';
  veil.classList.add('on');
  try {
    const d = await api('accounts/' + encodeURIComponent(uid) + '/diagnostics');
    // 期间又点开了别的账号（或关掉了弹窗）：这份响应已过期，**整段丢弃**——
    // 包括 diagWho，否则标题会显示旧账号、正文是新账号，比不刷新更难排查。
    if (veil.dataset.seq !== String(seq)) return;
    // 形状闸：200 但拿不到 uid 说明不是我们认识的响应（代理/旧后端），按失败报。
    if (!d || !d.uid) throw new Error('诊断响应形状不对');
    $('diagWho').textContent = uid + ' · ' + new Date(d.now || Date.now()).toLocaleTimeString();
    body.innerHTML = renderDiagnostics(d);
  } catch (e) {
    // 过期响应连错误也不写：它描述的不是当前这个账号。
    if (veil.dataset.seq !== String(seq)) return;
    // 失败态必须与「空数据」视觉上分开：错误色 + 明确文案。
    body.innerHTML = '<div class="state err">诊断读取失败：' + esc(e.message) + '</div>';
  }
}

// 选号管线是否开启（overview.pipeline_enabled）：关闭时人工权重配了也不参与选号，
// 所以整块控件都不渲染，避免「配了却没生效」的误解。
let pipelineOn = false;

// 正在编辑的权重输入框（方案 C 的人工权重）：{ uid }。
// keyed 渲染后不再需要「整表冻结」——行节点与输入框都按 UID 复用，轮询只改内容。
// 这个标记仍保留：它是「用户正在敲这个框」的显式信号，更新函数据此绝不覆盖 value
//（document.activeElement 在极少数时序下会漏，双保险）。
let wgtEditing = null;

// setCellHTML 只在内容真的变化时写 innerHTML：
//   - 内容没变 → 零 DOM 变更，选区/焦点/CSS 过渡都不受轮询打扰；
//   - 单元格里有聚焦控件（例如「资料」按钮）→ 本轮跳过，失焦后自然对齐。
function setCellHTML(td, html) {
  if (!td) return;
  if (td.contains(document.activeElement)) return;
  if (td.__html === html) return;
  td.__html = html;
  td.innerHTML = html;
}

// 账号行的固定列骨架（与表头一一对应）：只建一次，之后只更新内容。
// 主列只回答「能不能用、还剩多少、现在有没有在跑」；选号信号、流量明细、设备与
// 额度细节收进紧跟其后的详情行（.det），按需展开——18 个号同时铺开这些字段，
// 主表会变成一眼读不出重点的墙。
// 操作列拆成「常用按钮组 + 权重输入槽 + 移除按钮」三段：权重输入框是常驻节点，
// 重建按钮组时不会连带把它摘掉（旧实现整表重建，正在输入的值和焦点一起丢）。
const ACC_COLS = [
  ['who', 'who'], ['status', ''], ['cred', 'cred'], ['expire', ''], ['usage', 'num usage-cell'],
  ['health', ''], ['acts', 'c-acts'],
];
// ACC_SPAN 详情行/空态的跨列数：所有列 + 行首健康色条格。
const ACC_SPAN = ACC_COLS.length + 1;
// 展开着详情的账号（按 UID 记，不靠 DOM）：keyed 渲染下轮询不会把展开状态洗掉。
const accOpen = new Set();

function createAccountRow(uid) {
  const tr = document.createElement('tr');
  tr.dataset.uid = String(uid);
  const mark = document.createElement('td');
  mark.className = 'mark';
  mark.setAttribute('aria-hidden', 'true');
  mark.innerHTML = '<i></i>';
  tr.appendChild(mark);
  for (const [col, cls] of ACC_COLS) {
    const td = document.createElement('td');
    if (cls) td.className = cls;
    td.dataset.col = col;
    if (col === 'who') {
      td.innerHTML = '<button class="xs disc" data-a="detail" aria-expanded="false" title="展开/收起该账号的选号信号、流量与设备细节">▸</button><span class="who-body"></span>';
    }
    if (col === 'acts') {
      td.innerHTML = '<div class="acts">' +
        '<span class="grp" data-col="act-main"></span>' +
        '<span class="wgt" hidden><input class="wgt-inp" type="number" min="0" step="0.1"></span>' +
        '<button class="xs danger" data-a="remove">移除</button></div>';
    }
    tr.appendChild(td);
  }
  return tr;
}

// detRow 详情行：与主行成对存在（紧跟其后），默认 hidden。
// 单独一行而不是塞进主行单元格：主表 7 列要窄，详情是 3 段并排的多行内容。
function createDetailRow(uid) {
  const tr = document.createElement('tr');
  tr.className = 'det';
  tr.dataset.det = String(uid);
  tr.hidden = true;
  const td = document.createElement('td');
  td.colSpan = ACC_SPAN;
  tr.appendChild(td);
  return tr;
}

// detailHTML 详情三段：① 选号信号（人工权重/份额窗/EMA/欠服务度）
// ② 流量与健康（窗口用量、退避阶梯计数、模型冷却）③ 额度与设备（到期额度、token、设备）。
// 全部只用 overview 已带回来的字段：拿不到的写「未观测」，不拿 0 冒充观测值。
function detailHTML(a) {
  const cellTxt = (k, v) => '<div class="det-kv"><span>' + esc(k) + '</span><b>' + v + '</b></div>';
  const ema = Number(a.ema || 0);
  const under = (a.under_service != null && ema > 0) ? Number(a.under_service) : null;
  // 管线关闭时整块说明「未启用」，避免把「0 次份额」读成「这个号被冷落」。
  const sig = [];
  if (!pipelineOn) {
    sig.push('<div class="det-note">选号管线当前关闭（全部账号按默认轮转），人工权重与份额信号不参与选号。</div>');
  } else {
    sig.push(cellTxt('人工权重', a.manual_weight ? esc(String(a.manual_weight)) : '<span class="det-mute">未设置（不参与人工层）</span>'));
    sig.push(cellTxt('60s 份额窗', (a.window_count != null ? a.window_count : 0) + ' 次'));
    sig.push(cellTxt('平滑权重 EMA', ema > 0 ? ema.toFixed(3) : '<span class="det-mute">未观测</span>'));
    sig.push(cellTxt('欠服务度', under != null ? under.toFixed(3) + '（越小越优先）' : '<span class="det-mute">未观测</span>'));
  }
  if (a.paused) sig.push('<div class="det-note">已暂停选号：不上对话流量，签到/保活照常。</div>');

  const u = a.usage;
  const flow = [];
  flow.push(cellTxt('近 ' + usageHours + 'h 调用', u ? fmtNum(u.requests) + ' 次' + (u.errors ? '（失败 ' + fmtNum(u.errors) + '）' : '') : '<span class="det-mute">无记录</span>'));
  flow.push(cellTxt('近 ' + usageHours + 'h Token', u && u.total_tokens ? fmtTok(u.total_tokens) : '<span class="det-mute">无记录</span>'));
  flow.push(cellTxt('平均延迟', u ? fmtMs(u.avg_latency_ms) : '<span class="det-mute">无记录</span>'));
  flow.push(cellTxt('吞吐', u ? fmtRate(u.avg_tokens_per_second) : '<span class="det-mute">无记录</span>'));
  flow.push(cellTxt('熔断连败 / 降权连败', (a.err_count || 0) + ' / ' + (a.degrade_count || 0)));
  if (a.cooling) {
    flow.push('<div class="det-note">冷却中' + (untilText(a.until) ? '（剩余 ' + untilText(a.until) + '）' : '') +
      (a.reason ? '：' + esc(a.reason) : '') + '</div>');
  }
  const mc = a.model_cool_until || {};
  const mcKeys = Object.keys(mc);
  if (mcKeys.length) {
    flow.push('<div class="det-note">模型级冷却：' + mcKeys.map(k => esc(k) + ' 至 ' +
      esc(new Date(mc[k]).toLocaleTimeString())).join('、') + '</div>');
  }

  const dev = [];
  if (isUSD(a)) {
    dev.push(cellTxt('额度（美元）', esc(fmtUSD(usdRemain(a))) + ' / ' + esc(fmtUSD(Number(a.limit_usd || 0)))));
  } else {
    dev.push(cellTxt('积分', (a.credits || 0) + (a.credits_total ? ' / ' + a.credits_total : '')));
  }
  dev.push(cellTxt('积分到期', a.expire ? esc(new Date(a.expire * 1000).toLocaleDateString()) +
    (a.expire_credits ? '（作废 ' + a.expire_credits + ' 分）' : '') : '<span class="det-mute">上游未给</span>'));
  dev.push(cellTxt('token 到期', a.token_expires_at ? esc(new Date(a.token_expires_at * 1000).toLocaleString()) : '<span class="det-mute">上游未给</span>'));
  dev.push(cellTxt('设备 ID', a.device_id ? esc(a.device_id) + (a.device_seed ? '（已换 ' + a.device_seed + ' 次）' : '') : '<span class="det-mute">—</span>'));
  const ck = [];
  if (a.checkin_cooling) ck.push('签到冷却' + (untilText(a.checkin_claim_until || a.checkin_until) ? ' 剩 ' + untilText(a.checkin_claim_until || a.checkin_until) : ''));
  if (untilText(a.checkin_pending_until) || untilText(a.pending_checkin)) ck.push('待复核 剩 ' + (untilText(a.checkin_pending_until) || untilText(a.pending_checkin)));
  if (untilText(a.checkin_status_until)) ck.push('复核冷却 剩 ' + untilText(a.checkin_status_until));
  if (a.checkin_last_rotate) ck.push('上次换指纹 ' + ago(a.checkin_last_rotate));
  if (ck.length) dev.push('<div class="det-note">签到：' + esc(ck.join(' · ')) + '</div>');

  return '<div class="det-wrap">' +
    '<div class="det-sec"><div class="det-h">选号信号</div>' + sig.join('') + '</div>' +
    '<div class="det-sec"><div class="det-h">流量与健康</div>' + flow.join('') + '</div>' +
    '<div class="det-sec"><div class="det-h">额度与设备</div>' + dev.join('') + '</div>' +
    '</div>';
}

// applyDetail 同步详情行：展开态与内容都按 UID 从 accOpen 恢复，
// 轮询更新内容但不动展开状态（用户展开着看，不该每 5s 被收起）。
// det 由 renderAccounts 负责摆位（紧跟主行），这里只管内容与展开标记。
function applyDetail(det, mainRow, a) {
  const uid = String(a.uid);
  det.dataset.det = uid;
  const open = accOpen.has(uid);
  det.hidden = !open;
  const btn = mainRow.querySelector('button[data-a="detail"]');
  if (btn) {
    btn.setAttribute('aria-expanded', open ? 'true' : 'false');
    btn.textContent = open ? '▾' : '▸';
  }
  if (!open) return;   // 收起时不渲染正文：18 行详情全渲染是白算 + 白占 DOM
  const td = det.firstElementChild;
  if (td) {
    const html = detailHTML(a);
    if (td.__html !== html) { td.__html = html; td.innerHTML = html; }
  }
}

// 正在编辑的权重输入框所属 uid（没有则返回空串）。
// 焦点在框里是硬信号；wgtEditing 是它的备份（activeElement 在极少数时序下会漏）。
function weightEditingUid() {
  const el = document.activeElement;
  if (el && el.closest) {
    const inp = el.closest('input.wgt-inp');
    const row = inp && inp.closest('tr[data-uid]');
    if (row) return String(row.dataset.uid);
  }
  return wgtEditing ? String(wgtEditing.uid) : '';
}

// 渲染器动手搬行/摘行之前先「接管」这一行的权重输入框。
//
// 真实 Chrome(143) 实测（2026-12-09）：对一个「用户改过值」的聚焦输入框，
// insertBefore 搬动其所在行、或 remove() 摘掉它，浏览器都会补发 change，而且
// **派发时 target.isConnected 仍然是 true**（节点还没摘完/已重新插入）。所以
// 「是否还在文档里」判别不了「用户提交」和「渲染器打断」——2026-12-07 那次
// 半截权重落库就是这条路径。唯一可靠的信号是：谁发起的这次 DOM 变更。
function takeOverWeightEdits(node) {
  if (!node || !node.querySelectorAll) return;
  for (const inp of node.querySelectorAll('input.wgt-inp')) inp.__wgtTakeover = true;
}

// 人工权重的编辑态与提交：focusin/focusout 记「谁在编辑」；change 时才落库。
// 抽成独立函数是为了让 node 侧的最小 DOM 测试能真跑这段（旧版写在 boot() 的匿名
// 监听器里，测试只能做字符串匹配，于是「守卫写了但无效」根本查不出来）。
function bindWeightEditing(tb) {
  if (!tb) return;
  // keyed 渲染不重建行，这层标记让更新函数在焦点判定有瞬时缝隙时也不覆盖
  // 用户敲到一半的值。
  tb.addEventListener('focusin', ev => {
    const inp = ev.target.closest('input.wgt-inp');
    if (!inp) return;
    // 新一轮编辑：上一轮被渲染器打断时留下的旧标记作废，否则会吞掉这次真提交。
    inp.__wgtTakeover = false;
    wgtEditing = { uid: inp.dataset.u };
  });
  tb.addEventListener('focusout', ev => {
    const inp = ev.target.closest('input.wgt-inp');
    if (!inp) return;
    // change 在 focusout 之前派发（同一轮 blur），这里只清编辑标记；
    // 提交还是丢弃由 change 处理器里的「接管标记」决定。
    wgtEditing = null;
  });
  // 回车 = 显式提交，与失焦走同一条路径（change 事件）。
  tb.addEventListener('keydown', ev => {
    if (ev.key !== 'Enter') return;
    const inp = ev.target.closest('input.wgt-inp');
    if (!inp) return;
    ev.preventDefault();
    inp.blur();
  });
  // 委托在 tbody 上：行被筛掉再回来时不需要重新绑。
  tb.addEventListener('change', async ev => {
    const inp = ev.target.closest('input.wgt-inp');
    if (!inp) return;
    // 渲染器接管（行被搬动/摘除）导致的 change：不是用户提交，半截值绝不落库，
    // 并把框里的值回滚成服务端回读值。判据不能是 isConnected（实测恒为 true）。
    if (inp.__wgtTakeover) {
      inp.__wgtTakeover = false;
      const acc = (accCache || []).find(x => String(x.uid) === String(inp.dataset.u));
      inp.value = acc && acc.manual_weight ? String(acc.manual_weight) : '';
      return;
    }
    const u = inp.dataset.u;
    const raw = (inp.value || '').trim();
    const v = raw === '' ? 0 : Number(raw);
    if (!Number.isFinite(v) || v < 0) {
      toast('权重必须是 >= 0 的数字', 'err');
      loadOverview(true);   // 回读服务端值，把非法输入抹掉
      return;
    }
    const acc = (accCache || []).find(x => String(x.uid) === String(u));
    if (acc && Number(acc.manual_weight || 0) === v) return;  // 没变，不打扰
    inp.disabled = true;
    try {
      const r = await api('accounts/' + encodeURIComponent(u) + '/weight',
        { method: 'POST', body: JSON.stringify({ weight: v }) });
      const applied = Number(r.manual_weight || 0);
      toast(applied > 0
        ? '人工权重已设为 ' + applied + (applied !== v ? '（已按上限夹取）' : '')
        : '已取消人工权重', 'ok');
    } catch (e) { toast(e.message, 'err'); }
    finally { inp.disabled = false; loadOverview(true); }
  });
}

// syncActionButtons 只在按钮清单（动作/文案/提示/禁用态）变化时重建按钮组：
// 状态没变的轮询不会把用户正聚焦的按钮换掉；真变了就重建并把焦点还给同名动作。
function syncActionButtons(box, items, uid) {
  if (!box) return;
  const sig = items.map(it => it.a + '|' + it.label + '|' + (it.title || '') + '|' + (it.disabled ? '1' : '0')).join('\u0001');
  if (box.__sig !== sig) {
    const activeA = box.contains(document.activeElement) ? document.activeElement.dataset.a : '';
    box.__sig = sig;
    box.innerHTML = items.map(it => '<button class="xs' + (it.danger ? ' danger' : '') + '" data-a="' + esc(it.a) + '"' +
      (it.disabled ? ' disabled' : '') + (it.title ? ' title="' + esc(it.title) + '"' : '') + '>' + esc(it.label) + '</button>').join('');
    if (activeA) {
      const back = box.querySelector('button[data-a="' + activeA + '"]');
      if (back) back.focus();
    }
  }
  for (const b of box.querySelectorAll('button[data-a]')) b.dataset.u = uid;
}

function updateAccountRow(tr, a) {
  const uid = String(a.uid);
  tr.dataset.uid = uid;
  tr.className = a.disabled ? 'off' : (a.cooling ? 'cool' : '');
  const cell = col => tr.querySelector('td[data-col="' + col + '"]');

  // 状态标签：禁用 / 暂停 / 冷却 / 签到域冷却（与旧实现同一套判据与文案）。
  const st = [];
  if (a.disabled) st.push(tag('bad', '已禁用'));
  else if (a.paused) st.push(tag('warn', '暂停选号', '不上对话流量；签到/保活照常'));
  else if (a.cooling) st.push(tag('warn', '冷却中', a.reason));
  else st.push(tag('ok', '可用'));
  if (a.paused && !a.disabled) st.push(tag('mute', '签到照常'));
  const claimLeft = untilText(a.checkin_claim_until);
  const statusLeft = untilText(a.checkin_status_until);
  const pendingLeft = untilText(a.checkin_pending_until) || untilText(a.pending_checkin);
  if (!a.disabled && a.checkin_cooling) {
    st.push(tag('warn', '签到冷却' + (claimLeft ? ' · 剩余 ' + claimLeft : ''),
      a.checkin_reason || '签到失败，已暂停自动签到'));
  }
  if (!a.disabled && pendingLeft) {
    st.push(tag('warn', '待复核 · 剩余 ' + pendingLeft, '签到已回执，等 status 复核翻转'));
  }
  if (!a.disabled && statusLeft) {
    st.push(tag('mute', '复核冷却 · 剩余 ' + statusLeft, 'status 域冷却，claim 不受影响'));
  }
  // 今日签到状态：只读查询过一次才显示（按需拉取，不点就没标记，也没额外上游请求）。
  const cs = checkinState[uid];
  if (!a.disabled && cs === true) st.push(tag('mute', '今日已签'));
  else if (!a.disabled && cs === false) st.push(tag('warn', '今日未签'));

  // 账号列：备注优先；备注占了主名位置时副行仍给真昵称，否则换个叫法就认不出来。
  // 写入目标是 .who-body（展开按钮是它的前置兄弟，重写单元格会把它摘掉）。
  const whoBody = tr.querySelector('.who-body');
  if (whoBody && !whoBody.contains(document.activeElement)) {
    const whoHtml = '<div class="nm">' + (a.realm === 'intl' ? '<span class="tag mute">国际</span> ' : '') +
      esc(a.remark || a.nickname || a.uid) +
      (a.group ? ' <span class="tag" title="分组：' + esc(a.group) + '（本地面板资料，不参与选号）">' + esc(a.group) + '</span>' : '') +
      '<button class="xs prof-btn" data-a="profile" data-u="' + esc(uid) + '" title="编辑备注名与分组">资料</button></div>' +
      '<div class="id">' + esc(a.remark && a.nickname ? a.nickname + ' · ' + a.uid : a.nickname || a.uid) + '</div>';
    if (whoBody.__html !== whoHtml) { whoBody.__html = whoHtml; whoBody.innerHTML = whoHtml; }
  }

  setCellHTML(cell('status'), st.join(' '));

  const cred = cell('cred');
  if (cred) cred.title = credTitle(a);
  setCellHTML(cred, credCell(a));

  setCellHTML(cell('expire'), expCell(a.expire));

  // 用量列：内容随每次轮询变；签名相同就整列不动（outerHTML 会换节点，必须节流）。
  const u = a.usage;
  const uSig = u ? [u.requests, u.errors, u.total_tokens, u.avg_latency_ms, u.avg_tokens_per_second, usageHours].join('|') : '';
  if (tr.dataset.usageSig !== uSig) {
    tr.dataset.usageSig = uSig;
    const uc = cell('usage');
    if (uc) uc.outerHTML = usageCell(u);
  }

  // 健康列：在途 / 熔断连败 / 累计成败 + 最近成功。「这个号还在不在干活」看的就是
  // 这一格，所以最近成功留在主列；更细的窗口用量、退避与设备信息进详情行。
  const health = cell('health');
  if (health) {
    health.title = '当前在途 ' + (a.in_flight || 0) + ' 个请求 · 累计成功 ' + (a.success_count || 0) +
      ' / 失败 ' + (a.err_total || 0) + '（自记录起） · 熔断连败 ' + (a.err_count || 0);
  }
  setCellHTML(health, '<span class="num">在途 ' + (a.in_flight || 0) + '</span>' +
    ' <span style="color:var(--ink-3)">·</span> ' +
    '<span class="num" style="color:var(--bad)">连败 ' + (a.err_count || 0) + '</span>' +
    '<div class="num" style="font-size:11px;color:var(--ink-3);margin-top:1px">' +
    '成功 ' + (a.success_count || 0) + ' / 失败 ' + (a.err_total || 0) + ' · ' + ago(a.last_success) + '</div>');

  // 操作列：常用动作按清单同步；「移除」常驻尾部；权重输入框常驻，编辑中不覆盖 value。
  const items = [
    { a: 'checkin', label: '签到', disabled: a.realm === 'intl', title: a.realm === 'intl' ? '国际版无签到' : '' },
    { a: 'balance', label: '刷新' },
    { a: 'refresh', label: '刷 token', title: '只给这个号换一张新 token（不动其它账号）' },
    { a: 'cred', label: '凭证', title: '看盘上这份凭证（脱敏）' },
    { a: 'diag', label: '诊断', title: '按需查看退避阶梯、模型冷却、签到三闸（只读）' },
    { a: 'rotate-device', label: '换指纹', title: '换一套签到/积分用的设备指纹；当前 ' + (a.device_id || '—') +
        (a.device_seed ? '（已换过 ' + a.device_seed + ' 次）' : '') },
  ];
  if (a.cooling) items.push({ a: 'clear-cooldown', label: '解除冷却' });
  if (a.disabled) items.push({ a: 'enable', label: '启用' });
  else items.push({ a: 'disable', label: '禁用', danger: true });
  if (!a.paused) items.push({ a: 'pause', label: '暂停选号', title: '不上对话流量；签到/保活/领权益照常' });
  else items.push({ a: 'unpause', label: '恢复选号' });
  syncActionButtons(tr.querySelector('[data-col="act-main"]'), items, uid);
  const rm = tr.querySelector('button[data-a="remove"]');
  if (rm) rm.dataset.u = uid;

  // 人工权重：只在管线开启且账号可用时出现。值来自服务端回读（超上限已被夹取）；
  // 输入中（焦点在框内或 wgtEditing 命中）绝不覆盖，失焦提交后由下一轮回读对齐。
  const slot = tr.querySelector('.wgt');
  if (slot) {
    const inp = slot.querySelector('input.wgt-inp');
    const editing = !!inp && (document.activeElement === inp || (wgtEditing && String(wgtEditing.uid) === uid));
    const show = pipelineOn && !a.disabled;
    if (!editing) {
      slot.hidden = !show;
      if (show) {
        const ema = Number(a.ema || 0);
        const under = (a.under_service != null && ema > 0) ? Number(a.under_service) : null;
        inp.dataset.u = uid;
        inp.title = '人工权重：>0 的号在人工权重层里独占抽签，按比例分流；0 = 取消。'
          + ' 60s 份额窗 ' + (a.window_count != null ? a.window_count : 0) + ' 次'
          + ' · 平滑权重 ' + (ema > 0 ? ema.toFixed(3) : '—')
          + ' · 欠服务度 ' + (under != null ? under.toFixed(3) + '（越小越优先）' : '—（未观测）');
        const want = a.manual_weight ? String(a.manual_weight) : '';
        if (inp.value !== want) inp.value = want;
      }
    }
  }
}

// createEmptyRow 空态行：用 DOM API 建而不是整表 innerHTML。
// 这样「空列表时显式摘掉残留行」就是唯一机制——删掉那两行会真的在屏幕上留下
// 已不存在/已被筛掉的账号行，测试抓得到（原先靠 innerHTML 顺带清空，那两行是死代码）。
function createEmptyRow() {
  const tr = document.createElement('tr');
  tr.dataset.empty = '';
  const td = document.createElement('td');
  td.colSpan = ACC_SPAN;
  td.innerHTML = '<div class="empty"><div class="big">没有可显示的账号</div>账号池为空时点右上角「添加账号」；也可清掉筛选/搜索条件</div>';
  tr.appendChild(td);
  return tr;
}

function renderAccounts(raw) {
  const tb = $('accBody');
  if (!tb) return;
  const list = sortAccounts(filterAccounts(raw || []));
  // 已删除的账号不能继续留在「展开态」里：accOpen 只增不减会记住不存在的 uid，
  // 同 uid 再次出现（删号后重建/导入同名号）时会莫名带着上一轮的展开状态。
  if (accOpen.size) {
    const live = new Set(list.map(a => String(a.uid)));
    for (const uid of accOpen) if (!live.has(uid)) accOpen.delete(uid);
  }
  // 空态单独一行；有数据时先摘掉，避免表底多一条「账号池是空的」。
  const emptyRow = tb.querySelector('tr[data-empty]');
  if (!list.length) {
    // keyed 渲染不会自动清旧行：账号被删光、或筛选/搜索命中 0 个时，
    // 必须显式摘掉残留的主行与详情行，否则屏幕上留着已不存在/已被筛掉的账号。
    for (const row of tb.querySelectorAll('tr[data-uid]')) {
      takeOverWeightEdits(row);   // 摘掉编辑中的行：紧接着补发的 change 不得落库
      row.remove();
    }
    for (const det of tb.querySelectorAll('tr.det[data-det]')) det.remove();
    if (!emptyRow) tb.appendChild(createEmptyRow());
    return;
  }
  if (emptyRow) emptyRow.remove();

  // keyed 更新：按 UID 复用行节点，只更新字段；顺序变化时才移动节点
  //（原地不动 = 焦点、输入框、按钮都不受轮询影响）。
  // 详情行跟着主行走：两者必须相邻，所以每次按「主行 + 详情行」成对摆放。
  const rows = new Map();
  for (const row of tb.querySelectorAll('tr[data-uid]')) rows.set(row.dataset.uid, row);
  const dets = new Map();
  for (const det of tb.querySelectorAll('tr.det[data-det]')) dets.set(det.dataset.det, det);
  // 有输入框正在编辑时本轮冻结顺序：搬动一个包含聚焦输入框的行会让浏览器补发
  // blur→change（实测 isConnected 仍为 true），半截值就会被当成用户提交——
  // 2026-12-07 那次事故同型。内容照常更新，顺序留到失焦后的下一轮再归位，
  // 顺带也避免排序在用户敲字时把这一行从脚下抽走。新行直接接到表尾。
  const orderFrozen = !!weightEditingUid();
  let cursor = tb.firstElementChild;
  const place = node => {
    if (node === cursor) { cursor = cursor.nextElementSibling; return; }
    tb.insertBefore(node, cursor);
  };
  for (const a of list) {
    const uid = String(a.uid);
    let row = rows.get(uid);
    if (row) rows.delete(uid);
    else row = createAccountRow(uid);
    updateAccountRow(row, a);
    let det = dets.get(uid);
    if (det) dets.delete(uid);
    else det = createDetailRow(uid);
    applyDetail(det, row, a);
    if (orderFrozen) {
      if (!row.parentNode) tb.appendChild(row);
      if (!det.parentNode) tb.appendChild(det);
    } else {
      place(row);
      place(det);
    }
  }
  // 被筛掉/已删除的账号：整行（含详情行）移除。先打接管标记再摘——浏览器会
  // 紧接着对编辑中的输入框补发 change（实测此时 isConnected 仍为 true）。
  for (const stale of rows.values()) {
    takeOverWeightEdits(stale);
    stale.remove();
    const d = dets.get(stale.dataset.uid);
    if (d) { takeOverWeightEdits(d); d.remove(); dets.delete(stale.dataset.uid); }
  }
  for (const stale of dets.values()) { takeOverWeightEdits(stale); stale.remove(); }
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
  tb.innerHTML = !rows.length
    ? '<tr><td colspan="5"><div class="empty">暂无到期信息（上游没给 expire，或余额已为 0）</div></td></tr>'
    : rows.slice(0, EXP_HEAD).map(r => rowHtml(r, false)).join('') +
      (rest.length
        ? '<tr class="pk-group-summary"><td colspan="5"><button type="button" class="pk-group-toggle"' +
          ' data-exp-rest="' + rest.length + '" aria-expanded="' + (expOpen ? 'true' : 'false') + '"></button></td></tr>' +
          rest.map(r => rowHtml(r, !expOpen)).join('')
        : '');
  applyExpToggle();
  if ($('expNote')) {
    const total = rows.reduce((s, r) => s + r.due, 0);
    $('expNote').textContent = rows.length ? rows.length + ' 个账号 · 该日到期合计 ' + fmtNum(total) : '—';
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

// heroCreditSummary 首页「当前可用积分」卡的纯数据：国内按积分、国际按美元额度分别合计。
// 两种单位不可换算，不能并成一个数；expire/expire_credits 是 Unix 秒，
// exp7 = 7 天内真正会作废的额度（优先 expire_credits，缺失时回退剩余总额）。
function heroCreditSummary(list, nowMs) {
  const now = Number.isFinite(nowMs) ? nowMs : Date.now();
  const mk = () => ({ count: 0, rem: 0, tot: 0, exp7: 0, earliest: 0 });
  const out = { cn: mk(), global: mk(), exp7: 0, earliestDays: null };
  for (const a of list || []) {
    if (!a) continue;
    const g = a.realm === 'intl' ? out.global : out.cn;
    g.count++;
    if (isUSD(a)) {
      const limit = Number(a.limit_usd || 0);
      g.rem += Math.max(0, limit - Number(a.used_usd || 0));
      g.tot += limit;
      continue;
    }
    const rem = Number(a.credits || 0);
    g.rem += rem;
    g.tot += Number(a.credits_total || 0);
    const expMs = Number(a.expire || 0) * 1000;
    if (!expMs || rem <= 0) continue;
    const due = Number(a.expire_credits || 0) > 0 ? Number(a.expire_credits) : rem;
    if (expMs - now <= 7 * 86400000) {
      out.exp7 += due;
      const days = Math.max(0, Math.round((expMs - now) / 86400000));
      if (out.earliestDays === null || days < out.earliestDays) out.earliestDays = days;
      if (!g.earliest || expMs < g.earliest) g.earliest = expMs;
    }
  }
  return out;
}

// renderRealmTile 写一张分域额度卡（值 / 账号数 / 到期行），口径按 usd 分支。
function renderRealmTile(valId, metaId, expId, info, usd) {
  const val = $(valId), meta = $(metaId), exp = $(expId);
  if (val) {
    val.textContent = !info.count ? '—'
      : (usd ? fmtUSD(info.rem) + ' / ' + fmtUSD(info.tot)
             : fmtNum(info.rem) + (info.tot ? ' / ' + fmtNum(info.tot) : ''));
  }
  if (meta) meta.textContent = info.count + ' 账号';
  if (exp) {
    if (!info.count) { exp.textContent = '暂无账号'; exp.className = 'rexp'; }
    else if (usd) { exp.textContent = '按量计费（美元）'; exp.className = 'rexp'; }
    else if (info.earliest) {
      const days = Math.max(0, Math.round((info.earliest - Date.now()) / 86400000));
      exp.textContent = '7日内到期（' + (days === 0 ? '今日' : days + ' 天后') + '）';
      exp.className = 'rexp ' + (days === 0 ? 'bad' : 'warn');
    } else { exp.textContent = '7日内无到期'; exp.className = 'rexp ok'; }
  }
}

// renderHeroCredits 填充首页积分概览卡（总额 / 7 日内到期徽标 / 国内·国际两张分域卡）。
function renderHeroCredits(list) {
  const s = heroCreditSummary(list, Date.now());
  if ($('sCredits')) $('sCredits').textContent = fmtNum(s.cn.rem) + (s.cn.tot ? ' / ' + fmtNum(s.cn.tot) : '');
  const badge = $('sCreditsExpBadge');
  if (badge) {
    badge.textContent = '7日内到期 ' + fmtNum(s.exp7);
    badge.className = 'hero-pct ' + (s.exp7 > 0 ? (s.earliestDays === 0 ? 'bad' : 'warn') : 'ok');
  }
  renderRealmTile('sCreditsCn', 'sCreditsCnMeta', 'sCreditsCnExp', s.cn, false);
  renderRealmTile('sCreditsGlobal', 'sCreditsGlobalMeta', 'sCreditsGlobalExp', s.global, true);
}

// ── 轮询并发保护（A1）────────────────────────────────────────────
// 5s 轮询与手动刷新会并发：慢响应晚到如果直接写 DOM，会把新数据覆盖成旧状态。
// seq 单调递增，响应回来只认「当前最后一次请求」；quiet（轮询）在途时直接跳过，
// 避免慢接口排队堆积。non-quiet（点刷新/动作后）照常发起，由 seq 保证最新者胜。
let ovSeq = 0, ovBusy = false, usSeq = 0, usBusy = false;

// 数据新鲜度（A2）：quiet 失败时没有任何提示，用户会把几分钟前的数字当实时。
// 顶部 banner 常驻到下一次成功，不用 toast（3.6s 就没了）。
const freshAt = { overview: 0, usage: 0 };
const staleSrc = {};
function fmtClock(ts) {
  return new Date(ts).toTimeString().slice(0, 8);
}
function syncStaleBanner() {
  const b = $('staleBanner');
  if (!b) return;
  const srcs = Object.keys(staleSrc);
  if (!srcs.length) {
    b.hidden = true;
    b.textContent = '';
    b.removeAttribute('title');
    return;
  }
  let last = 0;
  for (const s of srcs) last = Math.max(last, freshAt[s] || 0);
  b.hidden = false;
  b.textContent = '⚠ 数据已过期（最后成功 ' + (last ? fmtClock(last) : '—') + '）';
  b.title = srcs.map(s => (s === 'overview' ? '账号池' : '用量') + '：' + staleSrc[s].msg).join('\n');
}
function markFresh(src) {
  freshAt[src] = Date.now();
  delete staleSrc[src];
  syncStaleBanner();
}
function markStale(src, err) {
  staleSrc[src] = { msg: err ? String(err.message || err) : '' };
  syncStaleBanner();
}

// ── 需处理事项（alertBar，任务 B）────────────────────────────────
// 只回答「我现在要不要动手」：全部正常时整条隐藏（不占空白）。
// 顺序**严格按任务书**：无可用账号 > 签到待处理 > 已禁用 > 冷却中 > 排队 > 出口目录过期。
// 每条 chip 都可点击：账号类跳到账号表并套快捷筛选；排队/出口展开各自明细。
function alertChip(cls, text, act, title) {
  return '<span class="alert-chip ' + cls + '"' +
    (act ? ' data-act="' + act + '"' : '') +
    (title ? ' title="' + esc(title) + '"' : '') + '>' +
    '<i class="dot"></i>' + esc(text) + '</span>';
}

function renderAlertBar(d) {
  const bar = $('alertBar');
  if (!bar) return;
  const list = d.accounts || [];
  const total = Number(d.total || 0);
  const healthy = Number(d.healthy || 0);
  const chips = [];

  if (total > 0 && healthy === 0) {
    chips.push(alertChip('bad', '无可用账号', 'all-disabled', '全部账号都在冷却或已禁用，网关已无法接单'));
  }
  // 签到待处理：签到冷却中（未禁用）、claim 已回执等复核，或任一冷却窗未到点。
  const checkinPending = list.filter(a => !a.disabled &&
    (a.checkin_cooling || untilMs(a.pending_checkin) || untilMs(a.checkin_pending_until) ||
      untilMs(a.checkin_claim_until) || untilMs(a.checkin_status_until))).length;
  if (checkinPending > 0) chips.push(alertChip('warn', checkinPending + ' 个号签到待处理', 'filter-checkin', '签到冷却或等待复核翻转；不影响对话选号'));
  const disabled = list.filter(a => a.disabled).length;
  if (disabled > 0) chips.push(alertChip('bad', disabled + ' 个号已禁用', 'filter-disabled', '这些号完全下线：不接对话、不签到、不保活'));
  const cooling = list.filter(a => !a.disabled && a.cooling).length;
  if (cooling > 0) chips.push(alertChip('mute', cooling + ' 个号冷却中', 'filter-cooling', '临时熔断，等窗口结束自动恢复'));
  const pr = d.pressure || null;
  if (pr && Number(pr.queue_len || 0) > 0) {
    const ql = Number(pr.queue_len || 0), qc = Number(pr.queue_cap || 0);
    const full = qc > 0 && ql >= qc;
    chips.push(alertChip('warn', '排队 ' + ql + ' 人' + (full ? ' / 队列满' : ''),
      'pressure', '有请求在等号：容量已打满' + (qc > 0 ? '（队列上限 ' + qc + '）' : '') +
      '，看压力明细判断要不要加号'));
  }
  const eg = d.egress || null;
  // 只在真有问题时提示；「拉取时间 + 来源 + 版本」放 tooltip，正文不占地方。
  // 点击 chip 展开 #egressDetail（含完整状态表），不是死按钮。
  const egVer = eg ? (eg.catalog_version || eg.graph_version || '') : '';
  if (eg && eg.catalog_state === 'stale') {
    chips.push(alertChip('warn', '出口目录过期', 'egress',
      '出口回退目录快照已过期。来源 ' + (eg.catalog_source || '—') +
      ' · 拉取于 ' + (eg.catalog_fetched_at || '—') +
      ' · 版本 ' + (egVer || '—') + '。仍按旧目录兜底。'));
  } else if (eg && eg.enabled && Number(eg.edges || 0) === 0) {
    chips.push(alertChip('warn', '出口目录无可用边', 'egress',
      '目录已加载但没有任何可回退的出口边。来源 ' + (eg.catalog_source || '—') +
      ' · 拉取于 ' + (eg.catalog_fetched_at || '—') + ' · 版本 ' + (egVer || '—')));
  }

  bar.innerHTML = chips.join('');
  bar.hidden = chips.length === 0;
}

// 快捷筛选是隐式状态：不提示的话，被滤掉的账号看起来像「数据丢了」。
// 在账号池标题栏留一枚可清除的提示。
function updateQuickNote() {
  const n = $('accQuick');
  if (!n) return;
  const label = { checkin: '签到待处理', disabled: '已禁用', cooling: '冷却中' }[accQuickFilter] || '';
  if (!label) { n.hidden = true; n.innerHTML = ''; return; }
  n.hidden = false;
  n.innerHTML = '筛选：' + esc(label) + ' <button class="xs" data-clear="1" title="清除快捷筛选">清除</button>';
}

// ── 出口目录详情（任务 F 的「可点击」落地）────────────────────────
// alertBar 的出口 chip 不能是死按钮：点击展开这张只读状态表并滚动到位。
// 正常时整块隐藏（任务书：正常时完全不显示）。
let lastEgress = null, egressOpen = false;
function egressProblem(eg) {
  return !!eg && (eg.catalog_state === 'stale' || (eg.enabled && Number(eg.edges || 0) === 0));
}
function renderEgress(eg) {
  const box = $('egressDetail');
  if (!box) return;
  lastEgress = eg || null;
  if (!egressProblem(eg)) {
    egressOpen = false;
    box.hidden = true;
    box.innerHTML = '';
    return;
  }
  const state = { ok: '正常', stale: '过期（stale）', missing: '从未拉到（missing）', disabled: '已关闭（disabled）' }[eg.catalog_state] || eg.catalog_state || '—';
  const ver = eg.catalog_version || eg.graph_version || '';
  box.innerHTML = '<div class="mini-detail-title">出口回退目录</div>' +
    '<table><tbody>' +
    '<tr><th>状态</th><td>' + esc(state) + '</td></tr>' +
    '<tr><th>来源</th><td>' + esc(eg.catalog_source || '—') + '</td></tr>' +
    '<tr><th>拉取时间</th><td>' + esc(eg.catalog_fetched_at || '—') + '</td></tr>' +
    '<tr><th>版本</th><td>' + esc(ver || '—') + '</td></tr>' +
    '<tr><th>可用边</th><td>' + esc(String(eg.edges == null ? '—' : eg.edges)) + '</td></tr>' +
    '<tr><th>失败放行</th><td>' + (eg.catalog_fail_open ? '是（按旧目录兜底）' : '否') + '</td></tr>' +
    '</tbody></table>' +
    '<div class="mini-note">' + esc(eg.catalog_state === 'stale'
      ? '快照已过期，但回退仍按旧目录工作；每一步都缺少「目标地区确实有该模型」的证据。'
      : '目录已加载但没有可回退的出口边，跨区回退不会生效。') + '</div>';
  box.hidden = !egressOpen;
}

function toggleEgress(forceOpen) {
  const box = $('egressDetail');
  if (!box || !lastEgress) return;
  egressOpen = typeof forceOpen === 'boolean' ? forceOpen : !egressOpen;
  box.hidden = !egressOpen;
  if (!egressOpen) return;
  box.classList.remove('flash');
  void box.offsetWidth;          // 强制回流，连点两次也能重新闪
  box.classList.add('flash');
  setTimeout(() => box.classList.remove('flash'), 1300);
  box.scrollIntoView({ block: 'nearest' });
}

function onAlertBarClick(ev) {
  const c = ev.target.closest('.alert-chip');
  if (!c) return;
  const act = c.dataset.act;
  if (!act) return;
  if (act === 'pressure') { if (typeof togglePressure === 'function') togglePressure(true); return; }
  if (act === 'egress') { if (typeof toggleEgress === 'function') toggleEgress(true); return; }
  accQuickFilter = act === 'filter-disabled' ? 'disabled'
    : act === 'filter-checkin' ? 'checkin'
    : act === 'filter-cooling' ? 'cooling' : '';
  if (act === 'all-disabled') accQuickFilter = 'disabled';
  updateQuickNote();
  renderAccounts(accRaw);
}

function clearQuickFilter() {
  if (!accQuickFilter) return;
  accQuickFilter = '';
  updateQuickNote();
  renderAccounts(accRaw);
}

// ── 公平度摘要（任务 C）───────────────────────────────────────────
// overview.fairness = {accounts,total,gini,peak_ratio,top_share,...}。全部本地计算，
// 零上游请求。阈值：Gini>0.5 或 Top1>30% 说明流量明显压在少数号上 → 标黄。
function renderFairness(f) {
  const row = $('fairRow'), card = $('fairCard');
  if (!row || !card) return;
  if (!f || f.accounts == null || !Number(f.total || 0)) { row.hidden = true; return; }
  const gini = Number(f.gini || 0), peak = Number(f.peak_ratio || 0);
  // 后端 TopShare 是 0~1 的份额（b.Max/sum），阈值 30% 要换成百分数再比。
  const topPct = Number(f.top_share || 0) * 100;
  const bad = gini > 0.5 || topPct > 30;
  card.className = 'mini' + (bad ? ' warn' : '');
  card.innerHTML = 'Gini <b>' + gini.toFixed(2) + '</b> · 峰均 <b>' + peak.toFixed(2) + 'x</b>' +
    ' · Top1 <b>' + topPct.toFixed(1) + '%</b>' +
    (bad ? '<span>· 分布偏斜</span>' : '');
  card.title = 'Gini 越小越均匀（0=完全平均）；峰均比=最忙号是平均的几倍；Top1=最忙号吃的份额。'
    + ' 当前基于 ' + f.accounts + ' 个号、共 ' + f.total + ' 次请求。'
    + ' Gini>0.5 或 Top1>30% 时标黄。';
  row.hidden = false;
}

// ── 并发压力（任务 D）────────────────────────────────────────────
// overview.pressure = {global_in_flight,global_max,queue_len,queue_cap,models:[...]}。
// 老后端没有这个字段 → 整块隐藏，不占位。明细放展开区，默认收起。
let pressureOpen = false;

function renderPressure(pr) {
  const row = $('pressureRow'), btn = $('pressureCard'), det = $('pressureDetail');
  if (!row || !btn || !det) return;
  if (!pr) {
    row.hidden = true;
    btn.hidden = true;
    det.hidden = true;
    // 后端字段消失时把展开态一起复位：否则下次出现会「自动弹开」，
    // 用户没点过却多出一块明细。
    pressureOpen = false;
    btn.setAttribute('aria-expanded', 'false');
    return;
  }
  row.hidden = false;
  btn.hidden = false;
  const gf = Number(pr.global_in_flight || 0), gm = Number(pr.global_max || 0);
  const ql = Number(pr.queue_len || 0), qc = Number(pr.queue_cap || 0);
  btn.innerHTML = '在途 <b>' + gf + '</b>/' + (gm > 0 ? gm : '不限') +
    ' · 排队 <b>' + ql + '</b>' + (qc > 0 ? '/' + qc : '');
  // 只有真的有请求在等才标黄：在途接近上限是正常吞吐，排队才是「已经慢了」。
  btn.classList.toggle('warn', ql > 0);
  btn.title = '全池在途 ' + gf + ' / 上限 ' + (gm > 0 ? gm : '不限') +
    '；排队 ' + ql + ' / 上限 ' + (qc > 0 ? qc : '关闭') + '。点击展开分模型明细。';

  const models = Array.isArray(pr.models) ? pr.models : [];
  const body = models.length
    ? models.map(m => '<tr><td>' + esc(m.model || '—') + '</td>' +
      '<td>' + Number(m.in_flight || 0) + '</td>' +
      '<td>' + (Number(m.max || 0) > 0 ? Number(m.max) : '不限') + '</td>' +
      '<td>' + Number(m.waiting || 0) + '</td></tr>').join('')
    : '<tr><td colspan="4" class="empty">当前没有在途或排队的模型</td></tr>';
  det.innerHTML = '<table><thead><tr><th>模型</th><th>在途（全池）</th>' +
    '<th>单号上限</th><th>等待</th></tr></thead><tbody>' + body + '</tbody></table>';
  det.hidden = !pressureOpen;
}

function togglePressure(forceOpen) {
  const det = $('pressureDetail'), btn = $('pressureCard');
  if (!det || !btn) return;
  pressureOpen = typeof forceOpen === 'boolean' ? forceOpen : !pressureOpen;
  det.hidden = !pressureOpen;
  btn.setAttribute('aria-expanded', String(pressureOpen));
  if (pressureOpen) det.scrollIntoView({ block: 'nearest' });
}

async function loadOverview(quiet) {
  if (quiet && ovBusy) return;           // 轮询去重：上一次还没回来就不再压一条
  const seq = ++ovSeq;
  ovBusy = true;
  try {
    const d = await api('overview');
    if (seq !== ovSeq) return;           // 旧响应：已有更新的请求发出，直接丢弃
    // 形状闸：200 但 accounts 缺失/不是数组（代理错误页、截断 JSON 解析成 {}、
    // 未来接口改名）一律按失败处理。若退化成 `d.accounts || []`，就会把「读不到」
    // 渲染成「账号池是空的」：清空表格 + markFresh，比直接报错更危险。
    if (!overviewShapeOk(d)) throw new Error('overview 响应缺少 accounts 数组');
    const list = d.accounts;
    if (d.usage_hours) usageHours = d.usage_hours;
    $('sTotal').textContent = d.total;
    $('sHealthy').textContent = d.healthy;
    $('sCooling').textContent = d.cooling;
    $('sDisabled').textContent = d.disabled;
    if ($('sPaused')) $('sPaused').textContent = list.filter(a => a.paused && !a.disabled).length;
    const nCn = list.filter(a => a.realm !== 'intl').length;
    if ($('accCntAll')) $('accCntAll').textContent = list.length;
    if ($('accCntCn')) $('accCntCn').textContent = nCn;
    if ($('accCntIntl')) $('accCntIntl').textContent = list.length - nCn;
    renderHeroCredits(list);
    // 在途 / 排队（overview.pressure）：砍掉旧 stats 行后这两格进「实时运行」卡。
    const pr = d.pressure || {};
    const gf = Number(pr.global_in_flight || 0), gm = Number(pr.global_max || 0);
    const ql = Number(pr.queue_len || 0), qc = Number(pr.queue_cap || 0);
    if ($('sInFlight')) $('sInFlight').textContent = gf;
    if ($('sInFlightHint')) $('sInFlightHint').textContent = '上限 ' + (gm > 0 ? gm : '不限');
    if ($('sQueue')) $('sQueue').textContent = ql;
    if ($('sQueueHint')) $('sQueueHint').textContent = '上限 ' + (qc > 0 ? qc : '关闭');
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
    // 资料缓存与分组下拉：分组名只来自账号行（服务端按 UID 的 profiles.json 汇总），
    // 这里按字典序去重，末尾固定补「未分组」。
    accCache = list;
    accRaw = list;
    lastOverview = d;
    renderAlertBar(d);
    renderFairness(d.fairness);
    renderPressure(d.pressure);
    renderEgress(d.egress);
    pipelineOn = !!d.pipeline_enabled;
    accGroups = Array.from(new Set(list.map(a => a.group).filter(Boolean))).sort();
    const gsel = $('accGroup');
    if (gsel) {
      const keep = accGroupFilter;
      gsel.innerHTML = '<option value="">全部分组</option><option value="__ungrouped__">未分组</option>' +
        accGroups.map(g => '<option value="' + esc(g) + '">' + esc(g) + '</option>').join('');
      // 选中的组被删光了就退回「全部分组」，否则保持用户的选择。
      if (keep && keep !== '__ungrouped__' && !accGroups.includes(keep)) {
        accGroupFilter = ''; gsel.value = '';
      } else {
        gsel.value = keep;
      }
    }
    renderAccounts(list);
    markFresh('overview');
  } catch (e) {
    if (seq === ovSeq) markStale('overview', e);
    if (!quiet) toast(e.message, 'err');
  } finally {
    if (seq === ovSeq) ovBusy = false;
  }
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

/* ── 模型筛选/排序/搜索（抄自 WorkBuddy 面板，字段按 TRAE 载荷裁到实有项）─────
   模型目录一次拉全（十几条），筛选与排序全部在前端完成：改条件零延迟，也不会
   因为调一次筛选就打一次上游——/panel/api/models 是直连上游的实时查询，很贵。
   条件之间是 AND；每个条件为空即不参与判定。 */
let mdAll = [];
let mdFilter = { q: '', realm: '', fn: '', sort: 'default' };
// 通道（function）展示名：solo_work_lite = Work、solo_coder = Coder。
const FN_LABEL = { solo_work_lite: 'Work', solo_coder: 'Coder' };
function fnLabel(fn) { return FN_LABEL[fn] || fn || '—'; }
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
// mdRowHtml 单个模型行（纯渲染，便于独立测试）。
// 能力/状态做成胶囊挂在模型名下（照 WorkBuddy 的位置）：一列上游枚举（reasoning_model）
// 每行都长一样，读不出差别；拆成能扫的胶囊才有信息量。
function mdRowHtml(m) {
  const tip = m.name ? ' title="' + esc(m.name) + '"' : '';
  const caps = mdCaps(m);
  const capHtml = caps.length ? '<div class="id" style="margin-top:3px;white-space:normal">' +
    caps.map(c => tag(c[0], c[1], c[2])).join(' ') + '</div>' : '';
  return '<tr><td class="mark" aria-hidden="true"><i></i></td>' +
    '<td class="who"' + tip + '><div class="nm">' + esc(m.id) + '</div>' +
    (m.name ? '<div class="id">' + esc(m.name) + '</div>' : '') + capHtml + '</td>' +
    '<td>' + thinkCell(m) + '</td>' +
    '<td>' + tag('mute', fnLabel(m.function)) + '</td>' +
    // 倍率：上游基准积分倍率（客户端选择器同源）。没有就是上游没给，显示 — 而不是编一个数。
    // 0 是「限免」的合法值，不能用真值判断（否则限免行会掉成 —，唯一的信息正好被抹掉）。
    '<td class="num">' + (m.credit_rate != null ? '<b>' + m.credit_rate.toFixed(2) + '×</b>' : '—') + '</td>' +
    '<td class="num"' + (m.context_length_max ? ' title="声明口径 max ' + fmtNum(m.context_length_max) + '（本列显示的是 __dev 实际请求口径）"' : '') + '>' +
      (m.context_length ? Math.round(m.context_length / 1000) + 'K' : '—') + '</td>' +
    '<td class="num">' + (m.max_output_tokens ? Math.round(m.max_output_tokens / 1000) + 'K' : '—') + '</td></tr>';
}
function renderModels() {
  const tb = $('mdBody');
  const list = mdSortList(mdAll.filter(m => mdMatch(m)));
  if (!list.length) {
    tb.innerHTML = '<tr><td colspan="6"><div class="empty">' +
      (mdAll.length ? '没有符合当前筛选条件的模型' : '上游未返回模型') + '</div></td></tr>';
  } else {
    tb.innerHTML = list.map(m => mdRowHtml(m)).join('');
  }
  const filtered = list.length !== mdAll.length;
  // 限免是瞬时状态（促销一结束倍率就回原值），计数行也点一下，不用逐行找胶囊。
  const freeCount = mdAll.filter(m => m.free).length;
  $('mdCount').textContent = !mdAll.length ? ''
    : (filtered ? '命中 ' + list.length + ' / ' + mdAll.length + ' 个模型'
      : mdAll.length + ' 个模型') + (freeCount ? ' · ' + freeCount + ' 个限免' : '');
  $('mdCount').className = filtered ? 'note src-off' : 'note';
}
function resetModelFilter() {
  mdFilter = { q: '', realm: '', fn: '', sort: 'default' };
  $('mdQ').value = ''; $('mdRealm').value = ''; $('mdFn').value = ''; $('mdSort').value = 'default';
  renderModels();
}
async function loadModels() {
  const tb = $('mdBody');
  tb.innerHTML = '<tr><td colspan="6"><div class="empty">正在向上游查询…</div></td></tr>';
  try {
    const d = await api('models');
    mdAll = d.data || [];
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
    tb.innerHTML = '<tr><td colspan="6"><div class="empty">' + esc(e.message) + '</div></td></tr>';
    $('mdCount').textContent = '';
    $('mdNote').textContent = '查询失败';
  }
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
  reqError = '';                 // 成功即清错误态（重试成功后表格必须恢复正常）
  const a = m.archive || {};
  $('reqStats').innerHTML =
    usStat(fmtTok(m.completed), '已完成') +
    usStat(m.success_rate == null ? '—' : Number(m.success_rate).toFixed(1) + '%', '完成成功率') +
    usStat(m.http_success_rate == null ? '—' : Number(m.http_success_rate).toFixed(1) + '%', 'HTTP 成功率') +
    usStat(fmtMs(m.avg_duration_ms), '平均耗时') +
    usStat(String(m.in_flight || 0), '进行中') +
    usStat(fmtTok(a.files), '归档文件');
  $('reqNote').textContent = a.enabled
    ? 'JSONL 归档 ' + fmtBytes(a.bytes) + (a.dropped_writes ? ' · 丢弃 ' + a.dropped_writes + ' 条' : '') +
      (a.last_error ? ' · 错误：' + a.last_error : '')
    : '仅内存指标，JSONL 归档已关闭';

  reqEntries = entries || [];
  renderRequestTable();
}

// 请求记录接口失败：清掉上一轮的统计卡（否则数字继续留在页面上，看起来像本轮结果），
// 表格区渲染原因 + 重试。重试走 loadLogs（顺带刷新运行日志）。
function renderRequestError(err) {
  reqError = err ? String(err.message || err) : '未知错误';
  reqEntries = [];
  $('reqStats').innerHTML = '';
  $('reqNote').textContent = '请求记录接口读取失败';
  $('reqNote').className = 'note src-off';
  renderRequestTable();
}

function reqMatch(e, f) {
  f = f || reqFilter;
  if (f.outcome && String(e && e.outcome || '') !== f.outcome) return false;
  if (f.q) {
    const text = [e && e.client_ip, e && e.user_agent, e && e.model, e && e.account, e && e.request_id]
      .filter(Boolean).join(' ').toLowerCase();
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

function reqCreditCell(e) {
  if (!e || !e.credit_known) return '<span class="muted">—</span>';
  const v = Number(e.credit);
  return Number.isFinite(v) ? trimFixed(v.toFixed(2)) : '<span class="muted">—</span>';
}

function renderRequestTable() {
  const tb = $('reqBody');
  if (!tb) return;
  // 接口失败优先显示错误态：此时 reqEntries 是上一轮残留，拿它渲染会让「接口坏了」
  // 看起来像「数据就是这样」。只有成功且确实为空才说「暂无」。
  if (reqError) {
    tb.innerHTML = '<tr><td colspan="11" class="empty">' +
      '<div class="big" style="color:var(--bad)">读取失败：' + esc(reqError) + '</div>' +
      '<button class="xs" id="btnReqRetry">重试</button></td></tr>';
    const rb = tb.querySelector('#btnReqRetry');
    if (rb) rb.onclick = loadLogs;
    $('reqCount').textContent = '读取失败';
    $('reqCount').className = 'note src-off';
    return;
  }
  const list = reqEntries.filter(e => reqMatch(e));
  tb.innerHTML = list.map(e => {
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
      '<td class="num">' + reqCreditCell(e) + '</td>' +
      '<td>' + (rid ? '<span class="clip rid" title="' + esc(rid) + '">' + esc(rid) + '</span>' : '<span class="muted">—</span>') + '</td>' +
      '</tr>';
  }).join('') || '<tr><td colspan="11" class="empty">' +
      (reqEntries.length ? '没有符合当前筛选条件的请求记录' : '暂无请求记录') + '</td></tr>';

  const filtered = list.length !== reqEntries.length;
  // 归档里的旧条目没有来源字段（该功能上线前写入）：这时提示开关/历史原因，
  // 而不是让人以为筛选坏了。
  const hasSource = reqEntries.some(e => e && (e.client_ip || e.user_agent));
  $('reqCount').textContent = !reqEntries.length ? ''
    : (filtered ? '命中 ' + list.length + ' / ' + reqEntries.length + ' 条' : reqEntries.length + ' 条') +
      (hasSource ? '' : ' · 来源未记录');
  $('reqCount').className = (filtered || !hasSource) ? 'note src-off' : 'note';
}

function requestLogText(e) {
  const when = e && e.time ? new Date(e.time).toLocaleTimeString('zh-CN', { hour12: false }) : '—';
  const outcomeLabel = { success: '成功', http_error: 'HTTP 错误', stream_error: '流错误', interrupted: '中断' };
  const token = Number(e && e.total_tokens || 0) ||
    (Number(e && e.prompt_tokens || 0) + Number(e && e.completion_tokens || 0));
  let credit = 'credit —';
  if (e && e.credit_known) {
    const value = Number(e.credit);
    if (Number.isFinite(value)) credit = String(Number(value.toFixed(2))) + ' credit';
  }
  return [
    when,
    String(e && e.status || '—') + ' ' + (outcomeLabel[e && e.outcome] || (e && e.outcome) || '—'),
    e && e.model || '—',
    e && e.account || '—',
    e && e.client_ip || '—',
    e && e.user_agent || '—',
    fmtMs(e && e.duration_ms),
    fmtTok(token) + ' tok',
    credit,
    cacheRateText(e && e.cache_hit_tokens, e && e.cache_miss_tokens) === '—' ? '' : '命中 ' + cacheRateText(e && e.cache_hit_tokens, e && e.cache_miss_tokens),
    e && e.request_id || '—',
  ].filter(Boolean).join(' | ');
}

/* 请求记录筛选控件（与 WB 同款：搜索防抖 150ms——最多 1000 行重渲染，不必每键一次）。 */
let reqQTimer = null;
let reqFilter = { q: '', outcome: '' };
let reqEntries = [];
// 请求记录接口的错误文本（空 = 上一轮成功）。与 reqEntries 分开存：失败时 entries
// 可能还是上一轮的残留，不能拿它冒充本轮结果。
let reqError = '';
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

/* ── 请求事件（独立大屏）─────────────────────────────────────────────
   与「运行日志」里的请求记录表并存：
     - 运行日志那张 = 进程内最近 N 条 + 时间区间，回答「刚刚发生了什么」；
     - 这一张 = 归档口径的多列大屏，回答「这一轮到底发了什么、命中多少缓存、
       是哪个执行器、上下文长什么样」。
   两者共用同一个 /panel/api/request_logs，区别只在取数与呈现：这里不带时间区间
   （limit 就是唯一维度，与 WB 的事件页一致），筛选放在前端做（最多 1000 行）。
   事件条目本身不含 context 字段（本仓 reqlog.Event 没有这一维），所以点行展开时
   只渲染事件自身的完整字段，而不是伪造一段不存在的会话上下文。 */
let rawEventsData = [];
let eventRows = [];          // 当前筛选后的行序，与表格 data-ev 下标一一对应

function eventPref(key, val) {
  const k = 'tw2a_ev_' + key;
  try {
    if (val === undefined) return localStorage.getItem(k) || '';
    if (val === '') localStorage.removeItem(k); else localStorage.setItem(k, val);
  } catch (e) {}
  return '';
}

async function loadEvents() {
  const tb = $('eventTableBody');
  if (!tb) return;
  const limit = ($('eventFilterLimit') && $('eventFilterLimit').value) || 100;
  try {
    const res = await api('request_logs?limit=' + encodeURIComponent(limit));
    rawEventsData = res.entries || [];
    populateEventFilters(rawEventsData);
    renderEventTable();
  } catch (err) {
    // 不能把失败渲染成「共 0 条事件」：归档没开和查询出错是两回事。
    rawEventsData = [];
    eventRows = [];
    if ($('eventBadge')) $('eventBadge').textContent = '读取失败';
    tb.innerHTML = '<tr><td colspan="11" class="empty">' +
      (err.status === 501 ? '请求日志未启用（面板未挂载 RequestLog）'
        : '读取失败：' + esc(err.message || String(err))) + '</td></tr>';
  }
}

// populateEventFilters 按当前这批事件重建两个下拉。选项不落盘：模型/来源是一次性
// 查询条件，记住反而容易指向已经不存在的值（与 WB 事件页同一判断）。
function populateEventFilters(list) {
  const modelSel = $('eventFilterModel');
  const acctSel = $('eventFilterAccount');
  if (!modelSel || !acctSel) return;
  const currModel = modelSel.value;
  const currAcct = acctSel.value;
  const models = new Set();
  const accts = new Set();
  list.forEach(e => {
    if (e && e.model) models.add(e.model);
    if (e && e.account) accts.add(e.account);
  });

  let mOpt = '<option value="">全部（' + models.size + '）</option>';
  Array.from(models).sort().forEach(m => {
    mOpt += '<option value="' + esc(m) + '"' + (m === currModel ? ' selected' : '') + '>' + esc(m) + '</option>';
  });
  modelSel.innerHTML = mOpt;

  let aOpt = '<option value="">全部（' + accts.size + '）</option>';
  Array.from(accts).sort().forEach(a => {
    aOpt += '<option value="' + esc(a) + '"' + (a === currAcct ? ' selected' : '') + '>' + esc(a) + '</option>';
  });
  acctSel.innerHTML = aOpt;
}

function eventSucceeded(e) {
  if (!e) return false;
  if (e.ok) return true;
  const s = Number(e.status || 0);
  return s >= 200 && s < 300;
}

function renderEventTable() {
  const tb = $('eventTableBody');
  if (!tb) return;
  const modelFilter = ($('eventFilterModel') && $('eventFilterModel').value) || '';
  const acctFilter = ($('eventFilterAccount') && $('eventFilterAccount').value) || '';
  const statusFilter = ($('eventFilterStatus') && $('eventFilterStatus').value) || '';

  const filtered = rawEventsData.filter(e => {
    if (modelFilter && e.model !== modelFilter) return false;
    if (acctFilter && e.account !== acctFilter) return false;
    if (statusFilter === 'success' && !eventSucceeded(e)) return false;
    if (statusFilter === '429' && Number(e.status) !== 429) return false;
    if (statusFilter === 'error' && eventSucceeded(e)) return false;
    return true;
  });

  if ($('eventBadge')) $('eventBadge').textContent = '共 ' + filtered.length + ' 条事件';
  if (!filtered.length) {
    eventRows = [];
    tb.innerHTML = '<tr><td colspan="11" class="empty">' +
      (rawEventsData.length ? '没有符合当前筛选条件的事件' : '暂无请求事件（新请求产生后会出现在这里）') + '</td></tr>';
    return;
  }

  eventRows = filtered;
  tb.innerHTML = filtered.map((e, i) => {
    const d = e && e.time ? new Date(e.time) : null;
    const okDate = d && !isNaN(d.getTime());
    const tStr = okDate ? [d.getHours(), d.getMinutes(), d.getSeconds()].map(n => String(n).padStart(2, '0')).join(':') : '—';
    const dStr = okDate ? (d.getFullYear() + '/' + (d.getMonth() + 1) + '/' + d.getDate()) : '';

    const acct = (e && e.account) || '';
    const model = (e && e.model) || '—';

    let resTag = '<span class="tag ok">成功</span>';
    const status = Number((e && e.status) || 0);
    if (status === 429) {
      resTag = '<span class="tag warn">429 限流</span>';
    } else if (status && !eventSucceeded(e)) {
      resTag = '<span class="tag bad">' + esc(status) + ' 错误</span>';
    } else if (!status) {
      resTag = '<span class="tag mute">—</span>';
    }

    const proto = (e && e.mode === 'stream') || (e && e.path && String(e.path).includes('responses')) ? 'SSE' : 'POST';
    const path = String((e && e.path) || '/chat').replace(/^\/v1/, '');

    const dur = fmtMs(e && e.duration_ms);
    const ttfb = e && e.ttfb_ms ? '首字 ' + fmtMs(e.ttfb_ms) : '—';

    let tps = '—';
    const comp = Number((e && e.completion_tokens) || 0);
    if (comp > 0) {
      const genMs = Math.max(100, Number((e && e.duration_ms) || 0) - Number((e && e.ttfb_ms) || 0));
      tps = (comp / genMs * 1000).toFixed(1) + ' t/s';
    }

    const total = Number((e && e.total_tokens) || 0) || (Number((e && e.prompt_tokens) || 0) + comp);
    const hit = Number((e && e.cache_hit_tokens) || 0);
    const miss = Number((e && e.cache_miss_tokens) || 0);
    const cacheRate = cacheRateText(hit, miss);
    const ip = (e && e.client_ip) || '';
    const ua = (e && e.user_agent) || '';

    return '<tr data-ev="' + i + '" title="点击查看该请求的完整字段">' +
      '<td class="time-cell"><div class="t-time">' + esc(tStr) + '</div>' +
        (dStr ? '<div class="t-date">' + esc(dStr) + '</div>' : '') + '</td>' +
      '<td><div class="acct-cell"><span>' + esc(acct || '—') + '</span></div></td>' +
      '<td class="model-cell"><div class="m-name">' + esc(model) + '</div></td>' +
      '<td>' + resTag + '</td>' +
      '<td><span class="req-tag">' + esc(proto) + '</span><div class="req-path-sub">' + esc(path) + '</div></td>' +
      '<td><div class="metric-main">' + esc(dur) + '</div><div class="metric-sub">' + esc(ttfb) + '</div></td>' +
      '<td><div class="metric-main">' + esc(tps) + '</div></td>' +
      '<td class="token-cell"><div class="tok-total">' + esc(fmtTok(total)) + '</div>' +
        '<div class="token-breakdown">' +
          '<div class="token-breakdown-row"><span class="tok-in">↑ ' + esc(fmtTok(e && e.prompt_tokens)) + '</span></div>' +
          '<div class="token-breakdown-row"><span class="tok-out">↓ ' + esc(fmtTok(comp)) + '</span></div>' +
        '</div></td>' +
      '<td class="cache-cell"><div class="cache-rate">' + esc(cacheRate) + '</div>' +
        '<div class="cache-breakdown">' +
          '<div><span class="cache-hit">命中 ' + esc(fmtTok(hit)) + '</span></div>' +
          '<div><span class="cache-miss">未命中 ' + esc(fmtTok(miss)) + '</span></div>' +
        '</div></td>' +
      '<td>' + (ip ? '<code class="ip-mono">' + esc(ip) + '</code>' : '<span class="muted">—</span>') + '</td>' +
      '<td>' + (ua ? '<div class="ua-cell" title="' + esc(ua) + '">' + esc(ua) + '</div>' : '<span class="muted">—</span>') + '</td>' +
      '</tr>';
  }).join('');
}

// renderEventDetail 展开单条事件的全部字段。逐行「键 → 值」，不做美化猜测：
// 这是排查现场，原值比排版重要（token/credit 这类数值尤其不能被四舍五入藏掉）。
function renderEventDetail(e) {
  if (!e) return '<div class="ev-ctx-empty">没有这条事件的数据</div>';
  const skip = { context: 1 };
  const rows = Object.keys(e).filter(k => !skip[k]).sort().map(k => {
    let v = e[k];
    if (v === null || v === undefined || v === '') return '';
    if (typeof v === 'object') v = JSON.stringify(v, null, 2);
    if (typeof v === 'boolean') v = v ? 'true' : 'false';
    return '<div class="ev-ctx-msg"><span class="ev-ctx-role">' + esc(k) + '</span><pre>' + esc(v) + '</pre></div>';
  }).filter(Boolean).join('');
  return '<div class="ev-ctx">' + (rows || '<div class="ev-ctx-empty">这条事件没有可展示的字段</div>') + '</div>';
}

function bindEventPage() {
  if ($('eventTableBody')) {
    $('eventTableBody').onclick = ev => {
      const tr = ev.target.closest('tr[data-ev]');
      if (!tr) return;
      const e = eventRows[Number(tr.dataset.ev)] || null;
      if ($('evCtxHint')) {
        const bits = [];
        if (e && e.time) bits.push(new Date(e.time).toLocaleString('zh-CN', { hour12: false }));
        if (e && e.path) bits.push(e.path);
        if (e && e.model) bits.push(e.model);
        if (e && e.request_id) bits.push('rid ' + e.request_id);
        $('evCtxHint').textContent = bits.join(' · ');
      }
      if ($('evCtxBody')) $('evCtxBody').innerHTML = renderEventDetail(e);
      if ($('evCtxVeil')) $('evCtxVeil').classList.add('on');
    };
  }
  if ($('btnEvCtxClose')) $('btnEvCtxClose').onclick = () => $('evCtxVeil').classList.remove('on');
  if ($('evCtxVeil')) {
    $('evCtxVeil').onclick = ev => { if (ev.target === $('evCtxVeil')) $('evCtxVeil').classList.remove('on'); };
  }

  if ($('eventFilterModel')) $('eventFilterModel').onchange = renderEventTable;
  if ($('eventFilterAccount')) $('eventFilterAccount').onchange = renderEventTable;
  if ($('eventFilterStatus')) {
    const saved = eventPref('status');
    if (saved) $('eventFilterStatus').value = saved;
    $('eventFilterStatus').onchange = () => {
      eventPref('status', $('eventFilterStatus').value);
      renderEventTable();
    };
  }
  if ($('eventFilterLimit')) {
    const saved = eventPref('limit');
    if (saved) $('eventFilterLimit').value = saved;
    $('eventFilterLimit').onchange = () => {
      eventPref('limit', $('eventFilterLimit').value);
      loadEvents();
    };
  }
  if ($('btnEventClearFilters')) {
    $('btnEventClearFilters').onclick = () => {
      if ($('eventFilterModel')) $('eventFilterModel').value = '';
      if ($('eventFilterAccount')) $('eventFilterAccount').value = '';
      if ($('eventFilterStatus')) $('eventFilterStatus').value = '';
      // 记住的状态也是筛选条件的一部分：只清下拉不清偏好，下次打开会把「错误」选回去。
      eventPref('status', '');
      renderEventTable();
    };
  }
  if ($('btnEventRefresh')) $('btnEventRefresh').onclick = loadEvents;
  if ($('btnEventExport')) {
    $('btnEventExport').onclick = () => {
      const blob = new Blob([JSON.stringify(rawEventsData, null, 2)], { type: 'application/json' });
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = 'request-events-' + new Date().toISOString().slice(0, 10) + '.json';
      a.click();
      URL.revokeObjectURL(url);
    };
  }
}

/* ── 日志（频道：全部/任务/对话/系统）─────────────────────────────── */
/* logLevel 按**文本关键字**推断级别（error/warn/其余）。
   后端日志没有级别字段，这里绝不冒充「后端等级」：UI 上写明「按关键字推断」，
   并给每行 title 说明命中原因。宁可粗，也不假装精确。 */
// logLvPass 「警告以上」要含错误行——只匹配 warn 会漏掉更该看的 error。
function logLvPass(lv) {
  if (logLv === 'all') return true;
  if (logLv === 'warn') return lv === 'warn' || lv === 'error';
  return lv === 'error';
}

function logLevel(e) {
  const t = String((e && e.text) || '');
  if (/error|失败|错误|panic|fatal/i.test(t)) return 'error';
  if (/warn|冷却|熔断|重试|退避|超时/i.test(t)) return 'warn';
  return 'info';
}

/* ── 日志（频道：全部/任务/对话/系统；级别：全部/警告/仅错误）───────────── */
// ── 请求事件 / 系统日志 合页页签（与 WorkBuddy 面板的运行日志页同构）──────────
// 默认落在「请求事件」：它是排障先看的那一屏；「系统日志」里保留请求记录表 + 运行日志环。
let logTab = 'events';

function setLogTab(t) {
  logTab = (t === 'sys' || t === 'errors') ? t : 'events';
  const tabs = $('logTabs');
  if (tabs) {
    tabs.querySelectorAll('button[data-ltab]').forEach(b => {
      const on = b.dataset.ltab === logTab;
      b.classList.toggle('on', on);
      b.setAttribute('aria-selected', String(on));
    });
  }
  ['events', 'errors', 'sys'].forEach(k => {
    const el = $('logPane' + k[0].toUpperCase() + k.slice(1));
    if (el) el.hidden = logTab !== k;
  });
}

// loadLogTab 只拉当前页签的数据：5s 轮询不再为一个看不见的页签打接口。
function loadLogTab() {
  if (logTab === 'sys') return loadLogs();
  if (logTab === 'errors') return loadErrors();
  return loadEvents();
}

// 错误汇总：后端已聚合排序，这里只渲染（与 WorkBuddy 面板同名页同构）。
async function loadErrors() {
  const tb = $('errBody');
  if (!tb) return;
  try {
    const d = await api('error_summary');
    renderErrorSummary(d);
  } catch (err) {
    tb.innerHTML = '<tr><td colspan="7" class="empty">读取失败：' + esc(err.message || String(err)) + '</td></tr>';
    if ($('errNote')) $('errNote').textContent = '读取失败';
    if ($('errTabBadge')) $('errTabBadge').hidden = true;
  }
}

function renderErrorSummary(d) {
  const rows = (d && d.rows) || [];
  const badge = $('errTabBadge');
  if (badge) {
    badge.textContent = String(rows.length);
    badge.hidden = rows.length === 0;
  }
  const tb = $('errBody');
  if (tb) {
    tb.innerHTML = rows.length ? rows.map(r =>
      '<tr class="' + (r.sev === 'bad' ? 'lv-e' : r.sev === 'warn' ? 'lv-w' : '') + '">' +
      '<td>' + esc(r.account || '—') + '</td>' +
      '<td>' + esc(r.kind) + '</td>' +
      '<td>' + esc(r.code || '—') + '</td>' +
      '<td>' + esc(r.model || '—') + '</td>' +
      '<td class="num">' + r.count + '</td>' +
      '<td>' + esc(r.last || '—') + '</td>' +
      '<td class="sample" title="' + esc(r.sample_full || r.sample || '') + '">' + esc(r.sample || '') + '</td></tr>'
    ).join('') : '<tr><td colspan="7" style="color:var(--ink-3)">窗口内没有 WARN/ERR</td></tr>';
  }
  if ($('errNote')) {
    $('errNote').textContent = d ? '扫描 ' + (d.scanned || 0) + ' 行 · ' + rows.length + ' 类 · 截至 ' + (d.updated_at || '—') : '—';
  }
}

async function loadLogs() {
  const box = $('logBox');
  const atEnd = box.scrollTop + box.clientHeight >= box.scrollHeight - 24;
  const limit = ($('reqLimit') && $('reqLimit').value) || 100;
  // 时间范围由归档侧过滤（不是前端筛已拉取的条目）：区间落在更早的时间段时，
  // 「最近 N 条」里根本不会有那些记录，必须让服务端按时间取。
  const rq = trangeQuery('reqRange');
  rq.set('limit', limit);
  try {
    // 请求记录单独 catch：失败必须如实显示「读取失败」，不能吞成空数组——
    // 那会让「接口坏了」和「真的没有请求」长得一模一样（旧实现就是这个 bug）。
    const reqP = api('request_logs?' + rq.toString()).then(
      rows => ({ ok: true, rows }),
      err => ({ ok: false, err }));
    const [d, reqRes] = await Promise.all([api('logs'), reqP]);
    if (reqRes.ok) {
      // 条目一律用服务端这一次返回的 entries：本仓 /panel/api/request_logs 在归档关闭时
      // 会**自己**回落到进程内最近事件并按同一套条件筛选（见 internal/panel/panel.go）。
      // 与 WB 面板唯一的差别就在这里——WB 的后端在归档关闭时不回落（回空），所以它必须
      // 自己改读 metrics.recent；本仓读了就会把筛选条件之外的请求显示出来。
      const metrics = reqRes.rows.metrics || {};
      const recent = reqRes.rows.entries || [];
      renderRequestMetrics(metrics, recent);
    } else {
      renderRequestError(reqRes.err);
    }
    const all = d.entries || [];
    const lvCount = { error: 0, warn: 0 };
    for (const e of all) {
      const l = logLevel(e);
      if (l === 'error') lvCount.error++;
      else if (l === 'warn') lvCount.warn++;
    }
    const entries = all.filter(e => (logCh === 'all' || e.ch === logCh) && logLvPass(logLevel(e)));
    box.innerHTML = entries.length
      ? entries.map(e => {
        const lv = logLevel(e);
        const lvl = lv === 'error' ? ' e' : lv === 'warn' ? ' w' : '';
        const ts = e.ts ? new Date(e.ts).toLocaleTimeString('zh-CN', { hour12: false }) : '';
        const ch = logCh === 'all'
          ? '<i class="lch c-' + esc(e.ch) + '">' + esc({ task: '任务', chat: '对话', sys: '系统' }[e.ch] || e.ch) + '</i>'
          : '';
        return '<span class="ln' + lvl + '" title="级别按文本关键字推断：' +
          (lv === 'error' ? 'error/失败/错误/panic' : lv === 'warn' ? 'warn/冷却/熔断/重试/退避/超时' : '未命中错误/警告关键字') +
          '">' + ch + esc(ts + ' ' + e.text) + '</span>';
      }).join('')
      : '<span style="color:var(--ink-3)">' + (all.length ? '当前筛选下没有日志' : '暂无日志') + '</span>';
    if (logPin && atEnd) box.scrollTop = box.scrollHeight;
    const counts = {};
    for (const e of all) counts[e.ch] = (counts[e.ch] || 0) + 1;
    // 说明「显示的是筛选后的子集」：只报总行数会让人以为筛选没生效。
    const scope = logCh === 'all'
      ? '任务 ' + (counts.task || 0) + ' · 对话 ' + (counts.chat || 0) + ' · 系统 ' + (counts.sys || 0)
      : ({ task: '任务', chat: '对话', sys: '系统' }[logCh] || logCh) + ' ' + all.filter(e => e.ch === logCh).length;
    const lvText = logLv === 'all'
      ? '错误 ' + lvCount.error + ' · 警告 ' + lvCount.warn
      : (logLv === 'error' ? '错误' : '警告以上') + ' ' + entries.length;
    $('logNote').textContent = '显示 ' + entries.length + ' / ' + all.length + ' 行 · ' + lvText + '（级别按文本推断） / ' + scope;
  } catch (e) { /* 概览已提示 */ }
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
/* fmtCredits 估算积分：小值（一次小请求）保留到 4 位才看得见，大值砍到 2 位。
   0 / 缺值显示 —：0 积分与「这个模型没收录单价」在界面上不该混淆，后者带 title。 */
function fmtCredits(v) {
  const n = Number(v || 0);
  if (!Number.isFinite(n) || n === 0) return '<span style="color:var(--ink-3)" title="没有可计价的调用，或该模型未收录单价">—</span>';
  const s = n >= 10 ? n.toFixed(2) : n >= 0.01 ? n.toFixed(3) : n.toFixed(4);
  return s.replace(/\.?0+$/, '');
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

/* fmtHit 缓存命中率单元格。口径与图表一致：hit / prompt，且**只在有样本的桶上算**。
   上游没报（cache_samples=0）时显示 —，不拿 0 当 0%——「没观测到」不是「全未命中」。 */
function fmtHit(a) {
  const s = Number((a && a.cache_samples) || 0);
  const pt = Number((a && a.prompt_tokens) || 0);
  if (!s || !pt) return '<span style="color:var(--ink-3)" title="上游没报缓存字段（无样本）">—</span>';
  const hit = Number((a && a.cache_hit_tokens) || 0);
  const r = Math.max(0, Math.min(1, hit / pt)) * 100;
  // 两个 0 长得一样但含义完全不同，必须分开说（2026-12-04 实测踩到）：
  //   samples=0         → 上游没回缓存字段 = 没观测到，显示「—」
  //   samples>0, hit=0  → 上游**明确回报** 0 命中 = 这条渠道没开前缀缓存
  // 后者如果只显示「0.0%」，人会以为是面板坏了或者自己没找对地方。
  const t = hit === 0
    ? '上游明确回报 0 命中（' + s + ' 个样本，prompt ' + fmtNum(pt) + '）\n' +
      '即上游 SSE 不报缓存数——不是没有缓存，也不是面板没统计到。\n' +
      '（Trae 的真实命中率只能从计费账单查，见 config.billing 回查开关）'
    : '命中 ' + fmtNum(hit) + ' / prompt ' + fmtNum(pt) + '（' + s + ' 个样本）';
  const label = r.toFixed(1) + '%' + (hit === 0 ? ' <span style="color:var(--ink-3);font-size:11px">未上报</span>' : '');
  return '<span title="' + esc(t) + '">' + label + '</span>';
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
    '<th class="num">缓存命中率</th>' +
    '<th class="num" title="按官方计费公式推算：输入/输出/缓存命中 token × 各自单价（积分/百万）。' +
    '上游 token_usage 帧里没有积分字段，所以这是估算，不是回报值；未收录单价的模型不计入。">' +
    '积分≈</th>' +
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
    '<td class="num">' + fmtCredits(a.credits) + '</td>' +
    (withPerf
      ? '<td class="num">' + fmtMs(a.avg_latency_ms) + '</td>' +
        '<td class="num">' + fmtRate(a.avg_tokens_per_second) + '</td>'
      : '') +
    '</tr>';
}
function usEmpty(tb, cols, msg) {
  tb.innerHTML = '<tr><td colspan="' + cols + '"><div class="empty">' + esc(msg) + '</div></td></tr>';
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
    const hit = Number(p.cache_hit_tokens || 0), samples = Number(p.cache_samples || 0);
    pts.push({
      ms: t.ms, label: t.label, pt, ct, tt: Number(p.total_tokens || 0) || pt + ct,
      // 命中率只在「确实观测到缓存字段」的片上算；上游没报就是 null，线在那里断开——
      // 0% 命中与「没观测到」是两件事（同 WB 面板的口径）。
      rate: samples > 0 && pt > 0 ? Math.min(1, hit / pt) : null,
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
  // 刻度只取首/中/尾三点，但锚点不能一律居中：尾刻度居中会把半个标签画到 viewBox
  // 外面被裁掉，偶数个时间片时「中」就是「尾」还会叠成两行（issue #31）。
  // 首 → 左对齐贴 PL，尾 → 右对齐贴 W-PR；中间那个与邻居不足 90px 就省掉。
  const xt = p => x(p.ms);
  const mid = pts[Math.floor(pts.length / 2)];
  const ticks = [[pts[0], 'start']];
  if (xt(mid) - xt(pts[0]) > 90 && xt(pts[pts.length - 1]) - xt(mid) > 90) ticks.push([mid, 'middle']);
  if (xt(pts[pts.length - 1]) - xt(pts[0]) > 90) ticks.push([pts[pts.length - 1], 'end']);
  for (const [m, anchor] of ticks) {
    axis += '<text class="lbl" x="' + xt(m).toFixed(1) + '" y="' + (PT + ih + 16) +
      '" text-anchor="' + anchor + '">' + m.label + '</text>';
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
  host.innerHTML = usageChartSVG(series);
  $('usChartNote').textContent = (series || []).length
    ? '堆叠柱：输入 + 输出，共 ' + series.length + ' 个时间片' : '';
}

/* renderUsageDim 用量明细（账号/模型维度切换 + 排序），数据一次拉全，切换零请求。 */
let usDim = 'account', usSort = 'total', usageData = null;
function renderUsageDim() {
  const d = usageData || {};
  const m = US_DIMS[usDim] || US_DIMS.account;
  const rows = usSortRows(d[m.key] || [], usSort);
  $('usDimTabs').innerHTML = usTabsHtml(US_DIM_TABS, usDim, {
    account: (d.by_account || []).length,
    model: (d.by_model || []).length,
  });
  $('usDimHead').innerHTML = usDimHead(usDim);
  $('usDimBody').innerHTML = rows.map(x =>
    usRow(usDim === 'account' ? (x.extra || String(x.key || '').slice(0, 8)) : x.key,
      usDim === 'account' ? String(x.key || '').slice(0, 8) : '',
      x, m.withPerf)
  ).join('') || '<tr><td colspan="' + (m.withPerf ? 11 : 9) + '"><div class="empty">这个窗口内还没有调用</div></td></tr>';
  $('usDimNote').textContent = rows.length + ' 行 · 请求数含失败尝试';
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
  // 六张卡：主指标用强调色，completion 用成功色（与图表里的绿柱呼应），
  // 失败/延迟只在有值时上语义色——全绿全黄的仪表盘等于没有重点。
  $('usStats').innerHTML =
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
    usKpi(fmtCredits(t.credits).replace(/<[^>]+>/g, ''), '估算积分', 'c-warn',
      '按官方单价推算，不是上游回报值');

  // 卡片、明细表与时序图全部按所选窗口统计（切窗口数字随之变化）。
  const win = usHours === '0' ? '全部历史' : '近 ' + usHours + ' 小时'
    + (usHours === '168' ? '（7 天）' : usHours === '720' ? '（30 天）' : '');
  const note = win + ' · ' + fmtNum(usageData.buckets) + ' 个分桶' +
    (usageData.since ? ' · 数据自 ' + String(usageData.since).replace('T', ' ') : '') +
    (usageData.file_bytes ? ' · 文件 ' + (usageData.file_bytes / 1024).toFixed(1) + ' KB' : '');
  $('usNote').textContent = note;
  $('usNote').title = note; // 窄屏单行截断时靠悬停看全

  renderUsageDim();

  // 按小时：同一份 series（窗口与卡片一致），列口径与 WB 的「按小时」一致（TRAE 无逐请求积分）。
  const series = usageData.series || [];
  if (series.length) {
    // 时段标签走 usagePointTime（图表同一套）：直接塞分桶键会显示成 "2026-10-03T14"。
    $('usSeriesBody').innerHTML = series.map(p => usRow(
      (usagePointTime(p.t) || {}).label || p.t, p.scope === 'day' ? '日' : '小时', p)).join('');
  } else usEmpty($('usSeriesBody'), 9, '这个窗口内还没有调用');
  $('usSeriesNote').textContent = usHours === '0' ? '全部历史（含折叠日桶）' : '按小时分片';
  renderUsageChart(series);
}

async function loadUsage(quiet) {
  if (quiet && usBusy) return;            // 轮询去重（同 loadOverview）
  const seq = ++usSeq;
  usBusy = true;
  try {
    const d = await api('usage?hours=' + encodeURIComponent(usHours));
    if (seq !== usSeq) return;            // 旧响应丢弃
    // 同 overview 的形状闸：缺 totals 的 200 不能渲染成「0 请求」。
    if (!d || typeof d !== 'object' || !d.totals || typeof d.totals !== 'object') {
      throw new Error('usage 响应缺少 totals');
    }
    renderUsage(d);
    markFresh('usage');
  } catch (e) {
    if (seq === usSeq) markStale('usage', e);
    if (!quiet) toast('读取用量失败：' + e.message, 'err');
  } finally {
    if (seq === usSeq) usBusy = false;
  }
}

/* ── 配置 ─────────────────────────────────────────────────────────── */
const CFG_MAP = {
  // 服务
  listen: ['listen'], auth_dir: ['auth_dir'], state_file: ['state_file'],
  // 排程（整段改动需重启）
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
  // 限流与排队
  egress_rpm: ['pool', 'egress_rpm'], egress_burst: ['pool', 'egress_burst'],
  global_max_in_flight: ['pool', 'global_max_in_flight'],
  max_active_accounts: ['pool', 'max_active_accounts'], account_rpm: ['pool', 'account_rpm'],
  model_max_in_flight: ['pool', 'model_max_in_flight'],
  queue_cap: ['pool', 'queue_cap'], queue_wait: ['pool', 'queue_wait'],
  queue_per_model: ['pool', 'queue_per_model'], queue_lane_cap: ['pool', 'queue_lane_cap'],
  daily_req_cap: ['pool', 'daily_req_cap'],
  // 日志
  request_client_info: ['logging', 'request_client_info'],
  // 会话粘性 / 提示词 / 上游
  session_sticky_enabled: ['session_sticky', 'enabled'], session_sticky_ttl: ['session_sticky', 'ttl'],
  session_sticky_gc_interval: ['session_sticky', 'gc_interval'],
  prompt_mode: ['prompt', 'mode'], prompt_file: ['prompt', 'file'],
  default_model: ['default_model'], timeout_seconds: ['upstream', 'timeout_seconds'],
  api_key: ['api_key'],
  header_timeout_seconds: ['upstream', 'header_timeout_seconds'],
  idle_timeout_seconds: ['upstream', 'idle_timeout_seconds'],
  user_agent: ['upstream', 'user_agent'], client_version: ['upstream', 'client_version'],
  // 域名自动跟进 / 基址钉死 / Max 出站面（host_discovery* 改了需重启，见 RestartFields）
  host_discovery: ['upstream', 'host_discovery'], host_discovery_hours: ['upstream', 'host_discovery_hours'],
  agent_host: ['upstream', 'agent_host'], agent_host_intl: ['upstream', 'agent_host_intl'],
  max_function: ['upstream', 'max_function'],
  // 出口代理池：一行一个代理 URL，按账号粘性分片（见 internal/upstream/egress.go）
  egress_proxies: ['egress', 'proxies'],
  // 计费回查与精确积分回传（billing.* 启动期读取，改完需重启）
  billing_enabled: ['billing', 'enabled'],
  credits_enabled: ['billing', 'credits_enabled'],
  credits_wait_stream_ms: ['billing', 'credits_wait_stream_ms'],
  credits_wait_body_ms: ['billing', 'credits_wait_body_ms'],
};
// ARRAY_FIELDS 逗号分隔提交成 JSON 数组（后端是 []int）；BOOL_FIELDS 用 select 的
// "true"/"false" 提交成 JSON 布尔——直接把字符串塞进 json 会让后端 Unmarshal 失败。
const ARRAY_FIELDS = ['checkin_hours', 'keepalive_hours'];
/* EGRESS_FIELDS 是 []string：按行/逗号切分，不能走 ARRAY_FIELDS 的 Number() 转换。 */
const EGRESS_FIELDS = ['egress_proxies'];
const BOOL_FIELDS = ['checkin_enabled', 'keepalive_enabled', 'balance_refresh_enabled', 'session_sticky_enabled',
  'host_discovery', 'queue_per_model', 'billing_enabled', 'credits_enabled'];

// CFG_RESTART 字段 → 重启后端的键名（与 cmd/server 的 RestartFields 一一对应）。
// 这里只用来「提前告知」：改这些字段一定要重启，保存后就能在表单上看见标记，
// 不用等保存回执。真正的判定仍以 POST /api/config 返回的 restart_required 为准
// （它是按 bound/next 逐字段比较出来的，未改动就不会出现）。
// 键名对齐后端：schedule.balance_refresh 同时覆盖 enabled 与 minutes 两个字段。
//
// 2026-12-09 修：原来这里把 session_sticky_ttl 映到 session_sticky.idle_ttl，是错标。
// 表单里这个输入框写的是 session_sticky.**ttl**（CFG_MAP 见上），后端 main.go 的保存
// 回调已经 sess.Apply(... TTL: next.SessionTTL) 热应用了它；
// idle_ttl 是另一套字段（面板根本没有输入框）。错标导致这一项永远显示「需重启」，
// tooltip 还指向一个用户改不到的字段。
// 这条映射表与后端 RestartFields 的一致性由 config_effect_badge_test.go 对照
// config.go 源码逐条核验，别再靠人手对齐。
const CFG_RESTART = {
  listen: 'listen', auth_dir: 'auth_dir', state_file: 'state_file',
  checkin_hours: 'schedule.checkin_hours', keepalive_hours: 'schedule.keepalive_hours',
  checkin_enabled: 'schedule.checkin_enabled', keepalive_enabled: 'schedule.keepalive_enabled',
  balance_refresh_enabled: 'schedule.balance_refresh', balance_refresh_minutes: 'schedule.balance_refresh',
  session_sticky_gc_interval: 'session_sticky.gc_interval',
  daily_req_cap: 'pool.daily_req_cap',
  host_discovery: 'upstream.host_discovery', host_discovery_hours: 'upstream.host_discovery_hours',
  billing_enabled: 'billing', credits_enabled: 'billing', credits_wait_stream_ms: 'billing', credits_wait_body_ms: 'billing',
};
// RESTART_LABEL 键名 → 人话，用于保存回执与待重启横幅（只列可能出现的，未知键原样显示）。
const RESTART_LABEL = {
  'listen': '监听地址', 'auth_dir': '凭证目录', 'state_file': '状态文件',
  'schedule.checkin_hours': '签到时点', 'schedule.keepalive_hours': '保活时点',
  'schedule.checkin_enabled': '启用签到', 'schedule.keepalive_enabled': '启用保活',
  'schedule.balance_refresh': '周期刷新积分',
  'session_sticky.gc_interval': '会话粘性 GC 周期',
  'upstream.host_discovery': '域名自动跟进', 'upstream.host_discovery_hours': '域名跟进周期',
  'pool.daily_req_cap': '每日请求上限', 'key_quota_file': '密钥配额文件',
  'logging.request_archive': '请求归档', 'billing': '计费回查与精确积分（billing）',
};
function restartLabel(k) { return RESTART_LABEL[k] || k; }
// 未重启前一直记着「哪些改动还悬着」：刷新页面也不该忘（存在 localStorage）。
// 面板是单机运维工具，这个状态没有跨机意义。
const LS_PENDING_RESTART = 'tw2a_pending_restart';
function pendingRestart() {
  try { return JSON.parse(localStorage.getItem(LS_PENDING_RESTART) || '[]') || []; } catch (e) { return []; }
}
function setPendingRestart(keys) {
  const uniq = Array.from(new Set(keys || []));
  try {
    if (uniq.length) localStorage.setItem(LS_PENDING_RESTART, JSON.stringify(uniq));
    else localStorage.removeItem(LS_PENDING_RESTART);
  } catch (e) { /* 隐私模式写不进去：仅影响记忆，不影响本次显示 */ }
  return uniq;
}
// markConfigEffects 给每个配置项的标签挂生效方式徽标。
// 三态：pend（本次保存确认要重启）> cold（该字段必须重启）> hot（立即生效）。
function markConfigEffects(pending) {
  const f = $('cfgForm');
  if (!f) return;
  const pend = new Set(pending || []);
  for (const [name] of Object.entries(CFG_MAP)) {
    const el = f.elements[name];
    if (!el) continue;
    const host = el.closest('.fld') || el.closest('.switch');
    const lb = host && host.querySelector('.lb');
    if (!lb) continue;
    let badge = lb.querySelector('.eff');
    if (!badge) {
      badge = document.createElement('span');
      badge.className = 'eff';
      lb.appendChild(badge);
    }
    const key = CFG_RESTART[name];
    const isPend = key && pend.has(key);
    badge.classList.toggle('pend', !!isPend);
    badge.classList.toggle('cold', !isPend && !!key);
    badge.classList.toggle('hot', !isPend && !key);
    badge.textContent = isPend ? '待重启' : (key ? '需重启' : '立即生效');
    badge.title = isPend
      ? '本次保存已确认该字段要重启才生效（服务端 restart_required 报出 ' + key + '）'
      : (key ? '该字段只在进程启动时读取（服务端 RestartFields 列在 ' + key + '）'
        : '保存后立即生效，无需重启进程');
  }
}
// renderPendingRestart 顶部横幅：把「还悬着的重启项」一直摆着，
// 否则用户关掉页面就忘了自己改过 listen。
function renderPendingRestart() {
  const box = $('cfgPending');
  if (!box) return;
  const keys = pendingRestart();
  if (!keys.length) { box.hidden = true; box.innerHTML = ''; return; }
  box.hidden = false;
  box.innerHTML = '<b>有 ' + keys.length + ' 项改动要重启进程才生效：</b>' +
    esc(keys.map(restartLabel).join('、')) +
    '<div style="margin-top:4px;color:var(--ink-2)">配置已写入文件；重启后这些值才会被读取。' +
    '若你已经重启过，点右侧按钮清掉这条提醒。</div>';
  const btn = document.createElement('button');
  btn.className = 'xs ghost';
  btn.textContent = '已重启，清掉提醒';
  btn.onclick = () => { setPendingRestart([]); markConfigEffects([]); renderPendingRestart(); };
  box.appendChild(btn);
}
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
  'session_sticky_ttl', 'session_sticky_gc_interval', 'expiring_soon', 'queue_wait'];
const DURATION_TIP = '格式应为 Go 时长：30m / 2h / 600s / 1h30m';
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
      else if (Array.isArray(v)) el.value = EGRESS_FIELDS.includes(name) ? v.join('\n') : v.join(', ');
      else if (BOOL_FIELDS.includes(name)) el.value = v ? 'true' : 'false';
      else el.value = v == null ? '' : v;
    }
    markDurationFields();
    // 生效方式徽标 + 待重启横幅：/api/config 不返回「哪些字段需重启」，
    // 但字段集合是确定的（CFG_RESTART 对齐后端 RestartFields）；保存回执再校正一次。
    markConfigEffects(pendingRestart());
    renderPendingRestart();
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
    // 代理池：空即清空（关掉分片，回到直连）——与 api_key 同口径，留空不表示沿用。
    if (EGRESS_FIELDS.includes(name)) {
      put(cfgLoaded, path, raw === '' ? [] : raw.split(/[\n,，\s]+/).map(x => x.trim()).filter(Boolean));
      continue;
    }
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

/* ── 添加账号（不轮询：贴回调地址换票）────────────────────────────── */
// 地区：链接按地区切域（国内 www.trae.cn / 国际 www.trae.ai）。回调自带 OAuth host，
// 所以换票那步不用再选一次——面板按 host 自动落 domain/apiHost。
let addRealm = 'cn';
let addTab = 'browser';

// switchAddTab 主按钮跟着 tab 走：一屏只有一个「加入」，避免两个并列主 CTA 抢焦点。
function switchAddTab(tab) {
  document.querySelectorAll('#addTabs .tab').forEach(b => b.classList.toggle('on', b.dataset.tab === tab));
  $('addTabBrowser').hidden = tab !== 'browser';
  $('addTabToken').hidden = tab !== 'token';
  $('btnAddFinish').hidden = tab !== 'browser' || !loginID;
  $('btnRefreshLogin').hidden = tab !== 'token';
}

function openAdd() {
  loginID = '';
  addTab = 'browser';
  switchAddTab(addTab);
  $('addLoad').hidden = false;
  $('addReady').hidden = true;
  $('addErr').hidden = true;
  $('btnCopyUrl').hidden = true;
  $('btnOpenUrl').hidden = true;
  $('callback').value = '';
  $('addRefreshToken').value = '';
  $('addVeil').classList.add('on');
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

// refreshToken 直登：把一条 refreshToken 直接换成凭证（后端复用换票→取信息→落盘的同一路）。
async function refreshLogin() {
  const rt = $('addRefreshToken').value.trim();
  if (!rt) { toast('先填一条 refreshToken', 'err'); return; }
  const btn = $('btnRefreshLogin');
  btn.disabled = true;
  try {
    const d = await api('login/refresh', { method: 'POST', body: JSON.stringify({ refresh_token: rt, realm: addRealm }) });
    toast('已加入：' + (d.nickname || d.uid), 'ok');
    $('addVeil').classList.remove('on');
    loadOverview(true);
  } catch (e) {
    $('addErr').hidden = false;
    $('addErr').textContent = e.message;
  } finally { btn.disabled = false; }
}

async function finishAdd() {
  const btn = $('btnAddFinish');
  btn.disabled = true;
  try {
    const d = await api('login/finish', {
      method: 'POST',
      body: JSON.stringify({ id: loginID, callback: $('callback').value }),
    });
    // 加完立刻关弹窗：成功提示交给 toast（弹窗关了也看得见），省一次「关闭」点击。
    toast('已加入：' + (d.nickname || d.uid), 'ok');
    $('addVeil').classList.remove('on');
    loadOverview(true);
  } catch (e) {
    $('addErr').hidden = false;
    $('addErr').textContent = e.message;
  } finally { btn.disabled = false; }
}

/* ── 启动 ─────────────────────────────────────────────────────────── */
function start() {
  ready = true;
  // 非 accounts 视图也要刷一次概览：导航栏的在线号数 / 版本号由它渲染，
  // 只在 accounts 拉会导致停在「用量」页时永远看到登录那一刻的旧数字。
  if (view !== 'accounts') loadOverview(true);
  go(view);                              // 认证已通过，加载当前视图
  if (refTimer) clearInterval(refTimer);
  refTimer = setInterval(() => {
    if (document.hidden) return;
    if (view === 'accounts') loadOverview(true);
    if (view === 'usage') loadUsage(true);
    if (view === 'logs') loadLogTab();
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
  $('btnAdd').onclick = openAdd;
  // 登出：API-key 门没有服务端半边（withAuth 只是 Bearer 比对，无会话/无 cookie），
  // 所以「登出」就是本浏览器不再保留密钥——清掉 + 重载（重载同时清掉 5s 轮询与已渲染的行）。
  $('btnLogout').onclick = () => {
    if (!confirm('登出将清除本浏览器保存的密钥；持有密钥的人仍可调用接口。确认登出？')) return;
    clearKey();
    location.reload();
  };
  document.querySelectorAll('#addTabs .tab').forEach(b => {
    b.onclick = () => { addTab = b.dataset.tab; switchAddTab(addTab); };
  });
  // 换地区就换一条链接，免得拿国内链接登国际号
  document.querySelectorAll('#addVeil input[name="addRealm"]').forEach(r => {
    r.onchange = () => { addRealm = r.value; openAdd(); };
  });
  $('btnAddClose').onclick = () => $('addVeil').classList.remove('on');
  $('btnCopyUrl').onclick = () => {
    if (navigator.clipboard) navigator.clipboard.writeText($('addUrl').textContent).catch(() => {});
  };
  // 新标签页打开：点击是用户手势，弹窗拦截不挡；noopener 不给新页面 window.opener 句柄。
  $('btnOpenUrl').onclick = () => window.open($('addUrl').textContent, '_blank', 'noopener');
  $('btnAddFinish').onclick = finishAdd;
  $('btnRefreshLogin').onclick = refreshLogin;
  $('callback').addEventListener('keydown', e => { if (e.key === 'Enter') finishAdd(); });
  $('btnKey').onclick = submitKey;
  $('keyInput').addEventListener('keydown', e => { if (e.key === 'Enter') submitKey(); });
  bindEventPage();
  const logTabs = $('logTabs');
  if (logTabs) {
    logTabs.addEventListener('click', ev => {
      const b = ev.target.closest('button[data-ltab]');
      if (!b) return;
      setLogTab(b.dataset.ltab);
      loadLogTab();
    });
    setLogTab(logTab);
  }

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

// 长跑批量操作：进入即禁用按钮并每秒更新「签到中… 12s」。
// 用户看不到进度条时至少能看到“在动”，也不会再点第二次（disabled 后点击不触发；
// 即使触发了，下面还会返回 null 兜底）。返回 {value, elapsed} 供 toast 摘要。
async function withBusy(btn, label, fn) {
  if (btn && btn.disabled) return null;      // 防重复点击的第一道闸
  const orig = btn ? btn.textContent : '';
  const t0 = Date.now();
  let timer = null;
  if (btn) {
    btn.disabled = true;
    const tick = () => { btn.textContent = label + '… ' + Math.round((Date.now() - t0) / 1000) + 's'; };
    tick();
    timer = setInterval(tick, 1000);
  }
  try {
    return { value: await fn(), elapsed: Date.now() - t0 };
  } finally {
    if (timer) clearInterval(timer);
    if (btn) { btn.disabled = false; btn.textContent = orig; }
  }
}

function elapsedNote(ms) { return '（用时 ' + Math.max(1, Math.round(ms / 1000)) + 's）'; }

  $('btnCheckinAll').onclick = async () => {
    try {
      const r = await withBusy($('btnCheckinAll'), '签到中', () => api('checkin', { method: 'POST', body: '{}' }));
      if (!r) return;
      toast(checkinMsg(r.value.checkin || [], r.value.accounts || []) + elapsedNote(r.elapsed), 'ok');
    } catch (e) { toast(e.message, 'err'); }
    loadOverview(true);
  };
  $('btnBalanceAll').onclick = async () => {
    try {
      const r = await withBusy($('btnBalanceAll'), '刷新积分', () => api('balance', { method: 'POST', body: '{}' }));
      if (!r) return;
      if (r.value.failed) toast('刷新完成，' + r.value.failed + ' 个账号失败' + elapsedNote(r.elapsed), 'err');
      else toast('积分已刷新' + elapsedNote(r.elapsed), 'ok');
    } catch (e) { toast(e.message, 'err'); }
    loadOverview(true);
  };
  $('btnKeepalive').onclick = async () => {
    try {
      const r = await withBusy($('btnKeepalive'), '保活中', () => api('keepalive', { method: 'POST', body: '{}' }));
      if (!r) return;
      toast('token 已刷新（保活）' + elapsedNote(r.elapsed), 'ok');
    } catch (e) { toast(e.message, 'err'); }
    loadOverview(true);
  };
  $('btnRotateDeviceAll').onclick = async () => {
    if (!confirm('给全部账号换一套设备指纹？签到/积分身份会变成全新的（服务端按设备重新计数）。')) return;
    try {
      const r = await withBusy($('btnRotateDeviceAll'), '换指纹中', () => api('accounts/rotate-device-all', { method: 'POST', body: '{}' }));
      if (!r) return;
      if (r.value.rotated_failed) toast('已换指纹，' + r.value.rotated_failed + ' 个失败（看运行日志）' + elapsedNote(r.elapsed), 'err');
      else toast('已全部换指纹' + elapsedNote(r.elapsed), 'ok');
    } catch (e) { toast(e.message, 'err'); }
    loadOverview(true);
  };
  // 排序控件：只改本地渲染顺序，不重新拉数据（轮询会继续按当前模式排）。
  const accSortSel = $('accSort');
  if (accSortSel) {
    accSortSel.onchange = () => { accSortMode = accSortSel.value; loadOverview(true); };
  }
  // 分组筛选：值来自 overview 返回的 groups（真实分组名 + 末尾补的「未分组」）。
  // 重建选项时保留当前选中，否则轮询一次就把用户选的组弹回「全部分组」。
  const accGroupSel = $('accGroup');
  if (accGroupSel) {
    accGroupSel.onchange = () => { accGroupFilter = accGroupSel.value; loadOverview(true); };
  // 域切换：只筛账号表（与 WorkBuddy 面板账号池页的「全部 / 国内版 / 国际版」同一位置）。
  const realmTabs = $('accRealmTabs');
  if (realmTabs) {
    realmTabs.addEventListener('click', ev => {
      const b = ev.target.closest('button[data-realm]');
      if (!b) return;
      accRealmFilter = b.dataset.realm === 'all' ? '' : b.dataset.realm;
      realmTabs.querySelectorAll('button').forEach(x => x.classList.toggle('on', x === b));
      loadOverview(true);
    });
  }
  // 需处理事项 chips：点击定位/筛选账号表（不重新拉接口，本地点亮）。
  const ab = $('alertBar');
  if (ab) ab.addEventListener('click', onAlertBarClick);
  const aq = $('accQuick');
  if (aq) aq.addEventListener('click', ev => {
    if (ev.target.closest('[data-clear]')) clearQuickFilter();
  });
  const pc = $('pressureCard');
  if (pc) pc.addEventListener('click', () => togglePressure());
  }
  // 诊断弹窗：只读，点开时拉一次；关闭只收起，不缓存（冷却状态随时在变）。
  const diagVeil = $('diagVeil');
  if ($('btnDiagClose')) $('btnDiagClose').onclick = closeDiag;
  if (diagVeil) diagVeil.addEventListener('click', ev => { if (ev.target === diagVeil) closeDiag(); });
  // 资料弹窗：只写本地面板（PATCH .../profile）。保存后立即刷新，让行上的备注/组标签跟上。
  const profVeil = $('profVeil');
  const closeProf = () => { if (profVeil) profVeil.classList.remove('on'); };
  if ($('btnProfClose')) $('btnProfClose').onclick = closeProf;
  if (profVeil) profVeil.addEventListener('click', ev => { if (ev.target === profVeil) closeProf(); });
  if ($('btnProfSave')) $('btnProfSave').onclick = async () => {
    const uid = profVeil.dataset.uid || '';
    const errBox = $('profErr');
    if (errBox) errBox.hidden = true;
    const b = $('btnProfSave');
    b.disabled = true;
    try {
      await api('accounts/' + encodeURIComponent(uid) + '/profile', {
        method: 'PATCH',
        // 必须 stringify：api() 只设 Content-Type 不做序列化，传对象会被 fetch 转成
        // "[object Object]" 发出去，服务端解析失败反手一个 400。
        body: JSON.stringify({ remark: $('profRemark').value, group: $('profGroup').value }),
      });
      closeProf();
      toast('资料已保存', 'ok');
      loadOverview(true);
    } catch (e) {
      if (errBox) { errBox.textContent = e.message; errBox.hidden = false; }
      else toast(e.message, 'err');
    } finally { b.disabled = false; }
  };
  // 导入凭证：粘贴「登录回调链接」或「凭证 JSON」，服务端按首字符分派，与「添加账号」同管线。
  $('btnImport').onclick = async () => {
    const txt = prompt('粘贴「登录回调链接」或「凭证 JSON」：');
    if (!txt || !txt.trim()) return;
    try {
      const d = await api('accounts/import', { method: 'POST', body: txt.trim() });
      toast(d.action === 'skipped_existing_newer'
        ? '已存在更新的凭证，未覆盖' : '已导入 ' + (d.nickname || d.uid), 'ok');
    } catch (e) { toast(e.message, 'err'); }
    loadOverview(true);
  };
  // 签到状态：只读查一次（不领取、不吃额度），结果落在行上的「今日已签/未签」标记里。
  // 服务端逐号串行打上游，18 号可能 >15s，所以既走长跑预算也走 withBusy：
  // 按钮禁用 + 秒级文案，避免上游劣化/9074 限流时假超时、连点并发两轮。
  $('btnCheckinState').onclick = async () => {
    try {
      const r = await withBusy($('btnCheckinState'), '查询签到中', () => api('checkin_status'));
      if (!r) return;
      const d = r.value;
      checkinState = {};
      for (const rr of (d.accounts || [])) checkinState[String(rr.uid)] = !!rr.checked_in;
      const parts = ['已签 ' + d.checked, '未签 ' + d.unchecked];
      if (d.failed) parts.push('查询失败 ' + d.failed);
      const skipped = (d.accounts || []).filter(rr => rr.skipped).length;
      if (skipped) parts.push('无签到接口 ' + skipped);
      // 结果走 toast：accNote 会被紧随其后的 loadOverview 重写，写在那里等于看不见。
      toast('签到状态：' + parts.join(' · ') + elapsedNote(r.elapsed), 'ok');
    } catch (e) { toast(e.message, 'err'); }
    finally { loadOverview(true); }
  };
  // 人工权重的编辑态与提交：整块抽成 bindWeightEditing()，node 侧用最小 DOM 真跑
  // （旧版把判据写在匿名监听器里，测试只能做字符串匹配 → 「守卫写了但无效」查不出来）。
  bindWeightEditing($('accBody'));

  $('accBody').addEventListener('click', async ev => {
    const b = ev.target.closest('button[data-a]');
    if (!b) return;
    const u = b.dataset.u, a = b.dataset.a;
    // 展开/收起详情：纯前端状态（accOpen），不发请求，也不走下面那条通用 POST。
    if (a === 'detail') {
      const row = b.closest('tr[data-uid]');
      if (!row) return;
      const uid = row.dataset.uid;
      if (accOpen.has(uid)) accOpen.delete(uid); else accOpen.add(uid);
      const acc = (accCache || []).find(x => String(x.uid) === uid);
      const det = row.nextElementSibling;
      if (acc && det && det.classList.contains('det')) applyDetail(det, row, acc);
      return;
    }
    if (a === 'remove' && !confirm('移除账号将删除池状态与 auths/ 下的凭证文件，且不可恢复。确认移除？')) return;
    if (a === 'disable' && !confirm('禁用后该账号不再参与选号，且不再签到/保活（全下线）。确认禁用？')) return;
    if (a === 'pause' && !confirm('暂停选号后该账号不上对话流量，但签到/保活/领权益照常。确认暂停？')) return;
    if (a === 'unpause' && !confirm('恢复该账号的选号（立刻可被选上）？')) return;
    if (a === 'enable' && !confirm('重新启用该账号，让它立刻参与选号？')) return;
    if (a === 'rotate-device' && !confirm('换一套签到/积分设备指纹？服务端按设备记账，换号即重新计数（9074 风控时用它脱开旧标记）。')) return;
    // 资料编辑是本地 PATCH（不碰凭证/选号），单独走一条，别混进下面那条通用 POST。
    if (a === 'profile') {
      const acc = (accCache || []).find(x => String(x.uid) === String(u));
      if (!acc) return;
      profVeil.dataset.uid = u;
      $('profWho').textContent = (acc.nickname || u) + ' · ' + u;
      $('profRemark').value = acc.remark || '';
      $('profGroup').value = acc.group || '';
      const list = $('profGroupList');
      if (list) list.innerHTML = (accGroups || []).map(g => '<option value="' + esc(g) + '"></option>').join('');
      const errBox = $('profErr');
      if (errBox) errBox.hidden = true;
      profVeil.classList.add('on');
      $('profRemark').focus();
      return;
    }
    // 凭证预览是只读 GET（服务端只回 token 前缀与长度），不走下面那条 POST 通用路径。
    if (a === 'cred') {
      try {
        const d = await api('accounts/' + encodeURIComponent(u) + '/json');
        alert('盘上这份凭证（脱敏）：\n' + JSON.stringify(d, null, 2));
      } catch (e) { toast(e.message, 'err'); }
      return;
    }
    // 诊断同样是只读 GET，而且**按需**：每次点都重新拉一份（冷却随时间变化）。
    if (a === 'diag') { await openDiag(u); return; }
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
  for (const [id, key] of [['mdRealm', 'realm'], ['mdFn', 'fn'], ['mdSort', 'sort']]) {
    const el = $(id);
    if (!el) continue;
    el.onchange = () => { mdFilter[key] = el.value; renderModels(); };
  }
  $('mdReset').onclick = resetModelFilter;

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
  $('logLvChips').addEventListener('click', ev => {
    const b = ev.target.closest('button[data-lv]');
    if (!b) return;
    logLv = b.dataset.lv;
    document.querySelectorAll('#logLvChips .chip').forEach(c => c.classList.toggle('on', c === b));
    loadLogs();
  });
  $('btnLogPin').onclick = () => {
    logPin = !logPin;
    $('btnLogPin').textContent = '自动滚动：' + (logPin ? '开' : '关');
  };
  bindRequestLogControls();

  $('cfgForm').addEventListener('input', ev => {
    if (DURATION_FIELDS.includes(ev.target.name)) markDurationFields();
  });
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
      // 服务端 restart_required 是唯一权威：它按 bound/next 逐字段比较，
      // 没改动过的字段不会出现。把它记成「待重启」，横幅和徽标都以它为准。
      const f = setPendingRestart(d.restart_required || []);
      markConfigEffects(f);
      renderPendingRestart();
      const names = f.map(restartLabel);
      $('cfgNote').textContent = names.length
        ? ('已保存。重启后生效：' + names.join('、'))
        : '已保存，全部字段已热生效。';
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

document.addEventListener('DOMContentLoaded', boot);
