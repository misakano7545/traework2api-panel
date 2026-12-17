package billing

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// billServer 起一个假账单接口，按请求次数依次返回 bodies（空则重复最后一个）。
func turnBillServer(t *testing.T, bodies ...string) (*httptest.Server, *int) {
	t.Helper()
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.Header.Get("Authorization") == "" {
			t.Errorf("missing Cloud-IDE-JWT authorization")
		}
		i := hits - 1
		if i >= len(bodies) {
			i = len(bodies) - 1
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(bodies[i]))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func sessionEnvelope(creditsBySource map[string]any, creditsFloat float64, input, output, cacheRead int64) string {
	sess := map[string]any{
		"extra_info": map[string]any{
			"input_token":      input,
			"output_token":     output,
			"cache_read_token": cacheRead,
		},
		"credits_float": creditsFloat,
	}
	if creditsBySource != nil {
		sess["credits_by_source"] = creditsBySource
	}
	top := map[string]any{"code": 0, "data": map[string]any{
		"user_usage_group_by_session": sess,
	}}
	raw, _ := json.Marshal(top)
	return string(raw)
}

func newTurnTestClient(t *testing.T) *Client {
	t.Helper()
	old := turnSettleDelays
	turnSettleDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	t.Cleanup(func() { turnSettleDelays = old })
	return New(time.Second)
}

// 首轮无基线，账单只含本轮 prompt（ownCharge 容差内）→ 直接报积分。
func TestFetchTurnCreditsFirstTurnOwnCharge(t *testing.T) {
	body := sessionEnvelope(map[string]any{"chat": "0.42", "agent": 0.08}, 0.5, 100, 20, 80)
	srv, hits := turnBillServer(t, body)
	c := newTurnTestClient(t)
	tc, ok := c.FetchTurnCredits(context.Background(), srv.URL, "tok", "uid1", "sess1", 100, 20, time.Second)
	if !ok {
		t.Fatal("expected ok for own-charge first turn")
	}
	// credits_by_source 优先：0.42 + 0.08 = 0.5
	if tc.Credits != 0.5 {
		t.Fatalf("credits=%v want 0.5 (by_source sum)", tc.Credits)
	}
	if tc.CacheRead != 80 || tc.TotalIn != 100 || tc.TotalCR != 80 {
		t.Fatalf("unexpected totals: %+v", tc)
	}
	if *hits != 1 {
		t.Fatalf("hits=%d want 1 (first record already settled)", *hits)
	}
}

// 无基线但账单含更多历史轮次（input 远超本轮 prompt）→ 只记基线，本轮不报。
func TestFetchTurnCreditsFirstTurnNotOwnCharge(t *testing.T) {
	body := sessionEnvelope(nil, 9.9, 5000, 200, 4000)
	srv, _ := turnBillServer(t, body)
	c := newTurnTestClient(t)
	_, ok := c.FetchTurnCredits(context.Background(), srv.URL, "tok", "uid", "s", 100, 20, time.Second)
	if ok {
		t.Fatal("expected no report when first record holds earlier turns")
	}
}

// 第二轮有基线：返回累计增长的差分。
func TestFetchTurnCreditsBaselineDiff(t *testing.T) {
	first := sessionEnvelope(nil, 1.0, 100, 20, 80)
	second := sessionEnvelope(nil, 1.7, 220, 40, 170)
	srv, _ := turnBillServer(t, first, second)
	c := newTurnTestClient(t)

	if _, ok := c.FetchTurnCredits(context.Background(), srv.URL, "t", "u", "s", 100, 20, time.Second); !ok {
		t.Fatal("first turn should report")
	}
	tc, ok := c.FetchTurnCredits(context.Background(), srv.URL, "t", "u", "s", 120, 20, time.Second)
	if !ok {
		t.Fatal("second turn should report diff")
	}
	// 1.7 - 1.0 = 0.7
	if tc.Credits < 0.699 || tc.Credits > 0.701 {
		t.Fatalf("diff credits=%v want ~0.7", tc.Credits)
	}
	if tc.CacheRead != 90 { // 170-80
		t.Fatalf("cache diff=%d want 90", tc.CacheRead)
	}
}

// 账单先空后有：在 wait 内重试直到落账。
func TestFetchTurnCreditsWaitsForSettlement(t *testing.T) {
	empty := `{"code":0,"data":{"user_usage_group_by_session":{}}}`
	settled := sessionEnvelope(map[string]any{"chat": 0.3}, 0.3, 50, 10, 0)
	srv, hits := turnBillServer(t, empty, settled)
	c := newTurnTestClient(t)
	tc, ok := c.FetchTurnCredits(context.Background(), srv.URL, "t", "u", "s", 50, 10, 2*time.Second)
	if !ok || tc.Credits != 0.3 {
		t.Fatalf("expected settled 0.3, got tc=%+v ok=%v", tc, ok)
	}
	if *hits < 2 {
		t.Fatalf("expected retry, hits=%d", *hits)
	}
}

// 账单累计回退（账期切换）→ 重置基线且本轮不报。
func TestFetchTurnCreditsRollbackResets(t *testing.T) {
	first := sessionEnvelope(nil, 5.0, 500, 100, 400)
	rolled := sessionEnvelope(nil, 0.1, 10, 2, 0)
	srv, _ := turnBillServer(t, first, rolled)
	c := newTurnTestClient(t)
	_, _ = c.FetchTurnCredits(context.Background(), srv.URL, "t", "u", "s", 500, 100, time.Second)
	if _, ok := c.FetchTurnCredits(context.Background(), srv.URL, "t", "u", "s", 10, 2, time.Second); ok {
		t.Fatal("rollback record must not be reported as a turn share")
	}
}

// 404/401 等 4xx 立即失败，不反复重试。
func TestFetchTurnCreditsClientError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	c := newTurnTestClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, ok := c.FetchTurnCredits(ctx, srv.URL, "bad", "u", "s", 1, 1, time.Second); ok {
		t.Fatal("401 must yield ok=false")
	}
}

func TestFlexibleNumber(t *testing.T) {
	cases := []struct {
		raw  string
		want float64
		ok   bool
	}{
		{`1.25`, 1.25, true},
		{`"3.5"`, 3.5, true},
		{`" 0.01 "`, 0.01, true},
		{`"abc"`, 0, false},
		{`null`, 0, false},
	}
	for _, cc := range cases {
		got, ok := flexibleNumber(json.RawMessage(cc.raw))
		if ok != cc.ok || (ok && got != cc.want) {
			t.Errorf("flexibleNumber(%s)=(%v,%v) want (%v,%v)", cc.raw, got, ok, cc.want, cc.ok)
		}
	}
}
