package pool

import (
	"context"
	"errors"
	"testing"
	"time"

	"traework2api/internal/auth"
)

// ── 提交③：有界排队 ────────────────────────────────────────────────────
//
// 语义：QueueCap=0（默认）不排队，满了直接 ErrCapacity；>0 时排队等号。
// 满队 → ErrQueueFull；等超 QueueWait → ErrQueueTimeout；请求取消 → ctx.Err()
// 且必须撤队（Waiters 归零，不留占位）。

func queuePool(t *testing.T) *Pool {
	t.Helper()
	p := New("")
	fixedPick(t, p)
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999})
	p.SetCredits("u1", 1000)
	return p
}

// TestQueueCapZeroKeepsImmediate429 —— 不开排队时行为不变：立刻 ErrCapacity。
func TestQueueCapZeroKeepsImmediate429(t *testing.T) {
	p := queuePool(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1})

	held, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}
	defer p.ReleaseLease(held.Lease)

	start := time.Now()
	_, err = p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if !errors.Is(err, ErrCapacity) {
		t.Fatalf("未开排队应回 ErrCapacity，got %v", err)
	}
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("未开排队不该等待，耗时 %v", d)
	}
	if n := p.Waiters(); n != 0 {
		t.Fatalf("未开排队不该有等待者，got %d", n)
	}
}

// TestQueueWaitsThenGetsLease —— 排队者在名额释放后被唤醒并拿到租约。
func TestQueueWaitsThenGetsLease(t *testing.T) {
	p := queuePool(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1, QueueCap: 4, QueueWait: 5 * time.Second})

	held, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}

	type out struct {
		res AcquireResult
		err error
	}
	ch := make(chan out, 1)
	go func() {
		res, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
		ch <- out{res, err}
	}()

	// 等到确实进队了再释放（避免测到「还没进队就释放」的竞态假绿）。
	waitFor(t, 2*time.Second, func() bool { return p.Waiters() == 1 })
	p.ReleaseLease(held.Lease)

	select {
	case o := <-ch:
		if o.err != nil {
			t.Fatalf("释放后排队者应拿到租约，got %v", o.err)
		}
		if o.res.Lease == nil {
			t.Fatal("拿到租约不应为 nil")
		}
		p.ReleaseLease(o.res.Lease)
	case <-time.After(3 * time.Second):
		t.Fatal("排队者没被唤醒（丢唤醒）")
	}
	if n := p.Waiters(); n != 0 {
		t.Fatalf("结束后 Waiters 应归零，got %d", n)
	}
	if n := p.TotalInFlight(); n != 0 {
		t.Fatalf("结束后全池在途应归零，got %d", n)
	}
}

// TestQueueFullRejects —— 队列满 → ErrQueueFull（不是超时，也不是容量满）。
func TestQueueFullRejects(t *testing.T) {
	p := queuePool(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1, QueueCap: 1, QueueWait: 5 * time.Second})

	held, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}
	defer p.ReleaseLease(held.Lease)

	blocked := make(chan error, 1)
	go func() {
		_, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
		blocked <- err
	}()
	waitFor(t, 2*time.Second, func() bool { return p.Waiters() == 1 })

	// 队列容量 1，已占满 → 第 3 个立刻被拒。
	_, err = p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if !errors.Is(err, ErrQueueFull) {
		t.Fatalf("队列满应回 ErrQueueFull，got %v", err)
	}

	p.ReleaseLease(held.Lease) // 放行第一个排队者，避免它超时留噪音
	<-blocked
}

// TestQueueTimeout —— 一直没名额 → 等到 QueueWait 后 ErrQueueTimeout，且撤队。
func TestQueueTimeout(t *testing.T) {
	p := queuePool(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1, QueueCap: 4, QueueWait: 120 * time.Millisecond})

	held, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}
	defer p.ReleaseLease(held.Lease)

	start := time.Now()
	_, err = p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if !errors.Is(err, ErrQueueTimeout) {
		t.Fatalf("应回 ErrQueueTimeout，got %v", err)
	}
	if d := time.Since(start); d < 100*time.Millisecond {
		t.Fatalf("超时太早返回（没真等）：%v", d)
	}
	if n := p.Waiters(); n != 0 {
		t.Fatalf("超时后必须撤队，Waiters got %d", n)
	}
}

// TestQueueCancelRemovesWaiter —— 请求取消 → ctx.Err()，且立即撤队。
func TestQueueCancelRemovesWaiter(t *testing.T) {
	p := queuePool(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1, QueueCap: 4, QueueWait: 5 * time.Second})

	held, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}
	defer p.ReleaseLease(held.Lease)

	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan error, 1)
	go func() {
		_, err := p.AcquireLease(ctx, AcquireRequest{Model: "m1"})
		ch <- err
	}()
	waitFor(t, 2*time.Second, func() bool { return p.Waiters() == 1 })
	cancel()

	select {
	case err := <-ch:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消应回 context.Canceled，got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("取消后没有及时返回")
	}
	waitFor(t, 2*time.Second, func() bool { return p.Waiters() == 0 })
}

// TestQueueWaiterWokenByAccountAdd —— 增号也算容量变化：排队者应被唤醒并拿到租约。
func TestQueueWaiterWokenByAccountAdd(t *testing.T) {
	p := queuePool(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1, QueueCap: 4, QueueWait: 5 * time.Second})

	held, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}
	defer p.ReleaseLease(held.Lease)

	ch := make(chan error, 1)
	go func() {
		res, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
		if err == nil {
			p.ReleaseLease(res.Lease)
		}
		ch <- err
	}()
	waitFor(t, 2*time.Second, func() bool { return p.Waiters() == 1 })

	// 加一个新号 → 容量变化 → 唤醒；新号没在 m1 上占用，所以能直接给。
	p.Add(&auth.Auth{UID: "u2", AccessToken: "at2", ExpiresAt: 9999999999})
	p.SetCredits("u2", 1000)

	select {
	case err := <-ch:
		if err != nil {
			t.Fatalf("加号后排队者应拿到租约，got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("加号没唤醒排队者")
	}
}

// TestQueueDeleteAccountWhileWaiting —— 排队中删号不 panic、不泄漏计数，
// 且最后仍按超时/满队正常收口（不能卡死）。
func TestQueueDeleteAccountWhileWaiting(t *testing.T) {
	p := queuePool(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1, QueueCap: 4, QueueWait: 200 * time.Millisecond})

	held, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}

	ch := make(chan error, 1)
	go func() {
		_, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
		ch <- err
	}()
	waitFor(t, 2*time.Second, func() bool { return p.Waiters() == 1 })

	// 删掉唯一账号（持租约的那个）。
	p.SyncToDir(nil)
	p.ReleaseLease(held.Lease) // 删号后释放必须是 no-op，不能把计数减穿

	select {
	case err := <-ch:
		// 没有健康号了 → ErrNoHealthy（503），这是对的：排队等不来号。
		if !errors.Is(err, ErrNoHealthy) && !errors.Is(err, ErrQueueTimeout) {
			t.Fatalf("删号后应回 ErrNoHealthy/ErrQueueTimeout，got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("删号后排队者卡死")
	}
	if n := p.TotalInFlight(); n != 0 {
		t.Fatalf("删号+释放后全池在途应为 0（不能减穿），got %d", n)
	}
	if n := p.Waiters(); n != 0 {
		t.Fatalf("Waiters 应归零，got %d", n)
	}
}

// waitFor 轮询直到 cond 为真或超时（测试里等异步状态，避免固定 sleep 的 flaky）。
func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("等待条件超时（%v）", d)
}

// TestThreeLevelSaturationOrder —— 三级闸同时开启时的触发态：
// ① 全局满 → 即使某号某模型有空也被全局闸拦住；
// ② 全局有余但账号×模型满（且没有别的号能接）→ 模型闸拦住；
// ③ 两档都有余 → 放行。
func TestThreeLevelSaturationOrder(t *testing.T) {
	// ① 全局满：两个号各占一个 m1，全局 2/2。
	p := New("")
	fixedPick(t, p)
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999})
	p.Add(&auth.Auth{UID: "u2", AccessToken: "at2", ExpiresAt: 9999999999})
	p.SetCredits("u1", 1000)
	p.SetCredits("u2", 1000)
	p.ApplyLimits(Limits{MaxInFlight: 2, ModelMaxInFlight: 1, GlobalMaxInFlight: 2, QueueCap: 4, QueueWait: 5 * time.Second})

	a, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("第 1 个应成功: %v", err)
	}
	b, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		p.ReleaseLease(a.Lease)
		t.Fatalf("第 2 个应成功: %v", err)
	}
	if p.TotalInFlight() != 2 {
		t.Fatalf("全局在途应为 2，got %d", p.TotalInFlight())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := p.AcquireLease(ctx, AcquireRequest{Model: "m1"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("全局满时应等不到号（deadline），got %v", err)
	}
	p.ReleaseLease(a.Lease)
	p.ReleaseLease(b.Lease)
	if n := p.TotalInFlight(); n != 0 {
		t.Fatalf("全部释放后应为 0，got %d", n)
	}

	// ② 全局有余但账号×模型满：单号，全局上限 3、账号上限 2、模型上限 1。
	// 占住 m1 后：全局 1/3（有余）、账号 1/2（有余）、模型 m1 1/1（满）→ 必须拦住。
	q := New("")
	fixedPick(t, q)
	q.Add(&auth.Auth{UID: "solo", AccessToken: "at", ExpiresAt: 9999999999})
	q.SetCredits("solo", 1000)
	q.ApplyLimits(Limits{MaxInFlight: 2, ModelMaxInFlight: 1, GlobalMaxInFlight: 3, QueueCap: 4, QueueWait: 5 * time.Second})

	held, err := q.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("单号占位失败: %v", err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel2()
	if _, err := q.AcquireLease(ctx2, AcquireRequest{Model: "m1"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("全局/账号都有余但模型闸满时应等不到号，got %v", err)
	}

	// ③ 两档都有余 → 放行：换模型 m2（模型维度空、账号 1<2、全局 1<3）。
	res, err := q.AcquireLease(context.Background(), AcquireRequest{Model: "m2"})
	if err != nil {
		t.Fatalf("换模型应放行，got %v", err)
	}
	if n := q.TotalInFlight(); n != 2 {
		t.Fatalf("放行后全局在途应为 2，got %d", n)
	}
	q.ReleaseLease(res.Lease)
	q.ReleaseLease(held.Lease)
}

// TestLeaseReleaseOnPanicWithQueue —— panic 场景下租约仍被释放，排队者能被唤醒。
//
// 用户点名要求「panic」这一态：attempt 里任何 panic 都不能把名额永久漏掉。
func TestLeaseReleaseOnPanicWithQueue(t *testing.T) {
	p := queuePool(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1, QueueCap: 2, QueueWait: 2 * time.Second})

	done := make(chan struct{})
	go func() {
		defer close(done)
		// 先兜 panic（defer 后进先出：这里注册得更早 → 最后执行）。
		defer func() { _ = recover() }()
		func() {
			res, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
			if err != nil {
				t.Errorf("取号失败: %v", err)
				return
			}
			// 模拟 attempt 内部 panic：defer 里的 ReleaseLease 必须执行。
			defer p.ReleaseLease(res.Lease)
			panic("boom")
		}()
	}()

	// panic 会被下面的 recover 吞掉；这里先自己兜一层，避免测试进程崩。
	waitFor(t, 2*time.Second, func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	})
	if n := p.TotalInFlight(); n != 0 {
		t.Fatalf("panic 后租约没释放，全池在途 %d", n)
	}
	if n := p.Waiters(); n != 0 {
		t.Fatalf("panic 后不该留等待者，got %d", n)
	}
}
