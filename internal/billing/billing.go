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
//   - **不伪造**：字段对不上（input_token != prompt_tokens）就整条丢弃，
//     宁可少报也不能把别的 turn 的缓存算到这轮头上；
//   - **失败静默**：网络/鉴权/上游异常一律保留 SSE 原值，不影响主链路。
package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Path 计费结算接口（与 magpie 的 BILLING_PATH 一致）。
//
// 注意 host 不能用 auth.ApiHost：那边是 api.trae.cn（换票/用户信息用），
// 这条路径只挂在 agent 网关 api5-normal.mchost.guru 上，打 api.trae.cn 是 404。
const Path = "/api/v1/commercial/get_session_usage"

// maxBody 账单响应上限。单条记录只有几百字节，给 256KB 足够。
const maxBody = 256 << 10

// Usage 一次 turn 的账单口径。
type Usage struct {
	InputTokens   int64   // 该 turn 的 prompt 总量
	OutputTokens  int64   // 输出 token
	CacheReadTok  int64   // 命中缓存的 token
	CacheWriteTok int64   // 写入缓存的 token
	Credits       float64 // 结算积分
}

// Client 回查计费。零值不可用，用 New 构造。
type Client struct {
	http *http.Client
	// disabled 由配置开关控制；true 时所有调用立即返回 ok=false。
	disabled bool

	// mu/last 记录每个会话上一次的账单，用于算增量（见 FetchDelta）。
	mu   sync.Mutex
	last map[string]Usage
}

// New 构造回查客户端。timeout <= 0 时用默认 3 秒。
//
// 3 秒的依据：Trae2api-cn 的 TRAE_CACHE_USAGE_LOOKUP_TIMEOUT_SECONDS 默认 15、
// 上限 60，但实测本链路账单**立即可查**（0 延迟），3 秒已足够覆盖抖动；
// 再长只会让积压的 goroutine 变多。
func New(timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	return &Client{http: &http.Client{Timeout: timeout}, last: make(map[string]Usage, 64)}
}

// SetDisabled 关闭回查（配置热改用）。
func (c *Client) SetDisabled(v bool) {
	if c != nil {
		c.disabled = v
	}
}

// Disabled 报告是否已关闭。
func (c *Client) Disabled() bool { return c == nil || c.disabled }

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
// 调用方应保留 SSE 原值。**不返回错误**：这是旁路增强，错误没有处理价值。
func (c *Client) Fetch(ctx context.Context, base, accessToken, sessionID string) (Usage, bool) {
	if c == nil || c.disabled || accessToken == "" || sessionID == "" {
		return Usage{}, false
	}
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return Usage{}, false
	}
	payload, err := json.Marshal(map[string]string{"session_id": sessionID})
	if err != nil {
		return Usage{}, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+Path, bytes.NewReader(payload))
	if err != nil {
		return Usage{}, false
	}
	req.Header.Set("Content-Type", "application/json")
	// 上游只认这个前缀（Bearer 会 401）。实测于 2026-12-04。
	req.Header.Set("Authorization", "Cloud-IDE-JWT "+accessToken)

	resp, err := c.http.Do(req)
	if err != nil {
		return Usage{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// 401/404 都按「不可用」处理：前者是 token 过期，后者是路径变了，
		// 两种情况下静默跳过都是对的（面板退回 SSE 的 0）。
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return Usage{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return Usage{}, false
	}
	var w wire
	if err := json.Unmarshal(raw, &w); err != nil {
		return Usage{}, false
	}
	ei := w.Session.ExtraInfo
	// 空记录（上游还没落账）表现为 input_token=0：不是错误，只是没数据。
	if ei.InputToken <= 0 {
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
func Verify(bill Usage, ssePromptTokens int64) bool {
	return ssePromptTokens > 0 && bill.InputTokens == ssePromptTokens
}

// maxTracked 记住多少个会话的上次账单。超了整表清空——
// 这是旁路统计，宁可偶尔漏一轮，也不能无限涨内存。
const maxTracked = 4096

// FetchDelta 取「本轮」的账单增量。
//
// 为什么不是 Fetch + Verify 就够了（2026-12-04 线上实测踩到）：
//
//	账单是**按 session 累计**的。同一个 session 打 3 次、每次 prompt 916，
//	账单返回 input_token=2748（3×916）。用 Verify 的严格相等，只有第 1 次
//	能通过，第 2、3 次全被丢掉——实测 3 次请求只补进 1 次。
//
// 所以正确做法是记住该 session 上一次的账单，用差值判定：
//
//	首轮：bill.input == prompt            → 直接用 bill 的 cache_read
//	后续：bill.input - prev.input == prompt → 用 cache_read 的差值
//	其余：丢弃（并发/重试/串了别的 turn）
//
// 差值还必须保证 cache_read 单调不减，否则说明账单被重置过（新会话复用
// 同一个 id），本轮丢弃。
func (c *Client) FetchDelta(ctx context.Context, base, accessToken, sessionID string, ssePromptTokens int64) (Usage, bool) {
	bill, ok := c.Fetch(ctx, base, accessToken, sessionID)
	if !ok {
		return Usage{}, false
	}
	if ssePromptTokens <= 0 {
		return Usage{}, false
	}
	key := strings.TrimRight(strings.TrimSpace(base), "/") + "|" + sessionID

	c.mu.Lock()
	prev, seen := c.last[key]
	if len(c.last) > maxTracked {
		c.last = make(map[string]Usage, 64)
		seen = false
	}
	c.last[key] = bill
	c.mu.Unlock()

	// 首轮（或这轮就是账单里唯一的 turn）：精确相等。
	if bill.InputTokens == ssePromptTokens {
		return bill, true
	}
	// 后续轮：账单累积了整条会话，用差值。
	if seen {
		dIn := bill.InputTokens - prev.InputTokens
		dCr := bill.CacheReadTok - prev.CacheReadTok
		if dIn == ssePromptTokens && dCr >= 0 && dCr <= ssePromptTokens {
			return Usage{
				InputTokens:   dIn,
				OutputTokens:  bill.OutputTokens - prev.OutputTokens,
				CacheReadTok:  dCr,
				CacheWriteTok: bill.CacheWriteTok - prev.CacheWriteTok,
				Credits:       bill.Credits - prev.Credits,
			}, true
		}
	}
	return Usage{}, false
}

// String 便于日志排查（不打印 token 明文）。
func (u Usage) String() string {
	return fmt.Sprintf("in=%d out=%d cr=%d cw=%d credits=%.4f",
		u.InputTokens, u.OutputTokens, u.CacheReadTok, u.CacheWriteTok, u.Credits)
}
