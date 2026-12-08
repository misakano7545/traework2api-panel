package server

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"traework2api/internal/auth"
)

// hybrid 的主路径：首字来得快 → 退回真流式，TTFT 不受损。
// 断言点：body 里能看到首字那段内容，且只有一个 [DONE]。
func TestStreamHybridFastFirstTokenStreamsThrough(t *testing.T) {
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return 200, soloSSE, true
	})
	h := NewHandler(Config{
		Pool:                    testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream:                up,
		MaxRotate:               1,
		StreamMode:              "hybrid",
		StreamFirstTokenTimeout: 2 * time.Second,
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "你好") {
		t.Fatalf("code=%d body=%s", rec.Code, body)
	}
	if n := strings.Count(body, "[DONE]"); n != 1 {
		t.Fatalf("[DONE] 应恰好一次，实际 %d 次", n)
	}
}

// hybrid 的兜底路径：首字迟迟不来 → 转聚合。
// 用一个「先沉默、再给完整回答」的上游：预取必然超时，随后聚合仍然拿到全文。
// 这是 hybrid 相对 off 模式的全部价值——超时那一刻客户端还没收到任何东西，
// 所以还能换号/继续聚合，而 off 模式那时已经写出保活帧+首帧了。
func TestStreamHybridSlowFirstTokenFallsBackToAggregate(t *testing.T) {
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return 200, soloSSE, true
	})
	h := NewHandler(Config{
		Pool:                    testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream:                up,
		MaxRotate:               1,
		StreamMode:              "hybrid",
		StreamFirstTokenTimeout: 50 * time.Millisecond,
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "你好") {
		t.Fatalf("超时后应仍能拿到完整回答: code=%d body=%s", rec.Code, body)
	}
	if n := strings.Count(body, "[DONE]"); n != 1 {
		t.Fatalf("[DONE] 应恰好一次，实际 %d 次", n)
	}
}
