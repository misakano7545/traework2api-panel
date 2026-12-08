package pool

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	"traework2api/internal/auth"
)

func TestPickHighestCredits(t *testing.T) {
	p := New("")
	fixedPick(t, p)
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.Add(&auth.Auth{UID: "u3"})
	p.SetCredits("u1", 100)
	p.SetCredits("u2", 500)
	p.SetCredits("u3", 300)
	got := p.Pick()
	if got == nil || got.UID != "u2" {
		t.Fatalf("pick=%+v want u2", got)
	}
}

func TestPickSkipsCooling(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.SetCredits("u1", 100)
	p.SetCredits("u2", 50)
	p.Cooldown("u1", CoolPlan, time.Hour, "plan limit")
	got := p.Pick()
	if got == nil || got.UID != "u2" {
		t.Fatalf("pick=%+v want u2", got)
	}
}

func TestPickExpiredCooldownReturnsToHealthy(t *testing.T) {
	p := New("")
	fixedPick(t, p)
	p.Add(&auth.Auth{UID: "u1"})
	p.SetCredits("u1", 100)
	p.Cooldown("u1", CoolSoft, time.Millisecond, "429")
	time.Sleep(5 * time.Millisecond)
	got := p.Pick()
	if got == nil || got.UID != "u1" {
		t.Fatalf("pick=%+v want u1 after cooldown expiry", got)
	}
}

func TestPickNilWhenAllCooling(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Cooldown("u1", CoolPlan, time.Hour, "x")
	if got := p.Pick(); got != nil {
		t.Fatalf("want nil, got %+v", got)
	}
}

func TestPickExcluding(t *testing.T) {
	p := New("")
	fixedPick(t, p)
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.SetCredits("u1", 100)
	p.SetCredits("u2", 50)
	tried := map[string]bool{"u1": true}
	got := p.PickExcluding(tried)
	if got == nil || got.UID != "u2" {
		t.Fatalf("pick=%+v want u2", got)
	}
	tried["u2"] = true
	if got := p.PickExcluding(tried); got != nil {
		t.Fatalf("want nil, got %+v", got)
	}
}

func TestCooldownPersists(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	p := New(fp)
	p.Add(&auth.Auth{UID: "u1"})
	p.Cooldown("u1", CoolPlan, time.Hour, "plan limit")
	p2 := New(fp)
	p2.Add(&auth.Auth{UID: "u1"})
	if p2.Pick() != nil {
		t.Fatal("cooldown lost after reload")
	}
	st, ok := p2.Status("u1")
	if !ok || st.Reason != "plan limit" {
		t.Errorf("status=%+v ok=%v", st, ok)
	}
}

func TestDisablePersists(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	p := New(fp)
	p.Add(&auth.Auth{UID: "u1"})
	p.Disable("u1", "session dead")
	p2 := New(fp)
	p2.Add(&auth.Auth{UID: "u1"})
	if p2.Pick() != nil {
		t.Fatal("disabled account picked after reload")
	}
	st, _ := p2.Status("u1")
	if !st.Disabled || st.Reason != "session dead" {
		t.Errorf("status=%+v", st)
	}
}

func TestSessionDeadNeedsThreeStrikesAndPersists(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "state.json")
	p := New(fp)
	p.Add(&auth.Auth{UID: "u1"})

	if p.NoteSessionDead("u1") {
		t.Fatal("第 1 次 session 失效不该禁用")
	}
	if st, _ := p.Status("u1"); st.Disabled {
		t.Fatalf("第 1 次就禁用了: %+v", st)
	}
	if p.NoteSessionDead("u1") {
		t.Fatal("第 2 次不该禁用")
	}
	if !p.NoteSessionDead("u1") {
		t.Fatal("第 3 次应触发禁用")
	}
	if st, _ := p.Status("u1"); !st.Disabled || st.Reason != "session dead" {
		t.Fatalf("status=%+v", st)
	}

	// 计数与禁用状态落盘：重启不该给故障号免费重试。
	p2 := New(fp)
	if st, _ := p2.Status("u1"); !st.Disabled {
		t.Fatalf("禁用未持久化: %+v", st)
	}

	// 刷新成功清零后，再失败一次不该禁用（误判有复活路径）。
	p2.ClearSessionDead("u1")
	if p2.NoteSessionDead("u1") {
		t.Fatal("计数清零后第 1 次就禁用了")
	}
}

func TestEnableRevivesDisabled(t *testing.T) {
	p := New("")
	fixedPick(t, p)
	p.Add(&auth.Auth{UID: "u1"})
	p.Disable("u1", "session dead")
	if p.Pick() != nil {
		t.Fatal("禁用号不该被选中")
	}
	if ok, err := p.Enable("u1"); !ok || err != nil {
		t.Fatal("Enable 应返回 true")
	}
	if got := p.Pick(); got == nil || got.UID != "u1" {
		t.Fatalf("启用后应能被选中, pick=%+v", got)
	}
	if st, _ := p.Status("u1"); st.Disabled || st.Reason != "" {
		t.Fatalf("启用后状态应干净: %+v", st)
	}
}

func TestReenableIfCredits(t *testing.T) {
	p := New("")
	fixedPick(t, p)
	p.Add(&auth.Auth{UID: "u1"})
	p.Cooldown("u1", CoolPlan, time.Hour, "plan limit")
	p.ReenableIfCredits("u1", 500)
	got := p.Pick()
	if got == nil || got.UID != "u1" {
		t.Fatalf("should reenable, pick=%+v", got)
	}
}

func TestReenableZeroCreditsKeepsCooling(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Cooldown("u1", CoolPlan, time.Hour, "plan limit")
	p.ReenableIfCredits("u1", 0)
	if p.Pick() != nil {
		t.Fatal("zero credits should stay cooling")
	}
}

func TestReenableDoesNotTouchDisabled(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Disable("u1", "session dead")
	p.ReenableIfCredits("u1", 500)
	if p.Pick() != nil {
		t.Fatal("disabled must not auto-reenable")
	}
}

func TestNoteErrorThreshold(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	for i := 0; i < 2; i++ {
		p.NoteError("u1")
		if p.Pick() == nil {
			t.Fatalf("cooling too early at %d", i+1)
		}
		p.Release("u1") // Pick 会占在途名额，测试里用完就放
	}
	p.NoteError("u1")
	if p.Pick() != nil {
		t.Fatal("threshold 3 should cool the account")
	}
}

func TestNoteSuccessResetsCounter(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.NoteError("u1")
	p.NoteError("u1")
	p.NoteSuccess("u1")
	p.NoteError("u1")
	p.NoteError("u1")
	if p.Pick() == nil {
		t.Fatal("success should reset error counter")
	}
}

// NoteSuccessModel 只清**本模型**的软冷却档位。
//
// 为什么必须有这条：模型级冷却的全部意义是「模型 A 挂了不影响模型 B」。
// 若成功一次就把整张 modelCool 清空，那么同账号上模型 B 的一次成功会立刻
// 把模型 A 的 429/4054 冷却抹掉、退避档位也归零，下一轮又撞上同一个墙——
// 模型隔离形同虚设，且退避永远涨不上去。
func TestNoteSuccessModelOnlyClearsThatModel(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})

	p.CooldownSoftModel("u1", "modelA", "429 rate limit")
	p.CooldownSoftModel("u1", "modelB", "4054 transient")

	if p.ModelCooledUntil("u1", "modelA").IsZero() || p.ModelCooledUntil("u1", "modelB").IsZero() {
		t.Fatal("两个模型都该处于冷却")
	}

	// 模型 A 成功 → 只解 A，B 的冷却必须留着。
	p.NoteSuccessModel("u1", "modelA")
	if u := p.ModelCooledUntil("u1", "modelA"); !u.IsZero() {
		t.Fatalf("modelA 成功后应解除冷却，实际 %v", u)
	}
	if u := p.ModelCooledUntil("u1", "modelB"); u.IsZero() {
		t.Fatal("modelB 的冷却被误清——模型隔离失效")
	}

	// 反例：账号级 NoteSuccess（无模型参数）仍清全部，保持旧语义。
	p.NoteSuccess("u1")
	if u := p.ModelCooledUntil("u1", "modelB"); !u.IsZero() {
		t.Fatalf("账号级 NoteSuccess 应清全部模型冷却，实际 modelB=%v", u)
	}
}

// 网关冷却只延长不缩短：同一账号上并发请求时，12h 的 plan 硬冷却会被随后到达的一次 60s
// 软冷却（429）改写成 60s —— 号提前回池被再选中，重复打 1005/429，面板原因也被改写。
// 四种失败路径（plan/breaker/degrade/soft）都直接写 e.until，所以判据必须收在一处。
func TestCooldownNeverShortens(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.CooldownPlan("u1")
	st, _ := p.Status("u1")
	if !st.Cooling || time.Until(st.Until) < 11*time.Hour || st.Reason != "plan 权益不足" {
		t.Fatalf("plan 冷却没生效: %+v", st)
	}
	p.CooldownSoft("u1", "429 rate limit")
	st, _ = p.Status("u1")
	if time.Until(st.Until) < 11*time.Hour || st.Reason != "plan 权益不足" {
		t.Fatalf("plan 硬冷却被软冷却缩短/改写: %+v", st)
	}
	p.NoteError("u1")
	p.NoteError("u1")
	p.NoteError("u1") // 达阈值 → breaker 冷却（10m）
	st, _ = p.Status("u1")
	if time.Until(st.Until) < 11*time.Hour {
		t.Fatalf("熔断冷却缩短了 plan 硬冷却: %+v", st)
	}
}

// expiring_soon 清空 = 禁用分桶：配置层把空串解析成 0（注释写明 0 = 禁用），Default() 保证
// 「键缺席」是 168h，所以传进 ApplyLimits 的 0 只可能是显式禁用——不能当「没填」跳过。
func TestApplyLimitsExpiringSoonZeroDisables(t *testing.T) {
	p := New("")
	if p.Limits().ExpiringSoon <= 0 {
		t.Fatalf("默认应为 168h: %v", p.Limits().ExpiringSoon)
	}
	p.ApplyLimits(Limits{ExpiringSoon: 0})
	if got := p.Limits().ExpiringSoon; got != 0 {
		t.Fatalf("显式 0 未生效，仍为 %v（面板说保存成功、行为没变）", got)
	}
}

// NoteSuccess 清的四个计数都持久化在 state.json：清了不落盘，崩在下次落盘前就会带着虚高
// 的退避档位回来（下次一次 429 直接跳高档位）。
func TestNoteSuccessPersistsReset(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "state.json")
	p := New(fp)
	p.Add(&auth.Auth{UID: "u1"})
	p.NoteDegrade("u1") // 降权计数 1（< 阈值 5）→ 只累计并落盘，不进冷却
	p.NoteSuccess("u1")
	if st, _ := p.Status("u1"); st.Degraded != 0 {
		t.Fatalf("内存里没清: %+v", st)
	}
	// 直接看重载后的持久值：Pick() 那条路会被 Add 重建状态，验不到盘上的数。
	p2 := New(fp)
	p2.Add(&auth.Auth{UID: "u1"}) // Add 对已存在的 uid 只挂回 auth，计数保留
	st, ok := p2.Status("u1")
	if !ok {
		t.Fatal("state 未加载")
	}
	if st.Degraded != 0 {
		t.Fatalf("NoteSuccess 没落盘：重启后仍带虚高退避档位 degrade_count=%d", st.Degraded)
	}
}

func TestList(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1", Nickname: "nick1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.SetCredits("u1", 42)
	p.Cooldown("u2", CoolSoft, time.Minute, "429")
	list := p.List()
	if len(list) != 2 {
		t.Fatalf("list=%d", len(list))
	}
	var s1, s2 Status
	for _, s := range list {
		if s.UID == "u1" {
			s1 = s
		}
		if s.UID == "u2" {
			s2 = s
		}
	}
	if s1.Credits != 42 || s1.Nickname != "nick1" || s1.Disabled || s1.Cooling {
		t.Errorf("s1=%+v", s1)
	}
	if !s2.Cooling || s2.Reason != "429" {
		t.Errorf("s2=%+v", s2)
	}
}

func TestClearCooldownAndRemove(t *testing.T) {
	p := New(filepath.Join(t.TempDir(), "state.json"))
	p.Add(&auth.Auth{UID: "u1", Nickname: "n"})
	p.Cooldown("u1", CoolSoft, time.Hour, "429")
	if ok, err := p.ClearCooldown("u1"); !ok || err != nil {
		t.Fatal("clear")
	}
	st, _ := p.Status("u1")
	if st.Cooling || st.Reason != "" {
		t.Fatalf("%+v", st)
	}
	p.Disable("u1", "nope")
	if ok, _ := p.ClearCooldown("u1"); ok {
		t.Fatal("disabled account must stay disabled")
	}
	if _, ok, err := p.Remove("u1"); !ok || err != nil {
		t.Fatal("remove")
	}
	if _, ok := p.Status("u1"); ok {
		t.Fatal("u1 still present")
	}
	if _, ok, _ := p.Remove("missing"); ok {
		t.Fatal("missing uid removed")
	}
}

func TestSyncToDirRemovesMissing(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.SyncToDir([]*auth.Auth{{UID: "u2"}})
	if p.Pick() == nil || p.Pick().UID != "u2" {
		t.Fatal("u1 should be removed")
	}
	if _, ok := p.Status("u1"); ok {
		t.Fatal("u1 should not exist")
	}
}

func TestCooldownCheckin(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.CooldownCheckin("u1", 5*time.Minute, "congested")
	st, _ := p.Status("u1")
	if !st.CheckinCooling || st.CheckinReason != "congested" {
		t.Fatalf("want checkin cooling, got %+v", st)
	}
	// 签到接口拥塞不代表对话额度不可用，绝不能把账号踢出代理选号。
	if st.Cooling {
		t.Fatalf("签到冷却不得影响网关选号: %+v", st)
	}
}

// 签到冷却不得覆盖更长的网关冷却，也不得被更短的签到冷却缩短。
func TestCooldownCheckinDoesNotTouchGatewayCooldown(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Cooldown("u1", CoolPlan, 12*time.Hour, "plan limit")
	p.CooldownCheckin("u1", time.Minute, "congested")

	st, _ := p.Status("u1")
	if st.Reason != "plan limit" || time.Until(st.Until) < 11*time.Hour {
		t.Fatalf("网关冷却被改动: %+v", st)
	}
	if !st.CheckinCooling || st.CheckinReason != "congested" {
		t.Fatalf("签到冷却未生效: %+v", st)
	}
}

// 已在签到冷却中的账号，更短的签到冷却不得把它缩短。
func TestCooldownCheckinDoesNotShorten(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.CooldownCheckin("u1", 10*time.Minute, "first")
	p.CooldownCheckin("u1", time.Minute, "second")
	st, _ := p.Status("u1")
	if st.CheckinReason != "first" || time.Until(st.CheckinUntil) < 9*time.Minute {
		t.Fatalf("签到冷却被缩短: %+v", st)
	}
}

// 签到成功要清掉签到冷却。
func TestClearCheckinCooldown(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.CooldownCheckin("u1", 5*time.Minute, "congested")
	p.ClearCheckinCooldown("u1")
	st, _ := p.Status("u1")
	if st.CheckinCooling {
		t.Fatalf("签到冷却未清除: %+v", st)
	}
}

// 禁用账号不参与签到冷却。
func TestCooldownCheckinSkipsDisabled(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Disable("u1", "session dead")
	p.CooldownCheckin("u1", time.Minute, "congested")
	st, _ := p.Status("u1")
	if st.CheckinCooling {
		t.Fatalf("disabled account must not be cooled: %+v", st)
	}
}

// 「积分」列的分母要能扛住重启，且不被只改剩余值的 SetCredits 冲掉。
func TestCreditsTotalPersists(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "state.json")
	p := New(fp)
	p.Add(&auth.Auth{UID: "u1"})
	p.SetCreditsExpire("u1", 4940, 4941, 0)

	p2 := New(fp)
	p2.Add(&auth.Auth{UID: "u1"})
	if st, _ := p2.Status("u1"); st.Credits != 4940 || st.CreditsTotal != 4941 {
		t.Fatalf("重启读回 %d/%d，期望 4940/4941", st.Credits, st.CreditsTotal)
	}
	p2.SetCredits("u1", 4000) // 只改剩余
	if st, _ := p2.Status("u1"); st.Credits != 4000 || st.CreditsTotal != 4941 {
		t.Fatalf("SetCredits 后 %d/%d，分母不该变", st.Credits, st.CreditsTotal)
	}
}

// CooldownPlan 读 p.lim.PlanCooldown 必须在锁内：早期写成 p.Cooldown(uid, CoolPlan,
// p.lim.PlanCooldown, …) 时实参在进锁前求值，与 ApplyLimits 的整结构体写入（面板热改
// 配置）并发就是数据竞争 —— -race 会直接报警（这条用例就是给它准备的）。
func TestCooldownPlanConcurrentWithApplyLimits(t *testing.T) {
	p := New(filepath.Join(t.TempDir(), "state.json"))
	p.Add(&auth.Auth{UID: "u1"})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 2000; i++ {
			p.ApplyLimits(Limits{MaxInFlight: 1 + i%3, PlanCooldown: time.Duration(i+1) * time.Minute})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 2000; i++ {
			p.CooldownPlan("u1")
		}
	}()
	wg.Wait()

	if st, ok := p.Status("u1"); !ok || st.Reason != "plan 权益不足" {
		t.Fatalf("硬冷却没落上: %+v ok=%v", st, ok)
	}
}

// AcquireIfHealthyModel 是**会话粘性专用入口**，不走 pickLocked。
// 它必须自己检查日上限，否则粘住的会话会无限命中同一个号，
// 日上限形同虚设（2026-12-07 实测：上限 600 的池子出现 2485 次/天的号）。
func TestAcquireIfHealthyModelRespectsDailyCap(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.ApplyLimits(Limits{DailyReqCap: 2, ExpiringSoon: 168 * time.Hour})

	for i := 0; i < 2; i++ {
		a, ok := p.AcquireIfHealthyModel("u1", "m")
		if !ok || a == nil {
			t.Fatalf("第 %d 次应能取到号", i+1)
		}
		p.Release("u1")
	}
	// 第 3 次：日计数已到 2，必须拒绝
	if a, ok := p.AcquireIfHealthyModel("u1", "m"); ok || a != nil {
		t.Fatalf("日上限已到，不该再放出账号（拿到 %v）", a)
	}
	// 反例：pickLocked 这条路本来就挡（对照组，防止上面是因为别的原因才失败）
	if a := p.Pick(); a != nil {
		t.Fatalf("选号路径也不该给出已到日上限的号")
	}
}
