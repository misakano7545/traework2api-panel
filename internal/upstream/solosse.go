// solosse.go SOLO 自定义 SSE 解析 → OpenAI SSE（流式转换 + 非流式聚合）。
//
// SOLO 事件序列（SPEC §4.6，实测）：
//
//	id:1
//	event:metadata
//	data:{"model":"","session_id":"...","prompt_completion_id":0,...}
//
//	id:2
//	event:timing_cost
//	data:{"name":"llm_raw_chat_v2",...}
//
//	event:output                          ← ×N，核心内容
//	data:{"response":"<content 增量>",
//	      "reasoning_content":"<思考链增量>",
//	      "tool_calls":<null 或工具调用>}
//
//	event:extra_info                       ← 含 reasoning_content 完整版
//	event:token_usage
//	data:{"prompt_tokens":21,"completion_tokens":142,"total_tokens":163,"reasoning_tokens":135}
//
//	event:done
//	data:{"finish_reason":"stop"}
package upstream

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ErrEmptyStream 上游 200 但整条流没产出任何模型事件（无 output、无 token_usage、无 error）。
// 这不是「模型回了空话」，而是上游空转了一次——调用方据此换号重试，而不是把空回复
// 当成成功写回客户端（照 autumnsentiment/Trae2api-cn 的「首个模型事件前空响应可重试一次」）。
var ErrEmptyStream = errors.New("upstream returned an empty stream")

// keepaliveInterval 下游保活间隔：上游长时间只思考不出字（或大模型首字极慢）时，
// 定期往下游写一个 SSE 注释帧，防中间盒（Cloudflare 空闲 ~100s）、客户端 idle 计时器把连接掐掉。
//
//	注释帧只对 chat 直通类客户端有效；codex 系按事件判活（stream_idle_timeout_ms），
//	那种情况要靠 reasoning 事件，注释帧救不了——这里也不是为它加的。
//
// 15s 是「远小于任何空闲阈值、又几乎不产生流量」的取值；0 = 关闭。变量而非常量只为测试能调小。
var keepaliveInterval = 15 * time.Second

// headKeepaliveInterval 首帧之前（上游已回 200、第一个数据帧还没到）的保活节拍。
//
// 秒级而不是 15s：客户端放弃的最大耐心在 3~4 秒，不是 15 秒。实测（参考实现
// workbuddy2api 线上，同类客户端 Codex/ZCode）四次「零内容 + client_gone」中断
// 全部落在 3.46~4.09s —— 上游在预填充大上下文，而这期间一个字节都没写，客户端
// 自己把连接关了。补 1.5s 注释帧后首个字节从 5.2s 降到 1.5s（读者看到的是「等
// 一秒后开始动」而不是「连接僵死」）。
//
// 分档的理由与代价：注释帧会提交 200，所以「首帧否决还能不能换号」必须从
// 「有没有写过字节」改成「有没有写过数据帧」（见 streamOpts 的 chunkWritten）。
// 0 = 不分档（退回只用 keepaliveInterval）。变量而非常量只为测试能调小。
var headKeepaliveInterval = 1500 * time.Millisecond

// HeadKeepaliveInterval 当前的首帧前保活节拍（0 = 不分档）。
// 聚合/预取模式要把同一节拍用在「整条回答生成中」的静默窗口上，
// 否则那个窗口比原来「首帧前」长得多，客户端会自己把连接关掉。
func HeadKeepaliveInterval() time.Duration { return headKeepaliveInterval }

// SetKeepaliveIntervals 调整保活节拍（head = 首帧前，idle = 首帧后）。idle<=0 关闭保活；
// head<=0 表示不分档。供测试与热改入口使用：包级变量被每个请求读一次，对**新请求**生效。
func SetKeepaliveIntervals(head, idle time.Duration) {
	headKeepaliveInterval, keepaliveInterval = head, idle
}

// keepaliveLine SSE 注释帧（以 ':' 开头，客户端解析器一律忽略，不占事件通道）。
const keepaliveLine = ": keepalive\n\n"

// SOLOEvent 单条 SOLO SSE 事件（归一化）。
type SOLOEvent struct {
	Event        string          // metadata | timing_cost | output | extra_info | token_usage | done | error
	Response     string          // output: content 增量
	Reasoning    string          // output: 思考链增量
	ToolCalls    json.RawMessage // output: 工具调用（null 或对象/数组）
	Usage        map[string]any  // token_usage
	SessionID    string          // metadata: 上游为本次会话分配的 session_id（账单回查用）
	FinishReason string          // done
	ErrorCode    int64           // error
	ErrorMessage string          // error
}

// SOLOStreamError 上游 SSE 流内的业务错误（event:error）。非流式聚合时返回，
// 调用方可据此分类冷却账号并轮转。
type SOLOStreamError struct {
	Code int64
	Msg  string
}

func (e *SOLOStreamError) Error() string {
	return fmt.Sprintf("solo error code=%d msg=%s", e.Code, e.Msg)
}

// soloSpecificKind 只看**具体**判据（业务码 + 文案标记）；认不出返回 ok=false。
//
// 拆出来是给 HTTP 级 Classify 共用同一张表（README 一直写着「HTTP 级与 event:error
// 共用一张表」，代码里其实只有这张开关）。区间/兜底**不算**具体判据：HTTP 4xx 的 body
// 里出现一个认不出的业务码时，该按 HTTP 状态归 Client，不能落到流内那套「认不出就按
// 上游故障罚号」的兜底（把 11101 bad param 罚成 ErrServer 会白喂熔断）。
func soloSpecificKind(code int64, msg string) (ErrKind, bool) {
	lower := strings.ToLower(msg)
	switch {
	// 1005 plan 权益不足。文字判据只在**没有结构化业务码**时才用（code==0）：否则
	// 111005 这种「数字里含 1005」的未知码会被误判成 12h 硬冷却（Classify 现在会无条件查这张表）。
	case code == 1005 || (code == 0 && strings.Contains(lower, "plan")):
		return ErrPlanLimit, true
	// 模型配置为空 / 参数非法是**模型**问题，不是账号问题，罚号没有意义。
	// 实测：function 给错通道时上游回 4001 "the param is invalid"，
	// 旧口径按罚号计数，一次客户端参数错误就把好号推向熔断。
	case code == 4001 || strings.Contains(lower, "model config is empty"):
		return ErrNone, true
	// 4011 = 通道级速率/额度限制（实测 2026-09-28：同一账号 coder 通道被 4011 拒时，
	// Work 通道照常出正文）。归 ErrSoftRate，但 noteFailure 只做「账号×模型」冷却，
	// 不罚整个账号：Work 通道与同号其它模型都不受影响。旧口径归 ErrNone（完全不冷却），
	// 被上游拒绝的号会在每次请求里被重新选中——2026-12-13 实测一池 18 号中 14 号持续
	// 4011，当日 39 次请求 29 次先撞这些号再换号。4011 既可能是短时限流，也可能是
	// 设备号被上游拒（UUID/高位号），冷却阶梯至少能把两类都挡在选号之外。
	// 2026-12-26 新增协议的端点准入拒绝（access_rejected [U002]）单列：它是请求/
	// 协议形态不合法，不是账号限流，按软冷却处理会把一次协议问题放大成全池 503。
	case (code == 4011 || code == 0) && strings.Contains(lower, "access_rejected [u002]"):
		return ErrNone, true
	case code == 4011:
		return ErrSoftRate, true
	// 4026 = 上下文超长（实测：dev 窗口 232768 的模型发 ~250K token 回
	// {"code":4026,"message":"We're sorry, your context length has exceeded the maximum limit."}）。
	// 这是**调用方**的问题，不是账号的：老口径靠下面那条 "exceeded" 子串把它归成 ErrSoftRate，
	// 于是一个客户端发超长 prompt 就给好号上软冷却（60s 起、指数到 2h）；它一重试，
	// 轮转过的每个号都跟着躺下，几次就能把整池冻住。放在 4008/quota 之前，别被 "exceeded" 抢走。
	case code == 4026 || strings.Contains(lower, "context length"):
		return ErrNone, true
	// 4054 = 模型侧瞬态失败（实测文案「模型请求失败，请稍后重试」）。
	// 2026-12-06：此前**完全没有判据** —— 文案里既没有 quota/exceeded/rate，也没有
	// 结构化码命中，于是掉进下面的兜底：HTTP 走 Classify → ErrClient → NoteDegrade 降权；
	// 流内走 Kind() → 业务码 4054 不在 4xx/5xx 区间 → 默认 ErrServer。同一个码两条路
	// 罚得还不一样，而且都罚得过头。它明确是「稍后重试」的瞬态，按软限流处理。
	// 放在 4008/quota 之前：虽然 4054 文案不含那几个词，但顺序上保持「具体码优先」。
	case code == 4054 || strings.Contains(lower, "模型请求失败"):
		return ErrSoftRate, true
	// 4008/quota 走**软冷却**（README 有实测政策），不是 12h 计划冷却：它是可自愈的限流，
	// 不是权益不足。
	case code == 4008 || strings.Contains(lower, "quota") ||
		strings.Contains(lower, "exceeded") || strings.Contains(lower, "rate"):
		return ErrSoftRate, true
	// 1001 / 20101 = 登录态失效（magpie 的 opencode-trae-auth 插件把 1001/20101/401 归
	// 同一档 "lapsed"：不要当降权/熔断处理，而是标记该号需要重新登录）。
	// 旧口径：这两个码在 HTTP 路径落进 Classify 的「4xx 一律 ErrClient」→ NoteDegrade 降权；
	// 在流内路径落进 default → ErrServer 熔断计数。两条路都在惩罚一个「凭证过期」的号，
	// 罚到熔断之后，即使重新登录也会带着一堆历史错误计数，需要更久才回到可用。
	// 归 ErrSessionDead：走「连续达阈值才禁用」那套，语义正好是「这号需要重登」。
	case code == 1001 || code == 20101:
		return ErrSessionDead, true
	case code == 401:
		return ErrSessionDead, true
	case code == 429:
		return ErrSoftRate, true
	case code == 404:
		return ErrNotFound, true
	}
	return ErrNone, false
}

// Kind 将 SSE 流内错误分类，口径照参考实现 trae-workbuddy-switch 的 classify_solo：
// 先看具体判据（业务码 + 文案，见 soloSpecificKind），认不出才按数字区间归类。
// 顺序有讲究 —— 把 1005 当 Client 会让一个额度耗尽的号在几十分钟后被反复重试；
// 把业务码（1005/4001/4023…）按 `>= 500` 之类的区间吞掉，则会把最需要单独识别的一类
// 全归成 Server。流内只有业务码可看，所以这里的兜底比 HTTP 级狠（照旧：认不出的码
// 按上游侧故障处理）。
func (e *SOLOStreamError) Kind() ErrKind {
	if k, ok := soloSpecificKind(e.Code, e.Msg); ok {
		return k
	}
	switch {
	// 只有真正的 HTTP 状态码区间才映射为 Client / Server（显式写区间上界）。
	case e.Code >= 400 && e.Code < 500:
		return ErrClient
	case e.Code >= 500 && e.Code < 600:
		return ErrServer
	case e.Code == 0:
		return ErrNone
	default:
		// 认不出的业务码按「上游侧故障」处理：与旧口径（一律罚号计数）一致，也与参考实现
		// 把 BusinessError 映射成 300s 冷却同向。只有明确与账号无关的码才不罚号。
		return ErrServer
	}
}

// ParseSOLOLine 解析一条事件（eventName 为 event 行值，dataLine 为 data 行值）。
func ParseSOLOLine(eventName, dataLine string) (*SOLOEvent, error) {
	ev := &SOLOEvent{Event: strings.TrimSpace(eventName)}
	if dataLine == "" {
		return ev, nil
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(dataLine), &raw); err != nil {
		return nil, err
	}
	switch ev.Event {
	case "metadata":
		// 上游在这一帧给出真实 session_id；账单按它聚合，比客户端自报的 id 可靠。
		if v, ok := raw["session_id"].(string); ok {
			ev.SessionID = v
		}
	case "output":
		if v, ok := raw["response"].(string); ok {
			ev.Response = v
		}
		if v, ok := raw["reasoning_content"].(string); ok {
			ev.Reasoning = v
		}
		if tc, ok := raw["tool_calls"]; ok {
			ev.ToolCalls, _ = json.Marshal(tc)
		}
	case "token_usage":
		ev.Usage = raw
		mirrorOpenAIUsage(raw)
	case "done":
		if v, ok := raw["finish_reason"].(string); ok {
			ev.FinishReason = v
		}
	case "error":
		if v, ok := raw["code"].(float64); ok {
			ev.ErrorCode = int64(v)
		}
		if v, ok := raw["message"].(string); ok {
			ev.ErrorMessage = v
		}
	}
	return ev, nil
}

// mirrorOpenAIUsage 给 SOLO 的 token_usage 补上 OpenAI 兼容层读的嵌套字段。
// 上游只报顶层 cache_read_input_tokens / reasoning_tokens，客户端读的是
// prompt_tokens_details.cached_tokens / completion_tokens_details.reasoning_tokens，
// 不补就一律显示缓存未命中（issue #3）。就地改写：raw 是每帧新建的 map。
// 上游报了 0 也照写——0 是「量过、没命中」，缺字段是「没量」。
func mirrorOpenAIUsage(u map[string]any) {
	if u == nil {
		return
	}
	if c, ok := u["cache_read_input_tokens"].(float64); ok {
		u["cached_tokens"] = c
		u["prompt_cache_hit_tokens"] = c
		u["prompt_tokens_details"] = map[string]any{"cached_tokens": c}
	}
	if r, ok := u["reasoning_tokens"].(float64); ok {
		u["completion_tokens_details"] = map[string]any{"reasoning_tokens": r}
	}
}

// sseState 维护一行 SSE 的 event/data 跨行累积。
type sseState struct {
	event string
	data  strings.Builder
}

// reset 清空状态（事件边界触发）。
func (s *sseState) reset() {
	s.event = ""
	s.data.Reset()
}

// scanLine 处理一行；返回该行触发的事件（事件边界时解析并返回）。
func scanLine(st *sseState, line string) *SOLOEvent {
	switch {
	case line == "":
		if st.event == "" {
			st.reset()
			return nil
		}
		ev, err := ParseSOLOLine(st.event, st.data.String())
		st.reset()
		if err != nil {
			return nil
		}
		return ev
	case strings.HasPrefix(line, "event:"):
		st.event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
	case strings.HasPrefix(line, "data:"):
		st.data.WriteString(strings.TrimPrefix(line, "data:"))
	case strings.HasPrefix(line, ":"):
		// 注释行忽略
	}
	return nil
}

// maxSSELine 单行上限。ReadString 遇到永不换行的坏帧会一直往内存里堆，
// 真实帧最大也就 tool_calls 参数级别（几百 KB），8 MB 足够。
const maxSSELine = 8 << 20

// sseLine 读一行（含换行符），语义同 bufio.ReadString('\n')，但单行超过 maxSSELine 时报错而不是继续堆内存。
func sseLine(br *bufio.Reader) (string, error) {
	var sb strings.Builder
	for {
		chunk, err := br.ReadSlice('\n')
		if sb.Len()+len(chunk) > maxSSELine {
			return "", fmt.Errorf("SSE 单行超过 %d 字节，判流坏", maxSSELine)
		}
		sb.Write(chunk)
		if err == nil {
			return sb.String(), nil
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		return sb.String(), err // io.EOF 等：连已读部分一起返回，调用方语义不变
	}
}

// Aggregate 读取完整 SOLO SSE，聚合 response + reasoning + tool_calls + usage，
// 产出单个 OpenAI chat.completion（非流式）。
func Aggregate(r io.Reader) (map[string]any, error) {
	resp, _, err := AggregateStat(r)
	return resp, err
}

// appendUnique 去重追加（M4 跨段 session 记录）。
func appendUnique(xs []string, v string) []string {
	for _, x := range xs {
		if x == v {
			return xs
		}
	}
	return append(xs, v)
}

// AggregateStat 同 Aggregate，另外回传下发给客户端的统计（含上游 metadata
// 里的 session_id，供计费账单回查使用）。
func AggregateStat(r io.Reader) (map[string]any, *StreamStat, error) {
	return aggregateStatDec(NewSOLODecoder(r))
}

// AggregateDecoderStat 同 AggregateStat，事件源为统一 EventDecoder（T2 路径用）。
func AggregateDecoderStat(dec EventDecoder) (map[string]any, *StreamStat, error) {
	return aggregateStatDec(dec)
}

func aggregateStatDec(dec EventDecoder) (map[string]any, *StreamStat, error) {
	var (
		id           string
		content      strings.Builder
		reasoning    strings.Builder
		finishReason = "stop"
		usage        map[string]any
		toolCalls    = map[int]map[string]any{}
		toolOrder    []int
		upstreamErr  error
		sessionID    string
		sessionIDs   []string
	)
	for {
		ev, err := dec.Next()
		if err != nil && err != io.EOF {
			return nil, nil, err
		}
		if ev != nil {
			switch ev.Event {
			case "metadata":
				if ev.SessionID != "" {
					sessionID = ev.SessionID
					sessionIDs = appendUnique(sessionIDs, ev.SessionID)
				}
			case "output":
				content.WriteString(ev.Response)
				reasoning.WriteString(ev.Reasoning)
				mergeToolCallJSON(toolCalls, &toolOrder, ev.ToolCalls)
			case "token_usage":
				usage = ev.Usage
			case "done":
				if ev.FinishReason != "" {
					finishReason = ev.FinishReason
				}
			case "error":
				upstreamErr = &SOLOStreamError{Code: ev.ErrorCode, Msg: ev.ErrorMessage}
			}
		}
		if err == io.EOF {
			break
		}
	}
	if upstreamErr != nil {
		return nil, nil, upstreamErr
	}
	// 空流：一个模型事件都没有（无 output/usage/error）→ 上游空转，交给调用方换号重试。
	if content.Len() == 0 && reasoning.Len() == 0 && len(toolOrder) == 0 && usage == nil {
		return nil, nil, ErrEmptyStream
	}
	if id == "" {
		id = fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	}
	message := map[string]any{
		"role":    "assistant",
		"content": content.String(),
	}
	if reasoning.Len() > 0 {
		message["reasoning_content"] = reasoning.String()
	}
	if len(toolOrder) > 0 {
		sortInts(toolOrder)
		calls := make([]map[string]any, 0, len(toolOrder))
		for _, idx := range toolOrder {
			calls = append(calls, toolCalls[idx])
		}
		message["tool_calls"] = calls
		// 同一处上游伪装，聚合路径也要改（见 streamOpts 的 done 分支）：
		// 非流式客户端拿到 stop 同样不会执行工具，只修流式等于没修一半。
		if finishReason == "" || finishReason == "stop" {
			finishReason = "tool_calls"
		}
	}
	resp := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   "",
		"choices": []any{
			map[string]any{
				"index":         0,
				"message":       message,
				"finish_reason": finishReason,
			},
		},
	}
	if usage != nil {
		resp["usage"] = usage
	}
	return resp, &StreamStat{SessionID: sessionID, SessionIDs: sessionIDs}, nil
}

// errAggregateTooLarge 聚合缓冲超限。因为此时一个数据帧都还没下发，调用方可以换号。
var errAggregateTooLarge = errors.New("聚合缓冲超过上限")

// cappedReader 读到 max 字节后返回错误而不是静默截断。
//
// 为什么要它：伪流式把整条回复攒在内存里才下发，一个超长输出（或上游持续吐垃圾）
// 就能把网关撑爆。静默截断更糟——客户端会拿到一个「看起来正常」的半截回答，
// 而 we 又因为已下发无法换号。显式失败至少还能走换号路径。
type cappedReader struct {
	r         io.Reader
	remaining int64
}

func (c *cappedReader) Read(p []byte) (int, error) {
	if c.remaining <= 0 {
		return 0, errAggregateTooLarge
	}
	if int64(len(p)) > c.remaining {
		p = p[:c.remaining]
	}
	n, err := c.r.Read(p)
	c.remaining -= int64(n)
	return n, err
}

// AggregateStatCapped 同 AggregateStat，但总读取量超过 maxBytes 时返回错误。
// maxBytes <= 0 表示不限。
func AggregateStatCapped(r io.Reader, maxBytes int64) (map[string]any, *StreamStat, error) {
	if maxBytes <= 0 {
		return AggregateStat(r)
	}
	return AggregateStat(&cappedReader{r: r, remaining: maxBytes})
}

// StreamAggregated 把 Aggregate 的结果「回放」成 OpenAI SSE 流。
//
// 为什么需要（2026-12-06，伪流式）：真流式一旦写出第一个 chat.completion.chunk，
// 客户端就已经把它当成 assistant 输出的一部分，之后上游断流/流内报错**无法换号**
// （换号只能得到重复、缺口或两段互相矛盾的回答，且没有通用的 SSE rewind 语义）。
// 纯聚合模式的核心就是把「下发」推迟到整条回复成功之后：失败时一个数据帧都没写，
// 换号对客户端完全透明。
//
// 代价是 TTFT 变成完整回答耗时，所以默认关闭，由 stream_recovery.mode 打开。
//
// 合成规则（对齐 OpenAI SSE 规范与客户端解析习惯）：
//   - 正文 → delta.content
//   - 思考链 → delta.reasoning_content（与 streamOpts 的写法保持一致）
//   - tool_calls → delta.tool_calls（**流式形状**：index/id/type/function，不是 message 形状）
//   - 最后一个 chunk 带 finish_reason，usage 挂在这一帧
//   - 只写一次 [DONE]
//
// 返回 error 只在写客户端失败时非 nil（此时已下发数据，调用方不能再换号）。
func StreamAggregated(w http.ResponseWriter, resp map[string]any, stat *StreamStat, model string) error {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	fl, _ := w.(http.Flusher)

	id, _ := resp["id"].(string)
	if id == "" {
		id = fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	}
	created := time.Now().Unix()
	if v, ok := resp["created"].(float64); ok && v > 0 {
		created = int64(v)
	} else if v, ok := resp["created"].(int64); ok && v > 0 {
		created = v
	}

	// 先把 choices[0] 的 message 拆出来（Aggregate 固定产 map 形状）。
	var message map[string]any
	var finish string
	if ch, ok := resp["choices"].([]any); ok && len(ch) > 0 {
		if c0, ok := ch[0].(map[string]any); ok {
			message, _ = c0["message"].(map[string]any)
			finish, _ = c0["finish_reason"].(string)
		}
	}
	if finish == "" {
		finish = "stop"
	}

	writeChunk := func(delta map[string]any, finishReason string, usage map[string]any) error {
		chunk := map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []any{map[string]any{
				"index": 0,
				"delta": delta,
			}},
		}
		choice := chunk["choices"].([]any)[0].(map[string]any)
		if finishReason != "" {
			choice["finish_reason"] = finishReason
		}
		if usage != nil {
			chunk["usage"] = usage
		}
		raw, err := json.Marshal(chunk)
		if err != nil {
			return err
		}
		if _, err := io.WriteString(w, "data: "+string(raw)+"\n\n"); err != nil {
			return err
		}
		if fl != nil {
			fl.Flush()
		}
		return nil
	}

	// role 帧：与真流式路径一致，客户端靠它初始化 assistant 消息。
	if err := writeChunk(map[string]any{"role": "assistant", "content": ""}, "", nil); err != nil {
		return err
	}

	var usage map[string]any
	if u, ok := resp["usage"].(map[string]any); ok {
		usage = u
	}

	if message != nil {
		if rc, ok := message["reasoning_content"].(string); ok && rc != "" {
			if err := writeChunk(map[string]any{"reasoning_content": rc}, "", nil); err != nil {
				return err
			}
		}
		if c, ok := message["content"].(string); ok && c != "" {
			if err := writeChunk(map[string]any{"content": c}, "", nil); err != nil {
				return err
			}
		}
		if tcs, ok := message["tool_calls"].([]map[string]any); ok && len(tcs) > 0 {
			if err := writeToolCallDeltas(w, tcs, writeChunk); err != nil {
				return err
			}
		} else if tcsAny, ok := message["tool_calls"].([]any); ok && len(tcsAny) > 0 {
			conv := make([]map[string]any, 0, len(tcsAny))
			for _, x := range tcsAny {
				if m, ok := x.(map[string]any); ok {
					conv = append(conv, m)
				}
			}
			if err := writeToolCallDeltas(w, conv, writeChunk); err != nil {
				return err
			}
		}
	}

	// 收尾帧序：挂了 SettleUsage（credits_enabled）才用插件帧序「finish 帧不带
	// usage → 同步结算补 credit → 独立 usage-only 帧（choices:[]）→ [DONE]」；
	// 未挂时保持既有行为（usage 与 finish 同帧），零行为变化。
	if usage != nil && stat != nil && stat.SettleUsage != nil {
		if err := writeChunk(map[string]any{}, finish, nil); err != nil {
			return err
		}
		stat.SettleUsage(usage)
		uchunk := map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []any{},
			"usage":   usage,
		}
		raw, _ := json.Marshal(uchunk)
		if _, err := io.WriteString(w, "data: "+string(raw)+"\n\n"); err != nil {
			return err
		}
		if fl != nil {
			fl.Flush()
		}
	} else if err := writeChunk(map[string]any{}, finish, usage); err != nil {
		return err
	}
	if _, err := io.WriteString(w, "data: [DONE]\n\n"); err != nil {
		return err
	}
	if fl != nil {
		fl.Flush()
	}
	if stat != nil {
		_ = w
	}
	return nil
}

// writeToolCallDeltas 把聚合后的 tool_calls 拍成流式形状。
//
// 关键差别（踩过就懂）：流式客户端要的是
//
//	delta.tool_calls = [{"index":0,"id":"call_x","type":"function",
//	                     "function":{"name":"get_weather","arguments":"{\"city\":\"SH\"}"}}]
//
// 而不是 message 形状的 {"message":{"tool_calls":[...]}}。把 message 形状直接塞进
// delta 会让 openai-python / Claude 客户端解析不出工具调用，表现为「模型没调工具」。
func writeToolCallDeltas(w http.ResponseWriter, tcs []map[string]any,
	writeChunk func(map[string]any, string, map[string]any) error) error {
	deltas := make([]any, 0, len(tcs))
	for i, tc := range tcs {
		fn := map[string]any{}
		if f, ok := tc["function"].(map[string]any); ok {
			fn = f
		}
		entry := map[string]any{
			"index": i,
			"type":  "function",
		}
		if id, ok := tc["id"].(string); ok && id != "" {
			entry["id"] = id
		}
		entry["function"] = map[string]any{
			"name":      fn["name"],
			"arguments": fn["arguments"],
		}
		deltas = append(deltas, entry)
	}
	return writeChunk(map[string]any{"tool_calls": deltas}, "", nil)
}

// mergeToolCallJSON 把 SOLO output.tool_calls（json.RawMessage，可能 null/对象/数组）
// 合并进 toolCalls（按 index）。
func mergeToolCallJSON(toolCalls map[int]map[string]any, toolOrder *[]int, raw json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err != nil {
		var one map[string]any
		if json.Unmarshal(raw, &one) != nil {
			return
		}
		arr = []map[string]any{one}
	}
	for _, call := range arr {
		if call == nil {
			continue
		}
		idx := 0
		if v, ok := call["index"].(float64); ok {
			idx = int(v)
		}
		merged, seen := toolCalls[idx]
		if !seen {
			merged = map[string]any{"index": idx}
			toolCalls[idx] = merged
			*toolOrder = append(*toolOrder, idx)
		}
		mergeToolCallDelta(merged, call)
	}
}

// mergeToolCallDelta 把流式 tool_call 片段合并到累计对象：
// id/type/function.name 直覆盖，function.arguments 拼接。
// 上游 SOLO 用 `function_call` 字段（实测），OpenAI 标准用 `function`；两者都兼容。
func mergeToolCallDelta(merged, delta map[string]any) {
	if v, ok := delta["id"].(string); ok && v != "" {
		merged["id"] = v
	}
	if v, ok := delta["type"].(string); ok && v != "" {
		merged["type"] = v
	}
	df, _ := delta["function"].(map[string]any)
	if df == nil {
		df, _ = delta["function_call"].(map[string]any) // SOLO 专属字段名
	}
	if df == nil {
		return
	}
	// 清理 SOLO 专属字段,只保留标准 OpenAI function 结构(name/arguments)
	delete(df, "namespace")
	delete(df, "partial_arguments")
	mf, _ := merged["function"].(map[string]any)
	if mf == nil {
		mf = map[string]any{}
		merged["function"] = mf
	}
	if v, ok := df["name"].(string); ok && v != "" {
		mf["name"] = v
	}
	if v, ok := df["arguments"].(string); ok && v != "" {
		if prev, _ := mf["arguments"].(string); prev != "" {
			mf["arguments"] = prev + v
		} else {
			mf["arguments"] = v
		}
	}
}

// sortInts 升序排序（避免引 sort 包只为三行）。
func sortInts(a []int) {
	for i := 0; i < len(a)-1; i++ {
		for j := i + 1; j < len(a); j++ {
			if a[j] < a[i] {
				a[i], a[j] = a[j], a[i]
			}
		}
	}
}

// StreamStat 下发统计：stat 非 nil 时由 Stream* 回填，供调用方记账。
// ToolCalls 在**帧写给客户端的那一刻**置 1——客户端中途断开也算它收到过。
// addSessionID 去重记录本轮出现过的 session_id（M4）。
func (s *StreamStat) addSessionID(id string) {
	if s == nil || id == "" {
		return
	}
	for _, x := range s.SessionIDs {
		if x == id {
			return
		}
	}
	s.SessionIDs = append(s.SessionIDs, id)
}

type StreamStat struct {
	ToolCalls int
	// SessionID 上游 metadata 事件里最后一个 session_id（没有 metadata 时为空）。
	// 账单回查按它查，比客户端自报的 id 可靠；只在主线程写，读取发生在
	// Stream* 返回之后，因此不需要额外同步。
	SessionID string
	// SessionIDs 记录本轮（含自动续写的多个上游段）出现过的全部不同 session_id。
	// codex 复审 M4：续写若换了 session，账单按会话累计，只查最后一段会把整轮
	// 积分错归到最后一个会话；出现多个时调用方应放弃整轮精确值（省略 credit）。
	SessionIDs []string
	// SettleUsage 可选：在终态 done 写出带 usage 的收尾帧之前调用，允许回调
	// 就地给 usage 补字段（如同步回查账单得到的真实 usage.credit）。
	// 约定：实现必须有界、不得长时间持锁；只在终态 done 触发一次（续写中途的
	// 段间 token_usage 不触发），回调内可延迟读取 SessionID。
	SettleUsage func(usage map[string]any)
}

// Stream 流式转换：SOLO SSE → OpenAI SSE chunk，每 chunk flush，保证至少一个 [DONE]。
// 调用方必须先设置过 status 200；本函数自设 SSE headers。
func Stream(w http.ResponseWriter, r io.Reader) error {
	_, err := streamOpts(w, r, nil, nil, "")
	return err
}

// StreamWithError 同 Stream，额外在遇到上游 event:error 时回调 onErr（非 nil），
// 供调用方冷却账号/记录日志；错误信息同时注入 SSE 事件流。
// 返回末帧 token_usage（上游未给时为 nil），供调用方记用量账。
func StreamWithError(w http.ResponseWriter, r io.Reader, onErr func(*SOLOStreamError), stat *StreamStat) (map[string]any, error) {
	return streamOpts(w, r, onErr, stat, "")
}

// StreamWithErrorModel 同 StreamWithError，但每帧的 model 字段回填成 model。
//
// 上游 SOLO 的 SSE 帧里 model 恒为空串（见 writeChunk），照抄下去客户端拿到的是
// "model":"" —— OpenAI 规范要求回显客户端请求的模型名，部分 SDK（litellm 等）
// 会校验这个字段。回填的是客户端要的名字，不是内部 config_name。
func StreamWithErrorModel(w http.ResponseWriter, r io.Reader, onErr func(*SOLOStreamError), stat *StreamStat, model string) (map[string]any, error) {
	return streamOpts(w, r, onErr, stat, model)
}

// StreamDecoderWithErrorModel 同 StreamWithErrorModel，但事件源为统一 EventDecoder（T2 路径用）。
func StreamDecoderWithErrorModel(w http.ResponseWriter, dec EventDecoder, onErr func(*SOLOStreamError), stat *StreamStat, model string) (map[string]any, error) {
	return streamOptsDec(w, dec, onErr, stat, model)
}

// streamOpts Stream 的可选参数版本（T1：包一层 SOLO 解码器）。
func streamOpts(w http.ResponseWriter, r io.Reader, onErr func(*SOLOStreamError), stat *StreamStat, model string) (map[string]any, error) {
	return streamOptsDec(w, NewSOLODecoder(r), onErr, stat, model)
}

// streamOptsDec 统一流消费引擎：从 EventDecoder 读 *SOLOEvent 并写成 OpenAI SSE。
func streamOptsDec(w http.ResponseWriter, dec EventDecoder, onErr func(*SOLOStreamError), stat *StreamStat, model string) (map[string]any, error) {
	// 写出与保活分属两个 goroutine，所以所有写入（含头）走这一把锁串行化；
	// net/http 的 ResponseWriter 不是并发安全的。
	var (
		wmu          sync.Mutex
		lastWrite    = time.Now()
		chunkWritten bool // 已写过第一个数据帧（chat.completion.chunk）——决定空流/首帧错误还能不能换号
		headersDone  bool
		stopped      bool // 收尾已开始：保活线程不许再写（否则注释帧会插到调用方的错误体前面）
	)
	fl, _ := w.(http.Flusher)
	// 头不能在这里就地设：空流要走重试，此时一个字节都不该写给客户端，
	// 否则 Content-Type 已经是 event-stream，调用方再写 JSON 错误就自相矛盾了。
	ensureHeaders := func() {
		if headersDone {
			return
		}
		headersDone = true
		h := w.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
		h.Set("Connection", "keep-alive")
		h.Set("X-Accel-Buffering", "no")
	}
	// writeLocked 写一帧，调用方必须已持 wmu。
	writeLocked := func(s string) error {
		ensureHeaders()
		if _, err := io.WriteString(w, s); err != nil {
			return err
		}
		if fl != nil {
			fl.Flush()
		}
		lastWrite = time.Now()
		return nil
	}
	writeRaw := func(s string) error {
		wmu.Lock()
		defer wmu.Unlock()
		return writeLocked(s)
	}

	id := fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	var pendingUsage map[string]any
	var lastUsage map[string]any // 已收到的最后一份 token_usage（pendingUsage 会被 writeChunk 消费掉）
	sawDone := false
	sawModel := false          // 见过 output 事件（正文/思考/工具任一）
	sawToolCalls := false      // output 里见过工具调用：done 帧据此修正被上游伪装的 finish_reason
	errSent := false           // 已写过 error 帧：之后再来的 output/done 一律不再写
	tcSent := map[int]tcSeen{} // 已下发的 id/name：上游会把首帧原样重发（见 dedupeToolCallDelta）
	writeChunk := func(delta map[string]any, finish string) error {
		chunk := map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": time.Now().Unix(),
			"model":   model,
			"choices": []any{
				map[string]any{
					"index": 0,
					"delta": delta,
				},
			},
		}
		choice := chunk["choices"].([]any)[0].(map[string]any)
		if finish != "" {
			choice["finish_reason"] = finish
		}
		if pendingUsage != nil {
			chunk["usage"] = pendingUsage
			pendingUsage = nil
		}
		raw, _ := json.Marshal(chunk)
		// 首个数据帧 = 这条流对客户端「真的开始了」：此后不能再换号（换了就是两条
		// 互相矛盾的回复）。只写过注释帧时换号仍对客户端无感——首帧心跳之后的空流/
		// 首帧错误因此仍可轮转，判定看 chunkWritten 而不是 committed。
		wmu.Lock()
		defer wmu.Unlock()
		chunkWritten = true
		return writeLocked("data: " + string(raw) + "\n\n")
	}
	writeDONE := func() error {
		return writeRaw("data: [DONE]\n\n")
	}
	// writeUsageFrame 发一个 OpenAI stream_options.include_usage 形态的收尾帧：
	// choices 为空数组、只带 usage。magpie trae 插件就是「finish 帧 → 等账单补
	// credit → 独立 usage 帧 → [DONE]」的顺序；usage 必须在账单结算之后才完整。
	writeUsageFrame := func(u map[string]any) error {
		if u == nil {
			return nil
		}
		chunk := map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": time.Now().Unix(),
			"model":   model,
			"choices": []any{},
			"usage":   u,
		}
		raw, _ := json.Marshal(chunk)
		return writeRaw("data: " + string(raw) + "\n\n")
	}

	// 保活：静默满一个间隔就往下游发一个注释帧——**首字节之前也发**，且首字节之前用
	// 更短的节拍（headKeepaliveInterval）：那一段正是客户端最容易放弃的地方（3~4s 就
	// 自己关连接，见 headKeepaliveInterval 的注释）。首个数据帧之后回到 keepaliveInterval。
	//
	// 与换号的关系变了：注释帧只提交响应头，不再堵住「空流/首帧错误换号」——那两处判定
	// 看的是 chunkWritten（见 writeChunk），不是「有没有写过字节」。
	//
	// 间隔在主线程读一次就定死：goroutine 里再读包级变量会与测试/热改并发（-race 可复现）。
	kaInterval := keepaliveInterval
	headInterval := kaInterval
	if headKeepaliveInterval > 0 && (headInterval == 0 || headKeepaliveInterval < headInterval) {
		headInterval = headKeepaliveInterval
	}
	var kaStop chan struct{}
	if kaInterval > 0 {
		kaStop = make(chan struct{})
		// 退出前先置 stopped 再关线程：否则最后一次 tick 可能在 streamOpts 返回之后
		// 才落到 ResponseWriter 上（调用方接手写错误体时就成了脏帧）。
		// 取锁保证了「要么这次写完整结束、要么根本没开始」。
		defer func() {
			wmu.Lock()
			stopped = true
			wmu.Unlock()
			close(kaStop)
		}()
		go func() {
			// ticker 走较短的那档，每 tick 按「现在在哪一档」判门槛：分档只改门槛，
			// 不改 ticker 周期，省掉一个「换档时重设 ticker」的状态机。
			t := time.NewTicker(headInterval)
			defer t.Stop()
			for {
				select {
				case <-kaStop:
					return
				case <-t.C:
					// 整段持锁：与「空流判定 + 收尾」互斥，否则注释帧可能插在
					// 调用方即将写出的 JSON 错误体前面（响应已提交，错误体就成了脏数据）。
					wmu.Lock()
					if stopped {
						wmu.Unlock()
						return
					}
					iv := kaInterval
					if !chunkWritten {
						iv = headInterval
					}
					if time.Since(lastWrite) >= iv {
						// 写失败（客户端已断）不必上报：主循环下一次写/读会拿到同一个错误。
						_ = writeLocked(keepaliveLine)
					}
					wmu.Unlock()
				}
			}
		}()
	}

	// closeTruncated 上游没给出正常收尾时补一帧截断终态（finish_reason=length）+ [DONE]。
	// 判据：已经写过内容、没有写过 error 帧。一个字节都没写过时**不动**——那种情况
	// 留给调用方换号（交回错误比补一帧空终态更有用）。
	closeTruncated := func() {
		wmu.Lock()
		need := chunkWritten && !errSent && !sawDone
		wmu.Unlock()
		if !need {
			return
		}
		if err := writeChunk(map[string]any{}, "length"); err != nil {
			return
		}
		_ = writeDONE()
	}

	for {
		ev, err := dec.Next()
		if err != nil && err != io.EOF {
			// 传输层断（上游连接被重置、空闲看门狗掐断、读超时）：直接把错误上抛等于让
			// 客户端的 SSE 停在半截——既没有 finish_reason 也没有 [DONE]，客户端各自的
			// 表现就是「流莫名断在那」。
			//
			// 这里先说出口再上抛：写成 truncation 终态（与 continue.go 的 emitTruncated
			// 同口径），让 responses 报 incomplete、messages 报 max_tokens、chat 客户端
			// 拿到 finish_reason=length。错误仍照常返回，调用方按失败记账/不解绑会话——
			// 「这段没正常收尾」和「这次请求失败」是两件事，都别说谎。
			closeTruncated()
			return lastUsage, err
		}
		if ev != nil {
			switch ev.Event {
			case "metadata":
				// 上游为本次会话分配的 session_id：账单回查要按它查（见 billing 包）。
				if stat != nil && ev.SessionID != "" {
					stat.SessionID = ev.SessionID
					stat.addSessionID(ev.SessionID)
				}
			case "output":
				if errSent {
					break // 已写过 error 帧，后面的正文不再追加
				}
				delta := map[string]any{}
				if ev.Response != "" {
					delta["content"] = ev.Response
				}
				if ev.Reasoning != "" {
					delta["reasoning_content"] = ev.Reasoning
				}
				if len(ev.ToolCalls) > 0 && string(ev.ToolCalls) != "null" {
					var tc []map[string]any
					if err := json.Unmarshal(ev.ToolCalls, &tc); err == nil {
						// SOLO 上游 tool_call 条目用 `function_call` 字段 → 转成 OpenAI 的 `function`
						kept := tc[:0]
						for _, call := range tc {
							if fc, ok := call["function_call"].(map[string]any); ok {
								call["function"] = fc
								delete(call, "function_call")
							}
							// 清理 SOLO 专属字段,只保留标准 OpenAI function 结构(name/arguments)
							if fn, ok := call["function"].(map[string]any); ok {
								delete(fn, "namespace")
								delete(fn, "partial_arguments")
							}
							dedupeToolCallDelta(call, tcSent)
							// 清空字段后只剩 index 的占位条目不含任何信息，而严格客户端
							// （ZCode 用 zod）见 delta.tool_calls[i].function 缺失就判整帧
							// 非法、整轮失败 —— OpenAI 官方 API 从不发这种条目，丢掉。
							if _, ok := call["function"]; ok || call["id"] != nil || call["type"] != nil {
								kept = append(kept, call)
							}
						}
						tc = kept
						if len(tc) > 0 {
							delta["tool_calls"] = tc
							sawToolCalls = true
							if stat != nil {
								stat.ToolCalls = 1
							}
						}
					}
				}
				if len(delta) > 0 {
					sawModel = true
					if err := writeChunk(delta, ""); err != nil {
						return lastUsage, err
					}
				}
			case "token_usage":
				pendingUsage, lastUsage = ev.Usage, ev.Usage
			case "done":
				// 已写过 error 帧（error 分支自己也写了 [DONE]）：上游随后再补一个 done
				// 会变成第二套收尾帧（agent2api 记录过这个形状）。只留第一套。
				if errSent {
					break
				}
				// SOLO 的 done 帧恒报 finish_reason:"stop"，即使模型发起了工具调用
				// （continue.go 顶部也记着这条上游行为）。原样透传会让下游以为回合已
				// 正常结束、不执行工具，表现为“话说一半没了”。见过 tool_calls 时把
				// stop/空改写为 tool_calls；length 等真实截断信号保持透传。
				fr := ev.FinishReason
				if sawToolCalls && (fr == "" || fr == "stop") {
					fr = "tool_calls"
				}
				// 帧序：只有挂了 SettleUsage（credits_enabled 开启）才用 magpie 插件
				// 帧序「finish 帧不带 usage → 同步结算 → 独立 usage-only 帧 → [DONE]」；
				// 未启用时保持既有行为（usage 挂 finish 帧），零行为变化。
				// 结算在 finish 帧之后、usage 帧之前，回调不持 wmu、有界阻塞；
				// 只认终态 done（续写器已吞段间 done，这里是整轮唯一收尾）。
				if stat != nil && stat.SettleUsage != nil {
					u := pendingUsage
					pendingUsage = nil
					if err := writeChunk(map[string]any{}, fr); err != nil {
						return lastUsage, err
					}
					if u != nil {
						stat.SettleUsage(u)
						if err := writeUsageFrame(u); err != nil {
							return lastUsage, err
						}
					}
				} else if err := writeChunk(map[string]any{}, fr); err != nil {
					// 既有行为：usage 在 pendingUsage 里，由 writeChunk 隐式带入 finish 帧。
					return lastUsage, err
				}
				if err := writeDONE(); err != nil {
					return lastUsage, err
				}
				sawDone = true
			case "error":
				// 上游业务错误：回调 + 写一条 error 事件 + [DONE]。
				se := &SOLOStreamError{Code: ev.ErrorCode, Msg: ev.ErrorMessage}
				if onErr != nil {
					onErr(se)
				}
				// 首包门（照 agent2api forward.rs 的 prefetch_head）：账号级错误落在
				// 第一帧、且一个字节都还没写给客户端时，把错误交回调用方换号重试。
				// 上游的额度/凭证失败是 HTTP 200 + 流内 error，直接下发等于让客户端
				// 拿到「成功但报错」，这一轮连号都不换。请求级错误（4001/4026，
				// Kind()==ErrNone）不换：换几个号都是同一个答复，只会白打上游。
				wmu.Lock()
				// 判定用 chunkWritten 而不是 committed：首帧心跳写过注释帧之后，
				// 客户端看到的仍然只是「连接活着」，还没拿到任何内容 —— 这时换号
				// 对它无感（第二段的帧接在同一条 200 上）。写过数据帧才算真开始了。
				early := !chunkWritten
				wmu.Unlock()
				if early && se.Kind() != ErrNone {
					return lastUsage, se
				}
				// 错误帧要给 OpenAI 的**对象**信封：Agent 侧的 SDK（openai-python 等）
				// 只在 data 里看到 error 键才会抛 APIError；从前这里发的是裸字符串，
				// 客户端解析不出任何一个 chunk，于是「上游明确报错」变成了「模型返回空」。
				msg := fmt.Sprintf("solo error code=%d msg=%s", ev.ErrorCode, ev.ErrorMessage)
				body, _ := json.Marshal(map[string]any{"error": map[string]any{
					"message": msg, "code": ev.ErrorCode, "type": "upstream_error",
				}})
				if err := writeRaw("event: error\n" + "data: " + string(body) + "\n\n"); err != nil {
					return lastUsage, err
				}
				if err := writeDONE(); err != nil {
					return lastUsage, err
				}
				sawDone = true
				errSent = true // 收尾帧已发出，后面的 output/done 都不再写
			}
		}
		if err == io.EOF {
			break
		}
	}
	if !sawDone {
		// 空流：上游 200 但一个模型事件都没有 → 交给调用方换号重试（见 ErrEmptyStream）。
		// 判定看 chunkWritten 而非 committed：首帧心跳可能已写过注释帧，那不算「这条流
		// 已有内容」，换号后第二段接在同一条 200 上，客户端无感。写过数据帧就只能按
		// 现状收尾（补 [DONE]，客户端看到一次空回复）。
		// 判定与「保活线程可否再写」必须在同一把锁里定案，否则注释帧会插到错误体前面。
		wmu.Lock()
		empty := !sawModel && !chunkWritten && lastUsage == nil
		stopped = true
		wmu.Unlock()
		if empty {
			return nil, ErrEmptyStream
		}
		// 幂等兜底：上游中断（无 done）仍写 [DONE]。
		if err := writeDONE(); err != nil {
			return lastUsage, err
		}
	}
	return lastUsage, nil
}

func jsonEscape(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

// tcSeen 某个 index 已下发的 id / name（OpenAI 语义里这两个字段只在首帧出现）。
type tcSeen struct{ id, name string }

// dedupeToolCallDelta 清掉重复/空的 id、type、name，只留客户端该拼接的部分。
//
// 国际版 gpt-5.2 / gpt-5.4 在正常增量之外，末尾会**把首帧原样重发一遍**（id 与 name 再来
// 一次，arguments 为空）。OpenAI 语义里 name 只在首帧出现、客户端按字符串拼接累计，收到
// "get_weatherget_weather" 就再也对不上工具表 —— Agent 侧表现为「模型调了个不存在的工具」，
// 而流式（Agent 唯一走法）全中，非流式聚合是覆盖写所以看不出来。
//
// 三种形态都要照顾：原样重发（丢弃）、累积式重发（只补差值）、拆片下发（照旧拼接）。
func dedupeToolCallDelta(call map[string]any, sent map[int]tcSeen) {
	idx := 0
	if v, ok := call["index"].(float64); ok {
		idx = int(v)
	}
	s := sent[idx]
	if id, _ := call["id"].(string); id == "" || id == s.id {
		delete(call, "id")
	} else {
		s.id = id
	}
	if typ, _ := call["type"].(string); typ == "" {
		delete(call, "type")
	}
	if fn, ok := call["function"].(map[string]any); ok {
		name, _ := fn["name"].(string)
		switch {
		case name == "" || name == s.name:
			delete(fn, "name")
		case strings.HasPrefix(name, s.name):
			fn["name"] = strings.TrimPrefix(name, s.name) // 累积式重发：客户端那边已有的前缀不能再发一遍
			s.name = name
		default:
			s.name += name
		}
		if args, _ := fn["arguments"].(string); args == "" {
			delete(fn, "arguments")
		}
		if len(fn) == 0 {
			delete(call, "function")
		}
	}
	sent[idx] = s
}
