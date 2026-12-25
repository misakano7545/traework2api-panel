package upstream

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"traework2api/internal/auth"
)

func collectAV3(t *testing.T, sse string, allowed []string) ([]*SOLOEvent, error) {
	t.Helper()
	dec := NewAgentV3Decoder(strings.NewReader(sse), allowed)
	var out []*SOLOEvent
	for {
		ev, err := dec.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		out = append(out, ev)
	}
}

func TestAgentV3DecoderTextReasoningUsage(t *testing.T) {
	sse := "" +
		"event: thought\ndata: {\"reasoning_content\":\"想一想\",\"thought\":\"草稿\"}\n\n" +
		"event: output\ndata: {\"response\":\"你好\"}\n\n" +
		"event: output\ndata: {\"response\":\"世界\"}\n\n" +
		"event: token_usage\ndata: {\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15,\"cache_read_input_tokens\":3}\n\n" +
		"event: turn_completion\ndata: {\"finish_reason\":\"end_turn\"}\n\n"
	evs, err := collectAV3(t, sse, nil)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(evs) != 5 {
		t.Fatalf("want 5 events, got %d", len(evs))
	}
	if evs[0].Event != "output" || evs[0].Reasoning != "想一想" || evs[0].Response != "草稿" {
		t.Errorf("thought event = %+v", evs[0])
	}
	if evs[1].Response != "你好" || evs[2].Response != "世界" {
		t.Errorf("output events = %+v / %+v", evs[1], evs[2])
	}
	if evs[3].Event != "token_usage" || evs[3].Usage["prompt_tokens"] != float64(10) {
		t.Errorf("usage event = %+v", evs[3])
	}
	if evs[3].Usage["cached_tokens"] != float64(3) {
		t.Errorf("usage cached alias missing: %+v", evs[3].Usage)
	}
	if evs[4].Event != "done" || evs[4].FinishReason != "stop" {
		t.Errorf("done event = %+v", evs[4])
	}
}

func TestAgentV3DecoderToolCallsAndRunMCP(t *testing.T) {
	sse := "" +
		"event: tool_call\ndata: {\"toolcall_id\":\"tc1\",\"tool_name\":\"get_weather\",\"arguments\":\"{\\\"city\\\":\\\"北京\\\"}\"}\n\n" +
		"event: tool_call\ndata: {\"toolcall_id\":\"tc1\",\"arguments\":\"{\\\"unit\\\":\\\"c\\\"}\"}\n\n" +
		"event: tool_call\ndata: {\"toolcall_id\":\"tc2\",\"tool_name\":\"run_mcp\",\"arguments\":{\"server_name\":\"client\",\"tool_name\":\"client_search\",\"args\":\"{\\\"q\\\":\\\"x\\\"}\"}}\n\n" +
		"event: turn_completion\ndata: {\"finish_reason\":\"tool_use\"}\n\n"
	evs, err := collectAV3(t, sse, []string{"get_weather", "search"})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(evs) != 2 {
		t.Fatalf("want output+done, got %d", len(evs))
	}
	if evs[0].Event != "output" || len(evs[0].ToolCalls) == 0 {
		t.Fatalf("tool output event = %+v", evs[0])
	}
	var calls []map[string]any
	if err := json.Unmarshal(evs[0].ToolCalls, &calls); err != nil {
		t.Fatalf("tool_calls json: %v", err)
	}
	if len(calls) != 2 {
		t.Fatalf("want 2 calls, got %d: %s", len(calls), evs[0].ToolCalls)
	}
	fn0, _ := calls[0]["function"].(map[string]any)
	if calls[0]["id"] != "tc1" || fn0["name"] != "get_weather" {
		t.Errorf("call0 = %v", calls[0])
	}
	args0, _ := fn0["arguments"].(string)
	if !strings.Contains(args0, "北京") || !strings.Contains(args0, "unit") {
		t.Errorf("merged arguments = %q", args0)
	}
	fn1, _ := calls[1]["function"].(map[string]any)
	if fn1["name"] != "search" {
		t.Errorf("run_mcp unwrap name = %v", fn1["name"])
	}
	if evs[1].Event != "done" || evs[1].FinishReason != "tool_calls" {
		t.Errorf("done = %+v", evs[1])
	}
}

func TestAgentV3DecoderErrorAndTruncation(t *testing.T) {
	// 4011 error event
	evs, err := collectAV3(t, "event: error\ndata: {\"code\":4011,\"message\":\"rate limit\"}\n\n", nil)
	if err != nil {
		t.Fatalf("err stream: %v", err)
	}
	if len(evs) != 1 || evs[0].Event != "error" || evs[0].ErrorCode != 4011 {
		t.Fatalf("error event = %+v", evs)
	}
	se := &SOLOStreamError{Code: evs[0].ErrorCode, Msg: evs[0].ErrorMessage}
	if se.Kind() != ErrSoftRate {
		t.Errorf("4011 kind = %v", se.Kind())
	}

	// truncated: text but no turn_completion
	evs, err = collectAV3(t, "event: output\ndata: {\"response\":\"半截\"}\n\n", nil)
	if len(evs) != 1 || !errors.Is(err, ErrAgentV3Truncated) {
		t.Fatalf("truncated: evs=%d err=%v", len(evs), err)
	}
	// empty stream
	_, err = collectAV3(t, "", nil)
	if !errors.Is(err, ErrEmptyStream) {
		t.Fatalf("empty: err=%v", err)
	}
	// turn_completion but no text
	_, err = collectAV3(t, "event: turn_completion\ndata: {\"finish_reason\":\"stop\"}\n\n", nil)
	if !errors.Is(err, ErrEmptyStream) {
		t.Fatalf("no-text: err=%v", err)
	}
}

func TestStreamDecoderWithAgentV3(t *testing.T) {
	sse := "event: output\ndata: {\"response\":\"你好\"}\n\n" +
		"event: token_usage\ndata: {\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}\n\n" +
		"event: turn_completion\ndata: {\"finish_reason\":\"stop\"}\n\n"
	rec := httptest.NewRecorder()
	stat := &StreamStat{}
	usg, err := StreamDecoderWithErrorModel(rec, NewAgentV3Decoder(strings.NewReader(sse), nil), nil, stat, "glm-5.2")
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if usg == nil || usg["prompt_tokens"] != float64(3) {
		t.Errorf("usage = %v", usg)
	}
	chunks, done := parseSSEBody(t, rec.Body.String())
	if !done || len(chunks) == 0 {
		t.Fatalf("chunks=%d done=%v", len(chunks), done)
	}
	found := false
	for _, c := range chunks {
		if deltaOf(t, c)["content"] == "你好" {
			found = true
		}
		if c["model"] != "glm-5.2" {
			t.Errorf("model = %v", c["model"])
		}
	}
	if !found {
		t.Errorf("no content chunk")
	}
	// first-frame 4011 → returns *SOLOStreamError (retry signal)
	rec2 := httptest.NewRecorder()
	_, err = StreamDecoderWithErrorModel(rec2, NewAgentV3Decoder(strings.NewReader(
		"event: error\ndata: {\"code\":4011,\"message\":\"rate limit\"}\n\n"), nil), nil, &StreamStat{}, "m")
	var se *SOLOStreamError
	if !errors.As(err, &se) || se.Code != 4011 {
		t.Errorf("want SOLOStreamError 4011, got %v", err)
	}
}

func TestAggregateDecoderStatAgentV3(t *testing.T) {
	sse := "event: output\ndata: {\"response\":\"答案\"}\n\n" +
		"event: token_usage\ndata: {\"prompt_tokens\":4,\"completion_tokens\":1,\"total_tokens\":5}\n\n" +
		"event: turn_completion\ndata: {\"finish_reason\":\"stop\"}\n\n"
	resp, stat, err := AggregateDecoderStat(NewAgentV3Decoder(strings.NewReader(sse), nil))
	if err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	if stat == nil {
		t.Fatal("nil stat")
	}
	ch := resp["choices"].([]any)[0].(map[string]any)
	msg := ch["message"].(map[string]any)
	if msg["content"] != "答案" {
		t.Errorf("content = %v", msg["content"])
	}
	if ch["finish_reason"] != "stop" {
		t.Errorf("finish = %v", ch["finish_reason"])
	}
}

func TestAgentV3StreamFakeTransport(t *testing.T) {
	var gotPath string
	var gotBody []byte
	var gotPin, gotAt, gotAuth string
	c := testClient(func(r *http.Request) (*http.Response, error) {
		gotPath = r.URL.Path
		gotPin = r.Header.Get("X-Request-Pin")
		gotAt = r.Header.Get("X-Requested-At")
		gotAuth = r.Header.Get("Authorization")
		gotBody, _ = io.ReadAll(r.Body)
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("event: output\ndata: {\"response\":\"ok\"}\n\n")),
		}, nil
	})
	a := &auth.Auth{AccessToken: "at", UID: "u1", MachineID: "m1", DeviceID: "d1"}
	plain := []byte(`{"hello":"world"}`)
	rc, status, respBody, err := c.AgentV3Stream(a, plain, "glm-5.2")
	if err != nil || status != 200 || rc == nil {
		t.Fatalf("AgentV3Stream: status=%d err=%v rc=%v body=%v", status, err, rc, respBody)
	}
	defer rc.Close()
	if gotPath != EpAgentV3Task {
		t.Errorf("path = %q", gotPath)
	}
	if gotPin == "" || gotAt == "" || !strings.HasSuffix(gotAuth, "at") {
		t.Errorf("headers pin=%q at=%q auth=%q", gotPin, gotAt, gotAuth)
	}
	dec, derr := DecryptChatBody(string(gotBody), gotPin, gotAt)
	if derr != nil || string(dec) != string(plain) {
		t.Errorf("decrypt mismatch: %v %q", derr, dec)
	}
	// 401 → rc=nil, status=401
	c2 := testClient(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader(`{"code":1001}`))}, nil
	})
	rc2, st2, rb2, err2 := c2.AgentV3Stream(a, plain, "glm-5.2")
	if err2 != nil || rc2 != nil || st2 != 401 || len(rb2) == 0 {
		t.Errorf("401 path: rc=%v status=%d body=%q err=%v", rc2, st2, rb2, err2)
	}
}

// M4 缺口③：decoder 把上游各类 credit 字段镜像到 usage["credit"]（单数，magpie 按它读）。
func TestM4DecoderCreditMirror(t *testing.T) {
	sse := "event: output\ndata: {\"response\":\"ok\"}\n\n" +
		"event: token_usage\ndata: {\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12,\"credits\":1.75}\n\n" +
		"event: turn_completion\ndata: {\"finish_reason\":\"end_turn\"}\n\n"
	evs, err := collectAV3(t, sse, nil)
	if err != nil {
		t.Fatal(err)
	}
	var usage map[string]any
	for _, e := range evs {
		if e.Event == "token_usage" && e.Usage != nil {
			usage = e.Usage
		}
	}
	if usage == nil {
		t.Fatal("没有 token_usage 事件")
	}
	if v, ok := usage["credit"]; !ok || v != 1.75 {
		t.Fatalf("usage.credit = %v (ok=%v)，期望 1.75", v, ok)
	}
	if v := usage["credits"]; v != 1.75 {
		t.Fatalf("原始 credits 应保留：%v", v)
	}
}

// M4 缺口③：credit_cost 也应镜像（上游字段名之一）。
func TestM4DecoderCreditCostMirror(t *testing.T) {
	sse := "event: output\ndata: {\"response\":\"ok\"}\n\n" +
		"event: token_usage\ndata: {\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12,\"credit_cost\":2.5}\n\n" +
		"event: turn_completion\ndata: {\"finish_reason\":\"end_turn\"}\n\n"
	evs, err := collectAV3(t, sse, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if e.Event == "token_usage" && e.Usage != nil {
			if v, ok := e.Usage["credit"]; !ok || v != 2.5 {
				t.Fatalf("credit_cost 未镜像到 credit: %v (ok=%v)", v, ok)
			}
			return
		}
	}
	t.Fatal("没有 token_usage 事件")
}

// M4 复审 P1：首帧 credits:0 不得把后续帧的 1.75 锁死。
func TestM4DecoderCreditMultiFrame(t *testing.T) {
	sse := "event: output\ndata: {\"response\":\"ok\"}\n\n" +
		"event: token_usage\ndata: {\"prompt_tokens\":5,\"completion_tokens\":1,\"total_tokens\":6,\"credits\":0}\n\n" +
		"event: token_usage\ndata: {\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12,\"credits\":1.75}\n\n" +
		"event: turn_completion\ndata: {\"finish_reason\":\"end_turn\"}\n\n"
	evs, err := collectAV3(t, sse, nil)
	if err != nil {
		t.Fatal(err)
	}
	var last map[string]any
	for _, e := range evs {
		if e.Event == "token_usage" && e.Usage != nil {
			last = e.Usage
		}
	}
	if last == nil {
		t.Fatal("no usage")
	}
	if v, ok := last["credit"]; !ok || v != 1.75 {
		t.Fatalf("credit=%v ok=%v want 1.75", v, ok)
	}
}

// 解码器记 task_created 的 task_id；只有见过 turn_completion / done（或 finalize
// 补出 done）才算 finished —— 没 finished 就被关掉的流要让调用方 interrupt 上游任务。
func TestAgentV3DecoderTaskIDAndFinished(t *testing.T) {
	trunc := "event: task_created\ndata: {\"task_id\":\"tk-1\"}\n\n" +
		"event: output\ndata: {\"response\":\"半截\"}\n\n"
	dec := NewAgentV3Decoder(strings.NewReader(trunc), nil)
	for {
		if _, err := dec.Next(); err != nil {
			break
		}
	}
	if dec.TaskID() != "tk-1" {
		t.Errorf("TaskID=%q want tk-1", dec.TaskID())
	}
	if dec.TaskFinished() {
		t.Error("截断流不应算 finished（要 interrupt）")
	}

	done := "event: task_created\ndata: {\"task_id\":\"tk-2\"}\n\n" +
		"event: output\ndata: {\"response\":\"好\"}\n\n" +
		"event: turn_completion\ndata: {\"finish_reason\":\"end_turn\"}\n\n"
	dec2 := NewAgentV3Decoder(strings.NewReader(done), nil)
	for {
		if _, err := dec2.Next(); err != nil {
			break
		}
	}
	if dec2.TaskID() != "tk-2" || !dec2.TaskFinished() {
		t.Errorf("TaskID=%q finished=%v want tk-2/true", dec2.TaskID(), dec2.TaskFinished())
	}

	// 错误流（task_created 后 error）：没 finished → 要 interrupt。
	errSSE := "event: task_created\ndata: {\"task_id\":\"tk-3\"}\n\n" +
		"event: error\ndata: {\"code\":4011,\"message\":\"rate\"}\n\n"
	dec3 := NewAgentV3Decoder(strings.NewReader(errSSE), nil)
	for {
		if _, err := dec3.Next(); err != nil {
			break
		}
	}
	if dec3.TaskID() != "tk-3" || dec3.TaskFinished() {
		t.Errorf("错误流: TaskID=%q finished=%v want tk-3/false", dec3.TaskID(), dec3.TaskFinished())
	}
}
