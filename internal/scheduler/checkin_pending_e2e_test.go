package scheduler

import (
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
)

// ── pending 窗口：真实调度入口的端到端（2026-12-07）──────────────────────
//
// checkin_pending_window_test.go 钉的是 pendingUntil 的计算函数与热改；本文件补的是
// **真实调用边界**：到期前/到期后到底打了哪些上游接口、重启后还记不记得、窗口配置在
// CheckinUID 上落到哪个时刻。假上游按到达顺序记录请求类别，断言用「序列里没有 claim」
// 而不是「claim 计数为 0」——计数为 0 说不出这一轮到底走了哪条路。

// pendingTestClock 可控时钟（并发安全）。只注入 scheduler；pool 的冷却按它记录的
// 绝对时刻比较，所以需要真实时基的用例直接用 time.Now() 作基准。
type pendingTestClock struct {
	mu sync.Mutex
	t  time.Time
}

func newPendingTestClock(t time.Time) *pendingTestClock { return &pendingTestClock{t: t} }

func (c *pendingTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *pendingTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// newPendingE2E 构建「双冷却打开 + 单账号 u1 + 假上游 + 可控时钟」的调度器。
func newPendingE2E(t *testing.T, f *fakeUpstream, window time.Duration, base time.Time) (*Scheduler, *pool.Pool, *pendingTestClock) {
	t.Helper()
	srv := f.server()
	t.Cleanup(srv.Close)
	p := pool.New("")
	p.SetCheckinDualCooldown(true)
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	s := newTestScheduler(f, p, srv) // 账号间等待置 0
	s.SetCheckinPendingWindow(window)
	clock := newPendingTestClock(base)
	s.SetNowFunc(clock.Now)
	// 全局 claim 节流置 0 并还原：否则本文件跑完会把 1.5s 的节流留给后续用例。
	oldGap := checkinClaimGap
	checkinClaimGap = 0
	t.Cleanup(func() { checkinClaimGap = oldGap })
	return s, p, clock
}

// countKind 序列里某类请求出现次数。
func countKind(seq []string, kind string) int {
	n := 0
	for _, k := range seq {
		if k == kind {
			n++
		}
	}
	return n
}

// firstIndex 序列里某类请求第一次出现的位置；没有返回 -1。
func firstIndex(seq []string, kind string) int {
	for i, k := range seq {
		if k == kind {
			return i
		}
	}
	return -1
}

// assertNoClaim 断言这一轮实际发出的请求序列里没有 claim。
// 刻意不用 claimCalls 计数：并发/重试下总数会被别的路径污染，且 0 说不出走了哪条路。
func assertNoClaim(t *testing.T, seq []string) {
	t.Helper()
	for i, k := range seq {
		if k == "claim" {
			t.Fatalf("这一轮不该出现 claim，序列[%d]=%q（完整序列 %v）", i, k, seq)
		}
	}
}

// 不变量：pending 未到期时真实入口只查 status，绝不重复 claim。
// 9095 是设备维度信号，是否真签上只有 status 能定论；窗口期内重领会延长上游限流。
func TestPendingE2ENotExpiredOnlyStatus(t *testing.T) {
	base := time.Date(2026, 7, 27, 10, 30, 0, 0, time.Local)
	f := &fakeUpstream{claimResponse: `{"code":9095,"message":"今日已签到"}`, resourceRemain: 500}
	s, p, clock := newPendingE2E(t, f, 12*time.Hour, base)

	res, err := s.CheckinUID("u1")
	if err != nil {
		t.Fatalf("首轮签到：%v", err)
	}
	if res.Status != "pending" {
		t.Fatalf("复核未翻转应进 pending，实得 %q（%s）", res.Status, res.Reason)
	}
	if got := f.claimCalls.Load(); got != 1 {
		t.Fatalf("首轮 claim 应只打 1 次，实得 %d", got)
	}
	until := base.Add(12 * time.Hour)
	g, ok := p.CheckinGate("u1", clock.Now())
	if !ok {
		t.Fatal("gate 应存在")
	}
	if !g.Pending(clock.Now()) {
		t.Fatal("首轮后应处于 pending")
	}
	if !g.PendingUntil.Equal(until) {
		t.Fatalf("pending 到期时刻应等于 now+12h：got %v want %v", g.PendingUntil, until)
	}

	cursor := f.reqCount()
	clock.Advance(11 * time.Hour) // 仍在窗口内
	res2, err := s.CheckinUID("u1")
	if err != nil {
		t.Fatalf("窗口内第二轮：%v", err)
	}
	if res2.Status != "pending" {
		t.Fatalf("窗口内应仍报 pending，实得 %q", res2.Status)
	}
	seq := f.reqSeqSince(cursor)
	assertNoClaim(t, seq)
	if countKind(seq, "status") == 0 {
		t.Fatalf("窗口内必须查 status，实得序列 %v", seq)
	}
	if got := f.claimCalls.Load(); got != 1 {
		t.Errorf("窗口内不该重复 claim，claim 总数实得 %d", got)
	}
}

// 不变量：pending 到期后恢复 claim（9095 这类必须靠 status 定论，不能被 pending 永久封死）。
func TestPendingE2EExpiredResumesClaim(t *testing.T) {
	base := time.Date(2026, 7, 27, 10, 30, 0, 0, time.Local)
	f := &fakeUpstream{claimResponse: `{"code":9095,"message":"今日已签到"}`, resourceRemain: 500}
	s, p, clock := newPendingE2E(t, f, 12*time.Hour, base)

	if res, err := s.CheckinUID("u1"); err != nil || res.Status != "pending" {
		t.Fatalf("首轮应进 pending，实得 %q / %v", res.Status, err)
	}
	g, _ := p.CheckinGate("u1", clock.Now())
	if !g.Pending(clock.Now()) {
		t.Fatal("首轮后应处于 pending")
	}

	cursor := f.reqCount()
	clock.Advance(12*time.Hour + time.Second) // 刚过期
	if g2, _ := p.CheckinGate("u1", clock.Now()); g2.Pending(clock.Now()) {
		t.Fatal("到期后不该还 pending")
	}
	res, err := s.CheckinUID("u1")
	if err != nil {
		t.Fatalf("到期后签到：%v", err)
	}
	if got := f.claimCalls.Load(); got != 2 {
		t.Fatalf("到期后应恢复 claim（总数应变 2），实得 %d", got)
	}
	seq := f.reqSeqSince(cursor)
	si, ci := firstIndex(seq, "status"), firstIndex(seq, "claim")
	if ci < 0 {
		t.Fatalf("到期后应恢复 claim，实得序列 %v", seq)
	}
	if si < 0 || si > ci {
		t.Fatalf("必须先 status 定论再 claim，实得序列 %v", seq)
	}
	// 复核仍未翻转：再次进入 pending，但窗口从「本次 now」起算。
	if res.Status != "pending" {
		t.Fatalf("复核未翻转应再次 pending，实得 %q", res.Status)
	}
	wantUntil := clock.Now().Add(12 * time.Hour)
	g3, _ := p.CheckinGate("u1", clock.Now())
	if !g3.PendingUntil.Equal(wantUntil) {
		t.Errorf("新一轮 pending 窗口应从本次 now 起算：got %v want %v", g3.PendingUntil, wantUntil)
	}
}

// 不变量：重启后 pending 时间从 state sidecar 恢复，未到期仍不 claim。
// 这是「重启把待确认记忆弄丢 → 立刻重复 claim」的防线。
func TestPendingE2ESurvivesRestart(t *testing.T) {
	base := time.Date(2026, 7, 27, 10, 30, 0, 0, time.Local)
	clock := newPendingTestClock(base)
	stateFp := filepath.Join(t.TempDir(), "state.json")

	f := &fakeUpstream{claimResponse: `{"code":9095,"message":"今日已签到"}`, resourceRemain: 500}
	srv := f.server()
	t.Cleanup(srv.Close)
	p1 := pool.New(stateFp)
	p1.SetCheckinDualCooldown(true)
	p1.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	s1 := newTestScheduler(f, p1, srv)
	s1.SetCheckinPendingWindow(12 * time.Hour)
	s1.SetNowFunc(clock.Now)
	oldGap := checkinClaimGap
	checkinClaimGap = 0
	t.Cleanup(func() { checkinClaimGap = oldGap })

	if res, err := s1.CheckinUID("u1"); err != nil || res.Status != "pending" {
		t.Fatalf("首轮应进 pending，实得 %q / %v", res.Status, err)
	}
	g1, _ := p1.CheckinGate("u1", clock.Now())
	until := g1.PendingUntil
	if until.IsZero() {
		t.Fatal("首轮后应记录 pending 到期时刻")
	}

	// 模拟进程重启：同一 state 文件重新 New，账号重新 Add（面板/目录扫描那条路径）。
	p2 := pool.New(stateFp)
	p2.SetCheckinDualCooldown(true)
	p2.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	g2, ok := p2.CheckinGate("u1", clock.Now())
	if !ok {
		t.Fatal("重启后账号应存在")
	}
	if !g2.Pending(clock.Now()) {
		t.Fatal("pending 未从 sidecar 恢复：重启后不该丢失「待确认」记忆")
	}
	if !g2.PendingUntil.Equal(until) {
		t.Fatalf("恢复的 pending 到期时刻应逐字节一致：got %v want %v", g2.PendingUntil, until)
	}

	// 重启后的真实入口：仍未到期 → 只查 status，不 claim。
	f2 := &fakeUpstream{resourceRemain: 500}
	srv2 := f2.server()
	t.Cleanup(srv2.Close)
	s2 := newTestScheduler(f2, p2, srv2)
	s2.SetCheckinPendingWindow(12 * time.Hour)
	s2.SetNowFunc(clock.Now)

	res2, err := s2.CheckinUID("u1")
	if err != nil {
		t.Fatalf("重启后签到：%v", err)
	}
	if res2.Status != "pending" {
		t.Fatalf("重启后未到期应仍 pending，实得 %q（%s）", res2.Status, res2.Reason)
	}
	seq := f2.reqSeq()
	assertNoClaim(t, seq)
	if countKind(seq, "status") == 0 {
		t.Fatalf("重启后仍须查 status，实得序列 %v", seq)
	}
}

// 不变量：窗口配置在真实入口落到正确时刻。
//   - 空（0）= 旧行为：本地次日 00:00（回滚门槛，逐字节不变）；
//   - 12h = now+12h（跨天不被 0 点截断）；
//   - 负值（config 层非法值回落后的等价形态）= 次日 00:00。
func TestPendingWindowConfigAtEntry(t *testing.T) {
	base := time.Date(2026, 7, 27, 10, 30, 0, 0, time.Local)
	cases := []struct {
		name   string
		window time.Duration
		want   func(time.Time) time.Time
	}{
		{"缺省空=本地次日0点", 0, pool.NextLocalMidnight},
		{"12h=now+12h", 12 * time.Hour, func(n time.Time) time.Time { return n.Add(12 * time.Hour) }},
		{"负值回落=本地次日0点", -time.Hour, pool.NextLocalMidnight},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeUpstream{claimResponse: `{"code":9095,"message":"今日已签到"}`, resourceRemain: 500}
			s, p, clock := newPendingE2E(t, f, tc.window, base)
			res, err := s.CheckinUID("u1")
			if err != nil {
				t.Fatalf("签到：%v", err)
			}
			if res.Status != "pending" {
				t.Fatalf("应进 pending，实得 %q（%s）", res.Status, res.Reason)
			}
			g, _ := p.CheckinGate("u1", clock.Now())
			want := tc.want(base)
			if !g.PendingUntil.Equal(want) {
				t.Fatalf("窗口在真实入口落到 %v，期望 %v", g.PendingUntil, want)
			}
		})
	}
}

// 不变量：claim 闸与 status 闸互不覆盖。
// 9074 是 claim 维度限流 → 只冷 claim，status 仍可查；status 失败 → 只冷 status，
// 且不得改写已有的 claim 闸时刻（9074 的长冷却不能被 status 的短冷却顶掉）。
func TestPendingE2ECooldownDomainsIndependent(t *testing.T) {
	base := time.Now()
	f := &fakeUpstream{claimResponse: `{"code":9074,"message":"当前参与用户太多"}`, resourceRemain: 500}
	s, p, clock := newPendingE2E(t, f, 12*time.Hour, base)

	if _, err := s.CheckinUID("u1"); err == nil {
		t.Fatal("9074 应如实报失败")
	}
	g1, _ := p.CheckinGate("u1", clock.Now())
	if g1.ClaimAllowed(clock.Now()) {
		t.Error("9074 后 claim 应被闸住")
	}
	if !g1.StatusAllowed(clock.Now()) {
		t.Error("9074 只冷 claim，status 必须仍可查")
	}
	if !g1.StatusUntil.IsZero() {
		t.Error("claim 域失败不该写 status 闸")
	}
	claimUntil := g1.ClaimUntil

	// 下一轮让 status 失败：第 N 次 status 调用起回 500。
	f.statusFailAt.Store(f.checkinCalls.Load() + 1)
	if _, err := s.CheckinUID("u1"); err == nil {
		t.Fatal("status 失败应如实报错")
	}
	g2, _ := p.CheckinGate("u1", clock.Now())
	if g2.StatusAllowed(clock.Now()) {
		t.Error("status 失败应冷 status")
	}
	if !g2.ClaimUntil.Equal(claimUntil) {
		t.Errorf("status 冷却改写了 claim 闸：before %v after %v", claimUntil, g2.ClaimUntil)
	}
	if !g2.PendingUntil.IsZero() {
		t.Error("冷却失败不该伪造 pending")
	}
	if !p.CheckinRoundSkip("u1", clock.Now()) {
		t.Error("claim 与 status 都闸住时应跳过整轮")
	}
}

// 不变量：上层批量入口（RunCheckinNow）同样遵守 pending——整轮里没有 claim。
// 单号按钮走 CheckinUID，自动轮次走 RunCheckinNow；只测前者漏掉后者。
func TestPendingE2EBatchEntryOnlyStatus(t *testing.T) {
	base := time.Date(2026, 7, 27, 10, 30, 0, 0, time.Local)
	f := &fakeUpstream{claimResponse: `{"code":9095,"message":"今日已签到"}`, resourceRemain: 500}
	s, _, clock := newPendingE2E(t, f, 12*time.Hour, base)

	if res, err := s.CheckinUID("u1"); err != nil || res.Status != "pending" {
		t.Fatalf("首轮应进 pending，实得 %q / %v", res.Status, err)
	}
	cursor := f.reqCount()
	clock.Advance(time.Hour)

	results, errs := s.RunCheckinNow()
	if len(errs) != 0 {
		t.Fatalf("批量轮不该报失败：%v", errs)
	}
	if len(results) != 1 || results[0].Status != "pending" {
		t.Fatalf("批量轮应回报 pending，实得 %+v", results)
	}
	seq := f.reqSeqSince(cursor)
	assertNoClaim(t, seq)
	if countKind(seq, "status") == 0 {
		t.Fatalf("批量轮仍须查 status，实得序列 %v", seq)
	}
	if got := f.claimCalls.Load(); got != 1 {
		t.Errorf("批量轮不该重复 claim，claim 总数实得 %d", got)
	}
}

// kindSeq 只保留给定类别的请求，其余（ent_usage/grant/refresh…）滤掉。
func kindSeq(seq []string, kinds ...string) []string {
	out := make([]string, 0, len(seq))
	for _, k := range seq {
		for _, want := range kinds {
			if k == want {
				out = append(out, k)
				break
			}
		}
	}
	return out
}

// 不变量（复核 M6 指出的假绿缺口）：9095 只是**设备维度**信息，claim 之后必须
// 再查一次 status 定论——只有 status 说 checked_in 才算签上。这条如果被删（claim
// 之后直接 MarkCheckinPending），表面上也是 pending，肉眼看不出来，所以这里用
// **请求序列**钉死：必须是 status → claim → status，且第二次 status 的结论直接
// 决定 ok 还是 pending（两种结论各钉一遍，删掉复核段两条都会红）。
func TestPendingE2E9095VerifiesWithStatusAfterClaim(t *testing.T) {
	base := time.Date(2026, 7, 27, 10, 30, 0, 0, time.Local)

	cases := []struct {
		name        string
		verify      bool
		wantStatus  string
		wantPending bool
	}{
		// 复核仍报未签 → 只能进 pending（9095 不能当已签）。
		{"复核false进pending", false, "pending", true},
		// 复核说签上了 → 立刻收口 ok，不能被 pending 拖住。
		{"复核true直接ok", true, "ok", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var statusCalls atomic.Int32
			f := &fakeUpstream{
				claim9095:      true,
				resourceRemain: 500,
				checkinStatusFn: func(bool) bool {
					if statusCalls.Add(1) == 1 {
						return false // 签到前那次 status：本账号未签
					}
					return tc.verify // claim 之后的复核结论
				},
			}
			s, p, _ := newPendingE2E(t, f, 12*time.Hour, base)

			res, err := s.CheckinUID("u1")
			if err != nil {
				t.Fatalf("checkin: %v", err)
			}
			if res.Status != tc.wantStatus {
				t.Fatalf("复核结论应直接决定收口：want %q got %q（%s）",
					tc.wantStatus, res.Status, res.Reason)
			}

			seq := kindSeq(f.reqSeq(), "status", "claim")
			if len(seq) != 3 || seq[0] != "status" || seq[1] != "claim" || seq[2] != "status" {
				t.Fatalf("9095 必须先 status、再 claim、**再查一次 status** 定论，实得序列 %v", seq)
			}
			if got := f.claimCalls.Load(); got != 1 {
				t.Errorf("claim 只该发生 1 次，实得 %d", got)
			}

			g, _ := p.CheckinGate("u1", base)
			if tc.wantPending {
				if !g.Pending(base) {
					t.Error("复核 false 后应进 pending")
				}
				return
			}
			// 复核通过：pending 必须被清掉，否则下一轮还会被窗口挡住。
			if g.Pending(base) {
				t.Errorf("复核已通过却仍留 pending：until=%v", g.PendingUntil)
			}
		})
	}
}

// 不变量：claim 回 code 0 也必须复核（上游偶发只回执不落账）。
// 与 9095 用例成对：只有 9095 被复核、code 0 不复核，同样会造成「面板报已签、
// 上游其实没落账」的假成功。
func TestPendingE2EClaimOKStillReVerifies(t *testing.T) {
	base := time.Date(2026, 7, 27, 10, 30, 0, 0, time.Local)
	f := &fakeUpstream{
		resourceRemain: 500,
		// claim 回 code 0 也没真落账：两次 status 都说未签。
		checkinStatusFn: func(bool) bool { return false },
	}
	s, p, _ := newPendingE2E(t, f, 12*time.Hour, base)

	res, err := s.CheckinUID("u1")
	if err != nil {
		t.Fatalf("checkin: %v", err)
	}
	if res.Status != "pending" {
		t.Fatalf("claim code 0 但复核未翻转 → 必须 pending，实得 %q", res.Status)
	}
	seq := kindSeq(f.reqSeq(), "status", "claim")
	if len(seq) != 3 || seq[0] != "status" || seq[1] != "claim" || seq[2] != "status" {
		t.Fatalf("claim 之后必须再查一次 status，实得序列 %v", seq)
	}
	if g, _ := p.CheckinGate("u1", base); !g.Pending(base) {
		t.Error("复核未通过应进 pending")
	}
}
