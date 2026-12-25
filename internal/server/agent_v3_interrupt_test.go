package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/upstream"
)

// t2InterruptSSE 带 task_created 的 agent-v3 流；finished=false 时在 turn_completion 前
// 就 EOF（模拟截断/客户端断开/错误帧），用于验证 interrupt 只在「没走完」时发。
func t2InterruptSSE(taskID string, finished bool) string {
	sse := "event: task_created\ndata: {\"task_id\":\"" + taskID + "\"}\n\n" +
		"event: output\ndata: {\"response\":\"你好\"}\n\n"
	if finished {
		sse += "event: turn_completion\ndata: {\"finish_reason\":\"end_turn\"}\n\n"
	}
	return sse
}

// t2InterruptUpstream 记录 /api/agent/v3/interrupt 的调用次数与 body；对话端点固定返回 sse。
// 返回 (client, interrupt 次数, create_agent_task 次数, 最后一次 interrupt 的 body)。
func t2InterruptUpstream(sse string) (*upstream.Client, *int32, *int32, *atomic.Value) {
	var n, nt int32
	var lastBody atomic.Value
	lastBody.Store("")
	c := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.HasSuffix(r.URL.Path, upstream.EpAgentV3Interrupt):
				atomic.AddInt32(&n, 1)
				b, _ := io.ReadAll(r.Body)
				lastBody.Store(string(b))
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"code":0}`))}, nil
			case strings.Contains(r.URL.Path, "create_agent_task"):
				atomic.AddInt32(&nt, 1)
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}},
					Body: io.NopCloser(strings.NewReader(sse))}, nil
			default:
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"models":[]}`))}, nil
			}
		})},
		AgentHost: "https://fake.example",
		UgHost:    "https://fake.example",
		OAuthHost: "https://fake.example",
		ClientID:  upstream.ClientID,
	}
	return c, &n, &nt, &lastBody
}

func t2InterruptHandler(t *testing.T, now *time.Time, up *upstream.Client) *Handler {
	t.Helper()
	cfg := DefaultCircuitConfig()
	cfg.Now = func() time.Time { return *now }
	circuit := NewPoolCircuitBreaker(&cfg)
	return NewHandler(Config{
		Pool:              testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		PoolCircuit:       circuit,
		Upstream:          up,
		TransportPriority: TransportPriorityT2First,
		T2Models:          []string{"*"},
	})
}

// 截断的 T2 流（task_created 后没走完）→ 流关掉后补发一次 interrupt，带上 task_id。
func TestT2InterruptOnUnfinishedStream(t *testing.T) {
	now := time.Unix(1797900000, 0)
	up, n, _, body := t2InterruptUpstream(t2InterruptSSE("tk-trunc", false))
	h := t2InterruptHandler(t, &now, up)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, t2ChatRequest(t2ChatBody("")))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := atomic.LoadInt32(n); got != 1 {
		t.Fatalf("interrupt 调用 %d 次，want 1", got)
	}
	if b, _ := body.Load().(string); b != `{"task_id":"tk-trunc"}` {
		t.Errorf("interrupt body=%q", b)
	}
}

// 正常收尾（见过 turn_completion）→ 不发 interrupt。
func TestT2NoInterruptOnFinishedStream(t *testing.T) {
	now := time.Unix(1797900000, 0)
	up, n, _, _ := t2InterruptUpstream(t2InterruptSSE("tk-ok", true))
	h := t2InterruptHandler(t, &now, up)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, t2ChatRequest(t2ChatBody("")))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "你好") {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := atomic.LoadInt32(n); got != 0 {
		t.Fatalf("正常收尾不应 interrupt，实际 %d 次", got)
	}
}

// 错误帧流（task_created 后 4011）：没 finished → 每一次未收尾的 T2 尝试都要
// interrupt（上游任务还在跑）。4011 会触发同号换盐重试一次，所以是 2 次任务 / 2 次 interrupt。
func TestT2InterruptOnErrorFrame(t *testing.T) {
	now := time.Unix(1797900000, 0)
	sse := "event: task_created\ndata: {\"task_id\":\"tk-err\"}\n\n" +
		"event: error\ndata: {\"code\":4011,\"message\":\"rate\"}\n\n"
	up, n, nt, body := t2InterruptUpstream(sse)
	h := t2InterruptHandler(t, &now, up)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, t2ChatRequest(t2ChatBody("")))
	tasks := atomic.LoadInt32(nt)
	if tasks != 2 {
		t.Fatalf("T2 尝试次数=%d want 2（首试 + 同号换盐重试一次）", tasks)
	}
	if got := atomic.LoadInt32(n); got != tasks {
		t.Fatalf("每个未收尾的 T2 尝试都要 interrupt：interrupt=%d tasks=%d（code=%d body=%s）", got, tasks, rec.Code, rec.Body.String())
	}
	if b, _ := body.Load().(string); b != `{"task_id":"tk-err"}` {
		t.Errorf("interrupt body=%q", b)
	}
}
