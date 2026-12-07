package pool

import (
	"testing"
	"time"

	"traework2api/internal/auth"
)

// ladderPool 阶梯开启的池 + 可推进的时钟。base/max 拉开 4 倍，倍增一眼可见。
func ladderPool(t *testing.T) (*Pool, *time.Time) {
	t.Helper()
	p := New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.ApplyLimits(Limits{
		BreakerThreshold:   1,
		BreakerCooldown:    10 * time.Minute,
		BreakerCooldownMax: 40 * time.Minute,
	})
	p.SetFailLadder(true)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	p.nowFn = func() time.Time { return now }
	return p, &now
}

// cooldownLeft 当前冷却剩余时长（用注入时钟算，不碰墙钟）。
func cooldownLeft(p *Pool, now time.Time) time.Duration {
	st, _ := p.Status("u1")
	if !st.Cooling {
		return 0
	}
	return st.Until.Sub(now)
}

// 饱和倍增：第 1 次 base、第 2 次 2×base、第 3 次封顶 4×base，之后不再增长。
func TestLadderDoublesSaturating(t *testing.T) {
	p, now := ladderPool(t)
	want := []time.Duration{10 * time.Minute, 20 * time.Minute, 40 * time.Minute, 40 * time.Minute}
	for i, w := range want {
		p.NoteError("u1")
		if got := cooldownLeft(p, *now); got != w {
			t.Fatalf("第 %d 次失败冷却=%v，want %v", i+1, got, w)
		}
		// 冷却期内不影响后续记账（ladder 不依赖冷却是否过期，只看 last_fail 衰减窗）。
		*now = now.Add(w)
	}
	// 档位仍停在封顶对应的 streak，不会溢出。
	if st, _ := p.Status("u1"); st.FailLadders[ladderBreaker].Streak != 4 {
		t.Fatalf("streak=%d，want 4", st.FailLadders[ladderBreaker].Streak)
	}
}

// 封顶后衰减：安静超过该族封顶冷却 → 档位归零，下一次失败重新从 base 起。
func TestLadderDecaysAfterQuietWindow(t *testing.T) {
	p, now := ladderPool(t)
	p.NoteError("u1")
	p.NoteError("u1")
	p.NoteError("u1") // streak=3 → 封顶 40m
	if got := cooldownLeft(p, *now); got != 40*time.Minute {
		t.Fatalf("先到封顶，got %v", got)
	}
	// 安静「封顶时长 + 1s」：上一轮故障期结束。
	*now = now.Add(40*time.Minute + time.Second)
	p.NoteError("u1")
	if got := cooldownLeft(p, *now); got != 10*time.Minute {
		t.Fatalf("衰减后应回 base 10m，got %v（档位没有归零）", got)
	}
	if st, _ := p.Status("u1"); st.FailLadders[ladderBreaker].Streak != 1 {
		t.Fatalf("衰减后 streak=%d，want 1", st.FailLadders[ladderBreaker].Streak)
	}
}

// 衰减窗的边界：恰好等于封顶时长**不**衰减（判据是严格大于）。
func TestLadderDecayBoundaryIsStrict(t *testing.T) {
	p, now := ladderPool(t)
	p.NoteError("u1")
	p.NoteError("u1")                // streak=2
	*now = now.Add(40 * time.Minute) // 恰好等于 max
	p.NoteError("u1")
	if got := cooldownLeft(p, *now); got != 40*time.Minute {
		t.Fatalf("边界处不该衰减，got %v", got)
	}
	if st, _ := p.Status("u1"); st.FailLadders[ladderBreaker].Streak != 3 {
		t.Fatalf("streak=%d，want 3", st.FailLadders[ladderBreaker].Streak)
	}
}

// 阈值计数：count 未达阈只累计、不冷却；达阈才出池并把 count 归零。
func TestLadderCountsToThreshold(t *testing.T) {
	p, now := ladderPool(t)
	p.ApplyLimits(Limits{BreakerThreshold: 3})
	for i := 0; i < 2; i++ {
		p.NoteError("u1")
		if st, _ := p.Status("u1"); st.Cooling {
			t.Fatalf("第 %d 次不该出池", i+1)
		}
	}
	if st, _ := p.Status("u1"); st.ErrCount != 2 {
		t.Fatalf("ErrCount=%d，want 2", st.ErrCount)
	}
	p.NoteError("u1")
	st, _ := p.Status("u1")
	if !st.Cooling || st.ErrCount != 0 {
		t.Fatalf("达阈应出池且 count 归零: %+v", st)
	}
	if got := st.Until.Sub(*now); got != 10*time.Minute {
		t.Fatalf("首次出池应是 base 10m，got %v", got)
	}
}

// 三族独立：breaker 的档位不得抬高 degrade / soft，反之亦然。
func TestLadderFamiliesAreIndependent(t *testing.T) {
	p, now := ladderPool(t)
	p.ApplyLimits(Limits{
		DegradeThreshold:   1,
		DegradeCooldown:    5 * time.Minute,
		DegradeCooldownMax: 20 * time.Minute,
		SoftCooldown:       30 * time.Second,
		SoftCooldownMax:    2 * time.Minute,
	})
	// breaker 推到第 3 档（封顶）
	p.NoteError("u1")
	p.NoteError("u1")
	p.NoteError("u1")
	// 换一个时刻，避免衰减窗干扰
	*now = now.Add(40 * time.Minute)

	p.NoteDegrade("u1")
	st, _ := p.Status("u1")
	if got := st.Until.Sub(*now); got != 5*time.Minute {
		t.Fatalf("降权首档应是自己的 base 5m，got %v（被 breaker 档位串味）", got)
	}
	if got := st.FailLadders[ladderDegrade].Streak; got != 1 {
		t.Fatalf("degrade streak=%d，want 1", got)
	}

	*now = now.Add(5 * time.Minute)
	p.CooldownSoft("u1", "429")
	st, _ = p.Status("u1")
	if got := st.Until.Sub(*now); got != 30*time.Second {
		t.Fatalf("软限流首档应是 30s，got %v", got)
	}
	if got := st.FailLadders[ladderSoft].Streak; got != 1 {
		t.Fatalf("soft streak=%d，want 1", got)
	}
}

// 模型软限流：每个账号×模型独立阶梯，模型 A 的档位不抬高模型 B。
func TestLadderSoftModelPerModel(t *testing.T) {
	p, now := ladderPool(t)
	p.ApplyLimits(Limits{SoftCooldown: 10 * time.Minute, SoftCooldownMax: 40 * time.Minute})
	p.CooldownSoftModel("u1", "m1", "429")
	p.CooldownSoftModel("u1", "m1", "429") // m1 第 2 档 = 20m
	if got := p.ModelCooledUntil("u1", "m1").Sub(*now); got != 20*time.Minute {
		t.Fatalf("m1 第二档应 20m，got %v", got)
	}
	p.CooldownSoftModel("u1", "m2", "429")
	if got := p.ModelCooledUntil("u1", "m2").Sub(*now); got != 10*time.Minute {
		t.Fatalf("m2 首档应 10m，got %v（被 m1 档位串味）", got)
	}
	st, _ := p.Status("u1")
	if st.Cooling {
		t.Fatal("模型级阶梯不该写账号级冷却")
	}
	if st.FailLadders[ladderSoftModel("m1")].Streak != 2 || st.FailLadders[ladderSoftModel("m2")].Streak != 1 {
		t.Fatalf("模型阶梯快照不对: %+v", st.FailLadders)
	}
}

// 成功清零三族阶梯（账号级），并只清本模型的模型阶梯。
func TestLadderClearedOnSuccess(t *testing.T) {
	p, _ := ladderPool(t)
	p.CooldownSoftModel("u1", "m1", "429")
	p.NoteError("u1")
	p.NoteDegrade("u1")
	p.NoteSuccessModel("u1", "m2")
	st, _ := p.Status("u1")
	for _, k := range []string{ladderBreaker, ladderDegrade} {
		if _, ok := st.FailLadders[k]; ok {
			t.Fatalf("%s 应被成功清零: %+v", k, st.FailLadders)
		}
	}
	if _, ok := st.FailLadders[ladderSoftModel("m1")]; !ok {
		t.Fatal("跨模型成功不该清掉 m1 的模型阶梯")
	}
	p.NoteSuccess("u1")
	if st, _ := p.Status("u1"); len(st.FailLadders) != 0 {
		t.Fatalf("账号级成功应清空全部阶梯: %+v", st.FailLadders)
	}
}

// 开关关闭 = 完全旧策略：降权不倍增、档位永不衰减。
func TestLadderOffKeepsLegacyBehavior(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.ApplyLimits(Limits{DegradeThreshold: 1, DegradeCooldown: 5 * time.Minute, DegradeCooldownMax: time.Hour})
	p.SetFailLadder(false)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	p.nowFn = func() time.Time { return now }

	p.NoteDegrade("u1")
	st, _ := p.Status("u1")
	if len(st.FailLadders) != 0 {
		t.Fatalf("开关关闭时不该写阶梯: %+v", st.FailLadders)
	}
	if got := st.Until.Sub(now); got != 5*time.Minute {
		t.Fatalf("旧策略降权是固定 5m，got %v", got)
	}
	// 旧策略的 breaker 用移位倍增，且永不衰减。
	p.ApplyLimits(Limits{BreakerThreshold: 1, BreakerCooldown: 10 * time.Minute, BreakerCooldownMax: time.Hour})
	p.NoteError("u1")
	p.NoteError("u1")
	st, _ = p.Status("u1")
	if got := st.Until.Sub(now); got != 20*time.Minute {
		t.Fatalf("旧策略第二次熔断应 20m，got %v", got)
	}
	if len(st.FailLadders) != 0 {
		t.Fatalf("旧策略不该产生阶梯: %+v", st.FailLadders)
	}
}

// 持久化：阶梯跨重启保留（重启不给故障号免费重试）。
func TestLadderPersists(t *testing.T) {
	fp := t.TempDir() + "/state.json"
	p := New(fp)
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.ApplyLimits(Limits{BreakerThreshold: 1, BreakerCooldown: 10 * time.Minute, BreakerCooldownMax: time.Hour})
	p.SetFailLadder(true)
	p.NoteError("u1")
	p.NoteError("u1") // streak=2

	p2 := New(fp)
	p2.SetFailLadder(true)
	p2.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p2.ApplyLimits(Limits{BreakerThreshold: 1, BreakerCooldown: 10 * time.Minute, BreakerCooldownMax: time.Hour})
	st, ok := p2.Status("u1")
	if !ok {
		t.Fatal("state 未加载")
	}
	l, ok := st.FailLadders[ladderBreaker]
	if !ok || l.Streak != 2 {
		t.Fatalf("阶梯未持久化: %+v", st.FailLadders)
	}
	// 重启后继续按第 3 档走（10m×2² = 40m），而不是回到 base 10m。
	p2.NoteError("u1")
	st, _ = p2.Status("u1")
	if got := time.Until(st.Until); got < 39*time.Minute || got > 41*time.Minute {
		t.Fatalf("重启后应继续第 3 档 40m，got %v", got)
	}
}

// saturatingBackoff 的饱和/异常输入（破坏的 state 可能给出天文数字 streak）。
func TestSaturatingBackoff(t *testing.T) {
	base, max := 10*time.Minute, time.Hour
	cases := []struct {
		streak int
		want   time.Duration
	}{
		{0, base}, {1, base}, {2, 20 * time.Minute}, {3, 40 * time.Minute},
		{4, max}, {100, max}, {1 << 30, max},
	}
	for _, c := range cases {
		if got := saturatingBackoff(base, max, c.streak); got != c.want {
			t.Fatalf("streak=%d got %v want %v", c.streak, got, c.want)
		}
	}
	if got := saturatingBackoff(0, max, 3); got != 0 {
		t.Fatalf("base=0 应返回 0，got %v", got)
	}
}

// 发布门槛：新策略默认关闭。全新池（没有 SetFailLadder/SetDeferredBlame）必须
// 两个开关都为 false，且降权冷却仍是旧的固定时长——升级不改现网行为。
func TestNewPoolDefaultsToLegacyBehavior(t *testing.T) {
	p := New("")
	lim := p.Limits()
	if lim.FailLadder || lim.DeferredBlame {
		t.Fatalf("新策略开关必须缺省关闭：fail_ladder=%v deferred_blame=%v", lim.FailLadder, lim.DeferredBlame)
	}
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.ApplyLimits(Limits{DegradeThreshold: 1, DegradeCooldown: 5 * time.Minute, DegradeCooldownMax: time.Hour})
	p.NoteDegrade("u1")
	st, _ := p.Status("u1")
	if !st.Cooling {
		t.Fatalf("旧策略：达阈值应出池: %+v", st)
	}
	if got := time.Until(st.Until); got < 4*time.Minute || got > 6*time.Minute {
		t.Fatalf("缺省必须沿用旧策略的固定 5m，got %v", got)
	}
	if len(st.FailLadders) != 0 {
		t.Fatalf("缺省不该产生阶梯: %+v", st.FailLadders)
	}
}
