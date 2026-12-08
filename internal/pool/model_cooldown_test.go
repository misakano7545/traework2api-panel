package pool

import (
	"testing"
	"time"

	"traework2api/internal/auth"
)

// newTestPool 两个号的干净池（统一入口，避免每个测试各抄一遍）。
func newTestPool(uids ...string) *Pool {
	p := New("")
	for _, u := range uids {
		p.Add(&auth.Auth{UID: u, AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
		p.SetCredits(u, 1000)
	}
	return p
}

// TestModelCooldownDoesNotBlockOtherModels —— A 的正面断言。
//
// 上游 429 是账号×模型维度：m1 被限流后，同一个号跑 m2 必须仍然可选。
// 这是本次改动的全部理由，所以必须直接测「同号换模型还能用」。
func TestModelCooldownDoesNotBlockOtherModels(t *testing.T) {
	p := newTestPool("u1")
	p.CooldownSoftModel("u1", "m1", "429 rate limit")

	// 同一模型：应被挡
	for i := 0; i < 10; i++ {
		if a := p.PickModelExcluding("", "m1", nil); a != nil {
			t.Fatalf("m1 已被限流却仍选中: %+v", a)
		}
	}
	// 换模型：必须放行（放行面反证，缺了这条就等于把守卫写成恒挡）
	a := p.PickModelExcluding("", "m2", nil)
	if a == nil || a.UID != "u1" {
		t.Fatalf("m2 未被限流却选不中: %+v", a)
	}
	p.Release("u1")
}

// TestModelCooldownDoesNotTouchAccountUntil —— 模型冷却不得写成账号级冷却。
//
// 旧实现写 entry.until，所以「换个模型」失败；这条断言防止回退。
func TestModelCooldownDoesNotTouchAccountUntil(t *testing.T) {
	p := newTestPool("u1")
	p.CooldownSoftModel("u1", "m1", "429")
	st, ok := p.Status("u1")
	if !ok {
		t.Fatal("Status 应存在")
	}
	if st.Cooling {
		t.Fatal("模型级限流把账号整体置为 cooling 了（应只影响该模型）")
	}
	if got := p.ModelCooledUntil("u1", "m1"); got.IsZero() {
		t.Fatal("m1 的冷却截止时刻应被记录")
	}
	if got := p.ModelCooledUntil("u1", "m2"); !got.IsZero() {
		t.Fatalf("m2 不该有冷却记录，得到 %v", got)
	}
}

// TestCooldownSoftStillBlocksWholeAccount —— 账号级入口的行为必须原样保留。
//
// CooldownSoft 是「上游没告诉我们模型」时的兜底，它仍然要挡全部模型；
// 否则本次改动会把一条老的保护顺手拆掉。
func TestCooldownSoftStillBlocksWholeAccount(t *testing.T) {
	p := newTestPool("u1")
	p.CooldownSoft("u1", "429 no model")

	for _, m := range []string{"m1", "m2", ""} {
		if a := p.PickModelExcluding("", m, nil); a != nil {
			t.Fatalf("账号级冷却下 model=%q 仍被选中", m)
		}
	}
}

// TestModelCooldownExpires —— 冷却到点后自动恢复（不靠外部清理）。
func TestModelCooldownExpires(t *testing.T) {
	p := newTestPool("u1")
	p.ApplyLimits(Limits{SoftCooldown: 20 * time.Millisecond, SoftCooldownMax: 20 * time.Millisecond})
	p.CooldownSoftModel("u1", "m1", "429")

	if a := p.PickModelExcluding("", "m1", nil); a != nil {
		t.Fatal("冷却期内不该选中")
	}
	time.Sleep(40 * time.Millisecond)
	a := p.PickModelExcluding("", "m1", nil)
	if a == nil {
		t.Fatal("冷却到期后应恢复可选")
	}
	p.Release("u1")
}

// TestModelStreakIsPerModel —— 退避档位按模型各自累计。
//
// 若复用账号级 softStreak，m1 连吃两次 429 会把 m2 的下一次冷却直接抬到高档位，
// 等于一个坏模型拖慢所有模型。这条断言把两套计数钉开。
func TestModelStreakIsPerModel(t *testing.T) {
	p := newTestPool("u1")
	p.ApplyLimits(Limits{SoftCooldown: 10 * time.Minute, SoftCooldownMax: 2 * time.Hour})

	p.CooldownSoftModel("u1", "m1", "429")
	first := p.ModelCooledUntil("u1", "m1")
	p.CooldownSoftModel("u1", "m1", "429")
	second := p.ModelCooledUntil("u1", "m1")
	if !second.After(first) {
		t.Fatal("同模型连续 429 应指数退避（第二次冷却更晚结束）")
	}

	// m2 的第一次：时长应与 m1 的**第一次**一致，而不是被 m1 的 streak 抬高。
	p.CooldownSoftModel("u1", "m2", "429")
	m2 := p.ModelCooledUntil("u1", "m2")
	d1 := first.Sub(time.Now())
	d2 := m2.Sub(time.Now())
	if d2 > d1+2*time.Second {
		t.Fatalf("m2 首冷却 %v 明显长于 m1 首冷却 %v（档位串味）", d2, d1)
	}
}

// TestNoteSuccessClearsModelCooldown —— 成功后清掉模型冷却，别把该模型饿死。
func TestNoteSuccessClearsModelCooldown(t *testing.T) {
	p := newTestPool("u1")
	p.CooldownSoftModel("u1", "m1", "429")
	p.NoteSuccess("u1")
	if got := p.ModelCooledUntil("u1", "m1"); !got.IsZero() {
		t.Fatalf("成功后仍留有冷却: %v", got)
	}
}

// TestAcquireIfHealthyModelRespectsCooldown —— 会话粘性路径不能绕过模型冷却。
//
// 这是 codex 审查时点名的漏点：只改 Pick 而不管 sticky，粘住的号会无视模型冷却。
func TestAcquireIfHealthyModelRespectsCooldown(t *testing.T) {
	p := newTestPool("u1")
	p.CooldownSoftModel("u1", "m1", "429")

	if _, ok := p.AcquireIfHealthyModel("u1", "m1"); ok {
		t.Fatal("sticky 路径绕过了模型冷却")
	}
	if _, ok := p.AcquireIfHealthyModel("u1", "m2"); !ok {
		t.Fatal("m2 无冷却，sticky 应命中")
	}
	p.Release("u1")
}

// TestModelCooldownPersists —— 重启后不该忘记「这个模型刚被限流」。
func TestModelCooldownPersists(t *testing.T) {
	dir := t.TempDir()
	fp := dir + "/state.json"
	p := New(fp)
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.SetCredits("u1", 1000)
	p.CooldownSoftModel("u1", "m1", "429")

	p2 := New(fp)
	if got := p2.ModelCooledUntil("u1", "m1"); got.IsZero() {
		t.Fatal("模型冷却未持久化，重启后丢失")
	}
	// 持久化后仍应挡住该模型
	if a := p2.PickModelExcluding("", "m1", nil); a != nil {
		t.Fatal("重启后 m1 冷却失效")
	}
}
