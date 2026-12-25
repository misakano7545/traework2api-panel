package server

import (
	"errors"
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

const t2TestSSE = "event: output\ndata: {\"response\":\"你好\"}\n\n" +
	"event: token_usage\ndata: {\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}\n\n" +
	"event: turn_completion\ndata: {\"finish_reason\":\"end_turn\"}\n\n"

const t1RateSSE = "event:error\ndata:{\"code\":4011,\"message\":\"your requests have exceeded the rate limit\"}\n\n"

type t2Reply struct {
	status int
	body   string
	stream bool
	err    error
}

// t2FakeUpstream 按 URL 分流：create_agent_task（T2）与 llm_utils_chat（T1）各一份应答；
// 支持返回传输层错误（模拟首包超时）。
func t2FakeUpstream(t1, t2 func() t2Reply) (*upstream.Client, *int32, *int32) {
	var n1, n2 int32
	c := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var rep t2Reply
			switch {
			case strings.Contains(r.URL.Path, "create_agent_task"):
				atomic.AddInt32(&n2, 1)
				rep = t2()
			case strings.Contains(r.URL.Path, "llm_utils_chat"):
				atomic.AddInt32(&n1, 1)
				rep = t1()
			case strings.Contains(r.URL.Path, "get_resource_upload_url"):
				rep = t2Reply{status: 200, body: `{"Result":{"session_key":"sk-1","store_infos":[{"auth":"Bearer up","store_uri":"obj/a.png","override_resource_id":"res-1"}],"upload_hosts":["https://upload.example"]}}`}
			case strings.Contains(r.URL.Path, "commit_resource_upload_result"):
				rep = t2Reply{status: 200, body: `{"Result":{"override_resource_id":"res-1"}}`}
			case r.Method == http.MethodPut:
				rep = t2Reply{status: 200, body: ``}
			default:
				// 模型表/健康探测等旁路请求：不计入对话调用计数。
				rep = t2Reply{status: 200, body: `{"models":[]}`}
			}
			if rep.err != nil {
				return nil, rep.err
			}
			ct := "application/json"
			if rep.stream {
				ct = "text/event-stream"
			}
			return &http.Response{
				StatusCode: rep.status,
				Header:     http.Header{"Content-Type": []string{ct}},
				Body:       io.NopCloser(strings.NewReader(rep.body)),
			}, nil
		})},
		AgentHost: "https://fake.example",
		UgHost:    "https://fake.example",
		OAuthHost: "https://fake.example",
		ClientID:  upstream.ClientID,
	}
	return c, &n1, &n2
}

func t2TestHandler(t *testing.T, now *time.Time, t1, t2 func() t2Reply, mutate func(*Config)) (*Handler, *int32, *int32) {
	t.Helper()
	up, n1, n2 := t2FakeUpstream(t1, t2)
	cfg := DefaultCircuitConfig()
	cfg.Now = func() time.Time { return *now }
	circuit := NewPoolCircuitBreaker(&cfg)
	hcfg := Config{
		Pool:              testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		PoolCircuit:       circuit,
		Upstream:          up,
		T2FallbackEnabled: true,
		T2FallbackModels:  []string{"glm-5.2"},
	}
	if mutate != nil {
		mutate(&hcfg)
	}
	return NewHandler(hcfg), n1, n2
}

func t2ChatRequest(body string) *http.Request {
	return httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
}

func t2ChatBody(extra string) string {
	body := `{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]`
	if extra != "" {
		body += "," + extra
	}
	return body + "}"
}

// T1 首包前撞 4011 → 同号切 T2，客户端零感知拿到正常回答。
func TestM2T1FailoverToT2SameRequest(t *testing.T) {
	now := time.Unix(1797900000, 0)
	h, n1, n2 := t2TestHandler(t, &now,
		func() t2Reply { return t2Reply{status: 200, body: t1RateSSE, stream: true} },
		func() t2Reply { return t2Reply{status: 200, body: t2TestSSE, stream: true} }, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, t2ChatRequest(t2ChatBody("")))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "你好") {
		t.Fatalf("客户端应由 T2 兜底: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if a, b := atomic.LoadInt32(n1), atomic.LoadInt32(n2); a != 1 || b != 1 {
		t.Fatalf("calls t1=%d t2=%d want 1/1", a, b)
	}
	// 冷却隔离：T1 的 4011 只冷 (u1,t1,glm-5.2)。
	if got := h.cfg.Pool.ModelCooledUntilT("u1", TransportT1, "glm-5.2"); got.IsZero() {
		t.Errorf("T1 桶应被 4011 冷却")
	}
	if got := h.cfg.Pool.ModelCooledUntilT("u1", TransportT2, "glm-5.2"); !got.IsZero() {
		t.Errorf("T2 桶不应被 T1 的 4011 冷却: %v", got)
	}
}

// 双 OPEN：T1 与 T2 都熔断才对外 503。
func TestM2BothOpenReturns503(t *testing.T) {
	now := time.Unix(1797900000, 0)
	h, n1, n2 := t2TestHandler(t, &now,
		func() t2Reply { return t2Reply{status: 200, body: t2TestSSE, stream: true} },
		func() t2Reply { return t2Reply{status: 200, body: t2TestSSE, stream: true} }, nil)
	for _, uid := range []string{"a", "b", "c", "d"} {
		h.cfg.PoolCircuit.Record4011T(TransportT1, "glm-5.2", uid)
		h.cfg.PoolCircuit.Record4011T(TransportT2, "glm-5.2", uid)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, t2ChatRequest(t2ChatBody("")))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "pool_circuit_open") {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if a, b := atomic.LoadInt32(n1), atomic.LoadInt32(n2); a != 0 || b != 0 {
		t.Fatalf("双 OPEN 不应发上游: t1=%d t2=%d", a, b)
	}
}

// T1 OPEN 且请求含图：图片上传链路接入后 T2 也能处理图，照常切 T2 兜底（不再因图被挡）。
func TestM2ImagesCanFallbackToT2(t *testing.T) {
	now := time.Unix(1797900000, 0)
	h, n1, n2 := t2TestHandler(t, &now,
		func() t2Reply { return t2Reply{status: 200, body: t2TestSSE, stream: true} },
		func() t2Reply { return t2Reply{status: 200, body: t2TestSSE, stream: true} }, nil)
	for _, uid := range []string{"a", "b", "c", "d"} {
		h.cfg.PoolCircuit.Record4011T(TransportT1, "glm-5.2", uid)
	}
	img := `"messages":[{"role":"user","content":[{"type":"text","text":"看图"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, t2ChatRequest(`{"model":"glm-5.2","stream":true,`+img+`}`))
	if rec.Code != 200 {
		t.Fatalf("含图应切 T2: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if a, b := atomic.LoadInt32(n1), atomic.LoadInt32(n2); a != 0 || b != 1 {
		t.Fatalf("应只打 T2: t1=%d t2=%d", a, b)
	}
}

// 总预算共享不放大：MaxRotate=1 时 T1 撞 4011 不再额外切 T2（探针兜底除外）。
func TestM2BudgetNotDoubled(t *testing.T) {
	now := time.Unix(1797900000, 0)
	h, n1, n2 := t2TestHandler(t, &now,
		func() t2Reply { return t2Reply{status: 200, body: t1RateSSE, stream: true} },
		func() t2Reply { return t2Reply{status: 200, body: t2TestSSE, stream: true} },
		func(c *Config) { c.MaxRotate = 1 })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, t2ChatRequest(t2ChatBody("")))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("want 429 upstream_rejected, got code=%d body=%s", rec.Code, rec.Body.String())
	}
	if a, b := atomic.LoadInt32(n1), atomic.LoadInt32(n2); a != 1 || b != 0 {
		t.Fatalf("预算共享: t1=%d t2=%d want 1/0", a, b)
	}
}

// HALF_OPEN 探针首包超时 → FailProbeT 升档，同请求切 T2 兜底，客户端不报错。
func TestM2ProbeTimeoutFallsBackToT2(t *testing.T) {
	now := time.Unix(1797900000, 0)
	h, n1, n2 := t2TestHandler(t, &now,
		func() t2Reply { return t2Reply{err: errors.New("header timeout after 10s (model=glm-5.2)")} },
		func() t2Reply { return t2Reply{status: 200, body: t2TestSSE, stream: true} },
		func(c *Config) { c.MaxRotate = 1 })
	for _, uid := range []string{"a", "b", "c", "d"} {
		h.cfg.PoolCircuit.Record4011T(TransportT1, "glm-5.2", uid)
	}
	now = now.Add(11 * time.Minute) // 第一档 10m 到期 → 探针
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, t2ChatRequest(t2ChatBody("")))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "你好") {
		t.Fatalf("探针超时应由 T2 兜底: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if a, b := atomic.LoadInt32(n1), atomic.LoadInt32(n2); a != 1 || b != 1 {
		t.Fatalf("calls t1=%d t2=%d want 1/1", a, b)
	}
	// 探针失败必须「升档重开」而不是留在 HALF_OPEN：Route 应回 T2 且**不占探针位**，
	// 并且推进 11 分钟后仍不触发新探针（档位已到 20m）——只查一次 Route 无法区分
	// 「已升档」与「占位泄露仍卡在 HALF_OPEN」（复审 P1）。
	if d := h.cfg.PoolCircuit.Route("glm-5.2", true, true); !d.Allow || d.Transport != TransportT2 || d.Probe {
		t.Fatalf("探针失败后应保持 OPEN 并走 T2（不占探针位）: %+v", d)
	}
	now = now.Add(11 * time.Minute)
	if d := h.cfg.PoolCircuit.Route("glm-5.2", true, true); !d.Allow || d.Transport != TransportT2 || d.Probe {
		t.Fatalf("升档后第二档未到期不应再探: %+v", d)
	}
	// 跨过第二档（20m）边界：必须重新放出 T1 探针。若探针位泄露一直卡在 HALF_OPEN，
	// 这里会再次拿到 TransportT2 && !Probe（复审 P1 的反证断言）。
	now = now.Add(10 * time.Minute)
	if d := h.cfg.PoolCircuit.Route("glm-5.2", true, true); !d.Allow || d.Transport != TransportT1 || !d.Probe {
		t.Fatalf("第二档到期应重新放行 T1 探针（疑似探针位泄露）: %+v", d)
	}
}
