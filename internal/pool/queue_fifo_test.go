package pool

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"
)

// ── 严格 FIFO 排队 ────────────────────────────────────────────────────
//
// 旧实现只有一个 waiters 计数：名额一释放就 close 广播，所有等待者同时醒来抢锁，
// 谁先被调度谁拿到名额（后到的可能插到队首前面）。这里改为单调序号队列 +
// 队首门控：只有序号最小的人能抢号。
//
// 每组测试都成对覆盖两面：
//   - 该拦的拦住：后到的等待者拿不到名额（不插队）、撤队不误唤醒别人。
//   - 不该拦的放行：队首撤队/超时后下一个立刻补位、释放名额后能正常领到。

// fifoWaiter 一个排队协程：拿到租约后把自己的序号发到 got，等 rel 放行才释放。
type fifoWaiter struct {
	got chan int
	rel chan struct{}
}

// startFifoWaiters 依次启动 n 个等待者，并确认它们按顺序进了队列。
// 只有「已进队」被确认后序号顺序才可信，否则测试本身就会 flaky。
func startFifoWaiters(t *testing.T, p *Pool, n int) *fifoWaiter {
	t.Helper()
	w := &fifoWaiter{got: make(chan int, n), rel: make(chan struct{}, n)}
	for i := 0; i < n; i++ {
		idx := i
		go func() {
			res, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
			if err != nil {
				w.got <- -1
				return
			}
			w.got <- idx
			<-w.rel
			p.ReleaseLease(res.Lease)
		}()
		waitFor(t, 3*time.Second, func() bool { return p.Waiters() == idx+1 })
	}
	return w
}

// nextGot 取下一个拿到名额的序号（超时判失败）。
func (w *fifoWaiter) nextGot(t *testing.T, want int) {
	t.Helper()
	select {
	case got := <-w.got:
		if got != want {
			t.Fatalf("第 %d 个拿到名额的是等待者 %d，FIFO 顺序被破坏", want, got)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("等待者 %d 没拿到名额（丢唤醒）", want)
	}
}

// TestQueueFIFOOrder —— 三个等待者按入队顺序逐个领到名额。
func TestQueueFIFOOrder(t *testing.T) {
	p := queuePool(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1, QueueCap: 8, QueueWait: 10 * time.Second})

	held, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}
	w := startFifoWaiters(t, p, 3)

	// 释放占位 → 只有队首（0）能拿到，它拿着不放，后面的继续等。
	p.ReleaseLease(held.Lease)
	w.nextGot(t, 0)
	if n := p.TotalInFlight(); n != 1 {
		t.Fatalf("同一时刻只应有 1 个在途，got %d", n)
	}
	if n := p.Waiters(); n != 2 {
		t.Fatalf("队首拿到后其余 2 人应仍在队列里，got %d", n)
	}
	for i := 1; i < 3; i++ {
		w.rel <- struct{}{} // 放行当前持有者 → 下一个补位
		w.nextGot(t, i)
	}
	w.rel <- struct{}{}
	waitFor(t, 3*time.Second, func() bool { return p.TotalInFlight() == 0 && p.Waiters() == 0 })
}

// TestQueueLateWaiterCannotJump —— 两面：后到者拿不到已释放的名额（拦住插队），
// 队首释放后它才被放行。
func TestQueueLateWaiterCannotJump(t *testing.T) {
	p := queuePool(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1, QueueCap: 4, QueueWait: 10 * time.Second})

	held, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}
	w := startFifoWaiters(t, p, 2)

	p.ReleaseLease(held.Lease)
	w.nextGot(t, 0) // 拦住面：1 号没抢到

	// 给后到者足够时间「尝试插队」：它必须仍在队列里，且没拿到名额。
	time.Sleep(80 * time.Millisecond)
	select {
	case got := <-w.got:
		t.Fatalf("等待者 %d 插到了队首前面（严格 FIFO 失效）", got)
	default:
	}
	if n := p.Waiters(); n != 1 {
		t.Fatalf("后到者应仍在队列里，got %d", n)
	}
	if n := p.TotalInFlight(); n != 1 {
		t.Fatalf("在途应为 1（只有队首），got %d", n)
	}

	// 放行面：队首走人后，后到者立刻补位。
	w.rel <- struct{}{}
	w.nextGot(t, 1)
	w.rel <- struct{}{}
	waitFor(t, 3*time.Second, func() bool { return p.TotalInFlight() == 0 && p.Waiters() == 0 })
}

// TestQueueCancelMiddleLeavesNoHole —— 取消队列中间的人：不留洞、不误唤醒别人，
// 后面的等待者仍按原顺序补位。
func TestQueueCancelMiddleLeavesNoHole(t *testing.T) {
	p := queuePool(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1, QueueCap: 8, QueueWait: 10 * time.Second})

	held, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}
	// 0 号正常等待；1 号可取消；2 号正常等待。
	got := make(chan int, 3)
	rel := make(chan struct{}, 3)
	cancelErr := make(chan error, 1)
	run := func(idx int, ctx context.Context) {
		res, err := p.AcquireLease(ctx, AcquireRequest{Model: "m1"})
		if err != nil {
			if idx == 1 {
				cancelErr <- err
			}
			return
		}
		got <- idx
		<-rel
		p.ReleaseLease(res.Lease)
	}

	go run(0, context.Background())
	waitFor(t, 3*time.Second, func() bool { return p.Waiters() == 1 })

	ctx, cancel := context.WithCancel(context.Background())
	go run(1, ctx)
	waitFor(t, 3*time.Second, func() bool { return p.Waiters() == 2 })

	go run(2, context.Background())
	waitFor(t, 3*time.Second, func() bool { return p.Waiters() == 3 })

	cancel()
	// 取消的人必须真的撤队（不留占位），且不影响别人的队列位置。
	waitFor(t, 3*time.Second, func() bool { return p.Waiters() == 2 })
	select {
	case err := <-cancelErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消应回 context.Canceled，got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("取消的等待者没及时返回")
	}
	select {
	case g := <-got:
		t.Fatalf("被取消的等待者不该拿到名额（got %d）", g)
	case <-time.After(50 * time.Millisecond):
	}

	p.ReleaseLease(held.Lease)
	// 队首 0 先拿；它走人后 2 号补位（中间没有洞）。
	select {
	case g := <-got:
		if g != 0 {
			t.Fatalf("队首应是 0，got %d", g)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("队首没拿到名额")
	}
	rel <- struct{}{}
	select {
	case g := <-got:
		if g != 2 {
			t.Fatalf("取消 1 号后应由 2 号补位，got %d", g)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("2 号没补位（取消留了洞）")
	}
	rel <- struct{}{}
	waitFor(t, 3*time.Second, func() bool { return p.TotalInFlight() == 0 && p.Waiters() == 0 })
}

// TestQueueHeadTimeoutLetsNextTakeOver —— 队首因 ctx 超时撤队后，下一个立刻补位。
func TestQueueHeadTimeoutLetsNextTakeOver(t *testing.T) {
	p := queuePool(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1, QueueCap: 8, QueueWait: 10 * time.Second})

	held, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}

	// 队首用短 deadline，模拟「队头超时」。
	headCtx, headCancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer headCancel()
	headErr := make(chan error, 1)
	go func() {
		_, err := p.AcquireLease(headCtx, AcquireRequest{Model: "m1"})
		headErr <- err
	}()
	waitFor(t, 3*time.Second, func() bool { return p.Waiters() == 1 })

	next := make(chan *Lease, 1)
	go func() {
		res, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
		if err != nil {
			next <- nil
			return
		}
		next <- res.Lease
	}()
	waitFor(t, 3*time.Second, func() bool { return p.Waiters() == 2 })

	select {
	case err := <-headErr:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("队首应因 deadline 撤队，got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("队首没按时超时")
	}
	// 队首撤队后队列只剩 1 人，且它已升为队首。
	waitFor(t, 3*time.Second, func() bool { return p.Waiters() == 1 })

	p.ReleaseLease(held.Lease)
	var l *Lease
	select {
	case l = <-next:
		if l == nil {
			t.Fatal("队首撤队后下一个应补位拿到名额")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("队首撤队后没人补位（名额悬空）")
	}
	p.ReleaseLease(l)
	waitFor(t, 3*time.Second, func() bool { return p.TotalInFlight() == 0 && p.Waiters() == 0 })
}

// TestQueueConcurrentNoDoubleGrant —— 并发下不重复发放名额：
// 每释放一个名额，恰好一个人拿到；在途数永远不超过容量。
func TestQueueConcurrentNoDoubleGrant(t *testing.T) {
	p := queuePool(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1, QueueCap: 8, QueueWait: 10 * time.Second})

	held, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}
	const n = 4
	acq := make(chan *Lease, n)
	for i := 0; i < n; i++ {
		go func() {
			res, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
			if err != nil {
				acq <- nil
				return
			}
			acq <- res.Lease
		}()
		waitFor(t, 3*time.Second, func() bool { return p.Waiters() == i+1 })
	}

	cur := held.Lease
	for i := 0; i < n; i++ {
		p.ReleaseLease(cur)
		select {
		case l := <-acq:
			if l == nil {
				t.Fatalf("第 %d 轮排队者取号失败", i)
			}
			if got := p.TotalInFlight(); got != 1 {
				t.Fatalf("第 %d 轮同一时刻应只有 1 个在途，got %d（重复发放）", i, got)
			}
			cur = l
		case <-time.After(3 * time.Second):
			t.Fatalf("第 %d 轮没人拿到名额（名额丢失）", i)
		}
	}
	// 全部放完：既不该多出名额，也不该有残留。
	p.ReleaseLease(cur)
	waitFor(t, 3*time.Second, func() bool { return p.TotalInFlight() == 0 })
	select {
	case l := <-acq:
		if l != nil {
			p.ReleaseLease(l)
		}
		t.Fatal("名额释放完了还有人拿到租约（重复发放）")
	case <-time.After(50 * time.Millisecond):
	}
	if n := p.Waiters(); n != 0 {
		t.Fatalf("结束后队列应清空，got %d", n)
	}
}

// TestQueueReleaseInstantArrivalCannotJump —— 名额释放的瞬间到达的新请求不得插队。
//
// 旧实现的插队窗口：第一轮快路径不看 waitQ，ReleaseLease 广播后队首还没被调度，
// 新请求在同一时刻直接 tryAcquire 就能把名额拿走（GOMAXPROCS(1) 下几乎必现）。
// 修复后新请求必须排到队尾，队首先拿到名额；新请求在自己的 deadline 上退出。
func TestQueueReleaseInstantArrivalCannotJump(t *testing.T) {
	old := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(old)

	p := queuePool(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1, QueueCap: 8, QueueWait: 10 * time.Second})

	held, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}
	headGot := make(chan *Lease, 1)
	go func() {
		res, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
		if err != nil {
			headGot <- nil
			return
		}
		headGot <- res.Lease
	}()
	waitFor(t, 3*time.Second, func() bool { return p.Waiters() == 1 })

	// 释放后不在任何地方让出 CPU，立刻发起新请求（正是复核给出的复现路径）：
	// 旧实现会在这里直接成功；修复后它只能排队，直到自己的 ctx deadline。
	p.ReleaseLease(held.Lease)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	late, err := p.AcquireLease(ctx, AcquireRequest{Model: "m1"})
	if err == nil {
		p.ReleaseLease(late.Lease)
		t.Fatalf("释放瞬间到达的新请求越过了队首（插队成功）")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("新请求应排队到 ctx 超时，got %v", err)
	}

	// 队首必须拿到并持有名额（没有被插队抢走）。
	select {
	case l := <-headGot:
		if l == nil {
			t.Fatal("队首没拿到名额")
		}
		if n := p.TotalInFlight(); n != 1 {
			t.Fatalf("队首拿到后应有且仅有 1 个在途，got %d", n)
		}
		p.ReleaseLease(l)
	case <-time.After(3 * time.Second):
		t.Fatal("队首没拿到名额（被插队饿死）")
	}
	waitFor(t, 3*time.Second, func() bool { return p.TotalInFlight() == 0 && p.Waiters() == 0 })
}

// TestQueueHeadQueueWaitTimeoutLetsNextTakeOver —— 队首按 QueueWait 超时撤队后，
// 下一个等待者立刻补位并能在名额释放时拿到号（不是只有 ctx 取消才腾位）。
func TestQueueHeadQueueWaitTimeoutLetsNextTakeOver(t *testing.T) {
	p := queuePool(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1, QueueCap: 8, QueueWait: 150 * time.Millisecond})

	held, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}
	headErr := make(chan error, 1)
	go func() {
		_, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
		headErr <- err
	}()
	waitFor(t, 3*time.Second, func() bool { return p.Waiters() == 1 })

	// 第二个等待者入队时读到更长的 QueueWait（只在入队时取一次）。
	p.ApplyLimits(Limits{ModelMaxInFlight: 1, QueueCap: 8, QueueWait: 5 * time.Second})
	next := make(chan *Lease, 1)
	go func() {
		res, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
		if err != nil {
			next <- nil
			return
		}
		next <- res.Lease
	}()
	waitFor(t, 3*time.Second, func() bool { return p.Waiters() == 2 })

	select {
	case err := <-headErr:
		if !errors.Is(err, ErrQueueTimeout) {
			t.Fatalf("队首应以 ErrQueueTimeout 退出，got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("队首没有按 QueueWait 超时")
	}
	waitFor(t, 3*time.Second, func() bool { return p.Waiters() == 1 })

	// 队首腾出的位置由下一个人补上：名额一释放就必须能拿到。
	p.ReleaseLease(held.Lease)
	select {
	case l := <-next:
		if l == nil {
			t.Fatal("队首超时后下一个没补位")
		}
		p.ReleaseLease(l)
	case <-time.After(3 * time.Second):
		t.Fatal("队首超时后下一个没补位（饥饿）")
	}
	waitFor(t, 3*time.Second, func() bool { return p.TotalInFlight() == 0 && p.Waiters() == 0 })
}

// ── 按模型分道（pool.queue_per_model）──────────────────────────────────
//
// 缺陷现场（codex 审查，已核实）：waitQ 是**全局单队列**，且队首必须
// tryAcquireLocked 成功才能出队；而 model_max_in_flight 是**账号×模型**闸。
// 于是「模型 A 满额」的队首会一直重试失败、继续占着队首，模型 B 明明有空闲
// 名额也只能排在它后面一起等——head-of-line blocking；生产表现为一个模型
// 排队时其它模型也闲置等到 429。
//
// 下面的不变量就是修复目标：**队首门控只在同一模型的车道内生效**。

type leaseResult struct {
	lease *Lease
	err   error
}

// TestQueuePerModelHeadDoesNotBlockOtherModel —— 不变量：模型 A 的队首因
// 「账号×模型闸」满额而等待时，模型 B（同一个号上该模型名额空闲）的请求必须
// 立刻拿到租约；A 自己继续等，且 A 的名额腾出后必须被唤醒拿到（不丢唤醒）。
func TestQueuePerModelHeadDoesNotBlockOtherModel(t *testing.T) {
	p := queuePool(t)
	p.SetQueuePerModel(true)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1, QueueCap: 8, QueueWait: 10 * time.Second})

	// u1 上 m1 的名额占满：m1 的队首会一直因账号×模型闸失败。
	held := mustAcquireSticky(t, p, "u1", "m1")

	aCh := make(chan leaseResult, 1)
	go func() {
		res, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
		aCh <- leaseResult{res.Lease, err}
	}()
	waitFor(t, 2*time.Second, func() bool { return p.Waiters() == 1 })

	// B 要 m2：u1 的 m2 名额是空的。修复前它排在 m1 队首后面，等到 ctx 超时。
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	res, err := p.AcquireLease(ctx, AcquireRequest{Model: "m2"})
	if err != nil {
		t.Fatalf("m2 有空闲名额却被 m1 的队首堵住（head-of-line blocking）: %v", err)
	}
	if res.Auth.UID != "u1" {
		t.Fatalf("应拿到 u1，实得 %s", res.Auth.UID)
	}
	if n := p.TotalInFlight(); n != 2 {
		t.Fatalf("m1 占位 + m2 租约应各有 1 个在途，got %d", n)
	}
	// B 的成功不等于把 A 放行：A 的模型确实满，必须还在等。
	if n := p.Waiters(); n != 1 {
		t.Fatalf("m1 的队首应继续排队（Waiters=1），got %d", n)
	}
	select {
	case r := <-aCh:
		t.Fatalf("m1 的队首被提前放行: %+v", r)
	default:
	}
	p.ReleaseLease(res.Lease)

	// 释放 m1 名额：队首必须被唤醒并拿到（等待期间没丢唤醒）。
	p.ReleaseLease(held)
	select {
	case r := <-aCh:
		if r.err != nil {
			t.Fatalf("m1 名额腾出后队首应拿到租约，got %v", r.err)
		}
		p.ReleaseLease(r.lease)
	case <-time.After(3 * time.Second):
		t.Fatal("m1 名额腾出后队首没被唤醒（丢唤醒）")
	}
	waitFor(t, 3*time.Second, func() bool { return p.Waiters() == 0 && p.TotalInFlight() == 0 })
}
