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

// 人工权重端点（方案 C 的 manual 表）：面板唯一入口。
//
// 两面都要钉住：
//   - 该拦的：无鉴权 401、管线关闭 409、负值/非数值 400、不存在的号 404；
//   - 该放行的：正常值落表并被 overview 回读、超上限夹到 100 而不是报错、0 = 取消。
func TestAccountWeightEndpoint(t *testing.T) {
	newP := func(pipeline bool) *Panel {
		pl := pool.New("")
		pl.Add(&auth.Auth{UID: "u1", Nickname: "甲"})
		pl.Add(&auth.Auth{UID: "u2", Nickname: "乙"})
		pl.SetSelectionPipeline(pipeline)
		return New(Config{Pool: pl, AuthDir: t.TempDir(), APIKey: opsKey, Version: "test"})
	}

	t.Run("无鉴权拦下", func(t *testing.T) {
		p := newP(true)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
			"/panel/api/accounts/u1/weight", strings.NewReader(`{"weight":2}`)))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("没鉴权也放行: code=%d body=%s", rec.Code, rec.Body)
		}
	})

	t.Run("管线关闭拒绝写入", func(t *testing.T) {
		p := newP(false)
		rec := doOps(t, p, http.MethodPost, "/panel/api/accounts/u1/weight", `{"weight":2}`)
		if rec.Code != http.StatusConflict {
			t.Fatalf("管线关闭应 409（写了不生效），got code=%d body=%s", rec.Code, rec.Body)
		}
		if got := p.cfg.Pool.ManualWeight("u1"); got != 0 {
			t.Fatalf("管线关闭时不该落表，got %v", got)
		}
	})

	t.Run("非法值拦下", func(t *testing.T) {
		p := newP(true)
		for _, body := range []string{
			`{"weight":-1}`, `{"weight":"abc"}`, `{"weight":{}}`, `{}`, `[]`,
			`{"weight":1e999}`, // 溢出成 +Inf
			// JSON 字符串数字：json.Number 会把它当数字收下（"5" → 5），
			// 与「只收 JSON number」的口径不符，必须 400。
			`{"weight":"5"}`, `{"weight":"2.5"}`, `{"weight":" 5"}`,
			// 布尔 / null 也不是数字，不能靠零值静默通过。
			`{"weight":true}`, `{"weight":false}`, `{"weight":null}`,
		} {
			rec := doOps(t, p, http.MethodPost, "/panel/api/accounts/u1/weight", body)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("body=%s 应 400，got code=%d resp=%s", body, rec.Code, rec.Body)
			}
		}
		if got := p.cfg.Pool.ManualWeight("u1"); got != 0 {
			t.Fatalf("非法值不该落表，got %v", got)
		}
	})

	t.Run("不存在的号 404", func(t *testing.T) {
		p := newP(true)
		rec := doOps(t, p, http.MethodPost, "/panel/api/accounts/nope/weight", `{"weight":2}`)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("got code=%d body=%s", rec.Code, rec.Body)
		}
	})

	t.Run("正常值放行并回显", func(t *testing.T) {
		p := newP(true)
		rec := doOps(t, p, http.MethodPost, "/panel/api/accounts/u1/weight", `{"weight":2.5}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("got code=%d body=%s", rec.Code, rec.Body)
		}
		var got map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got["ok"] != true || got["manual_weight"] != 2.5 {
			t.Fatalf("响应不对: %v", got)
		}
		if w := p.cfg.Pool.ManualWeight("u1"); w != 2.5 {
			t.Fatalf("池里没落值: %v", w)
		}

		// overview 必须能读到（否则面板显示的和实际生效的是两回事）。
		ov := doOps(t, p, http.MethodGet, "/panel/api/overview", "")
		if ov.Code != http.StatusOK {
			t.Fatalf("overview code=%d", ov.Code)
		}
		var body struct {
			PipelineEnabled bool `json:"pipeline_enabled"`
			Accounts        []struct {
				UID          string  `json:"uid"`
				ManualWeight float64 `json:"manual_weight"`
			} `json:"accounts"`
		}
		if err := json.Unmarshal(ov.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if !body.PipelineEnabled {
			t.Error("overview.pipeline_enabled 应为 true")
		}
		found := false
		for _, a := range body.Accounts {
			if a.UID == "u1" {
				found = true
				if a.ManualWeight != 2.5 {
					t.Errorf("overview 回读的 manual_weight=%v，期望 2.5", a.ManualWeight)
				}
			}
		}
		if !found {
			t.Fatal("overview 里没有 u1")
		}
	})

	t.Run("超上限夹取不报错", func(t *testing.T) {
		p := newP(true)
		rec := doOps(t, p, http.MethodPost, "/panel/api/accounts/u1/weight", `{"weight":1e6}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("超上限应夹取而非拒绝，got code=%d body=%s", rec.Code, rec.Body)
		}
		if w := p.cfg.Pool.ManualWeight("u1"); w != 100 {
			t.Fatalf("应夹到 100，got %v", w)
		}
	})

	t.Run("0 取消配置", func(t *testing.T) {
		p := newP(true)
		doOps(t, p, http.MethodPost, "/panel/api/accounts/u1/weight", `{"weight":3}`)
		rec := doOps(t, p, http.MethodPost, "/panel/api/accounts/u1/weight", `{"weight":0}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("got code=%d body=%s", rec.Code, rec.Body)
		}
		if w := p.cfg.Pool.ManualWeight("u1"); w != 0 {
			t.Fatalf("0 应清空，got %v", w)
		}
	})
}

// 管线关闭时 overview 的选号摘要契约（2026-12-08 起）：
//   - window_count / under_service / ema 不带 omitempty → **固定输出 0**（不是省略），
//     前端据此区分「字段存在但为 0」与「旧后端没有这个字段」；
//   - manual_weight 仍 omitempty → 未配置/管线关闭时省略；
//   - pipeline_enabled 为 false。
//
// 这条契约是前端 A4 显示逻辑的输入，改成省略会静默退化，所以测试钉死。
func TestOverviewSelectionOmittedWhenPipelineOff(t *testing.T) {
	pl := pool.New("")
	pl.Add(&auth.Auth{UID: "u1", Nickname: "甲"})
	p := New(Config{Pool: pl, AuthDir: t.TempDir(), APIKey: opsKey})
	rec := doOps(t, p, http.MethodGet, "/panel/api/overview", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d", rec.Code)
	}
	var body struct {
		PipelineEnabled *bool `json:"pipeline_enabled"`
		Accounts        []struct {
			ManualWeight *float64 `json:"manual_weight"`
			WindowCount  *int     `json:"window_count"`
			UnderService *float64 `json:"under_service"`
			EMA          *float64 `json:"ema"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	// 结构体指针断言：区分「字段缺失」与「字段为 0」，也避免 strings.Contains
	// 把 `"under_service":0.5` 当成 `"under_service":0` 的子串假绿。
	if body.PipelineEnabled == nil || *body.PipelineEnabled {
		t.Fatalf("管线关闭时 pipeline_enabled 必须显式为 false: %+v", body.PipelineEnabled)
	}
	if len(body.Accounts) != 1 {
		t.Fatalf("期望 1 个账号，got %d", len(body.Accounts))
	}
	a := body.Accounts[0]
	if a.ManualWeight != nil {
		t.Fatalf("管线关闭时 manual_weight 应省略，got %v", *a.ManualWeight)
	}
	if a.WindowCount == nil || *a.WindowCount != 0 {
		t.Fatalf("管线关闭时 window_count 必须存在且为 0: %+v", a.WindowCount)
	}
	if a.UnderService == nil || *a.UnderService != 0 {
		t.Fatalf("管线关闭时 under_service 必须存在且为 0: %+v", a.UnderService)
	}
	if a.EMA == nil || *a.EMA != 0 {
		t.Fatalf("管线关闭时 ema 必须存在且为 0: %+v", a.EMA)
	}
}

// 管线开启但该号尚未被选过（EMA 未观测）：三字段仍输出 0，
// 前端必须显示「—」而不是「0.000（越小越优先）」——因为 under_service 恒 >0。
func TestOverviewSelectionZeroWhenUnobserved(t *testing.T) {
	pl := pool.New("")
	pl.Add(&auth.Auth{UID: "u1", Nickname: "甲"})
	pl.SetSelectionPipeline(true)
	p := New(Config{Pool: pl, AuthDir: t.TempDir(), APIKey: opsKey})
	rec := doOps(t, p, http.MethodGet, "/panel/api/overview", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d", rec.Code)
	}
	var body struct {
		Accounts []struct {
			UID          string   `json:"uid"`
			WindowCount  *int     `json:"window_count"`
			UnderService *float64 `json:"under_service"`
			EMA          *float64 `json:"ema"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Accounts) != 1 {
		t.Fatalf("期望 1 个账号，got %d", len(body.Accounts))
	}
	a := body.Accounts[0]
	// 用指针接：区分「字段缺失」与「字段为 0」，前者会让前端判 != null 失败。
	if a.WindowCount == nil || a.UnderService == nil || a.EMA == nil {
		t.Fatalf("三字段必须存在（不带 omitempty）: %+v", a)
	}
	if *a.WindowCount != 0 || *a.UnderService != 0 || *a.EMA != 0 {
		t.Fatalf("未观测时三字段应为 0，got %+v", a)
	}
}
