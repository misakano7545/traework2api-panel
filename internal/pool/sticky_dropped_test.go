package pool

import (
	"context"
	"errors"
	"testing"
	"time"

	"traework2api/internal/auth"
)

// ── StickyDropped 在早退路径上的语义 ────────────────────────────────────
//
// AcquireLease 有四条**没走到 tryAcquireLocked** 的早退路径：队满、QueueWait
// 超时、ctx 取消、排队被热关（QueueCap<=0）。它们都必须如实带回 StickyDropped：
// internal/server/handler.go 在 err != nil 时靠它解绑会话，丢了粘性会话就会一直
// 粘在不可用号上反复失败（只有 queue_cap>0 才走到这些路径）。
//
// 每条路径都测两面：
//   - 该丢的丢：请求带着粘性，而该号此刻不可用（全池满/被占）→ StickyDropped=true；
//   - 不该丢的别丢：没带粘性（或本轮已试过该号）→ 不能凭空置 true。
//
// 说明：粘住的号「完全可用」时 AcquireLease 会直接成功，不会走到这些错误路径；
// 所以错误路径上的 false 面只能由「无粘性 / Tried 排除」构造——这正是要防的误报。

// stickyPool 两个号；GlobalMaxInFlight=1 保证任意时刻只有一个在途名额。
func stickyPool(t *testing.T, queueCap int, wait time.Duration) *Pool {
	t.Helper()
	p := New("")
	fixedPick(t, p)
	for _, uid := range []string{"u1", "u2"} {
		p.Add(&auth.Auth{UID: uid, AccessToken: "at-" + uid, ExpiresAt: 9999999999})
		p.SetCredits(uid, 1000)
	}
	p.ApplyLimits(Limits{GlobalMaxInFlight: 1, QueueCap: queueCap, QueueWait: wait})
	return p
}

// holdOnlySlot 占住全池唯一名额，返回被占住的 uid。
func holdOnlySlot(t *testing.T, p *Pool) (*Lease, string) {
	t.Helper()
	res, err := p.AcquireLease(context.Background(), AcquireRequest{Sticky: "u1"})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}
	if res.Auth.UID != "u1" {
		t.Fatalf("应占住 u1，实得 %s", res.Auth.UID)
	}
	return res.Lease, res.Auth.UID
}

// queuedBlocker 起一个排队协程并确认它真的进了队列（避免测试自身 flaky）。
func queuedBlocker(t *testing.T, p *Pool, wantWaiters int) func() {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		res, err := p.AcquireLease(context.Background(), AcquireRequest{})
		if err == nil {
			p.ReleaseLease(res.Lease)
		}
	}()
	waitFor(t, 3*time.Second, func() bool { return p.Waiters() == wantWaiters })
	return func() {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("排队协程没退出（队列残留）")
		}
	}
}

// TestStickyDroppedOnQueueFull —— 队满。
func TestStickyDroppedOnQueueFull(t *testing.T) {
	p := stickyPool(t, 1, 10*time.Second)
	held, uid := holdOnlySlot(t, p)
	defer p.ReleaseLease(held)

	stop := queuedBlocker(t, p, 1)
	defer stop()

	// 该丢的丢：粘住的号被全池名额占着，不可用。
	res, err := p.AcquireLease(context.Background(), AcquireRequest{Sticky: uid})
	if !errors.Is(err, ErrQueueFull) {
		t.Fatalf("队满应回 ErrQueueFull，got %v", err)
	}
	if !res.StickyDropped {
		t.Fatal("队满时粘住的号不可用，StickyDropped 必须为 true（否则会话不解绑）")
	}

	// 不该丢的别丢：没带粘性，不能凭空置 true。
	res, err = p.AcquireLease(context.Background(), AcquireRequest{})
	if !errors.Is(err, ErrQueueFull) {
		t.Fatalf("队满应回 ErrQueueFull，got %v", err)
	}
	if res.StickyDropped {
		t.Fatal("没带粘性时不该置 StickyDropped")
	}
	// 队列里还有一个 10s QueueWait 的阻塞者：先放名额让它拿到号退出，
	// 再让 defer stop() 收敛（defer 在函数返回时执行，此时名额已释放）。
	p.ReleaseLease(held)
}

// TestStickyDroppedOnQueueWaitTimeout —— QueueWait 超时且从未成为队首。
func TestStickyDroppedOnQueueWaitTimeout(t *testing.T) {
	p := stickyPool(t, 8, 150*time.Millisecond)
	held, uid := holdOnlySlot(t, p)
	defer p.ReleaseLease(held)

	// 该丢的丢：先排一个占位者，探针排在它后面，等不到名额。
	stop := queuedBlocker(t, p, 1)
	defer stop()
	res, err := p.AcquireLease(context.Background(), AcquireRequest{Sticky: uid})
	if !errors.Is(err, ErrQueueTimeout) {
		t.Fatalf("应回 ErrQueueTimeout，got %v", err)
	}
	if !res.StickyDropped {
		t.Fatal("排队超时且粘住的号不可用，StickyDropped 必须为 true")
	}

	// 不该丢的别丢：同样是超时，但请求没带粘性。
	stop2 := queuedBlocker(t, p, 1)
	defer stop2()
	res, err = p.AcquireLease(context.Background(), AcquireRequest{})
	if !errors.Is(err, ErrQueueTimeout) {
		t.Fatalf("应回 ErrQueueTimeout，got %v", err)
	}
	if res.StickyDropped {
		t.Fatal("没带粘性时，排队超时也不该置 StickyDropped")
	}
}

// TestStickyDroppedOnCtxCancelWhileQueued —— ctx 取消且从未成为队首。
func TestStickyDroppedOnCtxCancelWhileQueued(t *testing.T) {
	p := stickyPool(t, 8, 10*time.Second)
	held, uid := holdOnlySlot(t, p)
	defer p.ReleaseLease(held)

	// 该丢的丢。
	stop := queuedBlocker(t, p, 1)
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	res, err := p.AcquireLease(ctx, AcquireRequest{Sticky: uid})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("应回 ctx 错误，got %v", err)
	}
	if !res.StickyDropped {
		t.Fatal("ctx 取消且粘住的号不可用，StickyDropped 必须为 true")
	}

	// 不该丢的别丢：带 Sticky 但本轮已试过该号（Tried），不算丢弃。
	stop2 := queuedBlocker(t, p, 1)
	defer stop2()
	ctx2, cancel2 := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel2()
	res, err = p.AcquireLease(ctx2, AcquireRequest{Sticky: uid, Tried: map[string]bool{uid: true}})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("应回 ctx 错误，got %v", err)
	}
	if res.StickyDropped {
		t.Fatal("本轮已试过粘住的号时，不该再置 StickyDropped")
	}
	// 两个阻塞者还排在 10s 的 QueueWait 上：提前释放占位，让它们拿到号自行退出。
	p.ReleaseLease(held)
}

// TestStickyDroppedOnQueueCapTurnedOff —— 排队期间被热关（队列非空分支）。
func TestStickyDroppedOnQueueCapTurnedOff(t *testing.T) {
	p := stickyPool(t, 8, 10*time.Second)
	held, uid := holdOnlySlot(t, p)
	defer p.ReleaseLease(held)

	type probe struct {
		res AcquireResult
		err error
	}
	run := func(req AcquireRequest) <-chan probe {
		ch := make(chan probe, 1)
		go func() {
			res, err := p.AcquireLease(context.Background(), req)
			ch <- probe{res, err}
		}()
		return ch
	}

	dropped := run(AcquireRequest{Sticky: uid}) // 该丢
	kept := run(AcquireRequest{})               // 不该丢
	waitFor(t, 3*time.Second, func() bool { return p.Waiters() == 2 })

	// 热关排队 → 两个等待者都应立刻回 ErrCapacity，且各自带着正确的 StickyDropped。
	p.ApplyLimits(Limits{GlobalMaxInFlight: 1, QueueCap: 0})

	for _, c := range []struct {
		name string
		ch   <-chan probe
		want bool
	}{
		{"粘住的号不可用", dropped, true},
		{"没带粘性", kept, false},
	} {
		select {
		case got := <-c.ch:
			if !errors.Is(got.err, ErrCapacity) {
				t.Fatalf("%s：应回 ErrCapacity，got %v", c.name, got.err)
			}
			if got.res.StickyDropped != c.want {
				t.Fatalf("%s：StickyDropped 应为 %v，实得 %v", c.name, c.want, got.res.StickyDropped)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s：热关排队后没被唤醒", c.name)
		}
	}
	if n := p.Waiters(); n != 0 {
		t.Fatalf("结束后队列应清空，got %d", n)
	}
}
