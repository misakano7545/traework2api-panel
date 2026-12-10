'use strict';
/* minidom.js —— 测试用最小 DOM（只实现账号表 keyed 渲染 + 权重编辑用到的子集）。
 *
 * 为什么不用 jsdom：仓库是纯 Go，测试只借本机 node，不引 npm 依赖。
 *
 * 焦点/change 语义按 2026-12-09 在真实 Chrome(143) 上的实测建模：
 *   1) 移动（insertBefore 已挂载的节点）或移除一个包含聚焦输入框的行时，浏览器会先派发
 *      change（仅当用户真的改过值）、blur、focusout，**派发时目标仍 isConnected === true**
 *      —— 所以「还在文档里」不能用来区分用户提交与渲染器打断（P1-3 的实测依据）；
 *   2) 程序化改 value 不置 dirty 标记、不触发 change；真实键入才置。
 *
 * 这不是通用 DOM：选择器只支持 `tag`、`.cls`、`#id`、`[attr]`、`[attr="v"]` 的组合，
 * 不支持后代/伪类；不认识的写法直接抛错，避免测试静默失真。
 */

const VOID_TAGS = new Set(['input', 'br', 'img', 'hr', 'meta', 'link', 'source', 'area', 'base', 'col', 'embed', 'param', 'track', 'wbr']);

const ENTITIES = { amp: '&', lt: '<', gt: '>', quot: '"', apos: "'", nbsp: '\u00a0' };
function decodeEntities(s) {
  return String(s).replace(/&(#x?[0-9a-fA-F]+|[a-zA-Z]+);/g, (m, e) => {
    if (e[0] === '#') {
      const n = e[1] === 'x' || e[1] === 'X' ? parseInt(e.slice(2), 16) : parseInt(e.slice(1), 10);
      return Number.isFinite(n) ? String.fromCodePoint(n) : m;
    }
    return Object.prototype.hasOwnProperty.call(ENTITIES, e) ? ENTITIES[e] : m;
  });
}
function escapeHtml(s) {
  return String(s == null ? '' : s)
    .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
}
function connected(n) {
  let x = n;
  while (x.parentNode) x = x.parentNode;
  return !!(x.ownerDocument || x.__isDoc);
}

class TextNode {
  constructor(text) { this.nodeType = 3; this.parentNode = null; this.__text = String(text); }
  get isConnected() { return connected(this); }
  get textContent() { return this.__text; }
  set textContent(v) { this.__text = String(v); }
}

class ClassList {
  constructor(el) { this.el = el; }
  get set() { return this.el.__classes; }
  add(...cs) { for (const c of cs) if (c) this.set.add(c); }
  remove(...cs) { for (const c of cs) this.set.delete(c); }
  contains(c) { return this.set.has(c); }
  toggle(c, force) {
    const on = force === undefined ? !this.set.has(c) : !!force;
    if (on) this.set.add(c); else this.set.delete(c);
    return on;
  }
}

class Element {
  constructor(tag, doc) {
    this.nodeType = 1;
    this.tagName = String(tag).toUpperCase();
    this.ownerDocument = doc;
    this.parentNode = null;
    this.childNodes = [];
    this.attrs = Object.create(null);
    this.__classes = new Set();
    this.classList = new ClassList(this);
    this.style = {};
    this.dataset = new Proxy(Object.create(null), {
      get: (t, k) => (typeof k === 'string' ? t[k] : undefined),
      set: (t, k, v) => { t[k] = String(v); return true; },
      has: (t, k) => k in t,
      deleteProperty: (t, k) => { delete t[k]; return true; },
    });
    this.hidden = false;
    this.disabled = false;
    this.value = '';
    this.title = '';
    this.__text = '';
    this.__dirty = false;        // 用户是否真的改过值（程序化赋值不置）
    this.__wgtTakeover = false;  // 业务代码用的「渲染器接管」标记
    this.__listeners = Object.create(null);
  }

  get isConnected() { return connected(this); }
  get id() { return this.attrs.id || ''; }
  set id(v) { this.attrs.id = String(v); }
  get className() { return Array.from(this.__classes).join(' '); }
  set className(v) { this.__classes = new Set(String(v || '').split(/\s+/).filter(Boolean)); }

  get firstElementChild() { return this.childNodes.find(n => n.nodeType === 1) || null; }
  // form.elements 的极简版：按 name 属性索引所有后代控件（app.js 读配置表单就靠它）。
  get elements() {
    const out = {};
    const walk = n => {
      for (const c of n.childNodes) {
        if (c.nodeType !== 1) continue;
        const name = c.getAttribute('name');
        if (name) out[name] = c;
        walk(c);
      }
    };
    walk(this);
    return out;
  }
  get nextElementSibling() {
    if (!this.parentNode) return null;
    const sibs = this.parentNode.childNodes;
    const i = sibs.indexOf(this);
    for (let j = i + 1; j < sibs.length; j++) if (sibs[j].nodeType === 1) return sibs[j];
    return null;
  }

  get textContent() {
    if (!this.childNodes.length) return this.__text;
    return this.childNodes.map(n => (n.nodeType === 3 ? n.textContent : n.textContent)).join('');
  }
  set textContent(v) { this.childNodes = []; this.__text = String(v); }

  setAttribute(name, value) {
    const n = String(name).toLowerCase();
    if (n === 'class') { this.className = value; return; }
    if (n === 'hidden') { this.hidden = true; this.attrs.hidden = String(value); return; }
    this.attrs[n] = String(value);
  }
  getAttribute(name) {
    const n = String(name).toLowerCase();
    if (n === 'class') return this.className;
    return n in this.attrs ? this.attrs[n] : null;
  }
  removeAttribute(name) { delete this.attrs[String(name).toLowerCase()]; }

  _getHtmlAttr(name) {
    const n = String(name).toLowerCase();
    if (n.startsWith('data-')) {
      const key = n.slice(5).replace(/-([a-z])/g, (m, c) => c.toUpperCase());
      return this.dataset[key] === undefined ? null : this.dataset[key];
    }
    if (n === 'class') return this.className;
    return n in this.attrs ? this.attrs[n] : null;
  }

  get innerHTML() { return this.childNodes.map(serialize).join(''); }
  set innerHTML(html) {
    for (const c of this.childNodes) c.parentNode = null;
    this.childNodes = [];
    this.__text = '';
    for (const n of parseHTML(String(html), this.ownerDocument)) attach(n, this);
  }
  get outerHTML() { return serialize(this); }
  set outerHTML(html) {
    if (!this.parentNode) return;
    const nodes = parseHTML(String(html), this.ownerDocument);
    const p = this.parentNode;
    const i = p.childNodes.indexOf(this);
    if (i < 0) return;
    p.childNodes.splice(i, 1);
    nodes.forEach((n, k) => { n.parentNode = p; p.childNodes.splice(i + k, 0, n); });
    this.parentNode = null;
  }

  appendChild(node) { return this.insertBefore(node, null); }
  insertBefore(node, ref) {
    if (!node) return node;
    const doc = this.ownerDocument;
    if (node.nodeType === 1 && doc.activeElement && node.contains(doc.activeElement)) {
      // 实测：搬动包含聚焦控件的节点会先派发 change/blur/focusout（此时仍在文档里）。
      doc._fireFocusLoss(node);
    }
    if (node.parentNode) {
      const i = node.parentNode.childNodes.indexOf(node);
      if (i >= 0) node.parentNode.childNodes.splice(i, 1);
    }
    const at = ref ? this.childNodes.indexOf(ref) : -1;
    if (at < 0) this.childNodes.push(node); else this.childNodes.splice(at, 0, node);
    node.parentNode = this;
    return node;
  }
  remove() {
    if (!this.parentNode) return;
    const doc = this.ownerDocument;
    if (doc.activeElement && this.contains(doc.activeElement)) doc._fireFocusLoss(this);
    const p = this.parentNode;
    const i = p.childNodes.indexOf(this);
    if (i >= 0) p.childNodes.splice(i, 1);
    this.parentNode = null;
  }

  contains(node) {
    for (let n = node; n; n = n.parentNode) if (n === this) return true;
    return false;
  }
  closest(sel) {
    for (let n = this; n && n.nodeType === 1; n = n.parentNode) if (matches(n, sel)) return n;
    return null;
  }
  matches(sel) { return matches(this, sel); }
  querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
  querySelectorAll(sel) {
    // 支持简单的后代选择器（"tr[data-uid=\"A\"] input.wgt-inp"）：
    // 最后一段匹配自身，前面的段逐级向上找祖先。
    const parts = String(sel).trim().split(/\s+/);
    const head = parts.pop();
    const out = [];
    const walk = n => {
      for (const c of n.childNodes) {
        if (c.nodeType !== 1) continue;
        if (matches(c, head) && ancestorsMatch(c, parts)) out.push(c);
        walk(c);
      }
    };
    walk(this);
    return out;
  }

  addEventListener(type, fn) { (this.__listeners[type] || (this.__listeners[type] = [])).push(fn); }
  removeEventListener(type, fn) {
    const a = this.__listeners[type] || [];
    const i = a.indexOf(fn);
    if (i >= 0) a.splice(i, 1);
  }
  dispatchEvent(ev) {
    if (!ev.target) ev.target = this;
    const path = [];
    for (let n = this; n; n = n.parentNode) path.push(n);
    if (this.ownerDocument) path.push(this.ownerDocument);
    for (const n of path) {
      const list = (n.__listeners || {})[ev.type];
      if (list) for (const fn of list.slice()) fn.call(n, ev);
      if (!ev.bubbles) break;
    }
    return !ev.defaultPrevented;
  }

  focus() {
    const doc = this.ownerDocument;
    if (doc.activeElement === this) return;
    if (doc.activeElement) doc.activeElement.blur();
    doc.activeElement = this;
    fire(this, 'focus', false);
    fire(this, 'focusin', true);
  }
  blur() {
    const doc = this.ownerDocument;
    if (doc.activeElement !== this) return;
    doc._fireFocusLoss(this);
  }
}

function attach(n, parent) {
  n.parentNode = parent;
  parent.childNodes.push(n);
  return n;
}

function serialize(n) {
  if (n.nodeType === 3) return escapeHtml(n.textContent);
  const tag = n.tagName.toLowerCase();
  let attrs = '';
  if (n.__classes.size) attrs += ' class="' + escapeHtml(Array.from(n.__classes).join(' ')) + '"';
  for (const [k, v] of Object.entries(n.attrs)) {
    if (k === 'class') continue;
    attrs += ' ' + k + '="' + escapeHtml(v) + '"';
  }
  if (n.hidden && !('hidden' in n.attrs)) attrs += ' hidden=""';
  if (VOID_TAGS.has(tag)) return '<' + tag + attrs + '>';
  const inner = n.childNodes.length ? n.childNodes.map(serialize).join('') : escapeHtml(n.__text || '');
  return '<' + tag + attrs + '>' + inner + '</' + tag + '>';
}

function parseHTML(html, doc) {
  const root = { childNodes: [] };
  const stack = [root];
  const re = /<!--[\s\S]*?-->|<\/([a-zA-Z][\w-]*)\s*>|<([a-zA-Z][\w-]*)((?:\s+[^\s=>/]+(?:\s*=\s*(?:"[^"]*"|'[^']*'|[^\s>]+))?)*)\s*(\/?)>|([^<]+)/g;
  let m;
  while ((m = re.exec(html))) {
    if (m[1]) {
      const tag = m[1].toLowerCase();
      for (let i = stack.length - 1; i > 0; i--) {
        if (stack[i].tagName && stack[i].tagName.toLowerCase() === tag) { stack.length = i; break; }
      }
    } else if (m[2]) {
      const el = doc.createElement(m[2]);
      const attrs = m[3] || '';
      const ar = /([^\s=]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+)))?/g;
      let a;
      while ((a = ar.exec(attrs))) {
        if (!a[1]) continue;
        const v = a[2] !== undefined ? a[2] : (a[3] !== undefined ? a[3] : (a[4] !== undefined ? a[4] : ''));
        el.setAttribute(a[1], decodeEntities(v));
      }
      attach(el, stack[stack.length - 1]);
      if (!VOID_TAGS.has(el.tagName.toLowerCase()) && !m[4]) stack.push(el);
    } else if (m[5] !== undefined) {
      const text = decodeEntities(m[5]);
      if (text !== '') stack[stack.length - 1].childNodes.push(new TextNode(text));
    }
  }
  return root.childNodes;
}

const SEL_TOKEN = /(^[a-zA-Z][\w-]*)|([.#][\w-]+)|(\[[^\]]+\])/g;
// ancestorsMatch 检查 el 的祖先链里是否存在能按顺序匹配 parts 的节点
// （由近及远，各段只需是祖先关系，与浏览器一致到够用为止）。
function ancestorsMatch(el, parts) {
  if (!parts || !parts.length) return true;
  for (let n = el.parentNode; n && n.nodeType === 1; n = n.parentNode) {
    if (matches(n, parts[parts.length - 1])) {
      if (ancestorsMatch(n, parts.slice(0, -1))) return true;
    }
  }
  return false;
}
function matches(el, sel) {
  const s = String(sel).trim();
  if (!s) throw new Error('minidom: empty selector');
  const toks = s.match(SEL_TOKEN) || [];
  if (toks.join('').length !== s.length) throw new Error('minidom: 不支持的选择器 ' + sel);
  for (const t of toks) {
    if (t[0] === '.') {
      if (!el.classList.contains(t.slice(1))) return false;
    } else if (t[0] === '#') {
      if (el.id !== t.slice(1)) return false;
    } else if (t[0] === '[') {
      const body = t.slice(1, -1);
      const mm = /^([^\s=]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\]\s]+)))?$/.exec(body);
      if (!mm) throw new Error('minidom: 属性选择器解析失败 ' + t);
      const got = el._getHtmlAttr(mm[1]);
      if (mm[2] === undefined && mm[3] === undefined && mm[4] === undefined) {
        if (got === null) return false;
      } else {
        const want = mm[2] !== undefined ? mm[2] : (mm[3] !== undefined ? mm[3] : mm[4]);
        if (String(got) !== want) return false;
      }
    } else {
      if (el.tagName.toLowerCase() !== t.toLowerCase()) return false;
    }
  }
  return true;
}

function fire(el, type, bubbles, extra) {
  const ev = Object.assign({
    type, bubbles: !!bubbles, target: el, defaultPrevented: false,
    preventDefault() { this.defaultPrevented = true; },
  }, extra || {});
  return el.dispatchEvent(ev);
}

class Document {
  constructor() {
    this.__isDoc = true;
    this.activeElement = null;
    this.__listeners = Object.create(null);
    this.documentElement = this.createElement('html');
    this.body = this.createElement('body');
    this.documentElement.appendChild(this.body);
  }
  createElement(tag) { return new Element(tag, this); }
  createTextNode(t) { return new TextNode(t); }
  getElementById(id) { return this.querySelector('#' + id); }
  querySelector(sel) { return this.documentElement.querySelector(sel); }
  querySelectorAll(sel) { return this.documentElement.querySelectorAll(sel); }
  addEventListener(type, fn) { (this.__listeners[type] || (this.__listeners[type] = [])).push(fn); }
  removeEventListener(type, fn) {
    const a = this.__listeners[type] || [];
    const i = a.indexOf(fn);
    if (i >= 0) a.splice(i, 1);
  }
  dispatchEvent(ev) {
    for (const fn of (this.__listeners[ev.type] || []).slice()) fn.call(this, ev);
    return !ev.defaultPrevented;
  }
  _fireFocusLoss(node) {
    const active = this.activeElement;
    if (!active || !node.contains(active)) return;
    // 实测顺序（用户键入过）：change → blur → focusout，派发时 isConnected 仍为 true。
    if (active.nodeType === 1 && active.tagName === 'INPUT' && active.__dirty) {
      active.__dirty = false;
      fire(active, 'change', true);
    }
    fire(active, 'blur', false);
    fire(active, 'focusout', true);
    this.activeElement = null;
  }
}

/* 模拟一次真实键入：置 dirty + 派发 input。 */
function typeInto(inp, text) {
  inp.value = String(text);
  inp.__dirty = true;
  fire(inp, 'input', true);
}

module.exports = { Document, Element, TextNode, typeInto, fire, matches };
