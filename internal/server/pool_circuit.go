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
	if errors.As(err, &se) && se.Code == 4011 {
		return true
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

// CircuitConfig 熔断参数。零值由缺省补全。
type CircuitConfig struct {
	Enabled            bool
	Threshold          int              // 窗口内触发 OPEN 的不同账号数（默认 4）
	Window             time.Duration    // 4011 事件观察窗（默认 60s）
	OpenLevels         []time.Duration  // OPEN 阶梯时长（默认 10/20/40/60m）
	HalfOpenRetryAfter int              // HALF_OPEN 探测在途时并发请求的 Retry-After 秒（默认 15）
	Now                func() time.Time // 测试时钟（nil = time.Now）
}

// DefaultCircuitConfig 返回生产缺省：启用、4 个不同账号、60s 窗、10/20/40/60m。
func DefaultCircuitConfig() CircuitConfig {
	return CircuitConfig{
		Enabled:            true,
		Threshold:          4,
		Window:             60 * time.Second,
		OpenLevels:         []time.Duration{10 * time.Minute, 20 * time.Minute, 40 * time.Minute, 60 * time.Minute},
		HalfOpenRetryAfter: 15,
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
	if b == nil {
		return CircuitDecision{Allow: true, State: circuitClosed.String()}
	}
	now := b.cfg.Now()
	mb := b.bucket(model)
	mb.mu.Lock()
	defer mb.mu.Unlock()

	switch mb.state {
	case circuitOpen:
		if now.Before(mb.openUntil) {
			sec := int(mb.openUntil.Sub(now).Seconds()) + 1
			if sec < 1 {
				sec = 1
			}
			if sec > 60 {
				sec = 60
			}
			return CircuitDecision{Allow: false, RetryAfter: sec, State: circuitOpen.String()}
		}
		// 到期 → 被动半开：不主动探测，等下一个真实请求。
		mb.state = circuitHalfOpen
		mb.probeInFlight = true
		log.Printf("[pool-circuit] model=%s OPEN 到期 → HALF_OPEN，放行单飞探测", model)
		return CircuitDecision{Allow: true, Probe: true, State: circuitHalfOpen.String()}
	case circuitHalfOpen:
		if mb.probeInFlight {
			return CircuitDecision{Allow: false, RetryAfter: b.cfg.HalfOpenRetryAfter, State: circuitHalfOpen.String()}
		}
		mb.probeInFlight = true
		return CircuitDecision{Allow: true, Probe: true, State: circuitHalfOpen.String()}
	default:
		return CircuitDecision{Allow: true, State: circuitClosed.String()}
	}
}

// Record4011 在一次上游尝试收到 code=4011 时调用（HTTP 级与 SSE 流内都走这里）。
// CLOSED 累计窗口内不同账号数，达标即 OPEN；HALF_OPEN 探测再撞 4011 则升档重开。
func (b *PoolCircuitBreaker) Record4011(model, uid string) {
	if b == nil {
		return
	}
	now := b.cfg.Now()
	mb := b.bucket(model)
	mb.mu.Lock()
	defer mb.mu.Unlock()

	if mb.state == circuitHalfOpen {
		mb.level++
		if mb.level >= len(b.cfg.OpenLevels) {
			mb.level = len(b.cfg.OpenLevels) - 1
		}
		mb.state = circuitOpen
		mb.openUntil = now.Add(b.cfg.OpenLevels[mb.level])
		mb.probeInFlight = false
		log.Printf("[pool-circuit] model=%s 探测再撞 4011 → OPEN level=%d 持续 %v", model, mb.level, b.cfg.OpenLevels[mb.level])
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
		log.Printf("[pool-circuit] model=%s %v 内 %d 个不同账号撞 4011（阈值 %d）→ OPEN level=%d 持续 %v；入口将快速 503",
			model, b.cfg.Window, len(distinct), b.cfg.Threshold, mb.level, b.cfg.OpenLevels[mb.level])
	}
}

// RecordSuccess 在一次完整尝试成功（响应已正常返回）时调用。
// HALF_OPEN 探测成功 → CLOSED 并清空阶梯/事件。CLOSED 下是 no-op（不清窗口，
// 让窗口自然滑出，避免零星成功掩盖持续 4011 风暴的统计）。
func (b *PoolCircuitBreaker) RecordSuccess(model string) {
	if b == nil {
		return
	}
	mb := b.bucket(model)
	mb.mu.Lock()
	defer mb.mu.Unlock()
	if mb.state == circuitHalfOpen {
		mb.state = circuitClosed
		mb.level = 0
		mb.openUntil = time.Time{}
		mb.probeInFlight = false
		mb.events = nil
		log.Printf("[pool-circuit] model=%s 探测成功 → CLOSED，恢复正常轮转", model)
	}
}

// ReleaseProbe 在 HALF_OPEN 探测以「非 4011 失败」结束（传输错/取消/参数错）时调用：
// 保持 HALF_OPEN 不升档，但释放单飞占位，让下一个真实请求可以再探。
func (b *PoolCircuitBreaker) ReleaseProbe(model string) {
	if b == nil {
		return
	}
	mb := b.bucket(model)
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
