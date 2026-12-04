package pool

import (
	"testing"
	"time"

	"traework2api/internal/auth"
)

// dayOfNow 当前本地日键（测试里用它构造「今天」与「昨天」）。
func dayOfNow() string { return dayOf(time.Now()) }

// TestDailyCapExcludesAccount —— B 的正面断言：到顶的号当天不再被选中。
func TestDailyCapExcludesAccount(t *testing.T) {
	p := newTestPool("u1", "u2")
	// 上限给得足够大，保证测试期内 u2 自己不会也撞顶
	// （否则这轮循环跑到 u2 也到顶时就会「无号可选」，那是测试写法的问题不是代码的问题）。
	p.ApplyLimits(Limits{DailyReqCap: 1_000_000})

	// u1 先占满
	p.byUID["u1"].dayKey = dayOfNow()
	p.byUID["u1"].dayReq = 1_000_000

	for i := 0; i < 20; i++ {
		a := p.Pick()
		if a == nil {
			t.Fatal("不该无号可选")
		}
		if a.UID == "u1" {
			t.Fatal("u1 已达日上限却仍被选中")
		}
		p.Release(a.UID)
	}
}

// TestDailyCapZeroMeansUnlimited —— 放行面：0 = 不限（默认行为不能被改坏）。
func TestDailyCapZeroMeansUnlimited(t *testing.T) {
	p := newTestPool("u1")
	p.ApplyLimits(Limits{DailyReqCap: 0})
	p.byUID["u1"].dayKey = dayOfNow()
	p.byUID["u1"].dayReq = 99999

	a := p.Pick()
	if a == nil || a.UID != "u1" {
		t.Fatalf("cap=0 应不限，却选不中: %+v", a)
	}
	p.Release("u1")
}

// TestDailyCapPreemptsOnPick —— 预占语义：选中即 +1，不等请求结束。
//
// 这条是整套设计的关键：若要等结果回来才 +1，并发涌入会一起越过上限。
func TestDailyCapPreemptsOnPick(t *testing.T) {
	p := newTestPool("u1")
	p.ApplyLimits(Limits{DailyReqCap: 3})

	for i := 1; i <= 3; i++ {
		a := p.Pick()
		if a == nil {
			t.Fatalf("第 %d 次不该拿不到号", i)
		}
		if got := p.byUID["u1"].dayReq; got != int64(i) {
			t.Fatalf("第 %d 次选中后 dayReq=%d，应为 %d（未预占）", i, got, i)
		}
		p.Release("u1")
	}
	// 第 4 次必须被挡
	if a := p.Pick(); a != nil {
		t.Fatal("已达上限仍能选中")
	}
}

// TestDailyCapResetsNextDay —— 跨日自动清零，不靠定时任务。
func TestDailyCapResetsNextDay(t *testing.T) {
	p := newTestPool("u1")
	p.ApplyLimits(Limits{DailyReqCap: 1})

	p.byUID["u1"].dayKey = "2000-01-01" // 很久以前
	p.byUID["u1"].dayReq = 1

	a := p.Pick()
	if a == nil {
		t.Fatal("跨日后应恢复可选（旧日计数不该继续生效）")
	}
	if got := p.byUID["u1"].dayReq; got != 1 {
		t.Fatalf("跨日重置后应为 1（本次预占），得到 %d", got)
	}
	p.Release("u1")
}

// TestDailyCapDoesNotBlockOtherAccounts —— 一个号到顶不能连累别的号。
func TestDailyCapDoesNotBlockOtherAccounts(t *testing.T) {
	p := newTestPool("u1", "u2")
	p.ApplyLimits(Limits{DailyReqCap: 1})
	p.byUID["u1"].dayKey = dayOfNow()
	p.byUID["u1"].dayReq = 1

	a := p.Pick()
	if a == nil || a.UID != "u2" {
		t.Fatalf("u1 到顶时应收敛到 u2，得到 %+v", a)
	}
	p.Release("u2")
}

// TestDailyCapStateIsIncludedInEntry —— dayKey/dayReq 必须进 state.json。
// 否则每次重启白送一整天额度，上限形同虚设。
func TestDailyCapStateIsIncludedInEntry(t *testing.T) {
	dir := t.TempDir()
	fp := dir + "/state.json"
	p := New(fp)
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.SetCredits("u1", 1000)
	p.ApplyLimits(Limits{DailyReqCap: 5})
	a := p.Pick()
	if a == nil {
		t.Fatal("应能选中")
	}
	p.Release("u1")

	p2 := New(fp)
	if got := p2.byUID["u1"].dayReq; got != 1 {
		t.Fatalf("重启后 dayReq=%d，应为 1（未持久化）", got)
	}
	if got := p2.byUID["u1"].dayKey; got != dayOfNow() {
		t.Fatalf("重启后 dayKey=%q，应为 %q", got, dayOfNow())
	}
}
