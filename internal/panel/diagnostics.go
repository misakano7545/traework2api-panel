package panel

import (
	"net/http"
)

// accountDiagnostics 账号诊断（方案 B 第三段，2026-12-08）。**只读**：
//
//   - 不调 upstream、不刷新余额、不改冷却、不落盘；
//   - 账号不在池里 → 404（运维要能区分「没这个号」）；
//   - 账号在但没有任何冷却/阶梯 → 200 + 空数组 + 零值（不是 404，也不是 500）。
//
// 为什么不做成 overview 的字段：阶梯档位/到期时间只在「何时恢复、要不要手动处理」
// 时才看；每行都渲染就是噪声，也会把首屏表格越堆越宽（codex 的结论，已采纳）。
func (p *Panel) accountDiagnostics(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	diag, exists := p.cfg.Pool.Diagnostics(uid)
	if !exists {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"uid":          diag.UID,
		"account_cool": diag.AccountCool,
		"fail_ladders": diag.FailLadders,
		"model_cool":   diag.ModelCool,
		"selection":    diag.Selection,
		"checkin":      diag.Checkin,
		"now":          diag.Now,
	})
}
