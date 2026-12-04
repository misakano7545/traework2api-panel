package session

import (
	"encoding/json"
	"testing"
)

func parse(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("解析失败: %v (%s)", err, b)
	}
	return m
}

// TestInjectAddsConversationID —— 客户端没带时补上派生键。
func TestInjectAddsConversationID(t *testing.T) {
	out := InjectConversationID([]byte(`{"messages":[{"role":"user","content":"hi"}]}`), "d-abc")
	if got := parse(t, out)["conversation_id"]; got != "d-abc" {
		t.Fatalf("conversation_id=%v，期望 d-abc", got)
	}
}

// TestInjectKeepsExisting —— 已有则一律不动（客户端比自己准）。
func TestInjectKeepsExisting(t *testing.T) {
	cases := []string{
		`{"conversation_id":"client-1"}`,
		`{"conversationId":"client-2"}`,
		`{"metadata":{"conversation_id":"client-3"}}`,
		`{"metadata":{"conversationId":"client-4"}}`,
	}
	for _, c := range cases {
		out := InjectConversationID([]byte(c), "d-abc")
		if string(out) != c {
			t.Fatalf("已有会话键被改写：%s → %s", c, out)
		}
	}
}

// TestInjectEmptyKeyNoop —— 派生不出键时不改写（纯图片请求等）。
func TestInjectEmptyKeyNoop(t *testing.T) {
	in := []byte(`{"messages":[]}`)
	if out := InjectConversationID(in, ""); string(out) != string(in) {
		t.Fatalf("空键不应改写，得到 %s", out)
	}
}

// TestInjectBadJSONNoop —— 解析失败原样返回，绝不把请求改坏。
func TestInjectBadJSONNoop(t *testing.T) {
	in := []byte(`{not json`)
	if out := InjectConversationID(in, "d-abc"); string(out) != string(in) {
		t.Fatalf("坏 JSON 不应改写")
	}
}

// TestInjectPreservesOtherFields —— 补键不能丢原有字段（工具/stream 等）。
func TestInjectPreservesOtherFields(t *testing.T) {
	in := []byte(`{"stream":true,"tools":[{"type":"function"}],"messages":[{"role":"user","content":"x"}]}`)
	m := parse(t, InjectConversationID(in, "d-abc"))
	if m["stream"] != true {
		t.Fatal("stream 丢失")
	}
	if _, ok := m["tools"].([]any); !ok {
		t.Fatal("tools 丢失")
	}
}
