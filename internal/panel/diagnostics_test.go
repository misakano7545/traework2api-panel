package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
	OK          bool   `json:"ok"`
	UID         string `json:"uid"`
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
func TestAccountDiagnosticsWithLadders(t *testing.T) {
	p, pl := diagPanel(t)
	pl.Add(&auth.Auth{UID: "u1", Nickname: "甲", AccessToken: "at", ExpiresAt: 9999999999})
	// 熔断族：3 次 5xx 出池一次，进 breaker 阶梯。
	for i := 0; i < 3; i++ {
		pl.NoteError("u1")
	}

	rec := getDiag(t, p, "u1")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var got diagResp
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.FailLadders) == 0 {
		t.Fatalf("应有 breaker 阶梯: %s", rec.Body)
	}
	first := got.FailLadders[0]
	if first.Family != "breaker" {
		t.Errorf("family=%q want breaker", first.Family)
	}
	if first.Tier < 1 {
		t.Errorf("tier=%d 应 ≥1（已出池一次）", first.Tier)
	}
	if first.Until == "" {
		t.Error("该族 until 应有值（诊断要回答「何时恢复」）")
	}
	if first.Reason == "" {
		t.Error("该族 reason 应有值（诊断要回答「为什么出池」）")
	}
	// 升序：相邻两条 until 不得倒序（零值条目排最后，不参与比较）。
	for i := 1; i < len(got.FailLadders); i++ {
		a, b := got.FailLadders[i-1].Until, got.FailLadders[i].Until
		if a != "" && b != "" && a > b {
			t.Errorf("阶梯未按 until 升序: %s > %s", a, b)
		}
	}
}

// TestAccountDiagnosticsIsReadOnly 诊断是观察动作：连读两次，阶梯/冷却原样不变。
// （若端点误触发清冷却或重算，这里会看到 tier/until 变化。）
func TestAccountDiagnosticsIsReadOnly(t *testing.T) {
	p, pl := diagPanel(t)
	pl.Add(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999})
	for i := 0; i < 3; i++ {
		pl.NoteError("u1")
	}
	before, _ := pl.Status("u1")

	r1 := getDiag(t, p, "u1")
	r2 := getDiag(t, p, "u1")
	if r1.Code != 200 || r2.Code != 200 {
		t.Fatalf("code=%d/%d", r1.Code, r2.Code)
	}
	var d1, d2 diagResp
	_ = json.Unmarshal(r1.Body.Bytes(), &d1)
	_ = json.Unmarshal(r2.Body.Bytes(), &d2)
	if len(d1.FailLadders) != len(d2.FailLadders) {
		t.Fatalf("两次诊断条数不同（读动作改了状态）: %d vs %d", len(d1.FailLadders), len(d2.FailLadders))
	}
	for i := range d1.FailLadders {
		if d1.FailLadders[i].Until != d2.FailLadders[i].Until ||
			d1.FailLadders[i].Tier != d2.FailLadders[i].Tier {
			t.Errorf("第 %d 条阶梯在两次读取间变了: %+v → %+v", i, d1.FailLadders[i], d2.FailLadders[i])
		}
	}
	after, _ := pl.Status("u1")
	if !before.Until.Equal(after.Until) || before.ErrCount != after.ErrCount {
		t.Errorf("诊断改了池状态: until %v→%v errCount %d→%d",
			before.Until, after.Until, before.ErrCount, after.ErrCount)
	}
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

// containsJSON 判断响应体里是否有精确的 JSON 片段（避免再写一遍正则）。
func containsJSON(body, frag string) bool {
	return strings.Contains(body, frag)
}
