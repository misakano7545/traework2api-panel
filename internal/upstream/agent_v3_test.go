package upstream

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"traework2api/internal/auth"
)

func TestFlattenAgentV3MessagesBasic(t *testing.T) {
	msgs := []any{
		map[string]any{"role": "system", "content": "你是助手"},
		map[string]any{"role": "user", "content": "你好"},
		map[string]any{
			"role": "assistant", "content": nil,
			"tool_calls": []any{map[string]any{
				"id": "c1",
				"function": map[string]any{
					"name":      "get_weather",
					"arguments": `{"city":"北京"}`,
				},
			}},
		},
		map[string]any{"role": "tool", "tool_call_id": "c1", "content": "晴 25度"},
	}
	prompt, sys, err := FlattenAgentV3Messages(msgs)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if sys != "你是助手" {
		t.Errorf("system=%q", sys)
	}
	want := "User: 你好\n\n" +
		`Assistant:` + "\n" +
		`[Assistant called tool get_weather (call_id=c1) with arguments: {"city":"北京"}]` + "\n\n" +
		"Tool result (call_id=c1, name=get_weather):\n晴 25度"
	if prompt != want {
		t.Errorf("prompt mismatch\n got=%q\nwant=%q", prompt, want)
	}
}

func TestFlattenAgentV3MessagesTextParts(t *testing.T) {
	msgs := []any{
		map[string]any{"role": "developer", "content": []any{
			map[string]any{"type": "text", "text": "dev rule"},
		}},
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "第一段"},
			map[string]any{"type": "input_text", "text": "第二段"},
		}},
	}
	prompt, sys, err := FlattenAgentV3Messages(msgs)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if sys != "dev rule" {
		t.Errorf("system=%q", sys)
	}
	if prompt != "User: 第一段\n第二段" {
		t.Errorf("prompt=%q", prompt)
	}
}

func TestFlattenAgentV3MessagesRejectsImages(t *testing.T) {
	msgs := []any{
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "看图"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA"}},
		}},
	}
	_, _, err := FlattenAgentV3Messages(msgs)
	var ae *AgentV3Error
	if !errors.As(err, &ae) {
		t.Fatalf("want *AgentV3Error for image, got %v", err)
	}
}

func TestFlattenAgentV3MessagesRequiresNonSystem(t *testing.T) {
	msgs := []any{map[string]any{"role": "system", "content": "only system"}}
	_, _, err := FlattenAgentV3Messages(msgs)
	var ae *AgentV3Error
	if !errors.As(err, &ae) {
		t.Fatalf("want *AgentV3Error, got %v", err)
	}
}

func TestBuildAgentV3ToolSpecs(t *testing.T) {
	payload := map[string]any{
		"tools": []any{
			map[string]any{"type": "function", "function": map[string]any{
				"name": "get_weather", "description": "查天气",
				"parameters": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
			}},
			map[string]any{"type": "function", "function": map[string]any{
				"name": "get_weather", "description": "dup",
			}},
			map[string]any{"function": map[string]any{"name": "other"}},
		},
	}
	servers, names, allowed := BuildAgentV3ToolSpecs(payload)
	if len(servers) != 1 {
		t.Fatalf("servers len=%d", len(servers))
	}
	srv := servers[0].(map[string]any)
	if srv["server_name"] != "client" || srv["defer_loading_server_name"] != "client" {
		t.Errorf("server shape: %+v", srv)
	}
	tools := srv["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("tools len=%d want 2 (dup removed)", len(tools))
	}
	first := tools[0].(map[string]any)
	if first["name"] != "get_weather" || first["full_label"] != "client_get_weather" {
		t.Errorf("tool[0]=%+v", first)
	}
	if _, ok := first["input_schema"].(string); !ok {
		t.Errorf("input_schema should be JSON string: %#v", first["input_schema"])
	}
	cn := names["client"].([]string)
	if len(cn) != 2 || cn[0] != "get_weather" || cn[1] != "other" {
		t.Errorf("names=%v", names)
	}
	if len(allowed) != 2 {
		t.Errorf("allowed=%v", allowed)
	}

	// tool_choice: none → 空
	if s, n, a := BuildAgentV3ToolSpecs(map[string]any{"tools": payload["tools"], "tool_choice": "none"}); len(s) != 0 || len(n) != 0 || len(a) != 0 {
		t.Errorf("tool_choice=none should be empty: %v %v %v", s, n, a)
	}
	// tool_choice: 指定函数 → 只剩该工具
	s2, _, a2 := BuildAgentV3ToolSpecs(map[string]any{"tools": payload["tools"], "tool_choice": map[string]any{"type": "function", "function": map[string]any{"name": "other"}}})
	if len(s2) != 1 || len(a2) != 1 || a2[0] != "other" {
		t.Errorf("choice filter failed: %v %v", s2, a2)
	}
}

func TestDeriveConversationIDSessionAndStability(t *testing.T) {
	msgs := []any{map[string]any{"role": "user", "content": "你好世界"}}
	id1 := DeriveConversationID(msgs, "", "")
	id2 := DeriveConversationID(msgs, "", "")
	if id1 != id2 {
		t.Fatalf("not deterministic: %q vs %q", id1, id2)
	}
	if len(id1) != 36 || id1[14] != '4' {
		t.Errorf("not uuid-v4 like: %q", id1)
	}
	if got := DeriveConversationID(msgs, "sess-abc", "scope1"); got == id1 || len(got) != 36 {
		t.Errorf("explicit session should change id: %q", got)
	}
	if got := DeriveConversationID(msgs, "sess-abc", "scope1"); got != DeriveConversationID(msgs, "sess-abc", "scope1") {
		t.Errorf("explicit session not stable")
	}
}

func TestAgentV3Effort(t *testing.T) {
	cases := []struct {
		model string
		pay   map[string]any
		want  string
	}{
		{"deepseek-v4.1-flash", nil, "high"},
		{"deepseek-v4.1-flash-max", map[string]any{}, "extra_high"},
		{"deepseek-v4.1-flash__max", map[string]any{}, "extra_high"},
		{"m", map[string]any{"reasoning_effort": "low"}, "light"},
		{"m", map[string]any{"reasoning_effort": "minimal"}, "light"},
		{"m", map[string]any{"reasoning_effort": "medium"}, "high"},
		{"m", map[string]any{"reasoning_effort": "xhigh"}, "extra_high"},
		{"m-max", map[string]any{"reasoning_effort": "none"}, ""},
		{"m", map[string]any{"reasoning": "high"}, "high"},
	}
	for _, c := range cases {
		if got := AgentV3Effort(c.model, c.pay); got != c.want {
			t.Errorf("AgentV3Effort(%q,%v)=%q want %q", c.model, c.pay, got, c.want)
		}
	}
}

func TestBuildAgentV3RequestBody(t *testing.T) {
	acct := &auth.Auth{UID: "u1", AccessToken: "tok-abc", DeviceID: "dev1", MachineID: "mid1", ExpiresAt: 9999999999}
	payload := map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "系统提示"},
			map[string]any{"role": "user", "content": "你好"},
		},
		"tools": []any{
			map[string]any{"type": "function", "function": map[string]any{"name": "get_weather", "description": "查天气"}},
		},
	}
	now := time.Date(2026, 12, 22, 10, 30, 0, 0, time.UTC)
	req, err := BuildAgentV3Request(acct, payload, AgentV3Options{
		ModelKey: "deepseek-v4.1-flash", Effort: "high", Now: now, ExplicitSession: "sess-1",
	})
	if err != nil {
		t.Fatalf("BuildAgentV3Request: %v", err)
	}
	if len(req.AllowedNames) != 1 || req.AllowedNames[0] != "get_weather" {
		t.Errorf("allowed=%v", req.AllowedNames)
	}
	var body map[string]any
	if err := json.Unmarshal(req.Body, &body); err != nil {
		t.Fatalf("body not json: %v", err)
	}
	checks := map[string]string{
		"config_name":            "deepseek-v4.1-flash",
		"model_name":             "deepseek-v4.1-flash",
		"user_id":                "u1",
		"device_id":              "dev1",
		"agent_type":             "solo_agent",
		"function":               "solo_agent",
		"agent_version":          "v3",
		"reasoning_effort_level": "high",
		"conversation_id":        req.ConversationID,
		"session_id":             req.SessionID,
	}
	for k, want := range checks {
		if got, _ := body[k].(string); got != want {
			t.Errorf("body[%q]=%q want %q", k, got, want)
		}
	}
	if len(req.SessionID) != 24 {
		t.Errorf("session_id len=%d want 24: %q", len(req.SessionID), req.SessionID)
	}
	if body["mode_type"] != float64(2) {
		t.Errorf("mode_type=%v", body["mode_type"])
	}
	extra, _ := body["extra"].(map[string]any)
	if extra["auth_token"] != "tok-abc" {
		t.Errorf("extra=%v", extra)
	}
	if q, _ := body["query"].(string); !strings.Contains(q, "User: 你好") {
		t.Errorf("query=%q", q)
	}
	uinput, _ := body["user_input"].(map[string]any)
	if uinput["query"] == "" || uinput["messages"] == nil {
		t.Errorf("user_input=%v", uinput)
	}
	rules, _ := body["raw_rules"].([]any)
	if len(rules) != 1 {
		t.Fatalf("raw_rules=%v", rules)
	}
	if rule, _ := rules[0].(map[string]any); rule["file_path"] != "SYSTEM_INSTRUCTIONS.md" || rule["content"] != "系统提示" {
		t.Errorf("raw rule=%v", rules[0])
	}
	rc, _ := body["render_context"].(map[string]any)
	varsStr, _ := rc["variables"].(string)
	var vars map[string]any
	if err := json.Unmarshal([]byte(varsStr), &vars); err != nil {
		t.Fatalf("variables not json: %v", err)
	}
	if vars["powered_by"] != "deepseek-v4.1-flash" {
		t.Errorf("powered_by=%v", vars["powered_by"])
	}
	if vars["date"] != "2026-12-22" {
		t.Errorf("date=%v", vars["date"])
	}
	if ct, _ := vars["current_time"].(string); !strings.HasPrefix(ct, "20261222 00:00:00, ") || !strings.HasSuffix(ct, "Tuesday") {
		t.Errorf("current_time=%q", ct)
	}
	if vars["raw_input"] != "User: 你好" || vars["input"] != "User: 你好" {
		t.Errorf("raw_input/input=%v/%v", vars["raw_input"], vars["input"])
	}
	if vars["custom_agent_prompt"] != "系统提示" {
		t.Errorf("custom_agent_prompt=%v", vars["custom_agent_prompt"])
	}
	if vars["unique_user_id"] != "dev1" {
		t.Errorf("unique_user_id=%v", vars["unique_user_id"])
	}
	if mcp, _ := body["mcp_tool_list"].([]any); len(mcp) != 1 {
		t.Errorf("mcp_tool_list=%v", body["mcp_tool_list"])
	}
}

func TestBuildAgentV3RequestErrors(t *testing.T) {
	payload := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	if _, err := BuildAgentV3Request(&auth.Auth{UID: "u1"}, payload, AgentV3Options{ModelKey: "m"}); err == nil {
		t.Error("empty token should error")
	}
	if _, err := BuildAgentV3Request(nil, payload, AgentV3Options{ModelKey: "m"}); err == nil {
		t.Error("nil account should error")
	}
	acct := &auth.Auth{UID: "u1", AccessToken: "tok"}
	if _, err := BuildAgentV3Request(acct, nil, AgentV3Options{ModelKey: "m"}); err == nil {
		t.Error("nil payload should error")
	}
	if _, err := BuildAgentV3Request(acct, map[string]any{}, AgentV3Options{ModelKey: "m"}); err == nil {
		t.Error("missing messages should error")
	}
	img := map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://x/y.png"}},
	}}}}
	_, err := BuildAgentV3Request(acct, img, AgentV3Options{ModelKey: "m"})
	var ae *AgentV3Error
	if !errors.As(err, &ae) {
		t.Errorf("image should return *AgentV3Error, got %v", err)
	}
}

func TestBuildAgentV3Headers(t *testing.T) {
	acct := &auth.Auth{UID: "u1", AccessToken: "tok", DeviceID: "dev", MachineID: "mid"}
	h := BuildAgentV3Headers(acct, "0011223344556677", "1700000000")
	if got := h.Get("Authorization"); !strings.HasSuffix(got, "tok") || len(got) <= len("tok") {
		t.Errorf("Authorization=%q", got)
	}
	for k, want := range map[string]string{
		"X-Cloudide-Token": "tok", "X-Ide-Token": "tok", "X-Uid": "u1",
		"X-Device-Id": "dev", "X-Machine-Id": "mid",
		"X-App-Id":    "6eefa01c-1036-4c7e-9ca5-d891f63bfcd8",
		"App-Version": "3.4.38", "X-App-Version": "3.4.38", "X-Ide-Version": "3.4.38",
		"X-Ide-Version-Code": "20261124", "X-App-Version-Code": "20261124",
		"X-Request-Pin": "0011223344556677", "X-Requested-At": "1700000000",
		"User-Agent": "TraeClient/TTNet", "Accept": "text/event-stream",
		"X-Device-Type": "windows", "X-User-Region": "CN",
	} {
		if got := h.Get(k); got != want {
			t.Errorf("header %s=%q want %q", k, got, want)
		}
	}
	if tp := h.Get("Traceparent"); !strings.HasPrefix(tp, "00-") || !strings.HasSuffix(tp, "-01") {
		t.Errorf("Traceparent=%q", tp)
	}
}
