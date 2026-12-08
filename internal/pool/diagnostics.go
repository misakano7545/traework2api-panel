package pool

import (
	"sort"
	"strings"
	"time"
)

// 账号诊断快照（方案 B 第三段，2026-12-08）。
//
// 背景：三族退避阶梯（breaker/degrade/soft）此前只在 overview 的 fail_ladders 里
// 以「键 → count/streak」的形式铺在每一行上——首屏每行都渲染档位既吵又没用：
// 档位/到期时间只在「判断何时恢复、要不要手动处理」时才需要看。
//
// 所以这里改成**按账号按需读取**：面板行上一个「诊断」按钮 → 一次 GET →
// 把三族阶梯、模型级冷却、选号表摘要、签到三闸摊开给运维看。
//
// 铁律：本文件只有读路径。任何方法都不得改冷却、不得触发上游刷新、不得落盘——
// 诊断是观察动作，看到它本身不该改变被观察的系统。
//
// 阶梯条目族名约定：
//
//	family=breaker / degrade / soft，模型软限流额外带 model 字段（soft:<model>）。
//	until 为**该族自己**最近一次出池的到期时刻（不是账号级 until——账号级取 max，
//	长冷却会把短冷却盖住，按族看才能回答「这一族什么时候恢复」）。

// LadderDiagnostic 单族阶梯的诊断视图。
type LadderDiagnostic struct {
	Family string `json:"family"`
	// Model 只对 soft 族有意义：模型软限流按「账号×模型」各记一份。
	Model string `json:"model,omitempty"`
	// Tier 已出池次数（1 = base 档）。0 表示还在攒失败、没到阈值。
	Tier int `json:"tier"`
	// Count 距上次出池的失败数（未达阈值时前端可显示 2/3）。
	Count    int       `json:"count"`
	LastFail time.Time `json:"last_fail,omitempty"`
	// Until 该族冷却到期时刻。零值 = 该族当前没有冷却（可能仍在攒失败）。
	Until  time.Time `json:"until,omitempty"`
	Reason string    `json:"reason,omitempty"`
}

// CheckinLegDiagnostic 签到单条链路（claim / status / pending）的闸。
type CheckinLegDiagnostic struct {
	Until  time.Time `json:"until,omitempty"`
	Reason string    `json:"reason,omitempty"`
}

// CheckinDiagnostic 签到三闸：claim（领取）/ status（复核查询）/ pending（等复核翻转）。
type CheckinDiagnostic struct {
	Claim   CheckinLegDiagnostic `json:"claim"`
	Status  CheckinLegDiagnostic `json:"status"`
	Pending CheckinLegDiagnostic `json:"pending"`
	// Cooling 三条链路里任一仍在冷却窗口内（与 Status.CheckinCooling 同口径的近似：
	// 只看这三个 until，不含旧的 plan 级 coolUntil）。
	Cooling bool `json:"cooling"`
}

// SelectionDiagnostic 选号管线摘要（任务书契约：扁平四字段）。
//
// ManualWeight 是运维配置的人工权重；WindowCount/UnderService/EMA 取 manual 表——
// 因为「人工权重到底生效了没」是诊断时最常问的，而 manual 表正是它的生效位置。
// 三张表的完整明细另外放在 Layers 里，供需要区分 manual/expiry/remaining 时下钻。
type SelectionDiagnostic struct {
	ManualWeight float64 `json:"manual_weight"`
	WindowCount  int     `json:"window_count"`
	UnderService float64 `json:"under_service"`
	EMA          float64 `json:"ema"`
	// PipelineOn 选号管线是否开启。关闭时上面四个字段恒为 0（不是「权重被清零」）。
	PipelineOn bool `json:"pipeline_on"`
	// Layers 三张表原样明细（manual/expiry/remaining），排查「是哪一层在压它」时用。
	Layers SelectionSnapshot `json:"layers"`
}

// AccountCoolDiagnostic 账号级冷却（entry.until），**不是阶梯表的派生值**。
//
// 为什么必须单列：账号级 e.until 有三条路径根本不写阶梯表——
//
//	① fail_ladder=false（代码注释里的升级后默认）时，NoteError/NoteDegrade/CooldownSoft
//	   走旧实现，只写 e.until，failLadders 恒空；
//	② CooldownPlan（1005 权益不足，默认 12h）只走 cooldownLocked；
//	③ NoteSuccess 清空 failLadders 但**不清** e.until——成功一次后号仍被 Pick 挡在
//	   未来时刻，阶梯表却已经空了。
//
// 只读阶梯表会把这三条路径全显示成「无冷却」，等于把「读不到」误报成「没有」。
// cooling 用服务端 now 与 until 比出来：过期残留的 until 必须显示「已到期」而不是「冷却中」。
type AccountCoolDiagnostic struct {
	Until   time.Time `json:"until,omitempty"`
	Reason  string    `json:"reason,omitempty"`
	Cooling bool      `json:"cooling"`
}

// AccountDiagnostics 单账号诊断快照。
//
// fail_ladders 永远是数组（无数据时是 []，不是 null）：前端据此区分
// 「接口成功但确实没有冷却」和「接口失败/没这个号」。
type AccountDiagnostics struct {
	UID         string                `json:"uid"`
	AccountCool AccountCoolDiagnostic `json:"account_cool"`
	FailLadders []LadderDiagnostic    `json:"fail_ladders"`
	ModelCool   map[string]time.Time  `json:"model_cool"`
	Selection   SelectionDiagnostic   `json:"selection"`
	Checkin     CheckinDiagnostic     `json:"checkin"`
	// Now 服务端当前时刻。前端按它算倒计时，避免客户端时钟偏差把
	// 「还剩 3 分钟」显示成「已到期」。
	Now time.Time `json:"now"`
}

// Diagnostics 取单账号的诊断快照。第二个返回值 false = 池里没有这个 uid
// （调用方回 404；这跟「有账号但没数据」是两回事）。
//
// 只读：全程 RLock，不调 saveLocked、不碰上游。
func (p *Pool) Diagnostics(uid string) (AccountDiagnostics, bool) {
	p.mu.RLock()
	e, ok := p.byUID[uid]
	if !ok {
		p.mu.RUnlock()
		return AccountDiagnostics{}, false
	}
	now := p.now()
	// 账号级冷却：必须在锁内读（ApplyLimits/Pick/NoteSuccess 都持写锁改这些字段）。
	accountCool := AccountCoolDiagnostic{
		Until:   e.until,
		Reason:  e.reason,
		Cooling: now.Before(e.until),
	}
	ladders := diagnosticsLadders(e.failLadders)
	modelCool := liveModelCool(e.modelCool, now)
	checkin := CheckinDiagnostic{
		Claim:   CheckinLegDiagnostic{Until: e.claimUntil, Reason: e.claimReason},
		Status:  CheckinLegDiagnostic{Until: e.statusUntil},
		Pending: CheckinLegDiagnostic{Until: e.pendingUntil, Reason: e.pendingReason},
	}
	checkin.Cooling = now.Before(e.claimUntil) || now.Before(e.statusUntil) || now.Before(e.pendingUntil)
	// P2-D：这个字段以前在锁外读。ApplyLimits 是持锁整结构体写入，锁外读即数据竞争。
	pipelineOn := p.lim.SelectionPipeline
	p.mu.RUnlock()

	// SelectionSnapshot 自己会拿 RLock：必须在上面释放之后再调，否则
	// 「读锁里再读锁」在有人等写锁时会互相卡住（RWMutex 不保证递归读安全）。
	sel := p.SelectionSnapshot(uid)
	selDiag := SelectionDiagnostic{
		ManualWeight: sel.Manual.Weight,
		WindowCount:  sel.Manual.WindowCount,
		UnderService: sel.Manual.UnderService,
		EMA:          sel.Manual.EMA,
		PipelineOn:   pipelineOn,
		Layers:       sel,
	}

	if modelCool == nil {
		// 空 map 会序列化成 {}，比 null 更好读；契约上也更好判断「字段存在但为空」。
		modelCool = map[string]time.Time{}
	}
	return AccountDiagnostics{
		UID:         uid,
		AccountCool: accountCool,
		FailLadders: ladders,
		ModelCool:   modelCool,
		Selection:   selDiag,
		Checkin:     checkin,
		Now:         now,
	}, true
}

// diagnosticsLadders 把内部阶梯表摊平成按 until 升序的数组。
//
// 排序规则：有冷却的在前（until 升序，最快恢复的排最上），没冷却的（until 零值，
// 还在攒失败）排在最后、同组内按族名稳定排序。零值时间若按字面参与升序会排到
// 最前面，把「马上要恢复的」挤到下面去，那不是排障想要的第一眼。
func diagnosticsLadders(m map[string]*failLadder) []LadderDiagnostic {
	out := make([]LadderDiagnostic, 0, len(m))
	for key, l := range m {
		if l == nil {
			continue
		}
		d := LadderDiagnostic{
			Family:   key,
			Tier:     l.Streak,
			Count:    l.Count,
			LastFail: l.LastFail,
			Until:    l.Until,
			Reason:   l.Reason,
		}
		if strings.HasPrefix(key, ladderSoft+":") {
			d.Family = ladderSoft
			d.Model = strings.TrimPrefix(key, ladderSoft+":")
		}
		out = append(out, d)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].Until, out[j].Until
		if a.IsZero() != b.IsZero() {
			return b.IsZero() // 有 until 的排前面
		}
		if !a.Equal(b) {
			return a.Before(b)
		}
		if out[i].Family != out[j].Family {
			return out[i].Family < out[j].Family
		}
		return out[i].Model < out[j].Model
	})
	return out
}
