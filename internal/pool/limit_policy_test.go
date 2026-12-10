package pool

import (
	"context"
	"testing"
	"time"
)

// 账号池限流（2026-12-10）：MaxActiveAccounts / AccountRPM 的行为测试。
//
// 三条硬要求，缺一条就等于功能没做对：
//  1. 上限生效（该挡的挡住）
//  2. 0 = 关闭（不该挡的必须放行，且与旧版逐字节一致）
//  3. 旁路不能绕过（粘性 / 显式取号 / 显式取号带模型）

// fixedClock 让 now() 可控，避免测试里睡 60 秒等 RPM 窗口滑出。
type fixedClock struct{ t time.Time }

func (c *fixedClock) now() time.Time          { return c.t }
func (c *fixedClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newClockPool(uids ...string) (*Pool, *fixedClock) {
	p := newTestPool(uids...)
	c := &fixedClock{t: time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)}
	// nowFn 是包内字段（注释写着「测试用；生产路径不设置」），同包测试直接赋值。
	p.nowFn = c.now
	return p, c
}

// ── 1. MaxActiveAccounts ─────────────────────────────────────────

// 上限 N=1 时：第二个号拿不到占用；第一个号释放后名额可被任何号拿到。
func TestMaxActiveAccountsBlocksNewAccountUntilRelease(t *testing.T) {
	p, _ := newClockPool("u1", "u2")
	p.ApplyLimits(Limits{MaxActiveAccounts: 1})

	a := p.Pick()
	if a == nil {
		t.Fatal("上限 1 时应能拿到第一个号")
	}
	first := a.UID

	// 同一个号还能再拿（复用不增加不同账号数）——这是口径的核心。
	if b := p.Pick(); b == nil || b.UID != first {
		t.Fatalf("同一账号应可复用，得到 %+v", b)
	}
	// 两个号都在活动集里，总数仍是 1，第三个请求仍只能拿到 first。
	if b := p.Pick(); b == nil || b.UID != first {
		t.Fatalf("仍应复用 %s，得到 %+v", first, b)
	}

	// 释放 first 的两份占用 → 名额归还，另一个号才能进来。
	p.Release(first)
	p.Release(first)
	b := p.Pick()
	if b == nil {
		t.Fatal("释放后应能拿到账号")
	}
	p.Release(b.UID)
}

// 0 = 关闭：两个号都能被选中，行为与旧版一致。
func TestMaxActiveAccountsZeroIsDisabled(t *testing.T) {
	p, _ := newClockPool("u1", "u2")
	p.ApplyLimits(Limits{MaxActiveAccounts: 0})

	seen := map[string]bool{}
	for i := 0; i < 30; i++ {
		a := p.Pick()
		if a == nil {
			t.Fatal("关闭时不该出现选不到号")
		}
		seen[a.UID] = true
		p.Release(a.UID)
	}
	if len(seen) < 2 {
		t.Fatalf("关闭时两个号都应被用到，实际只用到了 %v", seen)
	}
}

// 降限不撤销在途：上限从 2 降到 1 时，已有的两份占用都要跑完。
func TestMaxActiveAccountsLoweringKeepsInFlight(t *testing.T) {
	p, _ := newClockPool("u1", "u2")
	p.ApplyLimits(Limits{MaxActiveAccounts: 2})

	a := p.Pick()
	b := p.Pick()
	if a == nil || b == nil {
		t.Fatal("上限 2 时应能拿到两个号")
	}

	p.ApplyLimits(Limits{MaxActiveAccounts: 1})
	// 两个在途都不能被撤销：Status 里 in_flight 仍应可见。
	inflight := 0
	for _, u := range []string{a.UID, b.UID} {
		if st, ok := p.Status(u); ok && st.InFlight > 0 {
			inflight++
		}
	}
	if inflight == 0 {
		t.Fatal("降限撤销了在途请求（in_flight 被清零）")
	}

	p.Release(a.UID)
	p.Release(b.UID)
}

// ── 2. AccountRPM ────────────────────────────────────────────────

// 单号每分钟 N 次：N 次内放行，第 N+1 次被跳过。
func TestAccountRPMBlocksAfterLimit(t *testing.T) {
	p, c := newClockPool("u1")
	p.ApplyLimits(Limits{AccountRPM: 2})

	// 前两次应成功
	for i := 0; i < 2; i++ {
		a := p.Pick()
		if a == nil {
			t.Fatalf("第 %d 次应被放行", i+1)
		}
		p.Release(a.UID)
	}
	// 第三次应被挡（只有 u1 一个号 → 没有候选）
	if a := p.Pick(); a != nil {
		t.Fatalf("超过 rpm 上限仍选中了 %s", a.UID)
	}

	// 窗口滑出后恢复
	c.advance(61 * time.Second)
	if a := p.Pick(); a == nil {
		t.Fatal("窗口滑出后应恢复")
	}
}

// 释放不退还额度：失败/重试也照样消耗（上游确实收到了请求）。
func TestAccountRPMNotRefundedByRelease(t *testing.T) {
	p, _ := newClockPool("u1")
	p.ApplyLimits(Limits{AccountRPM: 1})

	a := p.Pick()
	if a == nil {
		t.Fatal("第一次应放行")
	}
	p.Release(a.UID) // 立刻释放

	if b := p.Pick(); b != nil {
		t.Fatal("释放不该退还 rpm 额度")
	}
}

// 0 = 关闭：连打 50 次都不该被挡。
func TestAccountRPMZeroIsDisabled(t *testing.T) {
	p, _ := newClockPool("u1")
	p.ApplyLimits(Limits{AccountRPM: 0})

	for i := 0; i < 50; i++ {
		a := p.Pick()
		if a == nil {
			t.Fatalf("关闭时第 %d 次被挡", i+1)
		}
		p.Release(a.UID)
	}
}

// 多号时：u1 打满额度后应换到 u2，而不是整体失败。
func TestAccountRPMFailsOverToOtherAccount(t *testing.T) {
	p, _ := newClockPool("u1", "u2")
	p.ApplyLimits(Limits{AccountRPM: 1})

	a := p.Pick()
	if a == nil {
		t.Fatal("第一次应放行")
	}
	first := a.UID
	p.Release(first)

	b := p.Pick()
	if b == nil {
		t.Fatal("第一个号打满后应换号，不该整体失败")
	}
	if b.UID == first {
		t.Fatalf("应换到另一个号，仍拿到 %s", b.UID)
	}
	p.Release(b.UID)
}

// ── 3. 旁路不可绕过 ───────────────────────────────────────────────

// 显式取号（Acquire / AcquireIfHealthy / AcquireIfHealthyModel）同样受闸。
func TestActiveAccountsGateCoversExplicitPaths(t *testing.T) {
	p, _ := newClockPool("u1", "u2")
	p.ApplyLimits(Limits{MaxActiveAccounts: 1})

	if !p.Acquire("u1") {
		t.Fatal("u1 首次显式取号应成功")
	}
	if p.Acquire("u2") {
		t.Fatal("活动账号已满，u2 的显式取号应被拒")
	}
	if _, ok := p.AcquireIfHealthy("u2"); ok {
		t.Fatal("活动账号已满，AcquireIfHealthy 应被拒")
	}
	if _, ok := p.AcquireIfHealthyModel("u2", "m1"); ok {
		t.Fatal("活动账号已满，AcquireIfHealthyModel 应被拒")
	}
	// 放行面：u1 自己仍可用
	if _, ok := p.AcquireIfHealthy("u1"); !ok {
		t.Fatal("已活动的账号应可继续取号")
	}
	p.Release("u1")
	p.Release("u1")
}

func TestAccountRPMGateCoversExplicitPaths(t *testing.T) {
	p, _ := newClockPool("u1")
	p.ApplyLimits(Limits{AccountRPM: 1})

	if !p.Acquire("u1") {
		t.Fatal("首次应成功")
	}
	p.Release("u1")
	if p.Acquire("u1") {
		t.Fatal("rpm 打满后 Acquire 应被拒")
	}
	if _, ok := p.AcquireIfHealthy("u1"); ok {
		t.Fatal("rpm 打满后 AcquireIfHealthy 应被拒")
	}
	if _, ok := p.AcquireIfHealthyModel("u1", "m1"); ok {
		t.Fatal("rpm 打满后 AcquireIfHealthyModel 应被拒")
	}
}

// 粘性命中也受闸：否则粘住的号会变成无限通道。
func TestAccountRPMGateCoversSticky(t *testing.T) {
	p, _ := newClockPool("u1", "u2")
	p.ApplyLimits(Limits{AccountRPM: 1})

	// 用掉 u1 的额度
	a := p.Pick()
	if a == nil {
		t.Fatal("首次应放行")
	}
	first := a.UID
	p.Release(first)

	// 粘到 first 上：额度已满，应解绑（StickyDropped）而不是硬用
	res, err := p.AcquireLease(context.Background(), AcquireRequest{Sticky: first})
	if err == nil && res.Auth != nil && res.Auth.UID == first {
		t.Fatal("粘性命中绕过了 rpm 闸")
	}
	if res.Lease != nil {
		p.ReleaseLease(res.Lease)
	}
}

// ── 4. 兼容性 ────────────────────────────────────────────────────

// 两个新项都缺席（0）时，行为与旧版完全一致：选号仍轮转、不被任何新闸影响。
func TestLimitPolicyDefaultsKeepLegacyBehaviour(t *testing.T) {
	p, _ := newClockPool("u1", "u2", "u3")
	// 不调用 ApplyLimits 设新项，保持默认 0
	seen := map[string]bool{}
	for i := 0; i < 60; i++ {
		a := p.Pick()
		if a == nil {
			t.Fatal("默认配置下不该选不到号")
		}
		seen[a.UID] = true
		p.Release(a.UID)
	}
	if len(seen) != 3 {
		t.Fatalf("默认配置下三个号都该被轮到，实际 %v", seen)
	}
	if len(p.activeRef) != 0 {
		t.Fatalf("全部释放后 activeRef 应为空，实际 %v", p.activeRef)
	}
}

// 删号不得提前释放活动名额（detachLocked 会清零 entry.inFlight，
// 但那次请求仍在跑）。
func TestActiveRefSurvivesAccountRemoval(t *testing.T) {
	p, _ := newClockPool("u1", "u2")
	p.ApplyLimits(Limits{MaxActiveAccounts: 1})

	if !p.Acquire("u1") {
		t.Fatal("u1 应能取号")
	}
	p.Remove("u1") // 删号：entry 被 detach

	if len(p.activeRef) == 0 {
		t.Fatal("删号提前释放了活动名额（旧请求仍在跑）")
	}
	// 因此 u2 仍进不来
	if p.Acquire("u2") {
		t.Fatal("名额未归还时 u2 不该进来")
	}
}
