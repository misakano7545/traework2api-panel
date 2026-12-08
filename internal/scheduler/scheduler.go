// Package scheduler 定时任务：每日签到 + token 保活 + 周期余额刷新。
// 签到成功后重新查积分，积分 > 0 的冷却账号自动解冻（只在这一条路径上解冻，见
// RunBalanceRefresh 的说明）。
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
	"traework2api/internal/upstream"
)

// Config 调度器依赖。
//
// 时点集合与开关在 New 时定下（面板改排程要重启，见 RestartFields）：
// 排程是低频且"改错代价大"的配置，做成热生效反而容易让人误判当前生效值。
type Config struct {
	Pool     *pool.Pool
	Upstream *upstream.Client

	CheckinHours   []int // 每日签到时点，默认 [9]
	KeepaliveHours []int // token 保活时点，默认 [3]

	CheckinEnabled   bool // 默认 true
	KeepaliveEnabled bool // 默认 true

	// BalanceRefreshInterval > 0 时按它周期刷余额（0 = 不启动）。
	BalanceRefreshInterval time.Duration

	// CheckinPendingWindow 签到 pending 窗口：0 = 旧行为（到本地次日 00:00）；
	// >0 = now + 该时长。热项：SetCheckinPendingWindow 可在运行中改，不要求重启。
	CheckinPendingWindow time.Duration
}

// 面板签到可辨识的账号状态。
var (
	ErrNotFound = errors.New("account not found")
	ErrDisabled = errors.New("account disabled")
)

// Scheduler 调度器。
type Scheduler struct {
	cfg Config
	mu  sync.RWMutex
	// checkinLock / refreshLock 单飞锁：整点时点、每小时补签 ticker、面板按钮、启动补跑
	// 都可能同时进来。同一账号被两路送进 claim = 秒级二次 claim，而上游原注释说
	// 「秒级内的第二次 claim 会延长限流窗口」——所以同一任务同时只允许一轮。
	checkinLock sync.Mutex
	refreshLock sync.Mutex
	// grantMu / lastGrant 活动领取的日闸：补签扫描每小时都会走到 CheckinUID，
	// 不设闸就是每小时 3 次上游请求/号。按本地日期记，跨天自动放行。
	grantMu   sync.Mutex
	lastGrant map[string]string

	// 账号单飞（方案 D）：整点、补签 ticker、面板按钮、启动补跑四路并发时，
	// 同一账号只允许一路进 CheckinUID。checkinLock 只保证「一轮」串行，
	// 手动单号按钮与轮次之间仍会重叠；秒级二次 claim 会延长上游限流窗口。
	uidMu    sync.Mutex
	uidLocks map[string]*sync.Mutex
	// claimMu/lastClaimAt 全局 claim 节流：即便不同账号，也不背靠背打 claim。
	claimMu     sync.Mutex
	lastClaimAt time.Time

	// nowFn 可注入时钟：pending 窗口这类「到点前后行为不同」的判断要用同一个时刻，
	// 否则测试只能靠真实等待（或把窗口设成毫秒级），验不到真实调度链路。
	// nil = time.Now，生产默认行为逐字节不变。
	nowFn func() time.Time
}

// now 当前时刻（测试可注入；默认 time.Now）。
func (s *Scheduler) now() time.Time {
	s.mu.RLock()
	f := s.nowFn
	s.mu.RUnlock()
	if f != nil {
		return f()
	}
	return time.Now()
}

// SetNowFunc 注入可控时钟（测试用）。传 nil 还原 time.Now。
// 只影响调度器自己取的「现在」，pool 的冷却/闸门仍按各自记录的绝对时刻比较。
func (s *Scheduler) SetNowFunc(f func() time.Time) {
	s.mu.Lock()
	s.nowFn = f
	s.mu.Unlock()
}

// checkinClaimGap 两次 claim 之间的最小全局间隔（变量供测试置 0）。
var checkinClaimGap = 1500 * time.Millisecond

// lockUID 拿该账号的操作锁，返回解锁函数。锁只包住 CheckinUID 全流程，
// 网络调用期间不持 p.mu（pool 的锁都是短临界区）。
func (s *Scheduler) lockUID(uid string) func() {
	s.uidMu.Lock()
	if s.uidLocks == nil {
		s.uidLocks = map[string]*sync.Mutex{}
	}
	m := s.uidLocks[uid]
	if m == nil {
		m = &sync.Mutex{}
		s.uidLocks[uid] = m
	}
	s.uidMu.Unlock()
	m.Lock()
	return m.Unlock
}

// beginClaim 进入全局 claim 节流区，返回结束函数（调用方必须在 claim 返回后调用）。
func (s *Scheduler) beginClaim() func() {
	s.claimMu.Lock()
	if checkinClaimGap > 0 {
		if wait := checkinClaimGap - time.Since(s.lastClaimAt); wait > 0 {
			time.Sleep(wait)
		}
	}
	return func() {
		s.lastClaimAt = time.Now()
		s.claimMu.Unlock()
	}
}

// SetCheckinPendingWindow 热改签到 pending 窗口（0 = 旧行为：本地次日 00:00）。
// 面板 SaveConfig 调用；旧值已经写进 state 的 until 不受影响，只改之后新进的 pending。
func (s *Scheduler) SetCheckinPendingWindow(d time.Duration) {
	if d < 0 {
		d = 0
	}
	s.mu.Lock()
	s.cfg.CheckinPendingWindow = d
	s.mu.Unlock()
}

// pendingUntil 本次 pending 的到期时刻。
//
// 0（缺省）= pool.NextLocalMidnight，逐字节保持旧行为；>0 = now + 窗口。
// 窗口是热项，读的时候拿锁（s.cfg 其余字段仍在 New 时定下）。
func (s *Scheduler) pendingUntil(now time.Time) time.Time {
	s.mu.RLock()
	d := s.cfg.CheckinPendingWindow
	s.mu.RUnlock()
	if d > 0 {
		return now.Add(d)
	}
	return pool.NextLocalMidnight(now)
}

// New 构建。
func New(cfg Config) *Scheduler {
	if len(cfg.CheckinHours) == 0 {
		cfg.CheckinHours = []int{9}
	}
	if len(cfg.KeepaliveHours) == 0 {
		cfg.KeepaliveHours = []int{3}
	}
	return &Scheduler{cfg: cfg, lastGrant: map[string]string{}}
}

// allHours 当前启用的全部触发时点（两个任务都关掉时为空 → 主循环无事可做）。
func (s *Scheduler) allHours() []int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []int
	if s.cfg.CheckinEnabled {
		out = append(out, s.cfg.CheckinHours...)
	}
	if s.cfg.KeepaliveEnabled {
		out = append(out, s.cfg.KeepaliveHours...)
	}
	return out
}

// Status 排程现状：面板显示「下次签到/保活几点」。时点是本地小时，关掉的任务不排。
type Status struct {
	CheckinEnabled     bool   `json:"checkin_enabled"`
	CheckinHours       []int  `json:"checkin_hours"`
	CheckinNext        string `json:"checkin_next,omitempty"` // RFC3339
	KeepaliveEnabled   bool   `json:"keepalive_enabled"`
	KeepaliveHours     []int  `json:"keepalive_hours"`
	KeepaliveNext      string `json:"keepalive_next,omitempty"`
	BalanceIntervalSec int    `json:"balance_interval_sec,omitempty"`
}

// Status 返回当前排程（只读快照）。上次执行不在服务端留痕（日志里有），这里只报下一次。
func (s *Scheduler) Status() Status {
	now := time.Now()
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := Status{
		CheckinEnabled:     s.cfg.CheckinEnabled,
		CheckinHours:       s.cfg.CheckinHours,
		KeepaliveEnabled:   s.cfg.KeepaliveEnabled,
		KeepaliveHours:     s.cfg.KeepaliveHours,
		BalanceIntervalSec: int(s.cfg.BalanceRefreshInterval / time.Second),
	}
	if st.CheckinEnabled {
		if t := nextFire(now, s.cfg.CheckinHours); !t.IsZero() {
			st.CheckinNext = t.Format(time.RFC3339)
		}
	}
	if st.KeepaliveEnabled {
		if t := nextFire(now, s.cfg.KeepaliveHours); !t.IsZero() {
			st.KeepaliveNext = t.Format(time.RFC3339)
		}
	}
	return st
}

// nextFire 返回 now 之后最近的一个整点触发时间；hours 为本地小时（0-23）。
func nextFire(now time.Time, hours []int) time.Time {
	var earliest time.Time
	for _, h := range hours {
		t := time.Date(now.Year(), now.Month(), now.Day(), h, 0, 0, 0, now.Location())
		if !t.After(now) {
			// 日历日 +1（Date 会归一 DST），不是 +24h：春季跳表那天 +24h 会把时点漂到
			// 隔壁小时（3/7 03:00 EST + 24h = 3/8 04:00 EDT），那一档就被静默跳过。
			t = time.Date(now.Year(), now.Month(), now.Day()+1, h, 0, 0, 0, now.Location())
		}
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	return earliest
}

// Run 主循环，阻塞直到 ctx 取消；余额刷新另起一条 ticker（周期与整点无关）。
func (s *Scheduler) Run(ctx context.Context) {
	s.mu.RLock()
	balance := s.cfg.BalanceRefreshInterval
	s.mu.RUnlock()
	if balance > 0 {
		go s.runBalanceLoop(ctx, balance)
	}
	s.mu.RLock()
	checkinOn := s.cfg.CheckinEnabled
	s.mu.RUnlock()
	if checkinOn {
		go s.runCheckinRetryLoop(ctx)
	}
	hours := s.allHours()
	if len(hours) == 0 {
		// 两个任务都关了：没有时点要等，直接躺到退出（别空转 nextFire）。
		<-ctx.Done()
		return
	}
	// 从**计划时点**推进而不是每轮 time.Now()：任务耗时跨过相邻两档时点时，用墙上时间
	// 重算 nextFire 会看到「下一档已经过去」，直接跳到次日，把中间那档静默吞掉。
	next := nextFire(time.Now(), hours)
	for {
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			fired := next
			next = nextFire(fired, hours)
			h := fired.Hour()
			s.mu.RLock()
			doCheckin := s.cfg.CheckinEnabled && contains(s.cfg.CheckinHours, h)
			doKeepalive := s.cfg.KeepaliveEnabled && contains(s.cfg.KeepaliveHours, h)
			s.mu.RUnlock()
			if doCheckin {
				s.RunCheckinNow()
			}
			if doKeepalive {
				s.RunRefreshNow()
			}
		}
	}
}

// checkinRefreshSkew 签到前预刷新窗口：access token 剩不到这么久就先换一张。
const checkinRefreshSkew = 2 * time.Hour

// checkinGap / checkinGapJitter 多账号签到之间的间隔（基准 + 0..jitter 抖动）。
// 上游按设备/时段限流，背靠背连签容易吃到 9074「当前参与用户太多」——star620/TraeTools
// 用的是同一手（账号间 3~6s 随机间隔）。三条号也就多花 ~10s，且这是小时级任务。
// 变量而非常量：测试要把它置 0，不然每条用例白等十几秒。
var checkinGap, checkinGapJitter = 3 * time.Second, 3 * time.Second

// checkinPace 两个账号之间该等多久；<=0 表示不等（测试）。
func checkinPace() time.Duration {
	if checkinGap <= 0 {
		return 0
	}
	d := checkinGap
	if checkinGapJitter > 0 {
		d += time.Duration(rand.Int64N(int64(checkinGapJitter)))
	}
	return d
}

// bumpCheckinDevice 换一套 ug 族设备指纹（9074 限流 / 9095 设备维度已签时用）。
// 失败只记日志：换指纹是补救动作，它失败不该把这次签到的结论改掉。
//
// 方案 D：轮换限频开关打开时先过闸（≤2 次/日、间隔 ≥1 小时、落盘失败当天停），
// 通过才真正换指纹；关闭时行为与旧版完全一致（每次触发都换）。
func (s *Scheduler) bumpCheckinDevice(uid string) {
	if !s.cfg.Pool.CheckinDeviceRotation() {
		// 旧行为（开关缺席）：每次 9074/9095 都立即换，不计数、不限频、不写轮换字段。
		seed, ok, err := s.cfg.Pool.BumpDeviceSeed(uid)
		switch {
		case !ok:
			log.Printf("checkin device bump %s: 账号不在池里", uid)
		case err != nil:
			log.Printf("checkin device bump %s: seed=%d 落盘失败: %v", uid, seed, err)
		default:
			log.Printf("checkin device bump %s: 已换设备指纹 seed=%d", uid, seed)
		}
		return
	}
	now := time.Now()
	okRot, reason := s.cfg.Pool.TryBeginCheckinRotation(uid, now)
	if !okRot {
		log.Printf("checkin device bump %s: 跳过轮换（%s）", uid, reason)
		return
	}
	seed, ok, err := s.cfg.Pool.BumpDeviceSeed(uid)
	if ferr := s.cfg.Pool.FinishCheckinRotation(uid, now, err); ferr != nil {
		log.Printf("checkin device bump %s: 停轮标记落盘失败: %v", uid, ferr)
	}
	switch {
	case !ok:
		log.Printf("checkin device bump %s: 账号不在池里", uid)
	case err != nil:
		log.Printf("checkin device bump %s: seed=%d 落盘失败（今日停轮换）: %v", uid, seed, err)
	default:
		log.Printf("checkin device bump %s: 已换设备指纹 seed=%d", uid, seed)
	}
}

// isSessionDead 上游判定的「凭证失效」（401/1001 家族）：签到路径据此换票重试一次。
func isSessionDead(err error) bool {
	var ue *upstream.Error
	return errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead
}

// checkinRetryInterval 补签扫描间隔。
//
// 上游 claim 的 9074（「当前参与用户太多」）此前误判为纯时段性拥塞；2026-10-02 实测：
// 零星设备头会被系统性拒绝（三天 ~150 次全灭），完整客户端伪装头（headers.go ug 族）
// 修复后一次通过。每小时重扫保留作波动保险。
// 变量而非常量只为测试能把它调小。
var checkinRetryInterval = time.Hour

// checkinRetryDue 补签扫描此刻是否该放行。
//
// 上游签到日切是自然日 00:00，而补签 loop 原本每小时**无条件**扫一遍，于是日切
// 之后的第一次扫描就把签到做掉了（进程 :30 分启动 → 00:30 五个号全部 ok +100）。
// 后果是 checkin_hours 形同虚设：9 点那轮跑过去只能拿到 already checked in，
// 签到包的到期时刻还跟着提前了 8 个半小时（FEFO 下这 100 分更早进入优先消耗）。
// 补签的语义是「计划时点没签上之后的兜底」，不是「提前签」——所以计划时点之前
// 一律不放行。取最早一档：多档配置（如 [9,21]）下过了首档就该补。
func (s *Scheduler) checkinDue(now time.Time) bool {
	s.mu.RLock()
	hours := append([]int(nil), s.cfg.CheckinHours...)
	s.mu.RUnlock()
	if len(hours) == 0 {
		return true // 没配置计划时点 = 不设闸，行为同旧版
	}
	return now.Hour() >= slices.Min(hours)
}

// runCheckinRetryLoop 当天补签：每小时扫一遍，没签上的账号在下一个整点还有机会。
//
// 反复扫是安全的：CheckinUID 先查 status，已签的账号直接跳过（幂等），签到域冷却中的账号
// 也会被 byUrgency 跳过——上游拥塞时不会退化成连打。
// 「进程起来先扫一遍」不在这里做：`catchUpCheckin` 已经负责启动补跑，重复调用会对上游连打两次。
// 只在该签的时段扫：checkinRetryDue 挡掉计划时点之前的轮次，否则上游日切一过
// （00:00）补签就把计划时点抢了，配置里写的几点从此不再生效。
// ponytail: 固定 1 小时。要更密/更疏就把它做成配置项。
func (s *Scheduler) runCheckinRetryLoop(ctx context.Context) {
	t := time.NewTicker(checkinRetryInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if !s.checkinDue(time.Now()) {
				continue
			}
			s.RunCheckinNow()
		}
	}
}

// runBalanceLoop 周期刷新余额；interval 由配置决定（<=0 时调用方不启动）。
func (s *Scheduler) runBalanceLoop(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.RunBalanceRefresh()
		}
	}
}

// entUsageOf 拉一次额度并写进池子，返回**口径感知**的快照。
//
// 用 UserEntUsageDetail 而不是老接口 UserEntUsage：国际版是**美元**计费、积分恒 0
// （2026-10-15 实测 is_dollar_usage_billing=true、basic_usage_limit=1、basic_usage_amount=0.00059），
// 老接口把国际号的额度一律读成 0，面板就显示成「无额度」——那不是上游的真实状态。
func (s *Scheduler) entUsageOf(uid string, a *auth.Auth) (upstream.EntUsage, error) {
	u, err := s.cfg.Upstream.UserEntUsageDetailFast(a) // 走独立 BalanceCli，不被 chat SSE 堵死
	if err != nil {
		return u, err
	}
	s.cfg.Pool.SetBalance(uid, pool.Balance{
		Unit: u.Unit, Remain: u.Remain, Total: u.Total,
		UsedUSD: u.UsedUSD, LimitUSD: u.LimitUSD,
		ExpireCredits: u.ExpireCredits,
	}, u.Expire)
	return u, nil
}

// RunBalanceRefresh 刷新全部账号的积分与到期时间；返回查询失败的账号数。
//
// 与签到的区别：只读余额，不刷 token、**不解冻**。"余额 > 0 就解冻"是签到那一步的语义
// （用户手动签到就是为了解冻），套到周期刷新上会让熔断/降权/计划冷却每 5 分钟被清一次，
// 等于这些机制不存在。
func (s *Scheduler) RunBalanceRefresh() int {
	failed := 0
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled {
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			continue
		}
		if _, err := s.entUsageOf(st.UID, a); err != nil {
			failed++
			continue
		}
	}
	if failed > 0 {
		log.Printf("balance refresh: %d 个账号查询失败", failed)
	}
	return failed
}

func contains(hours []int, h int) bool {
	for _, v := range hours {
		if v == h {
			return true
		}
	}
	return false
}

// RunCheckinNow 立即对所有账号执行签到 + 积分刷新 + 解冻。
// 冷却中的账号也参与（签到就是为了解冻它们）；禁用的跳过。
//
// 返回逐账号结果（面板据此回报「本次 +N 分 / 已签 / 失败原因」）与失败列表（日志与 HTTP 状态码用）。
func (s *Scheduler) RunCheckinNow() ([]CheckinResult, []error) {
	// 单飞：整点、补签 ticker、面板按钮、启动补跑四路并发时只放一轮进来。
	if !s.checkinLock.TryLock() {
		log.Printf("[checkin] 上一轮还在跑，跳过这一轮")
		return nil, nil
	}
	defer s.checkinLock.Unlock()
	results := []CheckinResult{} // 非 nil：面板拿到的是 [] 而不是 null
	var errs []error
	for i, uid := range s.byUrgency() {
		if i > 0 {
			time.Sleep(checkinPace()) // 第一个不等；最后一个签完也不用再等
		}
		res, err := s.CheckinUID(uid)
		results = append(results, res)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", uid, err))
		}
	}
	return results, errs
}

// byUrgency 探一轮余额，按最早到期时间升序返回待签 uid；无到期信息的排最后。
// 探失败不剔除账号（仍要去签，失败原因由 CheckinUID 报出来），只是没有紧迫度信息。
// ponytail: 每账号多一次只读探询换准确排序；号多了改成复用上一轮落盘的 expire。
func (s *Scheduler) byUrgency() []string {
	type row struct {
		uid    string
		expire int64
	}
	rows := make([]row, 0)
	// 一轮只取一次「现在」：跳过判断与 CheckinUID 里的闸门判断用同一时刻，
	// 否则跨过冷却边界时会出现「这一轮跳过、下一轮又立刻进来」的抖动。
	now := s.now()
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled {
			continue
		}
		// 签到域冷却中的账号跳过本轮：上游拥塞时反复重试只会更堵。
		// 双冷却打开时只有「status 与 claim 都被闸住」才跳过——claim 冷却中的号
		// 仍值得查一次 status（claim 可能其实已落账）。
		if s.cfg.Pool.CheckinRoundSkip(st.UID, now) {
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.RefreshTokenValue() == "" {
			continue
		}
		// 国际号没有签到接口（EpCheckin* 在国际域全 404），本就不该进签到队列。
		// 这也是为了避免白发一次探询、并把它排除在「待签」计数之外——真正的兜底在
		// CheckinUID（所有入口都汇到那里），这里挡不住面板单号按钮那条直调路径。
		if a.Realm() == auth.RealmIntl {
			continue
		}
		expire := int64(0)
		if u, err := s.entUsageOf(st.UID, a); err == nil {
			expire = u.Expire
		}
		rows = append(rows, row{uid: st.UID, expire: expire})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i].expire, rows[j].expire
		if a == 0 {
			return false // 无到期信息排最后
		}
		if b == 0 {
			return true
		}
		return a < b
	})
	uids := make([]string, 0, len(rows))
	for _, r := range rows {
		uids = append(uids, r.uid)
	}
	return uids
}

// CheckinResult 单个账号的签到结果，给面板如实回报用：
// 用户签完得知道「本次拿了多少分」，而不是只看到一句「签到完成」。
type CheckinResult struct {
	UID      string `json:"uid"`
	Nickname string `json:"nickname,omitempty"`
	Status   string `json:"status"`            // ok | already | skipped（上游未开）| failed
	Credits  int64  `json:"credits,omitempty"` // 本次到账（仅 ok 非 0，取上游 status 告知的可领额度）
	Reason   string `json:"reason,omitempty"`  // 失败原因原文
	// Grants 本轮活动/权益领取的逐条结论（每天只跑一次，见 grantOnce）。
	// 只报「哪条、什么结果」，不报积分——领取接口没有可信的到账额度。
	Grants string `json:"grants,omitempty"`
}

// grantOnce 每个账号每天领一次活动/权益，返回给人看的一句话结论（空=跳过或没得领）。
// 失败不写日闸：网络/解析问题下一轮还能再试。
func (s *Scheduler) grantOnce(uid string, a *auth.Auth) string {
	day := time.Now().Format("2006-01-02")
	s.grantMu.Lock()
	done := s.lastGrant[uid] == day
	s.grantMu.Unlock()
	if done {
		return ""
	}
	notes, err := s.cfg.Upstream.ClaimActivities(a)
	if err != nil {
		log.Printf("[grant] %s: %v", uid, err)
		return ""
	}
	s.grantMu.Lock()
	s.lastGrant[uid] = day
	s.grantMu.Unlock()
	if len(notes) == 0 {
		return ""
	}
	out := strings.Join(notes, "；")
	log.Printf("[grant] %s: %s", uid, out)
	return out
}

// CheckinUID 签到并按剩余积分解冻单个账号。禁用返回 ErrDisabled。
// 返回的 CheckinResult 说明这次到底发生了什么（含本次拿到的积分），错误路径同样带结果。
func (s *Scheduler) CheckinUID(uid string) (CheckinResult, error) {
	res := CheckinResult{UID: uid}
	st, ok := s.cfg.Pool.Status(uid)
	if !ok {
		return res, ErrNotFound
	}
	res.Nickname = st.Nickname
	if st.Disabled {
		return res, ErrDisabled
	}
	a := s.cfg.Pool.AuthByUID(uid)
	if a == nil || a.RefreshTokenValue() == "" {
		return res, fmt.Errorf("no refresh token")
	}
	// 国际号：没有签到接口（国际域 EpCheckin* 全 404，2026-10-02 实测），按「上游未开」跳过，
	// **不当失败**。守卫放这一处而不是各调用方：签到入口有三个（面板单号按钮直接调、
	// 批量/补签扫描经 byUrgency、启动补跑），放调用方只会漏掉下一个——原先只在 byUrgency
	// 跳过，面板单号按钮就仍回 502「国际版没有签到/积分接口」。
	if a.Realm() == auth.RealmIntl {
		res.Status = "skipped"
		res.Reason = "国际版没有签到接口"
		// 顺手刷一次余额与到期时间（国际版有 v1 额度接口），这一轮不白跑。
		// 走 entUsageOf 才会把美元口径写进去：老接口对国际号恒读成 0 积分。
		if _, err := s.entUsageOf(uid, a); err != nil {
			log.Printf("ent-usage(intl) %s: %v", uid, err)
		}
		return res, nil
	}
	// 账号单飞（方案 D）：同一账号的手动/自动/补跑只放一路进来。checkinLock 只保证
	// 「整轮」串行，面板单号按钮与轮次之间仍会重叠；两路并发 = 秒级二次 claim，
	// 而上游原注释说第二次 claim 会延长限流窗口。锁内只做本账号流程，网络调用
	// 期间**不持 p.mu**（pool 的所有状态锁都是短临界区）。
	unlockUID := s.lockUID(uid)
	defer unlockUID()
	// 一次取「现在」：闸门判断与 pending 到期时刻必须基于同一时刻，否则跨过边界时
	// 会出现「判定未到期、算出来的 until 却已过期」这种自相矛盾的状态。
	now := s.now()
	gate, _ := s.cfg.Pool.CheckinGate(uid, now)
	if gate.Dual {
		// status 闸：上一轮查状态失败/超时，到点前不再打上游。
		if !gate.StatusAllowed(now) {
			res.Status = "deferred"
			res.Reason = "签到状态查询冷却中，下一轮再查"
			log.Printf("checkin %s: status gated until %s", uid, gate.StatusUntil.Format(time.RFC3339))
			return res, nil
		}
		// pending：领取已提交但上游还没确认，只查状态、绝不重复 claim。
		if gate.Pending(now) {
			return s.checkinPendingOnly(uid, a, res)
		}
	}
	// 签到前把 access token 换新的：9 点签到离上一次保活（凌晨 3 点）有段距离，拿一张
	// 已过期的票只会白跑一轮（照 wild-work：2h 内到期就先刷）。刷失败不在这里报错——真有
	// 问题会让下面的 status 调用如实暴露，那条错误信息比「刷新失败」更贴题。
	// 但**真刷了就得落盘**：上游此时已轮换 refreshToken，盘上留旧票的话，进程在下次成功
	// 刷新前重启 → 该号被判 session 失效并自动禁用（要人工重登）。
	if refreshed, err := s.cfg.Upstream.RefreshTokenIfNeeded(a, checkinRefreshSkew); err != nil {
		log.Printf("checkin refresh %s: %v", uid, err)
	} else if refreshed {
		if serr := a.SaveAtomic(); serr != nil {
			log.Printf("checkin refresh %s: 新票落盘失败: %v", uid, serr)
		}
	}
	checkedIn, reward, enable, serr := s.cfg.Upstream.CheckinStatus(a)
	// token 被别处轮换/提前吊销 → status 报 session 失效：换一张新票再查一次，别把
	// 「票过期」记成签到失败（这条只重试一次，重试前必须真的换到了新票）。
	if isSessionDead(serr) {
		if rerr := s.cfg.Upstream.RefreshToken(a); rerr != nil {
			log.Printf("checkin token refresh %s: %v", uid, rerr)
		} else {
			// RefreshToken 一定轮换了票，同样必须落盘（理由同上）。
			if serr := a.SaveAtomic(); serr != nil {
				log.Printf("checkin token refresh %s: 新票落盘失败: %v", uid, serr)
			}
			if checkedIn, reward, enable, serr = s.cfg.Upstream.CheckinStatus(a); serr == nil {
				log.Printf("checkin status %s: status ok after token refresh", uid)
			}
		}
	}
	var checkinErr error
	statusErr := false // 失败是否落在 status 域（决定收尾记哪个闸）
	switch {
	case serr != nil:
		checkinErr = serr
		statusErr = true
		if gate.Dual {
			s.cfg.Pool.CooldownCheckinStatus(uid, checkinStatusCooldownOf(serr))
		}
		log.Printf("checkin status %s: %v", uid, serr)
	case checkedIn:
		res.Status = "already"
		log.Printf("checkin %s: already checked in", uid)
	case !enable:
		// 上游把签到关了这个账号（enable=false）：什么都没做，如实报出来。
		res.Status = "skipped"
		log.Printf("checkin %s: upstream disabled (enable=false)", uid)
	default:
		// claim 闸放在 status 之后：9074 只冷 claim，下一轮仍要先查 status——
		// claim 可能其实已落账，status 才是唯一权威。
		claimDeferred := false
		if gate.Dual && !gate.ClaimAllowed(now) {
			res.Status = "deferred"
			res.Reason = "领取冷却中，下一轮再试：" + gate.ClaimWaitReason(now)
			log.Printf("checkin %s: claim gated (%s)", uid, res.Reason)
			claimDeferred = true
		}
		var claimErr error
		if !claimDeferred {
			if gate.Dual {
				// 双冷却下：claim 全局节流 + 不做传输层秒级重试（超时/断流先冷 claim，
				// 下一轮查 status 定论）。
				release := s.beginClaim()
				claimErr = s.cfg.Upstream.CheckinClaim(a)
				release()
			} else {
				// 开关关闭：严格沿用旧路径（无全局节流、网络错误重试一次）。
				claimErr = s.claimWithRetry(a)
			}
		}
		switch {
		case claimDeferred:
			// claim 被闸住：本次只回报 status 结论，不进复核、不重 claim。
		case claimErr == nil:
			// 交给下面的复核判定
		case errors.Is(claimErr, upstream.ErrCheckinAlready):
			// 9095「今日已签到」**不能**当「本账号已签」：上游这条信息是**设备维度**的，
			// 同一台设备可能已经替另一个账号签过（Trae2api-cn 原注释：只有 status 能定论）。
			// 不换设备的话下一轮还会回 9095——所以顺手换一套指纹，再由复核给结论。
			s.bumpCheckinDevice(uid)
			log.Printf("checkin %s: claim 9095（设备维度已签）→ 换设备指纹，以 status 复核", uid)
		default:
			checkinErr = claimErr
			log.Printf("checkin claim %s: %v", uid, claimErr)
			// 9074「当前参与用户太多」同样是设备维度限流：换一套指纹让**下一轮**脱开旧标记。
			// 这里刻意不立刻重试——上游原注释说秒级内第二次 claim 会延长限流窗口
			// （Trae2api-cn trae_client.py），补签扫描/手动点击自然带新身份再试。
			if upstream.IsCheckinRateLimited(claimErr) {
				s.bumpCheckinDevice(uid)
			}
		}
		// 复核（claim 成功与 9095 两条路径都要走）：只有 status 说 checked_in 才算签上。
		// claim 回 code 0 不等于真签上（上游偶发只回执不落账）；9095 更是设备维度信息。
		// claim 被闸住时没有新的 claim 可复核，直接用上面 status 的结论收口。
		if checkinErr == nil && !claimDeferred {
			verified, _, _, verr := s.cfg.Upstream.CheckinStatus(a)
			switch {
			case verr != nil:
				statusErr = true
				if gate.Dual {
					s.cfg.Pool.CooldownCheckinStatus(uid, checkinStatusCooldownOf(verr))
					// 复核没结论时 claim 可能已落账：先冷 claim，别马上重领。
					s.cfg.Pool.CooldownCheckinClaim(uid, 5*time.Minute, "复核未完成，暂缓重领")
				}
				checkinErr = fmt.Errorf("签到复核失败：%w", verr)
				log.Printf("checkin verify %s: %v", uid, verr)
			case !verified:
				if gate.Dual {
					// 复核未翻转：进入 pending，到期前只查状态、不重复 claim。
					until := s.pendingUntil(now)
					s.cfg.Pool.MarkCheckinPending(uid, until,
						"复核未通过：上游仍报未签到")
					res.Status = "pending"
					res.Reason = "已提交领取，等待上游状态翻转（到期前只查状态，不重复领取）"
					log.Printf("checkin verify %s: still false → pending until %s", uid,
						until.Format(time.RFC3339))
				} else {
					checkinErr = &upstream.BusinessError{Message: "签到复核未通过：上游仍报未签到"}
					log.Printf("checkin verify %s: status still checked_in=false", uid)
				}
			default:
				res.Status, res.Credits = "ok", reward
				log.Printf("checkin %s: ok +%d", uid, reward)
			}
		}
	}
	if res.Status == "" {
		res.Status = "failed"
	}
	if checkinErr != nil {
		res.Reason = checkinErr.Error()
	}
	// 活动/权益领取：签到判定之后顺手做（每天一次）。只在签上了/今天已签时做——
	// 签到失败说明上游这会儿不好用（多半是 9074 拥塞），再打三条领取接口只会更堵。
	if checkinErr == nil && (res.Status == "ok" || res.Status == "already") {
		res.Grants = s.grantOnce(uid, a)
	}
	u, err := s.entUsageOf(uid, a)
	if err != nil {
		log.Printf("ent-usage %s: %v", uid, err)
		return res, err
	}
	// 先落余额与到期时间（签到后的新值），再谈解冻/冷却。
	// 「签到解冻」（ReenableIfCredits 在 remain>0 时清网关冷却）**只在成功路径上做**：
	// 失败路径也调它，等于一次失败签到顺手把 12h 计划冷却冲掉。它不碰签到域冷却，
	// 所以下面那条路径不会把签到冷却冲掉。
	//
	// 这里传积分口径的 u.Remain：签到只存在于国内路径（国际版在本函数开头就 return 了），
	// 所以拿到的必然是积分口径，美元号的 0 不会走进来。
	if checkinErr == nil {
		if res.Status == "ok" || res.Status == "already" {
			s.cfg.Pool.ReenableIfCredits(uid, u.Remain)
			s.cfg.Pool.ClearCheckinCooldown(uid)
			s.cfg.Pool.ClearCheckinGate(uid)
		}
		return res, nil
	}
	// 签到失败：双冷却打开时按失败域落闸（status 域已在上面记过；其余记 claim），
	// 关闭时维持旧的整轮签到域冷却。只挡签到轮次，不进网关选号。
	if gate.Dual {
		if !statusErr {
			if d := checkinCooldownOf(checkinErr); d > 0 {
				s.cfg.Pool.CooldownCheckinClaim(uid, d, checkinErr.Error())
			}
		}
	} else if d, ok := checkinCooldown(checkinErr); ok {
		s.cfg.Pool.CooldownCheckin(uid, d, checkinErr.Error())
	}
	return res, checkinErr
}

// checkinPendingOnly pending 阶段只查状态：领取已提交（或收到 9095）但复核未翻转，
// 到期前绝不重复 claim；status 翻成 checked_in=true 就收口并清闸。
func (s *Scheduler) checkinPendingOnly(uid string, a *auth.Auth, res CheckinResult) (CheckinResult, error) {
	verified, reward, _, verr := s.cfg.Upstream.CheckinStatus(a)
	// pending 路径不走主流程前面的 token 预刷新，这里补一次 session 失效重试：
	// 票被别处轮换/提前吊销时，别让「票过期」把 pending 卡到下一个保活时点。
	if isSessionDead(verr) {
		if rerr := s.cfg.Upstream.RefreshToken(a); rerr != nil {
			log.Printf("checkin pending token refresh %s: %v", uid, rerr)
		} else {
			if serr := a.SaveAtomic(); serr != nil {
				log.Printf("checkin pending token refresh %s: 新票落盘失败: %v", uid, serr)
			}
			verified, reward, _, verr = s.cfg.Upstream.CheckinStatus(a)
		}
	}
	switch {
	case verr != nil:
		s.cfg.Pool.CooldownCheckinStatus(uid, checkinStatusCooldownOf(verr))
		res.Status, res.Reason = "failed", verr.Error()
		log.Printf("checkin pending %s: status %v", uid, verr)
		return res, verr
	case verified:
		res.Status, res.Credits = "ok", reward
		res.Grants = s.grantOnce(uid, a)
		s.cfg.Pool.ClearCheckinGate(uid)
		s.cfg.Pool.ClearCheckinCooldown(uid)
		log.Printf("checkin pending %s: status flipped checked_in=true", uid)
	default:
		res.Status = "pending"
		res.Reason = "等待上游状态翻转（不重复领取）"
		log.Printf("checkin pending %s: status still checked_in=false", uid)
	}
	u, err := s.entUsageOf(uid, a)
	if err != nil {
		log.Printf("ent-usage %s: %v", uid, err)
		return res, err
	}
	if res.Status == "ok" {
		s.cfg.Pool.ReenableIfCredits(uid, u.Remain)
	}
	return res, nil
}

// checkinCooldownOf 任意签到错误 → claim 闸时长。旧 checkinCooldown 只认
// BusinessError；网络超时/断流同样不该立刻重 claim（上游可能已经受理）。
func checkinCooldownOf(err error) time.Duration {
	if d, ok := checkinCooldown(err); ok {
		return d
	}
	if isNetworkError(err) {
		return 5 * time.Minute
	}
	return 0
}

// checkinStatusCooldownOf status 域失败 → status 闸时长，最短 1 分钟。
func checkinStatusCooldownOf(err error) time.Duration {
	if d := checkinCooldownOf(err); d > 0 {
		return d
	}
	return time.Minute
}

// checkinCooldown 按签到失败类型决定冷却时长。
// 业务失败（HTTP 200 + 非 0 业务码）不会因重试而改变，短冷却只为不再连打上游；
// plan 权益不足要等很久，给长冷却。
func checkinCooldown(err error) (time.Duration, bool) {
	var be *upstream.BusinessError
	if errors.As(err, &be) {
		if be.Code == 1005 {
			return 12 * time.Hour, true
		}
		return 5 * time.Minute, true
	}
	var ue *upstream.Error
	if errors.As(err, &ue) && ue.Kind == upstream.ErrSoftRate {
		return time.Minute, true
	}
	return 0, false
}

// claimWithRetry 只在网络层失败时重试一次。
// 业务失败与 HTTP 错误不会因重试而改变，重试只会成倍增加上游请求、触发风控。
func (s *Scheduler) claimWithRetry(a *auth.Auth) error {
	err := s.cfg.Upstream.CheckinClaim(a)
	if err == nil || !isNetworkError(err) {
		return err
	}
	time.Sleep(time.Second)
	return s.cfg.Upstream.CheckinClaim(a)
}

// isNetworkError 判断是否传输层失败：http.Client 会把传输错误包成 *url.Error，
// 而 HTTP 4xx/5xx 与业务失败走的是 *upstream.Error / *upstream.BusinessError。
func isNetworkError(err error) bool {
	var uerr *url.Error
	return errors.As(err, &uerr)
}

// CatchUp 启动补跑：已过当天最早的签到时点就补签一次。
// 排程定在 9 点而进程 10 点才起来是常态，不补跑等于当天整天不签。
//
// 不记台账：CheckinUID 先探上游状态，已签到不会重复 claim，
// 代价是进程当天反复重启时会多几次只读探询。
func (s *Scheduler) CatchUp() {
	s.mu.RLock()
	enabled := s.cfg.CheckinEnabled
	hours := append([]int(nil), s.cfg.CheckinHours...)
	s.mu.RUnlock()
	if !enabled || len(hours) == 0 {
		return
	}
	if !s.checkinDue(time.Now()) {
		return
	}
	log.Printf("checkin catch-up: 已过 %d 点签到小时，补跑一轮", slices.Min(hours))
	if _, errs := s.RunCheckinNow(); len(errs) != 0 {
		log.Printf("checkin catch-up: %d 个账号失败", len(errs))
	}
}

// RunRefreshNow 立即对所有账号刷新 token（保活：不看剩余有效期，每天无条件刷一遍）。
//
// 为什么不按 RefreshSkew 只刷快过期的：access token 活 14 天，按「过期前 24h」刷等于
// refresh token 链十天半个月没人碰；上游一旦让它过期就只能重登（掉线）。
// session 失效不立刻杀号：连续 SessionDeadThreshold 次才禁用，成功即清零。
func (s *Scheduler) RunRefreshNow() {
	// 单飞：与签到同理，保活不该被两路同时跑（同一账号两次 ExchangeToken 会互相轮换掉票）。
	if !s.refreshLock.TryLock() {
		log.Printf("[keepalive] 上一轮还在跑，跳过这一轮")
		return
	}
	defer s.refreshLock.Unlock()
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled {
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.RefreshTokenValue() == "" {
			continue
		}
		if err := s.cfg.Upstream.RefreshToken(a); err != nil {
			log.Printf("refresh %s: %v", st.UID, err)
			var ue *upstream.Error
			if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead {
				if s.cfg.Pool.NoteSessionDead(st.UID) {
					log.Printf("refresh %s: 连续 %d 次 session 失效 — 禁用", st.UID, pool.SessionDeadThreshold())
				}
			}
			continue
		}
		s.cfg.Pool.ClearSessionDead(st.UID)
		if err := a.SaveAtomic(); err != nil {
			log.Printf("refresh %s save: %v", st.UID, err)
		}
	}
}
