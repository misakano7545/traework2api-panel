package panel

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 账号表「轮询不得把半截权重写进库」的 DOM 级回归（2026-12-09，4×P1 复审）。
//
// 为什么不再用字符串断言：cefd238 里 change 处理器写着 `if (!inp.isConnected) return;`，
// 28 条 `strings.Contains` 断言全绿，但真实浏览器里**行被搬动/摘除时派发的 change
// 拿到的 isConnected 仍然是 true**（2026-12-09 在 Chrome 143 实测：insertBefore 搬行、
// remove() 摘行，change/blur/focusout 派发瞬间 target.isConnected 都是 true）。
// 也就是说那条守卫从来没拦住过半截值，字符串断言也永远发现不了。
//
// 现在这条用例用 node + testdata/minidom.js 把 app.js **整份**跑起来（不是抠片段），
// 由 minidom 复刻上述浏览器语义，然后断言四件事：
//   1) 编辑中的行被重排 → 0 次 POST，焦点和已敲内容都保留；
//   2) 编辑中的行从列表消失 → 0 次 POST（这条只有一个「接管标记」能拦住）；
//   3) 用户自己失焦 → 恰好 1 次 POST，值是敲完的整数（放行面，守卫不能吞真提交）；
//   4) 列表清空 → 残留的主行/详情行必须被摘干净（P1-2 的「清残留」）。
//
// 在 cefd238 上跑这份用例：第 1 步就因为重排把焦点搬走而失败（旧实现没有冻结排序），
// 回退任一机制（weightEditingUid / takeOverWeightEdits / 空态两行清理）也会各自变红。
func TestAccountsWeightEditingDom(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("无 node，跳过账号表 DOM 回归")
	}
	cmd := exec.Command(node, filepath.Join("testdata", "accounts_dom_driver.js"), ".")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("账号表 DOM 用例失败: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "DOM-TESTS OK") {
		t.Fatalf("账号表 DOM 用例没有跑到收口标记：\n%s", out)
	}
}

// 守卫的判据不能再回到 isConnected：实测它在「行被搬动/摘除」时仍为 true，
// 用它判「用户是否结束编辑」既拦不住半截值（P1-1）也没有任何断言能发现（P1-3）。
// 这条源码断言钉住「别再把它写回来」，行为面由上一个用例兜住。
func TestWeightGuardDoesNotUseIsConnected(t *testing.T) {
	src := readAppJS(t)
	start := strings.Index(src, "function bindWeightEditing(")
	if start < 0 {
		t.Fatal("找不到 bindWeightEditing（权重编辑的可测入口）")
	}
	body := src[start:]
	if end := strings.Index(body, "\n}\n"); end > 0 {
		body = body[:end]
	}
	// 只看代码：注释里会解释「为什么不能用 isConnected」，那不是判据。
	if strings.Contains(stripJSComments(body), ".isConnected") {
		t.Error("权重提交判据里又出现了 .isConnected：实测行被搬动/摘除时它仍为 true，拦不住半截值；" +
			"请用渲染器接管标记（takeOverWeightEdits/__wgtTakeover）判，并保留 DOM 用例")
	}
}
