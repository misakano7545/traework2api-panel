package panel

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// apiFuncText 把 app.js 里的 async function api(...) 原样抠出来。
// extractJSFunc 只认 "function name("，会把 async 前缀切掉（node 里就成了
// 非 async 函数却含 await → SyntaxError），所以这里单独处理。
func apiFuncText(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	i := strings.Index(src, "async function api(")
	if i < 0 {
		t.Fatal("app.js 里找不到 async function api(")
	}
	j := strings.Index(src[i:], "\n}\n")
	if j < 0 {
		t.Fatal("api() 的收尾大括号没找到")
	}
	return src[i : i+j+3]
}

// runAPIDriver 在 node 里跑一段以 api() 为主体的断言脚本。
// prelude 里通常先替换 fetch，再调用 api()。
func runAPIDriver(t *testing.T, prelude, body string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("无 node，跳过 api 断言")
	}
	driver := `
const assert = require('assert');
const API_TIMEOUT_MS = 40;          // 测试缩时；app.js 里是 15000
const storedKey = () => '';
const openKey = () => {};
const abortErr = () => new DOMException('aborted', 'AbortError');
` + prelude + "\n" + apiFuncText(t) + "\n" + body
	out, err := exec.Command(node, "-e", driver).CombinedOutput()
	if err != nil {
		t.Fatalf("node 断言失败: %v\n%s", err, out)
	}
}

// TestAPIRequestTimeout 钉住 P1 的根因：没有超时，一个永不 settle 的 fetch
// 会把 ovBusy/usBusy 永久占住，轮询静默停摆且不报错。
func TestAPIRequestTimeout(t *testing.T) {
	prelude := `
let calls = 0;
fetch = (url, opts) => new Promise((resolve, reject) => {
  calls++;
  assert.ok(opts.signal, 'fetch 必须带 AbortSignal');
  opts.signal.addEventListener('abort', () => reject(abortErr()));
});
`
	runAPIDriver(t, prelude, `
(async () => {
  const t0 = Date.now();
  let err = null;
  try { await api('overview'); } catch (e) { err = e; }
  const dt = Date.now() - t0;
  assert.ok(err, '永不 settle 的 fetch 必须超时抛错');
  assert.ok(/超时/.test(err.message), '错误要说明超时: ' + (err && err.message));
  assert.ok(dt >= 20 && dt < 1000, '超时应接近配置值: ' + dt + 'ms');
  assert.strictEqual(calls, 1, '第一次请求应只发一次');

  let err2 = null;
  try { await api('overview'); } catch (e) { err2 = e; }
  assert.ok(err2 && /超时/.test(err2.message), '第二次请求也应超时');
  assert.strictEqual(calls, 2, '第二次请求必须真的发出');

  // 正常响应路径不受影响。
  fetch = async () => ({ status: 200, ok: true, headers: { get: () => 'application/json' }, json: async () => ({ ok: true }) });
  const d = await api('overview');
  assert.strictEqual(d.ok, true);
  console.log('OK');
})().catch(e => { console.error(e); process.exit(1); });
`)
}

// TestAPIBodyStallIsTimeout 响应头已到、body 停住（真 socket 的半包场景）：
// 必须被 abort 成超时错误，绝不能走 r.json().catch(() => ({})) 返回空对象——
// 那会让调用方把「读失败」渲染成「空数据」。
func TestAPIBodyStallIsTimeout(t *testing.T) {
	prelude := `
fetch = async (url, opts) => ({
  status: 200, ok: true,
  headers: { get: () => 'application/json' },
  json: () => new Promise((resolve, reject) => {
    // body 永远不结束，只对 abort 有反应（与真实 fetch 的中止语义一致）
    opts.signal.addEventListener('abort', () => reject(abortErr()));
  }),
});
`
	runAPIDriver(t, prelude, `
(async () => {
  let resolved = false, err = null;
  try { await api('overview'); resolved = true; } catch (e) { err = e; }
  assert.strictEqual(resolved, false, 'body 停住时 api() 绝不能成功返回');
  assert.ok(err && /超时/.test(err.message), 'body 停住必须报超时: ' + (err && err.message));
  console.log('OK');
})().catch(e => { console.error(e); process.exit(1); });
`)
}

// TestAPINonJSONResponseThrows 200 + text/html（反代登录页/错误页）必须抛错，
// 不能因为 r.ok 就当成正常数据。
func TestAPINonJSONResponseThrows(t *testing.T) {
	prelude := `
fetch = async () => ({
  status: 200, ok: true,
  headers: { get: () => 'text/html; charset=utf-8' },
  json: async () => ({}),
});
`
	runAPIDriver(t, prelude, `
(async () => {
  let resolved = false, err = null;
  try { await api('overview'); resolved = true; } catch (e) { err = e; }
  assert.strictEqual(resolved, false, '200 + text/html 绝不能成功返回');
  assert.ok(err && /不是 JSON/.test(err.message), '要明确报内容类型不对: ' + (err && err.message));
  console.log('OK');
})().catch(e => { console.error(e); process.exit(1); });
`)
}

// TestAPIParseFailureThrows 200 + JSON 内容类型但 body 是坏 JSON：抛解析失败，
// 不是返回 {}。
func TestAPIParseFailureThrows(t *testing.T) {
	prelude := `
fetch = async () => ({
  status: 200, ok: true,
  headers: { get: () => 'application/json' },
  json: async () => { throw new SyntaxError('Unexpected token < in JSON'); },
});
`
	runAPIDriver(t, prelude, `
(async () => {
  let resolved = false, err = null;
  try { await api('overview'); resolved = true; } catch (e) { err = e; }
  assert.strictEqual(resolved, false, '坏 JSON 绝不能成功返回');
  assert.ok(err && /解析失败/.test(err.message), '要报解析失败: ' + (err && err.message));
  console.log('OK');
})().catch(e => { console.error(e); process.exit(1); });
`)
}

// TestOverviewShapeGuard 形状闸独立于传输层：即使 api() 今后被换掉，
// accounts 缺失/非数组也不能触达渲染层。
func TestOverviewShapeGuard(t *testing.T) {
	raw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	i := strings.Index(src, "function overviewShapeOk(")
	if i < 0 {
		t.Fatal("app.js 里找不到 overviewShapeOk(")
	}
	j := strings.Index(src[i:], "\n}\n")
	if j < 0 {
		t.Fatal("overviewShapeOk 的收尾大括号没找到")
	}
	fn := src[i : i+j+3]
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("无 node，跳过形状闸断言")
	}
	driver := `
const assert = require('assert');
` + fn + `
assert.strictEqual(overviewShapeOk({ accounts: [] }), true);
assert.strictEqual(overviewShapeOk({ accounts: [{ uid: 'u1' }] }), true);
assert.strictEqual(overviewShapeOk({}), false);
assert.strictEqual(overviewShapeOk(null), false);
assert.strictEqual(overviewShapeOk(undefined), false);
assert.strictEqual(overviewShapeOk({ accounts: null }), false);
assert.strictEqual(overviewShapeOk({ accounts: {} }), false);
console.log('OK');
`
	out, err := exec.Command(node, "-e", driver).CombinedOutput()
	if err != nil {
		t.Fatalf("node 断言失败: %v\n%s", err, out)
	}
}
