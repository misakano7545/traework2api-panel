package upstream

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"traework2api/internal/auth"
)

// SOLO 截断段：completion_tokens=32000（cap 特征）且 done 报 stop（上游对截断的伪装）。
const soloCutSeg = "event:metadata\ndata:{\"model\":\"glm-5.2\",\"session_id\":\"s1\"}\n\n" +
	"event:output\ndata:{\"response\":\"你好\",\"reasoning_content\":\"想\",\"tool_calls\":null}\n\n" +
	"event:token_usage\ndata:{\"prompt_tokens\":10,\"completion_tokens\":32000,\"total_tokens\":32010}\n\n" +
	"event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"

// 续写段：自然收尾（completion 远小于 cap）。
const soloNextSeg = "event:output\ndata:{\"response\":\"继续\",\"tool_calls\":null}\n\n" +
	"event:token_usage\ndata:{\"prompt_tokens\":20,\"completion_tokens\":7,\"total_tokens\":27}\n\n" +
	"event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"

// 正常段：未截断。
const soloNormalSeg = "event:output\ndata:{\"response\":\"你好\",\"tool_calls\":null}\n\n" +
	"event:token_usage\ndata:{\"prompt_tokens\":5,\"completion_tokens\":2,\"total_tokens\":7}\n\n" +
	"event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"

// fakeCutUpstream 第 N 次调用（N=续写次数，段 1 手工喂入）返回脚本化 SOLO SSE，
// 并记录每次实际发出的请求体。
func fakeCutUpstream(t *testing.T, script func(call int) (int, string)) (*Client, *[]string) {
	t.Helper()
	reqs := &[]string{}
	call := 0
	c := testClient(rtFunc(func(r *http.Request) (*http.Response, error) {
		call++
		raw, _ := io.ReadAll(r.Body)
		// 出站对话体现在是 masticate 密文：先解密再记录（断言仍按明文 JSON 写）。
		if pin := r.Header.Get("X-Request-Pin"); pin != "" {
			if plain, err := DecryptChatBody(string(raw), pin, r.Header.Get("X-Requested-At")); err == nil {
				raw = plain
			}
		}
		*reqs = append(*reqs, string(raw))
		status, body := script(call)
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	}))
	return c, reqs
}

func newTestContinueReader(t *testing.T, c *Client, body string, rc io.ReadCloser) *ContinueReader {
	t.Helper()
	a := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	return NewContinueReader(c, a, []byte(body), rc)
}

// TestContinueReaderCutContinues 截断（completion=32000 且 done=stop）→ 同模型续写；
// 客户端可见流：两段正文都在、只留一个 done、usage 为跨段累计。
func TestContinueReaderCutContinues(t *testing.T) {
	c, reqs := fakeCutUpstream(t, func(call int) (int, string) { return 200, soloNextSeg })
	r := newTestContinueReader(t, c, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`,
		io.NopCloser(strings.NewReader(soloCutSeg)))
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	s := string(out)
	if len(*reqs) != 1 {
		t.Fatalf("续写请求数=%d want 1", len(*reqs))
	}
	if !strings.Contains(s, "你好") || !strings.Contains(s, "继续") {
		t.Fatalf("两段正文都应在场:\n%s", s)
	}
	if n := strings.Count(s, "event:done"); n != 1 {
		t.Fatalf("done 事件数=%d want 1（首段 done 应被吞）:\n%s", n, s)
	}
	// usage 改写：completion 跨段求和（32000+7），prompt 取末段（20，不求和：续写段的
	// prompt 已含整段上下文，求和会虚高 N 倍让客户端提前压缩），total 按两者重算。
	last := lastUsageLine(t, s)
	if last["completion_tokens"] != float64(32007) || last["prompt_tokens"] != float64(20) {
		t.Fatalf("合并 usage=%v want completion=32007 prompt=20（末段值）", last)
	}
	if last["total_tokens"] != float64(32027) {
		t.Fatalf("total_tokens=%v want 32027（末段 prompt + 累计 completion）", last["total_tokens"])
	}
	// 续写请求（PrepareBody 后的 SOLO 方言）：同模型 + assistant 已输出内容 + 续写指令 + 原始消息。
	req := (*reqs)[0]
	for _, want := range []string{`"glm-5.2"`, "你好", "从中断处继续输出剩余内容", `"text":"hi"`} {
		if !strings.Contains(req, want) {
			t.Fatalf("续写请求缺少 %q:\n%s", want, req)
		}
	}
	if !strings.Contains(req, `"role":"assistant"`) {
		t.Fatalf("续写请求缺 assistant 消息:\n%s", req)
	}
}

// TestContinueReaderNormalNoContinue 未截断（completion < cap）→ 不续写，事件原样通过。
func TestContinueReaderNormalNoContinue(t *testing.T) {
	c, reqs := fakeCutUpstream(t, func(call int) (int, string) { return 200, soloNextSeg })
	r := newTestContinueReader(t, c, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`,
		io.NopCloser(strings.NewReader(soloNormalSeg)))
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	s := string(out)
	if len(*reqs) != 0 {
		t.Fatalf("续写请求数=%d want 0（未截断）", len(*reqs))
	}
	if !strings.Contains(s, `"response":"你好"`) || strings.Count(s, "event:done") != 1 {
		t.Fatalf("事件应原样通过:\n%s", s)
	}
}

// TestContinueReaderToolCutNoContinue 工具调用分片在场 → 不续写，done 原样通过。
func TestContinueReaderToolCutNoContinue(t *testing.T) {
	seg := "event:output\ndata:{\"response\":\"\",\"tool_calls\":[{\"index\":0,\"function_call\":{\"name\":\"Bash\",\"arguments\":\"{\\\"cmd\\\":\"}}]}\n\n" +
		"event:token_usage\ndata:{\"prompt_tokens\":10,\"completion_tokens\":32000,\"total_tokens\":32010}\n\n" +
		"event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"
	c, reqs := fakeCutUpstream(t, func(call int) (int, string) { return 200, soloNextSeg })
	r := newTestContinueReader(t, c, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`,
		io.NopCloser(strings.NewReader(seg)))
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(*reqs) != 0 {
		t.Fatalf("续写请求数=%d want 0（工具截断不续）", len(*reqs))
	}
	if strings.Count(string(out), "event:done") != 1 {
		t.Fatalf("done 应原样通过:\n%s", out)
	}
}

// TestContinueReaderExplicitLimitNoContinue 客户端显式输出限额 → 不续写。
func TestContinueReaderExplicitLimitNoContinue(t *testing.T) {
	c, reqs := fakeCutUpstream(t, func(call int) (int, string) { return 200, soloNextSeg })
	r := newTestContinueReader(t, c, `{"model":"glm-5.2","max_tokens":4096,"messages":[{"role":"user","content":"hi"}]}`,
		io.NopCloser(strings.NewReader(soloCutSeg)))
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(*reqs) != 0 {
		t.Fatalf("续写请求数=%d want 0（显式限额不续）", len(*reqs))
	}
	if strings.Count(string(out), "event:done") != 1 {
		t.Fatalf("done 应原样通过:\n%s", out)
	}
}

// TestContinueReaderSeg2FailureDegrades 续写请求失败 → 降级：done 回放、不挂死、
// 首段 usage（已改写为累计帧）仍在场。
func TestContinueReaderSeg2FailureDegrades(t *testing.T) {
	c, reqs := fakeCutUpstream(t, func(call int) (int, string) {
		return 500, `{"code":4008,"msg":"quota exceeded"}`
	})
	r := newTestContinueReader(t, c, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`,
		io.NopCloser(strings.NewReader(soloCutSeg)))
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	s := string(out)
	if len(*reqs) != 1 {
		t.Fatalf("续写请求数=%d want 1", len(*reqs))
	}
	if strings.Count(s, "event:done") != 1 {
		t.Fatalf("降级后 done 应回放:\n%s", s)
	}
	if last := lastUsageLine(t, s); last["completion_tokens"] != float64(32000) {
		t.Fatalf("首段 usage 应改写在场: %v", last)
	}
}

// TestContinueReaderCapAtMaxSegments 连续截断封顶：最多 1 次原生 + (maxContinueSegments-1) 次续写。
func TestContinueReaderCapAtMaxSegments(t *testing.T) {
	c, reqs := fakeCutUpstream(t, func(call int) (int, string) { return 200, soloCutSeg })
	r := newTestContinueReader(t, c, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`,
		io.NopCloser(strings.NewReader(soloCutSeg)))
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(*reqs) != maxContinueSegments-1 {
		t.Fatalf("续写请求数=%d want %d（封顶）", len(*reqs), maxContinueSegments-1)
	}
	if strings.Count(string(out), "event:done") != 1 {
		t.Fatalf("封顶后应有且仅有一个 done:\n%s", out)
	}
}

// TestContinueReaderSeamReasoningDropped 续写段自带的 reasoning 对客户端剥离（仅累计）：
// 续写只在已有正文时发生，此时 responses 侧的 message item 已打开，再喂思考会开第二个
// reasoning item，codex 报 OutputTextDelta without active item。纯思考期的静默由
// solosse 的 15s keepalive 注释帧兜住（见 continue.go 那段注释）。
func TestContinueReaderSeamReasoningDropped(t *testing.T) {
	seg2 := "event:output\ndata:{\"response\":\"\",\"reasoning_content\":\"内部思考\",\"tool_calls\":null}\n\n" +
		"event:output\ndata:{\"response\":\"继续\",\"reasoning_content\":\"还想\",\"tool_calls\":null}\n\n" +
		"event:token_usage\ndata:{\"prompt_tokens\":20,\"completion_tokens\":7,\"total_tokens\":27}\n\n" +
		"event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"
	c, _ := fakeCutUpstream(t, func(call int) (int, string) { return 200, seg2 })
	r := newTestContinueReader(t, c, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`,
		io.NopCloser(strings.NewReader(soloCutSeg)))
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	s := string(out)
	if !strings.Contains(s, `"reasoning_content":"想"`) {
		t.Fatalf("段1 思考应在场:\n%s", s)
	}
	if strings.Contains(s, "内部思考") || strings.Contains(s, "还想") {
		t.Fatalf("续写段思考不应外泄:\n%s", s)
	}
	if !strings.Contains(s, `"response":"继续"`) {
		t.Fatalf("续写段正文应在场:\n%s", s)
	}
}

// TestContinueReaderCapTolerance 实际到达值会略超 cap（kimi 实测 32003），>= 判定须容忍。
func TestContinueReaderCapTolerance(t *testing.T) {
	seg := strings.Replace(soloCutSeg, `"completion_tokens":32000`, `"completion_tokens":32003`, 1)
	c, reqs := fakeCutUpstream(t, func(call int) (int, string) { return 200, soloNextSeg })
	r := newTestContinueReader(t, c, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`,
		io.NopCloser(strings.NewReader(seg)))
	if _, err := io.ReadAll(r); err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(*reqs) != 1 {
		t.Fatalf("续写请求数=%d want 1（32003 也应判截断）", len(*reqs))
	}
}

// TestContinueReaderNaturalOverCapNoContinue 自然收尾但 completion 超过 cap（未登记的更大
// cap 模型、或被上游夹过的大额度）：不得当成截断去续写——那会把完整的 done 吞掉再烧一次上下文。
func TestContinueReaderNaturalOverCapNoContinue(t *testing.T) {
	seg := strings.Replace(soloCutSeg, `"completion_tokens":32000`, `"completion_tokens":45000`, 1)
	c, reqs := fakeCutUpstream(t, func(call int) (int, string) { return 200, soloNextSeg })
	r := newTestContinueReader(t, c, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`,
		io.NopCloser(strings.NewReader(seg)))
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(*reqs) != 0 {
		t.Fatalf("续写请求数=%d want 0（45000 不是压线截断）", len(*reqs))
	}
	if strings.Count(string(out), "event:done") != 1 {
		t.Fatalf("done 应原样通过:\n%s", out)
	}
}

// lastUsageLine 取输出里最后一条 token_usage 的载荷。
func lastUsageLine(t *testing.T, s string) map[string]any {
	t.Helper()
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if !strings.HasPrefix(lines[i], "data:") {
			continue
		}
		var obj map[string]any
		payload := strings.TrimPrefix(lines[i], "data:")
		if json.Unmarshal([]byte(payload), &obj) != nil {
			continue
		}
		if _, ok := obj["completion_tokens"]; ok {
			return obj
		}
	}
	t.Fatalf("输出里没有 token_usage 帧:\n%s", s)
	return nil
}

// soloCutNoDoneSeg 干净 EOF 但**没有 done 事件**的段（上游偶发这么收尾）：正文 + usage，无 done。
const soloCutNoDoneSeg = "event:output\ndata:{\"response\":\"半句话\",\"tool_calls\":null}\n\n" +
	"event:token_usage\ndata:{\"prompt_tokens\":10,\"completion_tokens\":1200,\"total_tokens\":1210}\n\n"

// 断流（无 done）盲重试一次：旧行为下 solosse 会补 [DONE]、responses 报 completed，
// 半个回答被伪装成完整答复。这里应当用续写体重发一次，客户端只看到一条完整流。
func TestContinueReaderCutNoDoneBlindRetry(t *testing.T) {
	c, reqs := fakeCutUpstream(t, func(call int) (int, string) { return 200, soloNextSeg })
	r := newTestContinueReader(t, c, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`,
		io.NopCloser(strings.NewReader(soloCutNoDoneSeg)))
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	s := string(out)
	if len(*reqs) != 1 {
		t.Fatalf("盲重试请求数=%d want 1（断流应救一次）", len(*reqs))
	}
	if !strings.Contains((*reqs)[0], "半句话") || !strings.Contains((*reqs)[0], "从中断处继续输出剩余内容") {
		t.Fatalf("盲重试请求应带已输出正文 + 续写指令:\n%s", (*reqs)[0])
	}
	if !strings.Contains(s, "半句话") || !strings.Contains(s, "继续") {
		t.Fatalf("两段正文都应在场:\n%s", s)
	}
	// 只有末段那个 done 是 stop —— 不能出现两条终态，也不能被我们补成 length。
	if n := strings.Count(s, "event:done"); n != 1 {
		t.Fatalf("done 事件数=%d want 1:\n%s", n, s)
	}
	if strings.Contains(s, `"finish_reason":"length"`) {
		t.Fatalf("盲重试成功后不应再补截断终态:\n%s", s)
	}
}

// 断流盲重试失败 → 如实补 finish_reason=length（让 responses 报 incomplete、
// messages 报 max_tokens），不再让 solosse 补个 [DONE] 把截断伪装成完成。
func TestContinueReaderCutNoDoneEmitsLength(t *testing.T) {
	c, reqs := fakeCutUpstream(t, func(call int) (int, string) {
		return 500, `{"code":4008,"msg":"quota exceeded"}`
	})
	r := newTestContinueReader(t, c, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`,
		io.NopCloser(strings.NewReader(soloCutNoDoneSeg)))
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	s := string(out)
	if len(*reqs) != 1 {
		t.Fatalf("盲重试请求数=%d want 1", len(*reqs))
	}
	if n := strings.Count(s, "event:done"); n != 1 {
		t.Fatalf("done 事件数=%d want 1（补一条 length 终态）:\n%s", n, s)
	}
	if !strings.Contains(s, `"finish_reason":"length"`) {
		t.Fatalf("盲重试失败后应补 finish_reason=length:\n%s", s)
	}
	if !strings.Contains(s, "半句话") {
		t.Fatalf("已输出的正文不应丢失:\n%s", s)
	}
}

// 工具分片 + 无 done：不盲重试（残缺参数拼接风险大），但必须补 length 终态，
// 否则下游会把半截 tool_calls 当成可执行的完整调用。
func TestContinueReaderCutNoDoneToolEmitsLength(t *testing.T) {
	seg := "event:output\ndata:{\"response\":\"\",\"tool_calls\":[{\"index\":0,\"function_call\":{\"name\":\"Bash\",\"arguments\":\"{\\\"cmd\\\":\\\"\"}}]}\n\n"
	c, reqs := fakeCutUpstream(t, func(call int) (int, string) { return 200, soloNextSeg })
	r := newTestContinueReader(t, c, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`,
		io.NopCloser(strings.NewReader(seg)))
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(*reqs) != 0 {
		t.Fatalf("工具分片不应盲重试，实际请求数=%d", len(*reqs))
	}
	if !strings.Contains(string(out), `"finish_reason":"length"`) {
		t.Fatalf("工具分片断流应补 length 终态:\n%s", out)
	}
}

// 上游先发 event:error 再 EOF：solosse 已经写过 error 帧 + [DONE]，本层不能再补一条
// done（第二套终态帧会让客户端解析出两个终止）。
func TestContinueReaderErrorThenEOFNoExtraTerminal(t *testing.T) {
	seg := "event:output\ndata:{\"response\":\"说到一半\"}\n\n" +
		"event:error\ndata:{\"code\":4011,\"message\":\"rate limited\"}\n\n"
	c, reqs := fakeCutUpstream(t, func(call int) (int, string) { return 200, soloNextSeg })
	r := newTestContinueReader(t, c, `{"model":"glm-5.2","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`,
		io.NopCloser(strings.NewReader(seg)))
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(*reqs) != 0 {
		t.Fatalf("error 段不应续写，请求数=%d", len(*reqs))
	}
	if strings.Count(string(out), "event:done") != 0 {
		t.Fatalf("error 之后不应再补 done 终态:\n%s", out)
	}
}

// cutReader 先吐一段数据、再报一个非 EOF 的读错误（模拟上游中途断连）。
type cutReader struct {
	data string
	sent bool
	err  error
}

func (c *cutReader) Read(p []byte) (int, error) {
	if !c.sent {
		c.sent = true
		return copy(p, c.data), nil
	}
	return 0, c.err
}

func (c *cutReader) Close() error { return nil }

// 上游中途断连必须把读错误交给上层：吞掉就会被当成「正常收尾」——补一个 [DONE]、
// token_usage 已到就按成功记账，客户端拿到一条看似完整实则截断的回复。
func TestContinueReaderSurfacesTransportError(t *testing.T) {
	c, _ := fakeCutUpstream(t, func(int) (int, string) { return 200, "" })
	// 带 max_tokens → 显式限额不续写，测试不会去打假上游。
	body := `{"model":"glm-5.2","max_tokens":100,"messages":[]}`
	seg := "event:output\ndata:{\"response\":\"半句话\"}\n\n"
	r := newTestContinueReader(t, c, body, &cutReader{data: seg, err: io.ErrUnexpectedEOF})

	out, err := io.ReadAll(r)
	if err == nil || err == io.EOF {
		t.Fatalf("中途断连应把读错误抛给上层，实际 err=%v", err)
	}
	if !strings.Contains(string(out), "半句话") {
		t.Errorf("已写出的字节要先交完再报错，实际 %q", out)
	}
}

// 16000 是 glm-5.3__max 的墙，裸 glm-5.3 没有（实测 2026-11-03：裸名 21569 不截断）。
// 键写成裸名 = 正常回复被误续写。
func TestContinueReaderVariantCap(t *testing.T) {
	seg16k := strings.Replace(soloCutSeg, `"completion_tokens":32000`, `"completion_tokens":16000`, 1)
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"__max 变体 16000 判截断", `{"model":"glm-5.3__max","messages":[]}`, 1},
		{"裸名 16000 不判截断", `{"model":"glm-5.3","messages":[]}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, reqs := fakeCutUpstream(t, func(int) (int, string) { return 200, soloNextSeg })
			r := newTestContinueReader(t, c, tc.body, io.NopCloser(strings.NewReader(seg16k)))
			if _, err := io.ReadAll(r); err != nil {
				t.Fatalf("read: %v", err)
			}
			if len(*reqs) != tc.want {
				t.Fatalf("续写请求数=%d want %d", len(*reqs), tc.want)
			}
		})
	}
}

// config_name 恒是裸 ID，查表必须让变体名先于它，否则变体条目永远查不到。
func TestCutCapVariantBeforeConfigName(t *testing.T) {
	soloCutCaps["glm-5.3"] = 32000
	defer delete(soloCutCaps, "glm-5.3")
	if got := cutCapFor([]byte(`{"model":"glm-5.3__max","config_name":"glm-5.3"}`)); got != 16000 {
		t.Fatalf("cutCap=%d want 16000（变体键被 config_name 遮住）", got)
	}
}

// 续写体按剩余额度下发：原样沿用客户端的 max_tokens，段 2 会再吐一个 cap。
func TestContinueReaderLimitRemaining(t *testing.T) {
	c, reqs := fakeCutUpstream(t, func(int) (int, string) { return 200, soloNextSeg })
	r := newTestContinueReader(t, c,
		`{"model":"glm-5.2","max_tokens":64000,"messages":[]}`,
		io.NopCloser(strings.NewReader(soloCutSeg)))
	if _, err := io.ReadAll(r); err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(*reqs) != 1 {
		t.Fatalf("续写请求数=%d want 1", len(*reqs))
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte((*reqs)[0]), &obj); err != nil {
		t.Fatalf("续写体不是 JSON: %v", err)
	}
	if got := obj["max_tokens"]; got != float64(32000) {
		t.Fatalf("续写 max_tokens=%v want 32000（64000-32000，剩余额度）", got)
	}
}

// 段数随限额扩容但有硬顶：limit=200000 / cap 32000 → ceil=7 → 封顶 4 段 = 3 次续写。
func TestContinueReaderSegBudgetHardCap(t *testing.T) {
	c, reqs := fakeCutUpstream(t, func(int) (int, string) { return 200, soloCutSeg })
	r := newTestContinueReader(t, c,
		`{"model":"glm-5.2","max_tokens":200000,"messages":[]}`,
		io.NopCloser(strings.NewReader(soloCutSeg)))
	if _, err := io.ReadAll(r); err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(*reqs) != maxContinueSegmentsHard-1 {
		t.Fatalf("续写请求数=%d want %d（扩容硬顶）", len(*reqs), maxContinueSegmentsHard-1)
	}
}
