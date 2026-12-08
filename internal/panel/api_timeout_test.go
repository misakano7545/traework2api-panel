package panel

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// apiJSSource 读独立传输层 api.js。改抽后 app.js 的 api() 只是薄封装（分级
// 超时 + 401 竞态判断），真正的 fetch/AbortController/错误归一都在这里。node 驱动
// 必须先 eval 它，才能像改抽前一样把 api() 当完整入口来断言。
// IIFE 挂 globalThis.API（浏览器里就是 window.API），node -e 顶层同样可见。
func apiJSSource(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("api.js")
	if err != nil {
		t.Fatalf("读 api.js 失败: %v", err)
	}
	if !strings.Contains(string(raw), "root.API =") {
		t.Fatal("api.js 没有把 API 挂到全局（node 驱动与页面都靠它）")
	}
	return string(raw)
}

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

// timeoutBlock 抠出「API_TIMEOUT_MS 常量 + longRunBudgetMs + apiTimeoutFor」整段，
// 并把快端点预算替换成测试用的毫秒值（app.js 里是 15000）。
// 所有 node 驱动的 api() 用例都需要这段，否则 api() 里的 apiTimeoutFor 未定义。
func timeoutBlock(t *testing.T, fastBudget string) string {
	t.Helper()
	raw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	start := strings.Index(src, "const API_TIMEOUT_MS")
	fi := strings.Index(src, "function apiTimeoutFor(")
	if start < 0 || fi < 0 {
		t.Fatal("app.js 里找不到超时分级的常量/函数")
	}
	j := strings.Index(src[fi:], "\n}\n")
	if j < 0 {
		t.Fatal("apiTimeoutFor 的收尾大括号没找到")
	}
	block := src[start : fi+j+3]
	return strings.Replace(block, "const API_TIMEOUT_MS = 15000;", "const API_TIMEOUT_MS = "+fastBudget+";", 1)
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
let accRaw = [];
const storedKey = () => '';
const openKey = () => {};
const abortErr = () => new DOMException('aborted', 'AbortError');
` + timeoutBlock(t, "40") + "\n" + apiJSSource(t) + "\n" + prelude + "\n" + apiFuncText(t) + "\n" + body
	out, err := exec.Command(node, "-e", driver).CombinedOutput()
	if err != nil {
		t.Fatalf("node 断言失败: %v\n%s", err, out)
	}
}

// TestCheckinStatusUsesLongTierAndBusy 覆盖逐号串行的只读查询：
// checkin_status 在服务端是 for range Pool.List() 逐号打上游，与 checkin 同属
// 长跑档；按钮必须走 withBusy，否则上游劣化时既假超时又能连点并发两轮。
func TestCheckinStatusUsesLongTierAndBusy(t *testing.T) {
	raw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	if !strings.Contains(src, "'checkin_status'") ||
		!strings.Contains(src, "'accounts/rotate-device-all', 'checkin_status'") {
		t.Fatal("checkin_status 必须登记在 LONG_RUN_PATHS（与 checkin 同档预算）")
	}
	if !strings.Contains(src, "withBusy($('btnCheckinState'), '查询签到中'") {
		t.Fatal("btnCheckinState 必须走 withBusy（禁用+秒级文案+防重复点击）")
	}
	if strings.Contains(src, "$('btnCheckinState').onclick = async () => {\n    const b = $('btnCheckinState');") {
		t.Fatal("旧实现（只 disabled、无计时/防重入）不应残留")
	}
}

// 给足预算。用缩时注入验证机制本身，不真的等两分钟。
func TestAPITimeoutTiers(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("无 node，跳过超时分級断言")
	}
	block := timeoutBlock(t, "40")
	driver := `
const assert = require('assert');
let accRaw = [];
` + block + `
const abortErr = () => new DOMException('aborted', 'AbortError');
// —— 口径断言：长跑端点放宽，其余（含带 query 的 GET）保持快预算 ——
assert.strictEqual(apiTimeoutFor('overview'), 40);
assert.strictEqual(apiTimeoutFor('checkin'), 180000);
assert.strictEqual(apiTimeoutFor('balance'), 180000);
assert.strictEqual(apiTimeoutFor('keepalive'), 180000);
assert.strictEqual(apiTimeoutFor('accounts/rotate-device-all'), 180000);
assert.strictEqual(apiTimeoutFor('checkin_status'), 180000, '逐号串行查询也必须走长跑档');
assert.strictEqual(apiTimeoutFor('checkin?x=1'), 180000);
assert.strictEqual(apiTimeoutFor('usage?hours=72'), 40);
// 下限自洽：典型 18 号按公式应得的预算必须 ≤ 下限，否则首屏 accRaw 未加载时
// （落到下限）18 号池会被误判超时。
assert.ok(LONG_RUN_BASE_MS + 18 * LONG_RUN_PER_ACCOUNT_MS <= LONG_RUN_MIN_MS,
  '18 号公式预算 ' + (LONG_RUN_BASE_MS + 18 * LONG_RUN_PER_ACCOUNT_MS) + 'ms 必须 ≤ 下限 ' + LONG_RUN_MIN_MS + 'ms');
assert.ok(longRunBudgetMs(18) <= LONG_RUN_MIN_MS, '18 号实际预算不得高于下限');
accRaw = new Array(18).fill({});
assert.strictEqual(apiTimeoutFor('checkin'), LONG_RUN_MIN_MS, '18 号池按公式取预算');
accRaw = new Array(1000).fill({});
assert.strictEqual(apiTimeoutFor('balance'), 1800000, '上限 30min');
console.log('budget ok');
`
	out, err := exec.Command(node, "-e", driver).CombinedOutput()
	if err != nil {
		t.Fatalf("node 预算断言失败: %v\n%s", err, out)
	}

	// —— 行为断言：长端点跨过快预算仍不被中止；快端点照常 40ms 超时 ——
	body := `
(async () => {
  // 1) 快端点：40ms 内必须超时。
  let fastErr = null;
  try { await api('overview'); } catch (e) { fastErr = e; }
  assert.ok(fastErr && /超时/.test(fastErr.message), '快端点必须超时: ' + (fastErr && fastErr.message));

  // 2) 长跑端点：120ms 时仍在途（远超快预算），250ms 才超时。
  let longErr = null, settled = false;
  const p = api('checkin', { method: 'POST', body: '{}' }).catch(e => { longErr = e; });
  await new Promise(r => setTimeout(r, 120));
  assert.strictEqual(longErr, null, '长跑端点不该在快预算内被中止');
  await p;
  assert.ok(longErr && /超时/.test(longErr.message), '长跑端点最终也应有超时兜底');
  assert.ok(/1 秒/.test(longErr.message), '超时文案应报告实际预算: ' + longErr.message);

  // 3) 长跑端点正常返回：不被任何计时器误伤。
  fetch = async () => ({ status: 200, ok: true, headers: { get: () => 'application/json' }, json: async () => ({ ok: true }) });
  const d = await api('checkin', { method: 'POST', body: '{}' });
  assert.strictEqual(d.ok, true);
  console.log('behavior ok, calls=' + calls);
})().catch(e => { console.error(e); process.exit(1); });
`
	// 复用 api() 本体 + 上面的 block（含预算函数）。
	full := `
const assert = require('assert');
let accRaw = [];
const storedKey = () => '';
const openKey = () => {};
` + block + `
` + apiJSSource(t) + `
` + apiFuncText(t) + `
// 快预算 40ms 由上面的 block 定义；长跑预算缩到 250ms，避免等两分钟。
longRunBudgetMs = () => 250;
let calls = 0;
fetch = (url, opts) => new Promise((resolve, reject) => {
  calls++;
  opts.signal.addEventListener('abort', () => reject(abortErr()));
});
const abortErr = () => new DOMException('aborted', 'AbortError');
` + body
	out, err = exec.Command(node, "-e", full).CombinedOutput()
	if err != nil {
		t.Fatalf("node 行为断言失败: %v\n%s", err, out)
	}
}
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
