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

// TestInjectAddsSessionID —— 客户端没带时补上派生键。
func TestInjectAddsSessionID(t *testing.T) {
	out := InjectSessionID([]byte(`{"messages":[{"role":"user","content":"hi"}]}`), "d-abc")
	if got := parse(t, out)["session_id"]; got != "d-abc" {
		t.Fatalf("session_id=%v，期望 d-abc", got)
	}
}

// TestInjectKeepsExisting —— 已有则一律不动（客户端比自己准）。
func TestInjectKeepsExisting(t *testing.T) {
	// 只认顶层：这两个是上游真正会读的位置，客户端给了就不能动。
	for _, c := range []string{
		`{"session_id":"client-1"}`,
		`{"sessionId":"client-2"}`,
	} {
		out := InjectSessionID([]byte(c), "d-abc")
		if string(out) != c {
			t.Fatalf("顶层已有会话键却被改写：%s → %s", c, out)
		}
	}
}

// TestInjectIgnoresMetadataKey —— metadata 里的同名键是客户端私有约定，
// 上游不读它；把它当「已有」会让注入静默失效（这是实现时真踩到的）。
func TestInjectIgnoresMetadataKey(t *testing.T) {
	in := []byte(`{"metadata":{"session_id":"client-3"}}`)
	out := InjectSessionID(in, "d-abc")
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("输出不是合法 JSON: %s", out)
	}
	if m["session_id"] != "d-abc" {
		t.Fatalf("metadata 里有时仍应注入顶层，得到 %s", out)
	}
	// metadata 本身不能被破坏
	meta, ok := m["metadata"].(map[string]any)
	if !ok || meta["session_id"] != "client-3" {
		t.Fatalf("metadata 被改动: %s", out)
	}
}

// TestInjectEmptyKeyNoop —— 派生不出键时不改写（纯图片请求等）。
func TestInjectEmptyKeyNoop(t *testing.T) {
	in := []byte(`{"messages":[]}`)
	if out := InjectSessionID(in, ""); string(out) != string(in) {
		t.Fatalf("空键不应改写，得到 %s", out)
	}
}

// TestInjectBadJSONNoop —— 解析失败原样返回，绝不把请求改坏。
func TestInjectBadJSONNoop(t *testing.T) {
	in := []byte(`{not json`)
	if out := InjectSessionID(in, "d-abc"); string(out) != string(in) {
		t.Fatalf("坏 JSON 不应改写")
	}
}

// TestInjectPreservesOtherFields —— 补键不能丢原有字段（工具/stream 等）。
func TestInjectPreservesOtherFields(t *testing.T) {
	in := []byte(`{"stream":true,"tools":[{"type":"function"}],"messages":[{"role":"user","content":"x"}]}`)
	m := parse(t, InjectSessionID(in, "d-abc"))
	if m["stream"] != true {
		t.Fatal("stream 丢失")
	}
	if _, ok := m["tools"].([]any); !ok {
		t.Fatal("tools 丢失")
	}
}
