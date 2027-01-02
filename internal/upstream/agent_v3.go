// agent_v3.go Trae CN agent-v3（T2）传输协议的 Go 移植：
//
//	POST {agent host}/api/agent/v3/create_agent_task（SSE）
//
// 协议来自 shuishuipingan/trae2api-hub v1.13.1（MIT）的 trae_agent_v3.py（Python 参考
// 实现 temp/hub_trae_agent_v3.py）：请求体同样是 masticate（AES-256-GCM，BASE_KEY +
// x-request-pin/x-requested-at，复用 EncryptChatBody）；本文件只做 wire 格式：
// flatten_messages / build_task_body（变量模板外置为 agent_v3_profile.json）/
// build_headers / tool_specs / derive_conversation_id。事件解码见 agent_v3_decoder.go。
//
// 一期（M1）不支持图片：含图请求显式返回 *AgentV3Error，绝不静默丢图；调用方据此
// 明确报错（M1）或只走 T1（M2）。
package upstream

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	_ "embed"

	"traework2api/internal/auth"
	"traework2api/internal/egresslimit"
)

// EpAgentV3Task agent-v3 create_agent_task 端点（POST，SSE）。
const EpAgentV3Task = "/api/agent/v3/create_agent_task"

// EpAgentV3Interrupt 取消未完成 agent-v3 任务的端点（POST，明文 JSON {"task_id": ...}）。
// 官方客户端点「停止」时发它；流在 task_created 之后被打断时调一次，上游任务才不会
// 继续占着该账号的并发、继续烧积分（trae2api-hub v1.15.0 同款）。
const EpAgentV3Interrupt = "/api/agent/v3/interrupt"

// agentV3Profile.json（go:embed）：
//
//	headers   —— 客户端版本/tag（Python CLIENT_VERSION=3.4.38 / CODE=20261124）
//	variables —— render_context.variables 的 78 字段模板（动态字段构建时覆盖）
//
//go:embed agent_v3_profile.json
var agentV3ProfileDefault []byte

type agentV3Profile struct {
	Headers   map[string]string `json:"headers"`
	Variables map[string]any    `json:"variables"`
}

var (
	agentV3ProfileMu  sync.RWMutex
	agentV3ProfileCur = mustParseAgentV3Profile(agentV3ProfileDefault)
)

func mustParseAgentV3Profile(raw []byte) agentV3Profile {
	var p agentV3Profile
	if err := json.Unmarshal(raw, &p); err != nil {
		panic("upstream: invalid embedded agent_v3_profile.json: " + err.Error())
	}
	if p.Headers == nil || p.Variables == nil {
		panic("upstream: agent_v3_profile.json missing headers/variables")
	}
	return p
}

func agentV3ProfileSnapshot() agentV3Profile {
	agentV3ProfileMu.RLock()
	defer agentV3ProfileMu.RUnlock()
	return agentV3ProfileCur
}

// SetAgentV3ProfileOverride 用外部 JSON 局部覆盖内嵌的 agent-v3 模板（path 空 = 复原内嵌默认）。
// 供运维不改二进制热覆盖 78 字段模板 / 版本头：key 级 merge 到内嵌默认，允许只给
// headers 或 variables 之一，未提到的字段保持默认（局部覆盖不会清空 70+ 模板字段）。
func SetAgentV3ProfileOverride(path string) error {
	if strings.TrimSpace(path) == "" {
		agentV3ProfileMu.Lock()
		agentV3ProfileCur = mustParseAgentV3Profile(agentV3ProfileDefault)
		agentV3ProfileMu.Unlock()
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var p agentV3Profile
	if err := json.Unmarshal(raw, &p); err != nil {
		return fmt.Errorf("agent_v3_profile: %w", err)
	}
	if p.Headers == nil && p.Variables == nil {
		return errors.New("agent_v3_profile: headers or variables required")
	}
	base := mustParseAgentV3Profile(agentV3ProfileDefault)
	for k, v := range p.Headers {
		base.Headers[k] = v
	}
	for k, v := range p.Variables {
		base.Variables[k] = v
	}
	agentV3ProfileMu.Lock()
	agentV3ProfileCur = base
	agentV3ProfileMu.Unlock()
	return nil
}

// AgentV3Error 请求无法在 agent-v3 通道表达（客户端问题，不罚号）。
// 例：一期含图、messages 结构非法、账号 access token 为空。
type AgentV3Error struct{ Msg string }

func (e *AgentV3Error) Error() string { return e.Msg }

func agentV3Err(format string, args ...any) error {
	return &AgentV3Error{Msg: fmt.Sprintf(format, args...)}
}

// marshalNoEscape 同 json.Marshal，但不做 HTML 转义（对齐 Python ensure_ascii=False；
// 模板里的 <available_terminal> 一类文本不变成 \u003c...，便于与参考实现做黄金比对）。
func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// ---------------------------------------------------------------------------
// flatten_messages
// ---------------------------------------------------------------------------

// contentParts 把 message.content 归一化成 part 列表（同 Python _content_parts）。
func agentV3ContentParts(content any) []any {
	switch v := content.(type) {
	case nil:
		return nil
	case string:
		return []any{map[string]any{"type": "text", "text": v}}
	case []any:
		return v
	case map[string]any:
		return []any{v}
	default:
		return []any{map[string]any{"type": "text", "text": fmt.Sprint(v)}}
	}
}

// agentV3PartText 取文本 part 的文本（同 Python _part_text）。
func agentV3PartText(part any) string {
	if s, ok := part.(string); ok {
		return s
	}
	m, ok := part.(map[string]any)
	if !ok {
		return ""
	}
	ptype := strings.ToLower(agentV3Str(m["type"]))
	switch ptype {
	case "text", "input_text", "output_text":
		val, ok := m["text"]
		if !ok || val == nil {
			val = m["content"]
		}
		if val == nil {
			return ""
		}
		if s, ok := val.(string); ok {
			return s
		}
		return fmt.Sprint(val)
	}
	if _, has := m["text"]; has && ptype == "" {
		return agentV3Str(m["text"])
	}
	return ""
}

// agentV3PartImageURL 判断 part 是否图片并尽力提取 URL（同 Python _part_image_url）。
// 只要 type 命中 image/image_url/input_image 或带 image_url 键，即便提取不到 URL 也返回
// isImg=true —— 一期「严禁静默丢图」：提取不到 URL 的图片 part 也必须报错，不能当文本吞掉。
func agentV3PartImageURL(part any) (string, bool) {
	if _, ok := part.(string); ok {
		return "", false
	}
	m, ok := part.(map[string]any)
	if !ok {
		return "", false
	}
	if img, ok := m["image_url"].(map[string]any); ok {
		if u, ok := img["url"].(string); ok && u != "" {
			return u, true
		}
		return "", true
	}
	if img, ok := m["image_url"].(string); ok {
		return img, true
	}
	ptype := strings.ToLower(agentV3Str(m["type"]))
	_, hasImageURL := m["image_url"]
	if ptype == "image_url" || ptype == "image" || ptype == "input_image" || hasImageURL {
		for _, key := range []string{"url", "image", "data"} {
			val, ok := m[key]
			if !ok {
				continue
			}
			if s, ok := val.(string); ok && s != "" {
				return s, true
			}
			if dm, ok := val.(map[string]any); ok {
				if u, ok := dm["url"].(string); ok && u != "" {
					return u, true
				}
			}
		}
		if src, ok := m["source"].(map[string]any); ok {
			for _, key := range []string{"url", "data"} {
				if u, ok := src[key].(string); ok && u != "" {
					return u, true
				}
			}
		}
		if fid, ok := m["file_id"].(string); ok && fid != "" {
			return "file_id:" + fid, true
		}
		return "", true
	}
	return "", false
}

var errAgentV3ImagesUnsupported = &AgentV3Error{Msg: "agent-v3 transport 一期不支持图片（仅纯文本）；请改走 T1（llm_utils_chat）或去除图片"}

// AgentV3ImageUploader 把当前轮图片原始字节上传成上游 image_id（trae2api-hub 同款链路，
// 实现见 agent_v3_images.go:Client.UploadImage）。nil = 不支持图片（含图请求显式报错）。
type AgentV3ImageUploader func(data []byte, mime string) (imageID string, err error)

// FlattenAgentV3Messages 把 OpenAI messages 压成单一 user_input prompt（移植 Python
// flatten_messages）。system/developer 合并为 systemPrompt；不支持图片：任何消息里出现
// 图片 part 都显式报 *AgentV3Error（绝不静默丢图）。
func FlattenAgentV3Messages(messages []any) (prompt, systemPrompt string, err error) {
	p, sys, _, err := flattenAgentV3(messages, nil, AgentV3MaxImageBytes, AgentV3MaxTotalImageBytes)
	return p, sys, err
}

// flattenAgentV3 是 flatten 的完整版：upload != nil 时支持图片（当前轮上传 + [Image #N]
// 标记，历史轮次留占位符、不重传）；返回本次需要附带的 image_id 列表。
func flattenAgentV3(messages []any, upload AgentV3ImageUploader, imageLimit, totalLimit int) (prompt, systemPrompt string, imageIDs []string, err error) {
	if messages == nil {
		return "", "", nil, agentV3Err("messages must be an array")
	}
	if imageLimit <= 0 {
		imageLimit = AgentV3MaxImageBytes
	}
	if totalLimit <= 0 {
		totalLimit = AgentV3MaxTotalImageBytes
	}
	// 只有「末尾连续的一串 user 消息」算当前轮（trae2api-hub flatten_messages 同判据）：
	// 只有当前轮的图才上传；更早轮次/assistant/tool 里的图换成占位符，避免模型把旧截图
	// 当新附件（也避免每轮重复上传同一张图）。
	turnStart := len(messages)
	if n := len(messages); n > 0 {
		if m, ok := messages[n-1].(map[string]any); ok && strings.EqualFold(strings.TrimSpace(agentV3Str(m["role"])), "user") {
			turnStart = n - 1
			for turnStart > 0 {
				pm, _ := messages[turnStart-1].(map[string]any)
				if pm != nil && strings.EqualFold(strings.TrimSpace(agentV3Str(pm["role"])), "user") {
					turnStart--
					continue
				}
				break
			}
		}
	}

	// tool_call id → name（工具结果可读化）
	callNames := map[string]string{}
	for _, mi := range messages {
		msg, ok := mi.(map[string]any)
		if !ok {
			continue
		}
		calls, _ := msg["tool_calls"].([]any)
		for _, ci := range calls {
			call, ok := ci.(map[string]any)
			if !ok {
				continue
			}
			fn, _ := call["function"].(map[string]any)
			id := agentV3Str(call["id"])
			name := strings.TrimSpace(agentV3FirstNonEmpty(agentV3Str(fn["name"]), agentV3Str(call["name"])))
			if id != "" && name != "" {
				callNames[id] = name
			}
		}
	}

	remaining := totalLimit
	// renderParts 渲染一条消息的内容；current=true 时其中的图片按当前轮处理（解析 + 上传 + 标记）。
	renderParts := func(content any, current bool) (string, error) {
		pieces := make([]string, 0, 4)
		for _, part := range agentV3ContentParts(content) {
			if urlv, isImg := agentV3PartImageURL(part); isImg {
				if upload == nil {
					return "", errAgentV3ImagesUnsupported
				}
				if !current {
					pieces = append(pieces, HistoricalImagePlaceholder)
					continue
				}
				lim := imageLimit
				if remaining < lim {
					lim = remaining
				}
				data, mime, _, perr := ParseInlineImage(urlv, lim)
				if perr != nil {
					if remaining < imageLimit && strings.Contains(perr.Error(), "size limit") {
						return "", agentV3Err("agent-v3 image size limit exceeded (request total %d bytes)", totalLimit)
					}
					return "", perr
				}
				id, uerr := upload(data, mime)
				if uerr != nil {
					// 上传失败是运行时错误（不是请求长得不对）：不加 AgentV3Error，
					// 让调用方按 502 类处理而不是 400。
					return "", fmt.Errorf("agent-v3 image upload: %w", uerr)
				}
				remaining -= len(data)
				imageIDs = append(imageIDs, id)
				pieces = append(pieces, fmt.Sprintf("[Image #%d]", len(imageIDs)))
				continue
			}
			if text := agentV3PartText(part); text != "" {
				pieces = append(pieces, text)
				continue
			}
			// 结构化 JSON 对象（无 text 键）不能静默丢：序列化为文本保留（工具结果常是对象）。
			if m, ok := part.(map[string]any); ok {
				if _, hasText := m["text"]; !hasText {
					if b, merr := marshalNoEscape(m); merr == nil && len(b) > 0 && string(b) != "{}" {
						pieces = append(pieces, string(b))
					}
				}
			}
		}
		return strings.TrimSpace(strings.Join(pieces, "\n")), nil
	}

	blocks := make([]string, 0, len(messages))
	systemTexts := make([]string, 0, 2)
	seenNonSystem := false
	for idx, mi := range messages {
		msg, ok := mi.(map[string]any)
		if !ok {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(agentV3Str(msg["role"])))
		if role == "" {
			role = "user"
		}
		content := msg["content"]
		if role == "system" || role == "developer" {
			text, rerr := renderParts(content, false)
			if rerr != nil {
				return "", "", nil, rerr
			}
			if text != "" {
				systemTexts = append(systemTexts, text)
			}
			continue
		}
		seenNonSystem = true
		text, rerr := renderParts(content, role == "user" && idx >= turnStart)
		if rerr != nil {
			return "", "", nil, rerr
		}
		switch role {
		case "user":
			blocks = append(blocks, "User: "+text)
		case "assistant":
			out := "Assistant:"
			if text != "" {
				out = "Assistant: " + text
			}
			calls, _ := msg["tool_calls"].([]any)
			for _, ci := range calls {
				call, ok := ci.(map[string]any)
				if !ok {
					continue
				}
				fn, _ := call["function"].(map[string]any)
				name := strings.TrimSpace(agentV3FirstNonEmpty(agentV3Str(fn["name"]), agentV3Str(call["name"])))
				var argsStr string
				if fn != nil {
					if args, has := fn["arguments"]; has && args != nil {
						switch a := args.(type) {
						case string:
							argsStr = a
						case map[string]any, []any:
							if b, merr := marshalNoEscape(a); merr == nil {
								argsStr = string(b)
							}
						default:
							argsStr = fmt.Sprint(a)
						}
					}
				}
				cid := agentV3Str(call["id"])
				out += fmt.Sprintf("\n[Assistant called tool %s (call_id=%s) with arguments: %s]", name, cid, argsStr)
			}
			blocks = append(blocks, out)
		case "tool", "function":
			cid := agentV3Str(msg["tool_call_id"])
			name := strings.TrimSpace(agentV3Str(msg["name"]))
			if name == "" {
				name = callNames[cid]
			}
			label := fmt.Sprintf("Tool result (call_id=%s%s)", cid, func() string {
				if name != "" {
					return ", name=" + name
				}
				return ""
			}())
			blocks = append(blocks, label+":\n"+text)
		default:
			blocks = append(blocks, role+": "+text)
		}
	}
	if !seenNonSystem || len(blocks) == 0 {
		return "", "", nil, agentV3Err("messages must contain a non-system message")
	}
	return strings.Join(blocks, "\n\n"), strings.Join(systemTexts, "\n\n"), imageIDs, nil
}

// ---------------------------------------------------------------------------
// tool_specs
// ---------------------------------------------------------------------------

// BuildAgentV3ToolSpecs 把 OpenAI tools/tool_choice 转成 agent-v3 的 mcp_tool_list /
// mcp_tool_name（同 Python _tool_specs）。返回的 allowed 用于 run_mcp 拆包时判别工具名。
func BuildAgentV3ToolSpecs(payload map[string]any) (servers []any, toolNames map[string]any, allowed []string) {
	empty := func() ([]any, map[string]any, []string) { return []any{}, map[string]any{}, nil }
	choiceName := ""
	if choice, ok := payload["tool_choice"]; ok {
		switch c := choice.(type) {
		case string:
			low := strings.ToLower(strings.TrimSpace(c))
			if low == "none" {
				return empty()
			}
			if low != "" && low != "auto" && low != "required" && low != "any" {
				choiceName = strings.TrimSpace(c)
			}
		case map[string]any:
			if strings.EqualFold(strings.TrimSpace(agentV3Str(c["type"])), "none") {
				return empty()
			}
			fn := c
			if f, ok := c["function"].(map[string]any); ok {
				fn = f
			}
			choiceName = strings.TrimSpace(agentV3Str(fn["name"]))
		}
	}
	tools, _ := payload["tools"].([]any)
	specs := make([]any, 0, len(tools))
	names := make([]string, 0, len(tools))
	seen := map[string]bool{}
	for _, ti := range tools {
		t, ok := ti.(map[string]any)
		if !ok {
			continue
		}
		fn := t
		if f, ok := t["function"].(map[string]any); ok {
			fn = f
		}
		name := strings.TrimSpace(agentV3Str(fn["name"]))
		if name == "" || seen[name] || (choiceName != "" && name != choiceName) {
			continue
		}
		desc := agentV3Str(fn["description"])
		params, hasParams := fn["parameters"]
		var schema string
		switch {
		case !hasParams || params == nil:
			schema = `{"type":"object","properties":{}}`
		case isString(params):
			s := agentV3Str(params)
			var obj map[string]any
			if json.Unmarshal([]byte(s), &obj) == nil && obj != nil {
				schema = s
			} else {
				schema = `{"type":"object","properties":{}}`
			}
		default:
			if _, ok := params.(map[string]any); ok {
				if b, merr := marshalNoEscape(params); merr == nil {
					schema = string(b)
				} else {
					schema = `{"type":"object","properties":{}}`
				}
			} else {
				schema = `{"type":"object","properties":{}}`
			}
		}
		specs = append(specs, map[string]any{
			"name":         name,
			"full_label":   "client_" + name,
			"description":  desc,
			"input_schema": schema,
		})
		names = append(names, name)
		seen[name] = true
	}
	if len(specs) == 0 {
		return empty()
	}
	servers = []any{map[string]any{
		"server_name":               "client",
		"defer_loading_server_name": "client",
		"tools":                     specs,
	}}
	toolNames = map[string]any{"client": names}
	return servers, toolNames, names
}

func isString(v any) bool { _, ok := v.(string); return ok }

// ---------------------------------------------------------------------------
// conversation_id
// ---------------------------------------------------------------------------

// DeriveConversationID 由对话首条 user 文本（或显式 session）派生的稳定 UUID
// （同 Python derive_conversation_id；scope 可按 API key/账号分域）。
func DeriveConversationID(messages any, explicitSession, scope string) string {
	basis := agentV3FirstUserBasis(messages, explicitSession, scope)
	sum := sha256.Sum256([]byte(basis))
	raw := append([]byte(nil), sum[:16]...)
	raw[6] = (raw[6] & 0x0F) | 0x40
	raw[8] = (raw[8] & 0x3F) | 0x80
	h := hex.EncodeToString(raw)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func agentV3FirstUserBasis(messages any, explicitSession, scope string) string {
	if es := strings.TrimSpace(explicitSession); es != "" {
		return fmt.Sprintf("agent-v3-session|%s|%s", scope, es)
	}
	first := ""
	msgs, _ := messages.([]any)
	for _, mi := range msgs {
		msg, ok := mi.(map[string]any)
		if !ok {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(agentV3Str(msg["role"])))
		if role == "" {
			role = "user" // 与 FlattenAgentV3Messages 的缺省 role 口径一致
		}
		if role != "user" {
			continue
		}
		switch content := msg["content"].(type) {
		case string:
			if s := strings.TrimSpace(content); s != "" {
				first = s
			}
		case []any:
			parts := make([]string, 0, len(content))
			for _, part := range content {
				if s, ok := part.(string); ok {
					parts = append(parts, s)
					continue
				}
				if _, ok := part.(map[string]any); !ok {
					continue
				}
				if text := agentV3PartText(part); text != "" {
					parts = append(parts, text)
					continue
				}
				if urlv, ok := agentV3PartImageURL(part); ok && urlv != "" {
					sum := sha256.Sum256([]byte(urlv))
					parts = append(parts, "[image:"+hex.EncodeToString(sum[:8])+"]")
				}
			}
			if s := strings.TrimSpace(strings.Join(parts, "\n")); s != "" {
				first = s
			}
		case map[string]any:
			s := strings.TrimSpace(agentV3PartText(content))
			if s == "" {
				s = strings.TrimSpace(agentV3Str(content["content"]))
			}
			if s != "" {
				first = s
			}
		}
		if first != "" {
			break
		}
	}
	if first == "" {
		var head any = messages
		if len(msgs) > 0 {
			head = msgs[:1]
		}
		if b, err := json.Marshal(head); err == nil {
			first = string(b)
		} else {
			first = "null"
		}
	}
	return fmt.Sprintf("agent-v3-first|%s|%s", scope, first)
}

// ---------------------------------------------------------------------------
// variables / build_task_body
// ---------------------------------------------------------------------------

// agentV3RenderVariables 渲染 render_context.variables：内嵌模板 + 动态字段覆盖。
// current_time 固定到当日 00:00:00（与 Python 一致：逐秒时间会让上游前缀缓存每请求失效）。
func agentV3RenderVariables(uid, deviceID, modelKey, prompt, systemPrompt string, now time.Time) map[string]any {
	prof := agentV3ProfileSnapshot()
	vars := make(map[string]any, len(prof.Variables)+8)
	for k, v := range prof.Variables {
		vars[k] = v
	}
	// user_timezone 模板写死 Asia/Shanghai：日期/星期按 UTC+8 固定时区渲染，
	// 不依赖宿主 tzdata（UTC 主机在北京时间 00:00-08:00 不会错日）。
	now = now.In(time.FixedZone("Asia/Shanghai", 8*3600))
	weekday := now.Weekday().String()
	vars["powered_by"] = modelKey
	vars["date"] = now.Format("2006-01-02")
	vars["current_time"] = now.Format("20060102") + " 00:00:00, " + weekday
	if systemPrompt != "" {
		vars["custom_agent_prompt"] = systemPrompt
	} else {
		vars["custom_agent_prompt"] = nil
	}
	if deviceID != "" {
		vars["unique_user_id"] = deviceID
	} else {
		vars["unique_user_id"] = uid
	}
	vars["raw_input"] = prompt
	vars["input"] = prompt
	vars["user_input"] = prompt
	return vars
}

// AgentV3Options BuildAgentV3Request 的决策输入。
type AgentV3Options struct {
	ModelKey        string    // 出站 config_name/model_name（裸模型名，不含 -max/__max）
	Effort          string    // reasoning_effort_level（"light"/"high"/"extra_high"；空 = 不写）
	Now             time.Time // 测试可注入；零值 = time.Now()
	SessionScope    string    // conversation_id 分域（可空）
	ExplicitSession string    // 显式 session（空 = 按首条 user 文本派生）
	ConversationID  string    // 显式指定 conversation_id（空 = 派生）
	// UploadImage 当前轮图片上传器（nil = 不支持图片：含图请求报 *AgentV3Error）。
	UploadImage AgentV3ImageUploader
}

// AgentV3Request 构造好的 create_agent_task 请求。
type AgentV3Request struct {
	Body           []byte   // 明文 JSON（交给 AgentV3Stream 加密发送）
	AllowedNames   []string // 请求声明的工具名（run_mcp 拆包判别用）
	ConversationID string
	SessionID      string
	ModelKey       string
	Effort         string
	PromptChars    int // 日志/测试用
}

// AgentV3Effort 从请求体推导 effort（同 sidecar effort_for）：
// 显式 reasoning_effort/reasoning 映射优先；否则 -max / __max 变体 extra_high，其余 high。
func AgentV3Effort(model string, payload map[string]any) string {
	req := ""
	if s, ok := payload["reasoning_effort"].(string); ok && strings.TrimSpace(s) != "" {
		req = s
	} else if s, ok := payload["reasoning"].(string); ok && strings.TrimSpace(s) != "" {
		req = s
	} else if m, ok := payload["reasoning"].(map[string]any); ok {
		if s, ok := m["effort"].(string); ok && strings.TrimSpace(s) != "" {
			req = s
		}
	}
	if req != "" {
		switch strings.ToLower(strings.TrimSpace(req)) {
		case "none":
			return ""
		case "minimal", "low", "light":
			return "light"
		case "medium", "high":
			return "high"
		case "xhigh", "max", "extra_high":
			return "extra_high"
		}
	}
	lm := strings.ToLower(strings.TrimSpace(model))
	if strings.HasSuffix(lm, "-max") || strings.HasSuffix(lm, "__max") {
		return "extra_high"
	}
	return "high"
}

// agentV3AvailableToolSlots 是 create_agent_task 的 available_tool_list 补足下限。
// Trae CN 自 2026-12-26 起要求该项至少 10 项；空数组或不足会直接返回
// 403 {"code":4011,"message":"access_rejected [U002]"}（issue #44）。
// 真实工具声明仍走 mcp_tool_list / mcp_tool_name，这里只补唯一占位槽留出余量。
const agentV3AvailableToolSlots = 16

// Trae CN agent-v3 create_agent_task 对 user_input 的 JSON 有 256 KiB
// （262144 UTF-8 字节）上限，超过返回 403 4011 access_rejected [U002]
// （dsh-connect-trae#177 / 面板 issue #46）。user_input 里提示词存了两份
// （messages[0].text_content 与 query），平铺对话约 120 KiB 就会触线。
const agentV3UserInputMaxBytes = 256 * 1024

// agentV3ShortTailRunes 是超限时重复传输副本保留的末尾字符数。
const agentV3ShortTailRunes = 1000

func shortOfAgentV3Prompt(prompt string) string {
	runes := []rune(prompt)
	if len(runes) <= agentV3ShortTailRunes {
		return prompt
	}
	return string(runes[len(runes)-agentV3ShortTailRunes:])
}

func availableToolListForUpstream(available []string) []any {
	n := agentV3AvailableToolSlots
	if len(available) > n {
		n = len(available)
	}
	out := make([]any, n)
	for i := 0; i < n; i++ {
		if i < len(available) {
			out[i] = available[i]
		} else {
			out[i] = fmt.Sprintf("__trae_client_tool_slot_%d", i)
		}
	}
	return out
}

// BuildAgentV3Request 以 OpenAI chat payload（map，来自出站 body）构造 create_agent_task 明文 body。
// 失败返回 *AgentV3Error（客户端问题，调用方按请求级 400 处理，不罚号）。
func BuildAgentV3Request(acct *auth.Auth, payload map[string]any, opts AgentV3Options) (*AgentV3Request, error) {
	if acct == nil {
		return nil, agentV3Err("agent-v3: nil account")
	}
	token := strings.TrimSpace(acct.JWT())
	if token == "" {
		return nil, agentV3Err("account access token is empty")
	}
	if payload == nil {
		return nil, agentV3Err("payload must be an object")
	}
	if strings.TrimSpace(opts.ModelKey) == "" {
		return nil, agentV3Err("agent-v3: model key is empty")
	}
	rawMsgs, ok := payload["messages"]
	if !ok {
		return nil, agentV3Err("messages must be an array")
	}
	msgs, ok := rawMsgs.([]any)
	if !ok {
		return nil, agentV3Err("messages must be an array")
	}
	prompt, sysPrompt, imageIDs, err := flattenAgentV3(msgs, opts.UploadImage, AgentV3MaxImageBytes, AgentV3MaxTotalImageBytes)
	if err != nil {
		return nil, err
	}
	servers, toolNames, allowed := BuildAgentV3ToolSpecs(payload)
	rawRules := make([]any, 0, 1)
	if sysPrompt != "" {
		rawRules = append(rawRules, map[string]any{
			"file_path": "SYSTEM_INSTRUCTIONS.md",
			"content":   sysPrompt,
			"rule_type": "always_apply",
		})
	}
	convID := opts.ConversationID
	if convID == "" {
		convID = DeriveConversationID(msgs, opts.ExplicitSession, opts.SessionScope)
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	uid := acct.UID
	deviceID := acct.DeviceID
	vars := agentV3RenderVariables(uid, deviceID, opts.ModelKey, prompt, sysPrompt, now)
	varsJSON, err := marshalNoEscape(vars)
	if err != nil {
		return nil, err
	}
	userMessages := []any{map[string]any{"type": "text", "text_content": prompt}}
	queryItems := []any{map[string]any{"type": "text", "data": map[string]any{"content": prompt}}}
	// 当前轮图片：user_input.messages 用 {"type":"image","image_id":...}，query 同步一份。
	for _, id := range imageIDs {
		userMessages = append(userMessages, map[string]any{"type": "image", "image_id": id})
		queryItems = append(queryItems, map[string]any{"type": "image", "data": map[string]any{"image_id": id}})
	}
	queryBytes, err := marshalNoEscape(queryItems)
	if err != nil {
		return nil, err
	}
	query := string(queryBytes)
	sessionID := ugRandHex(12) // 24 hex chars（对齐 uuid4().hex[:24]）
	userInputID := ugRandHex(12)
	body := map[string]any{
		"agent_id":              nil,
		"tunnel_id":             nil,
		"is_custom_model":       false,
		"provider":              "",
		"conversation_id":       convID,
		"session_id":            sessionID,
		"user_id":               uid,
		"device_id":             deviceID,
		"ide_version":           agentV3ClientVersion(),
		"plugin_channel":        "stable_cn",
		"agent_type":            "solo_agent",
		"function":              "solo_agent",
		"config_name":           opts.ModelKey,
		"model_name":            opts.ModelKey,
		"config_source":         1,
		"agent_version":         "v3",
		"mode_type":             2,
		"is_solo_mode":          true,
		"session_type":          "side_chat",
		"permission_profile_id": "auto_approval",
		"extra": map[string]any{
			"auth_token": token,
			"user_scope": "marscode",
		},
		"query": query,
		"user_input": map[string]any{
			"id":       userInputID,
			"messages": userMessages,
			"query":    query,
		},
		"history_id_list":     []any{},
		"missing_history":     nil,
		"available_tool_list": availableToolListForUpstream(nil),
		"mcp_tool_list":       servers,
		"mcp_tool_name":       toolNames,
		"render_context": map[string]any{
			"variables":  string(varsJSON),
			"references": map[string]any{},
		},
		"request_seq":          1,
		"queue_id":             nil,
		"custom_agent_list":    []any{},
		"custom_subagent_info": map[string]any{},
		"extra_config": map[string]any{
			"disable_parallel_agent":                    true,
			"enable_todo_list":                          true,
			"enable_core_memory":                        false,
			"enable_ask_user_question_tool_user_config": true,
			"enable_init_command_user_config":           false,
			"enable_chat_memory_user_config":            false,
			"enable_cloud_memory_client_config":         false,
			"disable_exit_plan_mode_tool":               true,
			"visible_session_ids":                       nil,
			"hooks_configured":                          false,
		},
		"skill_list":                         []any{},
		"skill_list_changed":                 false,
		"access_type":                        0,
		"is_remote_req":                      false,
		"mcp_folder_base_path":               "",
		"enable_decouple_model_extra_config": true,
		"history_message_limit":              600,
		"raw_rules":                          rawRules,
	}
	// 只有 user_input 计入 256 KiB 上限；常规请求保持原样，超限时只截断被
	// 计数的重复传输副本（user_input.messages[].text_content、user_input.query
	// 与顶层 query），render_context.variables（input / raw_input / user_input）
	// 与 raw_rules 保留全文，网关从 variables 渲染完整上下文。
	if userInputBytes, err := marshalNoEscape(body["user_input"]); err == nil && len(userInputBytes) > agentV3UserInputMaxBytes {
		tail := shortOfAgentV3Prompt(prompt)
		tailMessages := []any{map[string]any{"type": "text", "text_content": tail}}
		tailQueryItems := []any{map[string]any{"type": "text", "data": map[string]any{"content": tail}}}
		for _, id := range imageIDs {
			tailMessages = append(tailMessages, map[string]any{"type": "image", "image_id": id})
			tailQueryItems = append(tailQueryItems, map[string]any{"type": "image", "data": map[string]any{"image_id": id}})
		}
		tailQueryBytes, err := marshalNoEscape(tailQueryItems)
		if err != nil {
			return nil, err
		}
		tailQuery := string(tailQueryBytes)
		shortened := map[string]any{
			"id":       userInputID,
			"messages": tailMessages,
			"query":    tailQuery,
		}
		shortenedBytes, err := marshalNoEscape(shortened)
		if err != nil {
			return nil, err
		}
		if len(shortenedBytes) > agentV3UserInputMaxBytes {
			return nil, agentV3Err("agent-v3 user_input exceeds 256 KiB even with the short tail")
		}
		body["query"] = tailQuery
		body["user_input"] = shortened
	}
	if opts.Effort != "" {
		body["reasoning_effort_level"] = opts.Effort
	}
	raw, err := marshalNoEscape(body)
	if err != nil {
		return nil, err
	}
	return &AgentV3Request{
		Body:           raw,
		AllowedNames:   allowed,
		ConversationID: convID,
		SessionID:      sessionID,
		ModelKey:       opts.ModelKey,
		Effort:         opts.Effort,
		PromptChars:    utf8.RuneCountInString(prompt),
	}, nil
}

// ---------------------------------------------------------------------------
// headers
// ---------------------------------------------------------------------------

// agentV3ClientVersion 从 profile 取 version / code。
func agentV3ClientVersion() string { return agentV3ProfileSnapshot().Headers["client_version"] }

func agentV3ClientVersionCode() string {
	return agentV3ProfileSnapshot().Headers["client_version_code"]
}

// BuildAgentV3Headers 复刻 Python build_headers（官方 Trae CN create_agent_task 头集）。
// 注意 Authorization 前缀与 T1 同源（headers.go 的同一占位符）。
// NormalizeDeviceID 把原始设备号归一化为 15 位纯数字（首位非 0）。
// 已是 15 位纯数字且首位非 0 时原样返回；否则 SHA256("trae-dev:"+raw) 前 8 字节
// 转 uint64，映射到 [100000000000000, 999999999999999]。纯函数、确定性、不漂移。
func NormalizeDeviceID(raw string) string {
	if len(raw) == 15 {
		allDigit, firstNonZero := true, raw[0] != '0'
		for i := 0; i < len(raw); i++ {
			if raw[i] < '0' || raw[i] > '9' {
				allDigit = false
				break
			}
		}
		if allDigit && firstNonZero {
			return raw
		}
	}
	sum := sha256.Sum256([]byte("trae-dev:" + raw))
	var v uint64
	for i := 0; i < 8; i++ {
		v = v<<8 | uint64(sum[i])
	}
	return strconv.FormatUint(100000000000000+v%900000000000000, 10)
}

// NormalizeMachineID 把原始机器号归一化为 64 位小写 hex。
// 已是 64 位小写 hex 时原样返回；否则 SHA256("trae-mid:"+raw) 的 hex。
func NormalizeMachineID(raw string) string {
	if len(raw) == 64 {
		ok := true
		for i := 0; i < len(raw); i++ {
			c := raw[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				ok = false
				break
			}
		}
		if ok {
			return raw
		}
	}
	sum := sha256.Sum256([]byte("trae-mid:" + raw))
	return hex.EncodeToString(sum[:])
}

func BuildAgentV3Headers(a *auth.Auth, requestPin, requestedAt string) http.Header {
	prof := agentV3ProfileSnapshot()
	h := make(http.Header)
	version := prof.Headers["client_version"]
	code := prof.Headers["client_version_code"]
	ua := prof.Headers["user_agent"]
	appID := prof.Headers["app_id"]
	if ua == "" {
		ua = harnessUA
	}
	if appID == "" {
		appID = AppID
	}
	if version == "" {
		version = IdeVersion
	}
	if code == "" {
		code = IdeVersionCode
	}
	var token, uid, dev, mid string
	if a != nil {
		token = strings.TrimSpace(a.JWT())
		uid = a.UID
		dev = a.DeviceID
		mid = a.MachineID
	}
	brand := url.PathEscape(deviceBrand())
	osVer := osVersion()
	trace := ugRandHex(16)
	span := ugRandHex(8)

	h.Set("Content-Type", "application/json")
	h.Set("Accept", "text/event-stream")
	h.Set("User-Agent", ua)
	h.Set("Authorization", "Cloud-IDE-JWT "+token)
	h.Set("X-Cloudide-Token", token)
	h.Set("X-Ide-Token", token)
	h.Set("X-Uid", uid)
	h.Set("X-App-Id", appID)
	h.Set("App-Version", version)
	h.Set("X-App-Version", version)
	h.Set("X-Ide-Version", version)
	h.Set("X-Ide-Version-Code", code)
	h.Set("X-App-Version-Code", code)
	h.Set("X-Ide-Version-Type", "stable")
	h.Set("X-Plugin-Channel", "stable_cn")
	h.Set("Package-Type", "stable_cn")
	h.Set("X-Device-Id", dev)
	h.Set("X-Machine-Id", mid)
	h.Set("X-Device-Type", "windows")
	h.Set("X-Device-Cpu", "Intel")
	h.Set("X-OS-Version", osVer)
	h.Set("X-Device-Brand", brand)
	h.Set("Request-Traffic-Type", "prod")
	h.Set("X-User-Region", "CN")
	h.Set("X-Harness", "1")
	h.Set("X-Bridge-Transport", "aha")
	h.Set("X-Agent-Host-Type", "0")
	h.Set("X-Lgw-Req-Sdk-Type", "3")
	h.Set("X-Custom-Trace-Id", trace)
	h.Set("Traceparent", "00-"+trace+"-"+span+"-01")
	h.Set("X-Flow-Traceparent", "04-"+trace+"-"+span+"-01")
	h.Set("X-Request-Id", "req_"+ugUUIDv4())
	h.Set("X-Trae-Request-Id", ugUUIDv4())
	if requestPin != "" {
		h.Set("X-Request-Pin", requestPin)
	}
	if requestedAt != "" {
		h.Set("X-Requested-At", requestedAt)
		ms := time.Now().UnixMilli()
		if sec, perr := strconv.ParseInt(strings.TrimSpace(requestedAt), 10, 64); perr == nil && sec > 0 {
			ms = sec * 1000 // 与 X-Requested-At 同源（秒级），跨秒边界不漂
		}
		h.Set("X-Requested-At-Ms", strconv.FormatInt(ms, 10))
	}
	return h
}

// ---------------------------------------------------------------------------
// HTTP：POST create_agent_task（流式 SSE）
// ---------------------------------------------------------------------------

// AgentV3Stream 加密并 POST create_agent_task，成功返回 SSE body（调用方 Close）。
// 语义与 ChatStream 一致：非 2xx 返回 rc=nil, status, respBody（供 Classify）；
// 仅传输层失败返回 err；ErrEgressLimited 等哨兵同 ChatStream。
func (c *Client) AgentV3Stream(a *auth.Auth, body []byte, modelKey string) (rc io.ReadCloser, status int, respBody []byte, err error) {
	return c.agentV3Stream(a, body, c.HeaderTimeoutFor(modelKey))
}

// AgentV3StreamWithHeaderTimeout 同 AgentV3Stream，但首字节超时用调用方给定值
// （HALF_OPEN 探测收紧用；<=0 退回按模型默认）。
func (c *Client) AgentV3StreamWithHeaderTimeout(a *auth.Auth, body []byte, modelKey string, header time.Duration) (rc io.ReadCloser, status int, respBody []byte, err error) {
	if header <= 0 {
		return c.AgentV3Stream(a, body, modelKey)
	}
	return c.agentV3Stream(a, body, header)
}

// AgentV3Interrupt 尽力取消一个仍在跑的 create_agent_task 任务。
//
// 协议（trae2api-hub v1.15.0 trae_agent_v3.py:interrupt_task 实测）：POST
// {agentBase}/api/agent/v3/interrupt，body 是**明文** JSON {"task_id": ...}，头集与
// create_agent_task 相同但不带 X-Request-Pin / X-Requested-At（那两个是加密体的配对头）。
// 超时 3s（官方客户端点停止后不等）；任何失败只回错误，调用方只记日志。
// 注意：不经过 egress 速率闸（其余请求都在等桶，取消旧任务不该被自己的限速挡住）。
func (c *Client) AgentV3Interrupt(a *auth.Auth, taskID string) error {
	tid := strings.TrimSpace(taskID)
	if tid == "" || a == nil {
		return nil
	}
	body, merr := json.Marshal(map[string]string{"task_id": tid})
	if merr != nil {
		return merr
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	endpoint := strings.TrimRight(c.agentBaseFor(a), "/") + EpAgentV3Interrupt
	req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if rerr != nil {
		return rerr
	}
	req.Header = BuildAgentV3Headers(a, "", "")
	req.Header.Set("Accept", "application/json")
	if c.t2NormalizeDeviceHeaders.Load() {
		if dev := req.Header.Get("X-Device-Id"); dev != "" {
			req.Header.Set("X-Device-Id", NormalizeDeviceID(dev))
		}
		if mid := req.Header.Get("X-Machine-Id"); mid != "" {
			req.Header.Set("X-Machine-Id", NormalizeMachineID(mid))
		}
	}
	c.timeoutMu.RLock()
	hc := c.HTTP
	c.timeoutMu.RUnlock()
	resp, derr := hc.Do(req)
	if derr != nil {
		return derr
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("agent-v3 interrupt: upstream %d body=%s", resp.StatusCode, truncate(string(raw), 160))
	}
	// 200 也可能带业务码（code 非 0/200）：只记不改行为，返回错误让调用方打一行日志。
	if len(raw) > 0 {
		var obj map[string]any
		if json.Unmarshal(raw, &obj) == nil {
			if code, has := obj["code"]; has && code != nil {
				if cs := agentV3ToString(code); cs != "" && cs != "0" && cs != "200" {
					return fmt.Errorf("agent-v3 interrupt: code=%s msg=%s", cs, truncate(agentV3Str(obj["message"]), 120))
				}
			}
		}
	}
	return nil
}

// ChatBodyHasImages 判断 OpenAI chat 请求体是否含图片 part（T2 一期不支持图片 →
// 含图请求只能走 T1，严禁静默丢图）。
func ChatBodyHasImages(body []byte) bool {
	var obj struct {
		Messages []map[string]any `json:"messages"`
	}
	if json.Unmarshal(body, &obj) != nil {
		return false
	}
	for _, m := range obj.Messages {
		for _, part := range agentV3ContentParts(m["content"]) {
			if _, isImg := agentV3PartImageURL(part); isImg {
				return true
			}
		}
	}
	return false
}

func (c *Client) agentV3Stream(a *auth.Auth, body []byte, header time.Duration) (rc io.ReadCloser, status int, respBody []byte, err error) {
	encBody, pin, requestedAt, encErr := EncryptChatBody(body)
	if encErr != nil {
		return nil, 0, nil, encErr
	}
	endpoint := strings.TrimRight(c.agentBaseFor(a), "/") + EpAgentV3Task
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader([]byte(encBody)))
	if err != nil {
		return nil, 0, nil, err
	}
	req = tagEgress(req, a)
	req.Header = BuildAgentV3Headers(a, pin, requestedAt)
	if c.t2NormalizeDeviceHeaders.Load() && a != nil {
		if dev := req.Header.Get("X-Device-Id"); dev != "" {
			req.Header.Set("X-Device-Id", NormalizeDeviceID(dev))
		}
		if mid := req.Header.Get("X-Machine-Id"); mid != "" {
			req.Header.Set("X-Machine-Id", NormalizeMachineID(mid))
		}
	}

	// 请求级首字节定时器（同 chatStream）：只作用于 Do 阶段；拿到响应头后停表。
	reqCtx, cancel := context.WithCancel(context.Background())
	req = req.WithContext(reqCtx)
	// 三态：0=待定 1=Do 已返回 2=已超时。AfterFunc 回调只在 CAS(0→2) 成功时 cancel；
	// 主 goroutine Do 返回后 CAS(0→1) 失败即判超时。避免「Stop()=false 但回调还没执行」
	// 的窗口把已成功返回的流误掐断。
	var hdrState atomic.Int32
	var hdrTimer *time.Timer
	if header > 0 {
		hdrTimer = time.AfterFunc(header, func() {
			if hdrState.CompareAndSwap(0, 2) {
				cancel()
			}
		})
	}
	// 锁内只快照 hc / idle，立刻释放读锁再 Do：绝不持 RLock 跨阻塞网络调用，
	// 否则热改超时（SetTimeouts 写锁）会被在途 Do 卡住并连带挂起所有新请求。
	c.timeoutMu.RLock()
	hc := c.HTTP
	if c.StreamHTTP != nil {
		hc = c.StreamHTTP
	}
	idle := c.idleTimeout
	c.timeoutMu.RUnlock()
	resp, err := hc.Do(req)
	timedOut := false
	if hdrTimer != nil {
		hdrTimer.Stop()
		if !hdrState.CompareAndSwap(0, 1) {
			timedOut = true // 回调已赢下 CAS(0→2)
		}
	}
	if timedOut {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		cancel()
		herr := fmt.Errorf("agent_v3 header timeout after %s", header)
		log.Printf("agent_v3_stream uid=%s: %v", authUID(a), herr)
		return nil, 0, nil, herr
	}
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		cancel()
		if errors.Is(err, egresslimit.ErrLimited) {
			log.Printf("agent_v3_stream uid=%s: egress rate limited (waited %v)", authUID(a), egresslimit.WaitCap)
			return nil, 0, nil, ErrEgressLimited
		}
		log.Printf("agent_v3_stream uid=%s: transport error: %v", authUID(a), err)
		return nil, 0, nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		cancel()
		kind := Classify(resp.StatusCode, string(raw))
		log.Printf("agent_v3_stream uid=%s: upstream %d %s body=%s",
			authUID(a), resp.StatusCode, kind, truncate(string(raw), 200))
		return nil, resp.StatusCode, raw, nil
	}
	streamBody := resp.Body
	if idle > 0 {
		streamBody = &idleTimeoutReader{rc: streamBody, idle: idle}
	}
	return &cancelReadCloser{ReadCloser: streamBody, cancel: cancel}, resp.StatusCode, nil, nil
}

func authUID(a *auth.Auth) string {
	if a == nil {
		return ""
	}
	return a.UID
}

// ---------------------------------------------------------------------------
// 小工具（前缀 av3/agentV3 避免与包内其它 helper 冲突）
// ---------------------------------------------------------------------------

func agentV3Str(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func agentV3ToString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	default:
		return fmt.Sprint(x)
	}
}

func agentV3FirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func av3Truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	case json.Number:
		f, err := x.Float64()
		return err == nil && f != 0
	default:
		return true
	}
}

// av3NonNegInt 尽力把 JSON 值转成非负整数（对齐 Python int() 接受数字/数字串）。
func av3NonNegInt(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if n < 0 {
			return 0, false
		}
		return int64(n), true
	case int:
		if n < 0 {
			return 0, false
		}
		return int64(n), true
	case int64:
		if n < 0 {
			return 0, false
		}
		return n, true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			if i < 0 {
				return 0, false
			}
			return i, true
		}
		return 0, false
	case string:
		i, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		if err != nil || i < 0 {
			return 0, false
		}
		return i, true
	}
	return 0, false
}

// av3ToInt64 业务码转换（float64/字符串/数字都认，认不出为 0）。
func av3ToInt64(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int:
		return int64(n)
	case int64:
		return n
	case json.Number:
		i, _ := n.Int64()
		return i
	case string:
		if i, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64); err == nil {
			return i
		}
	}
	return 0
}
