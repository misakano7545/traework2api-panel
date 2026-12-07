package panel

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestAPIRequestTimeout 钉住 P1 的根因：没有超时，一个永不 settle 的 fetch
// 会把 ovBusy/usBusy 永久占住，轮询静默停摆且不报错。
//
// 做法：把 api() 原样抠出来在 node 里跑，fetch 换成「只等 abort」的 Promise，
// 用 40ms 缩短超时。断言三件事：
//  1. 挂起的 fetch 会在超时后抛错，且错误可读（落在 markStale 的 message 里）；
//  2. 第二次请求仍真的发出（超时不会把调用方永久锁死）；
//  3. 正常响应路径不受超时改造影响。
func TestAPIRequestTimeout(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("无 node，跳过 api 超时断言")
	}
	raw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	// extractJSFunc 只认 "function name("，会把 async 前缀切掉（node 里就成了
	// 非 async 函数却含 await → SyntaxError）。这里按 async 版完整抠取。
	i := strings.Index(src, "async function api(")
	if i < 0 {
		t.Fatal("app.js 里找不到 async function api(")
	}
	j := strings.Index(src[i:], "\n}\n")
	if j < 0 {
		t.Fatal("api() 的收尾大括号没找到")
	}
	apiFunc := src[i : i+j+3]
	driver := `
const assert = require('assert');
const API_TIMEOUT_MS = 40;          // 测试缩时；app.js 里是 15000
const storedKey = () => '';
const openKey = () => {};
let calls = 0;
fetch = (url, opts) => new Promise((resolve, reject) => {
  calls++;
  assert.ok(opts.signal, 'fetch 必须带 AbortSignal');
  opts.signal.addEventListener('abort', () => reject(new Error('aborted')));
});
` + apiFunc + `
(async () => {
  const t0 = Date.now();
  let err = null;
  try { await api('overview'); } catch (e) { err = e; }
  const dt = Date.now() - t0;
  assert.ok(err, '永不 settle 的 fetch 必须超时抛错');
  assert.ok(/超时/.test(err.message), '错误要说明超时: ' + (err && err.message));
  assert.ok(dt >= 20 && dt < 1000, '超时应接近配置值: ' + dt + 'ms');
  assert.strictEqual(calls, 1, '第一次请求应只发一次');

  // 第二次请求仍能发起：超时不能把调用方永久锁死。
  let err2 = null;
  try { await api('overview'); } catch (e) { err2 = e; }
  assert.ok(err2 && /超时/.test(err2.message), '第二次请求也应超时');
  assert.strictEqual(calls, 2, '第二次请求必须真的发出');

  // 正常响应路径不受影响。
  fetch = async () => ({ status: 200, ok: true, json: async () => ({ ok: true }) });
  const d = await api('overview');
  assert.strictEqual(d.ok, true);
  console.log('OK');
})().catch(e => { console.error(e); process.exit(1); });
`
	out, err := exec.Command(node, "-e", driver).CombinedOutput()
	if err != nil {
		t.Fatalf("node 断言失败: %v\n%s", err, out)
	}
}
