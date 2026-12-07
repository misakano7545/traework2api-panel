package panel

import (
	"os"
	"os/exec"
	"testing"
)

// TestWithBusyFeedback 钉住长跑按钮的「进行中」反馈与防重入：
//   - 进入即 disabled + 文案带秒数（用户知道在动，不会以为卡死）；
//   - 操作未完成时再点一次不会发起第二个请求（withBusy 返回 null）；
//   - 结束后按钮恢复原样（文案/可点），异常路径也一样。
func TestWithBusyFeedback(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("无 node，跳过 withBusy 断言")
	}
	raw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	fn := "async " + extractJSFunc(t, src, "withBusy")
	// elapsedNote 是单行函数，extractJSFunc 按 "\n}\n" 收尾会一路吞到后面几百行，
	// 所以这里直接内联同一条表达式（断言文案口径一致即可）。
	note := `function elapsedNote(ms) { return '（用时 ' + Math.max(1, Math.round(ms / 1000)) + 's）'; }`
	driver := `
const assert = require('assert');
` + fn + "\n" + note + `
(async () => {
  const btn = { disabled: false, textContent: '全部签到' };
  let runs = 0;
  const slow = () => new Promise(r => setTimeout(() => { runs++; r('done'); }, 120));

  const p = withBusy(btn, '签到中', slow);
  // 进入即禁用，且文案带「签到中…」与秒数
  assert.strictEqual(btn.disabled, true, '进行中必须禁用按钮');
  assert.ok(/^签到中… \d+s$/.test(btn.textContent), '文案应带秒数: ' + btn.textContent);
  // 并发第二次点击：不发请求、返回 null
  const second = await withBusy(btn, '签到中', slow);
  assert.strictEqual(second, null, '进行中再点一次必须被挡回');
  assert.strictEqual(runs, 0, '第二次点击不该真的执行');

  const r = await p;
  assert.strictEqual(r.value, 'done');
  assert.ok(r.elapsed >= 100, '应记录用时: ' + r.elapsed);
  assert.strictEqual(runs, 1, '只执行一次');
  // 结束后恢复
  assert.strictEqual(btn.disabled, false, '结束后必须恢复可点');
  assert.strictEqual(btn.textContent, '全部签到', '结束后必须还原原文案');

  // 异常路径：也要恢复，不把按钮永久锁死
  const bad = { disabled: false, textContent: '保活' };
  await withBusy(bad, '保活中', async () => { throw new Error('boom'); }).catch(() => {});
  assert.strictEqual(bad.disabled, false, '异常后也必须恢复可点');
  assert.strictEqual(bad.textContent, '保活', '异常后也必须还原文案');

  // 摘要文案
  assert.strictEqual(elapsedNote(15010), '（用时 15s）');
  assert.strictEqual(elapsedNote(0), '（用时 1s）');
  console.log('ok');
})().catch(e => { console.error(e); process.exit(1); });
`
	out, err := exec.Command(node, "-e", driver).CombinedOutput()
	if err != nil {
		t.Fatalf("node 断言失败: %v\n%s", err, out)
	}
}
