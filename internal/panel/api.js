'use strict';
/* ── 传输层：面板所有 HTTP 请求的唯一出口 ─────────────────────────────
   这个文件不依赖 app.js（DOM、密钥门、端点分级超时都留在 app.js），只负责：
     1) 拼 URL / 请求头，发 fetch；
     2) 超时与外部取消统一走 AbortController——计时器覆盖「等响应头 + 读 body」
        全程，只包 fetch 的话响应头到了 body 停住仍会挂死；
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
    var ext = opts.signal || null;
    var onExtAbort = function () { ctrl.abort(); };
    if (ext) {
      if (ext.aborted) ctrl.abort();
      else if (typeof ext.addEventListener === 'function') ext.addEventListener('abort', onExtAbort);
    }
    var timeoutErr = function () {
      return mkErr('timeout', '请求超时（' + Math.max(1, Math.round(budget / 1000)) + ' 秒无响应）', { path: path });
    };

    try {
      var init = { headers: h, signal: ctrl.signal };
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

  // request(path, {method, body, timeoutMs, signal, headers, token, onUnauthorized,
  //                dedupeKey, basePath})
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
