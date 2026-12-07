package panel

import (
	"encoding/json"
	"net/http"
	"testing"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
)

// 压力条（overview.pressure）的契约：形状固定、上限取当前 Limits、模型明细只列
// 有在途或有等待的项。前端按这几个键名读，改名/漏字段就是静默失效。
func TestOverviewPressureShape(t *testing.T) {
	pl := pool.New("")
	pl.Add(&auth.Auth{UID: "u1", Nickname: "甲"})
	pl.ApplyLimits(pool.Limits{GlobalMaxInFlight: 36, QueueCap: 64, ModelMaxInFlight: 2})
	p := New(Config{Pool: pl, AuthDir: t.TempDir(), APIKey: opsKey, Version: "test"})

	rec := doOps(t, p, http.MethodGet, "/panel/api/overview", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var body struct {
		Pressure struct {
			GlobalInFlight int `json:"global_in_flight"`
			GlobalMax      int `json:"global_max"`
			QueueLen       int `json:"queue_len"`
			QueueCap       int `json:"queue_cap"`
			Models         []struct {
				Model    string `json:"model"`
				InFlight int    `json:"in_flight"`
				Max      int    `json:"max"`
				Waiting  int    `json:"waiting"`
			} `json:"models"`
		} `json:"pressure"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	pr := body.Pressure
	// 空闲池：0 必须在场（omitempty 会把它们抹掉，前端就分不清「0」和「没这个字段」）。
	if pr.GlobalInFlight != 0 || pr.QueueLen != 0 {
		t.Fatalf("空闲池应全 0，got %+v", pr)
	}
	if pr.GlobalMax != 36 || pr.QueueCap != 64 {
		t.Fatalf("上限应取当前 Limits（热改即时生效），got max=%d cap=%d", pr.GlobalMax, pr.QueueCap)
	}
	if pr.Models == nil {
		t.Fatal("models 必须是 []（不是 null），否则前端 Array.isArray 判假")
	}
	if len(pr.Models) != 0 {
		t.Fatalf("空闲池不该列模型，got %+v", pr.Models)
	}

	// 热改上限：下一轮必须立即反映，不用重启。
	pl.ApplyLimits(pool.Limits{GlobalMaxInFlight: 12, QueueCap: 8})
	rec = doOps(t, p, http.MethodGet, "/panel/api/overview", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Pressure.GlobalMax != 12 || body.Pressure.QueueCap != 8 {
		t.Fatalf("热改后未生效：%+v", body.Pressure)
	}
}
