package upstream

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// soloSSE 一段最小的 SOLO 上游流：内容 + token_usage + done。
const creditFrameSSE = "" +
	"event:output\ndata:{\"response\":\"hi\"}\n\n" +
	"event:token_usage\ndata:{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}\n\n" +
	"event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"

// parseDataFrames 取出所有 `data: {...}` 的 JSON 对象（跳过 [DONE] 与注释帧）。
func parseDataFrames(t *testing.T, body string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		p := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if p == "" || p == "[DONE]" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(p), &m); err != nil {
			t.Fatalf("bad frame %q: %v", p, err)
		}
		out = append(out, m)
	}
	return out
}

// TestStreamSettleUsageFrames 挂了 SettleUsage（credits_enabled）时，收尾帧序对齐
// magpie trae 插件：finish 帧不带 usage → 回调结算（就地补 credit）→ 独立
// usage-only 帧（choices:[]）→ [DONE]；且回调恰好一次、发生在 finish 帧之后。
func TestStreamSettleUsageFrames(t *testing.T) {
	rr := httptest.NewRecorder()
	stat := &StreamStat{}
	calls := 0
	stat.SettleUsage = func(u map[string]any) {
		calls++
		u["credit"] = 0.42
	}
	if _, err := StreamWithErrorModel(rr, strings.NewReader(creditFrameSSE), nil, stat, "m"); err != nil {
		t.Fatalf("stream: %v", err)
	}
	if calls != 1 {
		t.Fatalf("SettleUsage called %d times, want 1", calls)
	}
	frames := parseDataFrames(t, rr.Body.String())

	finishIdx, usageIdx := -1, -1
	for i, f := range frames {
		ch, _ := f["choices"].([]any)
		if len(ch) == 0 {
			if _, has := f["usage"]; has {
				usageIdx = i
			}
			continue
		}
		c0, _ := ch[0].(map[string]any)
		if c0["finish_reason"] == "stop" {
			finishIdx = i
			if _, has := f["usage"]; has {
				t.Fatalf("finish frame must not carry usage in settle mode: %v", f)
			}
		} else if _, has := f["usage"]; has {
			t.Fatalf("non-finish frame carries usage: %v", f)
		}
	}
	if finishIdx < 0 || usageIdx < 0 {
		t.Fatalf("missing finish(%d) or usage-only(%d) frame: %s", finishIdx, usageIdx, rr.Body.String())
	}
	if usageIdx <= finishIdx {
		t.Fatalf("usage frame (%d) must come after finish frame (%d)", usageIdx, finishIdx)
	}
	u, _ := frames[usageIdx]["usage"].(map[string]any)
	if u["credit"] != 0.42 {
		t.Fatalf("usage.credit=%v want 0.42", u["credit"])
	}
}

// TestStreamNoSettleKeepsFinishFrameUsage 未挂 SettleUsage（默认关闭）时保持既有
// 行为：usage 挂在 finish 帧上，且不出现空 choices 的额外帧——零行为变化。
func TestStreamNoSettleKeepsFinishFrameUsage(t *testing.T) {
	rr := httptest.NewRecorder()
	stat := &StreamStat{}
	if _, err := StreamWithErrorModel(rr, strings.NewReader(creditFrameSSE), nil, stat, "m"); err != nil {
		t.Fatalf("stream: %v", err)
	}
	frames := parseDataFrames(t, rr.Body.String())
	sawFinish := false
	for _, f := range frames {
		ch, _ := f["choices"].([]any)
		if len(ch) == 0 {
			t.Fatalf("unexpected empty-choices frame in default mode: %v", f)
		}
		c0, _ := ch[0].(map[string]any)
		if c0["finish_reason"] == "stop" {
			sawFinish = true
			if _, has := f["usage"]; !has {
				t.Fatalf("finish frame should carry usage in default mode: %v", f)
			}
		}
	}
	if !sawFinish {
		t.Fatalf("no finish frame: %s", rr.Body.String())
	}
}
