package pool

import (
	"path/filepath"
	"testing"
	"time"

	"traework2api/internal/auth"
)

func newDTestAuth(uid string) *auth.Auth {
	return &auth.Auth{UID: uid, AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999}
}

// ── 方案 D：签到 claim/status 双冷却 ──────────────────────────────
// 这些用例全部在**开关打开**下跑；开关关闭的旧行为由既有 scheduler 用例覆盖。

func newDualPool(t *testing.T) *Pool {
	t.Helper()
	p := New("")
	p.SetCheckinDualCooldown(true)
	return p
}

// 9074 只冷 claim：status 仍可查（ClaimAllowed=false 但 StatusAllowed=true）。
func TestDualCooldownClaimOnlyBlocksClaim(t *testing.T) {
	p := newDualPool(t)
	p.Add(newDTestAuth("u1"))
	now := time.Now()
	p.CooldownCheckinClaim("u1", 10*time.Minute, "9074")
	g, ok := p.CheckinGate("u1", now)
	if !ok {
		t.Fatal("gate 应存在")
	}
	if !g.Dual {
		t.Fatal("双冷却开关应生效")
	}
	if g.ClaimAllowed(now) {
		t.Error("claim 应被闸住")
	}
	if !g.StatusAllowed(now) {
		t.Error("9074 不该挡 status 查询")
	}
	if g.ClaimReason != "9074" {
		t.Errorf("原因应回原话，实得 %q", g.ClaimReason)
	}
	// 到期后恢复
	if !g.ClaimAllowed(now.Add(11 * time.Minute)) {
		t.Error("claim 闸到期后应放行")
	}
}

// status 闸与 claim 闸互不影响：status 失败不挡 claim，反之亦然。
func TestDualCooldownStatusIndependent(t *testing.T) {
	p := newDualPool(t)
	p.Add(newDTestAuth("u1"))
	now := time.Now()
	p.CooldownCheckinStatus("u1", 5*time.Minute)
	g, _ := p.CheckinGate("u1", now)
	if g.StatusAllowed(now) {
		t.Error("status 应被闸住")
	}
	if !g.ClaimAllowed(now) {
		t.Error("status 冷却不该挡 claim")
	}
	// 轮次跳过：status 被闸但 claim 可走 → 不该整轮跳过
	if p.CheckinRoundSkip("u1", now) {
		t.Error("只要有一边可走就不该跳过整轮")
	}
}

// 两边都闸住才跳过整轮。
func TestDualCooldownRoundSkipOnlyWhenBothBlocked(t *testing.T) {
	p := newDualPool(t)
	p.Add(newDTestAuth("u1"))
	now := time.Now()
	p.CooldownCheckinClaim("u1", 10*time.Minute, "9074")
	p.CooldownCheckinStatus("u1", 5*time.Minute)
	if !p.CheckinRoundSkip("u1", now) {
		t.Error("claim 与 status 都闸住时应跳过整轮")
	}
}

// pending 期间不许 claim，但 status 可查；到期后 claim 恢复。
func TestDualCooldownPendingBlocksClaim(t *testing.T) {
	p := newDualPool(t)
	p.Add(newDTestAuth("u1"))
	now := time.Now()
	until := now.Add(3 * time.Hour)
	p.MarkCheckinPending("u1", until, "复核未翻转")
	g, _ := p.CheckinGate("u1", now)
	if !g.Pending(now) {
		t.Fatal("应处于 pending")
	}
	if g.ClaimAllowed(now) {
		t.Error("pending 期间不许 claim")
	}
	if !g.StatusAllowed(now) {
		t.Error("pending 期间必须允许查 status")
	}
	if !g.ClaimAllowed(until.Add(time.Second)) {
		t.Error("pending 到期后 claim 应恢复")
	}
}

// 成功后清闸。
func TestClearCheckinGate(t *testing.T) {
	p := newDualPool(t)
	p.Add(newDTestAuth("u1"))
	p.CooldownCheckinClaim("u1", time.Hour, "9074")
	p.CooldownCheckinStatus("u1", time.Hour)
	p.MarkCheckinPending("u1", time.Now().Add(time.Hour), "pending")
	p.ClearCheckinGate("u1")
	now := time.Now()
	g, _ := p.CheckinGate("u1", now)
	if !g.ClaimAllowed(now) || !g.StatusAllowed(now) || g.Pending(now) {
		t.Errorf("清闸后应全部放行，实得 %+v", g)
	}
}

// 关开关立即恢复旧行为：新闸字段不再生效，只有 coolUntil 挡整轮。
func TestDualCooldownOffRestoresLegacy(t *testing.T) {
	p := newDualPool(t)
	p.Add(newDTestAuth("u1"))
	p.CooldownCheckinClaim("u1", time.Hour, "9074")
	p.SetCheckinDualCooldown(false)
	now := time.Now()
	g, _ := p.CheckinGate("u1", now)
	if g.Dual {
		t.Error("开关关闭后 Dual 应为 false")
	}
	if p.CheckinRoundSkip("u1", now) {
		t.Error("开关关闭时 claim 闸不该影响轮次（旧行为只认 coolUntil）")
	}
	// 再打开：闸还在（关闭不清字段）
	p.SetCheckinDualCooldown(true)
	g, _ = p.CheckinGate("u1", now)
	if g.ClaimAllowed(now) {
		t.Error("重新打开后原 claim 闸应恢复生效")
	}
}

// 双冷却字段必须落盘并能在重启后读回（pending 是「别重领」的记忆）。
func TestCheckinGatePersistsAcrossReload(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "state.json")
	p := New(fp)
	p.SetCheckinDualCooldown(true)
	p.Add(newDTestAuth("u1"))
	until := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	p.MarkCheckinPending("u1", until, "复核未翻转")
	p.CooldownCheckinClaim("u1", time.Hour, "9074")

	p2 := New(fp)
	p2.SetCheckinDualCooldown(true)
	g, ok := p2.CheckinGate("u1", time.Now())
	if !ok {
		t.Fatal("重载后账号应存在")
	}
	if !g.Pending(time.Now()) {
		t.Error("pending 未落盘/未读回")
	}
	if g.ClaimAllowed(time.Now()) {
		t.Error("claim 闸未落盘/未读回")
	}
}
