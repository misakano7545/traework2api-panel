package pool

import "time"

// 本文件是「账号池限流策略」的收口点（2026-12-10）。
//
// 它回答两个新问题，都挂在**选号层**（pickCandidatesLocked / canTakeLocked），
// 而不是发送层——这样「选错了但要重试」不会被算成一次上游尝试：
//
//	① MaxActiveAccounts：同一时刻最多允许多少个**不同账号**处于「有未结束占用」
//	   状态。0 = 关闭（默认，行为与旧版逐字节一致）。
//	② AccountRPM：单个账号滚动 60 秒内最多被**授予**多少次占用。
//	   0 = 关闭（默认）。
//
// 两者的共同难点是「占用生命周期」与 entry 解耦：
// 账号可能在请求跑完前被删（detachLocked 会把 entry.inFlight 清零并标记
// detached），但那次请求仍在真实发往上游。所以计数**不能**遍历 byUID 的
// inFlight，必须用这里独立的 UID 引用表，由租约释放路径结清。

// holdActiveLocked 记一个「未结束占用」（持锁）。uid 为空时不计。
func (p *Pool) holdActiveLocked(uid string) {
	if uid == "" {
		return
	}
	if p.activeRef == nil {
		p.activeRef = make(map[string]int, 8)
	}
	p.activeRef[uid]++
}

// releaseActiveLocked 结清一个占用（持锁）。与 entry 是否 detached 无关：
// 租约释放是唯一结清点，删号不会提前释放名额。
func (p *Pool) releaseActiveLocked(uid string) {
	if uid == "" || p.activeRef == nil {
		return
	}
	if n, ok := p.activeRef[uid]; ok {
		if n <= 1 {
			delete(p.activeRef, uid)
			return
		}
		p.activeRef[uid] = n - 1
	}
}

// activeCountLocked 当前处于「有未结束占用」的不同账号数（持锁）。
func (p *Pool) activeCountLocked() int { return len(p.activeRef) }

// activeAdmitLocked 该账号此刻能否被授予新占用（活动账号数闸，持锁）。
//
// 口径（与 codex 讨论定案一致）：
//   - 上限关闭 → 放行；
//   - 该账号**已经在活动集里** → 放行（复用它不会增加不同账号数）；
//   - 否则只有当前活动账号数 < N 才放行。
//
// 注意：这里只判「数量」，不判「是不是同一批固定账号」——先到先得，
// 释放后名额可被任何账号拿到。降 N 时不撤销在途，只是暂停新账号进入。
func (p *Pool) activeAdmitLocked(uid string) bool {
	n := p.lim.MaxActiveAccounts
	if n <= 0 || uid == "" {
		return true
	}
	if _, ok := p.activeRef[uid]; ok {
		return true
	}
	return len(p.activeRef) < n
}

// ── 账号级滚动窗口（AccountRPM）────────────────────────────────────

// rpmWindow 是该账号最近 60 秒内被授予占用的时间戳，按时间升序。
// 用时间戳队列而不是令牌桶：语义是「滚动 60 秒内不超过 N 次」，
// 令牌桶在低频时会把额度存起来允许突发，与「每分钟」这个口径不符。
func (p *Pool) rpmPruneLocked(uid string, now time.Time) []time.Time {
	w := p.rpmWin[uid]
	cut := now.Add(-time.Minute)
	i := 0
	for i < len(w) && !w[i].After(cut) {
		i++
	}
	if i == 0 {
		return w
	}
	w = w[i:]
	if len(w) == 0 {
		delete(p.rpmWin, uid)
		return nil
	}
	p.rpmWin[uid] = w
	return w
}

// rpmAdmitLocked 该账号此刻还能否被授予占用（账号滚动窗口，持锁）。
func (p *Pool) rpmAdmitLocked(uid string, now time.Time) bool {
	lim := p.lim.AccountRPM
	if lim <= 0 || uid == "" {
		return true
	}
	return len(p.rpmPruneLocked(uid, now)) < lim
}

// rpmRecordLocked 记一次「已授予」（持锁）。选中即计数，失败不退款——
// 上游已经收到了这次请求，退款会让实际出站量超过配置值。
func (p *Pool) rpmRecordLocked(uid string, now time.Time) {
	lim := p.lim.AccountRPM
	if lim <= 0 || uid == "" {
		return
	}
	if p.rpmWin == nil {
		p.rpmWin = make(map[string][]time.Time, 8)
	}
	w := p.rpmPruneLocked(uid, now)
	p.rpmWin[uid] = append(w, now)
}

// rpmWaitLocked 账号窗口最早一次到期还要多久（持锁，给排队者定时唤醒用）。
// 没有任何窗口在用 → 0（不需要定时器）。
func (p *Pool) rpmWaitLocked(now time.Time) time.Duration {
	if p.lim.AccountRPM <= 0 || len(p.rpmWin) == 0 {
		return 0
	}
	var best time.Duration
	for uid := range p.rpmWin {
		w := p.rpmPruneLocked(uid, now)
		if len(w) == 0 {
			continue
		}
		// 该账号要能再拿一次，等到「最老的一条滑出 60 秒窗」。
		d := w[0].Add(time.Minute).Sub(now)
		if d < 0 {
			d = 0
		}
		if best == 0 || d < best {
			best = d
		}
	}
	return best
}
