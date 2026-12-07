package pool

import (
	"context"
	"testing"

	"traework2api/internal/auth"
)

// ── Remove 主动结清在途名额 ─────────────────────────────────────────────
//
// 旧实现 Remove 只删 byUID，p.total 等迟到的 ReleaseLease 才减：调用方删号后
// 把 lease 丢掉，全池名额就永久残留（池被幽灵在途慢慢堵死）。
//
// 两面覆盖：
//   - 该拦的拦住：删号后迟到的 Release 不能再减一次（不出现负数），
//     也不能把没删账号的在途算到别人头上。
//   - 不该拦的放行：删号腾出的名额必须立刻可用（新号能拿到），排队者被唤醒。

func settlePool(t *testing.T, uids ...string) *Pool {
	t.Helper()
	p := New("")
	for _, uid := range uids {
		p.Add(&auth.Auth{UID: uid, AccessToken: "at-" + uid})
		p.SetCredits(uid, 1000)
	}
	fixedPick(t, p)
	return p
}

func mustAcquireSticky(t *testing.T, p *Pool, uid, model string) *Lease {
	t.Helper()
	res, err := p.AcquireLease(context.Background(), AcquireRequest{Sticky: uid, Model: model})
	if err != nil {
		t.Fatalf("取号 %s/%s 失败: %v", uid, model, err)
	}
	if res.Auth.UID != uid {
		t.Fatalf("粘性取号应拿到 %s，实得 %s", uid, res.Auth.UID)
	}
	return res.Lease
}

func TestRemoveSettlesInFlight(t *testing.T) {
	p := settlePool(t, "u1")
	p.ApplyLimits(Limits{MaxInFlight: 2, GlobalMaxInFlight: 4})
	l1 := mustAcquireSticky(t, p, "u1", "m1")
	l2 := mustAcquireSticky(t, p, "u1", "m2")
	if n := p.TotalInFlight(); n != 2 {
		t.Fatalf("前置：应有两个在途，got %d", n)
	}
	if _, ok := p.Remove("u1"); !ok {
		t.Fatal("Remove u1 应成功")
	}
	if n := p.TotalInFlight(); n != 0 {
		t.Fatalf("Remove 后应主动结清全池在途，got %d", n)
	}
	// 该账号的模型维度计数也必须结清（entry 已 detach，留着只会让指标虚高）。
	if len(l1.e.modelInFlight) != 0 || len(l2.e.modelInFlight) != 0 {
		t.Fatalf("Remove 后模型在途未清空: %v / %v", l1.e.modelInFlight, l2.e.modelInFlight)
	}
	// 迟到的 Release 必须 no-op：重复释放也不能把计数减成负数。
	p.ReleaseLease(l1)
	p.ReleaseLease(l1)
	p.ReleaseLease(l2)
	p.ReleaseLease(l2)
	if n := p.TotalInFlight(); n != 0 {
		t.Fatalf("重复 Release 后不应出现负数/残留，got %d", n)
	}
}

func TestRemoveOnlySettlesRemovedAccount(t *testing.T) {
	p := settlePool(t, "u1", "u2")
	p.ApplyLimits(Limits{MaxInFlight: 2, GlobalMaxInFlight: 4})
	l1 := mustAcquireSticky(t, p, "u1", "m1")
	l2 := mustAcquireSticky(t, p, "u2", "m1")
	if n := p.TotalInFlight(); n != 2 {
		t.Fatalf("前置：应有两个在途，got %d", n)
	}
	if _, ok := p.Remove("u1"); !ok {
		t.Fatal("Remove u1 应成功")
	}
	// 不该拦的别乱减：u2 的在途仍然存在，全池计数应为 1。
	if n := p.TotalInFlight(); n != 1 {
		t.Fatalf("删 u1 不应结清 u2 的在途，got %d", n)
	}
	if got := p.ModelInFlight("u2", "m1"); got != 1 {
		t.Fatalf("u2 模型在途应保留 1，got %d", got)
	}
	p.ReleaseLease(l2)
	if n := p.TotalInFlight(); n != 0 {
		t.Fatalf("释放 u2 后应归零，got %d", n)
	}
	p.ReleaseLease(l1) // u1 已 detach，这里是 no-op
	if n := p.TotalInFlight(); n != 0 {
		t.Fatalf("u1 迟到的 Release 不应减成负数，got %d", n)
	}
}

func TestRemoveFreesSlotForNewAccount(t *testing.T) {
	p := settlePool(t, "u1")
	p.ApplyLimits(Limits{MaxInFlight: 1, GlobalMaxInFlight: 1})
	held := mustAcquireSticky(t, p, "u1", "m1")
	if n := p.TotalInFlight(); n != 1 {
		t.Fatalf("前置：应有一个在途，got %d", n)
	}
	// 名额被在途占满时，新号也拿不到（这是反面的前提）。
	p.Add(&auth.Auth{UID: "u2", AccessToken: "at-u2"})
	p.SetCredits("u2", 1000)
	if _, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"}); err == nil {
		t.Fatal("名额被占满时不该发出第二个租约")
	}
	// 删掉占着名额的号：不 Release 也应当释放容量。
	if _, ok := p.Remove("u1"); !ok {
		t.Fatal("Remove u1 应成功")
	}
	if n := p.TotalInFlight(); n != 0 {
		t.Fatalf("Remove 后全池在途应归零，got %d", n)
	}
	got := mustAcquireSticky(t, p, "u2", "m1")
	if n := p.TotalInFlight(); n != 1 {
		t.Fatalf("新号应拿到名额，在途 got %d", n)
	}
	p.ReleaseLease(got)
	p.ReleaseLease(held) // 迟到释放是 no-op
	if n := p.TotalInFlight(); n != 0 {
		t.Fatalf("最终应归零，got %d", n)
	}
}
