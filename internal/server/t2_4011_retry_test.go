package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/upstream"
)

// t2_first 下 T2 首包前 4011 → 同号换 conversation_id 重试一次 T2（trae2api-hub #41/#42）；
// 成功就不再碰 T1，客户端零感知。
func TestT2Auth4011RetryOnceFreshConversation(t *testing.T) {
	now := time.Unix(1797900000, 0)
	var mu sync.Mutex
	var convs []string
	var t1calls, t2calls int32
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			ct := func(v string) http.Header { return http.Header{"Content-Type": []string{v}} }
			switch {
			case strings.Contains(r.URL.Path, "create_agent_task"):
				n := atomic.AddInt32(&t2calls, 1)
				raw, _ := io.ReadAll(r.Body)
				plain, derr := upstream.DecryptChatBody(string(raw), r.Header.Get("X-Request-Pin"), r.Header.Get("X-Requested-At"))
				if derr == nil {
					var obj map[string]any
					_ = json.Unmarshal(plain, &obj)
					if c, ok := obj["conversation_id"].(string); ok {
						mu.Lock()
						convs = append(convs, c)
						mu.Unlock()
					}
				}
				body := t2TestSSE
				if n == 1 {
					body = t1RateSSE // 第一次 4011
				}
				return &http.Response{StatusCode: 200, Header: ct("text/event-stream"), Body: io.NopCloser(strings.NewReader(body))}, nil
			case strings.Contains(r.URL.Path, "llm_utils_chat"):
				atomic.AddInt32(&t1calls, 1)
				return &http.Response{StatusCode: 200, Header: ct("text/event-stream"), Body: io.NopCloser(strings.NewReader(m4T1SSE))}, nil
			default:
				return &http.Response{StatusCode: 200, Header: ct("application/json"), Body: io.NopCloser(strings.NewReader(`{"models":[]}`))}, nil
			}
		})},
		AgentHost: "https://fake.example",
		UgHost:    "https://fake.example",
		OAuthHost: "https://fake.example",
		ClientID:  upstream.ClientID,
	}
	cfg := DefaultCircuitConfig()
	cfg.Now = func() time.Time { return now }
	h := NewHandler(Config{
		Pool:              testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		PoolCircuit:       NewPoolCircuitBreaker(&cfg),
		Upstream:          up,
		TransportPriority: TransportPriorityT2First,
		T2Models:          []string{"*"},
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, t2ChatRequest(t2ChatBody("")))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "你好") {
		t.Fatalf("4011 重试后应成功: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := atomic.LoadInt32(&t1calls); got != 0 {
		t.Errorf("同号换会话重试成功，不该动 T1：t1=%d", got)
	}
	if got := atomic.LoadInt32(&t2calls); got != 2 {
		t.Fatalf("T2 应被打 2 次（首试 + 重试一次）：%d", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(convs) != 2 {
		t.Fatalf("没抓到 conversation_id：%v", convs)
	}
	if convs[0] == convs[1] {
		t.Errorf("重试必须换新的 conversation_id，实际两次相同：%q", convs[0])
	}
}
