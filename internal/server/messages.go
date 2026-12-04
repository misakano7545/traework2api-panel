// messages.go Anthropic Messages 入站：POST /v1/messages 与 /messages ↔ 现有 chatCompletions。
// ponytail: 不存会话；客户端每轮带全量 messages。上游 reasoning_content 无 signature，
// 作为 thinking 块下发展示；客户端回传的 thinking 块丢弃（不触发签名校验）。
// top_k / cache_control / context_management / betas 上游 chat 没有对应物，丢掉；
// count_tokens 上游也没有，本地估算（见 countTokens）。
// 内置服务端工具（web_search / code_execution / bash_* …）没有本地执行器，丢掉并在 system 里写明。
// usage 缓存字段走 SOLO 直报（cache_read_/cache_creation_input_tokens 原样透出），截断映射 refusal。
package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

func (h *Handler) withAnthropicAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 官方 SDK 用 x-api-key，不是 Bearer。空 Authorization 时提升，再走同一套比较。
		if r.Header.Get("Authorization") == "" {
			if k := r.Header.Get("x-api-key"); k != "" {
				r.Header.Set("Authorization", "Bearer "+k)
			}
		}
		if name, ok := h.authOK(r); !ok {
			// 密钥无效与额度用尽分开回：Anthropic 协议里前者是 authentication_error，
			// 后者对应 rate_limit_error（客户端按 429 退避）。
			if name == "" {
				writeAnthropicError(w, http.StatusUnauthorized, "authentication_error", "missing or invalid API key")
				return
			}
			writeAnthropicError(w, http.StatusTooManyRequests, "rate_limit_error", "daily request quota exhausted for this API key")
			return
		}
		next(w, r)
	}
}

func (h *Handler) messages(w http.ResponseWriter, r *http.Request) {
	body, err := readCappedBody(r)
	if errors.Is(err, errBodyTooLarge) {
		writeAnthropicError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body exceeds 8MB limit")
		return
	}
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "read body: "+err.Error())
		return
	}
	chat, err := messagesToChat(body)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	var peek struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(chat, &peek)
	r2 := r.Clone(r.Context())
	r2.Body = io.NopCloser(bytes.NewReader(chat))
	r2.ContentLength = int64(len(chat))
	rw := &messagesWriter{ResponseWriter: w, stream: peek.Stream}
	defer rw.finish()
	h.chatCompletions(rw, r2)
}

func writeAnthropicError(w http.ResponseWriter, status int, typ, msg string) {
	writeJSON(w, status, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": typ, "message": msg},
	})
}

func messagesToChat(src []byte) ([]byte, error) {
	var obj map[string]any
	if err := json.Unmarshal(src, &obj); err != nil {
		return nil, err
	}
	out := map[string]any{}
	for _, k := range []string{"model", "stream", "temperature", "top_p", "max_tokens", "max_context"} {
		if v, ok := obj[k]; ok {
			out[k] = v
		}
	}
	if v, ok := obj["stop_sequences"]; ok {
		out["stop"] = v
	}
	if md, ok := obj["metadata"].(map[string]any); ok {
		if u, ok := md["user_id"]; ok {
			out["user"] = u
		}
	}
	switch tc := obj["tool_choice"].(type) {
	case string:
		out["tool_choice"] = tc
	case map[string]any:
		if c, ok := mapAnthropicToolChoice(tc); ok {
			out["tool_choice"] = c
		}
		if dis, ok := tc["disable_parallel_tool_use"].(bool); ok && dis {
			out["parallel_tool_calls"] = false
		}
	}
	var tools []any
	var skipped []string
	if raw, ok := obj["tools"].([]any); ok {
		tools, skipped = anthropicTools(raw)
		if len(tools) > 0 {
			out["tools"] = tools
		}
	}
	if e := effortFromMessages(obj); e != "" {
		out["reasoning_effort"] = e
	}
	msgs := []any{}
	if sys := systemText(obj["system"]); sys != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": sys})
	}
	if note := skippedToolsNote(skipped); note != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": note})
	}
	if in, ok := obj["messages"].([]any); ok {
		msgs = append(msgs, convertAnthropicMessages(in)...)
	}
	out["messages"] = msgs
	return json.Marshal(out)
}

// effortFromMessages 把 Messages 的思考档收成上游已有的 reasoning_effort。
// output_config.effort 优先；旧式 budget_tokens 按 Hermes 的档位表折回。
// adaptive / enabled 没带档位时不发明档位，交给上游默认。disabled 显式 none。
func effortFromMessages(obj map[string]any) string {
	if oc, ok := obj["output_config"].(map[string]any); ok {
		if e := asString(oc["effort"]); e != "" {
			return e
		}
	}
	th, _ := obj["thinking"].(map[string]any)
	if th == nil {
		return ""
	}
	switch strings.ToLower(asString(th["type"])) {
	case "disabled":
		return "none"
	case "enabled":
		n, ok := th["budget_tokens"].(float64)
		if !ok || n <= 0 {
			return ""
		}
		switch {
		case n >= 32000:
			return "xhigh"
		case n >= 16000:
			return "high"
		case n >= 8000:
			return "medium"
		default:
			return "low"
		}
	default:
		return ""
	}
}

func skippedToolsNote(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return "These Anthropic server tools are not available here: " + strings.Join(names, ", ") + ". Do not call them."
}

func systemText(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		var b strings.Builder
		for i, p := range t {
			m, ok := p.(map[string]any)
			if !ok {
				continue
			}
			text := asString(m["text"])
			if text == "" {
				continue
			}
			if i > 0 && b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(text)
		}
		return b.String()
	default:
		return ""
	}
}

func mapAnthropicToolChoice(m map[string]any) (any, bool) {
	switch asString(m["type"]) {
	case "auto":
		return "auto", true
	case "any":
		return "required", true
	case "none":
		return "none", true
	case "tool":
		return map[string]any{"type": "function", "function": map[string]any{"name": asString(m["name"])}}, true
	default:
		return nil, false
	}
}

// anthropicTools 只保留客户端自己执行的工具。
// 带 input_schema 的（含 type=custom / 缺 type）原样变成 function。
// 没有 schema 的内置服务端工具没有本地执行器，返回名字供 system 说明，不发给上游。
func anthropicTools(tools []any) (out []any, skipped []string) {
	out = make([]any, 0, len(tools))
	for _, t := range tools {
		m, ok := t.(map[string]any)
		if !ok {
			continue
		}
		if _, ok := m["function"].(map[string]any); ok {
			out = append(out, m)
			continue
		}
		if _, ok := m["input_schema"]; !ok {
			if n := toolLabel(m); n != "" {
				skipped = append(skipped, n)
			}
			continue
		}
		fn := map[string]any{"name": asString(m["name"])}
		if d, ok := m["description"]; ok {
			fn["description"] = d
		}
		fn["parameters"] = m["input_schema"]
		out = append(out, map[string]any{"type": "function", "function": fn})
	}
	return out, skipped
}

func toolLabel(m map[string]any) string {
	if n := asString(m["name"]); n != "" {
		return n
	}
	return asString(m["type"])
}

func convertAnthropicMessages(in []any) []any {
	var out, toolImgs []any
	// 工具结果里的图片另起一条 user 消息（Chat 的 tool 消息不许带图），且必须等
	// 这批工具结果全部落地 —— 插在 assistant.tool_calls 与它的 tool 消息之间会
	// 打断配对（并行工具调用判 11148）。
	flushImgs := func() {
		if len(toolImgs) == 0 {
			return
		}
		out = append(out, map[string]any{
			"role":    "user",
			"content": append([]any{map[string]any{"type": "text", "text": toolImagePlaceholder}}, toolImgs...),
		})
		toolImgs = nil
	}
	for _, it := range in {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		role := asString(m["role"])
		if role == "" {
			role = "user"
		}
		if blocks, isBlocks := m["content"].([]any); !isBlocks || !hasToolResult(blocks) {
			flushImgs()
		}
		switch c := m["content"].(type) {
		case string:
			out = append(out, map[string]any{"role": role, "content": c})
		case []any:
			msgs, imgs := blocksToMessages(role, c)
			out = append(out, msgs...)
			toolImgs = append(toolImgs, imgs...)
		default:
			if s := asString(m["content"]); s != "" {
				out = append(out, map[string]any{"role": role, "content": s})
			}
		}
	}
	flushImgs()
	return out
}

// hasToolResult 本条消息是否含 tool_result 块（图片消息要等这类消息处理完再落地）。
func hasToolResult(blocks []any) bool {
	for _, b := range blocks {
		if m, ok := b.(map[string]any); ok && asString(m["type"]) == "tool_result" {
			return true
		}
	}
	return false
}

func blocksToMessages(role string, blocks []any) (msgs []any, imgs []any) {
	var toolCalls, toolMsgs, parts []any
	var texts []string
	hasNonText := false
	for _, b := range blocks {
		m, ok := b.(map[string]any)
		if !ok {
			continue
		}
		switch asString(m["type"]) {
		case "thinking", "redacted_thinking":
			continue
		case "tool_use", "server_tool_use":
			toolCalls = append(toolCalls, map[string]any{
				"id":   asString(m["id"]),
				"type": "function",
				"function": map[string]any{
					"name":      asString(m["name"]),
					"arguments": mustJSON(m["input"]),
				},
			})
		case "tool_result":
			// Anthropic 的 tool_result.content 允许嵌套内容块（text / image / document），
			// 图片是真实用法（Claude Code 读截图、MCP 的截图类工具）。图不能留在 tool
			// 消息里，由调用方另起一条 user 消息送。
			txt, toolImgs := splitToolResultImages(m["content"])
			if e, ok := m["is_error"].(bool); ok && e {
				txt = "error: " + txt
			}
			toolMsgs = append(toolMsgs, map[string]any{
				"role":         "tool",
				"tool_call_id": asString(m["tool_use_id"]),
				"content":      txt,
			})
			imgs = append(imgs, toolImgs...)
		case "image":
			hasNonText = true
			parts = append(parts, imagePart(m))
		case "document":
			hasNonText = true
			parts = append(parts, map[string]any{"type": "text", "text": documentText(m)})
		default:
			t := blockText(m)
			texts = append(texts, t)
			parts = append(parts, map[string]any{"type": "text", "text": t})
		}
	}
	out := append([]any{}, toolMsgs...)
	if len(toolCalls) == 0 && len(texts) == 0 && !hasNonText {
		return out, imgs
	}
	msg := map[string]any{"role": role}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
	}
	if hasNonText {
		msg["content"] = parts
	} else if len(texts) > 0 {
		msg["content"] = strings.Join(texts, "")
	} else {
		msg["content"] = ""
	}
	return append(out, msg), imgs
}

func imagePart(m map[string]any) map[string]any {
	url := ""
	if src, ok := m["source"].(map[string]any); ok {
		switch asString(src["type"]) {
		case "base64":
			url = "data:" + asString(src["media_type"]) + ";base64," + asString(src["data"])
		default:
			url = asString(src["url"])
		}
	}
	return map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}}
}

func blockText(m map[string]any) string {
	if t := asString(m["text"]); t != "" || m["text"] != nil {
		return t
	}
	if t := asString(m["thinking"]); t != "" {
		return t
	}
	if c, ok := m["content"]; ok {
		return toolResultContent(c, nil)
	}
	return ""
}

func documentText(m map[string]any) string {
	title := asString(m["title"])
	src, _ := m["source"].(map[string]any)
	var body string
	if src != nil {
		switch asString(src["type"]) {
		case "text":
			body = asString(src["data"])
		case "content":
			body = toolResultContent(src["content"], nil)
		case "base64":
			body = "[document " + asString(src["media_type"]) + " omitted]"
		case "url":
			body = asString(src["url"])
		}
	}
	if title != "" {
		return title + "\n" + body
	}
	return body
}

func toolResultContent(v any, isError any) string {
	s := contentToString(v)
	if b, ok := isError.(bool); ok && b {
		return "error: " + s
	}
	return s
}

// splitToolResultImages 拆开 tool_result 的正文与图片。图片不能留在 tool 消息里
// （Chat 的 tool 消息不许带图），也不能继续拼进正文 —— 拼进去等于把 base64 当正文
// 分词：Claude Code 读截图、MCP 的截图类工具都把图放在 tool_result.content，
// 模型其实看不到图，token 却按字符数涨。文本部分的取法与 contentToString 一致。
func splitToolResultImages(v any) (string, []any) {
	blocks, ok := v.([]any)
	if !ok {
		return contentToString(v), nil
	}
	var texts []string
	var imgs []any
	for _, b := range blocks {
		m, ok := b.(map[string]any)
		if !ok {
			continue
		}
		switch asString(m["type"]) {
		case "image":
			imgs = append(imgs, imagePart(m))
		case "document":
			texts = append(texts, documentText(m))
		default:
			texts = append(texts, blockText(m))
		}
	}
	return strings.Join(texts, ""), imgs
}

func contentToString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		var b strings.Builder
		for _, p := range t {
			m, ok := p.(map[string]any)
			if !ok {
				continue
			}
			switch asString(m["type"]) {
			case "image":
				img := imagePart(m)
				if u, ok := img["image_url"].(map[string]any); ok {
					b.WriteString(asString(u["url"]))
				}
			case "document":
				b.WriteString(documentText(m))
			default:
				b.WriteString(blockText(m))
			}
		}
		return b.String()
	case map[string]any:
		if _, ok := t["type"]; ok {
			return blockText(t)
		}
		return mustJSON(t)
	default:
		return asString(v)
	}
}

func mustJSON(v any) string {
	if v == nil {
		return "{}"
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func chatCompletionToMessage(obj map[string]any) map[string]any {
	id, _ := obj["id"].(string)
	model, _ := obj["model"].(string)
	var msg map[string]any
	fr := ""
	if chs, ok := obj["choices"].([]any); ok && len(chs) > 0 {
		if c, ok := chs[0].(map[string]any); ok {
			msg, _ = c["message"].(map[string]any)
			fr, _ = c["finish_reason"].(string)
		}
	}
	content := []any{}
	if msg != nil {
		// 上游 reasoning_content 无 signature，作为 thinking 块下发（Claude Code 展示用）；
		// 客户端回传的 thinking 块在 blocksToMessages 里被丢弃，不会触发签名校验。
		if rc, ok := msg["reasoning_content"].(string); ok && rc != "" {
			content = append(content, map[string]any{"type": "thinking", "thinking": rc})
		}
		if text := messageText(msg["content"]); text != "" {
			content = append(content, map[string]any{"type": "text", "text": text})
		}
		if tcs, ok := msg["tool_calls"].([]any); ok {
			for _, tci := range tcs {
				tc, _ := tci.(map[string]any)
				if tc == nil {
					continue
				}
				fn, _ := tc["function"].(map[string]any)
				name, args := "", any(nil)
				if fn != nil {
					name = asString(fn["name"])
					args = fn["arguments"]
				}
				content = append(content, map[string]any{
					"type":  "tool_use",
					"id":    asString(tc["id"]),
					"name":  name,
					"input": parseToolInput(args),
				})
			}
		}
	}
	return map[string]any{
		"id":            msgID(id),
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       content,
		"stop_reason":   anthropicStop(fr),
		"stop_sequence": nil,
		"usage":         anthropicUsage(obj["usage"]),
	}
}

func messageText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return asContentString(v)
}

func parseToolInput(v any) any {
	switch t := v.(type) {
	case nil:
		return map[string]any{}
	case map[string]any:
		return t
	case string:
		if t == "" {
			return map[string]any{}
		}
		var parsed any
		if json.Unmarshal([]byte(t), &parsed) != nil || parsed == nil {
			return map[string]any{"raw": t}
		}
		if _, ok := parsed.(map[string]any); ok {
			return parsed
		}
		return map[string]any{"value": parsed}
	default:
		return map[string]any{"value": t}
	}
}

func anthropicStop(fr string) string {
	switch fr {
	case "length", "max_tokens":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	case "content_filter":
		return "refusal"
	default:
		return "end_turn"
	}
}

func anthropicUsage(v any) map[string]any {
	out := map[string]any{"input_tokens": 0, "output_tokens": 0}
	u, _ := v.(map[string]any)
	if u == nil {
		return out
	}
	if n, ok := u["prompt_tokens"]; ok {
		out["input_tokens"] = n
	}
	if n, ok := u["completion_tokens"]; ok {
		out["output_tokens"] = n
	}
	// SOLO 上游直接报 cache_read_/cache_creation_input_tokens（实测 2026-09-28），
	// 原样透出；不映射 Claude 系客户端一律显示缓存读取 0。
	var cacheRead, cacheWrite float64
	if n, ok := u["cache_read_input_tokens"]; ok {
		out["cache_read_input_tokens"] = n
		cacheRead = asNum(n)
	}
	if n, ok := u["cache_creation_input_tokens"]; ok {
		out["cache_creation_input_tokens"] = n
		cacheWrite = asNum(n)
	}
	// ponytail: Claude 口径的 input_tokens **不含**缓存读/写（单独字段计），拿上游
	// 全量 prompt_tokens 直出会让 Claude Code 的上下文占用被缓存量虚抬。SOLO 实测
	// 确实包含（`cache_read=45 / prompt=45`，见 responses.go 注），故减掉；两者都没有
	// 时 sub=0，一字不动。
	if sub := cacheRead + cacheWrite; sub > 0 {
		if in := asNum(out["input_tokens"]) - sub; in < 0 {
			out["input_tokens"] = float64(0)
		} else {
			out["input_tokens"] = in
		}
	}
	return out
}

// asNum 宽松取数：上游用量字段是 float64（json.Unmarshal 默认），非数值当 0。
func asNum(v any) float64 {
	f, _ := v.(float64)
	return f
}

func msgID(id string) string {
	if id == "" {
		id = "wb2api"
	}
	if strings.HasPrefix(id, "msg_") {
		return id
	}
	return "msg_" + id
}

func anthropicErrType(status int) string {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusServiceUnavailable, 529:
		return "overloaded_error"
	default:
		return "api_error"
	}
}

func anthropicErrorBody(status int, obj map[string]any) []byte {
	msg := "upstream error"
	if e, ok := obj["error"].(map[string]any); ok {
		if m := asString(e["message"]); m != "" {
			msg = m
		}
	}
	raw, _ := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]any{"type": anthropicErrType(status), "message": msg},
	})
	return raw
}

type messagesWriter struct {
	http.ResponseWriter
	stream  bool
	status  int
	hdrSent bool
	rest    []byte
	body    []byte
	x       anthState
}

type anthState struct {
	started, failed, done bool
	// sawDone 见过内层的 [DONE]（上游正常收尾）：finish 只有在它之后才允许补
	// message_stop，否则等于把中途断掉的回复伪装成完整答复（见 continue.go）。
	sawDone         bool
	id, model, stop string
	thinkOpen       bool
	thinkIdx        int
	textOpen        bool
	textIdx, next   int
	tools           map[int][]*anthTool // 同一 index 可能有多次并行调用（靠 id 区分）
	toolList        []*anthTool         // 按首次出现的顺序，收尾时逐个下发
	usage           map[string]any
}

type anthTool struct {
	idx            int
	block          int
	id, name       string
	opened, closed bool
}

func (w *messagesWriter) Header() http.Header { return w.ResponseWriter.Header() }

func (w *messagesWriter) WriteHeader(code int) { w.status = code }

func (w *messagesWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *messagesWriter) Write(p []byte) (int, error) {
	if w.stream && strings.Contains(w.Header().Get("Content-Type"), "event-stream") {
		w.rest = append(w.rest, p...)
		for {
			i := bytes.Index(w.rest, []byte("\n\n"))
			if i < 0 {
				break
			}
			frame := string(bytes.TrimSpace(w.rest[:i]))
			w.rest = w.rest[i+2:]
			if err := w.handleFrame(frame); err != nil {
				return len(p), err
			}
		}
		return len(p), nil
	}
	w.body = append(w.body, p...)
	return len(p), nil
}

func (w *messagesWriter) finish() {
	if w.stream {
		if strings.Contains(w.Header().Get("Content-Type"), "event-stream") || w.hdrSent {
			if w.x.started && !w.x.done && !w.x.failed {
				if w.x.sawDone {
					_ = w.closeAndStop()
				} else {
					// 内层没写 [DONE] = 上游中途断（continue.go 已把读错误上抛）。补
					// message_stop 会让 Claude 客户端拿着半个答复当完整结果。
					_ = w.emitError("upstream stream interrupted", "api_error")
				}
			}
			return
		}
		// 客户端要的是 SSE，但一个字节都还没出去（模型不存在、上游 4xx 这类首字节前的失败）：
		// 此时应当回真实状态码 + JSON 错误体，而不是 200 + 一帧 error —— 后者会让客户端
		// 把「请求没打成」当成「流正常结束了」。
		w.flushJSON()
		return
	}
	w.flushJSON()
}

func (w *messagesWriter) flushJSON() {
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	w.Header().Set("Content-Type", "application/json")
	if len(w.body) == 0 {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	var obj map[string]any
	if json.Unmarshal(w.body, &obj) != nil {
		w.ResponseWriter.WriteHeader(status)
		_, _ = w.ResponseWriter.Write(w.body)
		return
	}
	if _, ok := obj["error"]; ok {
		w.ResponseWriter.WriteHeader(status)
		_, _ = w.ResponseWriter.Write(anthropicErrorBody(status, obj))
		return
	}
	raw, err := json.Marshal(chatCompletionToMessage(obj))
	if err != nil {
		w.ResponseWriter.WriteHeader(status)
		_, _ = w.ResponseWriter.Write(w.body)
		return
	}
	w.ResponseWriter.WriteHeader(status)
	_, _ = w.ResponseWriter.Write(raw)
}

func (w *messagesWriter) handleFrame(frame string) error {
	// SSE 注释帧（保活）：原样透传，别在网关这一层吞掉（同 responsesWriter 的理由）。
	if strings.HasPrefix(frame, ":") {
		_, err := io.WriteString(w.ResponseWriter, frame+"\n\n")
		w.Flush()
		return err
	}
	if w.x.failed || w.x.done {
		return nil
	}
	if strings.HasPrefix(frame, "data: [DONE]") {
		w.x.sawDone = true // 内层正常收尾的标志，finish 据此决定能不能补 message_stop
		return w.closeAndStop()
	}
	payload, ok := strings.CutPrefix(frame, "data: ")
	if !ok {
		return nil
	}
	var obj map[string]any
	if json.Unmarshal([]byte(payload), &obj) != nil {
		return nil
	}
	if errObj, ok := obj["error"]; ok {
		msg := "upstream error"
		if e, ok := errObj.(map[string]any); ok {
			if m := asString(e["message"]); m != "" {
				msg = m
			}
		}
		return w.emitError(msg, "api_error")
	}
	return w.handleChunk(obj)
}

func (w *messagesWriter) handleChunk(obj map[string]any) error {
	if err := w.ensureStart(obj); err != nil {
		return err
	}
	if u, ok := obj["usage"].(map[string]any); ok {
		w.x.usage = u
	}
	chs, _ := obj["choices"].([]any)
	if len(chs) == 0 {
		return nil
	}
	c, _ := chs[0].(map[string]any)
	if c == nil {
		return nil
	}
	if d, _ := c["delta"].(map[string]any); d != nil {
		// 上游 reasoning_content → thinking 块（Claude Code 会展示）。无 signature：
		// 客户端回传时被 blocksToMessages 丢掉，不会触发校验。
		if rc, ok := d["reasoning_content"].(string); ok && rc != "" {
			if err := w.ensureThinking(); err != nil {
				return err
			}
			if err := w.emit("content_block_delta", map[string]any{
				"index": w.x.thinkIdx,
				"delta": map[string]any{"type": "thinking_delta", "thinking": rc},
			}); err != nil {
				return err
			}
		}
		if s, ok := d["content"].(string); ok && s != "" {
			if err := w.ensureText(); err != nil {
				return err
			}
			if err := w.emit("content_block_delta", map[string]any{
				"index": w.x.textIdx,
				"delta": map[string]any{"type": "text_delta", "text": s},
			}); err != nil {
				return err
			}
		}
		if tcs, ok := d["tool_calls"].([]any); ok {
			if err := w.onTools(tcs); err != nil {
				return err
			}
		}
	}
	if fr, ok := c["finish_reason"].(string); ok && fr != "" {
		w.x.stop = fr
	}
	return nil
}

func (w *messagesWriter) ensureStart(obj map[string]any) error {
	if w.x.started {
		return nil
	}
	w.x.started = true
	if obj != nil {
		w.x.id, _ = obj["id"].(string)
		w.x.model, _ = obj["model"].(string)
	}
	// ponytail: usage 在最后一帧才到，message_start 的 input_tokens 固定 0；真实数在 message_delta。
	return w.emit("message_start", map[string]any{
		"message": map[string]any{
			"id":            msgID(w.x.id),
			"type":          "message",
			"role":          "assistant",
			"content":       []any{},
			"model":         w.x.model,
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage":         map[string]any{"input_tokens": 0, "output_tokens": 0},
		},
	})
}

func (w *messagesWriter) ensureThinking() error {
	if w.x.thinkOpen {
		return nil
	}
	if w.x.textOpen {
		if err := w.emit("content_block_stop", map[string]any{"index": w.x.textIdx}); err != nil {
			return err
		}
		w.x.textOpen = false
	}
	w.x.thinkIdx = w.x.next
	w.x.next++
	w.x.thinkOpen = true
	return w.emit("content_block_start", map[string]any{
		"index":         w.x.thinkIdx,
		"content_block": map[string]any{"type": "thinking", "thinking": ""},
	})
}

func (w *messagesWriter) closeThinking() error {
	if !w.x.thinkOpen {
		return nil
	}
	w.x.thinkOpen = false
	return w.emit("content_block_stop", map[string]any{"index": w.x.thinkIdx})
}

func (w *messagesWriter) ensureText() error {
	if err := w.closeThinking(); err != nil {
		return err
	}
	if w.x.textOpen {
		return nil
	}
	w.x.textIdx = w.x.next
	w.x.next++
	w.x.textOpen = true
	return w.emit("content_block_start", map[string]any{
		"index":         w.x.textIdx,
		"content_block": map[string]any{"type": "text", "text": ""},
	})
}

func (w *messagesWriter) onTools(tcs []any) error {
	if w.x.tools == nil {
		w.x.tools = map[int][]*anthTool{}
	}
	for _, tci := range tcs {
		tc, _ := tci.(map[string]any)
		if tc == nil {
			continue
		}
		idx, id := 0, asString(tc["id"])
		if v, ok := tc["index"].(float64); ok {
			idx = int(v)
		}
		// 同一个 index 下出现新 id = 上游在并发下发两次调用（OpenAI 语义里 index 该递增，
		// 但有的实现固定 index:0、只靠 id 区分）：不能再合并成一次，另起一个累积器。
		// 例外：该 index 最后一个累积器还是「无名无 id」的（上游把 name 放在后面的帧里），
		// 就地认领它 —— 否则那条「先攒参数、等名字到了再宣告」的兜底会被拆成两次调用。
		// 不带 id 的增量帧是上一次调用的续写，接在该 index 最新的累积器上。
		list := w.x.tools[idx]
		last := (*anthTool)(nil)
		if len(list) > 0 {
			last = list[len(list)-1]
		}
		var acc *anthTool
		if id != "" {
			for _, a := range list {
				if a.id == id {
					acc = a
					break
				}
			}
			if acc == nil && last != nil && last.id == "" && last.name == "" {
				acc = last
			}
		} else if last != nil {
			acc = last
		}
		if acc == nil {
			acc = &anthTool{idx: idx}
			w.x.tools[idx] = append(list, acc)
			w.x.toolList = append(w.x.toolList, acc)
		}
		if id != "" {
			acc.id = id
		}
		fn, _ := tc["function"].(map[string]any)
		args := ""
		if fn != nil {
			if n := asString(fn["name"]); n != "" {
				acc.name = n
			}
			args = asString(fn["arguments"])
		}
		if !acc.opened && (acc.id != "" || acc.name != "" || args != "") {
			if err := w.openTool(acc); err != nil {
				return err
			}
		}
		if args != "" && acc.opened {
			if err := w.emit("content_block_delta", map[string]any{
				"index": acc.block,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": args},
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *messagesWriter) openTool(acc *anthTool) error {
	if acc.opened {
		return nil
	}
	if err := w.closeThinking(); err != nil {
		return err
	}
	if w.x.textOpen {
		if err := w.emit("content_block_stop", map[string]any{"index": w.x.textIdx}); err != nil {
			return err
		}
		w.x.textOpen = false
	}
	acc.opened = true
	acc.block = w.x.next
	w.x.next++
	if acc.id == "" {
		acc.id = "toolu_" + asString(acc.idx)
	}
	return w.emit("content_block_start", map[string]any{
		"index": acc.block,
		"content_block": map[string]any{
			"type":  "tool_use",
			"id":    acc.id,
			"name":  acc.name,
			"input": map[string]any{},
		},
	})
}

func (w *messagesWriter) closeAndStop() error {
	if w.x.done || w.x.failed {
		return nil
	}
	w.x.done = true
	if !w.x.started {
		if err := w.ensureStart(nil); err != nil {
			return err
		}
	}
	if err := w.closeThinking(); err != nil {
		return err
	}
	if w.x.textOpen {
		if err := w.emit("content_block_stop", map[string]any{"index": w.x.textIdx}); err != nil {
			return err
		}
		w.x.textOpen = false
	}
	for _, acc := range w.x.toolList {
		if !acc.opened {
			if err := w.openTool(acc); err != nil {
				return err
			}
		}
		if !acc.closed {
			if err := w.emit("content_block_stop", map[string]any{"index": acc.block}); err != nil {
				return err
			}
			acc.closed = true
		}
	}
	if err := w.emit("message_delta", map[string]any{
		"delta": map[string]any{"stop_reason": anthropicStop(w.x.stop), "stop_sequence": nil},
		"usage": anthropicUsage(w.x.usage),
	}); err != nil {
		return err
	}
	return w.emit("message_stop", map[string]any{})
}

func (w *messagesWriter) emitError(msg, typ string) error {
	if w.x.failed || w.x.done {
		return nil
	}
	w.x.failed = true
	w.x.done = true
	return w.emit("error", map[string]any{
		"error": map[string]any{"type": typ, "message": msg},
	})
}

func (w *messagesWriter) emit(event string, payload map[string]any) error {
	if payload == nil {
		payload = map[string]any{}
	}
	payload["type"] = event
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if !w.hdrSent {
		h := w.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
		h.Set("Connection", "keep-alive")
		// ponytail: 不显式 WriteHeader——下面的 io.WriteString 会隐式提交 200
		//（Flush 先提交时显式调用会变成 superfluous 警告，同 responses.go emit）。
		w.hdrSent = true
		w.status = http.StatusOK
	}
	if _, err := io.WriteString(w.ResponseWriter, "event: "+event+"\ndata: "+string(raw)+"\n\n"); err != nil {
		return err
	}
	w.Flush()
	return nil
}

// countTokens POST /v1/messages/count_tokens：Anthropic 的输入 token 估算。
//
// 上游 chat 没有 count_tokens 端点，这里走**同一个** messagesToChat 再数文本，
// 保证估算口径与实际发出的请求一致（thinking 块已丢、图片已转 image_url）。
// 不读账号、不花额度、不记台账。
func (h *Handler) countTokens(w http.ResponseWriter, r *http.Request) {
	body, err := readCappedBody(r)
	if errors.Is(err, errBodyTooLarge) {
		writeAnthropicError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body exceeds 8MB limit")
		return
	}
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "read body: "+err.Error())
		return
	}
	chat, err := messagesToChat(body)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"input_tokens": estimateChatTokens(chat)})
}

// estimateChatTokens 粗估一次 chat 请求的输入 token 数。
//
// shortcut: 纯字符启发式（ASCII 0.25、非 ASCII 1.5），不做真实分词；只用于客户端的
// 上下文预算展示，和上游计费无关。哪天客户端拿它做硬性上限，再换成按模型的 tokenizer。
func estimateChatTokens(chat []byte) int {
	var obj map[string]any
	if json.Unmarshal(chat, &obj) != nil {
		return 0
	}
	n := 0.0
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			for _, ch := range x {
				if ch > 0x2000 {
					n += 1.5
				} else {
					n += 0.25
				}
			}
		case []any:
			for _, it := range x {
				walk(it)
			}
		case map[string]any:
			// 图片按固定 1000 计：base64 长度和 token 数无关，数进去会让估算爆表。
			if t, _ := x["type"].(string); t == "image_url" || t == "image" {
				n += 1000
				return
			}
			for _, it := range x {
				walk(it)
			}
		}
	}
	walk(obj)
	if n < 1 {
		return 1
	}
	return int(n + 0.999)
}
