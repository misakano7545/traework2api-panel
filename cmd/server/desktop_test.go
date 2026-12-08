package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
	"traework2api/internal/usage"
)

// 托盘菜单三行的口径契约：数值必须和面板同源，格式固定到可肉眼核对。
//
// 时钟由 desktopStatsAt 注入**固定值**：跑测试的那一秒恰好是跨零点也不会飘。
func TestDesktopStatsLines(t *testing.T) {
	p := pool.New("")
	rec := usage.New("")

	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)

	stats := desktopStatsAt(p, rec, now)
	if stats.CreditsLine != "积分：—" {
		t.Errorf("空池积分行=%q，想要 积分：—（没号也要有一行，否则菜单像缺功能）", stats.CreditsLine)
	}
	if stats.HealthLine != "健康 0/0 · 冷却 0 · 排队 0/0" {
		t.Errorf("空池健康行=%q", stats.HealthLine)
	}
	if !strings.HasPrefix(stats.TodayLine, "今日：0 次 / 0") {
		t.Errorf("空台账今日行=%q", stats.TodayLine)
	}

	// 两个国内账号 + 一个**真·美元号**。
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.Add(&auth.Auth{UID: "u3"})
	p.SetCreditsExpire("u1", 300, 1000, 0)
	p.SetCreditsExpire("u2", 200, 1000, 0)
	p.Cooldown("u2", pool.CoolPlan, time.Hour, "plan limit")

	// u3 先按美元口径写余额（SetBalance 会把 credits 清零）。
	p.SetBalance("u3", pool.Balance{Unit: "usd", UsedUSD: 0.5, LimitUSD: 5}, 0)
	// 再模拟「美元号上残留积分字段」的脏数据：只有 SetCreditsExpire 会在不动
	// unit 的情况下写 credits（签到/刷新余额路径）。这就是「排除美元号」分支
	// 可观测的唯一构造方式——若先 SetBalance(usd) 就得到 credits=0，删掉排除
	// 逻辑测试仍绿（正是 codex 指出的假绿）。
	p.SetCreditsExpire("u3", 999, 9999, 0)

	// 夹具自证：u3 确实同时满足 unit=usd 且 credits 非 0，否则本用例又退化成假绿。
	var u3 pool.Status
	for _, st := range p.List() {
		if st.UID == "u3" {
			u3 = st
		}
	}
	if u3.CreditUnit != "usd" || u3.Credits != 999 {
		t.Fatalf("夹具不成立：u3 unit=%q credits=%d，需要 usd + 非零 credits 才能测出排除逻辑",
			u3.CreditUnit, u3.Credits)
	}

	// 今天 00:30 的两次请求（一次成功一次失败），总量 12345 token。
	t0 := time.Date(now.Year(), now.Month(), now.Day(), 0, 30, 0, 0, now.Location())
	rec.Add(t0, "u1", "m", usage.Delta{TotalTokens: 12000, HasTotal: true}, true)
	rec.Add(t0, "u2", "m", usage.Delta{TotalTokens: 345, HasTotal: true}, false)

	got := desktopStatsAt(p, rec, now)
	if got.CreditsLine != "积分：500 / 2000" {
		t.Errorf("积分行=%q，想要 积分：500 / 2000（999/9999 是美元号的脏数据，必须排除）",
			got.CreditsLine)
	}
	if got.HealthLine != "健康 2/3 · 冷却 1 · 排队 0/0" {
		t.Errorf("健康行=%q，想要 健康 2/3 · 冷却 1 · 排队 0/0", got.HealthLine)
	}
	if got.TodayLine != "今日：2 次 / 12.3k token" {
		t.Errorf("今日行=%q，想要 今日：2 次 / 12.3k token", got.TodayLine)
	}

	// 禁用号不计入健康，但仍是分母的一部分（与面板 overview 同口径）。
	p.Add(&auth.Auth{UID: "u4"})
	if err := p.Disable("u4", "test disabled"); err != nil {
		t.Fatalf("禁用 u4 失败: %v", err)
	}
	got = desktopStatsAt(p, rec, now)
	if got.HealthLine != "健康 2/4 · 冷却 1 · 排队 0/0" {
		t.Errorf("禁用号后健康行=%q，想要 健康 2/4 · 冷却 1 · 排队 0/0（禁用号不算健康）",
			got.HealthLine)
	}
}

// 排队数取 pool.Waiters()：用一个真实卡在队列里的请求验证，而不是只断言格式。
func TestDesktopStatsQueueLine(t *testing.T) {
	p := pool.New("")
	p.Add(&auth.Auth{UID: "q1"})
	// 全局只放 1 个在途；队列容量 2。先占掉唯一名额，第二个请求就只能排队。
	p.ApplyLimits(pool.Limits{GlobalMaxInFlight: 1, QueueCap: 2})
	if !p.Acquire("q1") {
		t.Fatal("占住全局唯一在途名额失败")
	}
	defer p.Release("q1")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, err := p.AcquireLease(ctx, pool.AcquireRequest{})
		errCh <- err
	}()

	deadline := time.Now().Add(2 * time.Second)
	for p.Waiters() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := p.Waiters(); got != 1 {
		t.Fatalf("等待者=%d，想要 1（排队测试的前提没成立）", got)
	}

	got := desktopStatsAt(p, nil, time.Now())
	if got.HealthLine != "健康 1/1 · 冷却 0 · 排队 1/2" {
		t.Errorf("排队行=%q，想要 健康 1/1 · 冷却 0 · 排队 1/2", got.HealthLine)
	}

	// 收尾：取消等待者，确认确实撤队（不留下占位）。
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("等待者错误=%v，想要 context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("取消后等待者 2s 仍未返回")
	}
	for p.Waiters() != 0 && time.Now().Before(deadline.Add(2*time.Second)) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := p.Waiters(); got != 0 {
		t.Errorf("取消后等待者=%d，想要 0", got)
	}
}

// 今日口径的跨午夜边界：00:00:00 与 23:59:59 都必须落在**当天**，
// 昨日 23:59:59 必须排除。这就是「外部传同一个 now」要解决的场景。
func TestDesktopStatsTodayBoundary(t *testing.T) {
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1"})
	rec := usage.New("")

	loc := time.Local
	yesterdayLate := time.Date(2026, 12, 7, 23, 59, 59, 0, loc)
	midnight := time.Date(2026, 12, 8, 0, 0, 0, 0, loc)
	tonightLate := time.Date(2026, 12, 8, 23, 59, 59, 0, loc)

	rec.Add(yesterdayLate, "u1", "m", usage.Delta{TotalTokens: 100, HasTotal: true}, true)
	rec.Add(midnight, "u1", "m", usage.Delta{TotalTokens: 1, HasTotal: true}, true)

	// 00:00:00：窗口从今天 00:00 起算，昨日 23:59:59 不能混进来。
	got := desktopStatsAt(p, rec, midnight)
	if got.TodayLine != "今日：1 次 / 1 token" {
		t.Errorf("00:00:00 今日行=%q，想要 今日：1 次 / 1 token（昨日桶被误算）", got.TodayLine)
	}

	// 再加上今天 23:59:59 的请求：hours=24 必须覆盖到，同样不能回头吃昨日。
	rec.Add(tonightLate, "u1", "m", usage.Delta{TotalTokens: 2, HasTotal: true}, true)
	got = desktopStatsAt(p, rec, tonightLate)
	if got.TodayLine != "今日：2 次 / 3 token" {
		t.Errorf("23:59:59 今日行=%q，想要 今日：2 次 / 3 token", got.TodayLine)
	}
}

// 菜单回调只读快照：stats() 再慢也不能让菜单构建等它。
func TestTrayMenuDoesNotWaitForStats(t *testing.T) {
	slow := func() desktopStats {
		time.Sleep(600 * time.Millisecond)
		return desktopStats{
			CreditsLine: "积分：1",
			TodayLine:   "今日：1 次 / 1 token",
			HealthLine:  "健康 1/1 · 冷却 0 · 排队 0/0",
		}
	}
	snap := newDesktopStatsSnapshot(slow)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go snap.run(ctx, time.Hour) // 立即刷新一次（会卡在 slow 上）

	start := time.Now()
	items := trayMenuItems("dev", snap)
	elapsed := time.Since(start)
	if elapsed > 200*time.Millisecond {
		t.Fatalf("菜单构建耗时 %v（stats 需 600ms）——回调在同步算统计，消息循环会被冻住", elapsed)
	}
	if !hasMenuItem(items, trayStatsLoading) {
		t.Errorf("首轮快照未就绪时菜单没有「%s」占位", trayStatsLoading)
	}
	if !hasMenuItem(items, "打开面板") || !hasMenuItem(items, "退出") {
		t.Error("统计未就绪时菜单丢了 打开面板/退出")
	}

	// 后台算完后，再读就应该是真实数据（不重新等 600ms）。
	deadline := time.Now().Add(3 * time.Second)
	for {
		items = trayMenuItems("dev", snap)
		if hasMenuItem(items, "积分：1") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("3s 内快照仍未刷新出真实统计")
		}
		time.Sleep(10 * time.Millisecond)
	}
	start = time.Now()
	_ = trayMenuItems("dev", snap)
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Errorf("快照就绪后菜单构建仍耗时 %v", elapsed)
	}
}

// 统计函数 panic 必须被隔离：不炸进程、保留上一份好快照、菜单其余项照常。
func TestTrayStatsPanicIsIsolated(t *testing.T) {
	good := true
	snap := newDesktopStatsSnapshot(func() desktopStats {
		if !good {
			panic("boom in stats")
		}
		return desktopStats{
			CreditsLine: "积分：7",
			TodayLine:   "今日：0 次 / 0",
			HealthLine:  "健康 0/0 · 冷却 0 · 排队 0/0",
		}
	})

	snap.refresh()
	if st, ok := snap.load(); !ok || st.CreditsLine != "积分：7" {
		t.Fatalf("首次刷新失败: ok=%v st=%+v", ok, st)
	}

	good = false
	snap.refresh() // 不应把 panic 抛给调用方

	st, ok := snap.load()
	if !ok || st.CreditsLine != "积分：7" {
		t.Errorf("panic 后应保留上一份快照，实际 ok=%v st=%+v", ok, st)
	}

	items := trayMenuItems("dev", snap)
	for _, want := range []string{"积分：7", "打开面板", "退出"} {
		if !hasMenuItem(items, want) {
			t.Errorf("panic 后菜单缺 %q，items=%v", want, items)
		}
	}
}

func hasMenuItem(items []trayMenuItem, want string) bool {
	for _, it := range items {
		if it.Text == want {
			return true
		}
	}
	return false
}

func TestHumanCount(t *testing.T) {
	cases := map[int64]string{
		0: "0", 999: "999", 10000: "10k", 12345: "12.3k",
		1_000_000: "1m", 1_840_000_000: "1840m",
	}
	for in, want := range cases {
		if got := humanCount(in); got != want {
			t.Errorf("humanCount(%d)=%q want %q", in, got, want)
		}
	}
}

// waitDone 的两面：run 正常退出时**必须**立刻返回 true；refresh 卡死时
// **必须**在预算内返回 false（不能无限期等，否则进程退出被附加功能拖住）。
func TestSnapshotWaitDoneReturnsAfterCancel(t *testing.T) {
	s := newDesktopStatsSnapshot(func() desktopStats { return desktopStats{CreditsLine: "x"} })
	ctx, cancel := context.WithCancel(context.Background())
	go s.run(ctx, 10*time.Millisecond)
	time.Sleep(30 * time.Millisecond) // 让 run 至少跑一轮
	cancel()
	if !s.waitDone(2 * time.Second) {
		t.Fatal("取消后 waitDone 应为 true：run 已经在 ctx.Done 分支返回")
	}
}

func TestSnapshotWaitDoneTimesOutWhenStuck(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 1) // 握手：证明 refresh 真的进去了，不靠 Sleep 猜
	s := newDesktopStatsSnapshot(func() desktopStats {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release // 卡住，模拟 refresh 卡在 pool/usage 的锁上
		return desktopStats{}
	})
	// Fatal 会跳过后续语句，用 defer 保证 release 一定被关，否则 goroutine 泄漏到其它用例
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	go s.run(ctx, 10*time.Millisecond)

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("refresh 2s 内没有进入，测试前置条件不成立")
	}

	cancel() // 取消**不能**救出卡在锁上的 refresh
	start := time.Now()
	ok := s.waitDone(120 * time.Millisecond)
	elapsed := time.Since(start)
	if ok {
		t.Fatal("refresh 卡死时 waitDone 应返回 false，而不是假装已退出")
	}
	// 下界同样重要：立即返回 false 也能骗过「不大于 1s」的上界断言
	if elapsed < 100*time.Millisecond {
		t.Fatalf("waitDone 没等满预算就返回（%v），说明它没真在等", elapsed)
	}
	if elapsed > time.Second {
		t.Fatalf("waitDone 超时失控：等了 %v，应≈120ms", elapsed)
	}

	close(release)
	// 放行后必须能真正等到它退出——否则「超时返回 false」只证明放弃，不证明 goroutine 会结束
	if !s.waitDone(2 * time.Second) {
		t.Fatal("放行后 waitDone 仍为 false：刷新 goroutine 没有真正退出（泄漏）")
	}
}
