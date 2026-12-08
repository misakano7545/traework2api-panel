package pool

import (
	"testing"
	"time"

	"traework2api/internal/auth"
)

// deferred 池：所有新闸关闭、延迟归因打开，阈值钉死好断言。
func newBlamePool(t *testing.T) *Pool {
	t.Helper()
	p := New("")
	p.SetDeferredBlame(true)
	p.ApplyLimits(Limits{BreakerThreshold: 3, DegradeThreshold: 2})
	return p
}

// SettleBlames 只罚账本里点名的号，计数与「逐次即时记账」等价。
func TestSettleBlamesPenalizesOnlyNamedAccounts(t *testing.T) {
	p := newBlamePool(t)
	p.Add(&auth.Auth{UID: "bad"})
	p.Add(&auth.Auth{UID: "good"})

	// 一次 5xx（熔断阈值 3，不够罚）+ 两次 4xx（降权阈值 2，正好触发）。
	n := p.SettleBlames([]Blame{
		{UID: "bad", Model: "m", Family: BlameBreaker, Count: 1},
		{UID: "bad", Model: "m", Family: BlameDegrade, Count: 2},
	})
	if n != 2 {
		t.Fatalf("结算条目数=%d，want 2", n)
	}
	bad, _ := p.Status("bad")
	good, _ := p.Status("good")
	if bad.ErrCount != 1 {
		t.Fatalf("bad.ErrCount=%d，want 1（5xx 只记一笔，未达阈值）", bad.ErrCount)
	}
	if !bad.Cooling || bad.Reason != "degraded" {
		t.Fatalf("bad 应被降权冷却：cooling=%v reason=%q", bad.Cooling, bad.Reason)
	}
	if good.ErrCount != 0 || good.Degraded != 0 || good.Cooling {
		t.Fatalf("good 不该被连坐：%+v", good)
	}
}

// 归因条目在结算前被删号 → 跳过，不 panic、不落账。
func TestSettleBlamesSkipsRemovedAccount(t *testing.T) {
	p := newBlamePool(t)
	if n := p.SettleBlames([]Blame{{UID: "ghost", Family: BlameBreaker, Count: 9}}); n != 0 {
		t.Fatalf("已删号不该计入结算数，got %d", n)
	}
}

// 空归因是 no-op（成功点没有失败可罚时走这里）。
func TestSettleBlamesEmptyIsNoop(t *testing.T) {
	p := newBlamePool(t)
	p.Add(&auth.Auth{UID: "u1"})
	if n := p.SettleBlames(nil); n != 0 {
		t.Fatalf("空归因应返回 0，got %d", n)
	}
	if n := p.SettleBlames([]Blame{}); n != 0 {
		t.Fatalf("空切片应返回 0，got %d", n)
	}
}

// 开关两态：SetDeferredBlame 能真关掉（不是「零值 = 不改」）。
func TestSetDeferredBlameToggles(t *testing.T) {
	p := New("")
	if p.Limits().DeferredBlame {
		t.Fatal("新池默认应为关闭（配置层负责缺省开）")
	}
	p.SetDeferredBlame(true)
	if !p.Limits().DeferredBlame {
		t.Fatal("SetDeferredBlame(true) 未生效")
	}
	p.SetDeferredBlame(false)
	if p.Limits().DeferredBlame {
		t.Fatal("SetDeferredBlame(false) 未生效——开关变成单向")
	}
}

// 关闭时即时记账仍是旧口径：连败达阈值出池，且时长为既有配置。
func TestLegacyImmediateBlameUnchanged(t *testing.T) {
	p := New("")
	p.ApplyLimits(Limits{BreakerThreshold: 2, BreakerCooldown: time.Minute, BreakerCooldownMax: time.Hour})
	p.Add(&auth.Auth{UID: "u1"})

	p.NoteError("u1")
	if st, _ := p.Status("u1"); st.Cooling {
		t.Fatalf("1 次失败不该出池：%+v", st)
	}
	p.NoteError("u1")
	st, _ := p.Status("u1")
	if !st.Cooling {
		t.Fatalf("达阈值应出池：%+v", st)
	}
	if d := time.Until(st.Until); d > time.Minute+5*time.Second || d < time.Minute-5*time.Second {
		t.Fatalf("冷却时长应为配置的 1m，got %v", d)
	}
}
