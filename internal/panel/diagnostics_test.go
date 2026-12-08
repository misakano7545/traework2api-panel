package panel

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
)

// 账号诊断端点（方案 B 第三段）：三态必须分明——
//
//	① 没这个号 → 404（运维据此判断「uid 打错了」）
//	② 有这个号但没任何冷却 → 200 + fail_ladders:[]（不是 null，也不是 404）
//	③ 有冷却 → 200 + 按 until 升序的数组
//
// 再钉一条：**纯读**。诊断不许改冷却，也不许让「看诊断」把号的冷却状态动了。
func diagPanel(t *testing.T) (*Panel, *pool.Pool) {
	t.Helper()
	pl := pool.New("")
	pl.SetFailLadder(true) // 三族阶梯默认关闭，诊断测试要它开着才有东西可看
	p := New(Config{Pool: pl, APIKey: opsKey, AuthDir: t.TempDir()})
	return p, pl
}

func getDiag(t *testing.T, p *Panel, uid string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/panel/api/accounts/"+uid+"/diagnostics", nil)
	req.Header.Set("Authorization", "Bearer "+opsKey)
	p.ServeHTTP(rec, req)
	return rec
}

type diagResp struct {
	OK  bool   `json:"ok"`
	UID string `json:"uid"`
	// AccountCool 账号级冷却（entry.until）。**不能**只靠 fail_ladders 判「有没有冷却」：
	// fail_ladder=false 的旧退避、CooldownPlan、NoteSuccess 后的残留 until 都不进阶梯表。
	AccountCool struct {
		Until   string `json:"until"`
		Reason  string `json:"reason"`
		Cooling bool   `json:"cooling"`
	} `json:"account_cool"`
	FailLadders []struct {
		Family string `json:"family"`
		Model  string `json:"model"`
		Tier   int    `json:"tier"`
		Count  int    `json:"count"`
		Until  string `json:"until"`
		Reason string `json:"reason"`
	} `json:"fail_ladders"`
	ModelCool map[string]string `json:"model_cool"`
	Selection struct {
		ManualWeight float64 `json:"manual_weight"`
		WindowCount  int     `json:"window_count"`
		UnderService float64 `json:"under_service"`
		EMA          float64 `json:"ema"`
		PipelineOn   bool    `json:"pipeline_on"`
	} `json:"selection"`
	Checkin struct {
		Claim   struct{ Until, Reason string } `json:"claim"`
		Status  struct{ Until, Reason string } `json:"status"`
		Pending struct{ Until, Reason string } `json:"pending"`
		Cooling bool                           `json:"cooling"`
	} `json:"checkin"`
	Now string `json:"now"`
}

// TestAccountDiagnosticsNotFound 没这个 uid → 404，且错误体是 JSON（不是 HTML/空）。
func TestAccountDiagnosticsNotFound(t *testing.T) {
	p, _ := diagPanel(t)
	rec := getDiag(t, p, "nosuchuid")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("code=%d want 404, body=%s", rec.Code, rec.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("404 响应不是 JSON: %v (%s)", err, rec.Body)
	}
	if body["error"] == nil && body["message"] == nil {
		t.Errorf("404 缺错误信息: %s", rec.Body)
	}
}

// TestAccountDiagnosticsEmpty 有这个号但没任何冷却/阶梯 → 200 + 空数组。
// 关键：fail_ladders 必须是 []，不能是 null——前端靠这个区分「没冷却」和「接口坏了」。
func TestAccountDiagnosticsEmpty(t *testing.T) {
	p, pl := diagPanel(t)
	pl.Add(&auth.Auth{UID: "u1", Nickname: "甲", AccessToken: "at", ExpiresAt: 9999999999})

	rec := getDiag(t, p, "u1")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	raw := rec.Body.String()
	if !containsJSON(raw, `"fail_ladders":[]`) {
		t.Errorf("无冷却时 fail_ladders 必须是空数组而非 null: %s", raw)
	}
	var got diagResp
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.OK || got.UID != "u1" {
		t.Errorf("ok/uid 不对: %+v", got)
	}
	if len(got.FailLadders) != 0 {
		t.Errorf("不该有阶梯: %+v", got.FailLadders)
	}
	if got.ModelCool == nil {
		t.Error("model_cool 应为 {} 而不是 null")
	}
	if got.Now == "" {
		t.Error("缺 now（前端要按它算倒计时，避免客户端时钟偏差）")
	}
}

// TestAccountDiagnosticsWithLadders 有阶梯 → 按 until 升序 + 族名/档位/原因齐备。
//
// 关键：两族用**不同**冷却时长（degrade 5m、breaker 2h），账号级 until 会被 max 抬到
// 2h；如果诊断偷懒直接复用账号级 until，degrade 的 until 就会变成 2h 而被这里抓住。
func TestAccountDiagnosticsWithLadders(t *testing.T) {
	p, pl := diagPanel(t)
	pl.Add(&auth.Auth{UID: "u1", Nickname: "甲", AccessToken: "at", ExpiresAt: 9999999999})
	pl.ApplyLimits(pool.Limits{
		BreakerThreshold:   3,
		BreakerCooldown:    2 * time.Hour,
		BreakerCooldownMax: 2 * time.Hour,
		DegradeThreshold:   5,
		DegradeCooldown:    5 * time.Minute,
		DegradeCooldownMax: 5 * time.Minute,
	})
	// 先降权（5m 出池），再熔断（2h 出池）：账号级 until 取更长的 breaker。
	for i := 0; i < 5; i++ {
		pl.NoteDegrade("u1")
	}
	degradeAt := time.Now()
	for i := 0; i < 3; i++ {
		pl.NoteError("u1")
	}
	breakerAt := time.Now()

	rec := getDiag(t, p, "u1")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var got diagResp
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	byFam := map[string]struct {
		Tier   int
		Until  time.Time
		Reason string
	}{}
	for _, l := range got.FailLadders {
		u, err := time.Parse(time.RFC3339, l.Until)
		if err != nil {
			t.Fatalf("family=%s until=%q 不是 RFC3339: %v", l.Family, l.Until, err)
		}
		byFam[l.Family] = struct {
			Tier   int
			Until  time.Time
			Reason string
		}{l.Tier, u, l.Reason}
	}
	deg, ok := byFam["degrade"]
	if !ok {
		t.Fatalf("缺 degrade 阶梯: %+v", got.FailLadders)
	}
	brk, ok := byFam["breaker"]
	if !ok {
		t.Fatalf("缺 breaker 阶梯: %+v", got.FailLadders)
	}
	if deg.Tier < 1 || brk.Tier < 1 {
		t.Errorf("tier 应 ≥1: degrade=%d breaker=%d", deg.Tier, brk.Tier)
	}
	if deg.Reason == "" || brk.Reason == "" {
		t.Errorf("reason 不应为空: degrade=%q breaker=%q", deg.Reason, brk.Reason)
	}
	// 按族精确：degrade 的 until 必须是它自己的 +5m，而不是账号级 max(+2h)。
	if d := deg.Until.Sub(degradeAt); d < 4*time.Minute || d > 7*time.Minute {
		t.Errorf("degrade.until 偏离自己的 5m 冷却: %v（被账号级 max 覆盖？）", d)
	}
	if d := brk.Until.Sub(breakerAt); d < 110*time.Minute || d > 125*time.Minute {
		t.Errorf("breaker.until 偏离自己的 2h 冷却: %v", d)
	}
	// 账号级 = max = breaker；且与 degrade 明显不同（证明确实按族分开）。
	acUntil, err := time.Parse(time.RFC3339, got.AccountCool.Until)
	if err != nil {
		t.Fatalf("account_cool.until=%q 不是 RFC3339", got.AccountCool.Until)
	}
	if !acUntil.Equal(brk.Until) {
		t.Errorf("account_cool.until=%v 应等于 breaker.until=%v（max 语义）", acUntil, brk.Until)
	}
	if brk.Until.Sub(deg.Until) < time.Hour {
		t.Errorf("两族 until 差 %v，说明按族值被压平成账号级 max 了", brk.Until.Sub(deg.Until))
	}
	// 升序：相邻两条 until 不得倒序（零值条目排最后，不参与比较）。
	for i := 1; i < len(got.FailLadders); i++ {
		a, b := got.FailLadders[i-1].Until, got.FailLadders[i].Until
		if a != "" && b != "" && a > b {
			t.Errorf("阶梯未按 until 升序: %s > %s", a, b)
		}
	}
}

// TestAccountDiagnosticsIsReadOnly 诊断是观察动作：连读三次，阶梯/冷却原样不变，
// 且 state.json / sidecar **一个字节都不该被写**。
//
// 为什么必须查文件：只比较内存状态时，端点里插一行 p.saveLocked() 照样绿
// （内容没变，但 mtime 变了、落盘副作用真实存在）。这里同时比 hash + mtime + size。
func TestAccountDiagnosticsIsReadOnly(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	pl := pool.New(statePath)
	pl.SetFailLadder(true)
	pl.Add(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999})
	for i := 0; i < 3; i++ {
		pl.NoteError("u1")
	}
	// 前置：两份文件必须都已经存在（否则后面的比对是空对空）。
	files := []string{statePath, pool.SidecarPath(statePath)}
	for _, f := range files {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("前置失败：%s 不存在: %v", f, err)
		}
	}
	p := New(Config{Pool: pl, APIKey: opsKey, AuthDir: t.TempDir()})
	before := snapshotFiles(t, files)
	beforeStatus, _ := pl.Status("u1")

	for i := 0; i < 3; i++ {
		if rec := getDiag(t, p, "u1"); rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次诊断 code=%d", i+1, rec.Code)
		}
	}

	after := snapshotFiles(t, files)
	for _, f := range files {
		if before[f] != after[f] {
			t.Errorf("诊断写了盘：%s\n before=%+v\n after =%+v", f, before[f], after[f])
		}
	}
	afterStatus, _ := pl.Status("u1")
	if !beforeStatus.Until.Equal(afterStatus.Until) || beforeStatus.ErrCount != afterStatus.ErrCount ||
		len(beforeStatus.FailLadders) != len(afterStatus.FailLadders) {
		t.Errorf("诊断改了池状态: until %v→%v errCount %d→%d ladders %d→%d",
			beforeStatus.Until, afterStatus.Until, beforeStatus.ErrCount, afterStatus.ErrCount,
			len(beforeStatus.FailLadders), len(afterStatus.FailLadders))
	}
}

type fileSnap struct {
	Hash string
	Size int64
	Mod  time.Time
}

func snapshotFiles(t *testing.T, paths []string) map[string]fileSnap {
	t.Helper()
	out := make(map[string]fileSnap, len(paths))
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("读 %s: %v", p, err)
		}
		st, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		sum := sha256.Sum256(raw)
		out[p] = fileSnap{Hash: hex.EncodeToString(sum[:]), Size: st.Size(), Mod: st.ModTime()}
	}
	return out
}

// TestAccountDiagnosticsRejectsBadUID uid 含非法字符 → 400（不落到池里查）。
func TestAccountDiagnosticsRejectsBadUID(t *testing.T) {
	p, _ := diagPanel(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/panel/api/accounts/bad%20uid/diagnostics", nil)
	req.Header.Set("Authorization", "Bearer "+opsKey)
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
		t.Errorf("code=%d want 400/404", rec.Code)
	}
}

// TestAccountDiagnosticsP1AFailLadderOff 阶梯关闭时退避只写账号级 e.until（阶梯表恒空）。
// 这是**升级后默认**的路径：只读 fail_ladders 会把「正在冷却」显示成「无冷却」。
func TestAccountDiagnosticsP1AFailLadderOff(t *testing.T) {
	p, pl := diagPanel(t)
	pl.SetFailLadder(false) // 默认值：旧退避路径
	pl.Add(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999})
	for i := 0; i < 3; i++ {
		pl.NoteError("u1") // 达 breaker_threshold=3 → 只写 e.until
	}
	st, _ := pl.Status("u1")
	if !st.Cooling {
		t.Fatalf("前置失败：阶梯关闭时 3 次 NoteError 应已冷却, status=%+v", st)
	}
	var got diagResp
	rec := getDiag(t, p, "u1")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.FailLadders) != 0 {
		t.Fatalf("前置失败：阶梯关闭时 fail_ladders 应为空, 实际 %+v", got.FailLadders)
	}
	if !got.AccountCool.Cooling {
		t.Errorf("P1-A：账号级冷却丢了（诊断说没冷却，实际 until=%v）", st.Until)
	}
	if got.AccountCool.Until == "" || got.AccountCool.Reason == "" {
		t.Errorf("P1-A：account_cool 缺 until/reason: %+v", got.AccountCool)
	}
	assertSameInstant(t, t.Name()+" account_cool.until", got.AccountCool.Until, st.Until)
	t.Logf("实测 %s: account_cool={until:%s reason:%q cooling:%v} fail_ladders=%d",
		"P1-A", got.AccountCool.Until, got.AccountCool.Reason, got.AccountCool.Cooling, len(got.FailLadders))
	if got.AccountCool.Reason != st.Reason {
		t.Errorf("account_cool.reason=%q want %q", got.AccountCool.Reason, st.Reason)
	}
}

// TestAccountDiagnosticsP1BPlanCooldown CooldownPlan（1005 权益不足，12h）只走
// cooldownLocked，从不写阶梯表 —— 也必须能从诊断里看到。
func TestAccountDiagnosticsP1BPlanCooldown(t *testing.T) {
	p, pl := diagPanel(t)
	pl.Add(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999})
	pl.CooldownPlan("u1")

	st, _ := pl.Status("u1")
	if !st.Cooling {
		t.Fatal("前置失败：CooldownPlan 后应冷却")
	}
	var got diagResp
	rec := getDiag(t, p, "u1")
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.FailLadders) != 0 {
		t.Errorf("前置失败：CooldownPlan 不该写阶梯表, 实际 %+v", got.FailLadders)
	}
	if !got.AccountCool.Cooling {
		t.Error("P1-B：plan 12h 冷却在诊断里丢失")
	}
	if got.AccountCool.Reason != "plan 权益不足" {
		t.Errorf("account_cool.reason=%q want plan 权益不足", got.AccountCool.Reason)
	}
	// 12h ± 1m（避免时钟抖动与注入时钟差异）
	assertSameInstant(t, t.Name()+" account_cool.until", got.AccountCool.Until, st.Until)
	t.Logf("实测 %s: account_cool={until:%s reason:%q cooling:%v} fail_ladders=%d",
		"P1-B", got.AccountCool.Until, got.AccountCool.Reason, got.AccountCool.Cooling, len(got.FailLadders))
}

// TestAccountDiagnosticsP1CNoteSuccessResidualUntil NoteSuccess 清空阶梯表但**不清**
// e.until：号仍被 Pick 挡在未来时刻，诊断必须如实报「冷却中」而不是「无冷却」。
func TestAccountDiagnosticsP1CNoteSuccessResidualUntil(t *testing.T) {
	p, pl := diagPanel(t)
	pl.Add(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999})
	for i := 0; i < 3; i++ {
		pl.NoteError("u1")
	}
	pl.NoteSuccess("u1") // 阶梯清空，until 留着

	st, _ := pl.Status("u1")
	if !st.Cooling {
		t.Skip("当前实现 NoteSuccess 会清 until，此路径不成立")
	}
	var got diagResp
	rec := getDiag(t, p, "u1")
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.FailLadders) != 0 {
		t.Fatalf("前置失败：NoteSuccess 后阶梯应为空, 实际 %+v", got.FailLadders)
	}
	if !got.AccountCool.Cooling {
		t.Error("P1-C：NoteSuccess 后残留 until 仍挡 Pick，诊断却说无冷却")
	}
	assertSameInstant(t, t.Name()+" account_cool.until", got.AccountCool.Until, st.Until)
	t.Logf("实测 %s: account_cool={until:%s reason:%q cooling:%v} fail_ladders=%d",
		"P1-C", got.AccountCool.Until, got.AccountCool.Reason, got.AccountCool.Cooling, len(got.FailLadders))
}

// TestAccountDiagnosticsExpiredAccountCoolShowsNotCooling 已过期的残留 until 必须
// cooling=false（前端据此显示「已到期」），不能一直说「冷却中」。
func TestAccountDiagnosticsExpiredAccountCoolShowsNotCooling(t *testing.T) {
	p, pl := diagPanel(t)
	pl.Add(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999})
	// 公开入口造一个已过期的 until：setCooldownLocked 只拒绝「早于当前 until」的写入，
	// 对零值接受任意未来/过去时刻，因此负时长能落下过去的 until（真实场景是
	// NoteSuccess 之后时间流逝过的残留）。
	pl.Cooldown("u1", pool.CoolPlan, -time.Hour, "expired-residual")

	var got diagResp
	rec := getDiag(t, p, "u1")
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.AccountCool.Cooling {
		t.Errorf("已过期的 until 不该报冷却中: %+v", got.AccountCool)
	}
	if got.AccountCool.Until == "" {
		t.Error("过期残留 until 仍应回传（前端要显示「已到期」而不是留空）")
	}
}

// TestAccountDiagnosticsRequiresKey 新端点必须和别的面板接口一样吃鉴权（否则越权读冷却）。
func TestAccountDiagnosticsRequiresKey(t *testing.T) {
	p, pl := diagPanel(t)
	pl.Add(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999})
	for _, hdr := range []string{"", "Bearer wrong-key"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/panel/api/accounts/u1/diagnostics", nil)
		if hdr != "" {
			req.Header.Set("Authorization", hdr)
		}
		p.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("Authorization=%q code=%d want 401", hdr, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "fail_ladders") {
			t.Errorf("401 响应不该带数据: %s", rec.Body)
		}
	}
}

// assertSameInstant 比较 JSON 里的时间串与池内 time.Time 是否同一时刻。
// 不能直接比字符串：Go 序列化带本地时区偏移（+08:00），UTC().Format 出的是 Z。
func assertSameInstant(t *testing.T, what, raw string, want time.Time) {
	t.Helper()
	if raw == "" {
		t.Errorf("%s 为空，want %v", what, want)
		return
	}
	got, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		t.Errorf("%s=%q 不是 RFC3339: %v", what, raw, err)
		return
	}
	if !got.Equal(want) {
		t.Errorf("%s=%v want %v", what, got, want)
	}
}

// containsJSON 判断响应体里是否有精确的 JSON 片段（避免再写一遍正则）。
func containsJSON(body, frag string) bool {
	return strings.Contains(body, frag)
}
