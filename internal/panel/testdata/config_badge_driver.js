'use strict';
/* config_badge_driver.js —— 用真实 index.html 的配置表单 + 真实 app.js 的
 * markConfigEffects 算出「每个配置项的生效方式徽标」。
 *
 * 为什么要这份驱动：cefd238 的徽标是自证的——测试拿前端 CFG_RESTART 常量自己算
 * 一遍，再跟同一个常量比，错标永远发现不了。现在这里只输出**观测结果**
 * （字段 → 徽标文案 + tooltip 指向的后端键），由 Go 侧拿 cmd/server 的真实
 * RestartFields 做对照（config_effect_badge_test.go）。
 *
 * 用法: node config_badge_driver.js <internal/panel 目录>
 * 输出: 一行 JSON {"<field>": {"text": "...", "title": "..."}}
 */
const fs = require('fs');
const path = require('path');
const vm = require('vm');

const panelDir = process.argv[2] || __dirname;
const { Document } = require(path.join(__dirname, 'minidom.js'));

const html = fs.readFileSync(path.join(panelDir, 'index.html'), 'utf8');
const m = /<form id="cfgForm">[\s\S]*?<\/form>/.exec(html);
if (!m) { console.error('index.html 里找不到 #cfgForm'); process.exit(2); }

const doc = new Document();
const host = doc.createElement('div');
doc.body.appendChild(host);
host.innerHTML = m[0];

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
  console, setTimeout, clearTimeout, setInterval: () => 0, clearInterval() {},
  Date, JSON, Math, Number, String, Object, Array, Promise, Error, RegExp,
  encodeURIComponent, decodeURIComponent, parseInt, parseFloat, isNaN,
};
ctx.globalThis = ctx;
ctx.self = ctx;
vm.createContext(ctx);
vm.runInContext(fs.readFileSync(path.join(panelDir, 'app.js'), 'utf8'), ctx, { filename: 'app.js' });

const SRC = `
  const out = {};
  markConfigEffects([]);
  const f = $('cfgForm');
  for (const name of Object.keys(CFG_MAP)) {
    const el = f.elements[name];
    if (!el) { out[name] = { text: 'MISSING_IN_FORM', title: '' }; continue; }
    const hostEl = el.closest('.fld') || el.closest('.switch');
    const lb = hostEl && hostEl.querySelector('.lb');
    const badge = lb && lb.querySelector('.eff');
    out[name] = badge ? { text: badge.textContent, title: badge.title || '' } : { text: 'NO_BADGE', title: '' };
  }
  JSON.stringify(out);
`;
let json;
try {
  json = vm.runInContext(SRC, ctx, { filename: 'config_badge_inline.js' });
} catch (e) {
  console.error('徽标驱动失败: ' + (e && e.message));
  process.exit(1);
}
process.stdout.write(json);
