package upstream

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// 流内错误分类表（口径对齐参考实现 trae-workbuddy-switch 的 classify_solo）：
// 业务码必须单独识别，不能被 HTTP 区间吞掉；模型/参数问题不得罚号。
func TestSOLOStreamErrorKind(t *testing.T) {
	cases := []struct {
		code int64
		msg  string
		want ErrKind
	}{
		{1005, "", ErrPlanLimit},                 // 权益不足 → 12h 硬冷却
		{0, "you have no plan", ErrPlanLimit},    // 文案兜底
		{4001, "", ErrNone},                      // 参数非法 → 不罚号
		{4003, "model config is empty", ErrNone}, // 模型问题 → 不罚号
		{4008, "", ErrSoftRate},
		{4011, "your requests have exceeded the rate limit", ErrSoftRate}, // 通道级限流：按账号×模型冷却，不罚号（同一账号另一条通道还能用）
		{4011, "access_rejected [U002]", ErrNone},                         // 端点准入拒绝：协议形态问题，不冷却账号
		// 上下文超长是调用方的问题：实测原文见 Kind() 里的注释。它带 "exceeded"，
		// 必须排在 quota/exceeded 那条之前，否则会给好号上软冷却。
		{4026, "We're sorry, your context length has exceeded the maximum limit.", ErrNone},
		{4026, "", ErrNone},
		// 4054 = 模型请求失败，请稍后重试（实测文案）。此前无判据：HTTP 级落到 ErrClient
		// → 降权，流内落到「认不出的业务码」→ ErrServer，两条路都罚过头。它是瞬态。
		{4054, "", ErrSoftRate},
		{4054, "模型请求失败，请稍后重试", ErrSoftRate},
		{0, "模型请求失败，请稍后重试", ErrSoftRate},
		// 反例：不能因为加了 4054 就把 4026（上下文超长）或 4008 误判。
		{4026, "模型请求失败", ErrNone},
		{4008, "", ErrSoftRate},
		{4000, "quota exceeded", ErrSoftRate},
		{0, "rate limited", ErrSoftRate},
		{401, "", ErrSessionDead},
		{429, "", ErrSoftRate},
		{404, "", ErrNotFound},
		{400, "", ErrClient},
		{503, "", ErrServer},
		{0, "", ErrNone},
		{4023, "something went wrong", ErrServer}, // 认不出的业务码：按上游侧故障罚号
	}
	for _, c := range cases {
		if got := (&SOLOStreamError{Code: c.code, Msg: c.msg}).Kind(); got != c.want {
			t.Errorf("code=%d msg=%q → %s, want %s", c.code, c.msg, got, c.want)
		}
	}
}

func TestPrepareBodyForcesStreamAndFunction(t *testing.T) {
	out := PrepareBody([]byte(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`))
	var m map[string]any
	json.Unmarshal(out, &m)
	if m["stream"] != true {
		t.Errorf("stream=%v", m["stream"])
	}
	if m["function"] != "solo_work_lite" {
		t.Errorf("function=%v", m["function"])
	}
	// config_name 由 handler 的 setModelInBody 设（PrepareBody 不管），这里只验 model 与
	// 消息改写；两边分工见 payload.go 与 TestSetModelInBodyConfigName。
	if m["model"] != "glm-5.2" {
		t.Errorf("model=%v", m["model"])
	}
	msgs := m["messages"].([]any)
	first := msgs[0].(map[string]any)
	content := first["content"].([]any)
	if content[0].(map[string]any)["type"] != "text" || content[0].(map[string]any)["text"] != "hi" {
		t.Errorf("content rewrite=%v", content)
	}
}

// 客户端自己设的思考强度等 OpenAI 字段，PrepareBody 只认 stream/function/model/tools，
// 其余键原样转发给上游 —— 也就是说「客户端设了 reasoning_effort」这件事不会被我们吞掉，
// 认不认是上游的事。这里把这个转发行为钉住，别哪天加个白名单把它删了。
func TestPrepareBodyForwardsUnknownClientFields(t *testing.T) {
	out := PrepareBody([]byte(`{"model":"kimi-k3","reasoning_effort":"high","thinking":{"type":"enabled"},` +
		`"temperature":0.3,"messages":[{"role":"user","content":"hi"}]}`))
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	if m["reasoning_effort"] != "high" {
		t.Errorf("reasoning_effort 丢了: %v", m["reasoning_effort"])
	}
	if th, ok := m["thinking"].(map[string]any); !ok || th["type"] != "enabled" {
		t.Errorf("thinking 丢了: %v", m["thinking"])
	}
	if m["temperature"] != 0.3 {
		t.Errorf("temperature 丢了: %v", m["temperature"])
	}
}

func TestPrepareBodyKeepsArrayContent(t *testing.T) {
	out := PrepareBody([]byte(`{"model":"glm-5.2","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`))
	var m map[string]any
	json.Unmarshal(out, &m)
	msgs := m["messages"].([]any)
	content := msgs[0].(map[string]any)["content"].([]any)
	if len(content) != 1 {
		t.Errorf("array content should pass through: %v", content)
	}
}

func TestPrepareBodyToolChoiceFunctionObject(t *testing.T) {
	out := PrepareBody([]byte(`{"model":"glm-5.2","tool_choice":{"type":"function","function":{"name":"get_weather"}},"tools":[{"type":"function","function":{"name":"get_weather"}}]}`))
	var m map[string]any
	json.Unmarshal(out, &m)
	if m["tool_choice"] != "get_weather" {
		t.Errorf("tool_choice=%v", m["tool_choice"])
	}
	if _, ok := m["tools"]; !ok {
		t.Error("tools should be kept for function choice")
	}
}

func TestPrepareBodyToolChoiceNone(t *testing.T) {
	out := PrepareBody([]byte(`{"model":"glm-5.2","tool_choice":"none","tools":[{}],"functions":[{}]}`))
	var m map[string]any
	json.Unmarshal(out, &m)
	if _, ok := m["tool_choice"]; ok {
		t.Error("tool_choice should be deleted")
	}
	if _, ok := m["tools"]; ok {
		t.Error("tools should be deleted")
	}
	if _, ok := m["functions"]; ok {
		t.Error("functions should be deleted")
	}
}

func TestPrepareBodyInvalidJSON(t *testing.T) {
	in := []byte(`{broken`)
	out := PrepareBody(in)
	if string(out) != string(in) {
		t.Error("invalid json should pass through unchanged")
	}
}

// 捕获的 SOLO llm_utils_chat SSE 样例（真实结构，token 无）。
const soloSSEFixture = "id:1\nevent:metadata\ndata:{\"model\":\"\",\"session_id\":\"897f0f3f-935a-4f42-a0fc-60f5140ccd02\",\"prompt_completion_id\":0}\n\n" +
	"id:2\nevent:timing_cost\ndata:{\"name\":\"llm_raw_chat_v2\",\"preprocess_timing\":71}\n\n" +
	"event:output\ndata:{\"response\":\"中国\",\"reasoning_content\":\"让我想想\",\"tool_calls\":null}\n\n" +
	"event:output\ndata:{\"response\":\"的首都是北京。\",\"reasoning_content\":\"\",\"tool_calls\":null}\n\n" +
	"event:extra_info\ndata:{\"reasoning_content\":\"让我想想\"}\n\n" +
	"event:token_usage\ndata:{\"prompt_tokens\":21,\"completion_tokens\":142,\"total_tokens\":163,\"reasoning_tokens\":135}\n\n" +
	"event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"

func TestAggregateSOLO(t *testing.T) {
	resp, err := Aggregate(strings.NewReader(soloSSEFixture))
	if err != nil {
		t.Fatal(err)
	}
	if resp["object"] != "chat.completion" {
		t.Errorf("object=%v", resp["object"])
	}
	choices := resp["choices"].([]any)
	msg := choices[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "中国的首都是北京。" {
		t.Errorf("content=%q", msg["content"])
	}
	if msg["reasoning_content"] != "让我想想" {
		t.Errorf("reasoning=%q", msg["reasoning_content"])
	}
	if choices[0].(map[string]any)["finish_reason"] != "stop" {
		t.Errorf("finish_reason=%v", choices[0].(map[string]any)["finish_reason"])
	}
	usage := resp["usage"].(map[string]any)
	if usage["total_tokens"].(float64) != 163 {
		t.Errorf("usage=%v", usage)
	}
}

func TestAggregateSOLOError(t *testing.T) {
	raw := "event:error\ndata:{\"code\":4001,\"message\":\"We're sorry, the param is invalid.\",\"extra\":null}\n\n" +
		"event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"
	_, err := Aggregate(strings.NewReader(raw))
	if err == nil {
		t.Fatal("want error from event:error")
	}
}

func TestParseSOLOLine(t *testing.T) {
	ev, err := ParseSOLOLine("output", `{"response":"hi","reasoning_content":"think","tool_calls":null}`)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Response != "hi" || ev.Reasoning != "think" {
		t.Errorf("ev=%+v", ev)
	}
	if string(ev.ToolCalls) != "null" {
		t.Errorf("tool_calls=%s", ev.ToolCalls)
	}
	ev, err = ParseSOLOLine("done", `{"finish_reason":"stop"}`)
	if err != nil || ev.FinishReason != "stop" {
		t.Errorf("done: %+v %v", ev, err)
	}
}

func TestAggregateSOLOToolCalls(t *testing.T) {
	raw := "event:output\ndata:{\"response\":\"\",\"reasoning_content\":\"\",\"tool_calls\":[{\"id\":\"call_a\",\"type\":\"function\",\"function\":{\"name\":\"get_weather\",\"arguments\":\"{\\\"city\\\":\\\"北京\\\"}\"},\"index\":0}]}\n\n" +
		"event:done\ndata:{\"finish_reason\":\"tool_calls\"}\n\n"
	resp, err := Aggregate(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	choice := resp["choices"].([]any)[0].(map[string]any)
	if choice["finish_reason"] != "tool_calls" {
		t.Errorf("finish_reason=%v", choice["finish_reason"])
	}
	msg := choice["message"].(map[string]any)
	calls, ok := msg["tool_calls"].([]map[string]any)
	if !ok || len(calls) != 1 {
		t.Fatalf("tool_calls=%#v", msg["tool_calls"])
	}
	if calls[0]["id"] != "call_a" {
		t.Errorf("call id=%v", calls[0]["id"])
	}
	fn := calls[0]["function"].(map[string]any)
	if fn["name"] != "get_weather" || fn["arguments"] != `{"city":"北京"}` {
		t.Errorf("fn=%v", fn)
	}
}

func TestStreamConvertsToOpenAIChunks(t *testing.T) {
	rec := httptest.NewRecorder()
	err := Stream(rec, strings.NewReader(soloSSEFixture))
	if err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"object":"chat.completion.chunk"`) {
		t.Errorf("missing chunk object: %q", body)
	}
	if !strings.Contains(body, `"content":"中国"`) {
		t.Errorf("missing content delta: %q", body)
	}
	if !strings.Contains(body, `"reasoning_content"`) {
		t.Errorf("missing reasoning delta: %q", body)
	}
	if !strings.Contains(body, "data: [DONE]") {
		t.Errorf("missing [DONE]: %q", body)
	}
	ct := rec.Header().Get("Content-Type")
	if !strings.Contains(ct, "text/event-stream") {
		t.Errorf("content-type=%q", ct)
	}
}

func TestStreamGuaranteesDone(t *testing.T) {
	rec := httptest.NewRecorder()
	// 上游中断（只有 output，无 done）
	err := Stream(rec, strings.NewReader("event:output\ndata:{\"response\":\"x\",\"reasoning_content\":\"\",\"tool_calls\":null}\n\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec.Body.String(), "data: [DONE]") {
		t.Errorf("missing [DONE]: %q", rec.Body.String())
	}
}

// 上游 SOLO 的 done 帧恒报 finish_reason:"stop"，即使模型发起了工具调用。
// 透传会让下游以为回合已正常结束、不执行工具（表现为“话说一半没了”），
// 2026-10-19 实测 traework 4/4 复现、workbuddy 正常。见过 tool_calls 时必须改写。
func TestStreamToolCallsFinishReason(t *testing.T) {
	toolSSE := "event:output\n" +
		"data:{\"response\":\"\",\"reasoning_content\":\"\",\"tool_calls\":[{\"id\":\"call_1\",\"function_call\":{\"name\":\"echo\",\"arguments\":\"{\\\"text\\\":\\\"hi\\\"}\"}}]}\n\n" +
		"event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"
	rec := httptest.NewRecorder()
	if err := Stream(rec, strings.NewReader(toolSSE)); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"tool_calls"`) {
		t.Fatalf("缺少 tool_calls delta: %q", body)
	}
	if !strings.Contains(body, `"finish_reason":"tool_calls"`) {
		t.Errorf("工具调用回合的 finish_reason 应为 tool_calls，实际: %q", body)
	}
}

// 纯文本回合（无工具调用）必须仍报 stop，不能被误改。
func TestStreamPlainFinishReasonUnchanged(t *testing.T) {
	rec := httptest.NewRecorder()
	if err := Stream(rec, strings.NewReader(soloSSEFixture)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec.Body.String(), `"finish_reason":"stop"`) {
		t.Errorf("无工具调用时应保持 stop: %q", rec.Body.String())
	}
}

// 上游真实截断信号（length）即使伴随工具调用也不得被改写，
// 否则会把“被截断”谎报成“工具调用完成”。
func TestStreamLengthNotMaskedByToolCalls(t *testing.T) {
	toolSSE := "event:output\n" +
		"data:{\"response\":\"\",\"reasoning_content\":\"\",\"tool_calls\":[{\"id\":\"call_1\",\"function_call\":{\"name\":\"echo\",\"arguments\":\"{}\"}}]}\n\n" +
		"event:done\ndata:{\"finish_reason\":\"length\"}\n\n"
	rec := httptest.NewRecorder()
	if err := Stream(rec, strings.NewReader(toolSSE)); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"finish_reason":"length"`) {
		t.Errorf("截断信号不得被改写: %q", body)
	}
	if strings.Contains(body, `"finish_reason":"tool_calls"`) {
		t.Errorf("length 回合不应被改成 tool_calls: %q", body)
	}
}

// 非流式路径同一处上游伪装：聚合出的 response 也必须报 tool_calls，
// 否则只用非流式的客户端（--no-stream / SDK 默认）拿到的仍是 stop，工具不执行。
func TestAggregateToolCallsFinishReason(t *testing.T) {
	toolSSE := "event:output\ndata:{\"response\":\"\",\"tool_calls\":[{\"id\":\"call_1\",\"function_call\":{\"name\":\"echo\",\"arguments\":\"{}\"}}]}\n\n" +
		"event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"
	resp, err := Aggregate(strings.NewReader(toolSSE))
	if err != nil {
		t.Fatal(err)
	}
	ch := resp["choices"].([]any)[0].(map[string]any)
	if ch["finish_reason"] != "tool_calls" {
		t.Errorf("finish_reason=%v want tool_calls", ch["finish_reason"])
	}
	if ch["message"].(map[string]any)["tool_calls"] == nil {
		t.Error("tool_calls 应保留在 message 里")
	}
}

// 空数组 tool_calls 不算工具回合：纯文本回复必须仍报 stop，不能被误改成 tool_calls。
func TestStreamEmptyToolCallsStaysStop(t *testing.T) {
	raw := "event:output\ndata:{\"response\":\"你好\",\"tool_calls\":[]}\n\n" +
		"event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"
	rec := httptest.NewRecorder()
	if err := Stream(rec, strings.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec.Body.String(), `"finish_reason":"stop"`) {
		t.Errorf("空 tool_calls 不该改成 tool_calls: %q", rec.Body.String())
	}
}

func TestPrepareBodyToolsParametersStringified(t *testing.T) {
	src := `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"get_weather","description":"weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}]}`
	out := PrepareBody([]byte(src))
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	tools, ok := obj["tools"].([]any)
	if !ok || len(tools) == 0 {
		t.Fatalf("tools missing: %#v", obj["tools"])
	}
	tool, _ := tools[0].(map[string]any)
	fn, _ := tool["function"].(map[string]any)
	params, ok := fn["parameters"].(string)
	if !ok {
		t.Fatalf("parameters should be string, got %T", fn["parameters"])
	}
	if !strings.Contains(params, `"city"`) {
		t.Fatalf("parameters content missing: %s", params)
	}
}

func TestPrepareBodyToolsInvalidEntriesDropped(t *testing.T) {
	src := `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"ok","parameters":{"type":"object"}}},{"bad":1}]}`
	out := PrepareBody([]byte(src))
	var obj map[string]any
	_ = json.Unmarshal(out, &obj)
	tools, ok := obj["tools"].([]any)
	if !ok {
		t.Fatalf("tools should exist")
	}
	if len(tools) != 1 {
		t.Fatalf("invalid entry should be dropped, got %d", len(tools))
	}
}

func TestMergeToolCallSOLOFunctionCall(t *testing.T) {
	// 模拟 SOLO 上游的 function_call 格式(流式两段: 先 name,再 arguments)
	toolCalls := map[int]map[string]any{}
	var order []int
	m1 := json.RawMessage(`[{"index":0,"id":"call_x","type":"function","function_call":{"name":"get_weather","arguments":"{\"city\":\"北京\""}}]`)
	m2 := json.RawMessage(`[{"index":0,"id":"","type":"function","function_call":{"name":"","arguments":"}"}}]`)
	mergeToolCallJSON(toolCalls, &order, m1)
	mergeToolCallJSON(toolCalls, &order, m2)
	if len(order) != 1 || order[0] != 0 {
		t.Fatalf("order=%v", order)
	}
	m := toolCalls[0]
	if m["id"] != "call_x" || m["type"] != "function" {
		t.Fatalf("id/type: %#v", m)
	}
	fn, ok := m["function"].(map[string]any)
	if !ok {
		t.Fatalf("function missing: %#v", m)
	}
	if fn["name"] != "get_weather" {
		t.Fatalf("name=%v", fn["name"])
	}
	args, _ := fn["arguments"].(string)
	if args != `{"city":"北京"}` {
		t.Fatalf("arguments=%q", args)
	}
}

func TestMergeToolCallStripsSOLOFields(t *testing.T) {
	toolCalls := map[int]map[string]any{}
	var order []int
	m := json.RawMessage(`[{"index":0,"id":"call_y","type":"function","function_call":{"name":"skill_view","arguments":"{\"name\":\"x\"}","namespace":"trae","partial_arguments":null}}]`)
	mergeToolCallJSON(toolCalls, &order, m)
	fn, _ := toolCalls[0]["function"].(map[string]any)
	if _, has := fn["namespace"]; has {
		t.Error("namespace should be stripped")
	}
	if _, has := fn["partial_arguments"]; has {
		t.Error("partial_arguments should be stripped")
	}
	if fn["name"] != "skill_view" {
		t.Errorf("name=%v", fn["name"])
	}
}

func TestPrepareBodyAssistantToolCallsToFunctionCall(t *testing.T) {
	src := `{"model":"glm-5.2","messages":[
	  {"role":"user","content":"hi"},
	  {"role":"assistant","content":null,"tool_calls":[{"id":"call_x","type":"function","function":{"name":"skill_view","arguments":"{\"name\":\"hermes-agent\"}"}}]},
	  {"role":"tool","tool_call_id":"call_x","content":"skill content"}
	],"tools":[{"type":"function","function":{"name":"skill_view"}}]}`
	out := PrepareBody([]byte(src))
	var obj map[string]any
	_ = json.Unmarshal(out, &obj)
	msgs := obj["messages"].([]any)
	assistant := msgs[1].(map[string]any)
	tcs := assistant["tool_calls"].([]any)
	tc := tcs[0].(map[string]any)
	if _, has := tc["function"]; has {
		t.Error("function should be converted to function_call")
	}
	fc, ok := tc["function_call"].(map[string]any)
	if !ok {
		t.Fatalf("function_call missing: %#v", tc)
	}
	if fc["name"] != "skill_view" {
		t.Errorf("function_call.name=%v", fc["name"])
	}
}

func TestPrepareBodyToolCallWithoutNameDropped(t *testing.T) {
	src := `{"model":"glm-5.2","messages":[
	  {"role":"user","content":"hi"},
	  {"role":"assistant","tool_calls":[{"id":"call_bad","type":"function","function":{"arguments":"{}"}}]}
	]}`
	out := PrepareBody([]byte(src))
	var obj map[string]any
	_ = json.Unmarshal(out, &obj)
	msgs := obj["messages"].([]any)
	assistant := msgs[1].(map[string]any)
	if _, has := assistant["tool_calls"]; has {
		t.Error("tool_call without name should be dropped")
	}
}
