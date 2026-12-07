package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
