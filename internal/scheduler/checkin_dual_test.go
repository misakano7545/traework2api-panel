package scheduler

import (
	"strings"
	"sync"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
)

// ── 方案 D：claim/status 双冷却（开关打开）──────────────────────────

func newDualSched(t *testing.T, f *fakeUpstream) (*Scheduler, *pool.Pool) {
	t.Helper()
	srv := f.server()
	t.Cleanup(srv.Close)
	p := pool.New("")
	p.SetCheckinDualCooldown(true)
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	s := newTestScheduler(f, p, srv)
	checkinClaimGap = 0
	return s, p
}

// 9074 只冷 claim：下一轮仍查 status（发现「其实已签上」），但不重复 claim。
func TestDualCooldown9074OnlyBlocksClaim(t *testing.T) {
	f := &fakeUpstream{claimResponse: `{"code":9074,"message":"当前参与用户太多"}`, resourceRemain: 500}
	s, p := newDualSched(t, f)

	if _, err := s.CheckinUID("u1"); err == nil {
		t.Fatal("9074 应如实报失败")
	}
	if got := f.claimCalls.Load(); got != 1 {
		t.Fatalf("claim 调用 %d 次，期望 1", got)
	}
	g, _ := p.CheckinGate("u1", time.Now())
	if g.ClaimAllowed(time.Now()) {
		t.Error("9074 后 claim 应被闸住")
	}
	if !g.StatusAllowed(time.Now()) {
		t.Error("9074 后 status 必须仍可查")
	}
	// 自动轮次不该整轮跳过
	if p.CheckinRoundSkip("u1", time.Now()) {
		t.Error("claim 冷、status 可走时不该跳过整轮")
	}

	statusBefore := f.checkinCalls.Load()
	res, err := s.CheckinUID("u1")
	if err != nil {
		t.Fatalf("第二轮：%v", err)
	}
	if f.claimCalls.Load() != 1 {
		t.Errorf("claim 冷却期不该再 claim，实得 %d", f.claimCalls.Load())
	}
	if f.checkinCalls.Load() == statusBefore {
		t.Error("claim 冷却期应仍查一次 status")
	}
	if res.Status != "deferred" {
		t.Errorf("第二轮状态应为 deferred，实得 %q", res.Status)
	}
}

// 9095 不能当已签：status 未翻转 → pending；下一轮只查状态、不再 claim。
func TestDualCooldown9095UnverifiedGoesPending(t *testing.T) {
	f := &fakeUpstream{claimResponse: `{"code":9095,"message":"今日已签到"}`, resourceRemain: 500}
	s, p := newDualSched(t, f)

	res, err := s.CheckinUID("u1")
	if err != nil {
		t.Fatalf("checkin: %v", err)
	}
	if res.Status != "pending" {
		t.Fatalf("复核未翻转应为 pending，实得 %q（%s）", res.Status, res.Reason)
	}
	if got := f.claimCalls.Load(); got != 1 {
		t.Fatalf("claim 应只打 1 次，实得 %d", got)
	}
	g, _ := p.CheckinGate("u1", time.Now())
	if !g.Pending(time.Now()) {
		t.Fatal("应进入 pending")
	}

	statusBefore := f.checkinCalls.Load()
	res2, err := s.CheckinUID("u1")
	if err != nil {
		t.Fatalf("pending 轮：%v", err)
	}
	if res2.Status != "pending" {
		t.Errorf("pending 未翻转应仍报 pending，实得 %q", res2.Status)
	}
	if f.claimCalls.Load() != 1 {
		t.Errorf("pending 期间绝不重复 claim，实得 %d", f.claimCalls.Load())
	}
	if f.checkinCalls.Load() == statusBefore {
		t.Error("pending 期间必须查一次 status")
	}
}

// pending 期间 status 翻成已签 → 收口为 ok 并清闸。
func TestDualCooldownPendingFlipsToOK(t *testing.T) {
	f := &fakeUpstream{claimResponse: `{"code":9095,"message":"今日已签到"}`, resourceRemain: 500}
	s, p := newDualSched(t, f)
	if _, err := s.CheckinUID("u1"); err != nil {
		t.Fatalf("checkin: %v", err)
	}
	f.markClaimed("Cloud-IDE-JWT at") // 上游最终落账
	res, err := s.CheckinUID("u1")
	if err != nil {
		t.Fatalf("pending 轮：%v", err)
	}
	if res.Status != "ok" {
		t.Fatalf("状态翻转后应为 ok，实得 %q", res.Status)
	}
	g, _ := p.CheckinGate("u1", time.Now())
	if g.Pending(time.Now()) {
		t.Error("成功后应清 pending")
	}
	if f.claimCalls.Load() != 1 {
		t.Errorf("不该重复 claim，实得 %d", f.claimCalls.Load())
	}
}

// 复核 status 失败 → status 闸 + claim 短闸；下一轮直接 deferred，不再打 claim。
func TestDualCooldownVerifyFailureDefers(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 500}
	f.statusFailAt.Store(2) // 第 1 次 status 正常，第 2 次（复核）失败
	s, p := newDualSched(t, f)

	res, err := s.CheckinUID("u1")
	if err == nil || !strings.Contains(err.Error(), "复核") {
		t.Fatalf("复核失败应如实报错，实得 res=%+v err=%v", res, err)
	}
	g, _ := p.CheckinGate("u1", time.Now())
	if g.StatusAllowed(time.Now()) {
		t.Error("复核失败应冷 status")
	}
	if g.ClaimAllowed(time.Now()) {
		t.Error("复核没结论时 claim 也该暂缓")
	}

	res2, err := s.CheckinUID("u1")
	if err != nil {
		t.Fatalf("闸门轮不该报错：%v", err)
	}
	if res2.Status != "deferred" {
		t.Errorf("应为 deferred，实得 %q", res2.Status)
	}
	if f.claimCalls.Load() != 1 {
		t.Errorf("复核失败后不该立刻重 claim，实得 %d", f.claimCalls.Load())
	}
}

// 手动与补跑并发：同账号只放一路进 claim，另一路要么 already 要么 deferred。
func TestDualCooldownConcurrentManualAndBackfill(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 500}
	s, _ := newDualSched(t, f)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = s.CheckinUID("u1")
		}()
	}
	wg.Wait()
	if got := f.claimCalls.Load(); got != 1 {
		t.Fatalf("并发 4 路同账号 claim 只应发生 1 次，实得 %d", got)
	}
	if got := f.grantCalls.Load(); got != 1 {
		t.Errorf("权益领取也只应 1 次，实得 %d", got)
	}
}

// 全局 claim 节流：不同账号也不背靠背打 claim（间隔变量可调，这里只验非零时串行）。
func TestDualCooldownClaimThrottleSerializes(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 500}
	s, p := newDualSched(t, f)
	p.Add(&auth.Auth{UID: "u2", AccessToken: "at2", RefreshToken: "rt2", ExpiresAt: 9999999999})
	checkinClaimGap = 80 * time.Millisecond
	t.Cleanup(func() { checkinClaimGap = 0 })

	start := time.Now()
	if _, err := s.CheckinUID("u1"); err != nil {
		t.Fatalf("u1: %v", err)
	}
	if _, err := s.CheckinUID("u2"); err != nil {
		t.Fatalf("u2: %v", err)
	}
	if el := time.Since(start); el < checkinClaimGap {
		t.Errorf("两次 claim 应至少间隔 %v，实测 %v", checkinClaimGap, el)
	}
	if f.claimCalls.Load() != 2 {
		t.Errorf("两个账号都该 claim 一次，实得 %d", f.claimCalls.Load())
	}
}

// 关开关：新闸字段不生效，9074 仍走旧的整轮冷却（第二轮被 byUrgency 口径跳过）。
func TestDualCooldownSwitchOffRestoresLegacy(t *testing.T) {
	f := &fakeUpstream{claimResponse: `{"code":9074,"message":"当前参与用户太多"}`, resourceRemain: 500}
	s, p := newDualSched(t, f)
	p.SetCheckinDualCooldown(false)

	if _, err := s.CheckinUID("u1"); err == nil {
		t.Fatal("9074 应报失败")
	}
	if !p.CheckinCooling("u1") {
		t.Fatal("关闭态应写旧的签到域冷却")
	}
	if !p.CheckinRoundSkip("u1", time.Now()) {
		t.Error("关闭态第二轮应整轮跳过（旧行为）")
	}
	// 打开开关后，旧 coolUntil 仍挡 claim（旧硬冷却不被新开关绕过），
	// 但 status 可查——这一轮进 CheckinUID 只会查状态，不会 claim。
	p.SetCheckinDualCooldown(true)
	g, _ := p.CheckinGate("u1", time.Now())
	if g.ClaimAllowed(time.Now()) {
		t.Error("旧 coolUntil 在新开关下仍应挡住 claim")
	}
	if !g.StatusAllowed(time.Now()) {
		t.Error("旧 coolUntil 不该挡 status")
	}
}
