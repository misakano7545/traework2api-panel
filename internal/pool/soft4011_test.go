package pool

import (
	"testing"
	"time"
)

// T2 的 4011 走封顶 15 分钟的阶梯软冷却：阶梯照旧翻倍（60→120→…），但不会越过 15 分钟；
// 普通 soft-rate（429）仍按 SoftCooldownMax 封顶，不受影响。
func TestCooldownSoft4011CapsAt15m(t *testing.T) {
	now := time.Unix(1797900000, 0)
	p := newTestPool("u1")
	p.nowFn = func() time.Time { return now }
	for i := 0; i < 8; i++ { // 60s<<7 = 128m，不封顶的话会被 SoftCooldownMax(2h) 档住
		p.CooldownSoft4011ModelT("u1", "t2", "m1", "4011")
	}
	if d := p.ModelCooledUntilT("u1", "t2", "m1").Sub(now); d != 15*time.Minute {
		t.Fatalf("T2 4011 第 8 档冷却=%v want 15m", d)
	}
	if got := p.ModelCooledUntilT("u1", "t1", "m1"); !got.IsZero() {
		t.Fatalf("t1 桶不应被 t2 的 4011 冷却：%v", got)
	}

	// 对照：T1 的普通软冷却仍按 SoftCooldownMax 封顶（默认 2h）。
	p2 := newTestPool("u1")
	p2.nowFn = func() time.Time { return now }
	for i := 0; i < 8; i++ {
		p2.CooldownSoftModelT("u1", "t1", "m1", "429")
	}
	if d := p2.ModelCooledUntilT("u1", "t1", "m1").Sub(now); d != 2*time.Hour {
		t.Fatalf("普通软冷却封顶应仍为 SoftCooldownMax=2h，得到 %v", d)
	}
}
