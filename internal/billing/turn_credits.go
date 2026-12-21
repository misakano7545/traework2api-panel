package billing

// turn_credits.go：把「这一轮真实结算了多少积分」同步读回来，供响应 usage.credit 使用。
//
// 与 billing.go 的 FetchDelta（异步缓存命中回填）刻意分开：
//   - 语义不同：FetchDelta 用「我方累计 prompt 与账单严格对账」，对不上就丢；
//     本文件移植 magpie opencode-trae-auth 的 turnBilling 基线差分，允许首轮
//     2% 容差（ownCharge）与落账延迟后的多轮合并。
//   - 时序不同：本文件在响应收尾前**有界同步等待**（流式 ~400ms / 非流式 ~2.5s），
//     因此不能复用 FetchDelta 那把跨整段 HTTP 的固定分片锁（sync.Mutex 不响应
//     ctx，会被后台回查拖成数秒）；这里用独立的、可被 ctx 取消的 per-key 门闩，
//     且基线只在短临界区读写，HTTP 期间不持任何 Client 级互斥锁。
//
// 口径（对齐 magpie，见 trae__index.mjs turnBilling/recordOf）：
//   - 账单按 (base, uid, session_id) 累计，记录里的 credits 是会话累计值；
//   - 有基线：本轮积分 = 本次累计 credits − 上次基线（只增，回退则重置不报）；
//   - 无基线：仅当账单只含本轮 prompt/回复（ownCharge 2% 容差）才直接报，
//     否则只把它记为基线、本轮不报（避免把历史轮次算进来）；
//   - 在 wait 预算内轮询（150/300/600ms），账单始终没动就**不报**——
//     宁可省略 usage.credit，也不写估算值或 0 冒充精确结算。

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// turnSettleDelays 每次重试前的等待（移植 magpie BILLING_SETTLE）。
var turnSettleDelays = []time.Duration{150 * time.Millisecond, 300 * time.Millisecond, 600 * time.Millisecond}

// turnMaxReadings 最多记住多少个会话的积分基线（移植 magpie BILLING_KEPT=512）。
const turnMaxReadings = 512

// turnReading 某会话上一次已采纳的累计账单快照。
type turnReading struct {
	// credits 为 nil 表示基线只含 token、不含可信积分（M2：不得用 0 冒充）。
	credits   *float64
	input     int64
	output    int64
	cacheRead int64
}

// turnRecord 一次账单读取解出的累计值。
type turnRecord struct {
	// credits 为 nil 表示账单记录里**没有积分字段**（token 已落账但积分尚未写入，
	// 或上游改字段名）。缺失 != 0：不能当成 0 结算并推进基线（codex 复审 M2）。
	credits   *float64
	input     int64
	output    int64
	cacheRead int64
}

func (r *turnRecord) creditsVal() float64 {
	if r == nil || r.credits == nil {
		return 0
	}
	return *r.credits
}

// total 与 magpie total() 同构：token、缓存、积分一起判断「这条记录有没有增长」。
func (r *turnRecord) total() float64 {
	if r == nil {
		return 0
	}
	return float64(r.input+r.output+r.cacheRead) + r.creditsVal()
}

// 账单 JSON 的宽松结构：上游可能把数据包在 data 里，字段也有 snake/camel 两种写法。
type turnWireSession struct {
	ExtraInfo struct {
		InputToken      int64 `json:"input_token"`
		OutputToken     int64 `json:"output_token"`
		CacheReadToken  int64 `json:"cache_read_token"`
		CacheWriteToken int64 `json:"cache_write_token"`
	} `json:"extra_info"`
	InputToken         int64                      `json:"input_token"`
	OutputToken        int64                      `json:"output_token"`
	CacheReadToken     int64                      `json:"cache_read_token"`
	CreditsFloat       float64                    `json:"credits_float"`
	CreditsFloatCamel  float64                    `json:"creditsFloat"`
	CreditsBySource    map[string]json.RawMessage `json:"credits_by_source"`
	CreditsBySourceCam map[string]json.RawMessage `json:"creditsBySource"`
	CreditsConsumed    float64                    `json:"credits_consumed"`
	ConsumedCredits    float64                    `json:"consumed_credits"`
	CreditCost         float64                    `json:"credit_cost"`
	CreditsCost        float64                    `json:"credits_cost"`
	AmountFloat        float64                    `json:"amount_float"`
	AmountFloatCamel   float64                    `json:"amountFloat"`
}

// turnState 是 Client 上独立的积分差分状态（与 cache 回填的 sessions 表互不影响）。
type turnState struct {
	mu       sync.Mutex
	readings map[string]*turnReading
	gates    map[string]*turnGate
}

// turnGate 某会话的串行门闩（容量 1 的 chan）+ 引用计数（持有者 + 排队者）。
// codex 复审 m1：gates 以前永不删除，历史 session 越多内存越涨；引用计数归零
// 时才回收条目（不能在有持有者/排队者时删，否则同一 key 会拿到两个不同门闩）。
// M3/F1：refs 同时是在途结算数；entered 是门闩生命周期内的进场序号——用来识别
// 「进场后窗口内又有人 enter、但它在返回前已超时/取消离场」的重叠（只看瞬时
// refs 会漏掉这种，见 TestFetchTurnCreditsLateJoinerTimeoutStillContends）。
type turnGate struct {
	ch      chan struct{}
	refs    int
	entered uint64
}

func newTurnState() *turnState {
	return &turnState{
		readings: make(map[string]*turnReading, 64),
		gates:    make(map[string]*turnGate, 64),
	}
}

// enterGate 单次加锁完成「进场计数 + 领门闩」。返回门闩、本次进场序号，以及
// 进场时是否已有别人在结算（refs>0，含持有者与排队者）。
func (ts *turnState) enterGate(key string) (g *turnGate, entrySeq uint64, contended bool) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	g, ok := ts.gates[key]
	if !ok {
		g = &turnGate{ch: make(chan struct{}, 1)}
		ts.gates[key] = g
	}
	contended = g.refs > 0
	g.refs++
	g.entered++
	return g, g.entered, contended
}

// stillContended 返回本次结算窗口内是否又有别人进过场（返回前调用）。
// 用单调的 entered 而不是瞬时 refs：后到者可能已因 wait 超时或客户端断开
// 提前离场（refs 落回 1），但它的轮次可能已汇入同一条账单累计记录。
func (ts *turnState) stillContended(g *turnGate, entrySeq uint64) bool {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return g.entered != entrySeq
}

// activeCount 当前 key 的在途结算数（持有 + 排队；0 = 无）。测试断言用。
func (ts *turnState) activeCount(key string) int {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if g, ok := ts.gates[key]; ok {
		return g.refs
	}
	return 0
}

// releaseGate 释放一个引用；引用归零时从表中删除条目（不泄漏）。
func (ts *turnState) releaseGate(key string, g *turnGate) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if cur, ok := ts.gates[key]; !ok || cur != g {
		return
	}
	g.refs--
	if g.refs <= 0 {
		delete(ts.gates, key)
	}
}

// baseline 取基线快照；表满时淘汰最旧的一个（map 无顺序，删任意一条即可，
// 丢失的代价只是该会话下一轮退回「无基线 ownCharge」判定，不会错账）。
func (ts *turnState) baseline(key string) *turnReading {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.readings[key]
}

// remember 写入基线并限制表大小。
func (ts *turnState) remember(key string, r *turnReading) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if _, ok := ts.readings[key]; !ok && len(ts.readings) >= turnMaxReadings {
		for k := range ts.readings {
			delete(ts.readings, k)
			break
		}
	}
	ts.readings[key] = r
}

// billingReadTimeout 单次账单 HTTP 读取的上限（移植 magpie BILLING_TIMEOUT=2000）：
// 整体等待预算可能更长（非流式 2.5s），但单次请求不许被挂死连接拖住。
const billingReadTimeout = 2000 * time.Millisecond

// fetchTurnRecord 查一次账单并解出累计积分。
//
// 返回 (record, terminal, ok)：
//   - ok=true：成功解出一条已落账记录；
//   - terminal=true：上游明确拒绝（4xx 非 429、业务 code≠0），本轮再问也不会有，
//     调用方应立即放弃（与 magpie recordOf 返回 false 同义）；
//   - 其余 (nil,false,false)：网络/5xx/429/空信封，落账有延迟，调用方可在预算内重试。
func (c *Client) fetchTurnRecord(ctx context.Context, base, accessToken, sessionID string) (*turnRecord, bool, bool) {
	if c == nil || c.disabled.Load() || accessToken == "" || sessionID == "" {
		return nil, false, false
	}
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return nil, false, false
	}
	payload, err := json.Marshal(map[string]string{"session_id": sessionID})
	if err != nil {
		return nil, false, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+Path, bytes.NewReader(payload))
	if err != nil {
		return nil, false, false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Cloud-IDE-JWT "+accessToken)

	resp, err := c.http.Do(req)
	if err != nil {
		c.noteFail(FailNetwork, truncate(err.Error(), 120))
		return nil, false, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		c.noteFail(FailStatus, strconv.Itoa(resp.StatusCode))
		// 429 与 5xx 可能稍后恢复/落账，允许重试；其余 4xx 是本轮拿不到的终态。
		terminal := resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500
		return nil, terminal, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		c.noteFail(FailParse, "body")
		return nil, false, false
	}

	// 兼容两种外壳：直接的 {user_usage_group_by_session:{...}}，
	// 或 {code:0,data:{code:0,user_usage_group_by_session:{...}}}。
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		c.noteFail(FailParse, "json")
		return nil, false, false
	}
	// 业务码非 0 = 这条记录被拒（与 magpie 一致立即终止，不再重试）。
	if billingCodeRejected(top) {
		return nil, true, false
	}
	sessRaw := top["user_usage_group_by_session"]
	if len(sessRaw) == 0 {
		if dataRaw, ok := top["data"]; ok {
			var data map[string]json.RawMessage
			if err := json.Unmarshal(dataRaw, &data); err == nil {
				if v, ok := data["user_usage_group_by_session"]; ok {
					sessRaw = v
				} else {
					sessRaw = dataRaw
				}
			}
		}
	}
	if len(sessRaw) == 0 {
		return nil, false, false
	}
	var w turnWireSession
	if err := json.Unmarshal(sessRaw, &w); err != nil {
		c.noteFail(FailParse, "session")
		return nil, false, false
	}

	// extra_info 与顶层平铺字段都可能出现，优先 extra_info（Fetch 已验证的位置）。
	in := w.ExtraInfo.InputToken
	if in == 0 {
		in = w.InputToken
	}
	out := w.ExtraInfo.OutputToken
	if out == 0 {
		out = w.OutputToken
	}
	cr := w.ExtraInfo.CacheReadToken
	if cr == 0 {
		cr = w.CacheReadToken
	}

	credits := sumCreditsBySource(w.CreditsBySource)
	if credits == nil {
		credits = sumCreditsBySource(w.CreditsBySourceCam)
	}
	if credits == nil {
		// 没有分来源拆解时，按 magpie BILLING_CREDITS 的候选标量键回落。
		for _, v := range []float64{
			w.CreditsFloat, w.CreditsFloatCamel, w.CreditsConsumed, w.ConsumedCredits,
			w.CreditCost, w.CreditsCost, w.AmountFloat, w.AmountFloatCamel,
		} {
			if finiteNonNeg(v) && v > 0 {
				vv := v
				credits = &vv
				break
			}
		}
	}
	// 空信封（积分/token 全 0）= 还在写，交给上层继续等。
	if in <= 0 && out <= 0 && cr <= 0 && (credits == nil || *credits <= 0) {
		c.noteFail(FailEmpty, "")
		return nil, false, false
	}
	rec := &turnRecord{input: in, output: out, cacheRead: cr, credits: credits}
	return rec, false, true
}

// billingCodeRejected 判断账单外壳的业务码是否非 0（可嵌套在 data.code）。
// 与 magpie recordOf 的 `if (code !== "0") return false` 一致：被拒的记录本轮
// 不会再落账，应立刻放弃。缺 code 字段视为成功。
func billingCodeRejected(top map[string]json.RawMessage) bool {
	check := func(m map[string]json.RawMessage) bool {
		raw, ok := m["code"]
		if !ok {
			return false
		}
		s := strings.Trim(strings.TrimSpace(string(raw)), "\"")
		return s != "" && s != "0"
	}
	if check(top) {
		return true
	}
	if d, ok := top["data"]; ok {
		var dm map[string]json.RawMessage
		if json.Unmarshal(d, &dm) == nil {
			return check(dm)
		}
	}
	return false
}

// sumCreditsBySource 把 credits_by_source 各来源相加。值可能是 number 或 string 数字；
// 跳过非有限值与负数。上游该对象是互不相交的分来源拆解（无 total/subtotal 汇总键），
// 这一点由真实抓包确认；若日后混入汇总键，需要在此显式排除。
func sumCreditsBySource(src map[string]json.RawMessage) *float64 {
	if len(src) == 0 {
		return nil
	}
	var sum float64
	var n int
	for _, raw := range src {
		v, ok := flexibleNumber(raw)
		if !ok || !finiteNonNeg(v) {
			continue
		}
		sum += v
		n++
	}
	if n == 0 || !finiteNonNeg(sum) {
		return nil
	}
	return &sum
}

// flexibleNumber 兼容 JSON number 与 "1.23" 字符串数字（trim 空白）。
// null 视为无效（json.Unmarshal 会把 null 解成 0，不能当成真值）。
func flexibleNumber(raw json.RawMessage) (float64, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, false
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		return f, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if v, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			return v, true
		}
	}
	return 0, false
}

func finiteNonNeg(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

func min64(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

// ownCharge 与 magpie ownCharge 同构：无基线时，只有账单 input 与本轮 prompt
// （2%/64 token 容差）、output 不超过本轮回复（+64）才认定是本轮自己的花费。
func ownCharge(r *turnRecord, prompt, completion int64) bool {
	if r == nil || prompt <= 0 || r.input <= 0 {
		return false
	}
	tol := int64(64)
	if d := int64(float64(prompt) * 0.02); d > tol {
		tol = d
	}
	if d := r.input - prompt; d > tol || d < -tol {
		return false
	}
	// 与 magpie ownCharge 逐字对齐：record.output 缺失(0) 放行；否则必须 ≤ 本轮+64。
	return r.output <= completion+64
}

// TurnCredit 一轮同步结算的结果。
type TurnCredit struct {
	Credits   float64 // 本轮积分（精确结算值）
	CacheRead int64   // 本轮缓存命中增量
	// 账单累计快照：供调用方对齐异步回查（FetchDelta）的 tracker，
	// 避免同一轮既同步结算又异步回查（2x QPS）。
	TotalIn int64
	TotalCR int64
}

// FetchTurnCredits 在 wait 预算内同步读取本轮真实积分。
//
// 返回 (TurnCredit, ok)：ok=true 表示拿到了可归属本轮的精确值；ok=false 时
// 调用方必须**省略** usage.credit（不要写估算/0）。
func (c *Client) FetchTurnCredits(ctx context.Context, base, accessToken, uid, sessionID string,
	promptTokens, completionTokens int64, wait time.Duration) (TurnCredit, bool) {
	if c == nil || c.turn == nil || sessionID == "" || wait <= 0 {
		return TurnCredit{}, false
	}
	key := strings.TrimRight(strings.TrimSpace(base), "/") + "|" + uid + "|" + sessionID

	// M5: 把 wait 预算派生到 ctx 上，门闩排队、重试与 HTTP 全部受它约束。
	if wait > 0 {
		var cancelBudget context.CancelFunc
		ctx, cancelBudget = context.WithTimeout(ctx, wait)
		defer cancelBudget()
	}
	// 同一 (base,uid,session) 的同步结算串行化：门闩获取响应 ctx 取消
	// （客户端断开立刻放弃），不使用不响应 ctx 的 sync.Mutex 跨 HTTP。
	// M3: 同 key 有并发结算时，账单累计值已混进多轮，归属无法证明——本轮省略
	// credit（基线照常推进）。enterGate 单次加锁完成「进场计数 + 领门闩」，
	// 并给出进场时是否已有人在结算；窗口内是否又有人 enter 由 stillContended 判。
	g, entrySeq, contended := c.turn.enterGate(key)
	defer c.turn.releaseGate(key, g)
	select {
	case g.ch <- struct{}{}:
		defer func() { <-g.ch }()
	case <-ctx.Done():
		return TurnCredit{}, false
	}

	before := c.turn.baseline(key)
	var saw float64
	if before != nil {
		saw = (&turnRecord{
			credits: before.credits, input: before.input, output: before.output, cacheRead: before.cacheRead,
		}).total()
	}

	deadline := time.Now().Add(wait)
	var record *turnRecord
	for attempt := 0; ; attempt++ {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		// 单次读取有独立上限（对齐 magpie BILLING_TIMEOUT=2000）：整体等待预算
		// 可能更长（非流式 2.5s），但一次挂死请求最多占 2s，剩余时间仍可重试。
		callCtx, cancel := context.WithTimeout(ctx, min64(remaining, billingReadTimeout))
		rec, terminal, got := c.fetchTurnRecord(callCtx, base, accessToken, sessionID)
		cancel()
		if terminal {
			// 上游明确拒绝（4xx 非 429 / code≠0）：本轮再问也不会落账，立刻放弃。
			return TurnCredit{}, false
		}
		if got {
			rt := rec.total()
			if before == nil || rt > saw {
				record = rec
				break
			}
			if rt < saw {
				// 账单回退（账期切换/记录重置）：以新记录为基线，本轮不报。
				c.turn.remember(key, &turnReading{
					credits: rec.credits, input: rec.input, output: rec.output, cacheRead: rec.cacheRead,
				})
				return TurnCredit{}, false
			}
		}
		if attempt >= len(turnSettleDelays) {
			break
		}
		pause := turnSettleDelays[attempt]
		if time.Now().Add(pause).After(deadline) {
			break
		}
		t := time.NewTimer(pause)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return TurnCredit{}, false
		}
	}

	if record == nil {
		// 账单始终没动：保留旧基线（与 magpie 一致），本轮不报。
		return TurnCredit{}, false
	}
	// M2：token 已增长但积分字段缺失（credits==nil）→ 积分还没落账 / 字段名变了。
	// 不得按 0 成功结算、也不得把 0 写进基线（会把本轮积分吞掉），直接省略。
	if record.credits == nil {
		return TurnCredit{}, false
	}

	reading := &turnReading{
		credits: record.credits, input: record.input, output: record.output, cacheRead: record.cacheRead,
	}
	// M3 补（F1）：进场快照只覆盖「进场时已经有人在跑」。窗口内才 enter 的后到者
	// （哪怕它随后就超时/取消离场、refs 回落）也要算：用进场序号 entered 判断
	// 「我进场之后还有没有别人进来过」，有就一并省略（宁缺勿错归）。
	if !contended && c.turn.stillContended(g, entrySeq) {
		contended = true
	}
	// M3: 同 key 有并发结算（含排队重叠）时，这条累计记录混了不止一轮，归属
	// 无法证明：基线照常推进，但本轮不报 credit（宁缺勿错归）。
	if contended {
		c.turn.remember(key, reading)
		return TurnCredit{}, false
	}
	if before == nil {
		if !ownCharge(record, promptTokens, completionTokens) {
			// 记录里含历史轮次：只作为后续轮的基线，本轮不报。
			c.turn.remember(key, reading)
			return TurnCredit{}, false
		}
		c.turn.remember(key, reading)
		return TurnCredit{
			Credits: record.creditsVal(), CacheRead: record.cacheRead,
			TotalIn: record.input, TotalCR: record.cacheRead,
		}, true
	}
	// 基线只有 token、没有可信积分（M2 遗留）：本轮积分无法按差分得出。
	if before.credits == nil {
		c.turn.remember(key, reading)
		return TurnCredit{}, false
	}

	share := record.creditsVal() - *before.credits
	if share < 0 {
		share = 0
	}
	shareCR := record.cacheRead - before.cacheRead
	if shareCR < 0 {
		shareCR = 0
	}
	c.turn.remember(key, reading)
	return TurnCredit{
		Credits: share, CacheRead: shareCR,
		TotalIn: record.input, TotalCR: record.cacheRead,
	}, true
}
