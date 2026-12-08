package pool

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"traework2api/internal/auth"
)

// legacyOnlyState 模拟旧版二进制写出的 state.json：只含旧字段，没有 sidecar 键。
const legacyOnlyState = `{"accounts":{"u1":{"credits":123,"reason":"manual","disabled":true}}}`

// 1) 没有 sidecar 的旧 state.json 必须原样加载，且不凭空创建 sidecar。
func TestSidecarLegacyStateLoadsWithoutFile(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(fp, []byte(legacyOnlyState), 0o600); err != nil {
		t.Fatal(err)
	}
	p := New(fp)
	p.Add(newDTestAuth("u1"))
	st, ok := p.Status("u1")
	if !ok || st.Credits != 123 || !st.Disabled || st.Reason != "manual" {
		t.Fatalf("旧 state 未正确加载: ok=%v st=%+v", ok, st)
	}
	if _, err := os.Stat(SidecarPath(fp)); !os.IsNotExist(err) {
		t.Fatalf("只读旧 state 不该创建 sidecar: %v", err)
	}
}

// 2) 旧版重写 state.json 后，新字段仍在 sidecar 里，新二进制启动能合并回来。
func TestSidecarSurvivesLegacyStateRewrite(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	sp := SidecarPath(fp)

	p := New(fp)
	p.SetFailLadder(true)
	p.ApplyLimits(Limits{BreakerThreshold: 1, BreakerCooldown: 10 * time.Minute, BreakerCooldownMax: time.Hour})
	p.Add(newDTestAuth("u1"))
	p.NoteError("u1")
	p.NoteError("u1") // streak=2

	before, err := os.ReadFile(sp)
	if err != nil {
		t.Fatalf("启用新策略后应写 sidecar: %v", err)
	}
	if st, _ := p.Status("u1"); st.FailLadders[ladderBreaker].Streak != 2 {
		t.Fatalf("前提不成立：阶梯 streak=%+v", st.FailLadders)
	}

	// 旧二进制只认识 state.json：整份重写（新字段全部消失）。
	if err := os.WriteFile(fp, []byte(legacyOnlyState), 0o600); err != nil {
		t.Fatal(err)
	}

	p2 := New(fp)
	p2.SetFailLadder(true)
	p2.ApplyLimits(Limits{BreakerThreshold: 1, BreakerCooldown: 10 * time.Minute, BreakerCooldownMax: time.Hour})
	p2.Add(newDTestAuth("u1"))
	st, ok := p2.Status("u1")
	if !ok {
		t.Fatal("旧版重写后的 state.json 应能加载账号")
	}
	if l, ok := st.FailLadders[ladderBreaker]; !ok || l.Streak != 2 {
		t.Fatalf("旧版重写 state.json 后 sidecar 的阶梯丢了: %+v", st.FailLadders)
	}
	after, err := os.ReadFile(sp)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("仅加载不应改动 sidecar:\nbefore=%s\nafter=%s", before, after)
	}
}

// 3) sidecar 半截/损坏：主状态照常加载，坏文件归档留证，不拖垮启动。
func TestSidecarCorruptDoesNotBreakStateLoad(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	sp := SidecarPath(fp)

	p := New(fp)
	p.SetFailLadder(true)
	p.ApplyLimits(Limits{BreakerThreshold: 1, BreakerCooldown: time.Minute, BreakerCooldownMax: time.Hour})
	p.Add(newDTestAuth("u1"))
	p.NoteError("u1") // 只写一次，确保没有 .bak 可回退

	if err := os.WriteFile(sp, []byte(`{"version":1,"accounts":{"u1":`), 0o600); err != nil {
		t.Fatal(err)
	}

	p2 := New(fp)
	p2.SetFailLadder(true)
	p2.ApplyLimits(Limits{BreakerThreshold: 1, BreakerCooldown: time.Minute, BreakerCooldownMax: time.Hour})
	p2.Add(newDTestAuth("u1"))
	st, ok := p2.Status("u1")
	if !ok {
		t.Fatal("sidecar 损坏不该拖垮 state.json 的加载")
	}
	if len(st.FailLadders) != 0 {
		t.Fatalf("坏 sidecar 不得被当成有效状态: %+v", st.FailLadders)
	}
	matches, _ := filepath.Glob(sp + ".corrupt-*")
	if len(matches) != 1 {
		t.Fatalf("坏 sidecar 应归档留证，实得 %v", matches)
	}
	// 后续有新增状态时能从空 sidecar 重新开始。
	p2.NoteError("u1")
	if _, err := os.Stat(sp); err != nil {
		t.Fatalf("归档后应能重新创建 sidecar: %v", err)
	}
}

// 4) 版本不认识：不合并、不覆盖、不改名；新字段回退写 state.json，主状态照常。
func TestSidecarUnknownVersionFailClosed(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	sp := SidecarPath(fp)

	p := New(fp)
	p.SetFailLadder(true)
	p.ApplyLimits(Limits{BreakerThreshold: 1, BreakerCooldown: time.Minute, BreakerCooldownMax: time.Hour})
	p.Add(newDTestAuth("u1"))
	p.NoteError("u1")

	future := []byte(`{"version":99,"accounts":{"u1":{"fail_ladders":{"breaker":{"streak":9}}}}}`)
	if err := os.WriteFile(sp, future, 0o600); err != nil {
		t.Fatal(err)
	}

	p2 := New(fp)
	p2.SetFailLadder(true)
	p2.ApplyLimits(Limits{BreakerThreshold: 1, BreakerCooldown: time.Minute, BreakerCooldownMax: time.Hour})
	p2.Add(newDTestAuth("u1"))
	if st, _ := p2.Status("u1"); len(st.FailLadders) != 0 {
		t.Fatalf("未来版本不得被合并: %+v", st.FailLadders)
	}
	p2.NoteError("u1") // 触发保存：sidecar 不可写 → 新字段回退 state.json

	raw, err := os.ReadFile(sp)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != string(future) {
		t.Fatalf("未知版本 sidecar 被改动:\nwant=%s\ngot=%s", future, raw)
	}
	if matches, _ := filepath.Glob(sp + ".corrupt-*"); len(matches) != 0 {
		t.Fatalf("未知版本不该被当成坏文件归档: %v", matches)
	}
	stateRaw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stateRaw), `"sidecar_fallback"`) {
		t.Fatalf("fail-closed 降级时新字段应写 state.json 的 sidecar_fallback:\n%s", stateRaw)
	}
	var degraded struct {
		Accounts        map[string]stateAccountLegacy  `json:"accounts"`
		SidecarFallback map[string]stateSidecarAccount `json:"sidecar_fallback"`
	}
	if err := json.Unmarshal(stateRaw, &degraded); err != nil {
		t.Fatalf("降级 state.json 不合法: %v", err)
	}
	if degraded.Accounts["u1"].FailLadders != nil || !degraded.Accounts["u1"].ClaimUntil.IsZero() {
		t.Fatalf("降级通道不应把新字段写进账号对象: %+v", degraded.Accounts["u1"])
	}
	if degraded.SidecarFallback["u1"].FailLadders[ladderBreaker] == nil {
		t.Fatalf("降级通道未保留阶梯: %+v", degraded.SidecarFallback)
	}
}

// 5) 账号删除 / 目录扫描：sidecar 条目同步清掉，uid 复用时不能继承旧状态。
func TestSidecarEntriesPrunedOnRemoveAndSync(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")

	seed := func(p *Pool) {
		p.SetFailLadder(true)
		p.ApplyLimits(Limits{BreakerThreshold: 1, BreakerCooldown: time.Minute, BreakerCooldownMax: time.Hour})
		p.Add(newDTestAuth("u1"))
		p.Add(newDTestAuth("u2"))
		p.NoteError("u1")
		p.NoteError("u2")
	}

	p := New(fp)
	seed(p)
	if _, ok, err := p.Remove("u1"); !ok || err != nil {
		t.Fatal("Remove u1 应成功")
	}
	sc := readStateSidecar(SidecarPath(fp))
	if _, ok := sc.Accounts["u1"]; ok {
		t.Fatalf("Remove 后 sidecar 仍残留 u1: %+v", sc.Accounts)
	}
	if _, ok := sc.Accounts["u2"]; !ok {
		t.Fatalf("Remove 不应误删 u2: %+v", sc.Accounts)
	}

	// uid 重新出现：不能继承已删账号的阶梯。
	p2 := New(fp)
	p2.SetFailLadder(true)
	p2.Add(newDTestAuth("u1"))
	if st, _ := p2.Status("u1"); len(st.FailLadders) != 0 {
		t.Fatalf("重新加入的 uid 继承了幽灵阶梯: %+v", st.FailLadders)
	}

	// SyncToDir 的目录扫描是权威：目录里没有的账号，sidecar 也要清掉。
	p3 := New(fp)
	seed(p3)
	p3.SyncToDir([]*auth.Auth{newDTestAuth("u2")})
	sc = readStateSidecar(SidecarPath(fp))
	if _, ok := sc.Accounts["u1"]; ok {
		t.Fatalf("SyncToDir 后 sidecar 仍残留 u1: %+v", sc.Accounts)
	}
	if _, ok := sc.Accounts["u2"]; !ok {
		t.Fatalf("SyncToDir 不应误删 u2: %+v", sc.Accounts)
	}
}

// 6) 开关全关：state.json 与旧版序列化逐字节一致，且不产生 sidecar 文件。
func TestSidecarNotWrittenWhenSwitchesOff(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	p := New(fp)
	p.Add(newDTestAuth("u1"))
	p.SetCredits("u1", 42) // 旧策略路径，只改 credits

	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	// 旧版 stateFile 就是同一组字段；零值 time.Time 本来就会落盘（omitempty 对
	// time.Time 无效），所以这里做真正的逐字节对照，而不是假设这些键不存在。
	want, err := json.MarshalIndent(stateFile{Accounts: map[string]stateAccount{
		"u1": {Credits: 42},
	}}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != string(want) {
		t.Fatalf("开关关闭时 state.json 必须与旧版逐字节一致:\nwant=%s\ngot=%s", want, raw)
	}
	if _, err := os.Stat(SidecarPath(fp)); !os.IsNotExist(err) {
		t.Fatalf("开关关闭时不该创建 sidecar: %v", err)
	}
}

// 7) 迁移：旧 state.json 里已经写进去的新字段，加载后应在下一次保存时搬进 sidecar。
func TestSidecarMigratesLegacyNewFields(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	sp := SidecarPath(fp)
	until := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	legacy := `{"accounts":{"u1":{` +
		`"credits":5,` +
		`"checkin_claim_until":"` + until.Format(time.RFC3339) + `",` +
		`"checkin_claim_reason":"9074",` +
		`"fail_ladders":{"breaker":{"count":1,"streak":2,"last_fail":"` + until.Format(time.RFC3339) + `"}}` +
		`}}}`
	if err := os.WriteFile(fp, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}

	p := New(fp)
	p.SetCheckinDualCooldown(true)
	p.SetFailLadder(true)
	p.Add(newDTestAuth("u1"))
	g, ok := p.CheckinGate("u1", time.Now())
	if !ok || g.ClaimAllowed(time.Now()) {
		t.Fatalf("旧 state.json 的 claim 闸未加载: ok=%v gate=%+v", ok, g)
	}
	if st, _ := p.Status("u1"); st.FailLadders[ladderBreaker].Streak != 2 {
		t.Fatalf("旧 state.json 的阶梯未加载: %+v", st.FailLadders)
	}

	p.SetCredits("u1", 42) // 触发一次保存 → 迁移落 sidecar

	sc := readStateSidecar(sp)
	if sc.Status != sidecarOK {
		t.Fatalf("迁移后 sidecar 应可读: %+v", sc)
	}
	got := sc.Accounts["u1"]
	if got.ClaimReason != "9074" || got.FailLadders[ladderBreaker].Streak != 2 {
		t.Fatalf("迁移字段丢失: %+v", got)
	}
	stateRaw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	// state.json 是旧格式：账号对象里连这些键都不该再出现（不是写零值）。
	if strings.Contains(string(stateRaw), "checkin_claim_until") || strings.Contains(string(stateRaw), "fail_ladders") {
		t.Fatalf("迁移后 state.json 不该再写新字段:\n%s", stateRaw)
	}
	var migrated stateFile
	if err := json.Unmarshal(stateRaw, &migrated); err != nil {
		t.Fatalf("迁移后的 state.json 不合法: %v", err)
	}
	if migrated.Accounts["u1"].Credits != 42 {
		t.Fatalf("迁移不该破坏旧字段: %+v", migrated.Accounts["u1"])
	}
}

// 8) 写盘原子：目录里不残留临时文件。
func TestSidecarWriteLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	p := New(filepath.Join(dir, "state.json"))
	p.SetFailLadder(true)
	p.ApplyLimits(Limits{BreakerThreshold: 1, BreakerCooldown: time.Minute, BreakerCooldownMax: time.Hour})
	p.Add(newDTestAuth("u1"))
	p.NoteError("u1")

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			t.Fatalf("残留临时文件: %s", e.Name())
		}
	}
}

// 9) sidecar 是新增状态的唯一权威：state.json 里残留的旧值不能覆盖它。
func TestSidecarWinsOverStaleStateJSONFields(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")

	p := New(fp)
	p.SetFailLadder(true)
	p.ApplyLimits(Limits{BreakerThreshold: 1, BreakerCooldown: time.Minute, BreakerCooldownMax: time.Hour})
	p.Add(newDTestAuth("u1"))
	p.NoteError("u1") // sidecar: breaker.streak = 1

	// 模拟迁移前遗留的旧 state.json（里面还带着新字段，且值不同）。
	stale := `{"accounts":{"u1":{"credits":0,"fail_ladders":{"breaker":{"count":0,"streak":9}}}}}`
	if err := os.WriteFile(fp, []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}

	p2 := New(fp)
	p2.SetFailLadder(true)
	p2.ApplyLimits(Limits{BreakerThreshold: 1, BreakerCooldown: time.Minute, BreakerCooldownMax: time.Hour})
	p2.Add(newDTestAuth("u1"))
	st, _ := p2.Status("u1")
	if l, ok := st.FailLadders[ladderBreaker]; !ok || l.Streak != 1 {
		t.Fatalf("sidecar 应覆盖 state.json 的旧值，实得 %+v", st.FailLadders)
	}
}

// 10) state.json 丢失（被删/还没建）时，sidecar 里的条目先暂存，账号出现即合并。
func TestSidecarSurvivesMissingStateJSON(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")

	p := New(fp)
	p.SetFailLadder(true)
	p.ApplyLimits(Limits{BreakerThreshold: 1, BreakerCooldown: time.Minute, BreakerCooldownMax: time.Hour})
	p.Add(newDTestAuth("u1"))
	p.NoteError("u1")

	if err := os.Remove(fp); err != nil {
		t.Fatal(err)
	}
	p2 := New(fp) // 首次启动路径：state.json 不存在，sidecar 还在
	p2.SetFailLadder(true)
	p2.ApplyLimits(Limits{BreakerThreshold: 1, BreakerCooldown: time.Minute, BreakerCooldownMax: time.Hour})
	p2.Add(newDTestAuth("u1"))
	st, ok := p2.Status("u1")
	if !ok {
		t.Fatal("Add 后账号应存在")
	}
	if l, ok := st.FailLadders[ladderBreaker]; !ok || l.Streak != 1 {
		t.Fatalf("state.json 缺失时 sidecar 条目应暂存并在 Add 时合并，实得 %+v", st.FailLadders)
	}
	// 下一次保存会重建 state.json，但不该丢掉 sidecar。
	p2.SetCredits("u1", 3)
	if _, err := os.Stat(fp); err != nil {
		t.Fatalf("保存后 state.json 应重建: %v", err)
	}
	sc := readStateSidecar(SidecarPath(fp))
	if sc.Status != sidecarOK || sc.Accounts["u1"].FailLadders[ladderBreaker] == nil {
		t.Fatalf("重建 state.json 后 sidecar 丢了: %+v", sc)
	}
}

// 10) 升级/降级韧性：state.json 里出现本二进制不认识的结构（未来版本的
// sidecar_fallback 形状）时，不能被判成「半截 JSON」改名归档而丢掉整份旧状态。
func TestStateJSONWithUnknownShapeIsNotTreatedAsCorrupt(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	raw := `{"accounts":{"u1":{"credits":9,"disabled":true}},` +
		`"sidecar_fallback":{"u1":{"fail_ladders":"future-shape","extra":[1,2,3]}}}`
	if err := os.WriteFile(fp, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	p := New(fp)
	st, ok := p.Status("u1")
	if !ok {
		t.Fatal("未知结构不该让整份状态被判损坏")
	}
	if st.Credits != 9 || !st.Disabled {
		t.Fatalf("旧字段应正常加载: %+v", st)
	}
	if matches, _ := filepath.Glob(fp + ".corrupt*"); len(matches) != 0 {
		t.Fatalf("不该把文件改名归档: %v", matches)
	}

	// 真正的半截 JSON 仍要判损坏（不能因为放宽口径把截断也放过去）。
	if validStateFile([]byte(`{"accounts":{"u1":{"credits":9}`)) {
		t.Fatal("半截 JSON 必须判不可用")
	}
	if validStateFile([]byte(`{"nope":1}`)) {
		t.Fatal("缺少 accounts 骨架必须判不可用")
	}
}
