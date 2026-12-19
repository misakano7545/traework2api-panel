// Package billing 从 Trae 的**计费结算接口**补回「缓存命中」数字。
//
// 为什么需要这一层（2026-12-04 实测）：
//
//	Trae 的 SSE token_usage 里 cache_read_input_tokens 恒为 0，但同一 turn 的
//	计费账单（/api/v1/commercial/get_session_usage）会给出真实的 cache_read_token。
//	实测：333 prompt / 256 cache_read（77%）；多轮会话稳定在 97~99%。
//	我们把 SSE 的 0 当成「没启用缓存」写进面板，等于系统性低估了自己的效果。
//
// 与其它实现的关系：
//
//	magpie 的 opencode-trae-auth 用 withBilling() 在流结束后回查；
//	autumnsentiment/Trae2api-cn 的 src/session_usage.py 同样思路，
//	并额外校验「账单 input_token 必须与本次 prompt_tokens 精确相等」——
//	这条校验是必须的：账单按 session_id 聚合，同一会话的并发/重试会串账。
//
// 本实现的取舍：
//   - **异步**：回查在流结束后另起 goroutine，绝不阻塞客户端；
//   - **不伪造**：账单与本地预期累计对不上就整条丢弃，宁可少报也不能把别的
//     turn 的缓存算到这轮头上；
//   - **失败静默**：网络/鉴权/上游异常一律保留 SSE 原值，不影响主链路；只留
//     低基数、限频的诊断计数（不记 token / session / 报文）。
package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"traework2api/internal/egresslimit"
)

// Path 计费结算接口（与 magpie 的 BILLING_PATH 一致）。
//
// 注意 host 不能用 auth.ApiHost：那边是 api.trae.cn（换票/用户信息用），
// 这条路径只挂在 agent 网关 api5-normal.mchost.guru 上，打 api.trae.cn 是 404。
const Path = "/api/v1/commercial/get_session_usage"

// maxBody 账单响应上限。单条记录只有几百字节，给 256KB 足够。
const maxBody = 256 << 10

// DefaultTimeout 单次回查（含内部重试等待）的总时长上限。
//
// 5 秒的依据：Trae2api-cn 的 TRAE_CACHE_USAGE_LOOKUP_TIMEOUT_SECONDS 默认 15、
// 上限 60，但实测本链路账单**立即可查**（0 延迟），5 秒已足够覆盖落账抖动；
// 再长只会让积压的回查变多。这个值同时用于 http.Client.Timeout 与调用方
// context（见 Timeout），两处必须一致——否则 handler 的 context 会先截断
// http.Client，或者反过来让配置的大超时形同虚设。
const DefaultTimeout = 5 * time.Second

// Usage 一次 turn 的账单口径。
type Usage struct {
	InputTokens   int64   // 该 turn 的 prompt 总量
	OutputTokens  int64   // 输出 token
	CacheReadTok  int64   // 命中缓存的 token
	CacheWriteTok int64   // 写入缓存的 token
	Credits       float64 // 结算积分
}

// FailKind 回查失败分类（诊断用，低基数）。
type FailKind string

const (
	// FailNetwork 建请求/传输层失败（含超时、连接被拒）。
	FailNetwork FailKind = "network"
	// FailStatus 上游返回非 2xx（detail 里带状态码）。
	FailStatus FailKind = "status"
	// FailParse 响应体读不出或 JSON 解析失败（含超大响应）。
	FailParse FailKind = "parse"
	// FailEmpty 拿到了合法响应但账单还没落账（input_token<=0）。
	FailEmpty FailKind = "empty"
	// FailReconcile 账单与本地累计对不上（差额/多轮/缺口重对齐）。
	FailReconcile FailKind = "reconcile"
	// FailSkipped 回查并发已满，本次旁路被跳过（由调用方计）。
	FailSkipped FailKind = "skipped"
)

// diagLogInterval 同一类失败日志的最小间隔。限频是为了不在上游长时间
// 故障时把日志刷爆，同时保证「功能一直不工作」仍然看得见。
const diagLogInterval = time.Minute

// diag 按类累计失败次数，并对日志限频。
type diag struct {
	mu      sync.Mutex
	counts  map[FailKind]int64
	lastLog map[FailKind]time.Time
}

// tracker 一个会话的累计对账状态。
//
// 为什么要记「累计期望值」而不是「上一次账单」：
//
//	账单按 session 累计，且**落账有延迟**——上一轮刚结束就查，可能还是
//	上上轮的数值。用「与上一次账单做差」在延迟下会算错（同一轮被重复采纳，
//	或者两轮合并）。改成拿「我们这边的累计 prompt 和」与账单一比，
//	对不上就重试；账单一次落多轮也自然能对上。
//
// 区分「已确认累计」与「待确认轮次」（复审 P1#3）：confirmedIn/confirmedCR
// 是**账单已经落账**的累计值；pending 是已受理但还没在账单里看到的轮次。
// 回查失败时本轮留在 pending 里，绝不允许下一轮把这份累计命中「代偿」掉。
type tracker struct {
	confirmedIn int64   // 账单已确认的累计 prompt（input_token）
	confirmedCR int64   // 已归属给台账的累计 cache_read
	pending     []int64 // 待确认轮次（按登记顺序，每项是该轮 prompt）
	// gap 长期失败后置位：下一次成功回查只做重对齐，不报数。
	gap bool
}

// maxPendingRounds 一个会话最多挂多少待确认轮次。超了说明账单长时间不可用，
// 直接丢掉待确认列表并标记缺口，避免内存无界；下一次成功只重对齐。
const maxPendingRounds = 32

// maxTracked 最多记住多少个会话的累计状态。超了不再登记新会话（也不淘汰：
// 淘汰正在被持有的状态会丢血缘）。
// **达到上限后，未登记的会话会一直探测、记 untracked、返回失败——直到 Client
// 重建才恢复回填**（这是有意的安全降级：宁可长期不回填，也不乱记账）。
// 串行化不受这个上限影响——锁在 Client 的固定分片里，见 shardCount。
const maxTracked = 4096

// shardCount 会话串行锁的分片数（固定 64）。
//
// 为什么不用「每个 tracker 自带一把锁」：sessions 表满后新建的 key 拿不到
// 稳定的 tracker，如果临时 new 一个，同一个 key 每次都会得到不同的锁，
// 「登记 → 查询 → 提交」就不再串行（复审 P1）。分片锁是 Client 级的固定
// 资源，同一个 key 永远落在同一把锁上，与表容量无关。
const shardCount = 64

// shardIndex 把会话 key 映射到固定分片（FNV-1a，免分配）。
func shardIndex(key string) int {
	var h uint32 = 2166136261
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return int(h % shardCount)
}

// Client 回查计费。零值不可用，用 New 构造。
type Client struct {
	http    *http.Client
	timeout time.Duration
	// disabled 由配置开关控制；true 时所有调用立即返回 ok=false。
	disabled atomic.Bool

	// mu 只保护 sessions 这张表本身（短临界区）。
	mu       sync.Mutex
	sessions map[string]*tracker
	// shards 把「登记 → 查询 → 提交」整段按 key 串行化（复审 P1#2）。
	// 锁是 Client 级的固定分片，同一个 key 永远同一把锁——**与 sessions
	// 是否登记成功无关**（复审 P1：表满后继续共享串行保证）。
	shards [shardCount]sync.Mutex

	// turn 精确积分差分状态（turn_credits.go）：独立于 sessions/shards，
	// 用 ctx 可取消的 per-key 门闩 + 短临界区基线表，HTTP 期间不持锁。
	turn *turnState

	diag diag
}

// New 构造回查客户端。timeout <= 0 时用 DefaultTimeout。
func New(timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Client{
		http:     &http.Client{Timeout: timeout},
		timeout:  timeout,
		sessions: make(map[string]*tracker, 64),
		turn:     newTurnState(),
		diag: diag{
			counts:  make(map[FailKind]int64, 8),
			lastLog: make(map[FailKind]time.Time, 8),
		},
	}
}

// SetEgressLimiter 把回查请求也纳入聚合出站速率闸。
//
// 为什么必须注入：账单回查（/api/v1/commercial/get_session_usage）打在**同一个**
// agent 网关上，一次成功聊天在"报 0"时可触发一次回查。不纳进来的话，
// 配置的 egress_rpm 就不等于真实出站量（复审 P1）。
//
// 口径说明：这里与聊天共用同一个桶（DirectKey），而回查当前是经环境变量代理
// 出网的——严格说出口 IP 与直连的主流量不同。宁可**多算**（把两条出口的请求
// 合并计数）也不漏算：多算只会让实际速率偏低，属于安全侧偏差。
func (c *Client) SetEgressLimiter(l *egresslimit.Limiter) {
	if c == nil || l == nil {
		return
	}
	if c.http == nil {
		c.http = &http.Client{Timeout: c.Timeout()}
	}
	base := c.http.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	c.http.Transport = &egresslimit.Transport{Base: base, Limiter: l}
}

// Timeout 回查总超时。调用方的 context 必须用同一个值，否则两处会互相截断。
func (c *Client) Timeout() time.Duration {
	if c == nil || c.timeout <= 0 {
		return DefaultTimeout
	}
	return c.timeout
}

// SetDisabled 关闭回查（配置热改用）。
func (c *Client) SetDisabled(v bool) {
	if c != nil {
		c.disabled.Store(v)
	}
}

// Disabled 报告是否已关闭。
func (c *Client) Disabled() bool { return c == nil || c.disabled.Load() }

// Failures 返回各失败类型的累计次数（诊断面板/测试用，只读快照）。
func (c *Client) Failures() map[FailKind]int64 {
	out := map[FailKind]int64{}
	if c == nil {
		return out
	}
	c.diag.mu.Lock()
	defer c.diag.mu.Unlock()
	for k, v := range c.diag.counts {
		out[k] = v
	}
	return out
}

// Failed 报告某一类失败累计了多少次（测试断言用）。
func (c *Client) Failed(kind FailKind) int64 {
	if c == nil {
		return 0
	}
	c.diag.mu.Lock()
	defer c.diag.mu.Unlock()
	return c.diag.counts[kind]
}

// noteFail 记一次失败：计数 + 每类每分钟最多一条日志。
//
// detail 必须是**低基数**的短语（状态码、阶段名），由调用方保证不含
// access token、session id、请求/响应报文。
func (c *Client) noteFail(kind FailKind, detail string) {
	if c == nil {
		return
	}
	now := time.Now()
	c.diag.mu.Lock()
	c.diag.counts[kind]++
	n := c.diag.counts[kind]
	last := c.diag.lastLog[kind]
	quiet := !last.IsZero() && now.Sub(last) < diagLogInterval
	if !quiet {
		c.diag.lastLog[kind] = now
	}
	c.diag.mu.Unlock()
	if quiet {
		return
	}
	if detail == "" {
		log.Printf("[billing] 回查失败 kind=%s 累计=%d（同类日志每 %v 最多一条）", kind, n, diagLogInterval)
		return
	}
	log.Printf("[billing] 回查失败 kind=%s detail=%s 累计=%d（同类日志每 %v 最多一条）", kind, detail, n, diagLogInterval)
}

// NoteSkip 记一次「并发已满，本次回查被跳过」。由调用方（handler）在拿不到
// 回查名额时调用，和内部失败共用同一套限频日志，避免两处各写一份。
func (c *Client) NoteSkip() { c.noteFail(FailSkipped, "") }

// wire 账单接口的响应外壳。只解我们需要的两层，其余字段忽略——
// 上游加字段不该让我们解析失败。
type wire struct {
	Session struct {
		ExtraInfo struct {
			CacheReadToken  int64 `json:"cache_read_token"`
			CacheWriteToken int64 `json:"cache_write_token"`
			InputToken      int64 `json:"input_token"`
			OutputToken     int64 `json:"output_token"`
		} `json:"extra_info"`
		CreditsFloat float64 `json:"credits_float"`
		SessionID    string  `json:"session_id"`
	} `json:"user_usage_group_by_session"`
}

// Fetch 查一次账单。ok=false 表示拿不到可用数据（网络错/格式变/空记录），
// 调用方应保留 SSE 原值。**不向上抛错误**：这是旁路增强，错误没有处理价值，
// 但会按类计数并限频记一条诊断日志（复审 P1#7）。
func (c *Client) Fetch(ctx context.Context, base, accessToken, sessionID string) (Usage, bool) {
	if c == nil || c.disabled.Load() || accessToken == "" || sessionID == "" {
		return Usage{}, false
	}
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return Usage{}, false
	}
	payload, err := json.Marshal(map[string]string{"session_id": sessionID})
	if err != nil {
		c.noteFail(FailParse, "marshal")
		return Usage{}, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+Path, bytes.NewReader(payload))
	if err != nil {
		c.noteFail(FailNetwork, "request")
		return Usage{}, false
	}
	req.Header.Set("Content-Type", "application/json")
	// 上游只认这个前缀（Bearer 会 401）。实测于 2026-12-04。
	req.Header.Set("Authorization", "Cloud-IDE-JWT "+accessToken)

	resp, err := c.http.Do(req)
	if err != nil {
		c.noteFail(FailNetwork, truncate(err.Error(), 120))
		return Usage{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// 401/404 都按「不可用」处理：前者是 token 过期，后者是路径变了，
		// 两种情况都只能跳过（面板退回 SSE 的 0）。日志只留状态码，足够定位。
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		c.noteFail(FailStatus, strconv.Itoa(resp.StatusCode))
		return Usage{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		c.noteFail(FailParse, "body")
		return Usage{}, false
	}
	var w wire
	if err := json.Unmarshal(raw, &w); err != nil {
		c.noteFail(FailParse, "json")
		return Usage{}, false
	}
	ei := w.Session.ExtraInfo
	// 空记录（上游还没落账）表现为 input_token=0：不是错误，只是没数据。
	if ei.InputToken <= 0 {
		c.noteFail(FailEmpty, "")
		return Usage{}, false
	}
	return Usage{
		InputTokens:   ei.InputToken,
		OutputTokens:  ei.OutputToken,
		CacheReadTok:  ei.CacheReadToken,
		CacheWriteTok: ei.CacheWriteToken,
		Credits:       w.Session.CreditsFloat,
	}, true
}

// Verify 判断账单是否属于这一次 turn。
//
// 为什么必须有这一步：账单按 (账号, session_id) 聚合，同一会话的并发请求、
// 重试、以及上一次没结算完的 turn 都可能被查到。不校验就往报告里塞数字，
// 会把别的 turn 的缓存算到这轮头上——比不报更糟。
//
// 判据：账单的 input_token 必须**等于**本次 SSE 报的 prompt_tokens。
// 用严格相等而不是近似：这是同一个计数器，不一致只可能是串了 turn。
//
// 注意：FetchDelta 走的是累计对账（多轮会话必须用增量），因此**不调用**
// 这个函数；它留给「一次会话只有一轮」的调用方做单轮严格校验。
func Verify(bill Usage, ssePromptTokens int64) bool {
	return ssePromptTokens > 0 && bill.InputTokens == ssePromptTokens
}

// sessionState 取/建某个会话的对账状态。调用方必须持有该 key 的分片锁。
//
// 表满时不登记、返回 nil：状态丢失后**持续不回填**（不是只少报一轮）——
// 每个未登记 key 每次都探测、记 untracked、对账失败返回 false。
// 这是有意的安全降级；**串行保证不受影响**——锁在分片里，同一 key 的调用方
// 仍然互斥。
func (c *Client) sessionState(key string) *tracker {
	c.mu.Lock()
	defer c.mu.Unlock()
	if tr := c.sessions[key]; tr != nil {
		return tr
	}
	if len(c.sessions) >= maxTracked {
		return nil
	}
	tr := &tracker{}
	c.sessions[key] = tr
	return tr
}

// FetchDelta 取「本轮」的账单增量。
//
// 对账模型（复审 P1#2/#3 修定）：
//
//	confirmedIn/CR  账单**已经确认落账**的累计值
//	pending         已受理但还没在账单里确认的轮次
//	want = confirmedIn + sum(pending)
//
// 同一 (账号, gateway, session) 的「登记 → 查询 → 提交」整段持锁串行，
// 因此不存在「较旧快照覆盖已确认新基线」的窗口。
//
// 账单没跟上就重试（0 / 300ms / 900ms）——实测落账延迟在百毫秒级。
// 仍未跟上：本轮留在 pending 里等下一轮一起对，绝不把这份累计命中
// 让下一轮代偿；一张账单一次追上多轮时无法归属到具体轮次，整段重对齐不报数。
func (c *Client) FetchDelta(ctx context.Context, base, accessToken, uid, sessionID string, ssePromptTokens int64) (Usage, bool) {
	if c == nil || c.disabled.Load() || ssePromptTokens <= 0 || sessionID == "" {
		return Usage{}, false
	}
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return Usage{}, false
	}
	// 账号维度必须进 key：同一 session_id 在不同账号下是两份账单。
	key := base + "|" + uid + "|" + sessionID

	// 串行化用**固定分片锁**，不用 tracker 自带的锁（复审 P1）：
	// sessions 表满时新 key 拿不到稳定的 tracker，锁必须与表容量解耦，
	// 否则同一 key 的并发回查会各拿一把锁、乱序提交。
	idx := shardIndex(key)
	c.shards[idx].Lock()
	defer c.shards[idx].Unlock()

	tr := c.sessionState(key)
	if tr == nil {
		// 表满：没有跨轮状态可对账，本次不报数（宁可少报）；只做一次探测保证
		// 行为可观测，并记 reconcile 诊断。串行保证不依赖这里——本次调用仍持
		// 该 key 的分片锁。
		_, _ = c.fetchUntil(ctx, base, accessToken, sessionID, 0)
		c.noteFail(FailReconcile, "untracked")
		return Usage{}, false
	}

	// 上次长期失败留下的缺口：本次成功只做重对齐，不报数。
	if tr.gap {
		bill, ok := c.fetchUntil(ctx, base, accessToken, sessionID, 0)
		if !ok {
			return Usage{}, false
		}
		tr.confirmedIn, tr.confirmedCR = bill.InputTokens, bill.CacheReadTok
		tr.pending = nil
		tr.gap = false
		c.noteFail(FailReconcile, "gap-realign")
		return Usage{}, false
	}

	tr.pending = append(tr.pending, ssePromptTokens)
	want := tr.confirmedIn
	for _, p := range tr.pending {
		want += p
	}

	bill, got := c.fetchUntil(ctx, base, accessToken, sessionID, want)
	if !got {
		// 本轮（以及之前失败的各轮）留在 pending 里：账单没落账不等于没发生。
		if len(tr.pending) > maxPendingRounds {
			tr.pending = nil
			tr.gap = true
			c.noteFail(FailReconcile, "pending-overflow")
		}
		return Usage{}, false
	}

	switch {
	case bill.InputTokens > want:
		// 账单里有我们没登记的轮次（并发请求、重试、会话被重置）：整体重对齐，
		// 本轮不报数——宁可少一轮，也不能把别人的算进来。
		c.noteFail(FailReconcile, "bill-ahead")
		tr.confirmedIn, tr.confirmedCR = bill.InputTokens, bill.CacheReadTok
		tr.pending = nil
		return Usage{}, false
	case bill.InputTokens < want:
		// 重试窗口内账单还没追上：保留 pending，等下一轮再对。
		c.noteFail(FailReconcile, "bill-lagging")
		return Usage{}, false
	}

	// 账单正好追到 want。
	if len(tr.pending) > 1 {
		// 一张账单追上多轮：累计 cache_read 无法归属到某一轮，整段不报数并重对齐。
		c.noteFail(FailReconcile, "multi-round")
		tr.confirmedIn, tr.confirmedCR = bill.InputTokens, bill.CacheReadTok
		tr.pending = nil
		return Usage{}, false
	}
	dCR := bill.CacheReadTok - tr.confirmedCR
	if dCR < 0 || dCR > ssePromptTokens {
		// cache_read 回落 / 增量超过本轮 prompt：账单被重置或串了会话，丢弃重对齐。
		c.noteFail(FailReconcile, "cache-delta")
		tr.confirmedIn, tr.confirmedCR = bill.InputTokens, bill.CacheReadTok
		tr.pending = nil
		return Usage{}, false
	}
	tr.confirmedIn, tr.confirmedCR = bill.InputTokens, bill.CacheReadTok
	tr.pending = nil
	return Usage{
		InputTokens:   ssePromptTokens,
		OutputTokens:  bill.OutputTokens, // 仅供参考，不回写台账
		CacheReadTok:  dCR,
		CacheWriteTok: 0,
		Credits:       0,
	}, true
}

// AlignDelta 用一次已拿到的账单累计快照对齐 FetchDelta 的对账基线，避免同一轮
// 「同步结算积分 + 异步缓存回填」打两次账单接口（复审 P1-5）。
//
// 必须在拿到权威累计值（FetchTurnCredits 的 TotalIn/TotalCR）后调用：直接把
// confirmed 基线设为该累计值并清空 pending，后续 FetchDelta 从这里继续增量对账。
// 表满（sessionState=nil）时静默跳过，退回原有异步回填逻辑。
//
// codex 复审 M6：FetchDelta 持 shard 锁跨 HTTP（重试最长 ~1.2s），这里若用
// 阻塞 Lock 会把响应收尾拖住且不可取消。改用 TryLock：抢不到就跳过——最坏
// 后果只是该轮多打一次异步回填，不影响响应延迟与 credit 结果。
func (c *Client) AlignDelta(base, uid, sessionID string, inputTokens, cacheRead int64) {
	if c == nil || sessionID == "" {
		return
	}
	key := strings.TrimRight(strings.TrimSpace(base), "/") + "|" + uid + "|" + sessionID
	idx := shardIndex(key)
	if !c.shards[idx].TryLock() {
		return
	}
	defer c.shards[idx].Unlock()
	tr := c.sessionState(key)
	if tr == nil {
		return
	}
	tr.confirmedIn = inputTokens
	tr.confirmedCR = cacheRead
	tr.pending = nil
	tr.gap = false
}

// retryDelays 内部重试的等待序列（首查立即发）。
//
// 实测落账延迟在百毫秒级；三次查询共约 1.2s，配合 5s 总超时足够。
// 抽成字段只为测试：断言「重试确实发生了」不该真的睡 1.2 秒。
var retryDelays = []time.Duration{0, 300 * time.Millisecond, 900 * time.Millisecond}

// fetchUntil 反复查账单，直到 input 追上 want（want<=0 表示只取一份快照）。
// 返回最后一次拿到的账单；ok 表示「拿到且达到 want」。
func (c *Client) fetchUntil(ctx context.Context, base, accessToken, sessionID string, want int64) (Usage, bool) {
	var bill Usage
	var got bool
	for _, delay := range retryDelays {
		if delay > 0 {
			select {
			case <-ctx.Done():
				c.noteFail(FailNetwork, "ctx-timeout")
				return bill, false
			case <-time.After(delay):
			}
		}
		bill, got = c.Fetch(ctx, base, accessToken, sessionID)
		if got && (want <= 0 || bill.InputTokens >= want) {
			return bill, true
		}
	}
	return bill, false
}

// truncate 截短诊断串，避免把长错误整段写进日志。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// String 便于日志排查（不打印 token 明文）。
func (u Usage) String() string {
	return fmt.Sprintf("in=%d out=%d cr=%d cw=%d credits=%.4f",
		u.InputTokens, u.OutputTokens, u.CacheReadTok, u.CacheWriteTok, u.Credits)
}
