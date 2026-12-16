package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/egresslimit"
	"traework2api/internal/pool"
	"traework2api/internal/reqlog"
	"traework2api/internal/session"
	"traework2api/internal/upstream"
	"traework2api/internal/usage"
)

// 模拟 SOLO SSE 响应（glm-5.2 回答"你好"）。
const soloSSE = "event:metadata\ndata:{\"model\":\"\",\"session_id\":\"s1\"}\n\n" +
	"event:output\ndata:{\"response\":\"你好\",\"reasoning_content\":\"想一下\",\"tool_calls\":null}\n\n" +
	"event:token_usage\ndata:{\"prompt_tokens\":5,\"completion_tokens\":2,\"total_tokens\":7}\n\n" +
	"event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"

// newFakeUpstream 返回 ChatStream 走 fake 的 upstream.Client。
func newFakeUpstream(t *testing.T, behavior func(auth string) (status int, body string, isStream bool)) *upstream.Client {
	t.Helper()
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			authz := r.Header.Get("Authorization")
			status, body, isStream := behavior(authz)
			ct := "application/json"
			if isStream {
				ct = "text/event-stream"
			}
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": []string{ct}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})},
		AgentHost: "https://fake.example",
		UgHost:    "https://fake.example",
		OAuthHost: "https://fake.example",
		ClientID:  upstream.ClientID,
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testPoolWith(auths ...*auth.Auth) *pool.Pool {
	p := pool.New("")
	for _, a := range auths {
		p.Add(a)
		p.SetCredits(a.UID, 1000)
	}
	return p
}

func TestChatNonStreamAggregates(t *testing.T) {
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		if authz != "Cloud-IDE-JWT at1" {
			t.Errorf("auth=%q", authz)
		}
		return 200, soloSSE, true
	})
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: up,
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("resp not json: %v body=%s", err, rec.Body)
	}
	if resp["object"] != "chat.completion" {
		t.Errorf("object=%v", resp["object"])
	}
	msg := resp["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "你好" {
		t.Errorf("content=%q", msg["content"])
	}
	if msg["reasoning_content"] != "想一下" {
		t.Errorf("reasoning=%q", msg["reasoning_content"])
	}
}

func TestChatEchoesRequestedModelNotConfigName(t *testing.T) {
	// issue #18：响应体 model 必须回显客户端要的名字。gpt-4o 经别名落到 glm-5.2，
	// 回显 config_name 会让 SDK 拿到的 model 跟请求里的对不上（litellm 等会校验）。
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return 200, soloSSE, true
	})
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: up,
	})

	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("resp not json: %v body=%s", err, rec.Body)
	}
	if resp["model"] != "gpt-4o" {
		t.Errorf("非流式 model=%v，期望客户端要的 gpt-4o", resp["model"])
	}

	req = httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if body := rec.Body.String(); !strings.Contains(body, `"model":"gpt-4o"`) {
		t.Errorf("流式首帧没回显客户端要的模型名: %q", body)
	}
}

func TestChatStreamPassthrough(t *testing.T) {
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return 200, soloSSE, true
	})
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: up,
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Errorf("ct=%q", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "你好") || !strings.Contains(body, "data: [DONE]") {
		t.Errorf("body=%q", body)
	}
}

func TestChatRotatesOnPlanLimit(t *testing.T) {
	// 只数聊天请求：同一个假上游还要服务模型目录（get_detail_param），
	// 把它算进来会让「换号了几次」变成「目录拉了几次」。
	calls := map[string]int{}
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			authz := r.Header.Get("Authorization")
			if !strings.Contains(r.URL.Path, "llm_utils_chat") {
				return &http.Response{StatusCode: 404, Header: http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"error":"nope"}`))}, nil
			}
			calls[authz]++
			body := soloSSE
			if authz == "Cloud-IDE-JWT at-bad" {
				body = "event:error\ndata:{\"code\":1005,\"message\":\"plan limit\",\"extra\":{\"plan\":2}}\n\n"
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}},
				Body: io.NopCloser(strings.NewReader(body))}, nil
		})},
		AgentHost: "https://fake.example", UgHost: "https://fake.example",
		OAuthHost: "https://fake.example", ClientID: upstream.ClientID,
	}
	p := testPoolWith(
		&auth.Auth{UID: "bad", AccessToken: "at-bad", ExpiresAt: 9999999999},
		&auth.Auth{UID: "good", AccessToken: "at-good", ExpiresAt: 9999999999},
	)
	p.SetCredits("bad", 2000)
	p.SetCredits("good", 1000)
	// 选号是加权随机的，这条要验的是「1005 之后换号」而不是抽签分布：
	// 钉死抽签源（恒返回 0 = 权重最高的 bad 先上），让轮转过程可复现。
	p.SetRandInt64N(func(int64) int64 { return 0 })
	h := NewHandler(Config{Pool: p, Upstream: up})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","messages":[]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if calls["Cloud-IDE-JWT at-bad"] != 1 || calls["Cloud-IDE-JWT at-good"] != 1 {
		t.Errorf("calls=%v", calls)
	}
}

// TestChatStreamCooldownOnStreamError 流式请求中上游 event:error（如 5xx/参数错误）
// 应触发 NoteError 冷却（而非仅透传不冷却）。
//
// 单号池里首帧就报错：首包门把这一轮交回轮转，池里没有第二个号 → 503 带原因。
// 这里**不**再断言「200 + error 事件」：那是首包门之前的行为，客户端会把它当成
// 一次成功但空回复。
func TestChatStreamCooldownOnStreamError(t *testing.T) {
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return 200, "event:error\ndata:{\"code\":5001,\"message\":\"upstream broke\"}\n\n", true
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != 503 || !strings.Contains(body, "solo error") {
		t.Errorf("code=%d body=%q want 503 + 上游原话", rec.Code, body)
	}
	if strings.Contains(body, "data: [DONE]") {
		t.Errorf("首帧错误不该写成一条 SSE 流: %q", body)
	}
	st, _ := p.Status("u1")
	if st.ErrCount == 0 {
		t.Errorf("stream error should bump errCount: %+v", st)
	}
}

// TestChatStreamRotatesOnFirstFrameError 首帧账号级错误（1005）要换号重试：
// 客户端只该看到第二个号的正常流，第一次尝试一个字节都不该漏出去。
func TestChatStreamRotatesOnFirstFrameError(t *testing.T) {
	calls := map[string]int{}
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		calls[authz]++
		if authz == "Cloud-IDE-JWT at-bad" {
			return 200, "event:error\ndata:{\"code\":1005,\"message\":\"plan limit\"}\n\n", true
		}
		return 200, soloSSE, true
	})
	p := testPoolWith(
		&auth.Auth{UID: "bad", AccessToken: "at-bad", ExpiresAt: 9999999999},
		&auth.Auth{UID: "good", AccessToken: "at-good", ExpiresAt: 9999999999},
	)
	p.SetCredits("bad", 2000)
	p.SetCredits("good", 1000)
	p.SetRandInt64N(func(int64) int64 { return 0 }) // 权重最高的 bad 先上
	h := NewHandler(Config{Pool: p, Upstream: up})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if calls["Cloud-IDE-JWT at-bad"] != 1 || calls["Cloud-IDE-JWT at-good"] != 1 {
		t.Errorf("calls=%v", calls)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "你好") || strings.Contains(body, "solo error") {
		t.Errorf("客户端只该看到第二个号的正常流: %q", body)
	}
}

// 4001（模型/参数问题）不得罚号：与账号无关的失败写进池只会污染状态、把好号推向熔断。
func TestChatStreamModelErrorDoesNotPenalize(t *testing.T) {
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return 200, "event:error\ndata:{\"code\":4001,\"message\":\"the param is invalid\"}\n\n", true
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	st, _ := p.Status("u1")
	if st.ErrCount != 0 || st.Degraded != 0 || st.Cooling {
		t.Errorf("4001 不该罚号: %+v", st)
	}
}

// 上游 4011（通道级限流）也是「这个模型/通道不行」：不能报成「账号都不可用」，
// 也不能罚整个账号——只冷「账号×模型」，同一账号另一条通道/其它模型不受影响。
func TestChatUpstreamChannelRejectSurfacesAs429(t *testing.T) {
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return 200, "event:error\ndata:{\"code\":4011,\"message\":\"your requests have exceeded the rate limit\"}\n\n", true
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","stream":false,"messages":[]}`)))
	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("code=%d want 429 body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "4011") {
		t.Errorf("该把上游原话透出来: %s", rec.Body.String())
	}
	st, _ := p.Status("u1")
	if st.ErrCount != 0 || st.Degraded != 0 || st.Cooling {
		t.Errorf("4011 不该罚号: %+v", st)
	}
	if got := p.ModelCooledUntil("u1", "glm-5.2"); got.IsZero() {
		t.Errorf("4011 应冷模型 glm-5.2（只冷模型，不罚号）")
	}
}

// 4011 只冷模型后必须换号：第一个号撞 4011，客户端只该看到第二个号的正常流。
func TestChatStreamRotatesOn4011(t *testing.T) {
	calls := map[string]int{}
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		calls[authz]++
		if authz == "Cloud-IDE-JWT at-bad" {
			return 200, "event:error\ndata:{\"code\":4011,\"message\":\"your requests have exceeded the rate limit\"}\n\n", true
		}
		return 200, soloSSE, true
	})
	p := testPoolWith(
		&auth.Auth{UID: "bad", AccessToken: "at-bad", ExpiresAt: 9999999999},
		&auth.Auth{UID: "good", AccessToken: "at-good", ExpiresAt: 9999999999},
	)
	p.SetCredits("bad", 2000)
	p.SetCredits("good", 1000)
	p.SetRandInt64N(func(int64) int64 { return 0 }) // 权重最高的 bad 先上
	h := NewHandler(Config{Pool: p, Upstream: up})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if calls["Cloud-IDE-JWT at-bad"] != 1 || calls["Cloud-IDE-JWT at-good"] != 1 {
		t.Errorf("calls=%v", calls)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "你好") || strings.Contains(body, "solo error") {
		t.Errorf("客户端只该看到第二个号的正常流: %q", body)
	}
	if got := p.ModelCooledUntil("bad", "glm-5.2"); got.IsZero() {
		t.Errorf("4011 应冷 bad 的 glm-5.2 模型")
	}
	st, _ := p.Status("bad")
	if st.Cooling || st.ErrCount != 0 {
		t.Errorf("4011 只能冷模型，不能罚号: %+v", st)
	}
}

// 客户端抄网页端显示名（GPT-5.4 / MiniMax-M2.7 / GLM-5.2）时大小写跟表里不一致：
// 要按大小写不敏感命中，并且出站用表里的规范名。
func TestMapModelDisplayNameCaseInsensitive(t *testing.T) {
	up := newFakeUpstream(t, func(authz string) (int, string, bool) { return 200, "", false })
	h := NewHandler(Config{Pool: testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}), Upstream: up})
	for in, want := range map[string]string{"GLM-5.2": "glm-5.2", "Kimi-K2.6": "kimi-k2.6", "GLM-5.3": "glm-5.3"} {
		got, err := h.mapModel(in, auth.RealmCN)
		if err != nil || got != want {
			t.Errorf("mapModel(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

// 用量台账：成功的调用记 token，失败的尝试只记请求数+失败数（没有 usage 可记）。
func TestUsageRecordsSuccessAndFailure(t *testing.T) {
	rec := usage.New("") // 不落盘
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		if authz == "Cloud-IDE-JWT at-bad" {
			return 429, `rate limited`, false
		}
		return 200, soloSSE, true
	})
	// 坏号积分更高，先被选中：第一次调用撞 429 → 冷却换号，好号成功。失败的那次只
	// 记请求数与失败数（没有 usage 可记），成功的那次记 token。
	p := testPoolWith(
		&auth.Auth{UID: "bad", AccessToken: "at-bad", ExpiresAt: 9999999999},
		&auth.Auth{UID: "good", AccessToken: "at-good", ExpiresAt: 9999999999},
	)
	p.SetCredits("bad", 2000)
	p.SetCredits("good", 1000)
	h := NewHandler(Config{Pool: p, Upstream: up, Usage: rec})

	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
		return rec
	}
	if code := post(`{"model":"glm-5.2","messages":[]}`).Code; code != 200 {
		t.Fatalf("非流式应换号后成功: code=%d", code)
	}
	if code := post(`{"model":"glm-5.2","stream":true,"messages":[]}`).Code; code != 200 {
		t.Fatalf("流式 code=%d", code)
	}

	snap := rec.Snapshot(72, map[string]string{"good": "好的号"})
	// 第一次调用记 2 次尝试（1 失败 + 1 成功），第二次记 1 次成功。
	if snap.Totals.Requests != 3 || snap.Totals.Errors != 1 {
		t.Fatalf("请求/失败 = %d/%d，期望 3/1: %+v", snap.Totals.Requests, snap.Totals.Errors, snap.Totals)
	}
	// soloSSE 每帧 usage: prompt 5 / completion 2 / total 7，两次成功共 10/4/14。
	if snap.Totals.PromptTokens != 10 || snap.Totals.CompletionTok != 4 || snap.Totals.TotalTokens != 14 {
		t.Fatalf("token 汇总 = %+v", snap.Totals)
	}
	if len(snap.ByModel) != 1 || snap.ByModel[0].Key != "glm-5.2" || snap.ByModel[0].Requests != 3 {
		t.Fatalf("按模型 = %+v", snap.ByModel)
	}
	if len(snap.ByAccount) != 2 || snap.ByAccount[0].Key != "good" || snap.ByAccount[0].Extra != "好的号" ||
		snap.ByAccount[0].Requests != 2 || snap.ByAccount[0].TotalTokens != 14 {
		t.Fatalf("按账号 = %+v", snap.ByAccount)
	}
	if snap.ByAccount[1].Key != "bad" || snap.ByAccount[1].Errors != 1 || snap.ByAccount[1].TotalTokens != 0 {
		t.Fatalf("失败账号行 = %+v", snap.ByAccount[1])
	}
	if snap.Totals.AvgLatencyMs <= 0 {
		t.Fatalf("延迟应有样本: %+v", snap.Totals)
	}
}

// 流内 1005：响应体正常写完、函数返回 nil，仍须记为失败而不是成功。
func TestUsageMarksStreamPlanLimitAsFailure(t *testing.T) {
	rec := usage.New("")
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return 200, "event:error\ndata:{\"code\":1005,\"message\":\"plan limit\"}\n\n", true
	})
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: up,
		Usage:    rec,
	})
	h.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[]}`)))
	snap := rec.Snapshot(72, nil)
	if snap.Totals.Requests != 1 || snap.Totals.Errors != 1 {
		t.Fatalf("流内 1005 应记 1 请求 1 失败: %+v", snap.Totals)
	}
}

func TestChatAllUnavailableReturns503(t *testing.T) {
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return 429, `rate limited`, false
	})
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: up,
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","messages":[]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 503 {
		t.Errorf("code=%d body=%s", rec.Code, rec.Body)
	}
	var e map[string]any
	json.Unmarshal(rec.Body.Bytes(), &e)
	if e["error"] == nil {
		t.Errorf("want error envelope: %s", rec.Body)
	}
}

func TestChatSessionDeadNeedsThreeStrikes(t *testing.T) {
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return 401, `{"code":1001,"msg":"login required"}`, false
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})
	for i := 1; i <= 3; i++ {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","messages":[]}`))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 503 {
			t.Errorf("第 %d 次 code=%d", i, rec.Code)
		}
		st, _ := p.Status("u1")
		if i < 3 && st.Disabled {
			t.Fatalf("第 %d 次 401 就禁用（一次抖动不该杀号）: %+v", i, st)
		}
		if i == 3 && !st.Disabled {
			t.Errorf("连续 3 次 session 失效仍不禁用: %+v", st)
		}
	}
}

func TestChatUnknownModel400(t *testing.T) {
	h := NewHandler(Config{Pool: testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}), Upstream: upstream.New()})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"does-not-exist-xyz","messages":[]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Errorf("code=%d body=%s", rec.Code, rec.Body)
	}
	var e map[string]any
	json.Unmarshal(rec.Body.Bytes(), &e)
	if e["error"] == nil {
		t.Errorf("want error envelope: %s", rec.Body)
	}
}

func TestModelsEndpoint(t *testing.T) {
	h := NewHandler(Config{Pool: testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}), Upstream: upstream.New()})
	req := httptest.NewRequest("GET", "/v1/models", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d", rec.Code)
	}
	var resp map[string]any
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["object"] != "list" {
		t.Errorf("object=%v", resp["object"])
	}
	data := resp["data"].([]any)
	if len(data) != 15 {
		t.Errorf("models count=%d want 15（官方模型，非上游全量表）", len(data))
	}
	found := false
	hasK3 := false
	for _, m := range data {
		id, _ := m.(map[string]any)["id"].(string)
		if id == "glm-5.2" {
			found = true
		}
		if id == "kimi-k3" {
			hasK3 = true
		}
	}
	if !hasK3 {
		t.Error("kimi-k3 必须在列表里：版本码 20260811 已对免费档放开（旧版本码 20260716 才会 1005）")
	}
	if !found {
		t.Error("glm-5.2 missing")
	}
}

func TestAPIKeyAuth(t *testing.T) {
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}),
		Upstream: upstream.New(),
		APIKey:   "test-key",
	})
	// 无 key → 401
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Errorf("no key: code=%d", rec.Code)
	}
	// 错 key → 401
	req = httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer wrong")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Errorf("wrong key: code=%d", rec.Code)
	}
	// 对 key → 200（models）
	req = httptest.NewRequest("GET", "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer test-key")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("right key: code=%d", rec.Code)
	}
}

func TestRequestBodyTooLarge(t *testing.T) {
	h := NewHandler(Config{Pool: testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}), Upstream: upstream.New()})
	big := strings.Repeat("a", maxBodyBytes+1)
	// 三套入站协议同一口限：早期只有 chat 有检查，/v1/responses 与 /v1/messages
	// 是裸 io.ReadAll —— 原始超大体先整个进内存，持 key 即可打爆进程。
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", path, strings.NewReader(big)))
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("%s code=%d body=%s", path, rec.Code, rec.Body)
		}
		var e map[string]any
		json.Unmarshal(rec.Body.Bytes(), &e)
		if e["error"] == nil {
			t.Errorf("%s 缺 error 信封: %s", path, rec.Body)
		}
	}
}

// 用量台账按**解析后的**上游模型名分桶：客户端按 /v1/models 的形态发 cn:glm-5.2 时，
// 早期会照原样入桶，面板「模型」视图把同一个模型拆成 cn:glm-5.2 / glm-5.2 两行。
func TestUsageLedgerKeysOnResolvedModel(t *testing.T) {
	rec := usage.New("")
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, soloSSE, true })
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}),
		Upstream: up,
		Usage:    rec,
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"cn:glm-5.2","stream":true,"messages":[]}`)))
	if rr.Code != 200 {
		t.Fatalf("code=%d body=%s", rr.Code, rr.Body)
	}
	snap := rec.Snapshot(72, nil)
	if len(snap.ByModel) != 1 {
		t.Fatalf("模型行数=%d（应合成一行）: %+v", len(snap.ByModel), snap.ByModel)
	}
	if got := snap.ByModel[0].Key; got != "glm-5.2" {
		t.Errorf("台账模型键=%q，期望解析后的上游名 glm-5.2", got)
	}
}

// handler panic 不能只在面板记录里留个洞：net/http 会断连接，但请求记录（含失败计数）
// 必须照常落下，状态定格 500。
func TestPanicRecordedAs500(t *testing.T) {
	rl := reqlog.New(reqlog.Config{})
	h := &Handler{cfg: Config{RequestLog: rl}, mux: http.NewServeMux()}
	h.mux.HandleFunc("POST /v1/chat/completions", func(http.ResponseWriter, *http.Request) {
		panic("boom")
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{}`)))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("panic 应回 500，实际 %d", rec.Code)
	}
	if s := rl.Snapshot(); s.Completed != 1 || s.Failed != 1 {
		t.Errorf("panic 请求没记进去: %+v", s)
	}
}

func TestAPIKeyAuthPrefixExactCase(t *testing.T) {
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}),
		Upstream: upstream.New(),
		APIKey:   "test-key",
	})
	// 前缀大小写不敏感是曾经的本地实现（strings.EqualFold）；现在鉴权统一走
	// internal/httpauth（与基准仓库同一份），那边按「Bearer 」精确前缀比较，
	// 两个口子口径只有一份，改这里等于改基准。RFC 9110 允许 scheme 大小写不敏感，
	// 真有必要兼容时应在 httpauth 里统一放宽，而不是回到各仓自己比较。
	req := httptest.NewRequest("GET", "/v1/models", nil)
	req.Header.Set("Authorization", "bearer test-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Errorf("lowercase bearer: code=%d, want 401（与 httpauth 口径一致）", rec.Code)
	}
	// 精确前缀 + 正确 key 放行。
	req = httptest.NewRequest("GET", "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer test-key")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("exact prefix: code=%d", rec.Code)
	}
	// 错误 key 仍拒绝。
	req = httptest.NewRequest("GET", "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Errorf("wrong key: code=%d", rec.Code)
	}
}

func TestStatusEndpoint(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "u1", Nickname: "nick", AccessToken: "at", ExpiresAt: 9999999999})
	p.SetCredits("u1", 42)
	h := NewHandler(Config{Pool: p, Upstream: upstream.New()})
	req := httptest.NewRequest("GET", "/status", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"uid":"u1"`) || !strings.Contains(body, `"credits":42`) {
		t.Errorf("body=%s", body)
	}
	if strings.Contains(body, "AccessToken") || strings.Contains(body, `"at"`) {
		t.Error("token leaked in status output")
	}
}

func TestHealthz(t *testing.T) {
	h := NewHandler(Config{Pool: pool.New(""), Upstream: upstream.New()})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Code != 200 {
		t.Errorf("code=%d", rec.Code)
	}
}

// 会话粘性：同一条会话的请求粘到已绑定的号，即使别的号积分更高。
func TestSessionStickyPinsAccount(t *testing.T) {
	calls := map[string]int{}
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		calls[authz]++
		return 200, soloSSE, true
	})
	p := testPoolWith(
		&auth.Auth{UID: "a", AccessToken: "at-a", ExpiresAt: 9999999999},
		&auth.Auth{UID: "b", AccessToken: "at-b", ExpiresAt: 9999999999},
	)
	p.SetCredits("a", 100)
	p.SetCredits("b", 9000) // 正常挑号会选 b
	sess := session.New(session.Config{Enabled: true, TTL: time.Minute, GCInterval: time.Minute})
	defer sess.Stop()
	h := NewHandler(Config{Pool: p, Upstream: up, Session: sess})

	body := `{"model":"glm-5.2","conversation_id":"c-1","messages":[{"role":"user","content":"hi"}]}`
	sess.Bind(session.ExtractKey([]byte(body)), "a") // 会话已绑定 a
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
		if rec.Code != 200 {
			t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
		}
	}
	if calls["Cloud-IDE-JWT at-a"] != 2 || calls["Cloud-IDE-JWT at-b"] != 0 {
		t.Fatalf("会话应粘在 a: %v", calls)
	}

	// 无会话键的请求走正常挑号（积分最高的 b）。
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))
	if calls["Cloud-IDE-JWT at-b"] != 1 {
		t.Fatalf("无会话键应选 b: %v", calls)
	}
}

// 在途名额不泄漏：无论成败，尝试结束后账号都能继续被选中（MaxInFlight=1 时最容易暴露）。
func TestAttemptReleasesInFlight(t *testing.T) {
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		if authz == "Cloud-IDE-JWT at1" {
			return 429, `rate limited`, false
		}
		return 200, soloSSE, true
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	p.ApplyLimits(pool.Limits{MaxInFlight: 1, SoftCooldown: time.Millisecond, SoftCooldownMax: time.Millisecond})
	h := NewHandler(Config{Pool: p, Upstream: up, Usage: usage.New("")})

	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
			strings.NewReader(`{"model":"glm-5.2","messages":[]}`)))
		time.Sleep(2 * time.Millisecond) // 等软冷却过期
	}
	if st, _ := p.Status("u1"); st.InFlight != 0 {
		t.Fatalf("在途名额泄漏: %+v", st)
	}
}

// 出口速率闸挡住时：必须 429 + Retry-After，不轮转换号、不罚号（复审 P1-1）。
func TestChatEgressLimitedReturns429(t *testing.T) {
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, egresslimit.ErrLimited
		})},
		AgentHost: "https://fake.example",
		UgHost:    "https://fake.example",
		OAuthHost: "https://fake.example",
		ClientID:  upstream.ClientID,
	}
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","stream":false,"messages":[]}`)))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("code=%d want 429 body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Errorf("缺 Retry-After")
	}
	st, _ := p.Status("u1")
	if st.ErrCount != 0 || st.Degraded != 0 || st.Cooling {
		t.Errorf("不该罚号: %+v", st)
	}
}
