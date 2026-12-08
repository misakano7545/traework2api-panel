package panel

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// 诊断弹窗竞态回归（2026-12-08 P1）。
//
// 事故：账号菜单里连点两个账号，两个 /diagnostics GET 并发在飞。谁后到谁写 DOM，
// 于是「先点的账号 A」如果响应更慢，会把后点的 B 覆盖掉——标题（diagWho）也被
// 一起写回 A，面板上出现 A 的标题配 B 的数据，或反之，且没有任何报错。
//
// 修复靠三处协作，缺一处就会退回：
//  1. 每次 open 推进 diagSeq 并写到 veil.dataset.seq；
//  2. 响应回来先比对序号，过期响应**整段丢弃**（标题、正文、错误都不写）；
//  3. close 也推进序号，关掉之后在飞的响应不得再写隐藏弹窗。
//
// 这里用 node 直接执行从 app.js 抠出来的真实函数（openDiag / closeDiag），
// 用可控 promise 复现「乱序返回」，而不是只做字符串存在性检查。没有 node 就跳过
// ——与仓库其它前端断言一致，是给改这块的人兜底，不是 CI 硬依赖。
func TestDiagOpenRaceLastClickWins(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("无 node，跳过诊断弹窗竞态断言")
	}
	raw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	// 与 extractJSFunc 同口径：Windows 检出是 CRLF，先归一成 LF 再抠函数。
	src := strings.ReplaceAll(string(raw), "\r\n", "\n")

	driver := `
const assert = require('assert');
const mk = () => ({
  dataset: {},
  classList: { on: false, add() { this.on = true; }, remove() { this.on = false; } },
  innerHTML: '',
  textContent: '',
});
const els = { diagVeil: mk(), diagBody: mk(), diagWho: mk() };
function $(id) { return els[id]; }
const calls = [];
function api(path) {
  return new Promise((resolve, reject) => { calls.push({ path, resolve, reject }); });
}
function esc(s) { return String(s); }
function renderDiagnostics(d) { return 'RENDER:' + d.uid + ':' + d.n; }
` + extractJSDiagSeq(t, src) + "\n" +
		extractJSFunc(t, src, "closeDiag") + "\n" +
		extractJSAsyncFunc(t, src, "openDiag") + `
const READ = '<div class="state">读取中…</div>';

(async () => {
  // 1) 连点 A → B：B 先回、A 后回。最终必须完整显示 B（标题和正文都是）。
  const pA = openDiag('A');
  const pB = openDiag('B');
  assert.strictEqual(calls.length, 2, '两次点击都应发请求');
  calls[1].resolve({ uid: 'B', now: 1, n: 'B' });
  await pB;
  calls[0].resolve({ uid: 'A', now: 1, n: 'A' });
  await pA;
  assert.ok(els.diagWho.textContent.startsWith('B ·'), '标题必须是最后点的 B，实得：' + els.diagWho.textContent);
  assert.strictEqual(els.diagBody.innerHTML, 'RENDER:B:B', '正文必须是 B 的响应');

  // 2) 连点 C → D：C 在 D 返回前先回。C 是过期响应，正文必须还停在「读取中」。
  const pC = openDiag('C');
  const pD = openDiag('D');
  calls[2].resolve({ uid: 'C', now: 1, n: 'C' });
  await pC;
  assert.strictEqual(els.diagBody.innerHTML, READ, '被后点覆盖后，旧响应不得写正文');
  assert.strictEqual(els.diagWho.textContent, 'D', '标题不能被旧响应写回 C，实得：' + els.diagWho.textContent);
  calls[3].resolve({ uid: 'D', now: 1, n: 'D' });
  await pD;
  assert.strictEqual(els.diagBody.innerHTML, 'RENDER:D:D');

  // 3) 点开 E 后立刻关闭：在飞响应回来不得再写隐藏弹窗。
  const pE = openDiag('E');
  assert.strictEqual(els.diagVeil.classList.on, true, '打开时应有 on');
  closeDiag();
  assert.strictEqual(els.diagVeil.classList.on, false, '关闭应移除 on');
  calls[4].resolve({ uid: 'E', now: 1, n: 'E' });
  await pE;
  assert.strictEqual(els.diagBody.innerHTML, READ, '关闭后在飞响应不得写 DOM');

  // 4) 过期请求失败也不能把错误文案盖到新账号上。
  const pF = openDiag('F');
  const pG = openDiag('G');
  calls[5].reject(new Error('boom-F'));
  await pF;
  assert.strictEqual(els.diagBody.innerHTML, READ, '过期错误不得写进弹窗');
  assert.strictEqual(els.diagWho.textContent, 'G', '过期错误不得把标题写回 F');
  calls[6].resolve({ uid: 'G', now: 1, n: 'G' });
  await pG;
  assert.strictEqual(els.diagBody.innerHTML, 'RENDER:G:G');

  console.log('DIAG-RACE-OK');
})().catch(e => { console.error(e); process.exit(1); });
`

	out, err := exec.Command(node, "-e", driver).CombinedOutput()
	if err != nil {
		t.Fatalf("node 竞态断言失败: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "DIAG-RACE-OK") {
		t.Fatalf("node 未跑到收尾标记，断言可能被跳过：%s", out)
	}
}

// extractJSAsyncFunc 抠顶层 async 函数（extractJSFunc 只认 "function name("，
// 会把 async 前缀切掉，剩下的 await 变成语法错误，所以这里单独找完整声明）。
func extractJSAsyncFunc(t *testing.T, src, name string) string {
	t.Helper()
	i := strings.Index(src, "async function "+name+"(")
	if i < 0 {
		t.Fatalf("app.js 里找不到 async function %s", name)
	}
	j := strings.Index(src[i:], "\n}\n")
	if j < 0 {
		t.Fatalf("%s 的收尾大括号没找到", name)
	}
	return src[i : i+j+3]
}

// extractJSDiagSeq 抠序号声明那一行，避免测试里再抄一份常量。
func extractJSDiagSeq(t *testing.T, src string) string {
	t.Helper()
	const decl = "let diagSeq = 0;"
	i := strings.Index(src, decl)
	if i < 0 {
		t.Fatalf("app.js 里找不到 %q（诊断请求序号缺失）", decl)
	}
	j := strings.IndexByte(src[i:], '\n')
	if j < 0 {
		return src[i:]
	}
	return src[i : i+j]
}
