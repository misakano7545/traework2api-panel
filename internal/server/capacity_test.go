package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
)

// ── 并发闸的 HTTP 语义（提交①）────────────────────────────────────────
//
// 关键区分（用户要求）：满队/容量满 → 429 + Retry-After；没有健康号 → 503。
// 旧行为（新闸全关）必须保持 503，不能被这次改动悄悄改成 429。

// TestCapacityFullReturns429WithRetryAfter —— 全池闸满 → 429 + Retry-After。
func TestCapacityFullReturns429WithRetryAfter(t *testing.T) {
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, soloSSE, true })
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	p.ApplyLimits(pool.Limits{GlobalMaxInFlight: 1})

	// 先把唯一一个名额占住（模拟另一个在途请求）。
	held, err := p.AcquireLease(context.Background(), pool.AcquireRequest{})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}
	defer p.ReleaseLease(held.Lease)

	h := NewHandler(Config{Pool: p, Upstream: up})
	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("容量满应回 429，got %d body=%s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Retry-After"); got == "" {
		t.Fatal("429 必须带 Retry-After，否则客户端会立刻重试打爆上游")
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("429 响应不是 JSON: %v body=%s", err, rec.Body)
	}
	errObj, _ := resp["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "capacity_exceeded" {
		t.Fatalf("错误码应为 capacity_exceeded，got %v", resp["error"])
	}
}

// TestNoHealthyAccountStillReturns503 —— 没有健康号仍是 503（旧语义不能被改掉）。
func TestNoHealthyAccountStillReturns503(t *testing.T) {
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, soloSSE, true })
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	p.Disable("u1", "session 失效")

	h := NewHandler(Config{Pool: p, Upstream: up})
	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("无健康号应回 503，got %d body=%s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Retry-After"); got != "" {
		t.Fatalf("503（无号可用）不该带 Retry-After: %q", got)
	}
}

// ── 有界排队的 HTTP 语义（提交③）────────────────────────────────────────

func chatReqForQueue(t *testing.T) *http.Request {
	t.Helper()
	return httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`))
}

// TestQueueFullReturns429QueueFull —— 队列也满了 → 429 + code=queue_full。
func TestQueueFullReturns429QueueFull(t *testing.T) {
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, soloSSE, true })
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	p.ApplyLimits(pool.Limits{GlobalMaxInFlight: 1, QueueCap: 1, QueueWait: 5 * time.Second})

	held, err := p.AcquireLease(context.Background(), pool.AcquireRequest{})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}
	defer p.ReleaseLease(held.Lease)

	// 占掉唯一的排队位（模拟已经有一个请求在等）。
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiting := make(chan struct{})
	go func() {
		close(waiting)
		_, _ = p.AcquireLease(ctx, pool.AcquireRequest{})
	}()
	<-waiting
	deadline := time.Now().Add(2 * time.Second)
	for p.Waiters() == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if p.Waiters() != 1 {
		t.Fatalf("排队位没占上: %d", p.Waiters())
	}

	h := NewHandler(Config{Pool: p, Upstream: up})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, chatReqForQueue(t))

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("队列满应回 429，got %d body=%s", rec.Code, rec.Body)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("429 必须带 Retry-After")
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	errObj, _ := resp["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "queue_full" {
		t.Fatalf("错误码应为 queue_full，got %v", resp["error"])
	}
}

// TestQueueTimeoutReturns429QueueTimeout —— 等号超时 → 429 + code=queue_timeout。
func TestQueueTimeoutReturns429QueueTimeout(t *testing.T) {
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, soloSSE, true })
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	p.ApplyLimits(pool.Limits{GlobalMaxInFlight: 1, QueueCap: 4, QueueWait: 120 * time.Millisecond})

	held, err := p.AcquireLease(context.Background(), pool.AcquireRequest{})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}
	defer p.ReleaseLease(held.Lease)

	h := NewHandler(Config{Pool: p, Upstream: up})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, chatReqForQueue(t))

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("排队超时应回 429，got %d body=%s", rec.Code, rec.Body)
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	errObj, _ := resp["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "queue_timeout" {
		t.Fatalf("错误码应为 queue_timeout，got %v", resp["error"])
	}
	if p.Waiters() != 0 {
		t.Fatalf("超时后必须撤队，Waiters=%d", p.Waiters())
	}
}

// TestQueueClientCancelLeavesNoWaiter —— 客户端断开（ctx 取消）→ 不写响应体、立即撤队。
func TestQueueClientCancelLeavesNoWaiter(t *testing.T) {
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, soloSSE, true })
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	p.ApplyLimits(pool.Limits{GlobalMaxInFlight: 1, QueueCap: 4, QueueWait: 5 * time.Second})

	held, err := p.AcquireLease(context.Background(), pool.AcquireRequest{})
	if err != nil {
		t.Fatalf("占位失败: %v", err)
	}
	defer p.ReleaseLease(held.Lease)

	ctx, cancel := context.WithCancel(context.Background())
	req := chatReqForQueue(t).WithContext(ctx)
	rec := httptest.NewRecorder()
	h := NewHandler(Config{Pool: p, Upstream: up})

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, req)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for p.Waiters() == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if p.Waiters() != 1 {
		t.Fatalf("请求没进队: %d", p.Waiters())
	}
	cancel()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("客户端取消后处理没有返回")
	}
	if n := p.Waiters(); n != 0 {
		t.Fatalf("取消后必须撤队，Waiters=%d", n)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("取消后不该写响应体，got %q", rec.Body.String())
	}
	if p.TotalInFlight() != 1 {
		t.Fatalf("取消不该影响别人持有的租约，TotalInFlight=%d", p.TotalInFlight())
	}
}
