'use strict';
/* ── 传输层：面板所有 HTTP 请求的唯一出口 ─────────────────────────────
   这个文件不依赖 app.js（DOM、密钥门、端点分级超时都留在 app.js），只负责：
     1) 拼 URL / 请求头，发 fetch；
     2) 超时统一走 AbortController——计时器覆盖「等响应头 + 读 body」全程，只包
        fetch 的话响应头到了 body 停住仍会挂死。外部取消是 opt-in（honorSignal），
        默认与拆分前一致：内部 signal 覆盖调用方的 signal，请求照发；
     3) 把 HTTP / 解析 / 形状 / 网络错误归一成带 kind 字段的 Error，**message 文案
        与拆分前逐字一致**（api_timeout_test.go / key_storage_runtime_test.go 钉住）；
     4) 可选的 dedupeKey：同一 key 的在途请求复用同一个 Promise。

   为什么 401 不在这里弹钥匙门：那属于页面状态。这里只回调 onUnauthorized(sent)，
   由 app.js 判断「本次发出的密钥是否还是当前密钥」后再决定是否开弹窗——拆分前
   那段竞态注释与行为原样保留。

   为什么错误不用 Error 子类：调用方普遍只看 e.message；保持原生 Error（name 仍
   是 'Error'、instanceof Error、String(e) 的形态都不变）只会多挂 kind/status 等
   字段，既满足可判别，又不改变任何既有可观测行为。
*/
(function (root) {
  'use strict';

  var DEFAULT_TIMEOUT_MS = 15000;
  var DEFAULT_BASE_PATH = '/panel/api/';

  // 传输层自己的字段：拼 URL/密钥/超时/去重/401 回调/外部取消开关。它们不属于
  // RequestInit，绝不能漏进 fetch 的第二个参数（浏览器会忽略未知键，但「拦截面」
  // 必须能被单测钉住）。headers/method/body 也列在这里，由下面显式赋值。
  var TRANSPORT_KEYS = [
    'token', 'timeoutMs', 'signal', 'honorSignal', 'dedupeKey',
    'basePath', 'onUnauthorized', 'headers', 'method', 'body'
  ];

  // mkErr 造一个「看起来和原生 Error 完全一样」的错误，额外挂 kind。
  // extra 里的字段只在有值时挂，避免给不存在的语义留 undefined。
  function mkErr(kind, message, extra) {
    var e = new Error(message);
    e.kind = kind;
    if (extra) {
      if (extra.status !== undefined) e.status = extra.status;
      if (extra.path !== undefined) e.path = extra.path;
      if (extra.cause !== undefined) e.cause = extra.cause;
    }
    return e;
  }

  // 外部 AbortSignal 取消时的错误。按 fetch 中止的惯例抛 AbortError，
  // 另挂 kind='aborted' 与超时（kind='timeout'）区分开。
  function abortedErr(reason) {
    var e;
    if (reason && typeof reason === 'object' && reason.name === 'AbortError') {
      e = reason;
    } else if (typeof DOMException === 'function') {
      e = new DOMException('The operation was aborted.', 'AbortError');
    } else {
      e = new Error('The operation was aborted.');
      e.name = 'AbortError';
    }
    try {
      if (!e.kind) e.kind = 'aborted';
    } catch (_) { /* 只读错误对象：保持原样 */ }
    return e;
  }

  function normalizeTimeout(ms) {
    return (typeof ms === 'number' && isFinite(ms) && ms > 0) ? ms : DEFAULT_TIMEOUT_MS;
  }

  async function send(path, opts) {
    var basePath = (typeof opts.basePath === 'string' && opts.basePath) ? opts.basePath : DEFAULT_BASE_PATH;
    var h = Object.assign({}, opts.headers || {});
    // 密钥由调用方现读现传（app.js 的 storedKey 无缓存）；这里只负责带上头。
    var sent = opts.token;
    if (sent) h['Authorization'] = 'Bearer ' + sent;
    if (opts.body) h['Content-Type'] = 'application/json';

    var budget = normalizeTimeout(opts.timeoutMs);
    var timedOut = false;
    var ctrl = new AbortController();
    var timer = setTimeout(function () { timedOut = true; ctrl.abort(); }, budget);
    var ext = (opts.honorSignal === true && opts.signal) ? opts.signal : null;
    var onExtAbort = function () { ctrl.abort(); };
    if (ext) {
      if (ext.aborted) ctrl.abort();
      else if (typeof ext.addEventListener === 'function') ext.addEventListener('abort', onExtAbort);
    }
    var timeoutErr = function () {
      return mkErr('timeout', '请求超时（' + Math.max(1, Math.round(budget / 1000)) + ' 秒无响应）', { path: path });
    };

    try {
      // 除传输层专用字段外，其余 opts 原样作为 RequestInit 透传（credentials/
      // cache/redirect/mode/referrerPolicy/keepalive/integrity…）——与拆分前
      // fetch(url, Object.assign({}, opts, {...})) 的行为一致，不能静默丢弃。
      // signal 恒用内部控制器：默认覆盖调用方的 signal（与拆分前同语义），
      // honorSignal:true 时外部 signal 才通过 onExtAbort 参与中止。
      var init = {};
      for (var tk in opts) {
        if (!Object.prototype.hasOwnProperty.call(opts, tk)) continue;
        if (TRANSPORT_KEYS.indexOf(tk) >= 0) continue;
        init[tk] = opts[tk];
      }
      init.headers = h;
      init.signal = ctrl.signal;
      if (opts.method !== undefined) init.method = opts.method;
      if (opts.body !== undefined) init.body = opts.body;

      var r;
      try {
        r = await fetch(basePath + path, init);
      } catch (e) {
        // 只把「我们主动中止」翻成超时；外部取消翻成 AbortError；
        // 真正的网络错误原样上抛（message 不变），只补一个 kind 便于上层判别。
        if (timedOut) throw timeoutErr();
        if (ctrl.signal.aborted) throw abortedErr(ext && ext.reason);
        if (e && typeof e === 'object' && !e.kind) {
          try { e.kind = 'network'; } catch (_) { /* 只读错误对象：原样抛 */ }
        }
        throw e;
      }
      if (r.status === 401) {
        // 竞态判断留在 app.js：后台轮询发出时还没密钥，这次 401 回来时密钥已填好
        // ——不能把弹窗再盖上去。这里只把「本次实际发出的密钥」回传。
        if (typeof opts.onUnauthorized === 'function') opts.onUnauthorized(sent);
        throw mkErr('unauthorized', '密钥无效或未填写', { status: 401, path: path });
      }
      // 先看 Content-Type：反代/网关的错误页常是 200 + text/html，直接 r.json() 会抛，
      // 而「吞掉解析错误返回 {}」等于把故障伪装成空数据（表格被清空、还标成新鲜）。
      var ct = String((r.headers && r.headers.get && r.headers.get('content-type')) || '');
      if (ct && !/json/i.test(ct)) {
        throw mkErr('not-json', '响应不是 JSON（' + (ct.split(';')[0] || '未知类型') + '，HTTP ' + r.status + '）', { status: r.status, path: path });
      }
      var d;
      try {
        d = await r.json();
      } catch (e) {
        // 这里只处理「解析失败」。中止（body 停住/超时）必须还原成超时错误，
        // 绝不能被当成「空响应」——失败不许伪装成空数据。
        if (timedOut) throw timeoutErr();
        if (ctrl.signal.aborted) throw abortedErr(ext && ext.reason);
        if (e && e.name === 'AbortError') throw timeoutErr();
        throw mkErr('parse', '响应解析失败（' + ((e && e.message) || '非法 JSON') + '）', { status: r.status, path: path });
      }
      if (!r.ok) throw mkErr('http', (d && d.error) || ('HTTP ' + r.status), { status: r.status, path: path });
      if (d === null || typeof d !== 'object') throw mkErr('shape', '响应格式异常（不是对象）', { status: r.status, path: path });
      return d;
    } finally {
      clearTimeout(timer);
      if (ext && typeof ext.removeEventListener === 'function') ext.removeEventListener('abort', onExtAbort);
    }
  }

  var inflight = Object.create(null);

  // request(path, {method, body, timeoutMs, signal, honorSignal, headers, token,
  //                onUnauthorized, dedupeKey, basePath, ...其它 RequestInit 字段})
  // 除上面这些传输层字段外，其余 opts（credentials/cache/redirect/mode/
  // referrerPolicy/keepalive/integrity…）原样透传给 fetch，与拆分前一致。
  // signal 默认被内部 AbortController 覆盖（请求照发）；honorSignal:true 才是
  // opt-in 的外部取消：调用方的 signal 中止时同时中止本次请求。
  // dedupeKey 可选：同一 key 的在途请求复用同一个 Promise（首次调用的超时/取消
  // 语义就是整组的语义）。现有调用方（loadOverview）用的是自己的序号闸，不需要它。
  function request(path, opts) {
    opts = opts || {};
    var key = opts.dedupeKey;
    if (key !== undefined && key !== null && inflight[key]) return inflight[key];
    var p = send(path, opts);
    if (key !== undefined && key !== null) {
      inflight[key] = p;
      var clear = function () { if (inflight[key] === p) delete inflight[key]; };
      p.then(clear, clear);
    }
    return p;
  }

  root.API = {
    request: request,
    DEFAULT_TIMEOUT_MS: DEFAULT_TIMEOUT_MS,
    DEFAULT_BASE_PATH: DEFAULT_BASE_PATH,
  };
})(typeof globalThis !== 'undefined' ? globalThis : this);
