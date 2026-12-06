package upstream

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// 从 SSE 响应体里取出所有 data: 负载（跳过注释帧），返回解析后的 map 列表 + 是否见过 [DONE]。
func parseSSEBody(t *testing.T, body string) ([]map[string]any, bool) {
	t.Helper()
	var out []map[string]any
	sawDone := false
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			sawDone = true
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(payload), &m); err != nil {
			t.Fatalf("帧不是合法 JSON: %v\n%s", err, payload)
		}
		out = append(out, m)
	}
	return out, sawDone
}

func deltaOf(t *testing.T, chunk map[string]any) map[string]any {
	t.Helper()
	ch, ok := chunk["choices"].([]any)
	if !ok || len(ch) == 0 {
		t.Fatalf("chunk 没有 choices: %v", chunk)
	}
	c0 := ch[0].(map[string]any)
	d, _ := c0["delta"].(map[string]any)
	return d
}

func aggFinishOf(t *testing.T, chunk map[string]any) string {
	t.Helper()
	ch, ok := chunk["choices"].([]any)
	if !ok || len(ch) == 0 {
		return ""
	}
	c0 := ch[0].(map[string]any)
	s, _ := c0["finish_reason"].(string)
	return s
}

// 纯正文：role 帧 → content 帧 → 收尾帧，且只有一个 [DONE]。
func TestStreamAggregatedContent(t *testing.T) {
	resp := map[string]any{
		"id": "chatcmpl-x", "object": "chat.completion", "created": int64(1700000000), "model": "",
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": "你好"},
			"finish_reason": "stop",
		}},
	}
	rec := httptest.NewRecorder()
	if err := StreamAggregated(rec, resp, &StreamStat{}, "glm-5.2"); err != nil {
		t.Fatalf("合成失败: %v", err)
	}
	chunks, done := parseSSEBody(t, rec.Body.String())
	if !done {
		t.Fatal("缺少 [DONE]")
	}
	if len(chunks) < 3 {
		t.Fatalf("帧数太少: %d", len(chunks))
	}
	if got := deltaOf(t, chunks[0])["role"]; got != "assistant" {
		t.Fatalf("首帧应为 role=assistant，实际 %v", got)
	}
	found := false
	for _, c := range chunks {
		if deltaOf(t, c)["content"] == "你好" {
			found = true
		}
	}
	if !found {
		t.Fatal("没有下发正文")
	}
	if got := aggFinishOf(t, chunks[len(chunks)-1]); got != "stop" {
		t.Fatalf("末帧 finish_reason 应为 stop，实际 %q", got)
	}
	// 只有一个 [DONE]：统计原始文本里出现次数。
	if n := strings.Count(rec.Body.String(), "data: [DONE]"); n != 1 {
		t.Fatalf("[DONE] 应只出现一次，实际 %d", n)
	}
}

// 思考链：reasoning_content 必须单独成帧，且在正文之前（客户端靠这个顺序建 reasoning item）。
func TestStreamAggregatedReasoningBeforeContent(t *testing.T) {
	resp := map[string]any{
		"id": "c1", "object": "chat.completion", "created": int64(1),
		"choices": []any{map[string]any{
			"index": 0,
			"message": map[string]any{
				"role": "assistant", "content": "答案", "reasoning_content": "思考",
			},
			"finish_reason": "stop",
		}},
	}
	rec := httptest.NewRecorder()
	if err := StreamAggregated(rec, resp, &StreamStat{}, "m"); err != nil {
		t.Fatal(err)
	}
	chunks, _ := parseSSEBody(t, rec.Body.String())
	ri, ci := -1, -1
	for i, c := range chunks {
		d := deltaOf(t, c)
		if d["reasoning_content"] == "思考" {
			ri = i
		}
		if d["content"] == "答案" {
			ci = i
		}
	}
	if ri < 0 || ci < 0 {
		t.Fatalf("reasoning=%d content=%d，两帧都要有", ri, ci)
	}
	if ri > ci {
		t.Fatal("reasoning_content 必须在正文之前")
	}
}

// tool_calls 必须是**流式形状**（delta.tool_calls 带 index/id/function），
// 不能是 message 形状。塞错形状客户端会认为「模型没调工具」。
func TestStreamAggregatedToolCallsStreamShape(t *testing.T) {
	tcs := []map[string]any{{
		"id":   "call_abc",
		"type": "function",
		"function": map[string]any{
			"name":      "get_weather",
			"arguments": `{"city":"SH"}`,
		},
	}}
	resp := map[string]any{
		"id": "c2", "object": "chat.completion", "created": int64(1),
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": "", "tool_calls": tcs},
			"finish_reason": "tool_calls",
		}},
	}
	rec := httptest.NewRecorder()
	if err := StreamAggregated(rec, resp, &StreamStat{}, "m"); err != nil {
		t.Fatal(err)
	}
	chunks, _ := parseSSEBody(t, rec.Body.String())
	var tc []any
	for _, c := range chunks {
		if v, ok := deltaOf(t, c)["tool_calls"].([]any); ok {
			tc = v
		}
	}
	if len(tc) != 1 {
		t.Fatalf("应下发 1 个 tool_call，实际 %d", len(tc))
	}
	entry := tc[0].(map[string]any)
	if entry["index"] != float64(0) {
		t.Fatalf("index 应为 0，实际 %v", entry["index"])
	}
	if entry["id"] != "call_abc" {
		t.Fatalf("id 丢失: %v", entry["id"])
	}
	fn, ok := entry["function"].(map[string]any)
	if !ok {
		t.Fatal("function 缺失")
	}
	if fn["name"] != "get_weather" {
		t.Fatalf("function.name 丢失: %v", fn["name"])
	}
	if fn["arguments"] != `{"city":"SH"}` {
		t.Fatalf("arguments 被改坏: %v", fn["arguments"])
	}
	if got := aggFinishOf(t, chunks[len(chunks)-1]); got != "tool_calls" {
		t.Fatalf("末帧 finish_reason 应为 tool_calls，实际 %q", got)
	}
}

// usage 必须挂在收尾帧上（客户端从最后一帧读用量）。
func TestStreamAggregatedUsageOnFinalChunk(t *testing.T) {
	resp := map[string]any{
		"id": "c3", "object": "chat.completion", "created": int64(1),
		"choices": []any{map[string]any{
			"index": 0, "message": map[string]any{"role": "assistant", "content": "x"},
			"finish_reason": "stop",
		}},
		"usage": map[string]any{"prompt_tokens": float64(10), "completion_tokens": float64(2)},
	}
	rec := httptest.NewRecorder()
	if err := StreamAggregated(rec, resp, &StreamStat{}, "m"); err != nil {
		t.Fatal(err)
	}
	chunks, _ := parseSSEBody(t, rec.Body.String())
	last := chunks[len(chunks)-1]
	u, ok := last["usage"].(map[string]any)
	if !ok {
		t.Fatal("末帧没有 usage")
	}
	if u["prompt_tokens"] != float64(10) {
		t.Fatalf("usage 内容不对: %v", u)
	}
}

// model 字段必须回填客户端请求的模型名（上游 SOLO 帧里恒为空）。
func TestStreamAggregatedEchoesModel(t *testing.T) {
	resp := map[string]any{
		"id": "c4", "object": "chat.completion", "created": int64(1),
		"choices": []any{map[string]any{
			"index": 0, "message": map[string]any{"role": "assistant", "content": "x"},
			"finish_reason": "stop",
		}},
	}
	rec := httptest.NewRecorder()
	if err := StreamAggregated(rec, resp, &StreamStat{}, "glm-5.4"); err != nil {
		t.Fatal(err)
	}
	chunks, _ := parseSSEBody(t, rec.Body.String())
	for _, c := range chunks {
		if c["model"] != "glm-5.4" {
			t.Fatalf("model 未回填: %v", c["model"])
		}
	}
}
