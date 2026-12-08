package pool

import (
	"context"
	"errors"
	"testing"
	"time"
)

// ── 单模型车道上限（pool.queue_lane_cap，缺省 0 = 不限）──────────────────
//
// queue_cap 是总人数口径，热门模型能把全部排队位吃光。QueueLaneCap > 0 时
// 每条模型车道单独封顶：本车道满了 → 该模型的新请求立刻 ErrQueueFull，
// 冷门模型仍有空位。它与 queue_cap 是「与」关系。

type laneOut struct {
	lease *Lease
	err   error
}

// laneLimits 车道上限测试的完整 Limits。ApplyLimits 对并发闸是「>=0 即覆盖」
// （0 = 关闭/不限），所以每次热改都必须传全，不能只传变化项。
func laneLimits(queueCap, laneCap int) Limits {
	return Limits{
		ModelMaxInFlight: 1,
		QueueCap:         queueCap,
		QueueWait:        5 * time.Second,
		QueueLaneCap:     laneCap,
	}
}

// holdLane 占住 model 的一个账号×模型在途名额（造出「容量满」的起点）。
func holdLane(t *testing.T, p *Pool, model string) *Lease {
	t.Helper()
	res, err := p.AcquireLease(context.Background(), AcquireRequest{Model: model})
	if err != nil {
		t.Fatalf("占位 %s 失败: %v", model, err)
	}
	return res.Lease
}

// queueAsync 后台发一个排队请求。
func queueAsync(p *Pool, model string) <-chan laneOut {
	ch := make(chan laneOut, 1)
	go func() {
		res, err := p.AcquireLease(context.Background(), AcquireRequest{Model: model})
		ch <- laneOut{res.Lease, err}
	}()
	return ch
}

// queueAt 起一个后台排队请求，并等到它在队人数达到 want 才返回——
// 保证多次调用之间 seq 严格递增（否则 goroutine 抢跑会让测试等错队首）。
func queueAt(t *testing.T, p *Pool, model string, want int) <-chan laneOut {
	t.Helper()
	ch := queueAsync(p, model)
	waitFor(t, 2*time.Second, func() bool { return p.Waiters() == want })
	return ch
}

// awaitLease 等后台请求拿到租约（未拿到即判失败），返回租约供调用方归还。
func awaitLease(t *testing.T, ch <-chan laneOut) *Lease {
	t.Helper()
	select {
	case o := <-ch:
		if o.err != nil {
			t.Fatalf("等待者应拿到租约，got %v", o.err)
		}
		return o.lease
	case <-time.After(3 * time.Second):
		t.Fatal("等待者超时未拿到租约")
		return nil
	}
}

// releaseChain 按队列顺序逐个「放行 → 归还」，确认车道闸不会把队伍锁死。
func releaseChain(t *testing.T, p *Pool, held *Lease, chs ...<-chan laneOut) {
	t.Helper()
	p.ReleaseLease(held)
	for _, ch := range chs {
		p.ReleaseLease(awaitLease(t, ch))
	}
	waitFor(t, 2*time.Second, func() bool { return p.Waiters() == 0 })
}

// TestQueueLaneCapFullRejectsSameModel —— 车道满后该模型的新请求立刻队满，
// 但冷模型仍有空位可以排队。
func TestQueueLaneCapFullRejectsSameModel(t *testing.T) {
	p := queuePool(t)
	p.ApplyLimits(laneLimits(4, 1))
	held := holdLane(t, p, "m1")

	hot := queueAt(t, p, "m1", 1)

	// 热模型车道已满：立刻队满，不等待、不占位。
	start := time.Now()
	_, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if !errors.Is(err, ErrQueueFull) {
		t.Fatalf("车道满应回 ErrQueueFull，got %v", err)
	}
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("车道满不该等待，耗时 %v", d)
	}
	if n := p.Waiters(); n != 1 {
		t.Fatalf("被拒的请求不该占排队位，waiters=%d", n)
	}

	// 冷模型：有空位 → 允许排队（不是 429）。
	cold := queueAt(t, p, "m2", 2)

	releaseChain(t, p, held, hot, cold)
}

// TestQueueLaneCapZeroKeepsOldBehavior —— 缺省 0 = 不限：同一个模型可以排多个，
// 行为等于加这档之前。
func TestQueueLaneCapZeroKeepsOldBehavior(t *testing.T) {
	p := queuePool(t)
	p.ApplyLimits(laneLimits(4, 0))
	held := holdLane(t, p, "m1")

	a := queueAt(t, p, "m1", 1)
	b := queueAt(t, p, "m1", 2)
	if got := p.WaitersByModel()["m1"]; got != 2 {
		t.Fatalf("车道计数应为 2，got %d", got)
	}

	releaseChain(t, p, held, a, b)
}

// TestQueueLaneCapStillBoundedByQueueCap —— 与关系：总闸仍是硬上限。
func TestQueueLaneCapStillBoundedByQueueCap(t *testing.T) {
	p := queuePool(t)
	p.ApplyLimits(laneLimits(2, 1))
	held := holdLane(t, p, "m1")

	a := queueAt(t, p, "m1", 1)
	b := queueAt(t, p, "m2", 2)

	// 总人数已到 queue_cap：任何模型的新请求都队满（总闸优先）。
	if _, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m3"}); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("总闸满应回 ErrQueueFull，got %v", err)
	}
	if n := p.Waiters(); n != 2 {
		t.Fatalf("总闸满时不该再进队，waiters=%d", n)
	}

	releaseChain(t, p, held, a, b)
}

// TestQueueLaneCapShrinkDoesNotEvict —— 热改调小不驱逐已排队的等待者，
// 只是不再接纳这条车道的新等待者；显式 0 立刻恢复不限。
func TestQueueLaneCapShrinkDoesNotEvict(t *testing.T) {
	p := queuePool(t)
	p.ApplyLimits(laneLimits(8, 0))
	held := holdLane(t, p, "m1")

	a := queueAt(t, p, "m1", 1)
	b := queueAt(t, p, "m1", 2)

	// 热改：车道上限设成 1，已排队的 2 个必须原地不动。
	p.ApplyLimits(laneLimits(8, 1))
	if n := p.Waiters(); n != 2 {
		t.Fatalf("调小车道上限不该驱逐已排队者，waiters=%d", n)
	}
	if _, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"}); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("调小后新请求应被车道上限拒绝，got %v", err)
	}
	// 冷模型不受影响。
	c := queueAt(t, p, "m2", 3)

	// 热关（0 = 不限）后立刻恢复接纳。
	p.ApplyLimits(laneLimits(8, 0))
	d := queueAt(t, p, "m1", 4)

	releaseChain(t, p, held, a, b, c, d)
}

// TestQueueLaneCapPerModelMode —— 分道模式下就是该模型那条车道封顶，
// 冷模型的空闲名额立刻放行（不受热模型车道满影响）。
func TestQueueLaneCapPerModelMode(t *testing.T) {
	p := queuePool(t)
	p.SetQueuePerModel(true)
	p.ApplyLimits(laneLimits(8, 1))
	held := holdLane(t, p, "m1")

	hot := queueAt(t, p, "m1", 1)

	if _, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"}); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("分道模式车道满应回 ErrQueueFull，got %v", err)
	}

	// 冷模型有空闲名额：分道快路径直接拿到租约，既不排队也不 429。
	cold, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m2"})
	if err != nil {
		t.Fatalf("冷模型应立刻拿到租约，got %v", err)
	}
	p.ReleaseLease(cold.Lease)
	if n := p.Waiters(); n != 1 {
		t.Fatalf("冷模型不该进队，waiters=%d", n)
	}

	p.ReleaseLease(held)
	p.ReleaseLease(awaitLease(t, hot))
	waitFor(t, 2*time.Second, func() bool { return p.Waiters() == 0 })
}

// TestApplyLimitsLaneCapExplicitZeroDisables —— 热改语义：>=0 即覆盖，
// 显式 0 就是关掉（与 queue_cap 一致）。
func TestApplyLimitsLaneCapExplicitZeroDisables(t *testing.T) {
	p := queuePool(t)
	p.ApplyLimits(laneLimits(2, 3))
	if got := p.Limits().QueueLaneCap; got != 3 {
		t.Fatalf("应写入 3，got %d", got)
	}
	p.ApplyLimits(laneLimits(2, 0))
	if got := p.Limits().QueueLaneCap; got != 0 {
		t.Fatalf("显式 0 应关闭车道上限，got %d", got)
	}
}
