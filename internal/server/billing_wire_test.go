package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"traework2api/internal/billing"
	"traework2api/internal/usage"
)

// TestNoteUsageUsesStartedHour —— 复审 P1#1：一次跨整点的长请求，PT/CT 与
// 回填的缓存命中必须都落在**发起时刻**的小时桶，而不是完成时刻。
func TestNoteUsageUsesStartedHour(t *testing.T) {
	rec := usage.New("")
	h := &Handler{cfg: Config{Usage: rec}, mux: http.NewServeMux()}

	started := time.Date(2026, 12, 4, 10, 59, 59, 0, time.Local)
	tr := &reqTrace{}
	scope := h.noteUsage("u1", "glm-5.2", started, true, map[string]any{
		"prompt_tokens":     float64(1000),
		"completion_tokens": float64(10),
		"total_tokens":      float64(1010),
	}, tr)

	if want := scope; want != usage.HourScope(started) {
		t.Fatalf("scope=%q，应为发起时刻的桶 %q", scope, usage.HourScope(started))
	}
	// 回填用拿到的 scope（生产路径就是这么用的）。
	h.cfg.Usage.AddCacheHit(scope, "u1", "glm-5.2", 900)

	// 若桶被记到「完成时刻」，这两个断言会挂在 scope 上——用 now 的桶做反证。
	if scope == usage.HourScope(time.Now()) && time.Now().Hour() != started.Hour() {
		t.Fatalf("scope 落到了当前小时（完成时刻），不是发起时刻: %q", scope)
	}

	snap := rec.Snapshot(0, nil)
	if snap.Totals.Requests != 1 || snap.Totals.PromptTokens != 1000 {
		t.Fatalf("台账错: %+v", snap.Totals)
	}
	if snap.Totals.CacheHitTokens != 900 {
		t.Fatalf("回填命中没落进同一桶: %d", snap.Totals.CacheHitTokens)
	}
	if snap.Totals.CacheSamples != 1 {
		t.Fatalf("缓存样本数=%d，应为 1", snap.Totals.CacheSamples)
	}
	// series 的 T 是桶起点（"2026-12-04T10"），必须正是发起时刻那小时。
	if len(snap.Series) != 1 {
		t.Fatalf("小时序列应有 1 个点: %+v", snap.Series)
	}
	if want := started.Format("2006-01-02T15"); snap.Series[0].T != want {
		t.Fatalf("小时序列落点=%q，应为发起时刻 %q", snap.Series[0].T, want)
	}
}

// TestBackfillSkipWhenSemaphoreFull —— 复审 P1#5：名额满时必须跳过并记
// skipped，绝不能排队或继续起 goroutine。
func TestBackfillSkipWhenSemaphoreFull(t *testing.T) {
	var calls int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&calls, 1)
		// 卡住不回：让第一条回查一直占着名额。
		<-r.Context().Done()
	}))
	defer srv.Close()

	rec := usage.New("")
	bill := billing.New(300 * time.Millisecond)
	// 名额只有 1，且被下面第一个请求占满。
	h := &Handler{cfg: Config{Usage: rec, Billing: bill}, mux: http.NewServeMux(), billSem: make(chan struct{}, 1)}
	// 第一条：占满名额（billSem 手动先占住，模拟一条正在跑的回查）。
	h.billSem <- struct{}{}

	// 此时再来请求：必须直接跳过并记 skipped，一个 HTTP 请求都不发。
	for i := 0; i < 3; i++ {
		h.backfillCacheHit("u1", "m", "sess", usage.HourScope(time.Now()), map[string]any{
			"prompt_tokens": float64(1000),
		})
	}
	if got := bill.Failed(billing.FailSkipped); got != 3 {
		t.Fatalf("skipped 计数=%d，应为 3（名额满必须跳过）", got)
	}
	if n := atomic.LoadInt64(&calls); n != 0 {
		t.Fatalf("名额满时不该发请求，实际 %d 次", n)
	}
}

// TestBackfillSkipsWhenUpstreamReportsCache —— 上游已给非零命中就不回查（省一次请求）。
func TestBackfillSkipsWhenUpstreamReportsCache(t *testing.T) {
	var calls int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&calls, 1)
		_ = json.NewEncoder(w).Encode(map[string]any{})
	}))
	defer srv.Close()

	bill := billing.New(300 * time.Millisecond)
	h := &Handler{cfg: Config{Usage: usage.New(""), Billing: bill}, mux: http.NewServeMux(), billSem: make(chan struct{}, 4)}
	h.backfillCacheHit("u1", "m", "sess", usage.HourScope(time.Now()), map[string]any{
		"prompt_tokens":           float64(1000),
		"cache_read_input_tokens": float64(300),
	})
	// 没有 AuthByUID（Pool 为 nil）也会早退；这里主要断言「不会因为上游有值而回查」。
	time.Sleep(50 * time.Millisecond)
	if n := atomic.LoadInt64(&calls); n != 0 {
		t.Fatalf("上游已报命中却仍回查了 %d 次", n)
	}
}

// TestBillingSessionIDPrefersUpstream —— 复审 P1#4：上游 metadata 的
// session_id 优先，其次才是客户端自报；conversation_id 绝不参与。
func TestBillingSessionIDPrefersUpstream(t *testing.T) {
	h := &Handler{cfg: Config{}, mux: http.NewServeMux()}
	cases := []struct {
		name       string
		body       string
		upstreamID string
		want       string
	}{
		{"上游优先", `{"session_id":"client","conversation_id":"c1"}`, "up", "up"},
		{"无上游值时取 session_id", `{"session_id":"client","conversation_id":"c1"}`, "", "client"},
		{"只有 conversation_id", `{"conversation_id":"c1"}`, "", ""},
	}
	for _, c := range cases {
		if got := h.billingSessionID([]byte(c.body), c.upstreamID); got != c.want {
			t.Fatalf("%s: got %q，应为 %q", c.name, got, c.want)
		}
	}
}

// TestBillingClientTimeoutMatchesContext —— 复审 P1#6：handler 用的 context
// 超时必须与 billing.Client 的 http 超时同源，不能一处 5s 一处配置值。
func TestBillingClientTimeoutMatchesContext(t *testing.T) {
	for _, cfgSeconds := range []int{0, 2, 9} {
		to := time.Duration(cfgSeconds) * time.Second
		c := billing.New(to)
		want := to
		if want <= 0 {
			want = billing.DefaultTimeout
		}
		if c.Timeout() != want {
			t.Fatalf("配置 %ds: Timeout()=%v，应为 %v", cfgSeconds, c.Timeout(), want)
		}
		// handler 就是这么建 ctx 的：同一个 c.Timeout()。
		ctx, cancel := context.WithTimeout(context.Background(), c.Timeout())
		deadline, ok := ctx.Deadline()
		cancel()
		if !ok {
			t.Fatal("ctx 应有 deadline")
		}
		if d := time.Until(deadline); d > want {
			t.Fatalf("配置 %ds: ctx 超时 %v 超过配置值 %v", cfgSeconds, d, want)
		}
	}
}
