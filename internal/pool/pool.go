// Package pool 账号池：内存索引 + 冷却/禁用/在途状态机 + state.json 持久化。
//
// 挑选策略（PickExcluding）：在 healthy 且未达在途上限的账号里**加权随机抽签**——
//   - 权重 = 1.0 基线 + 积分/最高分×10 + 闲置加成（后者封顶 idle_weight_max）；
//   - 快过期优先：若存在"到期时间在 expiring_soon 窗口内"的账号，只在它们之间选；
//   - 防撞号：minPickGap 内刚被选中的号不进抽签池，全被选过则退到 LRU（usedSeq 最小）。
//
// 抽签而不是取最大：取最大是确定性的，积分最高的号会独占全部流量（见 drawLocked 注释）。
//
// 两个入口，差别只在"是否占用在途名额"：PickExcluding 占（对话路径，调用方负责 Release），
// PeekExcluding 不占（只读探询）。
//
// 失败分两类，冷却策略不同（都不叠加：取更长者）：
//   - 罚号失败（429/5xx/传输层）→ 熔断：连败达 breaker_threshold 出池，反复触发指数退避到 max；
//   - 不罚号失败（4xx 参数/404 等）→ 降权：连败达 degrade_threshold 临时出池，时长固定。
package pool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math/rand/v2"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/safefile"
)

// CoolKind 冷却类型。
type CoolKind int

const (
	CoolPlan CoolKind = iota // 1005 plan 权益不足 → 12h 长冷却
	CoolSoft                 // 429/404 → 60s 短冷却（404 不累计 errCount）
	CoolErr                  // 连续错误 → 10m 中冷却
)

func (k CoolKind) String() string {
	switch k {
	case CoolPlan:
		return "plan_limit"
	case CoolSoft:
		return "soft_rate"
	case CoolErr:
		return "error_threshold"
	}
	return "unknown"
}

// Status 单个账号对外暴露的状态（脱敏，不含 token）。
type Status struct {
	UID      string `json:"uid"`
	Nickname string `json:"nickname,omitempty"`
	// Realm 账号地区（cn / intl）：国际版账号没有签到接口、只能做国际版模型。
	Realm   string `json:"realm,omitempty"`
	Credits int64  `json:"credits"`
	// CreditsTotal 上游给的积分总额（各包 credits_limit 之和），只作分母：
	// 「积分」列显示 剩余/总额。0 表示还没查到过，界面只显示剩余。
	CreditsTotal int64 `json:"credits_total,omitempty"`
	Expire       int64 `json:"expire,omitempty"` // 最早到期时间（Unix 秒），0 表示无到期信息
	// ExpireCredits 在 Expire 那天真正会作废的积分（不是账号总余额）。多包账号两者
	// 差很多：总余额 4334 分里只有 126 分当天到期时，面板若拿总余额当「该日到期」，
	// 会误导成「今天必须烧完 4334 分」。0 = 无数据，前端回退到 credits。
	ExpireCredits int64     `json:"expire_credits,omitempty"`
	Cooling       bool      `json:"cooling"`
	Until         time.Time `json:"until,omitempty"`
	Reason        string    `json:"reason,omitempty"`
	Disabled      bool      `json:"disabled"`
	// Paused 暂停选号：不参与 Pick，签到等运维照常。面板「暂停选号」按钮写它。
	Paused   bool `json:"paused,omitempty"`
	ErrCount int  `json:"err_count,omitempty"`     // 熔断连败计数
	Degraded int  `json:"degrade_count,omitempty"` // 降权连败计数
	InFlight int  `json:"in_flight,omitempty"`     // 当前在途请求数
	// SessionDeadFails 连续 401/会话失效计数（离禁用还差几次）。
	SessionDeadFails int `json:"session_dead_fails"`
	// AuthState 机器可读认证状态：ok / session_dead / reauth / restricted / disabled。
	// 与 reason 文案解耦，监控/告警不再靠字符串匹配（面板仍保留 reason 原文）。
	AuthState string `json:"auth_state"`
	// AccessExpires access token 到期时刻（Unix 秒，0 = 未知）。
	AccessExpires int64 `json:"access_expires,omitempty"`

	// 额度口径：上游两份计费体系字段不同名也不可换算（见 upstream.entUsagePack）。
	//   CreditUnit="credit"（国内，默认）：看 Credits/CreditsTotal
	//   CreditUnit="usd"（国际按量计费）：看 UsedUSD/LimitUSD —— Credits 恒 0
	// 不填 CreditUnit 时前端按 credit 处理，老数据零回归。
	CreditUnit string  `json:"credit_unit,omitempty"`
	UsedUSD    float64 `json:"used_usd,omitempty"`
	LimitUSD   float64 `json:"limit_usd,omitempty"`

	// 签到域冷却：只挡自动签到轮次，不参与 healthy()/选号。
	// 签到接口拥塞（9074）不代表对话额度不可用，两者不能混。
	//
	// 双冷却开关打开后，这里是 claim/status 两条链路冷却的并集（见下方字段）；
	// CheckinReason 取生效中那条的水位原因。窗口内自动扫描跳过该号。
	CheckinCooling bool      `json:"checkin_cooling,omitempty"`
	CheckinUntil   time.Time `json:"checkin_until,omitempty"`
	CheckinReason  string    `json:"checkin_reason,omitempty"`

	// ── 签到双冷却（方案 D，2026-12-07）──────────────────────────────
	// claim 与 status 是两条独立的上游链路：9074 只说明 claim 拥塞（status 照常
	// 可读），status 限流也不该拦住下一轮 claim。分开记，面板能看出卡在哪一段。
	ClaimCooling  bool      `json:"claim_cooling,omitempty"`
	ClaimUntil    time.Time `json:"claim_until,omitempty"`
	ClaimReason   string    `json:"claim_reason,omitempty"`
	StatusCooling bool      `json:"status_cooling,omitempty"`
	StatusUntil   time.Time `json:"status_until,omitempty"`
	StatusReason  string    `json:"status_reason,omitempty"`
	// PendingCheckin 是「claim 已回执、status 复核还没翻转」的等待窗截止时刻。
	// 窗口内只查状态，不重发 claim；窗口不是冷却，自动轮次照常扫它。
	PendingCheckin time.Time `json:"pending_checkin,omitempty"`
	PendingReason  string    `json:"pending_checkin_reason,omitempty"`

	// 签到双冷却/轮换快照（方案 D）：开关关闭时这三个 Until 均为零值。
	CheckinClaimUntil   time.Time `json:"checkin_claim_until,omitempty"`
	CheckinStatusUntil  time.Time `json:"checkin_status_until,omitempty"`
	CheckinPendingUntil time.Time `json:"checkin_pending_until,omitempty"`
	CheckinRotateCount  int       `json:"checkin_rotate_count,omitempty"`
	CheckinLastRotate   time.Time `json:"checkin_last_rotate,omitempty"`

	// ModelCoolUntil 该号在**模型维度**上还冷却到什么时候（G12，2026-12-07）。
	// 模型级 429 冷却此前只在池内部生效、面板完全看不见：运维看到「这个号有积分
	// 但请求全落到别的号」，无从判断是冷却还是调度偏心。键是上游模型名。
	// 只列未过期的项，避免长期堆积历史残留。
	ModelCoolUntil map[string]time.Time `json:"model_cool_until,omitempty"`

	// FailLadders 三族退避阶梯快照（方案 B，2026-12-07）。键：breaker/degrade/
	// soft/soft:<model>。开关关闭时为空。面板/诊断据此看「现在是几档、多久前失败的」。
	FailLadders map[string]LadderStatus `json:"fail_ladders,omitempty"`
}

// LadderStatus 单个族的阶梯档位（只读快照）。
type LadderStatus struct {
	Count    int       `json:"count"`
	Streak   int       `json:"streak"`
	LastFail time.Time `json:"last_fail,omitempty"`
}

type entry struct {
	a       *auth.Auth
	credits int64
	// expireCredits 在 expire 那天真正作废的积分（与 expire 同源维护）。
	expireCredits int64
	// creditsTotal 是上游总额（分母），只由余额查询路径写；见 SetCredits。
	creditsTotal int64
	expire       int64
	// 额度口径（见 Status.CreditUnit）：unit 为 upstream.UnitUSD 时用美元那两个字段，
	// credits 恒 0。三个字段同属「余额快照」，只由 SetBalance 一起写。
	unit     string
	usedUSD  float64
	limitUSD float64
	// 签到域冷却，与网关冷却（until/reason）分开：前者只挡签到轮次。
	coolUntil  time.Time
	coolReason string
	// ── 签到 claim/status 双冷却（方案 D，2026-12-07）──────────────
	// claimUntil 只挡「领取」这一步；statusUntil 只挡「查状态」这一步。
	// 上游 9074 是 claim 维度限流，status 照样能查——合成一个冷却会让本可以
	// 用 status 定论的账号整轮消失（这正是旧实现的问题）。
	claimUntil    time.Time
	claimReason   string
	statusUntil   time.Time
	pendingUntil  time.Time
	pendingReason string
	// 设备轮换限频（方案 D）：按本地日计数 + 最小间隔 + 落盘失败当天停轮换。
	rotateDay       string
	rotateCount     int
	lastRotate      time.Time
	rotateHaltUntil time.Time
	disabled        bool
	// paused 暂停选号（人工）：不参与 Pick，但签到/保活/余额刷新/领权益照常。
	// 与 disabled（全下线，调度器也不碰）是两个语义层级，勿合并。
	paused   bool
	reason   string
	until    time.Time
	errCount int // 熔断计数（连败达阈出池）
	// degradeCount 降权计数（不罚号失败）；breakerStreak 熔断已触发次数，用于指数退避。
	degradeCount  int
	breakerStreak int
	softStreak    int // 软限流退避档位（429/404）
	// sessionDeadFails 连续 session 失效计数（持久化：重启不该给故障号免费重试）。
	// 上游偶发 401 不代表号真死，连续 sessionDeadThreshold 次才禁用，见 NoteSessionDead。
	sessionDeadFails int
	// 在途请求数（不持久化：重启即在途归零，没有需要恢复的在途请求）。
	inFlight int
	// modelInFlight 每个模型的在途数（不持久化）。键是上游解析后的模型名
	// （config_name），空模型名不记账（显式取号/健康检查这类没有模型维度）。
	modelInFlight map[string]int
	// modelOrder 带模型占用的先后顺序，**只为 legacy Release(uid) 服务**：
	// 那个接口拿不到模型名，只能按 FIFO 认领一个待回退的模型。
	// 不能改用「最近一次占用」兜底——同号并发跑 m1/m2 时最近的那个被覆盖，
	// 会去减另一个模型的计数（模型闸被悄悄放开，或该模型名额永久泄漏）。
	// 生产路径 ReleaseLease 始终显式带模型，不依赖这里。
	modelOrder []string
	// detached 已被移出池（SyncToDir 剔除后置位）。在途计数在移出时已从
	// p.total 结清，持有旧 *entry 的租约再释放必须变成 no-op，否则会把
	// 全局计数减穿（见 ReleaseLease / detachLocked）。
	detached bool
	// lastUsed 上次被选中时间，用于闲置补偿（不持久化：重启后视为全部闲置）。
	lastUsed time.Time
	// usedSeq 上次被选中时的池内单调序号（不持久化）。LRU 兜底用它而非墙钟：
	// 同毫秒内连续选号时 lastUsed 完全相同，墙钟比较退化成恒取第一个候选。
	usedSeq uint64

	// ── 模型维度软限流（2026-12-04）────────────────────────────────────
	// 上游 429 是**账号×模型**维度：实测同一账号上，kimi-k3.1-pro 被限流的同时
	// deepseek-v4.1-flash / glm-5.3-flash 照常出正文。旧实现把 429 记成账号级
	// until，于是一个模型的限流把整号拉黑 → 调用方「被限流了就换个模型」这个
	// 最自然的自救方式直接失效（TraeWorkAssistant #206 同款缺陷）。
	//
	// modelCool 只在 model 非空时生效；model 为空（上游没回模型名）仍落回
	// 账号级 until，维持旧语义。
	modelCool map[string]time.Time
	// modelSoftStreak 是**每个模型各自的**退避档位。不能复用账号级 softStreak：
	// 否则模型 A 的 429 会把模型 B 的下一次冷却直接抬到高档位。
	modelSoftStreak map[string]int

	// ── 单号日上限（2026-12-04）────────────────────────────────────
	// dayKey 是本地日历日（"2006-01-02"），dayReq 是当天的选中次数。
	// 语义是「预占」：在选号那一刻就 +1（不是等请求回来再记），否则并发涌入的
	// 请求会各自看到「还没到上限」而一起越过——这是 codex 指出的必错点。
	// 失败也计入：目标是限制打上游的次数，不是限制成功回复数。
	dayKey string
	dayReq int64

	// failLadders 三族退避阶梯（方案 B，2026-12-07）。键见 ladder.go 的 ladder* 常量，
	// 模型软限流用 soft:<model>。只在 Limits.FailLadder 打开时读写；关闭时留空，
	// 旧字段（errCount/breakerStreak/degradeCount/softStreak/modelSoftStreak）照旧生效。
	failLadders map[string]*failLadder
}

// Limits 池的运行期参数（面板热改，见 ApplyLimits）。
type Limits struct {
	MaxInFlight        int
	BreakerThreshold   int
	BreakerCooldown    time.Duration
	BreakerCooldownMax time.Duration
	DegradeThreshold   int
	DegradeCooldown    time.Duration
	DegradeCooldownMax time.Duration
	IdleWeightPerHour  float64
	IdleWeightMax      float64
	ExpiringSoon       time.Duration
	PlanCooldown       time.Duration // 1005 硬冷却
	SoftCooldown       time.Duration // 429/404 软冷却基数
	SoftCooldownMax    time.Duration // 软冷却指数退避封顶
	// DailyReqCap 单账号每日请求上限（0 = 不限）。到顶的号当天不再参与选号，
	// 次日 0 点自动恢复。默认 0（保持旧行为，不改变现有部署）。
	DailyReqCap int64
	// ── 并发闸（2026-12-07，方案 A）──────────────────────────────────
	// 三档闸按「全池 → 账号 → 账号×模型」逐层收紧，正交叠加；任一档满就不再发
	// 新租约，但**降限不撤销在途**（在途请求按旧额度跑完，出锁时自然回落）。
	//
	// GlobalMaxInFlight 全池在途租约总上限。0 = 不限（默认，沿用旧行为）。
	// 负值在 ApplyLimits 里表示「不改」，由配置层先拦掉。
	GlobalMaxInFlight int
	// ModelMaxInFlight 单账号×单模型在途上限。0 = 不限（默认）。
	//
	// 为什么要单独一档：上游的 429 是**按模型**给的。同一个号同时打三个模型没问题，
	// 同时打同一个模型三次就容易吃限流。这一档拦住「同号同模型并发」，又不会因为
	// 一个模型忙而把该号在别的模型上也锁死（那是账号级 MaxInFlight 的事）。
	ModelMaxInFlight int
	// QueueCap 有界排队的人数上限（0 = 关闭排队，默认）。
	//
	// 只有「有健康号但容量满」才排队：「一个健康号都没有」立刻 503，排队等不来号。
	// 排到 QueueCap 仍满 → ErrQueueFull（429）；等过 QueueWait → ErrQueueTimeout（429）。
	//
	// 队列是**全局单队列、严格 FIFO**（不按模型拆）：队列里已经有人等号时，新到的
	// 请求一律排到队尾，即使此刻正好有名额空着。代价是可能牺牲空闲模型的容量
	// （m1 的队首会挡住只想要 m2 的请求），这是「不饿死队首」的固有取舍。
	QueueCap int
	// QueueWait 单次排队等待上限。<= 0 且 QueueCap > 0 时用 defaultQueueWait。
	QueueWait time.Duration
	// QueueLaneCap 单条模型车道的排队人数上限（0 = 不限，默认）。
	//
	// QueueCap 是**所有车道合计**的总闸；只靠它时，一个热门模型可以把全部排队位
	// 吃光，冷模型即使有空闲名额也排不进来。这一档按「上游模型」给每条车道单独
	// 限额：本模型等待者已达上限 → 新请求立刻 ErrQueueFull（429），不占排队位；
	// 别的模型仍有空位。
	//
	// 与 QueueCap 是「与」关系：能进队 = 总人数 < QueueCap 且本车道 < QueueLaneCap。
	// 热改调小**不驱逐**已排队的等待者，只是不再接纳这条车道的新等待者。
	// 两种排队模式都生效：分道模式就是该模型那条车道；不分道模式按队列里同模型的
	// 等待者计数（同一把总队列里给热门模型封顶，把空位留给冷模型）。
	QueueLaneCap int
	// ── 账号池限流（2026-12-10）──────────────────────────────────
	// MaxActiveAccounts 同一时刻最多允许多少个**不同账号**处于「有未结束占用」
	// 状态（0 = 关闭，默认，行为与旧版逐字节一致）。
	//
	// 口径是「活动账号数」而不是「固定用哪几个号」：上限内先到先得，某个账号的
	// 最后一份占用释放后名额即归还，可被任何账号拿到。降限不撤销在途（已有占用
	// 按旧额度跑完），只是暂停新账号进入，等自然回落。
	//
	// 与 MaxInFlight 的区别：那是「单号能同时跑几个」，这是「能同时用几个号」。
	// 两者正交——N 个号各 3 并发 = 3N，受 global_max_in_flight 再收一道。
	MaxActiveAccounts int
	// AccountRPM 单账号滚动 60 秒内最多被授予多少次占用（0 = 关闭，默认）。
	//
	// 用时间戳队列实现（(now-60s, now] 内计数），不是令牌桶：令牌桶在低频时
	// 会存额度允许突发，与「每分钟」这个口径不符。
	//
	// 与 egress_rpm 的区别：那是**整条出口**所有请求合计（防 IP 被 CC 标记），
	// 这是**单账号**维度（防某个号被上游单独限流）。两者串联，任一满都拦。
	AccountRPM int
	// ── 延迟归因（2026-12-07，方案 B 第一段）──────────────────────
	// DeferredBlame 打开后，5xx/传输层与其余 4xx 不再"一试即罚"：失败先记进
	// 请求内的 blame 账本，只有「同一出口同一模型换号后完整成功」才一次性结算；
	// 换号耗尽/客户端取消/单号池则丢弃 blame（只保留失败明细）。
	//
	// 关闭（默认）= 完全恢复旧策略（NoteError/NoteDegrade 即时记账）。
	// 429/401/1005 不受影响：它们各自有独立语义（模型窗口/账号失效/权益），
	// 一直走即时记账。
	DeferredBlame bool
	// ── 三族退避阶梯（方案 B 第二段）────────────────────────────
	// FailLadder 打开后，breaker/degrade/soft 三族各自维护 count/streak/lastFail：
	// 饱和倍增 + 衰减窗（安静超过该族封顶冷却 → 档位归零）。关闭（默认 false）
	// 完全回到旧策略（固定时长 / 永不衰减 / 模型档位单独一张表）。
	FailLadder bool
	// ── 多级选号管线（方案 C，2026-12-07）──────────────────────────
	// SelectionPipeline 打开后选号走「硬过滤 → 健康粘性 → 人工权重 → 临期 →
	// 剩余额度 → 轮转」分层管线，并维护 manual/expiry/remaining 三张独立加权表
	// （各自 60 秒份额窗 + 平滑权重）。关闭（缺省）= 完全沿用旧加权随机抽签。
	//
	// 只影响「同样通过硬闸的候选之间怎么分」，不改变任何可用性判定：
	// 禁用/暂停/冷却/模型冷却/日上限/地区/三档容量闸都在候选集之前判完。
	SelectionPipeline bool
	// ── 签到双冷却 / 设备轮换（方案 D，2026-12-07）────────────────
	// CheckinDualCooldown 打开后，签到失败按「claim / status」两个域分别冷却：
	// 9074 只冷 claim（status 照样能查），复核未翻转进 pending 只查状态。
	// 关闭（缺省）= 旧行为：一个 CheckinCooling 闸挡整轮。
	CheckinDualCooldown bool
	// CheckinDeviceRotation 打开后，9074/9095 触发的换设备指纹受「≤2 次/日、
	// 间隔 ≥1 小时」限频，落盘失败当天停轮换。关闭（缺省）= 旧行为：
	// 每次 9074/9095 都立即换指纹。
	CheckinDeviceRotation bool
}

// DefaultLimits 未配置时的兜底（零值 Limits 也能安全工作）。
func DefaultLimits() Limits {
	return Limits{
		MaxInFlight:        3,
		BreakerThreshold:   3,
		BreakerCooldown:    10 * time.Minute,
		BreakerCooldownMax: 2 * time.Hour,
		DegradeThreshold:   5,
		DegradeCooldown:    10 * time.Minute,
		DegradeCooldownMax: 2 * time.Hour,
		IdleWeightPerHour:  0.5,
		IdleWeightMax:      5,
		ExpiringSoon:       168 * time.Hour,
		PlanCooldown:       12 * time.Hour,
		SoftCooldown:       60 * time.Second,
		SoftCooldownMax:    2 * time.Hour,
	}
}

func (e *entry) healthy(now time.Time) bool {
	// paused 也挡选号：它与冷却/禁用同属「不该被 Pick」的状态，
	// 差异只在调度器是否还跑（调度器只看 disabled，不看 paused）。
	if e.disabled || e.paused {
		return false
	}
	if !e.until.IsZero() && now.Before(e.until) {
		return false
	}
	return true
}

// ModelCoolKey 模型软冷却的存储键（M2 按 (AccountID, Transport, Model) 隔离）：
// T1（transport 空 / "t1"）沿用裸 model（兼容旧状态与旧调用）；T2 用 "t2|"+model 独立键。
func ModelCoolKey(transport, model string) string {
	if model == "" {
		return ""
	}
	if transport == "" || transport == "t1" {
		return model
	}
	return transport + "|" + model
}

// coolForModel 该账号在**这个模型**上是否仍在软限流冷却中（2026-12-04）。
//
// 上游 429 只限一个模型，同一账号上的别的模型照常可用；把 429 记成账号级
// 会让「换个模型继续用」失效。model 为空 = 上游没回模型名，落回账号级 until
// （由 healthy 判），这里一律返回 false。
func (e *entry) coolForModel(model string, now time.Time) bool {
	if model == "" || e.modelCool == nil {
		return false
	}
	u, ok := e.modelCool[model]
	return ok && now.Before(u)
}

// dayOf 本地日历日键（与 usage 的 dayLayout 同一时区口径：用户直觉的本地日）。
//
// 常量在这里各自定义而不是引 usage 包：pool 是更底层的包，不该为了一个格式串
// 反向依赖 usage（否则 usage → pool 的依赖方向就成环了）。
func dayOf(t time.Time) string { return t.Format("2006-01-02") }

// dailyCapped 该账号今天是否已达日请求上限。
//
// 跨日清零在**读**的一侧做（惰性），不依赖定时器：进程跨过 0 点没有人调它也不会
// 错误地继续封锁；任何一次选号/pick 顺带把过期的日计清零。
func (e *entry) dailyCapped(now time.Time, cap int64) bool {
	if cap <= 0 {
		return false // 0 = 不限
	}
	if e.dayKey != dayOf(now) {
		return false // 跨日了，下一个 tick 会重置计数
	}
	return e.dayReq >= cap
}

// rollDayLocked 跨日时重置日计数（持锁调用）。
func (e *entry) rollDayLocked(now time.Time) {
	d := dayOf(now)
	if e.dayKey != d {
		e.dayKey = d
		e.dayReq = 0
	}
}

// stateAccount 单账号的持久化快照。
//
// 以前这段是**三处**抄写的匿名 struct（stateFile 里一次、saveLocked 里两次），
// 加字段必然漏一处；收成具名类型后只有这一份定义。
//
// 这里**只放旧二进制认识的字段**：新增状态（B 的 failLadders、D 的签到双冷却/
// 轮换计数）在 state_sidecar.go 的 stateSidecarAccount 里，正常路径不写这个
// 结构体，因此开关全关时 state.json 与 A–E 之前逐字节一致。
type stateAccount struct {
	Credits       int64 `json:"credits"`
	CreditsTotal  int64 `json:"credits_total,omitempty"`
	Expire        int64 `json:"expire,omitempty"`
	ExpireCredits int64 `json:"expire_credits,omitempty"`
	Disabled      bool  `json:"disabled"`
	// Paused 持久化：重启不该把人工暂停的号放回选号池。
	Paused     bool      `json:"paused,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	Until      time.Time `json:"until,omitempty"`
	CoolUntil  time.Time `json:"checkin_until,omitempty"`
	CoolReason string    `json:"checkin_reason,omitempty"`
	// 连败/退避档位要持久化：重启丢掉退避档位等于每次重启都给故障号一次免费重试。
	Breaker  int `json:"breaker_streak,omitempty"`
	Soft     int `json:"soft_streak,omitempty"`
	Degrade  int `json:"degrade_count,omitempty"`
	SessDead int `json:"session_dead_fails,omitempty"`
	// 额度口径与美元余额也要持久化：国际版额度是美元，重启后凭 0 积分什么都恢复不出来，
	// 面板会退回「无额度」。omitempty 让国内号（unit=credit）写出来的文件与以前一致。
	Unit     string  `json:"credit_unit,omitempty"`
	UsedUSD  float64 `json:"used_usd,omitempty"`
	LimitUSD float64 `json:"limit_usd,omitempty"`
	// 模型维度软限流（2026-12-04）：与 Until 同理要持久化，否则重启后
	// 「该模型已被限流」的记忆消失，重启瞬间就会拿同一个模型再撞一次 429。
	ModelCool       map[string]time.Time `json:"model_cool,omitempty"`
	ModelSoftStreak map[string]int       `json:"model_soft_streak,omitempty"`
	// 单号日上限的当日计数。必须持久化：重启后若从 0 重新计，等于每次重启
	// 白送一整天额度，上限形同虚设。
	DayKey string `json:"day_key,omitempty"`
	DayReq int64  `json:"day_req,omitempty"`
}

// stateAccountLegacy 只用于**读取** B/D 落地后、sidecar 落地前写出的 state.json。
// 那些文件把新字段直接写在账号对象里；读进来后由 loadSidecar/首次保存迁到
// sidecar。正常保存永远不再写这些键。
type stateAccountLegacy struct {
	stateAccount
	ClaimUntil      time.Time              `json:"checkin_claim_until,omitempty"`
	ClaimReason     string                 `json:"checkin_claim_reason,omitempty"`
	StatusUntil     time.Time              `json:"checkin_status_until,omitempty"`
	PendingUntil    time.Time              `json:"checkin_pending_until,omitempty"`
	PendingReason   string                 `json:"checkin_pending_reason,omitempty"`
	RotateDay       string                 `json:"checkin_rotate_day,omitempty"`
	RotateCount     int                    `json:"checkin_rotate_count,omitempty"`
	LastRotate      time.Time              `json:"checkin_last_rotate,omitempty"`
	RotateHaltUntil time.Time              `json:"checkin_rotate_halt_until,omitempty"`
	FailLadders     map[string]*failLadder `json:"fail_ladders,omitempty"`
}

// stateFile 持久化格式（写侧）。
type stateFile struct {
	Accounts map[string]stateAccount `json:"accounts"`
	// SidecarFallback 只在「sidecar 不可写且无法归档」的 fail-closed 降级路径出现。
	// 旧二进制遇到未知键会跳过，不会读崩；sidecar 恢复后由迁移逻辑搬回。
	SidecarFallback map[string]stateSidecarAccount `json:"sidecar_fallback,omitempty"`
}

// Pool 账号池。
type Pool struct {
	mu      sync.RWMutex
	byUID   map[string]*entry
	stateFp string
	lim     Limits
	// pickSeq 选中序号自增计数器（持锁内自增），为 entry.usedSeq 提供严格全序。
	pickSeq uint64
	// randInt64N 抽签随机源（nil = math/rand/v2）。见 SetRandInt64N。
	randInt64N func(int64) int64
	// total 当前在途租约总数（全池闸计数）。只由 holdLocked/releaseLease 改，持 p.mu。
	// 与 Σ entry.inFlight 的关系：被剔除的账号 detachLocked 时已从 total 结清，
	// 但它手里还没释放的租约不会再减一次（detached 拦住），所以 total 不会减穿。
	total int
	// waitSeq 排队序号发号器：单调递增，0 保留给「没排队」（持 p.mu 自增）。
	waitSeq uint64
	// waitQ 当前等待者的序号队列，按到达顺序排列（严格 FIFO）。队列长度即
	// Waiters()，也是 QueueCap 的容量口径。持 p.mu 改。
	//
	// 只在「不分道」模式（queuePerModel=false）下使用；分道模式改用
	// waitQByModel。两种模式都维护 waitModel（seq → 模型），这样热切换时
	// 能按到达顺序无损重建，不需要让在队的等待者重新入队。
	waitQ []uint64
	// waitQByModel 分道模式的等待者：每个上游模型一条自己的 FIFO 车道
	// （key = 上游模型名，空串是「无模型维度」那条）。持 p.mu 改。
	waitQByModel map[string][]uint64
	// waitModel 等待者序号 → 所属车道的模型名。两种模式都维护（分道模式
	// 靠它判断「我是不是自己车道的队首」，不分道模式靠它做热切换迁移）。
	// 持 p.mu 改。
	waitModel map[uint64]string
	// queuePerModel 有界排队是否按上游模型分道（pool.queue_per_model，缺省 false）。
	//
	// false = 历史语义：全局单队列严格 FIFO（waitQ），行为逐字节不变。
	// true  = 每个模型一条自己的 FIFO 车道（waitQByModel）：模型 A 的队首因
	// 		   「账号×模型闸」满额而等待时，只堵 A 自己的车道，不会让模型 B
	// 		   的请求跟着一起等（head-of-line blocking）。
	// 持 p.mu 读写；只能经 SetQueuePerModel 翻转（翻转要迁移在队的等待者）。
	queuePerModel bool
	// notifyCh 容量变化广播。Release/降限/增删号时关闭并换新（wakeLocked），
	// 等待者从旧 channel 收到关闭后重新检查队首资格。持 p.mu 操作；关闭即广播，不会丢唤醒。
	notifyCh chan struct{}
	// nowFn 可注入时钟（测试用；nil = time.Now）。只为「衰减窗」这类需要推进时间的
	// 判据服务，生产路径不设置。读写都在持锁路径（测试在并发前设置）。
	nowFn func() time.Time
	// sel 方案 C 的三张独立加权表（manual/expiry/remaining）。New 时初始化；
	// 只在 Limits.SelectionPipeline 打开时读写。零值 Pool 为 nil，selectLocked
	// 会直接退回旧抽签（见其 nil 分支），不会凭空放号。
	sel *selectionState
	// ── 新增状态的独立 sidecar（见 state_sidecar.go）──────────────
	// sidecarFp 由 stateFp 派生（同目录 state.sidecar.json），空 stateFp 时为空。
	sidecarFp string
	// sidecarPresent 加载时 sidecar 文件是否存在。空 sidecar 且从未存在过时
	// 不创建文件——开关全关的部署不会凭空多出一个文件。
	sidecarPresent bool
	// sidecarWritable 本进程是否可以覆盖 sidecar。false = 版本不认识/坏文件
	// 改名失败（fail-closed）：不合并、不覆盖，新字段改走 state.json 的
	// sidecar_fallback 键保命（旧二进制忽略该键）。
	sidecarWritable bool
	// sidecarFallback 是否处于降级通道（新字段暂存 state.json）。
	sidecarFallback bool
	// pendingSidecar 从 sidecar 读到、但 state.json 里暂时没有的账号条目。
	// 典型来源：旧版二进制重写 state.json 时丢了账号（或整份回退到 .bak）。
	// Add/SyncToDir 拿到 auth 时合并进 entry；SyncToDir 的目录扫描是权威结果，
	// 未出现在目录里的条目会被清掉，避免幽灵数据永久滞留。
	pendingSidecar map[string]stateSidecarAccount
	// sidecarLast 上一次写进 sidecar 的字节（内容没变就不重写）。
	sidecarLast []byte
	// selPersistAt 上一次为「选号三表推进」而落盘的时刻（节流用，持 p.mu）。
	// 选号是每请求都推进的热路径，无节流会让每次 Pick 都写两个文件
	// （实测 pipelineOn 22.6ms/op vs 2.6µs/op，且整段持锁）。
	selPersistAt time.Time
	// ── 账号池限流状态（2026-12-10，见 limit_policy.go）───────────
	// activeRef 每个 uid 当前的「未结束占用」份数。**不能**用 byUID 的 inFlight
	// 代替：删号时 detachLocked 会把 entry.inFlight 清零，但那次请求仍在真实
	// 发往上游，名额不该提前释放。这张表只由 holdLocked/releaseActiveLocked 改。
	activeRef map[string]int
	// rpmWin 每个 uid 最近 60 秒被授予占用的时间戳（升序），用于 AccountRPM。
	// 与 activeRef 同样是「已授予即计」，失败不退款——上游确实收到了请求。
	rpmWin map[string][]time.Time

	// ── 异步落盘（pool.async_state_save，缺省关；见 async_save.go）────────
	// asyncSaveOn 开关。**原子量**：overview 的健康度读取要走它，不能为读一个
	// bool 去抢 p.mu（慢盘时 p.mu 会被同步落盘路径占住）。
	asyncSaveOn atomic.Bool
	// aw 专职 writer（开关打开且 state_file 非空时非 nil）。
	// 写侧在 p.mu 内改它；读侧（overview 健康度）走 awMu 小锁，不与池锁竞争。
	aw   *asyncSaveWriter
	awMu sync.Mutex
	// saveSeq 落盘快照的单调序号。**池级、跨开关不重置**（只在 p.mu 内自增），
	// 用于丢弃迟到的旧快照；saved_seq 因此跨开关单调，运维看到的水位不会倒退。
	saveSeq atomic.Uint64
	// writeHook 仅测试注入：非 nil 时替代真实落盘（慢盘/失败演练）。生产恒 nil。
	writeHook func(path string, raw []byte) error
}

// selPersistEvery 选号三表的落盘间隔：稳态下最多每 2 秒写一次。
// 代价是崩溃/强杀可能丢最近 2 秒的份额窗计数（平滑权重也是同样量级），
// 这些计数本身就是「近期流量分布」的近似值，丢 2 秒无实际影响；
// 而 SetManualWeight / Remove / 冷却等运维可见状态仍然即时落盘。
const selPersistEvery = 2 * time.Second

// now 当前时刻（测试可注入；默认 time.Now）。
func (p *Pool) now() time.Time {
	if p.nowFn != nil {
		return p.nowFn()
	}
	return time.Now()
}

// SetRandInt64N 注入抽签随机源：返回 0 即「权重最高者中签」（改造前的取最大语义），
// 供需要确定性选号结果的测试使用（跨包测试用得上）。传 nil 还原默认随机源。
// BumpDeviceSeed 给账号换一套 ug 族设备指纹（种子 +1）并落盘，返回新种子。
//
// 9074（设备维度限流）与 9095（设备已替别的账号签过）都是**设备维度**信号：换一套设备身份
// 就能脱开旧标记；不能靠秒级重试（上游会延长限流窗口）。面板「换指纹」与调度器的自动轮换
// 都走这一处，避免两边各写一遍落盘逻辑。
func (p *Pool) BumpDeviceSeed(uid string) (seed int64, ok bool, err error) {
	a := p.AuthByUID(uid)
	if a == nil {
		return 0, false, nil
	}
	seed, err = a.BumpDeviceSeed()
	if err != nil {
		return seed, true, err
	}
	return seed, true, nil
}

func (p *Pool) SetRandInt64N(f func(int64) int64) {
	p.mu.Lock()
	p.randInt64N = f
	p.mu.Unlock()
}

// New 构建池；stateFp 非空时尝试加载旧状态。
func New(stateFp string) *Pool {
	p := &Pool{
		byUID:          map[string]*entry{},
		stateFp:        stateFp,
		lim:            DefaultLimits(),
		sel:            newSelectionState(),
		pendingSidecar: map[string]stateSidecarAccount{},
		// 账号池限流（2026-12-10）：两张表都只在启用时才写入，零值 Pool 也安全。
		activeRef: map[string]int{},
		rpmWin:    map[string][]time.Time{},
	}
	if stateFp != "" {
		p.sidecarFp = SidecarPath(stateFp)
		p.load()
	}
	return p
}

// ApplyLimits 热改池参数（面板保存配置时调用）。零值字段保持原值，
// 只有显式配置才覆盖，避免"未填"被读成"关掉"。
func (p *Pool) ApplyLimits(l Limits) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cur := p.lim
	if l.MaxInFlight >= 0 {
		cur.MaxInFlight = l.MaxInFlight
	}
	if l.BreakerThreshold > 0 {
		cur.BreakerThreshold = l.BreakerThreshold
	}
	if l.BreakerCooldown > 0 {
		cur.BreakerCooldown = l.BreakerCooldown
	}
	if l.BreakerCooldownMax > 0 {
		cur.BreakerCooldownMax = l.BreakerCooldownMax
	}
	if l.DegradeThreshold > 0 {
		cur.DegradeThreshold = l.DegradeThreshold
	}
	if l.DegradeCooldown > 0 {
		cur.DegradeCooldown = l.DegradeCooldown
	}
	if l.DegradeCooldownMax > 0 {
		cur.DegradeCooldownMax = l.DegradeCooldownMax
	}
	if l.IdleWeightPerHour > 0 {
		cur.IdleWeightPerHour = l.IdleWeightPerHour
	}
	if l.IdleWeightMax > 0 {
		cur.IdleWeightMax = l.IdleWeightMax
	}
	// ExpiringSoon 用 >= 0：配置层把空串解析成 0，注释写明「0 = 禁用分桶」，而 Default()
	// 保证「键缺席」是 168h——所以到这里 0 只可能来自显式禁用。跟着 > 0 走会让「清空该键」
	// 悄悄退回 168h（面板说保存成功、行为一点没变）。调用点只有 limitsOf（启动 + 面板保存）。
	if l.ExpiringSoon >= 0 {
		cur.ExpiringSoon = l.ExpiringSoon
	}
	if l.PlanCooldown > 0 {
		cur.PlanCooldown = l.PlanCooldown
	}
	if l.SoftCooldown > 0 {
		cur.SoftCooldown = l.SoftCooldown
	}
	if l.SoftCooldownMax > 0 {
		cur.SoftCooldownMax = l.SoftCooldownMax
	}
	// DailyReqCap 用 >= 0：0 是「不限」这个有意义的显式值，不能用 > 0 判
	// （否则面板上想把上限关掉就永远关不掉）。负值视为「不改」。
	if l.DailyReqCap >= 0 {
		cur.DailyReqCap = l.DailyReqCap
	}
	// 并发闸同 DailyReqCap 口径：>= 0 表示显式设置（0 = 关闭这档闸），负值 = 不改。
	// 「降限不撤销在途」：这里只改上限，在途计数与租约不动，出锁时自然回落。
	if l.GlobalMaxInFlight >= 0 {
		cur.GlobalMaxInFlight = l.GlobalMaxInFlight
	}
	if l.ModelMaxInFlight >= 0 {
		cur.ModelMaxInFlight = l.ModelMaxInFlight
	}
	if l.QueueCap >= 0 {
		cur.QueueCap = l.QueueCap
	}
	if l.QueueWait >= 0 {
		cur.QueueWait = l.QueueWait
	}
	if l.QueueLaneCap >= 0 {
		cur.QueueLaneCap = l.QueueLaneCap
	}
	// 账号池限流（2026-12-10）：两个新项都用 >= 0 覆盖，才能把正数改回 0 关掉。
	// 这里**不重建 rpmWin**：热改不清历史窗口，0→正数从当前已有记录开始算。
	if l.MaxActiveAccounts >= 0 {
		cur.MaxActiveAccounts = l.MaxActiveAccounts
	}
	if l.AccountRPM >= 0 {
		cur.AccountRPM = l.AccountRPM
	}
	p.lim = cur
	// 上限调大/排队策略变化 → 让等待者立刻重算，不必干等到超时。
	p.wakeLocked()
}

// SetFailLadder 开关三族退避阶梯（同上：bool 两态，不进 ApplyLimits）。
//
// 切换时**不**迁移旧字段：关掉再打开，阶梯从空开始（最坏是多一次 base 冷却），
// 迁移反而会把旧的虚高档位原样带进来。
func (p *Pool) SetFailLadder(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lim.FailLadder = on
}

// SetDeferredBlame 开关延迟归因。
//
// 为什么不放进 ApplyLimits：那套是「零值 = 不改」的数值语义，bool 的 false 既可能是
// 「不改」也可能是「关掉」，放进去会让面板上关不掉的开关悄悄复活。这里显式两态，
// 调用点只有启动装配与面板保存（配置里是缺省 false）。
func (p *Pool) SetDeferredBlame(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lim.DeferredBlame = on
}

// SetQueuePerModel 开关「有界排队按模型分道」（pool.queue_per_model，缺省 false）。
//
// 与 DeferredBlame/FailLadder/SelectionPipeline 同口径：bool 两态，不进
// ApplyLimits（零值 ≠ 不改），调用点只有启动装配与面板保存。
//
// false = 历史语义：全局单队列严格 FIFO，行为逐字节不变。
// true  = 每个上游模型一条自己的 FIFO 车道：某模型的队首因账号×模型闸满额而
// 等待时，只堵自己的车道；别的模型有空闲名额就必须立刻放行（全池闸满时
// 所有车道一起等）。
//
// 热切换必须迁移在队的等待者：不能让他们「凭空消失」——某个 goroutine 已经
// 把自己塞进旧结构在等广播，若结构被换掉而它不在新结构里，它就永远不是队首，
// 只能等满 QueueWait 超时。迁移按 seq 升序重建（seq 单调 = 到达顺序），
// 所以每条车道内部的先后不变，跨车道本来就没有全序。
func (p *Pool) SetQueuePerModel(on bool) {
	p.mu.Lock()
	if p.queuePerModel == on {
		p.mu.Unlock()
		return
	}
	if on {
		// 全局队列 → 各模型车道。waitQ 已按到达顺序排列，逐条 append 即可。
		p.waitQByModel = make(map[string][]uint64, len(p.waitQ))
		for _, seq := range p.waitQ {
			model := p.waitModel[seq]
			p.waitQByModel[model] = append(p.waitQByModel[model], seq)
		}
		p.waitQ = nil
	} else {
		// 各车道 → 全局队列：按 seq 升序合并 = 按到达顺序合并。
		merged := make([]uint64, 0, p.waitersLocked())
		for _, q := range p.waitQByModel {
			merged = append(merged, q...)
		}
		sort.Slice(merged, func(i, j int) bool { return merged[i] < merged[j] })
		p.waitQ = merged
		p.waitQByModel = nil
	}
	p.queuePerModel = on
	// 门控口径变了（谁能当队首换了），让在队的所有人重新判一次资格。
	p.wakeLocked()
	p.mu.Unlock()
}

// SetSelectionPipeline 开关多级选号管线（方案 C）。
//
// 与 DeferredBlame/FailLadder 同口径：bool 两态，不进 ApplyLimits（零值≠不改）。
// 关闭 = 完全沿用旧加权随机抽签；打开 = 分层管线（selection.go）。
func (p *Pool) SetSelectionPipeline(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lim.SelectionPipeline = on
	if p.sel == nil && on {
		p.sel = newSelectionState()
	}
	// 选号策略变化 → 唤醒排队者按新策略重算（等待者不缓存策略）。
	p.wakeLocked()
}

// SetManualWeight 设置账号的人工权重（manual 表）：> 0 的号在人工权重层里
// 独占抽签，按权重比例分流量；0 = 取消配置。上限 manualWeightCap（手滑写 1e9
// 也不会把别人饿死）。返回 false = 账号不在池里。
//
// 只影响「同样通过硬闸的候选之间怎么分」：被禁用/冷却/日上限/模型冷却/容量闸
// 挡掉的号即使配了权重也进不了候选集。
// 返回值：(是否找到该 uid, 落盘错误)。第二个返回值是 P1 修复的一部分：
// 关键状态承诺「返回即已落盘」，写失败必须让调用方（panel handler）看得见，
// 否则内存改了、磁盘没改，重启就静默回退。
func (p *Pool) SetManualWeight(uid string, w float64) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.byUID[uid]; !ok {
		return false, nil
	}
	if p.sel == nil {
		p.sel = newSelectionState()
	}
	if w <= 0 {
		p.sel.manual.forget(uid)
		// 人工权重是运维配置：立刻落盘，重启后不能回到「没配过」。
		return true, p.saveLockedNow()
	}
	if w > manualWeightCap {
		w = manualWeightCap
	}
	p.sel.manual.weight[uid] = w
	return true, p.saveLockedNow()
}

// ManualWeight 读回人工权重（0 = 未配置）。
func (p *Pool) ManualWeight(uid string) float64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.sel == nil {
		return 0
	}
	return p.sel.manual.weight[uid]
}

// SelectionTableSnapshot 单张选号表的只读视图（面板/诊断用）。
//
// Weight 是表里的原始权重（manual 表就是运维配置的人工权重）；EMA 是
// pickLayerLocked 实际使用的平滑权重 value(key, 0)；UnderService 与它同式：
// (60s 窗口计数 + 1) / EMA——同一层内这个值越小越「欠服务」，会被优先选中。
type SelectionTableSnapshot struct {
	Weight       float64 `json:"weight,omitempty"`
	WindowCount  int     `json:"window_count,omitempty"`
	UnderService float64 `json:"under_service,omitempty"`
	EMA          float64 `json:"ema,omitempty"`
}

// SelectionSnapshot 一个账号在三张选号表（manual/expiry/remaining）里的只读快照。
type SelectionSnapshot struct {
	Manual    SelectionTableSnapshot `json:"manual"`
	Expiry    SelectionTableSnapshot `json:"expiry"`
	Remaining SelectionTableSnapshot `json:"remaining"`
}

// snapshotSelTableLocked 读一张表的现状（调用方持 p.mu）。
func snapshotSelTableLocked(t *selTable, key string, now time.Time) SelectionTableSnapshot {
	ema := t.value(key, 0)
	s := SelectionTableSnapshot{
		Weight:      t.weight[key],
		WindowCount: t.count(key, now),
		EMA:         ema,
	}
	if ema > 0 {
		s.UnderService = (float64(s.WindowCount) + 1) / ema
	}
	return s
}

// SelectionSnapshot 取账号的三表只读快照。
//
// manual/expiry 用 uid 作键；remaining 是 uid×model 复合键，这里取 model 为空的
// 那一格（探询/无模型占用）。管线关闭时返回全零：面板字段带 omitempty，
// 未开管线时接口形状与旧版逐字节一致。
func (p *Pool) SelectionSnapshot(uid string) SelectionSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.sel == nil || !p.lim.SelectionPipeline {
		return SelectionSnapshot{}
	}
	now := time.Now()
	return SelectionSnapshot{
		Manual:    snapshotSelTableLocked(p.sel.manual, uid, now),
		Expiry:    snapshotSelTableLocked(p.sel.expiry, uid, now),
		Remaining: snapshotSelTableLocked(p.sel.remaining, remainingKey(uid, ""), now),
	}
}

// Limits 当前池参数快照（面板/日志用）。
func (p *Pool) Limits() Limits {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.lim
}

// Add 加入账号；已存在则保留原状态、更新凭证。
func (p *Pool) Add(a *auth.Auth) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[a.UID]; ok {
		e.a = a // 保留 credits/cooling 状态
		p.adoptPendingSidecarLocked(e, a.UID)
		p.wakeLocked()
		return
	}
	e := &entry{a: a}
	// 旧版重写 state.json 时可能把这个账号整条丢了，新字段还在 sidecar 里暂存。
	p.adoptPendingSidecarLocked(e, a.UID)
	p.byUID[a.UID] = e
	// 新号 = 新容量 → 唤醒排队者（否则排队的人要等到超时才走，白等一轮）。
	p.wakeLocked()
}

// SyncToDir 用最新扫描结果对齐池：新账号加入、消失的账号剔除（状态保留）。
func (p *Pool) SyncToDir(auths []*auth.Auth) {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := map[string]bool{}
	for _, a := range auths {
		seen[a.UID] = true
		if e, ok := p.byUID[a.UID]; ok {
			e.a = a
			// 账号从 state.json 消失但 sidecar 还留着新字段：这里补回来。
			p.adoptPendingSidecarLocked(e, a.UID)
		} else {
			e := &entry{a: a}
			p.adoptPendingSidecarLocked(e, a.UID)
			p.byUID[a.UID] = e
		}
	}
	removed := false
	for uid, e := range p.byUID {
		if !seen[uid] {
			p.detachLocked(e)
			delete(p.byUID, uid)
			// 删号清表：目录扫描判定的「号没了」与 Remove 同口径，否则 uid 被
			// 复用时继承旧的权重/份额窗。
			p.sel.forget(uid)
			removed = true
		}
	}
	// sidecar 的迁移暂存同样以目录扫描为权威：目录里没有的账号一律清掉，
	// 否则被删账号的新字段会永远滞留在文件里（幽灵数据）。
	for uid := range p.pendingSidecar {
		if !seen[uid] {
			delete(p.pendingSidecar, uid)
			removed = true
		}
	}
	// 只有真的删过号才重写 sidecar：正常启动不碰文件（减少写盘与旧版并发窗口）。
	//
	// 异步开关打开时必须走同一条 writer 队列（saveLockedNow 在打开时就是
	// enqueueSync）：直接写文件会与在写的旧快照并发——旧快照随后落盘把目录对齐
	// 结果覆盖回去，而 writer 的基线已按新内容更新，之后同内容快照被「没变」
	// 跳过，磁盘状态就永久错了。交给 writer 后，写盘与基线更新在同一序列完成，
	// seq 也保证排在队里的旧快照被丢弃。
	if removed {
		if w := p.loadWriter(); w != nil && p.asyncSaveOn.Load() {
			// 异步模式：sidecar 的唯一写者是 writer。这里不能直接写文件，否则
			// 会与在写的旧快照并发，且基线更新不在同一序列。
			if err := w.enqueueSync(p.buildSnapshotLocked()); err != nil {
				log.Printf("[pool] 目录对齐后清理 sidecar 失败（幽灵条目可能残留）: %v", err)
			}
		} else if p.sidecarPresent && p.sidecarWritable {
			if err := p.saveSidecarLocked(); err != nil {
				log.Printf("[pool] 目录对齐后清理 sidecar 失败（幽灵条目可能残留）: %v", err)
			}
		}
	}
	// 增删号改变了可用容量 → 唤醒排队者。
	p.wakeLocked()
}

// detachLocked 账号被移出池时结清它的在途计数（持锁）。
//
// 为什么必须在这里减 p.total：持有租约的请求可能在本账号被删除之后才结束，
// 那时按 uid 找不到 entry，若还按 entry 释放就会把全局计数永久漏掉（池会
// 慢慢被"幽灵在途"堵死）。置 detached 后，迟到的 ReleaseLease 变成 no-op。
func (p *Pool) detachLocked(e *entry) {
	if e == nil || e.detached {
		return
	}
	e.detached = true
	p.total -= e.inFlight
	if p.total < 0 {
		p.total = 0
	}
	e.inFlight = 0
	// 模型维度计数一并清零：该 entry 已不再参与选号，留着只会让
	// 「账号×模型」指标虚高。
	e.modelInFlight = nil
	e.modelOrder = nil
}

// Pick 返回 healthy 中积分最高的账号；无可用返回 nil。
func (p *Pool) Pick() *auth.Auth {
	return p.PickExcluding(nil)
}

// PickExcluding 同上，但跳过 tried 中的 uid（请求级轮换）。
//
// **会占用在途名额**：这是对话路径的入口，选中即占（调用方必须 Release，否则名额泄漏
// 会把账号慢慢挤出池）。只读探询（取模型列表、状态展示）请用 PeekExcluding。
func (p *Pool) PickExcluding(tried map[string]bool) *auth.Auth {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.pickLocked(tried, "", "", "")
	if e == nil {
		return nil
	}
	p.takeLocked(e, "")
	return e.a
}

// markPickedLocked 记一次选中（调用方持写锁）：时间戳 + 单调序号。
// 两条都要有：lastUsed 供 minPickGap 与闲置加成，usedSeq 供同毫秒下的 LRU 兜底排序。
func (p *Pool) markPickedLocked(e *entry) {
	now := time.Now()
	e.lastUsed = now
	p.pickSeq++
	e.usedSeq = p.pickSeq
	// 日计数预占在这里：选中即 +1，不等请求返回。
	// 若等到结果回来再记，同一瞬间涌入的并发请求会各自看到「还没到上限」
	// 而一起越过去（codex 指出的必错点）。markPickedLocked 持有 p.mu，天然串行。
	e.rollDayLocked(now)
	e.dayReq++
	// 只在**真的启用日上限**时才落盘（cap<=0 时这个计数字段无意义）。
	// 不落盘的代价是「每次重启白送一整天额度」，上限形同虚设
	// （TestDailyCapStateIsIncludedInEntry 抓出来的）。
	// 默认 cap=0 的用户完全不受影响，热路径行为与改动前一致。
	//
	// 选号管线同理：份额窗/平滑权重只在管线打开时才有意义，打开时选中即落盘，
	// 否则重启后三张表回到空表，「最欠服务」的公平性从头学起。
	// 但选号是**每请求**推进的热路径，无节流会变成每请求两次磁盘写（实测
	// 22.6ms/op 且整段持锁，会把取号串行化）。因此这里按 selPersistEvery 节流：
	// 稳态每 2 秒一次，崩溃最多丢 2 秒的份额窗计数（本身就是近似值）。
	if p.lim.DailyReqCap > 0 || p.lim.SelectionPipeline {
		if p.selPersistDueLocked(now) {
			p.saveLocked()
			p.selPersistAt = now
		}
	}
}

// selPersistDueLocked 选号三表是否到了该落盘的时刻（节流；持 p.mu）。
func (p *Pool) selPersistDueLocked(now time.Time) bool {
	return p.selPersistAt.IsZero() || now.Sub(p.selPersistAt) >= selPersistEvery
}

// Peek / PeekExcluding 与 Pick 同策略，但**不占在途名额**：给只读探询用。
// 探询要是也占名额，几次取模型列表就能把账号占到不可用。
func (p *Pool) Peek() *auth.Auth { return p.PeekExcluding(nil) }

// PickRealmExcluding 只在指定地区的账号里挑（占用在途名额，语义同 PickExcluding）。
// realm 空 = 不限，等同 PickExcluding。
func (p *Pool) PickRealmExcluding(realm string, tried map[string]bool) *auth.Auth {
	if realm == "" {
		return p.PickExcluding(tried)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.pickLocked(tried, realm, "", "")
	if e == nil {
		return nil
	}
	p.takeLocked(e, "")
	return e.a
}

func (p *Pool) PeekExcluding(tried map[string]bool) *auth.Auth {
	p.mu.RLock()
	defer p.mu.RUnlock()
	// Peek 不占名额，因此不看全池闸：只读探询被「池满」挡住会让 /v1/models
	// 在高峰期跟着 503，而它根本不需要占用任何在途名额。
	now := p.now()
	if cands, _ := p.pickCandidatesLocked(tried, "", "", "", now, false); len(cands) > 0 {
		// advance=false：只算不推进——不写三张表的平滑权重，也不记份额窗，
		// 否则每次取模型列表都会污染选号分布（与「Peek 不占名额」同一个原则）。
		if e := p.chooseLayerLocked(cands, now, "", "", false); e != nil {
			return e.a
		}
	}
	return nil
}

// PickModelExcluding 按**模型维度**选号：跳过在该 model 上刚吃过 429 的号，
// 但同一个号在别的 model 上仍是候选（上游 429 只限一个模型）。
//
// **会占用在途名额**，语义同 PickExcluding。
func (p *Pool) PickModelExcluding(realm, model string, tried map[string]bool) *auth.Auth {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.pickLocked(tried, realm, model, "")
	if e == nil {
		return nil
	}
	p.takeLocked(e, model)
	return e.a
}

// AcquireIfHealthyModel 会话粘性路径的模型感知版本：粘住的号在这个 model 上
// 处于软限流冷却时视为不可用，让调用方解绑重选——否则 sticky 会绕过模型冷却。
func (p *Pool) AcquireIfHealthyModel(uid, model string) (*auth.Auth, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	e, ok := p.byUID[uid]
	if !ok || !e.healthy(now) || e.coolForModel(model, now) {
		return nil, false
	}
	if p.lim.MaxInFlight > 0 && e.inFlight >= p.lim.MaxInFlight {
		return nil, false
	}
	// 单号日上限同样要挡：这条是**会话粘性**专用入口，不走 pickLocked。
	// 少这一条，粘住的会话会无限次命中同一个号，日上限对它形同虚设
	// （2026-12-07 实测：上限 600 的池子里出现 2485 次/天的号，就是走的这条）。
	if e.dailyCapped(now, p.lim.DailyReqCap) {
		return nil, false
	}
	if p.globalFullLocked() {
		return nil, false
	}
	// 粘性路径同样不能绕过账号×模型闸：否则粘住的会话会在同一模型上无限并发。
	if p.modelFullLocked(e, model) {
		return nil, false
	}
	// 账号池限流（2026-12-10）：同上，粘性+模型入口也要过闸。
	if !p.activeAdmitLocked(e.a.UID) || !p.rpmAdmitLocked(e.a.UID, p.now()) {
		return nil, false
	}
	p.takeLocked(e, model)
	return e.a, true
}

// pickCandidatesLocked 选号策略本体（调用方持锁）：healthy + 未达在途上限 → 快过期优先 → 权重加权随机。
// pickLocked 选号。realm 非空时只在该地区的账号里挑：国际版模型国内号做不了、
// 国内版模型国际号做不了，混着挑等于随机把请求打到一个必然 4001 的号上。
func (p *Pool) pickLocked(tried map[string]bool, realm, model, transport string) *entry {
	now := p.now()
	cands, _ := p.pickCandidatesLocked(tried, realm, model, transport, now, true)
	if len(cands) == 0 {
		return nil
	}
	return p.chooseLayerLocked(cands, now, model, "", true)
}

// pickCandidatesLocked 收集候选并标注容量闸状态（调用方持锁）。
//
// cands 已通过：tried / realm / 健康（冷却·禁用·暂停）/ 模型冷却 / 单号日上限，
// 以及容量闸（gateGlobal 为 true 时含全池闸；单号在途上限总是计入）。
// blocked 表示「**存在**健康候选，但被容量闸挡下」——调用方据此区分「没有号可用」
// （503）与「号都在忙」（新闸开启时 429），不会把两种语义混成一个 503。
// 旧行为（三档新闸全关）下 blocked 只可能来自单号在途上限，此时按旧语义返回 503。
func (p *Pool) pickCandidatesLocked(tried map[string]bool, realm, model, transport string, now time.Time, gateGlobal bool) (cands []*entry, blocked bool) {
	globalBlocked := gateGlobal && p.globalFullLocked()
	coolKey := ModelCoolKey(transport, model)
	for uid, e := range p.byUID {
		if tried != nil && tried[uid] {
			continue
		}
		if realm != "" && e.a.Realm() != realm {
			continue
		}
		if !e.healthy(now) {
			continue
		}
		// 模型维度软限流：该号在这个模型上刚吃过 429，就跳过它——
		// 但同一个号在别的模型上仍是候选（上游只限一个模型）。
		if e.coolForModel(coolKey, now) {
			continue
		}
		// 单号日上限：到顶的号当天不再参与选号，跨日自动恢复。
		if e.dailyCapped(now, p.lim.DailyReqCap) {
			continue
		}
		if globalBlocked {
			blocked = true
			continue
		}
		// 账号×模型闸：同一账号的同一模型并发已满，但换个模型还能用
		// （不只是换个号），所以这里只排除该组合。
		if p.modelFullLocked(e, model) {
			blocked = true
			continue
		}
		if p.lim.MaxInFlight > 0 && e.inFlight >= p.lim.MaxInFlight {
			blocked = true
			continue
		}
		// 账号池限流（2026-12-10）：先判「能不能再开一个新账号」，再判「这个号
		// 本分钟还有没有额度」。两道都满算 blocked——它是有健康号但被闸挡住，
		// 该映射成 429 而不是 503。
		if !p.activeAdmitLocked(e.a.UID) {
			blocked = true
			continue
		}
		if !p.rpmAdmitLocked(e.a.UID, now) {
			blocked = true
			continue
		}
		cands = append(cands, e)
	}
	return cands, blocked
}

// chooseLocked 在已过滤的候选里做「快过期优先 + 加权抽签」（调用方持锁）。
// 这是旧口径入口；方案 C 开关打开时由 chooseLayerLocked 走分层管线。
func (p *Pool) chooseLocked(cands []*entry, now time.Time) *entry {
	return p.chooseLayerLocked(cands, now, "", "", true)
}

// chooseLayerLocked 选号分流：开关关闭 = 旧行为（快过期硬分桶 + 加权抽签），
// 打开 = 多级管线（硬过滤后的候选再分层，见 selection.go）。
//
// model 只用于 remaining[uid,model] 表；sticky 只用于管线的健康粘性层；
// advance=false 只算不推进（Peek），不写三张表也不记份额窗。
func (p *Pool) chooseLayerLocked(cands []*entry, now time.Time, model, sticky string, advance bool) *entry {
	if len(cands) == 0 {
		return nil
	}
	if p.lim.SelectionPipeline {
		e, _ := p.selectLocked(cands, now, model, sticky, advance)
		return e
	}
	// 快过期优先：窗口内到期的积分先花掉，避免过期作废。credits 为 0 的号没有可花的
	// 积分，不算候选（否则会把空号排到前面）。
	if p.lim.ExpiringSoon > 0 {
		var expiring []*entry
		for _, e := range cands {
			if e.credits > 0 && e.expire > 0 && time.Unix(e.expire, 0).Sub(now) <= p.lim.ExpiringSoon {
				expiring = append(expiring, e)
			}
		}
		if len(expiring) > 0 {
			cands = expiring
		}
	}
	return p.drawLocked(cands, now)
}

// ── 并发闸与租约（2026-12-07，方案 A）────────────────────────────────
//
// 决策：全池、单号、单号×模型三档闸，逐层收紧；任一档满就不发新租约。
// 「降限不撤销在途」：改小上限不动已在跑的请求，它们出锁时计数自然回落。

// ErrNoHealthy 池里没有可用账号（冷却/禁用/暂停/日上限/tried 全排除）。
// 调用方按 503 处理（旧语义）。
var ErrNoHealthy = errors.New("pool: no healthy account")

// ErrCapacity 健康账号存在，但被容量闸挡下（全池在途上限，或排队关闭时的
// 账号×模型上限）。调用方按 429 + Retry-After 处理。
var ErrCapacity = errors.New("pool: capacity saturated")

// ErrQueueFull 排队人数已达 QueueCap。调用方按 429 + Retry-After 处理。
var ErrQueueFull = errors.New("pool: queue full")

// ErrQueueTimeout 排队等到 QueueWait 上限仍是满的。调用方按 429 + Retry-After 处理。
var ErrQueueTimeout = errors.New("pool: queue wait timeout")

// defaultQueueWait 开了排队但没配 QueueWait 时的默认等待上限。
const defaultQueueWait = 10 * time.Second

// Lease 一次在途名额的租约：必须由 ReleaseLease 释放，内部 sync.Once 幂等。
//
// 为什么引用原 *entry 而不是 uid：账号可能在本请求跑完前被 SyncToDir 剔除
// （文件被删/被重登替换）。按 uid 释放会查不到账号，把全局计数永久漏掉；
// 持有 entry 指针则删号时由 detachLocked 统一结清，之后 ReleaseLease 变成 no-op。
type Lease struct {
	e     *entry
	model string // 占用的模型（空 = 无模型维度）；释放时按它回退 modelInFlight
	once  sync.Once
}

// UID 租约所属账号（日志/指标用）。
func (l *Lease) UID() string {
	if l == nil || l.e == nil || l.e.a == nil {
		return ""
	}
	return l.e.a.UID
}

// AcquireRequest 一次取号请求。
type AcquireRequest struct {
	Tried  map[string]bool // 本请求已试过的 uid（换号轮转）
	Realm  string          // 空 = 不限地区
	Model  string          // 上游模型名（账号×模型闸；空 = 不按模型计）
	Sticky string          // 会话粘住的 uid（空 = 有粘性就先用粘住的号）
	// Transport 本次尝试的传输（"t1"/"t2"/空=t1）：只影响模型软冷却的隔离键（ModelCoolKey）；
	// 并发闸/健康检查仍按账号（+裸模型）共享——同一账号两通道共享并发风控边界。
	Transport string
}

// AcquireResult 取号结果。StickyDropped 为 true 表示粘住的号不可用（冷却/
// 容量/地区不符），调用方应解绑会话，本轮重新分配。
type AcquireResult struct {
	Auth          *auth.Auth
	Lease         *Lease
	StickyDropped bool
}

// AcquireLease 取一个账号并占用在途名额（对话路径唯一入口）。
//
// 错误语义：ErrNoHealthy → 503（没有可用号）；ErrCapacity / ErrQueueFull /
// ErrQueueTimeout → 429（号都在忙）；ctx 取消 → 返回 ctx.Err()，调用方静默收口。
//
// 有界排队（QueueCap > 0）：容量满时进队列等待，等到号/超时/取消/满队为止。
// 队列严格 FIFO：入队时领一个单调序号，只有队首醒来后允许抢号；后来的等待者
// 即使被广播唤醒也拿不到名额，必须等前面的走完。
// 排队期间**不持锁**（每轮唤醒后重新检查队首资格并抢号），队列人数受 QueueCap
// 约束；请求取消即按序号精确撤队，不会留下占位或误唤醒别人的名额。
//
// 租约必须在这次尝试结束后（含 panic）释放一次，见 ReleaseLease。
func (p *Pool) AcquireLease(ctx context.Context, req AcquireRequest) (AcquireResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// 快路径只在**队列为空**时可用：队列里已经有人等号，新请求一律排到队尾，
	// 哪怕此刻正好有名额空着。
	//
	// 为什么：名额释放时 ReleaseLease 只做广播，队首要先被调度、再抢到 p.mu 才能取号；
	// 而新到的请求可能在同一瞬间拿到锁。若快路径不看队列，它就会插到队首前面——
	// 在 GOMAXPROCS(1) 或高竞争下队首几乎必输，持续流量下队首会被反复插队直到
	// QueueWait 超时（饥饿）。名额的归属必须由「谁在队首」决定，而不是「谁先抢到锁」。
	p.mu.Lock()
	var res AcquireResult
	var err error
	// 提前算好「粘住的号此刻是否不可用」：队列非空时不会走 tryAcquireLocked，
	// 但早退路径（队满/排队超时/ctx 取消/排队被热关）同样要把 StickyDropped
	// 如实带回——handler 靠它解绑会话，丢了会让粘性会话一直粘在不可用号上重试。
	dropped := p.stickyDroppedLocked(req, p.now())
	// 快路径的队列条件按**车道**判：不分道 = 全局队列为空；分道 = 本模型的
	// 车道为空。分道时别的模型有人在等不该挡住我（那正是要修的 HOL blocking）。
	if p.laneIdleLocked(req.Model) {
		res, err = p.tryAcquireLocked(req)
		dropped = res.StickyDropped
		if err == nil || !errors.Is(err, ErrCapacity) {
			p.mu.Unlock()
			return res, err
		}
	}
	// 到这里有两种情况：自己车道非空（必须排队），或车道空但容量满。
	// 只有「有健康号但容量满」才排队；没开排队 → 直接 429。
	if p.lim.QueueCap <= 0 {
		p.mu.Unlock()
		return AcquireResult{StickyDropped: dropped}, ErrCapacity
	}
	// QueueCap 是**总人数**口径（所有车道合计）：它是保护进程内存/上游压力的总闸，
	// 不是公平性工具。公平性由可选的 QueueLaneCap 单独负责（缺省 0 = 不限）。
	if p.waitersLocked() >= p.lim.QueueCap {
		p.mu.Unlock()
		return AcquireResult{StickyDropped: dropped}, ErrQueueFull
	}
	// 单条模型车道上限（QueueLaneCap > 0 才生效）：本模型的等待者已满 → 立刻
	// 队满，不占位也不排队，把空位留给冷门模型。只拦「新的等待者」——上限被热改
	// 调小时，已经排队的请求继续按原顺序等号，不被驱逐。
	if p.lim.QueueLaneCap > 0 && p.laneWaitersLocked(req.Model) >= p.lim.QueueLaneCap {
		p.mu.Unlock()
		return AcquireResult{StickyDropped: dropped}, ErrQueueFull
	}
	// 入队：序号单调递增，队列本身按到达顺序排列。只有队首允许在唤醒后抢号，
	// 这是「严格 FIFO」的落点——后来的等待者即使先被调度也拿不到名额。
	p.waitSeq++
	seq := p.waitSeq
	p.enqueueWaiterLocked(seq, req.Model)
	wait := p.lim.QueueWait
	if wait <= 0 {
		wait = defaultQueueWait
	}
	ch := p.notifyLocked()
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		if p.dequeueWaiterLocked(seq) {
			// 队头/中间的人撤队后队首可能换人：广播一次让新队首补位。
			p.wakeLocked()
		}
		p.mu.Unlock()
	}()

	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	// 账号 RPM 窗口满时，**没有任何释放事件会来唤醒队列**（窗口靠时间流逝恢复），
	// 所以必须自己按「最早一条滑出 60 秒窗」的时刻设一次定时器，到点重查队首。
	// 只在这一轮确实被 RPM 挡住时才设，避免无谓唤醒（排队者是队首却因别的闸满时
	// 仍由 ReleaseLease 的广播负责）。
	var rpmTimer *time.Timer
	var rpmC <-chan time.Time
	defer func() {
		if rpmTimer != nil {
			rpmTimer.Stop()
		}
	}()
	// 首次入队也要设一次到期唤醒：若此刻队列为空、已有请求全部释放，那么**不会**
	// 再有任何 ReleaseLease 广播（release 是过去的），而 RPM 窗口只能靠时间恢复。
	// 只在下面「被 RPM 挡住」的分支里设，会让首轮永远等不到唤醒，白等到排队超时。
	// 这里先按当前窗口探一次（拿锁读，代价是一次短锁）。
	{
		p.mu.Lock()
		d := p.rpmWaitLocked(p.now())
		p.mu.Unlock()
		if d > 0 {
			if d > time.Minute {
				d = time.Minute
			}
			rpmTimer = time.NewTimer(d)
			rpmC = rpmTimer.C
		}
	}
	for {
		select {
		case <-ctx.Done():
			// 调用方取消：撤队（waiters 由 defer 减掉），把 ctx 错误交给上层静默处理。
			// 早退同样要带 StickyDropped：持锁按**此刻**状态重算（等待期间号可能恢复）。
			p.mu.Lock()
			res = p.stickyOnFailLocked(req)
			p.mu.Unlock()
			return res, ctx.Err()
		case <-deadline.C:
			p.mu.Lock()
			res = p.stickyOnFailLocked(req)
			p.mu.Unlock()
			return res, ErrQueueTimeout
		case <-ch:
		case <-rpmC:
			// 额度到期：醒来重查。下面统一走「队首 + tryAcquire」，不绕过 FIFO。
		}
		rpmC = nil
		p.mu.Lock()
		// 排队期间可能被热改成「关排队」：如实回容量满，不再无限等。
		if p.lim.QueueCap <= 0 {
			res = p.stickyOnFailLocked(req)
			p.mu.Unlock()
			return res, ErrCapacity
		}
		// 严格 FIFO：不是队首就不许抢号。广播只是「重新检查」的信号，
		// 名额永远先给序号最小的等待者；不是队首的醒来后继续等。
		if !p.queueHeadLocked(seq) {
			ch = p.notifyLocked()
			p.mu.Unlock()
			continue
		}
		res, err = p.tryAcquireLocked(req)
		if err == nil || !errors.Is(err, ErrCapacity) {
			p.mu.Unlock()
			return res, err
		}
		ch = p.notifyLocked()
		// 若这次是被账号 RPM 挡住的，设一次到期唤醒（最长 1 分钟兜底）。
		if d := p.rpmWaitLocked(p.now()); d > 0 {
			if d > time.Minute {
				d = time.Minute
			}
			if rpmTimer != nil {
				rpmTimer.Stop()
			}
			rpmTimer = time.NewTimer(d)
			rpmC = rpmTimer.C
		}
		p.mu.Unlock()
	}
}

// stickyOnFailLocked 早退路径的返回值：带上**此刻**的 StickyDropped（持锁）。
// 等待期间粘住的号可能恢复，所以按返回时刻重算而不是复用入队时的快照。
func (p *Pool) stickyOnFailLocked(req AcquireRequest) AcquireResult {
	return AcquireResult{StickyDropped: p.stickyDroppedLocked(req, p.now())}
}

// queueHeadLocked 该序号是否是**自己车道**的队首（严格 FIFO 的判据，持锁）。
// 队列里找不到该序号（已撤队）一律视为非队首。
//
// 不分道时「自己的车道」就是唯一的全局队列；分道时只与同模型的等待者比先后，
// 这样模型 A 的队首卡在账号×模型闸上时不会拖住模型 B（head-of-line blocking）。
func (p *Pool) queueHeadLocked(seq uint64) bool {
	if !p.queuePerModel {
		return len(p.waitQ) > 0 && p.waitQ[0] == seq
	}
	q := p.waitQByModel[p.waitModel[seq]]
	return len(q) > 0 && q[0] == seq
}

// laneIdleLocked 该模型此刻是否没有任何等待者（持锁）。
//
// 快路径的准入条件：只有「自己这条车道没人排队」时，新请求才允许直接抢号。
// 别的模型有人排队不影响它——那正是分道要放行的流量。
func (p *Pool) laneIdleLocked(model string) bool {
	if !p.queuePerModel {
		return len(p.waitQ) == 0
	}
	return len(p.waitQByModel[model]) == 0
}

// enqueueWaiterLocked 把等待者塞进对应的队列（持锁）。
func (p *Pool) enqueueWaiterLocked(seq uint64, model string) {
	if p.waitModel == nil {
		p.waitModel = make(map[uint64]string)
	}
	p.waitModel[seq] = model
	if !p.queuePerModel {
		p.waitQ = append(p.waitQ, seq)
		return
	}
	if p.waitQByModel == nil {
		p.waitQByModel = make(map[string][]uint64)
	}
	p.waitQByModel[model] = append(p.waitQByModel[model], seq)
}

// waitersLocked 在队等待者总数（持锁）。QueueCap 与 Waiters() 都用它。
func (p *Pool) waitersLocked() int {
	if !p.queuePerModel {
		return len(p.waitQ)
	}
	n := 0
	for _, q := range p.waitQByModel {
		n += len(q)
	}
	return n
}

// laneWaitersLocked 某条模型车道当前的等待者数（持锁）。QueueLaneCap 的判据。
//
// 两种模式同口径：分道时就是该模型那条 FIFO 的长度；不分道时数全局队列里
// 同模型的等待者（waitModel 两条路径都在维护）。空模型名（无模型维度）也算
// 一条独立车道，与选号/在途的键口径一致。
func (p *Pool) laneWaitersLocked(model string) int {
	if p.queuePerModel {
		return len(p.waitQByModel[model])
	}
	n := 0
	for _, m := range p.waitModel {
		if m == model {
			n++
		}
	}
	return n
}

// dequeueWaiterLocked 按序号精确摘除自己（持锁），返回是否真的摘掉了。
//
// 为什么要按序号找而不是 pop 队首：超时/取消的可能是队列中间的等待者，
// 误 pop 队首会把别人的名额顺序打乱（严格 FIFO 就退化成「谁先超时谁让位」）。
func (p *Pool) dequeueWaiterLocked(seq uint64) bool {
	model, known := p.waitModel[seq]
	if !known {
		return false // 已经摘过（defer 与热切换迁移不重复摘）
	}
	delete(p.waitModel, seq)
	if !p.queuePerModel {
		for i, s := range p.waitQ {
			if s == seq {
				p.waitQ = append(p.waitQ[:i], p.waitQ[i+1:]...)
				return true
			}
		}
		return false
	}
	q := p.waitQByModel[model]
	for i, s := range q {
		if s == seq {
			q = append(q[:i], q[i+1:]...)
			if len(q) == 0 {
				delete(p.waitQByModel, model) // 空车道直接删，免得 map 无界增长
			} else {
				p.waitQByModel[model] = q
			}
			return true
		}
	}
	return false
}

// notifyLocked 取当前广播 channel（必要时初始化），供排队者等待（持锁）。
// 必须在持锁状态下取 channel 再解锁等待，否则「判满 → 等」之间会丢掉唤醒。
func (p *Pool) notifyLocked() chan struct{} {
	if p.notifyCh == nil {
		p.notifyCh = make(chan struct{})
	}
	return p.notifyCh
}

// wakeLocked 广播一次「容量可能变了」：关掉当前通知 channel 并换新的（持锁）。
// 关闭即唤醒所有在旧 channel 上等待的人，它们醒来后重新抢号，抢不到再等新 channel。
func (p *Pool) wakeLocked() {
	if p.notifyCh != nil {
		close(p.notifyCh)
	}
	p.notifyCh = make(chan struct{})
}

// stickyDroppedLocked 本次请求里「粘住的号」是否已被丢弃（持锁，纯读、不占名额）。
//
// 为什么要单独有这么一个判定：AcquireLease 有几条**没走到 tryAcquireLocked** 的
// 早退路径（队满、排队超时、ctx 取消、排队被热关）。它们同样要把 StickyDropped
// 如实带回——handler 靠它解绑会话，丢了粘性会话就会一直粘在不可用号上反复失败。
//
// 口径与 tryAcquireLocked 内部完全一致：
//   - 没有粘性 / 本轮已经试过这个号（req.Tried）→ 不算丢弃（false）；
//   - 号不存在，或 canTakeLocked 不通过（冷却/禁用/日上限/地区不符/容量闸）→ true。
//
// 注意 canTakeLocked 含容量闸，所以「池子满」也算粘性不可用——这是改造前
// 父版本的既有语义（父版本第一次 tryAcquire 就按同一口径算出 true）。
func (p *Pool) stickyDroppedLocked(req AcquireRequest, now time.Time) bool {
	if req.Sticky == "" || req.Tried[req.Sticky] {
		return false
	}
	e, ok := p.byUID[req.Sticky]
	if !ok {
		return true
	}
	return !p.canTakeLocked(e, req.Realm, req.Model, req.Transport, now)
}

// tryAcquireLocked 单次取号（持锁）：粘性命中优先，否则按权重挑。
func (p *Pool) tryAcquireLocked(req AcquireRequest) (AcquireResult, error) {
	now := p.now()
	dropped := false
	sticky := ""
	if req.Sticky != "" && !req.Tried[req.Sticky] {
		if e, ok := p.byUID[req.Sticky]; ok && p.canTakeLocked(e, req.Realm, req.Model, req.Transport, now) {
			if !p.lim.SelectionPipeline {
				// 旧路径：粘性命中即用。
				l := p.takeLocked(e, req.Model)
				return AcquireResult{Auth: e.a, Lease: l}, nil
			}
			// 管线路径：粘住的号交给 L1「健康粘性」层——它已在候选集里
			// （canTakeLocked 通过 = 硬闸 + 容量闸都过），由管线统一出号。
			sticky = req.Sticky
		} else {
			// 粘住的号不可用（冷却/禁用/日上限/容量/地区不符）→ 解绑，本轮重新分配。
			dropped = true
		}
	}
	cands, blocked := p.pickCandidatesLocked(req.Tried, req.Realm, req.Model, req.Transport, now, true)
	if len(cands) == 0 {
		res := AcquireResult{StickyDropped: dropped}
		if blocked && p.newGatesOnLocked() {
			return res, ErrCapacity
		}
		return res, ErrNoHealthy
	}
	e := p.chooseLayerLocked(cands, now, req.Model, sticky, true)
	if e == nil {
		return AcquireResult{StickyDropped: dropped}, ErrNoHealthy
	}
	l := p.takeLocked(e, req.Model)
	return AcquireResult{Auth: e.a, Lease: l, StickyDropped: dropped}, nil
}

// newGatesOnLocked 是否启用了本次新增的容量闸（全池/账号×模型/排队）。
// 只有新闸开启时，「容量满」才映射成 429；否则沿用旧的 503 语义。
func (p *Pool) newGatesOnLocked() bool {
	return p.lim.GlobalMaxInFlight > 0 || p.lim.ModelMaxInFlight > 0 || p.lim.QueueCap > 0 ||
		p.lim.MaxActiveAccounts > 0 || p.lim.AccountRPM > 0
}

// canTakeLocked 该账号此刻能否被占用（粘性路径的完整闸门）。
func (p *Pool) canTakeLocked(e *entry, realm, model, transport string, now time.Time) bool {
	if realm != "" && e.a.Realm() != realm {
		return false
	}
	if !e.healthy(now) {
		return false
	}
	if e.coolForModel(ModelCoolKey(transport, model), now) {
		return false
	}
	if e.dailyCapped(now, p.lim.DailyReqCap) {
		return false
	}
	if p.globalFullLocked() {
		return false
	}
	if p.modelFullLocked(e, model) {
		return false
	}
	if p.lim.MaxInFlight > 0 && e.inFlight >= p.lim.MaxInFlight {
		return false
	}
	// 账号池限流（2026-12-10）：粘性命中与显式取号都不能绕过这两道闸，
	// 否则「粘住的号」会变成无限量通道。
	if e.a != nil {
		if !p.activeAdmitLocked(e.a.UID) {
			return false
		}
		if !p.rpmAdmitLocked(e.a.UID, now) {
			return false
		}
	}
	return true
}

// globalFullLocked 全池闸是否已满（持锁）。
func (p *Pool) globalFullLocked() bool {
	return p.lim.GlobalMaxInFlight > 0 && p.total >= p.lim.GlobalMaxInFlight
}

// holdLocked 记一个在途名额（持锁）：单号 + 账号×模型 + 全池。不推进选中序号。
//
// model 为空表示这次占用没有模型维度（显式取号/健康检查），不记 modelInFlight。
func (p *Pool) holdLocked(e *entry, model string) {
	e.inFlight++
	p.total++
	if model != "" {
		if e.modelInFlight == nil {
			e.modelInFlight = make(map[string]int, 4)
		}
		e.modelInFlight[model]++
		e.modelOrder = append(e.modelOrder, model)
	}
	// 账号池限流（2026-12-10）：占用一旦成立就计入「活动账号」与「账号 RPM」。
	// 两处都必须是**授予即计**——上游马上就要收到这次请求，失败退款会让实际
	// 出站量超过配置值，闸就形同虚设。
	uid := ""
	if e.a != nil {
		uid = e.a.UID
	}
	p.holdActiveLocked(uid)
	p.rpmRecordLocked(uid, p.now())
}

// takeLocked 占用一个在途名额并生成租约（持锁）：单号数 + 模型数 + 全池数 + 选中记录。
func (p *Pool) takeLocked(e *entry, model string) *Lease {
	p.holdLocked(e, model)
	p.markPickedLocked(e)
	return &Lease{e: e, model: model}
}

// modelFullLocked 账号×模型闸是否已满（持锁）。
func (p *Pool) modelFullLocked(e *entry, model string) bool {
	if p.lim.ModelMaxInFlight <= 0 || model == "" {
		return false
	}
	return e.modelInFlight[model] >= p.lim.ModelMaxInFlight
}

// ModelInFlight 该账号在该模型上的在途数（面板/指标/测试用）。
func (p *Pool) ModelInFlight(uid, model string) int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if e, ok := p.byUID[uid]; ok {
		return e.modelInFlight[model]
	}
	return 0
}

// Waiters 当前在队列里等号的请求数（面板/指标/测试用）。
func (p *Pool) Waiters() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.waitersLocked()
}

// TotalInFlight 当前全池在途租约数（面板/指标/测试用）。
func (p *Pool) TotalInFlight() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.total
}

// InFlightByModel 全池按上游模型聚合的在途数（面板压力条用）。
// 只读快照：遍历各账号已有的 modelInFlight，不新增任何池状态。
// 没有模型维度的占用（显式取号/健康检查）落不到这里，符合「按模型看并发」的口径。
func (p *Pool) InFlightByModel() map[string]int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make(map[string]int, len(p.byUID))
	for _, e := range p.byUID {
		for model, n := range e.modelInFlight {
			if n > 0 {
				out[model] += n
			}
		}
	}
	return out
}

// WaitersByModel 按模型聚合的排队人数（面板压力条用）。
// 两种排队模式都维护 waitModel（seq → 目标模型），所以不分道时也能拆出
// 「谁在等」；dequeue 会同步删除，不会读到已撤队的幽灵等待者。
func (p *Pool) WaitersByModel() map[string]int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make(map[string]int, len(p.waitModel))
	for _, model := range p.waitModel {
		out[model]++
	}
	return out
}

// ReleaseLease 释放一次租约（幂等）。租约引用的账号被剔除后仍是安全的 no-op：
// 它的在途计数已在 detachLocked 时从 p.total 结清，不会再减穿全局计数。
func (p *Pool) ReleaseLease(l *Lease) {
	if l == nil {
		return
	}
	l.once.Do(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		// 先结清「活动账号」引用：它必须与 entry 的 detached 状态无关——删号时
		// detachLocked 已把 entry.inFlight 清零，但这次请求确实还在跑，名额要等
		// 真正释放才归还，否则删号瞬间能凭空腾出活动名额。
		if l.e != nil && l.e.a != nil {
			p.releaseActiveLocked(l.e.a.UID)
		}
		p.releaseEntryLocked(l.e, l.model)
		// 腾出名额 → 唤醒排队者重新抢号（没人排队时 close 一次空 channel 也无害）。
		p.wakeLocked()
	})
}

// releaseEntryLocked 释放一个在途名额（持锁）。detached 的 entry 已被结清，直接跳过。
//
// model 为空只可能来自老的 Release(uid)（它拿不到模型名），按 modelOrder FIFO
// 认领一个；生产路径 ReleaseLease 始终显式带模型。
func (p *Pool) releaseEntryLocked(e *entry, model string) {
	if e == nil || e.detached {
		return
	}
	// 租约自带模型时按它精确回退；legacy Release(uid) 没有模型维度，
	// 按占用顺序 FIFO 认领一个（见 modelOrder 注释：不能用「最近一次」兜底）。
	if model == "" && len(e.modelOrder) > 0 {
		model = e.modelOrder[0]
		e.modelOrder = e.modelOrder[1:]
	} else if model != "" {
		for i, m := range e.modelOrder {
			if m == model {
				e.modelOrder = append(e.modelOrder[:i], e.modelOrder[i+1:]...)
				break
			}
		}
	}
	if model != "" && e.modelInFlight[model] > 0 {
		e.modelInFlight[model]--
		if e.modelInFlight[model] == 0 {
			delete(e.modelInFlight, model)
		}
	}
	if e.inFlight > 0 {
		e.inFlight--
	}
	if p.total > 0 {
		p.total--
	}
}

// minPickGap 防并发撞号窗口：同一账号在该窗口内不重复被选中（除非候选全部刚被用过）。
// 没有它，同一瞬间涌入的并发请求会各自独立抽签、全部落到权重最高的那个号上——
// 面板上就表现为「只调用一个账号」。持锁串行进入使每个进入者都把 lastUsed 置为 now，
// 于是第 2..N 个进入者看到前面那个号距今 0 < minPickGap，被自然挤向其它号。
var minPickGap = 100 * time.Millisecond

// drawLocked 在候选集内加权随机抽签（调用方持锁）。
//
// 为什么不是「取权重最大」（原实现）：权重最大是确定性的，只要有一个号的积分最高，
// 其它号**永远**不会被选中（实测 4417/4600 两个号，4600 那个吃掉全部流量）；
// 国际版免费号 credits 恒 0，在乘性权重下权重恒 0，更是永久饿死。
// 加权随机把「积分高的号分到更多流量」变成概率而非独占。
func (p *Pool) drawLocked(cands []*entry, now time.Time) *entry {
	var maxCredits int64
	for _, e := range cands {
		if e.credits > maxCredits {
			maxCredits = e.credits
		}
	}
	type weighted struct {
		e *entry
		w float64
	}
	ws := make([]weighted, 0, len(cands))
	for _, e := range cands {
		ws = append(ws, weighted{e: e, w: p.weight(e, maxCredits, now)})
	}
	// 权重降序 + uid 兜底：抽签按前缀和取，顺序决定「r=0 时谁中签」，
	// 排序使注入定值随机源的测试得到确定的 argmax 语义（见 pickRandInt64N）。
	sort.SliceStable(ws, func(i, j int) bool {
		if ws[i].w != ws[j].w {
			return ws[i].w > ws[j].w
		}
		return ws[i].e.a.UID < ws[j].e.a.UID
	})

	// 防撞号：优先在「距上次选中超过 minPickGap」的号里抽。
	eligible := make([]weighted, 0, len(ws))
	for _, c := range ws {
		if now.Sub(c.e.lastUsed) >= minPickGap {
			eligible = append(eligible, c)
		}
	}
	// 全部刚被用过 → LRU 兜底：取 usedSeq 最小（最久未被选中）的那个。
	// 用单调序号而非墙钟比较：同毫秒内连续选号时 lastUsed 完全相同，墙钟比较会恒取 ws[0]。
	if len(eligible) == 0 {
		oldest := ws[0].e
		for _, c := range ws[1:] {
			if c.e.usedSeq < oldest.usedSeq {
				oldest = c.e
			}
		}
		return oldest
	}

	const scale = 1_000_000 // 定点放大，整数抽签
	weights := make([]int64, len(eligible))
	var total int64
	for i, c := range eligible {
		weights[i] = int64(c.w * scale)
		total += weights[i]
	}
	rnd := rand.Int64N
	if p.randInt64N != nil {
		rnd = p.randInt64N
	}
	if total <= 0 {
		return eligible[rnd(int64(len(eligible)))].e
	}
	r := rnd(total)
	var acc int64
	for i, c := range eligible {
		acc += weights[i]
		if r < acc {
			return c.e
		}
	}
	return eligible[len(eligible)-1].e
}

// weight 选号权重（照 workbuddy2api-panel 的 weightOf 形状：**加性**，基线 1.0）。
//
//	1.0        基线——任何 healthy 号都有非零权重。乘性权重（旧实现 credits×(1+闲置%)）
//	           在 credits=0 时恒为 0：国际版免费号没有积分，会被永久饿死。
//	积分/最高分×10  按比例偏好积分多的号；用比例而非绝对值（积分是几百到几千的量级，
//	           绝对值会被量级淹没），除以最高分使积分项落在 [0,10]。
//	闲置加成    久未使用的号抬权，封顶 idle_weight_max；从未用过（含刚重启）给满分——
//	           随机抽签下不存在「重启打乱固定顺序」的问题。
//
// 权重只影响抽中概率，不影响正确性：真正没额度的号会在 1005 时被硬冷却踢出候选。
func (p *Pool) weight(e *entry, maxCredits int64, now time.Time) float64 {
	w := 1.0
	switch {
	case e.unit == "usd" && e.limitUSD > 0:
		// 美元号（国际版 Free plan 等）：按**剩余额度占比**给分。
		//
		// 为什么不能沿用积分那条「占池内最大积分的比例」：单位不可换算，把美元数丢进
		// 积分口径的比较里没有任何意义。而选号本来就在同 realm 内进行（见 pickLocked 的
		// realm 过滤），同组内单位必然一致，所以各自口径按自己的占比归一 = 等价且诚实。
		remain := e.limitUSD - e.usedUSD
		if remain < 0 {
			remain = 0
		}
		w += remain / e.limitUSD * 10
	case maxCredits > 0:
		w += float64(e.credits) / float64(maxCredits) * 10
	}
	if p.lim.IdleWeightPerHour <= 0 {
		return w
	}
	if e.lastUsed.IsZero() {
		return w + p.lim.IdleWeightMax
	}
	bonus := now.Sub(e.lastUsed).Hours() * p.lim.IdleWeightPerHour
	if bonus > p.lim.IdleWeightMax {
		bonus = p.lim.IdleWeightMax
	}
	if bonus < 0 {
		bonus = 0 // lastUsed 在未来（时钟回拨）时钳 0
	}
	return w + bonus
}

// Acquire 显式占用在途名额（不经 PickExcluding 的场景，如手工指定账号）；
// 超出上限返回 false。
func (p *Pool) Acquire(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false
	}
	if p.lim.MaxInFlight > 0 && e.inFlight >= p.lim.MaxInFlight {
		return false
	}
	if p.globalFullLocked() {
		return false
	}
	// 账号池限流（2026-12-10）：显式取号也不能绕过活动账号数与账号 RPM 闸。
	if !p.activeAdmitLocked(e.a.UID) || !p.rpmAdmitLocked(e.a.UID, p.now()) {
		return false
	}
	p.holdLocked(e, "")
	return true
}

// AcquireIfHealthy 指定账号可用（healthy 且未达在途上限）时占用一个在途名额并返回凭证；
// 否则返回 false（调用方换号）。会话粘性用它把"粘住的号"钉住。
func (p *Pool) AcquireIfHealthy(uid string) (*auth.Auth, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	e, ok := p.byUID[uid]
	if !ok || !e.healthy(now) {
		return nil, false
	}
	if p.lim.MaxInFlight > 0 && e.inFlight >= p.lim.MaxInFlight {
		return nil, false
	}
	// 与 pickLocked 同口径：到日上限的号不能再被这条旁路放过去。
	// 这条路径此前是「受控选号」之外的漏洞（G3）：粘性/显式取号绕过日上限。
	if e.dailyCapped(now, p.lim.DailyReqCap) {
		return nil, false
	}
	if p.globalFullLocked() {
		return nil, false
	}
	// 账号池限流（2026-12-10）：粘性命中也受这两道闸约束——否则「粘住的号」
	// 会变成绕开账号数上限与单号速率的无限通道。
	if !p.activeAdmitLocked(e.a.UID) || !p.rpmAdmitLocked(e.a.UID, p.now()) {
		return nil, false
	}
	// 这个入口没有模型维度（调用方不告诉我们要打哪个模型），所以只记单号+全池。
	p.takeLocked(e, "")
	return e.a, true
}

// Release 释放一次在途名额（幂等：不会减到负数）。
//
// 注意：这是**按 uid 的历史接口**，只用于不经租约的老路径（测试/手工指定账号）。
// 对话路径必须用 ReleaseLease：账号在请求结束前被删掉时，按 uid 查不到 entry，
// 全池计数会漏（租约持有 entry 指针，删号时已由 detachLocked 结清）。
func (p *Pool) Release(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// 账号池限流（2026-12-10）：活动占用引用必须**无条件**结清——不能放在
	// byUID 命中分支里。调用方先 Acquire(uid)、期间账号被删，再 Release(uid)
	// 时 byUID 已查不到，名额就永远还不回来（narrow 复审 P1）。
	// releaseActiveLocked 对不存在的 uid 是 no-op，重复调用也安全（减到 0 即删）。
	p.releaseActiveLocked(uid)
	if e, ok := p.byUID[uid]; ok {
		p.releaseEntryLocked(e, "")
	}
	// 名额腾出 → 唤醒排队者（删号场景原先没有任何唤醒，等待者会白等到超时）。
	p.wakeLocked()
}

// SetCredits 更新账号积分（不动总额：分母只由余额查询路径 SetCreditsExpire 写）。
func (p *Pool) SetCredits(uid string, credits int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.credits = credits
	}
	p.saveLocked()
}

// SetCreditsExpire 同时更新积分、积分总额与最早到期时间（签到/刷新余额后调用）。
func (p *Pool) SetCreditsExpire(uid string, credits, total, expire int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.credits = credits
		e.creditsTotal = total
		e.expire = expire
		// 老路径没有逐包信息，该日到期额未知 → 清 0，前端回退到总余额。
		e.expireCredits = 0
	}
	p.saveLocked()
}

// Balance 一个账号的额度快照（两种口径二选一，单位见 Unit）。
//
// 为什么不合成一个数：国内是积分、国际是美元，上游两套字段不同名（credits_limit vs
// basic_usage_limit）且**不可换算**。硬折算会造出一个两边都不准的数字。
type Balance struct {
	Unit   string // "credit"（默认）| "usd"
	Remain int64  // 积分口径
	Total  int64
	// 美元口径（Unit="usd"）。Free plan 实测 used=0.00059，必须留小数。
	UsedUSD  float64
	LimitUSD float64
	// ExpireCredits 与 expire 同日到期的积分（见 Status.ExpireCredits）。
	ExpireCredits int64
}

// SetBalance 写一个账号的额度快照（口径感知版，取代只有积分口径的 SetCreditsExpire）。
//
// unit 为空按 credit 处理：签到路径只算积分，走老逻辑不会把国际号写成 usd。
func (p *Pool) SetBalance(uid string, b Balance, expire int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	unit := b.Unit
	if unit == "" {
		unit = "credit"
	}
	e.unit, e.usedUSD, e.limitUSD = unit, b.UsedUSD, b.LimitUSD
	if unit == "usd" {
		// 美元号：credits 留 0（没有积分这回事），余额看 usedUSD/limitUSD。
		// 不把美元塞进 credits —— 那会让「积分」列显示一个不是积分的数。
		e.credits, e.creditsTotal = 0, 0
	} else {
		e.credits, e.creditsTotal = b.Remain, b.Total
		e.usedUSD, e.limitUSD = 0, 0
	}
	e.expire = expire
	e.expireCredits = b.ExpireCredits
	p.saveLocked()
}

// Cooldown 冷却账号至 now+d（通用入口：计划冷却/签到域之外的显式冷却走它）。
func (p *Pool) Cooldown(uid string, kind CoolKind, d time.Duration, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cooldownLocked(uid, d, reason)
}

// cooldownLocked 调用方须持 p.mu（时长可能取自 p.lim，必须在锁内求值）。
func (p *Pool) cooldownLocked(uid string, d time.Duration, reason string) {
	if e, ok := p.byUID[uid]; ok {
		e.setCooldownLocked(time.Now().Add(d), reason)
		e.errCount = 0
	}
	p.saveLocked()
}

// setCooldownLocked 网关冷却只延长、不缩短（模块头承诺的「不叠加：取更长者」，也是
// CooldownCheckin 的做法）。四种失败路径都走它：并发请求下 12h 的 plan 硬冷却曾被随后
// 一次 60s 软冷却改写成 60s，号提前回池被再选中 → 重复打 1005/429，面板原因也被改写。
// 提前解除冷却只有显式路径（ClearCooldown / ReenableIfCredits / 面板按钮）。
func (e *entry) setCooldownLocked(until time.Time, reason string) {
	if until.After(e.until) {
		e.until, e.reason = until, reason
	}
}

// Pause 暂停选号（人工操作）：不挡调度器（签到/保活/余额刷新），只挡 Pick。
// 与 Disable 的区别：Disable 是全下线（调度器也跳过），Pause 只是不上对话流量。
// 两个状态可叠加：disabled+paused 的号既不上流量也不签到。
func (p *Pool) Pause(uid, reason string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false, nil
	}
	e.paused = true
	if reason != "" {
		e.reason = reason
	}
	return true, p.saveLockedNow()
}

// Unpause 恢复选号。只清 paused，不动冷却/禁用——该号若有未过冷却仍不会被选。
func (p *Pool) Unpause(uid string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false, nil
	}
	e.paused = false
	return true, p.saveLockedNow()
}

// Disable 永久禁用（session 失效），需人工重登后手工恢复或文件替换。
func (p *Pool) Disable(uid, reason string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.disabled = true
		e.reason = reason
	}
	return p.saveLockedNow()
}

// sessionDeadThreshold 连续 session 失效（ErrSessionDead）达到该次数才永久禁用。
// 一次 401 多是上游抖动或瞬时鉴权失败，见到就杀号会让可用账号凭空下线（WorkBuddy
// 那边一次性禁用号里全是这类误判）。连续失败才判定号真死；期间任何一次刷新/调用成功
// 都会 ClearSessionDead 清零，误判的号自己回来。
const sessionDeadThreshold = 3

// SessionDeadThreshold 暴露连续失效的禁用阈值（日志与文档引用）。
func SessionDeadThreshold() int { return sessionDeadThreshold }

// NoteSessionDead 记一次 session 失效；连续达阈值才禁用。
// 返回 true 表示本次触发禁用（调用方据此打日志）。
func (p *Pool) NoteSessionDead(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false
	}
	e.sessionDeadFails++
	if e.sessionDeadFails < sessionDeadThreshold {
		p.saveLocked()
		return false
	}
	e.disabled = true
	e.reason = "session dead"
	p.saveLocked()
	return true
}

// ClearSessionDead 清零连续失效计数（刷新/调用成功即调用）。
// 计数本来为 0 时不写状态文件，避免热路径每请求落盘。
func (p *Pool) ClearSessionDead(uid string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok || e.sessionDeadFails == 0 {
		return nil
	}
	e.sessionDeadFails = 0
	return p.saveLockedNow()
}

// Enable 重新启用被禁用的账号：清禁用标记、连续失效计数与冷却，让它下一轮就能被选中。
// 没有它，被误判禁用的号只能「移除 + 重登」（Add 对已知 uid 保留旧状态，不会自己解禁）。
func (p *Pool) Enable(uid string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false, nil
	}
	e.disabled = false
	e.reason = ""
	e.until = time.Time{}
	e.errCount = 0
	e.degradeCount = 0
	e.breakerStreak = 0
	e.softStreak = 0
	e.sessionDeadFails = 0
	// 人工/自动解除 = 认定该号已恢复：阶梯档位一并清，否则下一次失败直接跳回高档位。
	e.failLadders = nil
	return true, p.saveLockedNow()
}

// ClearCooldown 解除冷却。禁用账号保持原状。
func (p *Pool) ClearCooldown(uid string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok || e.disabled {
		return false, nil
	}
	e.until = time.Time{}
	e.reason = ""
	e.errCount = 0
	e.degradeCount = 0
	e.breakerStreak = 0
	e.softStreak = 0
	e.failLadders = nil
	return true, p.saveLockedNow()
}

// Remove 从池中删除账号。文件由调用方删除。
func (p *Pool) Remove(uid string) (*auth.Auth, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return nil, false, nil
	}
	// 删号前主动结清在途：调用方 Remove 之后可能把 lease 丢掉（不再 Release），
	// 若依赖迟到的 ReleaseLease 才减 p.total，全池名额会被「幽灵在途」永久占住。
	// detachLocked 一次结清 total 与该账号各模型计数并置 detached——之后任何
	// 迟到的 ReleaseLease 都是 no-op（幂等，不会重复减）。
	p.detachLocked(e)
	delete(p.byUID, uid)
	// sidecar 的迁移暂存也按 uid 清掉：删除后 uid 被复用时不能继承旧冷却/阶梯。
	delete(p.pendingSidecar, uid)
	// 删号清表：三张选号表都按 uid 留了状态，不清理会让 uid 被复用时
	// 继承陌生人的权重/份额窗（remaining 是 uid+model 复合键，按前缀清）。
	p.sel.forget(uid)
	err := p.saveLockedNow()
	// 删号腾出了容量：唤醒排队者，否则他们要等到超时才走。
	p.wakeLocked()
	return e.a, true, err
}

// CooldownCheckin 签到失败后记一次签到域冷却，避免下一轮对拥塞的上游反复重试。
//
// 与 Cooldown（网关冷却）分开：签到接口失败不代表对话额度不可用，
// 混在一起会把账号从代理选号里踢掉。已在冷却中的不覆盖，避免更短的冷却缩短它。
func (p *Pool) CooldownCheckin(uid string, d time.Duration, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok || e.disabled {
		return
	}
	now := time.Now()
	until := now.Add(d)
	if !e.coolUntil.IsZero() && now.Before(e.coolUntil) && !until.After(e.coolUntil) {
		// 已在冷却中：更重的判罚（plan 权益不足 12h）可以加长，轻的不许缩短已有的。
		return
	}
	e.coolUntil = until
	e.coolReason = reason
	p.saveLocked()
}

// ClearCheckinCooldown 签到成功后清掉签到域冷却。
func (p *Pool) ClearCheckinCooldown(uid string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.coolUntil = time.Time{}
		e.coolReason = ""
	}
	return p.saveLockedNow()
}

// CheckinCooling 报告账号是否处于签到域冷却中（自动签到轮次据此跳过）。
func (p *Pool) CheckinCooling(uid string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	return ok && !e.coolUntil.IsZero() && time.Now().Before(e.coolUntil)
}

// ReenableIfCredits 签到后解冻：仅当 remain > 0 且账号处于冷却（非禁用）时恢复。
func (p *Pool) ReenableIfCredits(uid string, remain int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.credits = remain
		if remain > 0 && !e.disabled {
			e.until = time.Time{}
			e.reason = ""
			e.errCount = 0
		}
	}
	p.saveLocked()
}

// NoteError 记一次"罚号失败"（429/5xx/传输层）：连败达 breaker_threshold 触发熔断，
// 出池时长按触发次数指数退避（base × 2^(n-1)），封顶 breaker_cooldown_max。
//
// 为什么退避：反复撞同一个号的上游故障会让它刚出池就再被打穿，倍增加长才有静默期。
func (p *Pool) NoteError(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		p.noteErrorLocked(e)
		p.saveLocked()
	}
}

// noteErrorLocked NoteError 的锁内实现（调用方持 p.mu，负责 saveLocked）。
// 拆出来是为了让延迟归因的批量结算能一次持锁记多条。
func (p *Pool) noteErrorLocked(e *entry) {
	if p.lim.FailLadder {
		// 阶梯模式：count/streak/lastFail 都在 failLadder 里，衰减窗按封顶冷却算。
		// errCount 镜像阶梯 count，只为面板 ErrCount 列不恒为 0（Status 直接读它）。
		p.ladderApplyLocked(e, ladderBreaker, p.lim.BreakerThreshold,
			p.lim.BreakerCooldown, p.lim.BreakerCooldownMax, "breaker")
		e.errCount = e.failLadders[ladderBreaker].Count
		return
	}
	e.errCount++
	if e.errCount < p.lim.BreakerThreshold {
		return
	}
	e.errCount = 0
	e.breakerStreak++
	d := p.lim.BreakerCooldown << (e.breakerStreak - 1)
	if d <= 0 || d > p.lim.BreakerCooldownMax {
		d = p.lim.BreakerCooldownMax
	}
	e.setCooldownLocked(p.now().Add(d), fmt.Sprintf("breaker x%d", e.breakerStreak))
}

// NoteDegrade 记一次"不罚号失败"（4xx 参数/超时以外的客户端侧问题）：连败达
// degrade_threshold 临时出池，时长固定（不指数退避、也不叠加），超 degrade_cooldown_max 才钳制。
func (p *Pool) NoteDegrade(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		p.noteDegradeLocked(e)
		p.saveLocked()
	}
}

// noteDegradeLocked NoteDegrade 的锁内实现（调用方持 p.mu，负责 saveLocked）。
func (p *Pool) noteDegradeLocked(e *entry) {
	if p.lim.FailLadder {
		// 降权族以前是「固定时长、无档位」；阶梯模式下它也有 streak 与衰减窗。
		// base 仍取 degrade_cooldown，max 取 degrade_cooldown_max（默认相等 → 无倍增，
		// 运维把 max 调大就自动获得倍增能力，不必再改代码）。
		p.ladderApplyLocked(e, ladderDegrade, p.lim.DegradeThreshold,
			p.lim.DegradeCooldown, p.lim.DegradeCooldownMax, "degraded")
		e.degradeCount = e.failLadders[ladderDegrade].Count
		return
	}
	e.degradeCount++
	if e.degradeCount < p.lim.DegradeThreshold {
		return
	}
	e.degradeCount = 0
	d := p.lim.DegradeCooldown
	if d > p.lim.DegradeCooldownMax {
		d = p.lim.DegradeCooldownMax
	}
	e.setCooldownLocked(p.now().Add(d), "degraded")
}

// ---------------------------------------------------------------------------
// 延迟归因（deferred blame，方案 B）
// ---------------------------------------------------------------------------

// BlameFamily 失败归因族。只包含**可延迟**的两族：
// 429/401/1005 各有独立语义（模型窗口/账号失效/权益），仍是即时记账，不在这里。
type BlameFamily int

const (
	// BlameBreaker 5xx / 传输层 → 熔断族（NoteError 口径）。
	BlameBreaker BlameFamily = iota + 1
	// BlameDegrade 其余 4xx（参数/404/未知业务码）→ 降权族（NoteDegrade 口径）。
	BlameDegrade
)

func (f BlameFamily) String() string {
	switch f {
	case BlameBreaker:
		return "breaker"
	case BlameDegrade:
		return "degrade"
	}
	return "unknown"
}

// Blame 一条待结算的失败归因（handler 在请求内累积，结算时才落到账号上）。
type Blame struct {
	UID    string
	Model  string
	Family BlameFamily
	// Count 同一 (uid, family) 合并的失败次数：一次性结算时记这么多笔，
	// 与逐次即时记账的计数完全等价。
	Count  int
	Reason string
}

// SettleBlames 一次性结算一批延迟归因（全程持 p.mu，一次落盘）。
//
// 归因来自「同一出口同一模型换号后完整成功」的请求：真正的坏号这时才定罪，
// 好号（成功的那个）不会出现在 items 里。
func (p *Pool) SettleBlames(items []Blame) int {
	if len(items) == 0 {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, it := range items {
		e, ok := p.byUID[it.UID]
		if !ok {
			continue // 结算前被删号：归因跟着作废
		}
		cnt := it.Count
		if cnt <= 0 {
			cnt = 1
		}
		for i := 0; i < cnt; i++ {
			switch it.Family {
			case BlameBreaker:
				p.noteErrorLocked(e)
			case BlameDegrade:
				p.noteDegradeLocked(e)
			}
		}
		n++
	}
	if n > 0 {
		p.saveLocked()
	}
	return n
}

// CooldownSoft 软限流冷却（429/404）：基数软冷却 × 2^(n-1)，封顶 soft_cooldown_max。
// 连续被限流的号需要比单次更长的静默期，否则只是把 429 摊薄。
//
// **账号级**：只给「上游没告诉我们模型」的场景用。已知 model 时用 CooldownSoftModel。
func (p *Pool) CooldownSoft(uid, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	if p.lim.FailLadder {
		// 阶梯模式：账号级软限流也有 count/streak/lastFail，安静够久自动回落 base。
		p.ladderApplyLocked(e, ladderSoft, 1, p.lim.SoftCooldown, p.lim.SoftCooldownMax, reason)
		// 与旧语义一致：按软限流记过账后，不再叠加到整号熔断上（只清计数，不动档位）。
		e.errCount = 0
		if l := e.failLadders[ladderBreaker]; l != nil {
			l.Count = 0
		}
		p.saveLocked()
		return
	}
	e.softStreak++
	d := p.lim.SoftCooldown << (e.softStreak - 1)
	if d <= 0 || d > p.lim.SoftCooldownMax {
		d = p.lim.SoftCooldownMax
	}
	e.setCooldownLocked(p.now().Add(d), reason)
	e.errCount = 0
	p.saveLocked()
}

// CooldownSoftModel 模型维度软限流（2026-12-04）。
//
// 上游 429 只限一个模型：实测同一账号上 kimi-k3.1-pro 被限流的同时
// deepseek-v4.1-flash / glm-5.3-flash 照常出正文。旧实现把 429 记成账号级
// until，导致「被限流了就换个模型」这个最自然的自救方式直接失效。
//
// 这里只给该 model 打冷却，账号上的其它模型不受影响。退避档位也是**每个模型各自一份**
// （modelSoftStreak），避免模型 A 的 429 把模型 B 下一次冷却抬到高档位。
//
// model 为空 = 上游没回模型名，落回账号级 CooldownSoft（旧语义）。
func (p *Pool) CooldownSoftModel(uid, model, reason string) {
	p.CooldownSoftModelT(uid, "", model, reason)
}

// CooldownSoftModelT 模型维度软限流，按 (账号, 传输, 模型) 隔离（M2）：
// T1（transport 空 / "t1"）沿用裸模型键（兼容旧状态）；T2 用 "t2|模型" 独立键——
// 同一账号在 T1 上撞 4011/429 被冷却后，T2 仍然能被选号。
func (p *Pool) CooldownSoftModelT(uid, transport, model, reason string) {
	p.cooldownSoftModel(uid, transport, model, reason, 0)
}

// soft4011Cap 4011 在 T2 上的冷却封顶 15 分钟。
//
// 4011 是上游「账号级限流」的业务码：对这群健康账号，llm_utils_chat 上它是持续的
// 端点级拒绝，而 agent-v3 同账号正常。旧阶梯沿用 soft_rate_max（缺省 2h）封顶——
// 多撞一次就多锁两小时，上游恢复了池子还被自己摁着（trae2api-hub #42 的教训）。
// 阶梯本身仍是 soft_rate 起步逐次翻倍，只把上限压到 15 分钟。
const soft4011Cap = 15 * time.Minute

// CooldownSoft4011ModelT 同 CooldownSoftModelT，但阶梯封顶 15 分钟（T2 的 4011 专用）。
func (p *Pool) CooldownSoft4011ModelT(uid, transport, model, reason string) {
	p.cooldownSoftModel(uid, transport, model, reason, soft4011Cap)
}

// cooldownSoftModel 软冷却的共用实现；capDur<=0 = 用 limits 的 SoftCooldownMax 封顶。
func (p *Pool) cooldownSoftModel(uid, transport, model, reason string, capDur time.Duration) {
	key := ModelCoolKey(transport, model)
	if model == "" {
		p.CooldownSoft(uid, reason)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	if p.lim.FailLadder {
		// 阶梯模式：每个「账号×模型」一份阶梯，模型 A 的档位不会抬高模型 B。
		p.ladderApplyModelLocked(e, key, reason)
		e.errCount = 0
		if l := e.failLadders[ladderBreaker]; l != nil {
			l.Count = 0
		}
		p.saveLocked()
		return
	}
	if e.modelCool == nil {
		e.modelCool = make(map[string]time.Time, 4)
	}
	if e.modelSoftStreak == nil {
		e.modelSoftStreak = make(map[string]int, 4)
	}
	e.modelSoftStreak[key]++
	streak := e.modelSoftStreak[key]
	d := p.lim.SoftCooldown << (streak - 1)
	if d <= 0 || d > p.lim.SoftCooldownMax {
		d = p.lim.SoftCooldownMax
	}
	if capDur > 0 && d > capDur {
		d = capDur
	}
	e.modelCool[key] = p.now().Add(d)
	// 账号级连败计数归零：这次失败已按模型维度记账，不该再叠加到「整号熔断」上。
	e.errCount = 0
	p.saveLocked()
}

// ModelCooledUntil 该账号在这个模型上的冷却截止时刻（零值 = 没在冷却）。
// 面板/诊断用。
func (p *Pool) ModelCooledUntil(uid, model string) time.Time {
	return p.ModelCooledUntilT(uid, "", model)
}

// ModelCooledUntilT 该账号在 (transport, model) 上的冷却截止时刻（零值 = 没在冷却）。
func (p *Pool) ModelCooledUntilT(uid, transport, model string) time.Time {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok || e.modelCool == nil {
		return time.Time{}
	}
	return e.modelCool[ModelCoolKey(transport, model)]
}

// CooldownPlan 1005 权益不足的硬冷却（plan_credit，固定时长不叠加）。
//
// 时长在**锁内**取：原写法 p.Cooldown(uid, CoolPlan, p.lim.PlanCooldown, …) 的实参在进锁前
// 求值，与 ApplyLimits 的整结构体写入（面板热改配置）构成数据竞争（-race 实测报警）。
func (p *Pool) CooldownPlan(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cooldownLocked(uid, p.lim.PlanCooldown, "plan 权益不足")
}

// NoteSuccess 成功请求重置连败计数与退避档位（成功即认为账号恢复正常）。
func (p *Pool) NoteSuccess(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		// breakerStreak/softStreak/degradeCount 持久化在 state.json（errCount 只在内存）：
		// 清了持久字段就必须落盘，否则崩在下次落盘前会带着虚高退避档位回来（下次一次 429
		// 跳到高档位）。成功是热路径，所以只在真清了持久字段时才写一次。
		persisted := e.degradeCount != 0 || e.breakerStreak != 0 || e.softStreak != 0 ||
			len(e.modelCool) != 0 || len(e.modelSoftStreak) != 0 || len(e.failLadders) != 0
		if len(e.failLadders) != 0 {
			e.failLadders = nil // 成功 = 三族故障期全部结束（阶梯开关关闭时本来就是 nil）
		}
		e.errCount, e.degradeCount, e.breakerStreak, e.softStreak = 0, 0, 0, 0
		// 模型维度冷却一并清：成功说明上游对该模型恢复，留着会白白饿死该模型的流量。
		if len(e.modelCool) != 0 {
			e.modelCool = nil
		}
		if len(e.modelSoftStreak) != 0 {
			e.modelSoftStreak = nil
		}
		if persisted {
			p.saveLocked()
		}
	}
}

// NoteSuccessModel 记一次成功，并且**只清该模型**的软冷却档位。
//
// 为什么要它（2026-12-06）：原 NoteSuccess 会把该账号的 modelCool/modelSoftStreak
// 整张表清空。但模型级冷却的意义恰恰是「模型 A 挂了不影响模型 B」——如果同一个
// 账号上模型 B 成功一次就把模型 A 的冷却抹掉，那么 A 的 429/4054 会立刻被放回来，
// 下一轮又撞上，退避档位也被清零，等于模型隔离形同虚设。
// 账号级字段（errCount/degradeCount/breakerStreak/softStreak）仍照旧清零：
// 成功确实证明该账号本身是好的。
func (p *Pool) NoteSuccessModel(uid, model string) {
	p.NoteSuccessModelT(uid, "", model)
}

// NoteSuccessModelT 同 NoteSuccessModel，但只清 (transport, model) 这一桶：
// T1 的成功不证明 T2 的冷却也该清，反之亦然（M2 隔离）。
func (p *Pool) NoteSuccessModelT(uid, transport, model string) {
	key := ModelCoolKey(transport, model)
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	persisted := e.degradeCount != 0 || e.breakerStreak != 0 || e.softStreak != 0
	e.errCount, e.degradeCount, e.breakerStreak, e.softStreak = 0, 0, 0, 0
	// 阶梯：成功证明账号本身健康（breaker/degrade/soft 三族清零），模型软限流只清本模型。
	if ladderClear(e, ladderBreaker, ladderDegrade, ladderSoft) {
		persisted = true
	}
	if model != "" && ladderClear(e, ladderSoftModel(key)) {
		persisted = true
	}
	// 只清这个模型的档位；其它模型的冷却必须留着。
	if model != "" {
		if _, ok := e.modelCool[key]; ok {
			delete(e.modelCool, key)
			persisted = true
		}
		if _, ok := e.modelSoftStreak[key]; ok {
			delete(e.modelSoftStreak, key)
			persisted = true
		}
	}
	if persisted {
		p.saveLocked()
	}
}

// Status 查询单账号状态。
func (p *Pool) Status(uid string) (Status, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok {
		return Status{}, false
	}
	return p.statusOf(uid, e), true
}

// AuthByUID 返回账号的完整凭证（给调度器/运维接口用）。
func (p *Pool) AuthByUID(uid string) *auth.Auth {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if e, ok := p.byUID[uid]; ok {
		return e.a
	}
	return nil
}

// List 返回所有账号状态（按 UID 排序，稳定输出）。
func (p *Pool) List() []Status {
	p.mu.RLock()
	defer p.mu.RUnlock()
	uids := make([]string, 0, len(p.byUID))
	for uid := range p.byUID {
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	out := make([]Status, 0, len(uids))
	for _, uid := range uids {
		out = append(out, p.statusOf(uid, p.byUID[uid]))
	}
	return out
}

func (p *Pool) statusOf(uid string, e *entry) Status {
	now := p.now()
	// 阶梯开启时，面板看到的连败计数/档位以阶梯为准（旧字段在这里是镜像的兜底）。
	errCount, degraded := e.errCount, e.degradeCount
	var ladders map[string]LadderStatus
	if p.lim.FailLadder && len(e.failLadders) != 0 {
		ladders = make(map[string]LadderStatus, len(e.failLadders))
		for k, l := range e.failLadders {
			ladders[k] = LadderStatus{Count: l.Count, Streak: l.Streak, LastFail: l.LastFail}
		}
		if l := e.failLadders[ladderBreaker]; l != nil {
			errCount = l.Count
		}
		if l := e.failLadders[ladderDegrade]; l != nil {
			degraded = l.Count
		}
	}
	return Status{
		UID:              uid,
		Nickname:         e.a.Nickname,
		Realm:            e.a.Realm(),
		Credits:          e.credits,
		CreditsTotal:     e.creditsTotal,
		Expire:           e.expire,
		ExpireCredits:    e.expireCredits,
		CreditUnit:       e.unit,
		UsedUSD:          e.usedUSD,
		LimitUSD:         e.limitUSD,
		Cooling:          !e.until.IsZero() && now.Before(e.until),
		Until:            e.until,
		Reason:           e.reason,
		Disabled:         e.disabled,
		Paused:           e.paused,
		ErrCount:         errCount,
		Degraded:         degraded,
		InFlight:         e.inFlight,
		SessionDeadFails: e.sessionDeadFails,
		AuthState:        authStateOf(e),
		AccessExpires:    e.a.ExpiresAtValue(),
		CheckinCooling: !e.coolUntil.IsZero() && now.Before(e.coolUntil) ||
			(p.lim.CheckinDualCooldown && (now.Before(e.claimUntil) || now.Before(e.statusUntil) || now.Before(e.pendingUntil))),
		CheckinUntil:  e.coolUntil,
		CheckinReason: firstNonEmpty(e.coolReason, e.pendingReason, e.claimReason),

		CheckinClaimUntil:   e.claimUntil,
		CheckinStatusUntil:  e.statusUntil,
		CheckinPendingUntil: e.pendingUntil,
		CheckinRotateCount:  rotateCountOn(e, now),
		CheckinLastRotate:   e.lastRotate,

		ModelCoolUntil: liveModelCool(e.modelCool, now),
		FailLadders:    ladders,
	}
}

// ---------------------------------------------------------------------------
// 持久化
// ---------------------------------------------------------------------------

func (p *Pool) load() {
	// 读不出来时回落到 state.json.bak（上一代好副本）：坏文件不等于「全池没有账号」。
	raw, err := safefile.Read(p.stateFp, validStateFile)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// 首次启动：state.json 不存在，但 sidecar 可能存在（旧版把 state.json
			// 删了/还没建）。此时不能丢 sidecar 里的新字段，读进 pending 等 Add。
			p.loadSidecar()
			return
		}
		// 两边都读不出来 = 未知，不是空。备份现场再重建：上一次保存留下的好文件
		// 不会被下一次保存盖掉。
		bak := p.stateFp + ".corrupt"
		if rerr := os.Rename(p.stateFp, bak); rerr != nil {
			log.Printf("[pool] state %s 读不出来且备份失败(%v)，本轮按空状态启动: %v", p.stateFp, rerr, err)
			p.loadSidecar()
			return
		}
		log.Printf("[pool] state %s 读不出来（%v），已备份为 %s 并按空状态启动（禁用/冷却/积分需重新累积）", p.stateFp, err, bak)
		p.loadSidecar()
		return
	}
	var top struct {
		Accounts        json.RawMessage `json:"accounts"`
		SidecarFallback json.RawMessage `json:"sidecar_fallback"`
	}
	if err := json.Unmarshal(raw, &top); err != nil {
		p.loadSidecar()
		return
	}
	accounts := map[string]stateAccountLegacy{}
	if len(top.Accounts) > 0 && string(bytes.TrimSpace(top.Accounts)) != "null" {
		if err := json.Unmarshal(top.Accounts, &accounts); err != nil {
			log.Printf("[pool] state %s 的 accounts 无法解析（%v），按空状态启动", p.stateFp, err)
			p.loadSidecar()
			return
		}
	}
	for uid, s := range accounts {
		p.byUID[uid] = &entry{
			a:                &auth.Auth{UID: uid}, // placeholder，Add 时会换成完整凭证
			credits:          s.Credits,
			creditsTotal:     s.CreditsTotal,
			expire:           s.Expire,
			expireCredits:    s.ExpireCredits,
			disabled:         s.Disabled,
			paused:           s.Paused,
			reason:           s.Reason,
			until:            s.Until,
			coolUntil:        s.CoolUntil,
			coolReason:       s.CoolReason,
			breakerStreak:    s.Breaker,
			softStreak:       s.Soft,
			degradeCount:     s.Degrade,
			sessionDeadFails: s.SessDead,
			unit:             s.Unit,
			usedUSD:          s.UsedUSD,
			limitUSD:         s.LimitUSD,
			modelCool:        s.ModelCool,
			modelSoftStreak:  s.ModelSoftStreak,
			dayKey:           s.DayKey,
			dayReq:           s.DayReq,
		}
		// 迁移：sidecar 落地前写出的 state.json 把这些键直接放在账号对象里。
		// sidecar 存在且可读时以 sidecar 为准（下面 loadSidecar 覆盖）。
		if !sidecarFieldsEmpty(s) {
			p.byUID[uid].applySidecar(stateSidecarAccount{
				FailLadders:     s.FailLadders,
				ClaimUntil:      s.ClaimUntil,
				ClaimReason:     s.ClaimReason,
				StatusUntil:     s.StatusUntil,
				PendingUntil:    s.PendingUntil,
				PendingReason:   s.PendingReason,
				RotateDay:       s.RotateDay,
				RotateCount:     s.RotateCount,
				LastRotate:      s.LastRotate,
				RotateHaltUntil: s.RotateHaltUntil,
			})
		}
	}
	// 降级通道：sidecar 坏且无法归档时，上一轮把新字段写在这里（保命用）。
	// sidecar 恢复可写后，下一次保存会搬回 sidecar 并把这里清空。
	// 单独解析：这里是「尽力而为」的附加数据，形状不认识就跳过，不能反过来
	// 让整份 accounts 加载失败（升级/降级时旧状态比这段保命数据重要）。
	var fallback map[string]stateSidecarAccount
	if len(top.SidecarFallback) > 0 {
		if err := json.Unmarshal(top.SidecarFallback, &fallback); err != nil {
			log.Printf("[pool] state %s 的 sidecar_fallback 形状不认识（%v），已跳过", p.stateFp, err)
			fallback = nil
		}
	}
	for uid, sc := range fallback {
		if e, ok := p.byUID[uid]; ok {
			p.applySidecarAccount(uid, e, sc)
			continue
		}
		p.pendingSidecar[uid] = sc
	}
	p.loadSidecar()
}

// sidecarFieldsEmpty 旧 state.json 条目里是否没有任何「已迁到 sidecar」的字段。
func sidecarFieldsEmpty(s stateAccountLegacy) bool {
	return len(s.FailLadders) == 0 &&
		s.ClaimUntil.IsZero() && s.ClaimReason == "" &&
		s.StatusUntil.IsZero() &&
		s.PendingUntil.IsZero() && s.PendingReason == "" &&
		s.RotateDay == "" && s.RotateCount == 0 &&
		s.LastRotate.IsZero() && s.RotateHaltUntil.IsZero()
}

// loadSidecar 读 sidecar 并合并进已加载的账号；state.json 里没有的条目先放
// pending，等 Add/SyncToDir 拿到凭证再合并。任何异常都不阻断主状态加载。
func (p *Pool) loadSidecar() {
	if p.sidecarFp == "" {
		return
	}
	res := readStateSidecar(p.sidecarFp)
	p.sidecarPresent = res.Present
	p.sidecarWritable = res.Writable
	switch res.Status {
	case sidecarAbsent:
		return
	case sidecarWrongVersion:
		// fail-closed：不合并（结构可能已变）、不覆盖（可能是未来版本写的）。
		// 本进程的新字段改走 state.json 的 sidecar_fallback，避免白跑一轮。
		p.sidecarFallback = true
		log.Printf("[pool] sidecar %s 版本不识别（%s），本次不合并也不覆盖；新增状态暂存 state.json 的 sidecar_fallback", p.sidecarFp, res.Detail)
		return
	case sidecarUnreadable:
		if res.Writable {
			log.Printf("[pool] sidecar %s 不可用（%s），已归档为 %s；新增状态从空开始", p.sidecarFp, res.Detail, res.Archived)
			break
		}
		// 坏文件挪不走（权限/占用）：同样 fail-closed，改走降级通道。
		p.sidecarFallback = true
		log.Printf("[pool] sidecar %s 不可用且无法归档（%s），本次不覆盖；新增状态暂存 state.json 的 sidecar_fallback", p.sidecarFp, res.Detail)
		return
	case sidecarOK:
		if res.Detail != "" {
			log.Printf("[pool] sidecar %s 已从备份恢复（%s）", p.sidecarFp, res.Detail)
		} else if raw, err := marshalStateSidecar(res.Accounts); err == nil {
			// 记录内容基线：后面 saveSidecarLocked 内容不变时就不重写。
			// 从 .bak 恢复时磁盘上的主文件仍是坏的，基线故意留空，强制下一次重写修复。
			p.sidecarLast = raw
		}
	}
	for uid, s := range res.Accounts {
		if e, ok := p.byUID[uid]; ok {
			p.applySidecarAccount(uid, e, s)
			continue
		}
		p.pendingSidecar[uid] = s
	}
	if len(p.pendingSidecar) > 0 {
		log.Printf("[pool] sidecar 有 %d 个条目不在 state.json 中，暂存等待账号重新出现", len(p.pendingSidecar))
	}
}

// saveLocked 把状态写盘，返回落盘错误（调用方多半忽略；设备轮换要靠它判断
// 「换了指纹但没写进 auth 文件」——那种情况下继续换只会让内存与磁盘越走越远）。
//
// 分派（pool.async_state_save）：
//   - 关闭（缺省）：saveLockedSync —— 与改造前逐字节相同的同步路径。
//   - 打开：锁内只取深拷贝快照，交给专职 writer 串行写盘；本函数立刻返回，
//     不占池锁等磁盘。写入失败由 writer 记进 StateSaveErrorStatus()（overview 可见）。
//
// 调用方持 p.mu（全部 27 个调用点都是）。
func (p *Pool) saveLocked() error {
	if p.stateFp == "" {
		return nil
	}
	w := p.loadWriter()
	if !p.asyncSaveOn.Load() || w == nil {
		return p.saveLockedSync()
	}
	w.enqueueAsync(p.buildSnapshotLocked())
	return nil
}

// saveLockedSync 旧路径：持锁直接写 sidecar + state.json。
func (p *Pool) saveLockedSync() error {
	if p.stateFp == "" {
		return nil
	}
	// 与异步路径共用同一份快照构造：产出逐字节一致，也避免两份构造逻辑漂移
	// （以前 sidecar 与 state.json 各写一遍循环，改字段只改一处就会静默丢字段）。
	s := p.buildSnapshotLocked()
	return p.writeSnapshot(s, &p.sidecarLast, &p.sidecarPresent)
}

// saveLockedNow 关键状态（运维可见）专用：**即使异步开关打开**也必须「调用返回即已落盘」。
//
// 打开时把一个带 done 通道的快照交给 writer 并等它写完——写盘仍由 writer 串行
// （不会与排队中的异步快照交错），只是本调用会在 p.mu 内等到落盘完成。
// 这些操作本来就是低频人工动作，等 20ms 与旧行为一致。
// 关闭时就是旧的同步写，逐字节相同。调用方持 p.mu。
func (p *Pool) saveLockedNow() error {
	if p.stateFp == "" {
		return nil
	}
	w := p.loadWriter()
	if !p.asyncSaveOn.Load() || w == nil {
		return p.saveLockedSync()
	}
	return w.enqueueSync(p.buildSnapshotLocked())
}

// validStateFile 状态文件可用口径：能解析成「accounts 是对象」的 JSON 才算。
//
// 只认**结构骨架**，不认具体字段类型：未来版本若在 state.json 里新增了本二进制
// 不认识的结构（例如 sidecar_fallback 的形状变了），把它判成「半截 JSON」并改名
// 归档，等于让升级/降级把整份旧状态丢掉。未知键一律跳过才是对的。
func validStateFile(b []byte) bool {
	if !json.Valid(b) {
		return false
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		return false
	}
	raw, ok := top["accounts"]
	if !ok {
		return false
	}
	if string(bytes.TrimSpace(raw)) == "null" {
		return true
	}
	var accounts map[string]json.RawMessage
	return json.Unmarshal(raw, &accounts) == nil
}

// liveModelCool 只返回尚未过期的模型冷却项（已过期的留在 map 里等清理，不必展示）。
// 没有冷却时返回 nil，让 omitempty 生效——面板据此区分「没有冷却」与「冷却到某时」。
func liveModelCool(m map[string]time.Time, now time.Time) map[string]time.Time {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]time.Time, len(m))
	for model, until := range m {
		if now.Before(until) {
			out[model] = until
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// authStateOf 把 disabled/reason/sessionDeadFails 归一成监控可用的枚举。
// 判据与 WB 侧保持一致：reason 只是人看的原文，策略不再依赖它。
func authStateOf(e *entry) string {
	if e.disabled {
		r := strings.ToLower(e.reason)
		switch {
		case strings.Contains(r, "11140"),
			strings.Contains(r, "restricted"),
			strings.Contains(r, "forbidden"),
			strings.Contains(r, "ban"),
			strings.Contains(r, "unusual activity"),
			strings.Contains(r, "风控"),
			strings.Contains(r, "违规"),
			strings.Contains(r, "封禁"):
			return "restricted"
		case strings.Contains(r, "session"),
			strings.Contains(r, "dead"),
			strings.Contains(r, "refresh"),
			strings.Contains(r, "登录"),
			strings.Contains(r, "token"),
			strings.Contains(r, "授权"):
			return "reauth"
		default:
			return "disabled"
		}
	}
	if e.sessionDeadFails > 0 {
		return "session_dead"
	}
	return "ok"
}

// AuthSummary 认证债务快照（/healthz 与审计共用）。
//
// access_expiring_7d/3d 统计的是**所有启用号**的 access token 寿命：Trae 会每天
// 保活刷新，正常情况下不会触发；一旦出现，说明 refresh 链路已经有问题，是比
// 「已禁用」更早的预警。低分阈值 300 是给人看的运营口径（当前单号 1931 分）。
type AuthSummary struct {
	ReauthRequired   int `json:"reauth_required"`
	Restricted       int `json:"restricted"`
	SessionDead      int `json:"session_dead"`
	AccessExpiring7d int `json:"access_expiring_7d"`
	AccessExpiring3d int `json:"access_expiring_3d"`
	ZeroCredit       int `json:"zero_credit"`
	LowCredit        int `json:"low_credit"`
}

func (p *Pool) AuthSummary() AuthSummary {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var out AuthSummary
	now := time.Now().Unix()
	for _, e := range p.byUID {
		state := authStateOf(e)
		switch state {
		case "reauth":
			out.ReauthRequired++
		case "restricted":
			out.Restricted++
		}
		if e.disabled {
			continue
		}
		if e.sessionDeadFails > 0 {
			out.SessionDead++
		}
		if e.credits <= 0 {
			out.ZeroCredit++
		} else if e.credits < 300 {
			out.LowCredit++
		}
		if exp := e.a.ExpiresAtValue(); exp > 0 {
			d := exp - now
			if d <= int64((7 * 24 * time.Hour).Seconds()) {
				out.AccessExpiring7d++
			}
			if d <= int64((3 * 24 * time.Hour).Seconds()) {
				out.AccessExpiring3d++
			}
		}
	}
	return out
}
