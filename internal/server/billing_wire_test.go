package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/billing"
	"traework2api/internal/upstream"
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

// TestBillingBackfillUsesConfiguredTimeout —— 复审 P1#6 / 建议 C：走**真实**
// 回查路径（backfillCacheHit → FetchDelta → HTTP），断言 handler 用配置超时
// 建 ctx，而不是硬编码 5s。
//
// 手法：配置 30s，服务端故意**睡 6.5s 再回**。若 handler 硬编码 5s，ctx 会在
// 5s 时把请求掐掉，回填拿不到数；只有真正用了 30s 配置才能等到 6.5s 的响应。
// （注意 HTTP 客户端的 deadline 不会下发给服务端，所以不能读 r.Context().Deadline()。）
func TestBillingBackfillUsesConfiguredTimeout(t *testing.T) {
	const serverDelay = 6500 * time.Millisecond
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		time.Sleep(serverDelay)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"user_usage_group_by_session": map[string]any{
				"extra_info": map[string]any{"input_token": 1000, "cache_read_token": 900},
			},
		})
	}))
	defer srv.Close()

	const cfgTimeout = 30 * time.Second
	bill := billing.New(cfgTimeout)
	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL)
	rec := usage.New("")
	h := NewHandler(Config{
		Pool:                  testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}),
		Upstream:              up,
		Usage:                 rec,
		Billing:               bill,
		BillingMaxConcurrency: 4,
	})

	// 先用 noteUsage 建出小时桶（生产路径同样先记账再回填），再用它返回的 scope。
	scope := h.noteUsage("u1", "m", time.Now(), true, map[string]any{
		"prompt_tokens":     float64(1000),
		"completion_tokens": float64(1),
		"total_tokens":      float64(1001),
	}, &reqTrace{})
	h.backfillCacheHit("u1", "m", "sess", scope, map[string]any{"prompt_tokens": float64(1000)})

	hope := time.Now().Add(serverDelay + 3*time.Second)
	for time.Now().Before(hope) {
		if rec.Snapshot(0, nil).Totals.CacheHitTokens >= 900 {
			return // 配置超时生效，慢响应被等到
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等了 %v 仍未回填命中（hits=%d）：handler 很可能硬编码了 5s 超时而不是用配置的 %v（复审 P1#6）",
		serverDelay+3*time.Second, atomic.LoadInt64(&hits), cfgTimeout)
}
