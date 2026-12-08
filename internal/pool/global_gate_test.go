package pool

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"traework2api/internal/auth"
)

// ── 提交①：全局在途闸 + 租约 ──────────────────────────────────────────
//
// 这一档只加「全池在途总数」上限。默认 0 = 关闭，行为必须与旧版逐字节一致；
// 打开后超限不再发租约，且**不撤销在途**。

// TestGlobalGateDisabledKeepsLegacySemantics —— 缺省（0）时旧行为不变：
// 单号在途上限满只回 ErrNoHealthy（503 语义），不会变成 429 语义。
func TestGlobalGateDisabledKeepsLegacySemantics(t *testing.T) {
	p := newTestPool("u1")
	p.ApplyLimits(Limits{MaxInFlight: 1})

	res, err := p.AcquireLease(context.Background(), AcquireRequest{})
	if err != nil || res.Auth == nil {
		t.Fatalf("首个租约应成功: %v %+v", err, res)
	}
	// 单号已满：旧语义是「没有可用号」，调用方回 503。
	if _, err := p.AcquireLease(context.Background(), AcquireRequest{}); !errors.Is(err, ErrNoHealthy) {
		t.Fatalf("单号在途满应为 ErrNoHealthy（旧语义），got %v", err)
	}
	p.ReleaseLease(res.Lease)
	if p.TotalInFlight() != 0 {
		t.Fatalf("释放后全池在途应为 0，got %d", p.TotalInFlight())
	}
}

// TestGlobalGateSaturatesAndRecovers —— 全局闸满 → ErrCapacity；释放后恢复。
func TestGlobalGateSaturatesAndRecovers(t *testing.T) {
	p := newTestPool("u1", "u2")
	p.ApplyLimits(Limits{GlobalMaxInFlight: 2})

	first, err := p.AcquireLease(context.Background(), AcquireRequest{})
	if err != nil {
		t.Fatalf("第 1 个租约应成功: %v", err)
	}
	second, err := p.AcquireLease(context.Background(), AcquireRequest{})
	if err != nil {
		t.Fatalf("第 2 个租约应成功: %v", err)
	}
	if first.Auth.UID == second.Auth.UID {
		t.Fatalf("两个租约落在了同一个号上: %s", first.Auth.UID)
	}
	if p.TotalInFlight() != 2 {
		t.Fatalf("在途应为 2，got %d", p.TotalInFlight())
	}

	// 池里还有健康号，只是被全池闸挡下 → 429 语义（ErrCapacity），不是 503。
	if _, err := p.AcquireLease(context.Background(), AcquireRequest{}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("全池闸满应为 ErrCapacity，got %v", err)
	}

	p.ReleaseLease(second.Lease)
	res, err := p.AcquireLease(context.Background(), AcquireRequest{})
	if err != nil {
		t.Fatalf("释放一个名额后应能再取: %v", err)
	}
	p.ReleaseLease(res.Lease)
	p.ReleaseLease(first.Lease)
	if p.TotalInFlight() != 0 {
		t.Fatalf("全部释放后应为 0，got %d", p.TotalInFlight())
	}
}

// TestGlobalGateZeroMeansDisabled —— 显式 0 必须真的关掉（不是"不限"以外的其它语义）。
func TestGlobalGateZeroMeansDisabled(t *testing.T) {
	p := newTestPool("u1", "u2", "u3")
	p.ApplyLimits(Limits{GlobalMaxInFlight: 3})
	p.ApplyLimits(Limits{GlobalMaxInFlight: 0}) // 热改关掉

	for i := 0; i < 3; i++ {
		if _, err := p.AcquireLease(context.Background(), AcquireRequest{}); err != nil {
			t.Fatalf("第 %d 个租约应成功: %v", i+1, err)
		}
	}
	// 关掉之后全池闸不再挡：三个号各自 MaxInFlight 默认为 0（不限），
	// 第四个请求仍能拿到租约（轮到已占用的号）。
	if _, err := p.AcquireLease(context.Background(), AcquireRequest{}); err != nil {
		t.Fatalf("全局闸关闭后不该被全池容量挡住: %v", err)
	}
}

// TestLoweringLimitDoesNotRevokeInFlight —— 降限不撤销在途（硬性要求）。
func TestLoweringLimitDoesNotRevokeInFlight(t *testing.T) {
	p := newTestPool("u1", "u2", "u3")
	p.ApplyLimits(Limits{GlobalMaxInFlight: 3})

	var leases []*Lease
	for i := 0; i < 3; i++ {
		res, err := p.AcquireLease(context.Background(), AcquireRequest{})
		if err != nil {
			t.Fatalf("第 %d 个租约应成功: %v", i+1, err)
		}
		leases = append(leases, res.Lease)
	}

	// 热改成 1：在途仍是 3，谁都不被踢掉。
	p.ApplyLimits(Limits{GlobalMaxInFlight: 1})
	if p.TotalInFlight() != 3 {
		t.Fatalf("降限不该撤销在途，got %d", p.TotalInFlight())
	}
	if _, err := p.AcquireLease(context.Background(), AcquireRequest{}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("降限后新请求应被挡（ErrCapacity），got %v", err)
	}

	// 在途逐个出锁，直到降到新上限以下才放行。
	p.ReleaseLease(leases[0])
	p.ReleaseLease(leases[1])
	if p.TotalInFlight() != 1 {
		t.Fatalf("出锁两个后应为 1，got %d", p.TotalInFlight())
	}
	if _, err := p.AcquireLease(context.Background(), AcquireRequest{}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("仍在 1/1 上应被挡，got %v", err)
	}
	p.ReleaseLease(leases[2])
	if _, err := p.AcquireLease(context.Background(), AcquireRequest{}); err != nil {
		t.Fatalf("回落到 0 后应放行: %v", err)
	}
}

// TestReleaseLeaseIdempotent —— 重复释放不能把全池计数减穿（否则闸会永久放开）。
func TestReleaseLeaseIdempotent(t *testing.T) {
	p := newTestPool("u1")
	p.ApplyLimits(Limits{GlobalMaxInFlight: 1})

	res, err := p.AcquireLease(context.Background(), AcquireRequest{})
	if err != nil {
		t.Fatal(err)
	}
	p.ReleaseLease(res.Lease)
	p.ReleaseLease(res.Lease) // 重复
	p.ReleaseLease(nil)       // nil 安全
	if p.TotalInFlight() != 0 {
		t.Fatalf("重复释放后应为 0，got %d", p.TotalInFlight())
	}
	// 闸没有被减穿：还能正常取一个，且第二个仍被挡。
	if _, err := p.AcquireLease(context.Background(), AcquireRequest{}); err != nil {
		t.Fatalf("应能再取一个: %v", err)
	}
	if _, err := p.AcquireLease(context.Background(), AcquireRequest{}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("计数被减穿的话这里会放行，got %v", err)
	}
}

// TestLeaseSurvivesAccountRemoval —— 租约引用原 entry：删号后 Release 仍是安全 no-op，
// 且不会把全池计数减穿（这是"按 uid 释放"会踩的坑）。
func TestLeaseSurvivesAccountRemoval(t *testing.T) {
	p := newTestPool("u1", "u2")
	p.ApplyLimits(Limits{GlobalMaxInFlight: 2})

	res, err := p.AcquireLease(context.Background(), AcquireRequest{})
	if err != nil {
		t.Fatal(err)
	}
	removed := res.Auth.UID

	// 模拟扫描发现该号的文件没了。
	var remain []*auth.Auth
	for _, uid := range []string{"u1", "u2"} {
		if uid != removed {
			remain = append(remain, &auth.Auth{UID: uid, AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
		}
	}
	p.SyncToDir(remain)

	if p.TotalInFlight() != 0 {
		t.Fatalf("删号时应结清它的在途计数，got %d", p.TotalInFlight())
	}
	// 迟到的释放不能把计数减成负数。
	p.ReleaseLease(res.Lease)
	if p.TotalInFlight() != 0 {
		t.Fatalf("迟到释放后应为 0，got %d", p.TotalInFlight())
	}
	// 闸仍可用：还能取到剩下那个号的名额。
	if _, err := p.AcquireLease(context.Background(), AcquireRequest{}); err != nil {
		t.Fatalf("删号后剩余账号应可继续服务: %v", err)
	}
}

// TestGlobalGateStickyBypassDropped —— 粘性路径不能绕过全池闸：
// 粘住的号拿不到名额时要报 StickyDropped，让调用方解绑重选。
func TestGlobalGateStickyBypassDropped(t *testing.T) {
	p := newTestPool("u1", "u2")
	p.ApplyLimits(Limits{GlobalMaxInFlight: 1})

	res, err := p.AcquireLease(context.Background(), AcquireRequest{})
	if err != nil {
		t.Fatal(err)
	}
	sticky := res.Auth.UID

	// 全池已满，粘性命中必须失败并告知调用方解绑。
	got, err := p.AcquireLease(context.Background(), AcquireRequest{Sticky: sticky})
	if !errors.Is(err, ErrCapacity) {
		t.Fatalf("全池满时粘性取号应 ErrCapacity，got %v", err)
	}
	if !got.StickyDropped {
		t.Fatal("粘性未命中时应置 StickyDropped，否则调用方会一直拿旧号重试")
	}
	p.ReleaseLease(res.Lease)
}

// TestLeaseReleasedOnPanic —— 尝试中 panic 也不能泄漏在途名额（handler 用 defer）。
func TestLeaseReleasedOnPanic(t *testing.T) {
	p := newTestPool("u1")
	p.ApplyLimits(Limits{GlobalMaxInFlight: 1})

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("应当 panic")
			}
		}()
		res, err := p.AcquireLease(context.Background(), AcquireRequest{})
		if err != nil {
			t.Fatal(err)
		}
		defer p.ReleaseLease(res.Lease) // 与 handler 同构
		panic("boom")
	}()

	if p.TotalInFlight() != 0 {
		t.Fatalf("panic 后名额应已释放，got %d", p.TotalInFlight())
	}
	if _, err := p.AcquireLease(context.Background(), AcquireRequest{}); err != nil {
		t.Fatalf("panic 泄漏会让后续请求被永久挡住: %v", err)
	}
}

// TestGlobalGateConcurrentAcquireNeverExceeds —— 并发抢名额不越界、不泄漏。
func TestGlobalGateConcurrentAcquireNeverExceeds(t *testing.T) {
	p := newTestPool("u1", "u2", "u3", "u4")
	p.ApplyLimits(Limits{GlobalMaxInFlight: 3})

	var wg sync.WaitGroup
	var mu sync.Mutex
	maxSeen := 0
	okCount := 0
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := p.AcquireLease(context.Background(), AcquireRequest{})
			if err != nil {
				return
			}
			mu.Lock()
			okCount++
			if n := p.TotalInFlight(); n > maxSeen {
				maxSeen = n
			}
			mu.Unlock()
			time.Sleep(time.Millisecond)
			p.ReleaseLease(res.Lease)
		}()
	}
	wg.Wait()

	if maxSeen > 3 {
		t.Fatalf("并发越界：观察到 %d 个在途，上限 3", maxSeen)
	}
	if okCount == 0 {
		t.Fatal("一个租约都没拿到，闸写成了恒挡")
	}
	if p.TotalInFlight() != 0 {
		t.Fatalf("并发结束后应归零，got %d", p.TotalInFlight())
	}
}
