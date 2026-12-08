package panel

import (
	"os"
	"strings"
	"testing"
)

// 本文件钉住 api.js 传输层「透传 / 拦截面」与「外部取消 opt-in」两件事。
// 背景：抽层时曾把 fetch 的第二个参数从「调用方 opts 全量」收窄成
// {headers, method, body, signal}，credentials/cache/redirect 被静默丢弃；
// 同时把外部 signal 从「被内部 signal 覆盖」改成「立即中止」，默认路径行为变了。
// 下面每个用例都成对：放行面（该透传的必须到）+ 拦截面（传输层字段不许漏出去）。

// assertTransportKeysRegistered 源码级兜底：TRANSPORT_KEYS 必须显式列出
// 传输层字段（否则新增字段时容易忘了从 init 里剔除，浏览器静默忽略 → 只有
// 单测拦得住）。这里只做「名字在不在」的粗校验，行为由下面的 node 用例钉。
func assertTransportKeysRegistered(t *testing.T, src string) {
	t.Helper()
	i := strings.Index(src, "var TRANSPORT_KEYS = [")
	if i < 0 {
		t.Fatal("api.js 里找不到 TRANSPORT_KEYS 数组（传输层字段清单）")
	}
	j := strings.Index(src[i:], "];")
	if j < 0 {
		t.Fatal("TRANSPORT_KEYS 的收尾没找到")
	}
	block := src[i : i+j+2]
	for _, k := range []string{"'token'", "'timeoutMs'", "'signal'", "'honorSignal'", "'dedupeKey'", "'basePath'", "'onUnauthorized'", "'headers'", "'method'", "'body'"} {
		if !strings.Contains(block, k) {
			t.Errorf("TRANSPORT_KEYS 少了 %s —— 它会漏进 fetch 的 init", k)
		}
	}
}

// TestAPIRequestInitPassThrough 放行面：调用方传的 RequestInit 字段必须原样
// 出现在 fetch 的 init 里（拆分前 fetch(url, Object.assign({}, opts, {...}))）。
func TestAPIRequestInitPassThrough(t *testing.T) {
	raw, err := os.ReadFile("api.js")
	if err != nil {
		t.Fatal(err)
	}
	assertTransportKeysRegistered(t, string(raw))

	prelude := `
let calls = 0, seen = null;
fetch = async (url, init) => {
  calls++; seen = init;
  return { status: 200, ok: true, headers: { get: () => 'application/json' }, json: async () => ({ ok: true }) };
};
`
	runAPIDriver(t, prelude, `
(async () => {
  const d = await api('overview', {
    credentials: 'include',
    cache: 'no-store',
    redirect: 'manual',
    mode: 'cors',
    referrerPolicy: 'no-referrer',
    keepalive: true,
    integrity: 'sha256-abc',
    body: JSON.stringify({ ping: 1 }),
    headers: { 'X-Test': '1' },
  });
  assert.strictEqual(d.ok, true);
  assert.strictEqual(calls, 1);
  // —— 放行面：这些全是标准 RequestInit，必须一个不少 ——
  assert.strictEqual(seen.credentials, 'include', 'credentials 被静默丢弃 = 真回归');
  assert.strictEqual(seen.cache, 'no-store');
  assert.strictEqual(seen.redirect, 'manual');
  assert.strictEqual(seen.mode, 'cors');
  assert.strictEqual(seen.referrerPolicy, 'no-referrer');
  assert.strictEqual(seen.keepalive, true);
  assert.strictEqual(seen.integrity, 'sha256-abc');
  // 调用方 headers 与传输层拼的头必须合并，不能互相覆盖。
  assert.strictEqual(seen.headers['X-Test'], '1');
  assert.strictEqual(seen.headers['Content-Type'], 'application/json');
  // 内部 signal 恒在（超时机制依赖它）。
  assert.ok(seen.signal && typeof seen.signal.addEventListener === 'function', 'fetch 必须带内部 AbortSignal');
  console.log('passthrough ok');
})().catch(e => { console.error(e); process.exit(1); });
`)
}

// TestAPITransportFieldsNotLeaked 拦截面：传输层专用字段（token/timeoutMs/
// dedupeKey/basePath/onUnauthorized/honorSignal）绝不能出现在 fetch 的 init 里；
// headers/signal/method/body 属于 RequestInit，必须由传输层显式赋正确值。
func TestAPITransportFieldsNotLeaked(t *testing.T) {
	prelude := `
let calls = 0, seen = null;
fetch = async (url, init) => {
  calls++; seen = init;
  return { status: 200, ok: true, headers: { get: () => 'application/json' }, json: async () => ({ ok: true }) };
};
`
	runAPIDriver(t, prelude, `
(async () => {
  let unauthorizedCalled = 0;
  const d = await api('overview', {
    method: 'POST',
    body: JSON.stringify({ a: 1 }),
    dedupeKey: 'dedupe-should-not-leak',
    timeoutMs: 40,
    basePath: '/panel/api/',
    honorSignal: false,
    onUnauthorized: () => { unauthorizedCalled++; },
  });
  assert.strictEqual(d.ok, true);
  assert.strictEqual(calls, 1);
  for (const k of ['token', 'timeoutMs', 'dedupeKey', 'basePath', 'onUnauthorized', 'honorSignal']) {
    assert.ok(!(k in seen), '传输层字段 ' + k + ' 不该出现在 fetch init 里');
  }
  // 这三个是真正的 RequestInit，必须由传输层赋值且值正确。
  assert.strictEqual(seen.method, 'POST');
  assert.strictEqual(seen.body, JSON.stringify({ a: 1 }));
  assert.ok(seen.headers && typeof seen.headers === 'object');
  assert.strictEqual(unauthorizedCalled, 0, '200 路径不该触发 401 回调');
  console.log('no-leak ok');
})().catch(e => { console.error(e); process.exit(1); });
`)
}

// TestAPIExternalSignalIgnoredByDefault 默认路径与拆分前同语义：调用方的
// signal 被内部 signal 覆盖，即使它已经 aborted，请求照样发出并正常返回。
func TestAPIExternalSignalIgnoredByDefault(t *testing.T) {
	prelude := `
let calls = 0, seen = null;
fetch = async (url, init) => {
  calls++; seen = init;
  return { status: 200, ok: true, headers: { get: () => 'application/json' }, json: async () => ({ ok: true }) };
};
`
	runAPIDriver(t, prelude, `
(async () => {
  // 1) 传入「已取消」的 signal：默认必须仍发请求，且不得立刻抛错。
  const ac = new AbortController();
  ac.abort();
  let err = null, resolved = null;
  try { resolved = await api('overview', { signal: ac.signal }); } catch (e) { err = e; }
  assert.strictEqual(err, null, '默认路径下外部 signal 不该让请求失败: ' + (err && err.message));
  assert.ok(resolved && resolved.ok === true, '默认路径必须真的拿到响应');
  assert.strictEqual(calls, 1, '默认路径必须真的发出请求');
  assert.notStrictEqual(seen.signal, ac.signal, '内部 signal 必须覆盖调用方的 signal（旧语义）');
  assert.strictEqual(seen.signal.aborted, false, '内部 signal 不该因外部 signal 已取消而中止');

  // 2) 飞行中外部 signal 取消：默认路径同样不受影响（请求照常完成）。
  const ac2 = new AbortController();
  let saw = null;
  fetch = (url, init) => new Promise((resolve) => {
    saw = init;
    setTimeout(() => resolve({ status: 200, ok: true, headers: { get: () => 'application/json' }, json: async () => ({ ok: true }) }), 20);
  });
  const p = api('overview', { signal: ac2.signal });
  setTimeout(() => ac2.abort(), 5);
  const d2 = await p;
  assert.strictEqual(d2.ok, true, '飞行中取消外部 signal 不该中止默认请求');
  assert.strictEqual(saw.signal.aborted, false, '外部 signal 取消不该传导到内部 signal');
  console.log('signal-default ok');
})().catch(e => { console.error(e); process.exit(1); });
`)
}

// TestAPIHonorSignalOptIn 显式 opt-in 才有外部取消能力。已取消的 signal +
// honorSignal:true 必须立即中止（AbortError，不是超时）；飞行中取消同样必须
// 中止并抛 AbortError。两者都不能被误标成 kind='timeout'。
func TestAPIHonorSignalOptIn(t *testing.T) {
	prelude := `
let calls = 0;
fetch = async (url, init) => {
  calls++;
  if (init.signal.aborted) throw abortErr();
  return { status: 200, ok: true, headers: { get: () => 'application/json' }, json: async () => ({ ok: true }) };
};
`
	runAPIDriver(t, prelude, `
(async () => {
  // 1) 预先取消：honorSignal 开启时必须中止。
  const ac = new AbortController();
  ac.abort();
  let err = null, resolved = null;
  try { resolved = await api('overview', { signal: ac.signal, honorSignal: true }); } catch (e) { err = e; }
  assert.strictEqual(resolved, null, 'honorSignal 开启时已取消的 signal 必须中止请求');
  assert.ok(err, 'honorSignal 开启时应抛错');
  assert.strictEqual(err.name, 'AbortError', '应按 AbortError 语义抛出: ' + err.name);
  assert.ok(!/超时/.test(err.message), '外部取消不能被误标成超时: ' + err.message);
  assert.strictEqual(err.kind, 'aborted', 'kind 应为 aborted（与 timeout 区分）: ' + err.kind);

  // 2) 飞行中取消：必须中止。
  const ac2 = new AbortController();
  fetch = (url, init) => new Promise((resolve, reject) => {
    calls++;
    init.signal.addEventListener('abort', () => reject(abortErr()));
  });
  let err2 = null, resolved2 = null;
  const p = api('overview', { signal: ac2.signal, honorSignal: true });
  setTimeout(() => ac2.abort(), 5);
  try { resolved2 = await p; } catch (e) { err2 = e; }
  assert.strictEqual(resolved2, null, '飞行中取消必须中止请求');
  assert.ok(err2 && err2.name === 'AbortError', '飞行中取消应按 AbortError 抛出: ' + (err2 && err2.name));
  assert.ok(!/超时/.test(err2.message), '飞行中取消不能被误标成超时: ' + err2.message);
  console.log('honorSignal ok');
})().catch(e => { console.error(e); process.exit(1); });
`)
}

// TestAPITimeoutStillWorksWithPassThrough 透传改造不能伤到超时：带 credentials
// 的请求仍必须在快预算内被中止，且文案仍是「请求超时（N 秒无响应）」。
func TestAPITimeoutStillWorksWithPassThrough(t *testing.T) {
	prelude := `
let calls = 0;
fetch = (url, init) => new Promise((resolve, reject) => {
  calls++;
  assert.strictEqual(init.credentials, 'include', '超时路径也必须保留透传字段');
  init.signal.addEventListener('abort', () => reject(abortErr()));
});
`
	runAPIDriver(t, prelude, `
(async () => {
  const t0 = Date.now();
  let err = null;
  try { await api('overview', { credentials: 'include' }); } catch (e) { err = e; }
  const dt = Date.now() - t0;
  assert.ok(err && /超时/.test(err.message), '永不 settle 的 fetch 仍必须超时: ' + (err && err.message));
  assert.strictEqual(err.kind, 'timeout', 'kind 应为 timeout: ' + err.kind);
  assert.ok(dt >= 20 && dt < 1000, '超时应接近配置值: ' + dt + 'ms');
  assert.strictEqual(calls, 1);
  console.log('timeout-with-passthrough ok');
})().catch(e => { console.error(e); process.exit(1); });
`)
}
