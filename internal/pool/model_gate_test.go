package pool

import (
	"context"
	"errors"
	"testing"

	"traework2api/internal/auth"
)

// ── 提交②：账号×模型闸 ───────────────────────────────────────────────
//
// 这一档只拦「同一个账号的同一个模型并发」。同一账号换个模型必须照常放行
// （这是与账号级 MaxInFlight 的区别，也是「放行面」反证）。

// newOneAccount 单个健康账号 + 定值抽签源（唯一候选时抽签恒中它）。
func newOneAccount(t *testing.T) *Pool {
	t.Helper()
	p := New("")
	fixedPick(t, p)
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999})
	p.SetCredits("u1", 1000)
	return p
}

// TestModelGateBlocksSameModelOnly —— 同模型并发满 → 拒；换模型 → 放行。
func TestModelGateBlocksSameModelOnly(t *testing.T) {
	p := newOneAccount(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1})

	first, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("首次取号应成功: %v", err)
	}
	if got := p.ModelInFlight("u1", "m1"); got != 1 {
		t.Fatalf("m1 在途应为 1，got %d", got)
	}

	// 拦截面：同账号同模型再要一个 → 容量满（429 语义），不是「没有健康号」。
	_, err = p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if !errors.Is(err, ErrCapacity) {
		t.Fatalf("同模型并发满应回 ErrCapacity，got %v", err)
	}

	// 放行面：同一账号换模型必须能拿到（否则等于把模型闸写成了账号闸）。
	other, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m2"})
	if err != nil {
		t.Fatalf("换模型应放行，got %v", err)
	}
	if got := p.ModelInFlight("u1", "m2"); got != 1 {
		t.Fatalf("m2 在途应为 1，got %d", got)
	}

	p.ReleaseLease(other.Lease)
	p.ReleaseLease(first.Lease)
	if got := p.ModelInFlight("u1", "m1"); got != 0 {
		t.Fatalf("释放后 m1 在途应归零，got %d", got)
	}
	if got := p.ModelInFlight("u1", "m2"); got != 0 {
		t.Fatalf("释放后 m2 在途应归零，got %d", got)
	}
	if n := p.TotalInFlight(); n != 0 {
		t.Fatalf("全池在途应归零，got %d", n)
	}
}

// TestModelGateStickyBypassDropped —— 粘性命中也要受模型闸约束（不能被绕过）。
func TestModelGateStickyBypassDropped(t *testing.T) {
	p := newOneAccount(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1})

	held, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}
	defer p.ReleaseLease(held.Lease)

	// 会话粘在 u1 上、还要 m1：粘性路径必须判它不可用，且明确告知「粘性被丢弃」。
	res, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1", Sticky: "u1"})
	if !errors.Is(err, ErrCapacity) {
		t.Fatalf("粘性绕过模型闸，应回 ErrCapacity，got %v res=%+v", err, res)
	}
	if !res.StickyDropped {
		t.Fatal("粘住的号因容量不可用时应置 StickyDropped，调用方才知道要解绑")
	}
}

// TestModelGateDisabledByDefault —— 缺省（0）时同模型可以任意并发，行为与旧版一致。
//
// 注意把账号级 max_in_flight 抬高：它默认 3，会在模型闸之前先把第 4 个挡住，
// 那样测到的是旧闸而不是「模型闸关闭」。
func TestModelGateDisabledByDefault(t *testing.T) {
	p := newOneAccount(t)
	p.ApplyLimits(Limits{MaxInFlight: 100})
	var leases []*Lease
	for i := 0; i < 5; i++ {
		res, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
		if err != nil {
			t.Fatalf("闸关闭时第 %d 次取号应成功: %v", i, err)
		}
		leases = append(leases, res.Lease)
	}
	for _, l := range leases {
		p.ReleaseLease(l)
	}
	if n := p.TotalInFlight(); n != 0 {
		t.Fatalf("全池在途应归零，got %d", n)
	}
}

// TestModelGateLoweringKeepsInFlight —— 降限不撤销在途：把上限从 3 改成 1，
// 已经在跑的 3 个不动，新的第 4 个才被拒。
func TestModelGateLoweringKeepsInFlight(t *testing.T) {
	p := newOneAccount(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 3})

	var leases []*Lease
	for i := 0; i < 3; i++ {
		res, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
		if err != nil {
			t.Fatalf("第 %d 个应成功: %v", i, err)
		}
		leases = append(leases, res.Lease)
	}

	p.ApplyLimits(Limits{ModelMaxInFlight: 1})
	if got := p.ModelInFlight("u1", "m1"); got != 3 {
		t.Fatalf("降限后已在途应保持 3，got %d", got)
	}
	if _, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("降限后新请求应被拒，got %v", err)
	}

	// 释放两个后还剩 1 个在途，正好等于新上限 → 仍然拦。
	p.ReleaseLease(leases[0])
	p.ReleaseLease(leases[1])
	if got := p.ModelInFlight("u1", "m1"); got != 1 {
		t.Fatalf("应剩 1 个在途，got %d", got)
	}
	if _, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("在途 == 上限时仍应拦，got %v", err)
	}
	// 再释放一个 → 0 < 上限，恢复可用。
	p.ReleaseLease(leases[2])
	res, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("在途降到上限以下后应恢复，got %v", err)
	}
	p.ReleaseLease(res.Lease)
}

// TestModelGateReleaseDoesNotStealOtherModelSlot —— 回归：按租约精确回退。
//
// 缺陷形态：同号并发跑 m1、m2，若释放 m1 时用「最近一次占用」兜底，会把 m2 的
// 在途计数减掉 —— 模型闸被悄悄放开，同号同模型可以超额并发打上游。
func TestModelGateReleaseDoesNotStealOtherModelSlot(t *testing.T) {
	p := newOneAccount(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1})

	m1, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("m1: %v", err)
	}
	m2, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m2"})
	if err != nil {
		t.Fatalf("m2: %v", err)
	}
	// 先释放**先占的** m1：m2 的名额必须原封不动。
	p.ReleaseLease(m1.Lease)
	if n := p.ModelInFlight("u1", "m2"); n != 1 {
		t.Fatalf("释放 m1 后 m2 在途应为 1，got %d（名额被偷走）", n)
	}
	if n := p.ModelInFlight("u1", "m1"); n != 0 {
		t.Fatalf("m1 在途应归零，got %d", n)
	}
	// m2 仍应被闸拦住。
	if _, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m2"}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("m2 名额已满却放行，got %v", err)
	}
	// m1 已腾空 → 可以再拿一个。
	m1b, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("m1 应已腾空，got %v", err)
	}
	p.ReleaseLease(m2.Lease)
	p.ReleaseLease(m1b.Lease)
	if p.TotalInFlight() != 0 {
		t.Fatalf("全部释放后应为 0，got %d", p.TotalInFlight())
	}
}

// TestLegacyReleaseReturnsOneModelSlot —— legacy Release(uid)（无模型维度）也必须
// 归还一个模型名额，且按占用顺序 FIFO 认领，不会去减别的模型的计数。
func TestLegacyReleaseReturnsOneModelSlot(t *testing.T) {
	p := newOneAccount(t)
	p.ApplyLimits(Limits{ModelMaxInFlight: 1})

	if a := p.PickModelExcluding("", "m1", nil); a == nil {
		t.Fatal("m1 取号失败")
	}
	if a := p.PickModelExcluding("", "m2", nil); a == nil {
		t.Fatal("m2 取号失败")
	}
	if n := p.ModelInFlight("u1", "m1"); n != 1 {
		t.Fatalf("m1=%d", n)
	}
	// 老接口只给 uid：按 FIFO 应归还先占的 m1。
	p.Release("u1")
	if n := p.ModelInFlight("u1", "m1"); n != 0 {
		t.Fatalf("FIFO 应归还 m1，got m1=%d", n)
	}
	if n := p.ModelInFlight("u1", "m2"); n != 1 {
		t.Fatalf("m2 名额不该被误减，got %d", n)
	}
	p.Release("u1")
	if p.TotalInFlight() != 0 || p.ModelInFlight("u1", "m2") != 0 {
		t.Fatalf("全部释放后应干净：total=%d m2=%d", p.TotalInFlight(), p.ModelInFlight("u1", "m2"))
	}
}
