package pool

import (
	"fmt"
	"time"
)

// 三族退避阶梯（方案 B 第二段，2026-12-07）。
//
// 背景：原来的退避是「按触发次数倍增，永不衰减」。一个号凌晨连挂三次进了 2h 冷却，
// 白天恢复后只要再失一次，就直接从高档位起跳——把「刚才那阵抖动」记成了「长期病号」。
// 更糟的是降权族只有固定时长、没有档位，模型软限流则把账号级熔断计数顺手清零，
// 三族之间互相串味。
//
// 现在每族各自维护一份阶梯：
//
//	Count    距上次出池的失败数（达阈值 → 出池一次）
//	Streak   已出池次数（饱和倍增的指数，1 = base）
//	LastFail 最近一次失败时刻（衰减窗基准）
//
// 衰减窗：安静超过该族封顶冷却时长 → 档位归零（下一次失败重新从 base 起）。
// 「初版沿用现有时长」：base/max 都取既有配置，不引入新时长参数。
//
// 开关（Limits.FailLadder）关闭时这段完全不参与，走各函数里的旧实现。

type failLadder struct {
	Count    int       `json:"count,omitempty"`
	Streak   int       `json:"streak,omitempty"`
	LastFail time.Time `json:"last_fail,omitempty"`
	// Until/Reason 这一族**自己**最近一次出池施加的冷却。
	//
	// 为什么不复用 entry.until/reason：账号级冷却只保留「最长的那个」，后来者会被
	// setCooldownLocked 的 max 语义吞掉。诊断要回答「这一族什么时候恢复、当时为什么
	// 出池」，必须按族各记一份；否则 breaker 的 2h 冷却被 degrade 的 5m 覆盖后就再也
	// 看不到了。两个字段只增不改（omitempty），旧 sidecar 读进来为零值，下次出池补齐。
	Until  time.Time `json:"until,omitempty"`
	Reason string    `json:"reason,omitempty"`
}

// 阶梯键。模型软限流按账号×模型独立，键为 soft:<model>。
const (
	ladderBreaker = "breaker"
	ladderDegrade = "degrade"
	ladderSoft    = "soft"
)

func ladderSoftModel(model string) string { return ladderSoft + ":" + model }

// ladderOf 取（必要时创建）一族的阶梯状态。调用方持 p.mu。
func (p *Pool) ladderOf(e *entry, key string) *failLadder {
	if e.failLadders == nil {
		e.failLadders = make(map[string]*failLadder, 4)
	}
	l := e.failLadders[key]
	if l == nil {
		l = &failLadder{}
		e.failLadders[key] = l
	}
	return l
}

// ladderStepLocked 推进一族阶梯，返回本次应施加的冷却时长（0 = 还没到阈值，只累计）。
//
// 衰减窗判据用 now - LastFail > max（该族封顶冷却）。注意判据在**累加之前**求值：
// 先判断「上一轮故障期是否已经过去」，再记这一次失败——否则本次失败会先把 LastFail
// 刷新，衰减永远不触发（这正是「封顶后衰减」测试要钉的点）。
func (p *Pool) ladderStepLocked(l *failLadder, threshold int, base, max time.Duration, now time.Time) (time.Duration, bool) {
	if max > 0 && !l.LastFail.IsZero() && now.Sub(l.LastFail) > max {
		l.Streak, l.Count = 0, 0
	}
	l.LastFail = now
	l.Count++
	if threshold <= 1 || l.Count >= threshold {
		l.Count = 0
		l.Streak++
		return saturatingBackoff(base, max, l.Streak), true
	}
	return 0, false
}

// saturatingBackoff base × 2^(streak-1)，饱和到 max。
//
// 不用移位：破坏/手改的 state.json 可能把 streak 写成天文数字，1<<streak 在 Go 里
// 没有溢出保护（会静默变成 0 或负数）。循环倍增 + 提前封顶是「饱和倍增」的字面实现。
func saturatingBackoff(base, max time.Duration, streak int) time.Duration {
	if base <= 0 {
		return 0
	}
	if max <= 0 {
		max = base
	}
	if streak < 1 {
		streak = 1
	}
	d := base
	for i := 1; i < streak; i++ {
		if d >= max || d > max/2 {
			return max
		}
		d *= 2
	}
	if d > max {
		d = max
	}
	return d
}

// ladderApplyLocked 按族记账并按族落冷却。调用方持 p.mu。
func (p *Pool) ladderApplyLocked(e *entry, key string, threshold int, base, max time.Duration, reason string) {
	now := p.now()
	d, fire := p.ladderStepLocked(p.ladderOf(e, key), threshold, base, max, now)
	if !fire {
		return
	}
	l := e.failLadders[key]
	until := now.Add(d)
	// 文案：只有 breaker 带档位（旧实现就是 "breaker xN"，面板按它认熔断原因）；
	// degrade/soft 沿用各自原有文案，避免面板按原因串筛的地方突然失配。
	text := reason
	if key == ladderBreaker {
		text = fmt.Sprintf("breaker x%d", l.Streak)
	}
	// 按族记冷却：账号级 until 取 max，短冷却会被长冷却盖住；诊断要按族看恢复点。
	l.Until, l.Reason = until, text
	e.setCooldownLocked(until, text)
}

// ladderApplyModelLocked 模型维度软限流：按账号×模型独立阶梯，冷却只写该模型。
func (p *Pool) ladderApplyModelLocked(e *entry, model, reason string) {
	now := p.now()
	l := p.ladderOf(e, ladderSoftModel(model))
	d, fire := p.ladderStepLocked(l, 1, p.lim.SoftCooldown, p.lim.SoftCooldownMax, now)
	if !fire {
		return
	}
	if e.modelCool == nil {
		e.modelCool = make(map[string]time.Time, 4)
	}
	until := now.Add(d)
	l.Until, l.Reason = until, reason
	e.modelCool[model] = until
}

// ladderClear 清掉一族阶梯（成功即证明该族故障期结束）。返回是否真的有东西可清，
// 供调用方决定要不要落盘。
func ladderClear(e *entry, keys ...string) bool {
	cleared := false
	for _, k := range keys {
		if _, ok := e.failLadders[k]; ok {
			delete(e.failLadders, k)
			cleared = true
		}
	}
	return cleared
}
