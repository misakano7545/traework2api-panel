package server

import (
	"errors"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"net/http"

	"traework2api/internal/upstream"
)

// circuitErrIs4011 识别一次 attempt 返回错误中的上游业务码 4011：
// SSE 流内错误是 *upstream.SOLOStreamError{Code:4011}；HTTP 非 2xx 路径的
// *upstream.Error 只保留 body 文本，用字面匹配兜底（误判面为零）。
func circuitErrIs4011(err error) bool {
	if err == nil {
		return false
	}
	var se *upstream.SOLOStreamError
	if errors.As(err, &se) {
		return se.Code == 4011 && se.Kind() == upstream.ErrSoftRate
	}
	var ue *upstream.Error
	if errors.As(err, &ue) && ue.Kind != upstream.ErrSoftRate {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "code=4011") ||
		strings.Contains(msg, `"code":4011`) || strings.Contains(msg, `"code": 4011`) ||
		strings.Contains(msg, `"Code":4011`) || strings.Contains(msg, `"Code": 4011`)
}

// 池级 4011 短熔断（2026-12-22，agy 评审规格）。
//
// 背景：4011 端点级群体限流（llm_utils_chat 被拒，agent-v3 仍通）爆发时，
// 旧逻辑会在一个请求内 MaxRotate=3 连撞、并把 19 个号在几分钟内全部打进
// 2h 模型冷却，上游约 4h 自愈后号池仍被锁。本熔断在「60s 窗内 >=4 个不同
// 账号撞 4011」时按模型分桶打开，入口直接 503（让 Magpie 毫秒级切到 agent-v3
// 备腿），到期后被动单飞探测，阶梯退避 10m→20m→40m→60m。
//
// 与 pool 包的账号级软冷却有意隔离：这里是「端点/通道级」止血，不落盘、
// 不罚单个账号；状态只在进程内存活，重启回到 CLOSED（fail-open 到旧行为）。

// 传输标识（M2）：T1 = llm_utils_chat（旧主通道），T2 = 内置 agent-v3（create_agent_task）。
// 熔断桶与模型软冷却都按 (Transport, Model) 隔离：T1 上撞 4011 不应把 T2 也判死。
const (
	TransportT1 = "t1"
	TransportT2 = "t2"
)

// M4 传输优先级枚举（transport_priority 配置键的取值）。
const (
	TransportPriorityT2First = "t2_first"
	TransportPriorityT1First = "t1_first"
	TransportPriorityT1Only  = "t1_only"
	TransportPriorityT2Only  = "t2_only"
)

// effectiveTransportPriority M4：把 transport_priority 归一成枚举。
// 空串 = 未显式配置 → 按旧 M2 字段推断：T2FallbackEnabled=true → t1_first（M2 旧行为），
// 否则 t1_only（旧行为 T1-only）。未知取值按 t1_first 兜底（配置层已校验，不会到这）。
func effectiveTransportPriority(priority string, t2FallbackEnabled bool) string {
	switch strings.ToLower(strings.TrimSpace(priority)) {
	case TransportPriorityT2First:
		return TransportPriorityT2First
	case TransportPriorityT1First:
		return TransportPriorityT1First
	case TransportPriorityT1Only:
		return TransportPriorityT1Only
	case TransportPriorityT2Only:
		return TransportPriorityT2Only
	}
	if t2FallbackEnabled {
		return TransportPriorityT1First
	}
	return TransportPriorityT1Only
}

// t2AllowedFor M4：判断该请求（模型 + 是否含图）是否允许走 T2。
// 优先级：含图 → 硬禁止（含图请求必须走 T1，绝不静默丢图）；t2_exclude_models 最高优先；
// t2_models 含 "*" 或命中（忽略大小写、去 cn:/intl: 前缀）→ 允许。
// canonicalT2Model 归一化模型名：小写 + 去 cn:/intl: 区域前缀（复审 P0：黑名单必须不可绕过）。
func canonicalT2Model(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	for {
		if t := strings.TrimPrefix(s, "cn:"); t != s {
			s = t
			continue
		}
		if t := strings.TrimPrefix(s, "intl:"); t != s {
			s = t
			continue
		}
		break
	}
	return strings.TrimSpace(s)
}

func t2AllowedFor(model string, hasImages bool, models, exclude []string) bool {
	if hasImages {
		return false
	}
	m := canonicalT2Model(model)
	if m == "" {
		return false
	}
	for _, x := range exclude {
		if canonicalT2Model(x) == m {
			return false
		}
	}
	for _, x := range models {
		x = strings.ToLower(strings.TrimSpace(x))
		if x == "*" || canonicalT2Model(x) == m {
			return true
		}
	}
	return false
}

// circuitBucketKey (transport, model) → 熔断桶键。T1 沿用裸模型键（兼容 M2 前状态与测试），
// T2 用 "t2|model" 独立桶。
func circuitBucketKey(transport, model string) string {
	if transport == "" || transport == TransportT1 {
		return model
	}
	return transport + "|" + model
}

// circuitRetrySec 把「距 openUntil 的剩余时长」转成 503 的 Retry-After 秒（1..60）。
func circuitRetrySec(openUntil, now time.Time) int {
	sec := int(openUntil.Sub(now).Seconds()) + 1
	if sec < 1 {
		sec = 1
	}
	if sec > 60 {
		sec = 60
	}
	return sec
}

// CircuitConfig 熔断参数。零值由缺省补全。
type CircuitConfig struct {
	Enabled            bool
	Threshold          int              // 窗口内触发 OPEN 的不同账号数（默认 4）
	Window             time.Duration    // 4011 事件观察窗（默认 60s）
	OpenLevels         []time.Duration  // OPEN 阶梯时长（默认 10/20/40/60m）
	HalfOpenRetryAfter int              // HALF_OPEN 探测在途时并发请求的 Retry-After 秒（默认 15）
	Now                func() time.Time // 测试时钟（nil = time.Now）
	// ProbeHeaderTimeout HALF_OPEN 探测的首包（响应头）超时上限（M2，默认 10s）：
	// 探测请求要尽快知道 T1 是否恢复，不能被 T1 假死卡住并锁死单飞槽。
	ProbeHeaderTimeout time.Duration
	// ProbeMaxBytes 可作 T1 探针的请求体上限（M2，默认 256 KiB）：T2 支持 1M 上下文而
	// T1 上限更小，超长请求不作探针（避免 T1 因上下文超限拒收被误判为仍故障）。
	ProbeMaxBytes int
}

// DefaultCircuitConfig 返回生产缺省：启用、4 个不同账号、60s 窗、10/20/40/60m。
func DefaultCircuitConfig() CircuitConfig {
	return CircuitConfig{
		Enabled:            true,
		Threshold:          4,
		Window:             60 * time.Second,
		OpenLevels:         []time.Duration{10 * time.Minute, 20 * time.Minute, 40 * time.Minute, 60 * time.Minute},
		HalfOpenRetryAfter: 15,
		ProbeHeaderTimeout: 10 * time.Second,
		ProbeMaxBytes:      256 << 10,
	}
}

type circuitState int

const (
	circuitClosed circuitState = iota
	circuitOpen
	circuitHalfOpen
)

func (s circuitState) String() string {
	switch s {
	case circuitOpen:
		return "OPEN"
	case circuitHalfOpen:
		return "HALF_OPEN"
	default:
		return "CLOSED"
	}
}

type circuitEvent struct {
	at  time.Time
	uid string
}

type modelBreaker struct {
	mu            sync.Mutex
	state         circuitState
	events        []circuitEvent // CLOSED 窗口内的 4011（带 uid，按 uid 去重计数）
	level         int            // 当前 OPEN 阶梯下标
	openUntil     time.Time
	probeInFlight bool // HALF_OPEN 单飞探测占位
}

// PoolCircuitBreaker 按模型名分桶的池级熔断器。nil 指针的所有方法都是放行 no-op。
type PoolCircuitBreaker struct {
	cfg    CircuitConfig
	mu     sync.Mutex
	models map[string]*modelBreaker
}

// NewPoolCircuitBreaker 构造熔断器；cfg 为 nil 时使用生产缺省（启用）。
// 显式 Enabled=false 时返回 nil（调用方拿到的 nil 熔断器全部放行）。
func NewPoolCircuitBreaker(cfg *CircuitConfig) *PoolCircuitBreaker {
	var c CircuitConfig
	if cfg == nil {
		c = DefaultCircuitConfig()
	} else {
		c = *cfg
		if !c.Enabled {
			return nil
		}
		if c.Threshold <= 0 {
			c.Threshold = 4
		}
		if c.Window <= 0 {
			c.Window = 60 * time.Second
		}
		if len(c.OpenLevels) == 0 {
			c.OpenLevels = DefaultCircuitConfig().OpenLevels
		}
		if c.HalfOpenRetryAfter <= 0 {
			c.HalfOpenRetryAfter = 15
		}
		if c.ProbeHeaderTimeout <= 0 {
			c.ProbeHeaderTimeout = 10 * time.Second
		}
		if c.ProbeMaxBytes <= 0 {
			c.ProbeMaxBytes = 256 << 10
		}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return &PoolCircuitBreaker{cfg: c, models: map[string]*modelBreaker{}}
}

// CircuitDecision 是入口闸门的判定结果。
type CircuitDecision struct {
	Allow      bool
	Probe      bool // 本次请求是 HALF_OPEN 唯一探测，调用方应把 MaxRotate 压到 1
	RetryAfter int  // 拒绝时建议的 Retry-After 秒数
	State      string
	Transport  string // M2：本次路由到的传输（TransportT1 / TransportT2）
}

func (b *PoolCircuitBreaker) bucket(model string) *modelBreaker {
	b.mu.Lock()
	defer b.mu.Unlock()
	mb := b.models[model]
	if mb == nil {
		mb = &modelBreaker{}
		b.models[model] = mb
	}
	return mb
}

// Begin 在请求进入选号/排队闸之前调用。
//   - CLOSED：放行；
//   - OPEN 未到期：拒绝（Retry-After = 剩余秒数，封顶 60）；
//   - OPEN 到期：转 HALF_OPEN，第一个调用成为单飞探测；
//   - HALF_OPEN 已有探测在途：其余并发拒绝（Retry-After=HalfOpenRetryAfter）。
func (b *PoolCircuitBreaker) Begin(model string) CircuitDecision {
	return b.BeginT(TransportT1, model)
}

// BeginT 同 Begin，但按 (transport, model) 桶判定（M2）。
func (b *PoolCircuitBreaker) BeginT(transport, model string) CircuitDecision {
	if b == nil {
		tr := transport
		if tr == "" {
			tr = TransportT1
		}
		return CircuitDecision{Allow: true, State: circuitClosed.String(), Transport: tr}
	}
	now := b.cfg.Now()
	key := circuitBucketKey(transport, model)
	mb := b.bucket(key)
	mb.mu.Lock()
	defer mb.mu.Unlock()

	switch mb.state {
	case circuitOpen:
		if now.Before(mb.openUntil) {
			return CircuitDecision{Allow: false, RetryAfter: circuitRetrySec(mb.openUntil, now),
				State: circuitOpen.String(), Transport: transportOf(transport)}
		}
		// 到期 → 被动半开：不主动探测，等下一个真实请求。
		mb.state = circuitHalfOpen
		mb.probeInFlight = true
		log.Printf("[pool-circuit] %s OPEN 到期 → HALF_OPEN，放行单飞探测", key)
		return CircuitDecision{Allow: true, Probe: true, State: circuitHalfOpen.String(), Transport: transportOf(transport)}
	case circuitHalfOpen:
		if mb.probeInFlight {
			return CircuitDecision{Allow: false, RetryAfter: b.cfg.HalfOpenRetryAfter, State: circuitHalfOpen.String(), Transport: transportOf(transport)}
		}
		mb.probeInFlight = true
		return CircuitDecision{Allow: true, Probe: true, State: circuitHalfOpen.String(), Transport: transportOf(transport)}
	default:
		return CircuitDecision{Allow: true, State: circuitClosed.String(), Transport: transportOf(transport)}
	}
}

// transportOf 把空串归一为 T1（旧调用方等价 T1）。
func transportOf(t string) string {
	if t == "" {
		return TransportT1
	}
	return t
}

// Route 入口路由（M2）：按 (Transport, Model) 双桶状态决定本次请求走 T1 还是 T2。
//   - T1 CLOSED → 走 T1；
//   - T1 OPEN 未到期 / HALF_OPEN 探测在途 / 本次请求不是合格探针 → 若 t2Capable 则改走 T2，
//     T2 亦不可用（OPEN 或探测在途）才 Allow=false（调用方 503 pool_circuit_open）；
//   - T1 OPEN 到期 / HALF_OPEN 空闲 且 canProbe → 占 T1 单飞探测位（Probe=true）。
//
// 探针准入：canProbe=false（超长请求、带图等）不占 T1 探测位，直接按 T1 不可用处理。
func (b *PoolCircuitBreaker) Route(model string, t2Capable, canProbe bool) CircuitDecision {
	return b.routeSym(TransportT1, model, t2Capable, canProbe)
}

// RoutePriority 入口路由（M4）：按 transport_priority 枚举决定主/备传输。
// 语义（对称双桶）：
//   - t2_first（缺省）：T2 主、T1 兜底。t2Capable=false（含图/黑名单/名单外）走 T1-only。
//     双 OPEN → Allow=false（503 pool_circuit_open）；T2 HALF_OPEN 单飞探测失败→同请求切 T1。
//   - t1_first：M2 旧行为（T1 主、T2 兜底，= Route）。
//   - t1_only：只走 T1（硬禁 T2，旧 t2_fallback_enabled=false 等价物）。
//   - t2_only：只走 T2 不兜底（仅调试）；t2Capable=false 时退回 T1-only（含图硬规则）。
func (b *PoolCircuitBreaker) RoutePriority(priority, model string, t2Capable, canProbe bool) CircuitDecision {
	switch priority {
	case TransportPriorityT2First:
		if t2Capable {
			return b.routeSym(TransportT2, model, true, canProbe)
		}
		return b.routeSym(TransportT1, model, false, canProbe)
	case TransportPriorityT2Only:
		if t2Capable {
			return b.routeSym(TransportT2, model, false, canProbe)
		}
		return b.routeSym(TransportT1, model, false, canProbe)
	case TransportPriorityT1Only:
		return b.routeSym(TransportT1, model, false, canProbe)
	default: // t1_first（及未知值兜底）
		return b.routeSym(TransportT1, model, t2Capable, canProbe)
	}
}

// routeSym 对称双桶入口路由（M4）：以 primary 为主、另一桶为兜底（fallbackCapable）。
// 与旧 Route 的 T1-first 语义逐条等价（T1 ↔ primary 时）。
func (b *PoolCircuitBreaker) routeSym(primary, model string, fallbackCapable, canProbe bool) CircuitDecision {
	if b == nil {
		return CircuitDecision{Allow: true, State: circuitClosed.String(), Transport: primary}
	}
	fallback := TransportT2
	if primary == TransportT2 {
		fallback = TransportT1
	}
	now := b.cfg.Now()
	// 探针准入（复审 P1）：只有「有兜底」时才可以按 canProbe 跳过探针。
	// fallbackCapable=false（无兜底）时，若也跳过探针，到期后将永远无法恢复
	//（长请求/含图请求只能走 primary，等同永久 503 活锁）。
	allowProbe := canProbe || !fallbackCapable
	mb := b.bucket(circuitBucketKey(primary, model))
	mb.mu.Lock()
	switch mb.state {
	case circuitOpen:
		if now.Before(mb.openUntil) {
			sec := circuitRetrySec(mb.openUntil, now)
			mb.mu.Unlock()
			return b.routeFallbackOrReject(primary, fallback, model, fallbackCapable, sec, circuitOpen.String())
		}
		if allowProbe {
			mb.state = circuitHalfOpen
			mb.probeInFlight = true
			mb.mu.Unlock()
			log.Printf("[pool-circuit] %s OPEN 到期 → HALF_OPEN，放行单飞探测", circuitBucketKey(primary, model))
			return CircuitDecision{Allow: true, Probe: true, State: circuitHalfOpen.String(), Transport: primary}
		}
		// 不合格探针（超长/带图）且有兜底：保持 OPEN 不占位，改走兜底。
		mb.mu.Unlock()
		return b.routeFallbackOrReject(primary, fallback, model, fallbackCapable, b.cfg.HalfOpenRetryAfter, circuitOpen.String())
	case circuitHalfOpen:
		if allowProbe && !mb.probeInFlight {
			mb.probeInFlight = true
			mb.mu.Unlock()
			return CircuitDecision{Allow: true, Probe: true, State: circuitHalfOpen.String(), Transport: primary}
		}
		mb.mu.Unlock()
		return b.routeFallbackOrReject(primary, fallback, model, fallbackCapable, b.cfg.HalfOpenRetryAfter, circuitHalfOpen.String())
	default:
		mb.mu.Unlock()
		return CircuitDecision{Allow: true, State: circuitClosed.String(), Transport: primary}
	}
}

// routeFallbackOrReject primary 不可用时的落点：fallbackCapable 且兜底桶放行 →
// 走兜底（可能带兜底桶自己的 HALF_OPEN 探测位）；否则 Allow=false（双 OPEN 才 503；
// RetryAfter 取两者较小值）。M4 把 M2 的 routeT2OrReject 泛化为任意 primary。
func (b *PoolCircuitBreaker) routeFallbackOrReject(primary, fallback, model string, fallbackCapable bool, primaryRetryAfter int, primaryState string) CircuitDecision {
	if !fallbackCapable {
		return CircuitDecision{Allow: false, RetryAfter: primaryRetryAfter, State: primaryState, Transport: primary}
	}
	d := b.BeginT(fallback, model)
	if !d.Allow {
		if primaryRetryAfter > 0 && (d.RetryAfter <= 0 || primaryRetryAfter < d.RetryAfter) {
			d.RetryAfter = primaryRetryAfter
		}
	}
	return d
}

// Usable 该 (transport, model) 桶当前是否可以直接派发（CLOSED），不占探测位。
// 跨区回退时用它决定目标模型这一跳该走哪个传输（复审 P1：不能盲走 T1）。
func (b *PoolCircuitBreaker) Usable(transport, model string) bool {
	if b == nil {
		return true
	}
	mb := b.bucket(circuitBucketKey(transport, model))
	mb.mu.Lock()
	defer mb.mu.Unlock()
	return mb.state == circuitClosed
}

// ProbeHeaderTimeoutDur HALF_OPEN 探测的首包超时上限（M2）。
func (b *PoolCircuitBreaker) ProbeHeaderTimeoutDur() time.Duration {
	if b == nil || b.cfg.ProbeHeaderTimeout <= 0 {
		return 0
	}
	return b.cfg.ProbeHeaderTimeout
}

// ProbeMaxBodyBytes 可作 T1 探针的请求体上限（M2）。
func (b *PoolCircuitBreaker) ProbeMaxBodyBytes() int {
	if b == nil || b.cfg.ProbeMaxBytes <= 0 {
		return 256 << 10
	}
	return b.cfg.ProbeMaxBytes
}

// Record4011 在一次上游尝试收到 code=4011 时调用（HTTP 级与 SSE 流内都走这里）。
// CLOSED 累计窗口内不同账号数，达标即 OPEN；HALF_OPEN 探测再撞 4011 则升档重开。
func (b *PoolCircuitBreaker) Record4011(model, uid string) {
	b.Record4011T(TransportT1, model, uid)
}

// Record4011T 同 Record4011，按 (transport, model) 桶计数（M2）。
// T1 与 T2 各自独立累计：T1 的风暴不会把 T2 桶也打 OPEN（T1 OPEN 时请求靠 T2 兜底）。
func (b *PoolCircuitBreaker) Record4011T(transport, model, uid string) {
	if b == nil {
		return
	}
	now := b.cfg.Now()
	key := circuitBucketKey(transport, model)
	mb := b.bucket(key)
	mb.mu.Lock()
	defer mb.mu.Unlock()

	if mb.state == circuitHalfOpen {
		if !mb.probeInFlight {
			// 没有在途探针（占位已由 ReleaseProbeT/FailProbeT 收口）：这是遗留慢请求
			// 迟到的 4011，不能把桶误升档打回 OPEN（复审 P1，与 RecordSuccessT/
			// FailProbeT 的守卫保持一致）。
			return
		}
		mb.level++
		if mb.level >= len(b.cfg.OpenLevels) {
			mb.level = len(b.cfg.OpenLevels) - 1
		}
		mb.state = circuitOpen
		mb.openUntil = now.Add(b.cfg.OpenLevels[mb.level])
		mb.probeInFlight = false
		log.Printf("[pool-circuit] %s 探测再撞 4011 → OPEN level=%d 持续 %v", key, mb.level, b.cfg.OpenLevels[mb.level])
		return
	}
	if mb.state == circuitOpen {
		return
	}

	cutoff := now.Add(-b.cfg.Window)
	kept := mb.events[:0]
	for _, e := range mb.events {
		if e.at.After(cutoff) {
			kept = append(kept, e)
		}
	}
	mb.events = append(kept, circuitEvent{at: now, uid: uid})

	distinct := map[string]struct{}{}
	for _, e := range mb.events {
		distinct[e.uid] = struct{}{}
	}
	if len(distinct) >= b.cfg.Threshold {
		mb.state = circuitOpen
		mb.openUntil = now.Add(b.cfg.OpenLevels[mb.level])
		log.Printf("[pool-circuit] %s %v 内 %d 个不同账号撞 4011（阈值 %d）→ OPEN level=%d 持续 %v",
			key, b.cfg.Window, len(distinct), b.cfg.Threshold, mb.level, b.cfg.OpenLevels[mb.level])
	}
}

// RecordSuccess 在一次完整尝试成功（响应已正常返回）时调用。
// HALF_OPEN 探测成功 → CLOSED 并清空阶梯/事件。CLOSED 下是 no-op（不清窗口，
// 让窗口自然滑出，避免零星成功掩盖持续 4011 风暴的统计）。
func (b *PoolCircuitBreaker) RecordSuccess(model string) {
	b.RecordSuccessT(TransportT1, model)
}

// RecordSuccessT 同 RecordSuccess，按 (transport, model) 桶（M2）：T1 探测成功只关 T1 桶，
// T2 桶保持自己的状态。
func (b *PoolCircuitBreaker) RecordSuccessT(transport, model string) {
	if b == nil {
		return
	}
	key := circuitBucketKey(transport, model)
	mb := b.bucket(key)
	mb.mu.Lock()
	defer mb.mu.Unlock()
	if mb.state == circuitHalfOpen && mb.probeInFlight {
		mb.state = circuitClosed
		mb.level = 0
		mb.openUntil = time.Time{}
		mb.probeInFlight = false
		mb.events = nil
		log.Printf("[pool-circuit] %s 探测成功 → CLOSED，恢复正常轮转", key)
	}
}

// FailProbeT HALF_OPEN 探测失败（首包超时等「端点仍不可用」类失败）→ 立即重开 OPEN
// 并阶梯升级（同 Record4011T 的半开分支）。M2：探测超时也算 T1 仍故障，不能停留在 HALF_OPEN。
func (b *PoolCircuitBreaker) FailProbeT(transport, model string) {
	if b == nil {
		return
	}
	now := b.cfg.Now()
	key := circuitBucketKey(transport, model)
	mb := b.bucket(key)
	mb.mu.Lock()
	defer mb.mu.Unlock()
	if mb.state != circuitHalfOpen || !mb.probeInFlight {
		// 没有在途探针（已由 ReleaseProbe/Record4011 收口）就不该再升档重开：
		// 否则 OPEN 之前遗留的慢请求会把刚恢复的桶再次打回 OPEN（复审 P1）。
		return
	}
	mb.level++
	if mb.level >= len(b.cfg.OpenLevels) {
		mb.level = len(b.cfg.OpenLevels) - 1
	}
	mb.state = circuitOpen
	mb.openUntil = now.Add(b.cfg.OpenLevels[mb.level])
	mb.probeInFlight = false
	log.Printf("[pool-circuit] %s 探测失败（端点仍不可用）→ OPEN level=%d 持续 %v", key, mb.level, b.cfg.OpenLevels[mb.level])
}

// ReleaseProbe 在 HALF_OPEN 探测以「非 4011 失败」结束（传输错/取消/参数错）时调用：
// 保持 HALF_OPEN 不升档，但释放单飞占位，让下一个真实请求可以再探。
func (b *PoolCircuitBreaker) ReleaseProbe(model string) {
	b.ReleaseProbeT(TransportT1, model)
}

// ReleaseProbeT 同 ReleaseProbe，按 (transport, model) 桶（M2）。
func (b *PoolCircuitBreaker) ReleaseProbeT(transport, model string) {
	if b == nil {
		return
	}
	mb := b.bucket(circuitBucketKey(transport, model))
	mb.mu.Lock()
	defer mb.mu.Unlock()
	if mb.state == circuitHalfOpen {
		mb.probeInFlight = false
	}
}

// Snapshot 供诊断与测试读取（不参与热路径决策）。
func (b *PoolCircuitBreaker) Snapshot() map[string]any {
	if b == nil {
		return map[string]any{"enabled": false}
	}
	b.mu.Lock()
	names := make([]string, 0, len(b.models))
	for k := range b.models {
		names = append(names, k)
	}
	b.mu.Unlock()
	models := map[string]any{}
	for _, name := range names {
		mb := b.bucket(name)
		mb.mu.Lock()
		models[name] = map[string]any{
			"state":           mb.state.String(),
			"level":           mb.level,
			"open_until":      mb.openUntil,
			"probe_in_flight": mb.probeInFlight,
			"events":          len(mb.events),
		}
		mb.mu.Unlock()
	}
	return map[string]any{"enabled": true, "models": models}
}

// writeCircuitOpen 写 503 + Retry-After + pool_circuit_open，供上层快速切备用通道。
func (h *Handler) writeCircuitOpen(w http.ResponseWriter, d CircuitDecision, model string) {
	if d.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(d.RetryAfter))
	}
	writeOpenAIError(w, http.StatusServiceUnavailable, "pool_circuit_open",
		"上游 4011 端点级限流熔断中（model="+model+"，state="+d.State+"）：本面板临时停止派发，请走备用通道或按 Retry-After 重试")
}
