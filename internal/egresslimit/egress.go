// Package egresslimit 按「出口键」分桶的聚合出站速率限制（令牌桶）。
//
// 为什么需要它：上游 CDN 的 CC 防御按来源 IP 统计请求频率，长期高于阈值就把
// 该 IP 纳入观察期（先返 401 逼客户端换凭证重放，再判定为批量号池中转 →
// 永久拉黑）。面板原有的闸全是「在途并发」语义（global_max_in_flight /
// max_in_flight / model_max_in_flight），并发高不等于速率高、并发低也不等于
// 速率低：上游越快，同样的并发数放出去的 RPM 越高。所以必须单独有一层
// 「按出口计每分钟发出多少条」的闸。
//
// 分桶键是出口标识，不是账号。同一条出口上跑多少个账号共用一个桶，否则
// 账号数会把总 RPM 放大。当前 traework2api-panel 没有代理层（全程直连），
// 只有 DirectKey 一个桶；将来接了多出口，同一个 Limiter 自动按出口分开计。
package egresslimit

import (
	"context"
	"math"
	"errors"
	"net/http"
	"sync"
	"time"
)

// DirectKey 直连出口的分桶键。面板当前无代理层，所有请求共用它。
const DirectKey = "direct"

// WaitCap 等令牌的硬上限。
//
// 为什么必须有：等令牌是占着调用方（以及一条在途并发名额）的，无上限等待会把
// 「上游慢」放大成「面板把自己堵死」。30s 足够覆盖 rpm=90/burst=1 下的最长等待
// （约 0.67s），也远小于上游 120s 首字节超时，不会把额度不足伪装成上游超时。
const WaitCap = 30 * time.Second

// ErrWaitTooLong 等令牌超时（ctx 先行结束）。由 Transport 转成 ErrLimited。
var ErrWaitTooLong = errors.New("egress rate limit: waiting too long for a token")

// ErrLimited Transport 用：令牌等不到，请求没有发出去。
var ErrLimited = errors.New("egress rate limited")

// bucket 单个出口键的令牌状态。
type bucket struct {
	tokens float64
	last   time.Time
}

// Limiter 按出口键分桶的令牌桶。零值不可用，用 New 构造。
//
// 并发约定：所有状态都在 mu 内改；等待期间**不持锁**（否则一个等待者会卡死
// 所有出口），醒来后重新竞争，因此不会超发。
type Limiter struct {
	mu      sync.Mutex
	rpm     int
	burst   float64
	buckets map[string]*bucket
	now     func() time.Time
	// wake 热改广播：SetRate 关闭它并换一条新的，所有等待者立即重新计算，
	// 不会继续睡在按旧速率算出的 timer 上。
	wake chan struct{}
}

// New rpm <= 0 构造出来的 Limiter 是「关闭」状态（Enabled() == false），
// 调用方不需要判 nil。
func New(rpm, burst int) *Limiter {
	l := &Limiter{buckets: make(map[string]*bucket), now: time.Now, wake: make(chan struct{})}
	l.setLocked(rpm, burst)
	return l
}

// Enabled 闸是否开着（rpm <= 0 为关）。
func (l *Limiter) Enabled() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rpm > 0
}

// Rate 回读当前速率与桶容量（测试与面板展示用）。
func (l *Limiter) Rate() (rpm int, burst int) {
	if l == nil {
		return 0, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rpm, int(l.burst)
}

// SetRate 热改速率。rpm <= 0 关闭；burst <= 0 取 1。
//
// 两件容易做错的事，这里都做了：
//  1. 先用旧速率把各桶补到「现在」再换速率——否则停机期间积累的时间会被新速率
//     重新解释：调高会凭空多补令牌（突发），调低会丢掉本该有的令牌。
//  2. 换完广播唤醒所有等待者，否则它们会继续睡在按旧速率算出的 timer 上，
//     即使已经关闸或大幅调高也要睡到超时。
func (l *Limiter) SetRate(rpm, burst int) {
	if l == nil {
		return
	}
	l.mu.Lock()
	now := l.now()
	for _, b := range l.buckets {
		l.refillLocked(b, now)
	}
	l.setLocked(rpm, burst)
	close(l.wake)
	l.wake = make(chan struct{})
	l.mu.Unlock()
}

// setLocked 写入速率并把已有桶的令牌夹到新容量。调用方必须持锁。
func (l *Limiter) setLocked(rpm, burst int) {
	if rpm < 0 {
		rpm = 0
	}
	if burst <= 0 {
		burst = 1
	}
	wasOff := l.rpm == 0
	l.rpm = rpm
	l.burst = float64(burst)
	if rpm == 0 {
		// 关闭时不再维护令牌；桶留着但清空，重新开启从满桶开始。
		for _, b := range l.buckets {
			b.tokens = 0
		}
		return
	}
	for _, b := range l.buckets {
		if wasOff {
			// 由关到开：给满桶。否则「快速关闸再开闸」时，已经耗尽的桶
			// 会让开闸后的第一个请求先干等，与「重新开启从满桶开始」的语义不符
			// （复审 P2）。这里只影响切换瞬间，稳态仍受 rpm 约束。
			b.tokens = l.burst
			b.last = l.now()
			continue
		}
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
	}
}

// RetryAfterSeconds 估算「现在排队要等多久才能拿到一个令牌」，供 429 的
// Retry-After 使用。返回至少 1 秒。
//
// 为什么不用固定 1 秒（复审 P2）：rpm=1 时令牌间隔 60 秒，客户端等 1 秒重试
// 依然要长等，等于把等待放大成「重试风暴」。按 rpm 报真实间隔，客户端才会
// 按正确的退避节奏回来。
func (l *Limiter) RetryAfterSeconds() int {
	if l == nil {
		return 1
	}
	l.mu.Lock()
	rpm := l.rpm
	l.mu.Unlock()
	if rpm <= 0 {
		return 1
	}
	sec := int(math.Ceil(60.0 / float64(rpm)))
	if sec < 1 {
		sec = 1
	}
	return sec
}

// refillLocked 按经过时间补令牌，上限 burst。调用方必须持锁。
func (l *Limiter) refillLocked(b *bucket, now time.Time) {
	if l.rpm <= 0 {
		return
	}
	elapsed := now.Sub(b.last).Seconds()
	if elapsed <= 0 {
		return
	}
	b.tokens += elapsed * (float64(l.rpm) / 60.0)
	if b.tokens > l.burst {
		b.tokens = l.burst
	}
	b.last = now
}

// Acquire 取一个令牌，取不到就按需等待。ctx 结束立即返回 ErrWaitTooLong。
//
// 实现要点：等待时**不持锁**（持锁等会让一个出口的等待卡死所有出口），
// 醒来重新竞争；扣减仍在锁内，因此并发下不会超发。
func (l *Limiter) Acquire(ctx context.Context, key string) error {
	if l == nil {
		return nil
	}
	if key == "" {
		key = DirectKey
	}
	for {
		l.mu.Lock()
		if l.rpm <= 0 {
			l.mu.Unlock()
			return nil // 已关闭：放行
		}
		now := l.now()
		b := l.buckets[key]
		if b == nil {
			// 新桶从「满」开始（burst 个令牌），这样开闸瞬间允许 burst 条突发。
			b = &bucket{tokens: l.burst, last: now}
			l.buckets[key] = b
		} else {
			l.refillLocked(b, now)
		}
		if b.tokens >= 1 {
			b.tokens--
			l.mu.Unlock()
			return nil
		}
		// 还差多久才够一个令牌。
		need := (1 - b.tokens) / (float64(l.rpm) / 60.0)
		wake := l.wake
		l.mu.Unlock()

		wait := time.Duration(need * float64(time.Second))
		if wait <= 0 {
			wait = time.Millisecond
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ErrWaitTooLong
		case <-wake:
			// 速率被热改：立刻重算，不要睡在旧 timer 上。
			t.Stop()
		case <-t.C:
		}
	}
}

// Transport 在每一次真实发送前取一个令牌，是唯一的挂点。
//
// 为什么挂在 RoundTrip 而不是某个具体方法（ChatStream/doJSON/…）：出口 RPM
// 统计的是这台机器发出去的全部 HTTP 请求，漏掉任何一条路径，配置值就不再等于
// 真实出站量。挂在 RoundTrip 上等价于「凡是走这条 Transport 的请求都计数」，
// 新增调用路径自动被覆盖，不用逐处补（复审 P1 正是这个问题）。
type Transport struct {
	Base    http.RoundTripper
	Limiter *Limiter
	// Key 出口标识；空 = DirectKey。
	Key string
}

func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.Limiter != nil {
		// 不先判 Enabled()：否则「读到关闭」与「SetRate 打开」之间存在窗口，
		// 该请求会跳过令牌直接发出，造成短暂超配（复审 P2）。
		// Acquire 在关闭态是立即放行的，所以无条件调用等价于「开着就计数」。
		// 用请求自己的 ctx：客户端断开就立即放弃排队，不白等 30s（复审 P2）。
		// 外层再加一道上限，防止调用方传进来的是 Background 时无限期占用。
		ctx, cancel := context.WithTimeout(req.Context(), WaitCap)
		key := t.Key
		if key == "" {
			key = DirectKey
		}
		err := t.Limiter.Acquire(ctx, key)
		cancel()
		if err != nil {
			// 客户端先走了：按取消语义上抛，调用方据此走「不写响应」的分支，
			// 不要把它伪装成限流失败（否则会连累账号或误报 429）。
			if cerr := req.Context().Err(); cerr != nil {
				return nil, cerr
			}
			return nil, ErrLimited
		}
	}
	return t.Base.RoundTrip(req)
}

// SetResponseHeaderTimeout 透传给底层。
//
// ★ 必须实现：热改首字节超时走的是
//
//	hc.Transport.(interface{ SetResponseHeaderTimeout(time.Duration) })
//
// 这条类型断言。包一层之后若这里不转发，断言会静默失败，表现为
// 「面板显示保存成功，实际首字节超时没变」。
func (t *Transport) SetResponseHeaderTimeout(d time.Duration) {
	if s, ok := t.Base.(interface{ SetResponseHeaderTimeout(time.Duration) }); ok {
		s.SetResponseHeaderTimeout(d)
		return
	}
	if tr, ok := t.Base.(*http.Transport); ok {
		tr.ResponseHeaderTimeout = d
	}
}
