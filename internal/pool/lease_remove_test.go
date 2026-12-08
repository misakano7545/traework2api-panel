package pool

import (
	"context"
	"testing"

	"traework2api/internal/auth"
)

// Remove 期间持有租约：Remove 不结清 p.total（与 SyncToDir 的 detach 路径不同），
// 因此迟到的 ReleaseLease 必须仍能正常减掉计数，池不能永久残留幽灵在途。
func TestLeaseSurvivesRemove(t *testing.T) {
	p := New("")
	fixedPick(t, p)
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999})
	p.ApplyLimits(Limits{GlobalMaxInFlight: 1})

	res, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m"})
	if err != nil {
		t.Fatalf("取号失败: %v", err)
	}
	if _, ok, err := p.Remove("u1"); !ok || err != nil {
		t.Fatal("Remove 应成功")
	}
	p.ReleaseLease(res.Lease)
	if n := p.TotalInFlight(); n != 0 {
		t.Fatalf("Remove 后释放租约应归零，got %d", n)
	}
	// 闸必须重新可用（否则幽灵在途把池堵死）。
	p.Add(&auth.Auth{UID: "u2", AccessToken: "at", ExpiresAt: 9999999999})
	res2, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m"})
	if err != nil {
		t.Fatalf("释放后应能再取号: %v", err)
	}
	p.ReleaseLease(res2.Lease)
}
