package panel

import (
	"strings"
	"testing"
)

// 权重输入的「轮询不得静默提交」护栏（2026-12-07 P1 回归）。
//
// 事故：账号表每 5s 由 loadOverview 整体重渲染 tbody，正在编辑的输入框被移除时
// 浏览器会补发 change，于是「想输 30、刚敲了 3」在 6s 后被当成 weight=3 落库，
// 焦点一起丢。修复靠三处协作，缺任何一处都会退回原状，所以这里逐条钉住：
//
//  1. renderAccounts 在有编辑中的输入时直接返回（不重建 tbody）；
//  2. change 处理器拒收已从 DOM 摘掉的输入框（isConnected 守卫）；
//  3. 有 focusin/focusout + Enter 的显式提交路径（否则用户没法保存）。
//
// 真实浏览器行为（轮询期间 0 次 POST、焦点保留）由 Playwright 复验，见提交说明。
func TestWeightInputPollingGuard(t *testing.T) {
	js := string(appJS)

	// 1) 编辑中不重建表：renderAccounts 开头必须有 wgtIsEditing() 的早退。
	fn := strings.Index(js, "function renderAccounts(raw) {")
	if fn < 0 {
		t.Fatal("找不到 renderAccounts")
	}
	guard := strings.Index(js[fn:], "if (wgtIsEditing()) return;")
	build := strings.Index(js[fn:], "const tb = $('accBody');")
	if guard < 0 {
		t.Errorf("renderAccounts 必须在编辑中早退（wgtIsEditing）")
	} else if build >= 0 && guard > build {
		t.Errorf("早退必须发生在碰 tbody 之前（guard=%d build=%d）", guard, build)
	}

	// 2) change 只接受仍在 DOM 里的输入框。
	ci := strings.Index(js, "$('accBody').addEventListener('change'")
	if ci < 0 {
		t.Fatal("找不到权重 change 处理器")
	}
	chunk := js[ci : ci+700]
	if !strings.Contains(chunk, "if (!inp.isConnected) return;") {
		t.Errorf("change 处理器必须用 isConnected 拒收被移除的输入框：\n%s", chunk)
	}

	// 3) 编辑状态与显式提交路径存在。
	for _, want := range []string{
		"$('accBody').addEventListener('focusin'",
		"$('accBody').addEventListener('focusout'",
		// 回车 = 显式提交（否则「编辑中不重建」会让人没法保存）
		"ev.key !== 'Enter'",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("缺少 %q（编辑状态/显式提交路径）", want)
		}
	}
}
