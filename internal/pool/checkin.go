package pool

import (
	"log"
	"time"
)

// 签到双冷却 / 设备轮换（方案 D，2026-12-07）。
//
// 旧实现只有一个 CheckinCooling（coolUntil）：任何签到失败都挡整轮，而 9074 是
// **claim 维度**限流——status 照样能查，合成一个闸会让「claim 其实已落账」的账号
// 整轮消失。这里把 claim / status / pending 三个时刻分开，供调度器按阶段判断。

// CheckinRotateMaxPerDay 每账号每日最多自动换几次设备指纹。上游 9074/9095 都是
// 设备维度信号，换太勤等于自己制造「同号多设备」的异常轨迹。
const CheckinRotateMaxPerDay = 2

// CheckinRotateMinGap 两次自动换指纹之间的最小间隔。
const CheckinRotateMinGap = time.Hour

// CheckinGate 账号当前签到闸门快照（只读）。
type CheckinGate struct {
	// Dual 为 false 表示双冷却开关关闭，此时只应走旧行为（CheckinCooling）。
	Dual          bool
	ClaimUntil    time.Time
	ClaimReason   string
	StatusUntil   time.Time
	PendingUntil  time.Time
	PendingReason string
}

// ClaimAllowed 现在是否可以发 claim。pending 是「上游还没确认，只允许查状态」，
// 所以在 pending 截止前同样不允许 claim。
func (g CheckinGate) ClaimAllowed(now time.Time) bool {
	if !g.Dual {
		return true
	}
	return !now.Before(g.ClaimUntil) && !now.Before(g.PendingUntil)
}

// StatusAllowed 现在是否可以发 status 查询。
func (g CheckinGate) StatusAllowed(now time.Time) bool {
	return !now.Before(g.StatusUntil)
}

// Pending 是否处于「claim 已提交、等待上游状态翻转」阶段。
func (g CheckinGate) Pending(now time.Time) bool { return now.Before(g.PendingUntil) }

// ClaimWaitReason 给面板/日志的一句话原因。
func (g CheckinGate) ClaimWaitReason(now time.Time) string {
	if now.Before(g.PendingUntil) && g.PendingReason != "" {
		return g.PendingReason
	}
	return g.ClaimReason
}

// CheckinGate 返回 uid 的签到闸门快照。
func (p *Pool) CheckinGate(uid string, now time.Time) (CheckinGate, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok {
		return CheckinGate{}, false
	}
	g := CheckinGate{
		Dual:          p.lim.CheckinDualCooldown,
		ClaimUntil:    e.claimUntil,
		ClaimReason:   e.claimReason,
		StatusUntil:   e.statusUntil,
		PendingUntil:  e.pendingUntil,
		PendingReason: e.pendingReason,
	}
	// 旧整轮冷却（coolUntil）在双冷却下视为 claim 域的硬闸：12h 计划冷却/熔断
	// 这类结论不能被「换个开关」绕过；status 仍可查，用来发现「其实已签上」。
	if g.Dual && e.coolUntil.After(g.ClaimUntil) {
		g.ClaimUntil = e.coolUntil
		g.ClaimReason = e.coolReason
	}
	return g, true
}

// CheckinDualCooldown 双冷却开关是否打开。
func (p *Pool) CheckinDualCooldown() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.lim.CheckinDualCooldown
}

// SetCheckinDualCooldown 热开关双冷却（两态，不进 ApplyLimits）。
//
// 关闭时新字段**不**被清理：清掉就等于「关开关顺手丢了 pending 记忆」，
// 再打开时上游状态未知。调度器在关闭时根本不读这些字段，行为立即回到旧版。
func (p *Pool) SetCheckinDualCooldown(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lim.CheckinDualCooldown = on
}

// CheckinDeviceRotation 设备轮换限频开关是否打开。
func (p *Pool) CheckinDeviceRotation() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.lim.CheckinDeviceRotation
}

// SetCheckinDeviceRotation 热开关设备轮换限频（两态）。
func (p *Pool) SetCheckinDeviceRotation(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lim.CheckinDeviceRotation = on
}

// CheckinRoundSkip 自动签到轮次是否应跳过该账号。
//
// 双冷却打开时：「status 和 claim 都被闸住」才跳过；只要有一边可走，
// 就让这一轮进去（claim 冷却中的号还能靠 status 发现「其实已签上」）。
// 关闭时维持旧语义：CheckinCooling 挡整轮。
func (p *Pool) CheckinRoundSkip(uid string, now time.Time) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok {
		return true
	}
	if !p.lim.CheckinDualCooldown {
		return !e.coolUntil.IsZero() && now.Before(e.coolUntil)
	}
	statusOK := !now.Before(e.statusUntil)
	claimOK := !now.Before(e.claimUntil) && !now.Before(e.pendingUntil)
	return !statusOK && !claimOK
}

// CooldownCheckinClaim 只冷 claim 步骤：下次仍可查 status，但不许 claim。
// 已在更长冷却中的不缩短（plan 权益不足这类硬冷却不能被 9074 的短冷却覆盖）。
func (p *Pool) CooldownCheckinClaim(uid string, d time.Duration, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok || e.disabled {
		return
	}
	until := time.Now().Add(d)
	if !e.claimUntil.IsZero() && until.Before(e.claimUntil) {
		return
	}
	e.claimUntil = until
	e.claimReason = reason
	// claim 冷却必须同步落盘：崩溃后重启再领一次会白烧一次上游配额（9074）。
	p.saveLockedNow()
}

// CooldownCheckinStatus 只冷 status 步骤（status 接口本身失败/超时）。
func (p *Pool) CooldownCheckinStatus(uid string, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok || e.disabled {
		return
	}
	until := time.Now().Add(d)
	if !e.statusUntil.IsZero() && until.Before(e.statusUntil) {
		return
	}
	e.statusUntil = until
	// status 冷却同理：同步写，不留异步窗口。
	p.saveLockedNow()
}

// MarkCheckinPending 进入 pending：到 until 之前只查 status、不再 claim。
// 典型来源：claim 回 0 或 9095，但复核 status 仍是 checked_in=false。
func (p *Pool) MarkCheckinPending(uid string, until time.Time, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok || e.disabled {
		return
	}
	if until.After(e.pendingUntil) {
		e.pendingUntil = until
	}
	e.pendingReason = reason
	// pending 窗口同步写：重启后若忘了「已待定」，同一轮会重复推进。
	p.saveLockedNow()
}

// ClearCheckinGate 签到成功后清掉 claim/status/pending 三个新闸。
func (p *Pool) ClearCheckinGate(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	e.claimUntil = time.Time{}
	e.claimReason = ""
	e.statusUntil = time.Time{}
	e.pendingUntil = time.Time{}
	e.pendingReason = ""
	// 清闸同步写：清了闸又没落盘，重启会把已经解除的冷却带回来。
	p.saveLockedNow()
}

// TryBeginCheckinRotation 设备轮换闸：限频开关打开时检查「≤2 次/日、间隔 ≥1h」，
// 通过则预占一次并落盘（先记账再换指纹：换完才发现记不上，等于突破了限频）。
// 返回 false 时调用方不得换指纹；reason 给日志用。
//
// 锁纪律：这里只持 p.mu 做短状态读写，真正的文件写入（auth.BumpDeviceSeed）在
// 调用方、p.mu 之外执行。
func (p *Pool) TryBeginCheckinRotation(uid string, now time.Time) (bool, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.lim.CheckinDeviceRotation {
		return true, ""
	}
	e, ok := p.byUID[uid]
	if !ok {
		return false, "账号不在池里"
	}
	if now.Before(e.rotateHaltUntil) {
		return false, "今日轮换已停（上次落盘失败）"
	}
	day := dayOf(now)
	if e.rotateDay != day {
		e.rotateDay = day
		e.rotateCount = 0
	}
	if e.rotateCount >= CheckinRotateMaxPerDay {
		return false, "今日轮换已达上限"
	}
	if !e.lastRotate.IsZero() && now.Sub(e.lastRotate) < CheckinRotateMinGap {
		return false, "距上次轮换不足 1 小时"
	}
	e.rotateCount++
	e.lastRotate = now
	// 这里必须**同步**落盘：计数写不进去就不能继续轮换（重启后限频会失效）。
	// 异步开关打开时也走同步写（saveLockedNow），不能用「返回 nil 但还在排队」的语义。
	if err := p.saveLockedNow(); err != nil {
		// 计数落盘失败：内存里已经预占，但重启后限频会失效。当天停轮换，
		// 不拿「内存里记住的」次数去赌。
		e.rotateHaltUntil = NextLocalMidnight(now)
		if serr := p.saveLockedNow(); serr != nil {
			log.Printf("[pool] 轮换计数落盘失败且停轮标记也未写盘 uid=%s: %v / %v", uid, err, serr)
		}
		return false, "轮换计数落盘失败，今日停轮换"
	}
	return true, ""
}

// FinishCheckinRotation 收尾一次已预占的轮换。
// bumpErr != nil 表示设备指纹落盘失败（auth 文件写不进去）：按方案要求当天停轮换，
// 避免内存种子一直前进、磁盘还停在旧值。
func (p *Pool) FinishCheckinRotation(uid string, now time.Time, bumpErr error) error {
	if bumpErr == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return nil
	}
	e.rotateHaltUntil = NextLocalMidnight(now)
	if err := p.saveLockedNow(); err != nil {
		log.Printf("[pool] 设备轮换停轮标记落盘失败 uid=%s: %v", uid, err)
		return err
	}
	return nil
}

// NextLocalMidnight 本地时区的次日 00:00（pending/轮换停轮的自然重置点）。
func NextLocalMidnight(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d+1, 0, 0, 0, 0, t.Location())
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// rotateCountOn 当天的轮换次数（跨日显示 0，不改状态——写侧在 TryBegin 里滚日）。
func rotateCountOn(e *entry, now time.Time) int {
	if e.rotateDay != dayOf(now) {
		return 0
	}
	return e.rotateCount
}
