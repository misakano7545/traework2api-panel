package pool

import (
	"context"
	"testing"
	"time"
)

// 本文件是窄范围复审（2026-12-10）抓到的两个 P1 的回归测试。
// 它们各自对应一个「看起来没问题、实际会静默泄漏/静默卡死」的分支，
// 所以断言必须打到行为上，而不是只断言不 panic。

// P1-2：Acquire(uid) → 期间账号被删 → Release(uid)。
// byUID 已查不到，若把 activeRef 的归还写在命中分支里，名额就永久泄漏。
// 判据：名额必须归还（另一个号能进来），且不能误减到负数。
func TestActiveRefReturnedAfterAccountRemoved(t *testing.T) {
	p, _ := newClockPool("u1", "u2")
	p.ApplyLimits(Limits{MaxActiveAccounts: 1})

	if !p.Acquire("u1") {
		t.Fatal("u1 应能取号")
	}
	// 此刻活动名额被 u1 占满，u2 进不来。
	if p.Acquire("u2") {
		t.Fatal("名额已满，u2 不该进来")
	}

	// 删号：entry 消失，但那次请求仍在跑，名额此时**仍不该**归还。
	p.Remove("u1")
	if p.Acquire("u2") {
		t.Fatal("删号瞬间就归还了名额（在途请求还没结束）")
	}

	// 真正的释放：走 Release(uid)，此时 byUID 已无 u1。
	p.Release("u1")

	if p.Acquire("u2") != true {
		t.Fatal("Release 未归还名额：byUID 查不到时把 activeRef 漏减了（P1-2 复发）")
	}
	// 多调一次 Release 不应把计数减成负数、也不应崩溃。
	p.Release("u1")
	if p.Acquire("u2") != true {
		t.Fatal("重复 Release 把名额状态弄坏了")
	}
}

// P1-1：账号 RPM 窗口满时，首轮入队也要能自己醒来。
//
// 场景：窗口里已有记录，但**没有任何在途请求**（第一条已释放）。此时不会再有
// ReleaseLease 广播；唯一的恢复来源是时间流逝。若只在「本轮被闸挡住」分支里
// 设定时器，首轮 select 只会挂在 notify channel 上，白等到排队超时。
//
// 时钟技巧：把窗口里那条记录安排在「再过 1 秒就滑出」，这样定时器时长是 1s，
// 测试不必真等 60 秒。关键在于**先入队、再推进时钟**——反过来写会让快路径
// 直接命中，请求根本不进队列，测试就变成假绿（第一版正是这么错的）。
func TestAccountRPMFirstEnqueueWakesOnWindowRoll(t *testing.T) {
	p, clk := newClockPool("u1")
	// 排队等待给到 3s：足够覆盖 1s 定时器，又远小于「永远等不到」的表现。
	p.ApplyLimits(Limits{AccountRPM: 1, QueueCap: 8, QueueWait: 3 * time.Second})

	// 消耗这一分钟的唯一额度，并立刻释放（不留任何在途）。
	res, err := p.AcquireLease(context.Background(), AcquireRequest{})
	if err != nil || res.Lease == nil {
		t.Fatalf("第一次取号应成功: %v", err)
	}
	p.ReleaseLease(res.Lease)

	// 推到「那条记录还差 1 秒滑出」。此刻窗口仍算满，快路径必失败 → 入队。
	clk.advance(59 * time.Second)

	done := make(chan error, 1)
	go func() {
		r, err := p.AcquireLease(context.Background(), AcquireRequest{})
		if err == nil && r.Lease != nil {
			p.ReleaseLease(r.Lease)
		}
		done <- err
	}()

	// 等它真的进队列（此时才设定时器），再把时钟推过窗口。
	time.Sleep(300 * time.Millisecond)
	clk.advance(2 * time.Second)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("窗口滑出后应能取到号，得到 %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("队列卡死：首轮入队没有设 RPM 到期唤醒（P1-1 复发）")
	}
}
