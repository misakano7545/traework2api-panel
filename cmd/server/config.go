// config.go 加载 JSON 配置 + TW2A_* 环境变量覆盖。
//
// 结构对齐 workbuddy2api-panel（同段同键，两个面板可以对照着读）。差异只保留真实的那些：
//   - trae 没有对应能力的 wb 键**不写进来**（schedule.travel/activity/blackcat_*、global、
//     upstash、features、pool.max_in_flight_global/cost_explore_interval、
//     upstream.device_token*/cli_version）。空壳字段改了没反应，比没有更误导。
//   - trae 扩展键：default_model、cooldown.plan_credit。
//
// APIKey 只来自 config.json 的 api_key（面板可改、如实回显）。首次运行生成的配置里 api_key 是随机
// 生成的 sk-… 密钥（空 key + 默认监听 0.0.0.0 等于把网关裸暴露，随机优于空值）
// （wb 会随机生成一个落盘；这里不静默往磁盘写密钥，要开鉴权就改文件或在面板里填）。
package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"traework2api/internal/keyquota"
	"traework2api/internal/prompt"
	"traework2api/internal/server"
)

// Config 顶层配置。
type Config struct {
	Listen string `json:"listen"`  // ":7864"
	APIKey string `json:"api_key"` // 空 = 不鉴权（仅本机用）；单一来源就是这一项
	// Keys 多密钥（2026-12-04）：非空时**优先于** APIKey。每项带名字与每日请求上限，
	// 用于给不同下游（magpie / dsh / 人自己）分开发 key 并各自限额。
	// 名字是配额记账的键，改名字等于换一个额度桶。
	// 热改由面板 SaveConfig 走 ApplyRuntime（与 api_key 同一条路）。
	Keys []keyquota.Key `json:"keys"`
	// KeyQuotaFile 多密钥日用量的落盘文件（相对 config.json 所在目录）。
	// 空 = "data/keyquota.json"。只在启动时读路径，改它需重启。
	KeyQuotaFile string `json:"key_quota_file"`
	// Billing 缓存命中回查（2026-12-04）。
	//
	// Trae 的 SSE token_usage 里 cache_read_input_tokens **恒为 0**，真实命中只在
	// /api/v1/commercial/get_session_usage 的 extra_info 里（实测多轮会话 97~99%）。
	// 开启后每条成功请求会**异步**多问一次账单，把命中数补进用量台账；
	// 响应早已发给客户端，不受影响。
	//
	// 零值 = 关闭。要开就写 {"enabled": true}（timeout 缺省 5 秒）。
	Billing struct {
		Enabled bool `json:"enabled"`
		// TimeoutSeconds 单次回查的超时（秒）。实测账单立即可查，5 秒绰绰有余。
		TimeoutSeconds int `json:"timeout_seconds"`
		// MaxConcurrency 同时在跑的回查数上限。0 = 用缺省 16。
		// 名额满时这次回查直接跳过（少报一次命中优于拖垮主链路），不排队。
		MaxConcurrency int `json:"max_concurrency"`
		// CreditsEnabled 开启后在响应收尾前有界同步回查账单，把本轮真实结算积分
		// 写进 usage.credit（供 magpie 等下游展示）。**默认 false（opt-in）**，
		// 且依赖 Enabled=true（billing.Client 存在）。拿不到已落账精确值时省略
		// credit，绝不写估算值（避免与后续账单差分重复计费）。
		CreditsEnabled bool `json:"credits_enabled"`
		// CreditsWaitStreamMS 流式收尾等待账单落账的上限（毫秒，缺省 400）。
		// 实测账单落账有延迟：窗口太短会拿不到（省略 credit），太长会拖慢收尾。
		CreditsWaitStreamMS int `json:"credits_wait_stream_ms"`
		// CreditsWaitBodyMS 非流式响应前等待账单落账的上限（毫秒，缺省 2500）。
		CreditsWaitBodyMS int `json:"credits_wait_body_ms"`
	} `json:"billing"`
	// KeyQuotaTotalDaily 百分比配额的**分母**：所有 key 合计的日请求总量。
	//
	// 例：keys 里两把分别写 "30%" 与 "50%"，本项 10000，
	// 则两把的日上限分别是 3000 / 5000 次。
	// 0 = 未配置：百分比无法解析，按「不限」处理并在启动日志告警。
	KeyQuotaTotalDaily int64  `json:"key_quota_total_daily"`
	AuthDir            string `json:"auth_dir"`   // "./auths"
	StateFile          string `json:"state_file"` // "./data/state.json"
	// DefaultModel trae 扩展：wb 无此键（它按 /v1/models 列表路由）。请求缺 model 时用它。
	DefaultModel string `json:"default_model"` // "glm-5.2"
	// ForceTransport 临时测试开关（M1）："t2" = 强制所有对话走内置 agent-v3 传输
	// （POST /api/agent/v3/create_agent_task）；""/"t1" = 默认 T1（llm_utils_chat）。
	// M2 由 t2_fallback_enabled + 熔断自动路由取代。热生效。
	ForceTransport string `json:"force_transport"`
	// T2FallbackEnabled 内置 agent-v3（T2）兜底总开关（M2）。缺省 true（同 pool_circuit_enabled
	// 的发布门槛：键缺席=开，升级即启用；显式 false 才关，热生效秒退旧行为——T1 熔断仍对外
	// 503）。关闭后 handler 完全按旧路径走 T1，不读 T2 名单。
	T2FallbackEnabled *bool `json:"t2_fallback_enabled,omitempty"`
	// T2FallbackModels 允许自动切 T2 的模型名单（上游 config_name，忽略大小写；
	// 也接受带 cn:/intl: 前缀的写法）。空 = 用缺省名单 DefaultT2FallbackModels。
	// 只放真在 agent-v3 通道可用的模型：名单外的模型保持旧行为（T1 熔断就 503）。
	T2FallbackModels []string `json:"t2_fallback_models,omitempty"`
	// ── M4 T2 主力化（2026-12-22）──────────────────────────────
	// TransportPriority 传输优先级枚举（M4）："t2_first"（缺省）= T2 主、T1 兜底；
	// "t1_first" = M2 旧行为（T1 主、T2 兜底）；"t1_only" = 硬禁 T2；"t2_only" = 仅调试不兜底。
	// 空 = 未显式配置：缺省 t2_first（旧键 t2_fallback_enabled=false → t1_only 兼容别名）。热生效。
	TransportPriority string `json:"transport_priority,omitempty"`
	// T2Models T2 允许模型名单（M4）：支持 "*" 通配；空 = 回退旧键 t2_fallback_models；仍空 = ["*"]。
	T2Models []string `json:"t2_models,omitempty"`
	// T2ExcludeModels T2 手动黑名单（M4），优先级高于 t2_models（含 "*" 时也除外）。
	T2ExcludeModels []string `json:"t2_exclude_models,omitempty"`
	// T2NormalizeDeviceHeaders T2 设备头归一化（M4）：X-Device-Id→15 位数字、X-Machine-Id→64 位 hex。
	// 缺省 true，显式 false 才关；热生效。
	T2NormalizeDeviceHeaders *bool `json:"t2_normalize_device_headers,omitempty"`

	Cooldown struct {
		// PlanCredit trae 扩展：1005 权益不足的硬冷却时长（wb 固定成"到次日 04:00"，没有键）。
		PlanCredit string `json:"plan_credit"` // "12h"
		// SoftRate 软限流（429/404）冷却基数；SoftRateMax 是反复触发时指数退避的封顶。
		SoftRate    string `json:"soft_rate"`     // "60s"
		SoftRateMax string `json:"soft_rate_max"` // "2h"
	} `json:"cooldown"`

	Schedule struct {
		// CheckinHours 每日签到时点；KeepaliveHours token 保活时点（每日无条件全账号刷一遍，均在 0-23）。
		CheckinHours   []int `json:"checkin_hours"`   // [9]
		KeepaliveHours []int `json:"keepalive_hours"` // [3]
		// 开关缺省 true：键缺席保留默认，空数组仍回落默认时点——「禁用」只走开关，语义不混。
		CheckinEnabled   bool `json:"checkin_enabled"`
		KeepaliveEnabled bool `json:"keepalive_enabled"`
		// BalanceRefresh* 两次签到之间也刷新积分（面板/状态观测更准），不做签到、不刷 token。
		BalanceRefreshEnabled bool `json:"balance_refresh_enabled"`
		BalanceRefreshMinutes int  `json:"balance_refresh_minutes"`
	} `json:"schedule"`

	Upstream struct {
		// TimeoutSeconds 短 RPC（refresh/签到/积分/取模型）总时长上限。
		TimeoutSeconds int `json:"timeout_seconds"`
		// HeaderTimeoutSeconds 聊天首字节前上限（长推理预留，不限制整流时长）；<=0 回落 TimeoutSeconds。
		HeaderTimeoutSeconds int `json:"header_timeout_seconds"`
		// ModelHeaderTimeoutSeconds 按模型覆盖首字节上限（秒）。键可带 realm: 前缀
		// （"cn:glm-5.3-flash"）也可写裸名；未命中的模型回落 header_timeout_seconds。
		// 用途：慢推理模型给 600s、快模型压到 240s，坏号/坏节点更早换，不搞一刀切。
		ModelHeaderTimeoutSeconds map[string]int `json:"model_header_timeout_seconds"`
		// IdleTimeoutSeconds 聊天 SSE 流内空闲上限（持续吐数据不掐）；<=0 回落 300。
		IdleTimeoutSeconds int `json:"idle_timeout_seconds"`
		// UserAgent 出站 UA 覆盖；空 = 内置客户端 UA 家族
		// （CN "…TraeCN/1.107.1 Chrome/…"，INTL "…Trae/1.107.1 Chrome/…"）。
		UserAgent string `json:"user_agent"`
		// ClientVersion Trae 客户端版本段（出站 UA 版本段与 X-Ide-Version）；空 = 内置默认
		// （两区各自常量，见 internal/upstream/constants.go）。
		ClientVersion string `json:"client_version"`
		// DeviceBrand / OsVersion 出站 X-Device-Brand / X-OS-Version 覆盖。官方客户端这两个头
		// 读的是真机；留空用内置兜底值（等于所有账号共用一台不存在的机器）。
		DeviceBrand string `json:"device_brand"`
		OsVersion   string `json:"os_version"`
		// TLSFingerprint 出站 TLS ClientHello 指纹档位：chrome_133（默认）/ chrome_131 /
		// chrome_120 / go。请求头是 HTTP 层的，TLS 握手在它之前就完成了 —— 用 crypto/tls
		// 发包，JA3/JA4 是脚本栈形态（无 GREASE、单 group），做过握手指纹的风控先看这一层。
		// go = 回退原生握手（怀疑被 TLS 层针对时用）。热生效。
		TLSFingerprint string `json:"tls_fingerprint"`
		// HostDiscovery 是否按 TNC 域名下发自动跟进 agent 基址（默认开，见
		// internal/upstream/domains.go）。关掉 = 只用 agent_host / 内置常量。
		HostDiscovery bool `json:"host_discovery"`
		// HostDiscoveryHours 自动跟进的刷新周期（小时，默认 6）。改了需重启（ticker 启动时定）。
		HostDiscoveryHours int `json:"host_discovery_hours"`
		// AgentHost / AgentHostIntl 显式钉死 agent 基址。**优先级以实现为准**：自动发现出来的
		// 基址优先于这里（见 internal/upstream/domains.go 的解析顺序），这里在「没发现到」时
		// 才生效；把 host_discovery 关掉即可完全按这里的值走。热生效。
		AgentHost     string `json:"agent_host"`
		AgentHostIntl string `json:"agent_host_intl"`
		// MaxFunction 开启 Max 上下文时出站 function 换成哪个上游面（默认 chat_v3）。
		// 换面的原因见 internal/server/handler.go 的 Config.MaxFunction 注释：
		// Max 的大窗口只在 chat_v3 / solo_agent* 上被声明，面板默认面 solo_work_lite 没有。
		// 热生效。
		MaxFunction string `json:"max_function"`
	} `json:"upstream"`

	Pool struct {
		MaxInFlight int `json:"max_in_flight"` // 单账号在途上限；0 = 不限
		// 熔断（罚号失败：429/5xx/传输层）：连败达阈出池 breaker_cooldown，反复触发指数退避到 max。
		BreakerThreshold   int    `json:"breaker_threshold"`    // 3
		BreakerCooldown    string `json:"breaker_cooldown"`     // "10m"
		BreakerCooldownMax string `json:"breaker_cooldown_max"` // "2h"
		// 降权（不罚号失败：4xx 参数/404 等）：连败达阈临时出池，时长固定不叠加（超 max 才钳制）。
		DegradeThreshold   int    `json:"degrade_threshold"`    // 5
		DegradeCooldown    string `json:"degrade_cooldown"`     // "10m"
		DegradeCooldownMax string `json:"degrade_cooldown_max"` // "2h"
		// 闲置补偿：每小时没用到的账号在选号时加分，封顶 idle_weight_max（防冷号永远轮不到）。
		IdleWeightPerHour float64 `json:"idle_weight_per_hour"` // 0.5
		IdleWeightMax     float64 `json:"idle_weight_max"`      // 5
		// ExpiringSoon 快过期窗口（如 "168h"）：窗口内到期的积分优先消耗；空 = 禁用分桶。
		ExpiringSoon string `json:"expiring_soon"`
		// DailyReqCap 单账号每日请求上限（0 或空 = 不限）。到顶的号当天不再参与选号，
		// 跨日（本地日历日）自动恢复。热生效。
		//
		// 计数是**选中即预占**：并发涌入时若等结果回来再记，会一起越过上限。
		// 失败也计入——限制的是打上游的次数，不是成功回复数。
		DailyReqCap int64 `json:"daily_req_cap"`
		// ── 并发闸（2026-12-07）────────────────────────────────────
		// 三档闸逐层收紧：全池 → 单账号（max_in_flight）→ 单账号×模型。
		// 所有新字段 0 = 关闭（默认，行为与旧版完全一致）；热生效，改完即用，
		// 降限不撤销在途请求。负数在 normalize 里直接报错（不静默夹成 0）。
		GlobalMaxInFlight int `json:"global_max_in_flight"`
		// ModelMaxInFlight 单账号×单模型在途上限。0 = 关闭（默认）。
		// 上游 429 是按模型给的：同号并行打三个不同模型没事，并行打同一个模型三次
		// 容易吃限流。这一档只拦「同号同模型并发」，不会因为一个模型忙就把该号
		// 在别的模型上也锁死（那是 max_in_flight 的事）。
		ModelMaxInFlight int `json:"model_max_in_flight"`
		// QueueCap 有界排队人数上限。0 = 不排队（默认，行为同旧版：满了直接 429）。
		// > 0 时容量满先进队列等号；队列也满 → 429；等超过 QueueWait → 429。
		QueueCap int `json:"queue_cap"`
		// QueueWait 单次排队最长等待，如 "10s"。空或 <= 0 且开了排队 → 默认 10s。
		QueueWait string `json:"queue_wait"`
		// ── 聚合出站速率闸（2026-12-09）──────────────────────────────
		// EgressRPM 每条**出口**每分钟最多发出多少条请求。0 = 关闭（默认，行为同旧版）。
		//
		// 与上面三档并发闸的区别：并发闸限「同时在飞几条」，这一档限「一分钟发几条」。
		// 上游 CDN 的 CC 防御按来源 IP 数**频率**，不看并发：上游越快，同样的并发数
		// 放出去的 RPM 越高（36 并发 × 3s/请求 ≈ 720 rpm）。所以并发闸挡不住它。
		//
		// 计数口径是「真实发出的上游请求」：一次入站请求换号重放 N 次就扣 N 个令牌，
		// 否则重试放大（面板 MaxRotate 默认 3）会让实际出站量远超配置值。
		//
		// 分桶键是出口标识而非账号：同一条出口上跑多少个号共用一个桶，否则账号数
		// 会把总 RPM 放大。当前面板无代理层（全程直连），只有 direct 一个桶；
		// 将来接了多出口，同一个 Limiter 自动按出口分开计。
		EgressRPM int `json:"egress_rpm"`
		// EgressBurst 令牌桶容量，即允许的瞬时突发条数。0 = 取 1。
		// 为什么默认 1：burst 越大，短时间集中放出的越多，滑动窗口/CC 防御看到的
		// 瞬时峰值越高。1 意味着严格按 1/rpm 的间隔发，最平滑。
		EgressBurst int `json:"egress_burst"`
		// QueueLaneCap 单条模型车道的排队人数上限（**缺省 0 = 不限**，行为同旧版）。
		//
		// queue_cap 是总人数口径；不设这一档时，一个热门模型可以把全部排队位吃光，
		// 冷模型即使有空闲名额也排不进来。> 0 时每条模型车道最多容纳这么多等待者：
		// 该模型的新请求一旦遇到本车道已满就立刻 429（不占位），别的模型仍有空位。
		//
		// 与 queue_cap 是「与」关系（两个条件都满足才能进队）。热生效（走
		// ApplyLimits）；调小不驱逐已排队的等待者，只是不再接纳这条车道的新等待者。
		// 两种排队模式都生效（分道时是该模型车道；不分道时按队列里同模型人数计数）。
		QueueLaneCap int `json:"queue_lane_cap,omitempty"`
		// ── 账号池限流（2026-12-10）────────────────────────────────
		// MaxActiveAccounts 同一时刻最多允许多少个**不同账号**处于「有未结束占用」
		// 状态（**缺省 0 = 关闭**，行为与旧版逐字节一致）。
		//
		// 这是「同时用几个号」的上限，不是「固定用哪几个号」：先到先得，某个号的
		// 最后一份占用释放后名额即归还。降限不撤销在途请求，只暂停新账号进入。
		// 与 max_in_flight 正交：N 个号各 3 并发 = 3N，再受 global_max_in_flight 收一道。
		//
		// 注意它**不保证一分钟内只碰 N 个号**：请求跑完就释放，下一批可以是另外 N 个。
		// 想限制「一分钟内碰几个号」请配 account_rpm。
		MaxActiveAccounts int `json:"max_active_accounts,omitempty"`
		// AccountRPM 单个账号滚动 60 秒内最多被授予多少次占用（**缺省 0 = 关闭**）。
		//
		// 与 egress_rpm 的区别：egress_rpm 是**整条出口**所有请求合计（防 IP 被
		// CDN 的 CC 防御标记）；account_rpm 是**单账号**维度（防某个号被上游单独
		// 限流/降权）。两者串联，任一满都拦，拦下来都不罚号（回 429 + Retry-After）。
		//
		// 用滚动窗口（(now-60s, now] 内计数），不是令牌桶——令牌桶在低频时会存
		// 额度允许突发，与「每分钟」这个口径不符。选中即计数，失败不退款：上游
		// 已经收到了这次请求。
		AccountRPM int `json:"account_rpm,omitempty"`
		// QueuePerModel 有界排队按上游模型分道（**缺省 false**）。
		//
		// false = 旧行为：一条全局队列严格 FIFO。缺点是队首的模型闸满额时会
		// 把别的模型一起堵住（head-of-line blocking）。
		// true  = 每个模型一条自己的 FIFO 车道；某模型满额只堵自己，别的模型
		// 有空闲名额就立刻放行。全池闸（global_max_in_flight）满时所有车道
		// 一起等；queue_cap 仍是**所有车道合计**的人数上限。
		//
		// 发布门槛同其它 bool 开关：键缺席 = 旧行为，显式 true 才启用；热项，
		// 走 SetQueuePerModel 两态设置（不进 ApplyLimits，零值≠不改）。
		QueuePerModel bool `json:"queue_per_model"`
		// DeferredBlame 延迟归因（方案 B，**缺省 false**）：5xx/其余 4xx 先记进请求
		// 账本，只有「同一出口同一模型换号后完整成功」才一次性罚号；换号耗尽/取消/
		// 单号池只丢弃归因（留日志明细）。
		//
		// 发布门槛：新策略默认关闭——键缺席（老配置文件）完全沿用旧行为，必须显式写
		// true 才启用，避免升级即改变现网罚号节奏。
		// 429/401/1005 不受影响（模型窗口/账号失效/权益各有独立语义）。
		DeferredBlame bool `json:"deferred_blame"`
		// FailLadder 三族退避阶梯（**缺省 false**）：breaker/degrade/soft 各自
		// count/streak/last_fail，饱和倍增 + 衰减窗（安静超过该族封顶冷却 → 档位归零）。
		//
		// 发布门槛同上：键缺席 = 旧策略（降权固定时长、档位永不衰减），显式 true 才启用。
		FailLadder bool `json:"fail_ladder"`
		// SelectionPipeline 多级选号管线（方案 C，**缺省 false**）：
		// 硬过滤 → 健康粘性 → 人工权重 → 临期 → 剩余额度 → 轮转，偏好层只在
		// 通过硬闸的候选里做子集，不改变可用性判定；三张加权表（manual/expiry/
		// remaining）各自 60 秒份额窗 + 平滑权重。
		//
		// 发布门槛同上：键缺席 = 完全沿用旧加权随机抽签，显式 true 才启用。
		SelectionPipeline bool `json:"selection_pipeline"`
		// ── 签到双冷却 / 设备轮换（方案 D，2026-12-07）──────────────
		// 两个开关都**缺省 false**（配置缺席 = 沿用旧行为，显式 true 才生效），
		// 都是热项：走 Set* 两态设置（不进 ApplyLimits，零值≠不改），不在 RestartFields。
		// CheckinPendingWindow pending 窗口的时长串（如 "12h"/"1d"）。空 = 旧行为：
		// pending 到本地次日 00:00；非空 = now + 该时长。
		// **前置条件**：必须同时开 checkin_dual_cooldown=true——pending 读写只在双冷却
		// 路径上（scheduler.CheckinUID 的 `if gate.Dual`），不开 dual 时窗口会被忽略。
		// 为免「配了等于没配」，normalize() 对「窗口有值 + dual 关」直接报错（fail-closed）。
		// 热生效，见 SetCheckinPendingWindow。
		CheckinPendingWindow  string `json:"checkin_pending_window"`
		CheckinDualCooldown   bool   `json:"checkin_dual_cooldown"`
		CheckinDeviceRotation bool   `json:"checkin_device_rotation"`
		// AsyncStateSave 异步落盘（**缺省 false**）：开启后取号热路径只做
		// 锁内深拷贝快照，写盘交给专职 goroutine 串行执行（state.json 的 mtime
		// 不再随每次取号刷新，取号也不再被磁盘 20ms 串行化）。
		//
		// 发布门槛同其它 bool 开关：键缺席 = 旧行为（锁内同步写，逐字节不变），
		// 显式 true 才启用；热项，走 SetAsyncStateSave 两态设置（不进 ApplyLimits）。
		// 关键状态（人工权重/删号/禁用/暂停/清冷却）在开启后仍同步落盘。
		AsyncStateSave bool `json:"async_state_save"`
		// ── 池级 4011 短熔断（2026-12-22）──────────────────────────────
		// 4011 端点级群体限流（llm_utils_chat 被拒、agent-v3 仍通）爆发时，
		// 60s 窗内 >= PoolCircuitThreshold 个不同账号撞 4011 → 该模型入口直接
		// 503 + Retry-After（让 Magpie 毫秒级切 agent-v3 备腿），保住幸存号不被
		// 连续 MaxRotate=3 打穿进 2h 冷却。到期被动单飞探测，阶梯 10m→20m→40m→60m。
		// 缺省 true（键缺席=开，旧配置文件升级即启用；显式 false 才关）。热生效。
		PoolCircuitEnabled *bool `json:"pool_circuit_enabled,omitempty"`
		// PoolCircuitThreshold 触发 OPEN 的不同账号数。<=0 取缺省 4
		// （单请求 MaxRotate=3 最多撞 3 个号，4 可避免单次异常误触发）。
		PoolCircuitThreshold int `json:"pool_circuit_threshold,omitempty"`
		// PoolCircuitWindow 4011 观察窗（如 "60s"）。空/<=0 取缺省 60s。
		PoolCircuitWindow string `json:"pool_circuit_window,omitempty"`
	} `json:"pool"`

	// Egress 出口回退有向图（方案 E，2026-12-07）。
	//
	// **缺省关闭**：enabled 缺席/false 或 edges 为空 = 完全旧行为（单出口轮转，
	// 失败就回 503）。开启后只在「本区真的耗尽」时按 edges 的 order 换区，
	// 且每个目标都必须有目录证据（目标地区模型表里确实有这个模型）。
	// 前缀/Header/query 显式指定出口的请求永不回退。
	//
	// 热生效（SaveConfig 里重建整份图，整份替换指针），无需重启。
	Egress struct {
		Enabled     bool   `json:"enabled"`
		CatalogTTL  string `json:"catalog_ttl"`  // "1h"；目录证据有效期
		MaxHops     int    `json:"max_hops"`     // 2；最多跨几个区
		MaxSteps    int    `json:"max_steps"`    // 2；单请求最多几个候选出口
		TotalBudget string `json:"total_budget"` // "8s"；只在开始新出口前判
		// CatalogFailOpen 目录不可用（拉取失败/过期）时仍按 edges 回退。
		// 缺省 false = fail-closed（无证据不回退，旧行为）。开启时打 WARN 并在
		// overview 的 egress 摘要里标 catalog_state=stale。
		CatalogFailOpen bool `json:"catalog_fail_open"`
		// Proxies 出口代理池（2026-12-04）：一行一个代理 URL。
		// 按账号粘性分片：同一个号永远走同一出口，不同号摊到不同 IP。
		// 空 = 全部直连。与回退图正交：回退图决定「换哪个区」，
		// 代理池决定「从哪个 IP 出」。
		Proxies  []string                 `json:"proxies,omitempty"`
		Edges    []server.FallbackEdge    `json:"edges"`
		Mappings []server.FallbackMapping `json:"mappings"`
	} `json:"egress"`

	// StreamRecovery 流式失败恢复（2026-12-06）。
	//
	// 背景：真流式一旦写出第一个 chat.completion.chunk，客户端就已经把它当成
	// assistant 输出的一部分，之后上游断流/流内报错**无法换号**——换号只能得到
	// 重复、缺口或两段互相矛盾的回答，且没有通用的 SSE rewind 语义。
	//
	// Mode 三档（默认 off，行为与之前完全一致）：
	//   off       现有行为：边解析边下发，首帧前失败可换号，首帧后只能收尾
	//   aggregate 先完整聚合，成功后才合成 SSE 下发。断流/流内错误全部发生在
	//             下发之前 → 可以无损换号。代价是 TTFT 变成完整回答耗时
	//   hybrid    首字在 FirstTokenTimeoutMs 内到达走真流式（保留 TTFT 优势），
	//             超时则继续消费当前上游 body 转聚合（不重发，不额外烧 token）
	//
	// 未知 mode 必须显式报错，不能静默回退 off —— 否则用户以为开了恢复，实际没开。
	StreamRecovery struct {
		Mode string `json:"mode"`
		// FirstTokenTimeoutMs 混合模式下等待首个有效增量的阈值（毫秒）。
		// "有效"指 response / reasoning_content / 有效 tool_calls 非空；
		// metadata / timing_cost / 空 output / token_usage 都不算首字。
		// <= 0 时 hybrid 直接走聚合。
		FirstTokenTimeoutMs int `json:"first_token_timeout_ms"`
		// MaxAggregateBytes 聚合缓冲上限（字节）。<= 0 用缺省 64 MiB。
		// 超限时本次 attempt 显式失败；因为还没下发数据帧，仍可换号。
		MaxAggregateBytes int64 `json:"max_aggregate_bytes"`
	} `json:"stream_recovery"`

	SessionSticky struct {
		Enabled    bool   `json:"enabled"`     // 同一会话粘同一账号（上游 prompt 缓存命中）
		TTL        string `json:"ttl"`         // "30m"
		GCInterval string `json:"gc_interval"` // "5m"
		// IdleTTL 会话空闲多久后允许「松绑换号」（0 = 不换，等于永粘）。
		//
		// 为什么需要：粘性越久命中缓存越多，但粘住的号一旦额度耗尽/被限流，
		// 整个会话就卡死在那个号上（旧实现只有 TTL 到期才放手，而 TTL 命中即续期
		// → 活跃会话永不松绑）。这个口给「粘住但该号明显更差」的场景一个出路：
		// 会话空闲超过 IdleTTL 后的第一次请求，允许在当前候选里重新挑。
		// 默认 0 = 保持旧行为（永粘到 TTL 到期）。
		IdleTTL string `json:"idle_ttl"`
	} `json:"session_sticky"`

	Prompt struct {
		Mode string `json:"mode"` // passthrough（默认）/ custom / append
		File string `json:"file"` // 空 = 内置默认提示词
	} `json:"prompt"`

	// Logging 请求记录（运行日志页的「请求记录」）。
	// request_client_info 是否在记录里带调用来源（IP/UA）——热改，无需重启。
	// 归档（request_archive_*）跨重启保留请求记录；目录为空时默认为 state_file 同级的
	// requests/（改 state_file 目录即跟着搬，与用量台账同口径）。归档段需重启生效。
	Logging struct {
		RequestClientInfo           bool   `json:"request_client_info"`
		RequestArchiveEnabled       bool   `json:"request_archive_enabled"`
		RequestArchiveDir           string `json:"request_archive_dir"`
		RequestArchiveRetentionDays int    `json:"request_archive_retention_days"`
		RequestArchiveMaxMB         int    `json:"request_archive_max_mb"`
	} `json:"logging"`

	// PromptText 解析后的提示词文本（custom/append 模式使用）。
	PromptText string `json:"-"`

	// 解析后
	PlanCreditDur        time.Duration `json:"-"`
	SoftRateDur          time.Duration `json:"-"`
	SoftRateMaxDur       time.Duration `json:"-"`
	BreakerCooldownDur   time.Duration `json:"-"`
	QueueWaitDur         time.Duration `json:"-"` // pool.queue_wait 解析结果
	PoolCircuitWindowDur time.Duration `json:"-"` // pool.pool_circuit_window 解析结果
	BreakerCooldownMaxD  time.Duration `json:"-"`
	DegradeCooldownDur   time.Duration `json:"-"`
	DegradeCooldownMaxD  time.Duration `json:"-"`
	SessionTTL           time.Duration `json:"-"`
	SessionGCInterval    time.Duration `json:"-"`
	// SessionIdleTTL 会话空闲多久后允许松绑换号（0 = 永粘到 TTL 到期）。
	SessionIdleTTL    time.Duration `json:"-"`
	BalanceRefreshInt time.Duration `json:"-"` // 0 = 不启动（enabled=false）
	ExpiringSoonDur   time.Duration `json:"-"` // 0 = 禁用
	// CheckinPendingWindowDur 签到 pending 窗口的解析结果；0 = 旧行为（本地次日 00:00）。
	CheckinPendingWindowDur time.Duration `json:"-"`
	// EgressCatalogTTL / EgressTotalBudget egress 两个时长字段的解析结果。
	EgressCatalogTTL  time.Duration `json:"-"`
	EgressTotalBudget time.Duration `json:"-"`
}

// Default 返回默认配置。
func Default() *Config {
	c := &Config{
		Listen:       ":7864",
		APIKey:       "",
		AuthDir:      "./auths",
		StateFile:    "./data/state.json",
		DefaultModel: "glm-5.2",
	}
	c.Cooldown.PlanCredit = "12h"
	c.Cooldown.SoftRate = "60s"
	c.Cooldown.SoftRateMax = "2h"
	c.Schedule.CheckinHours = []int{9}
	c.Schedule.KeepaliveHours = []int{3}
	// 开关「缺省 true」靠这几行：Load 先取 Default() 再被 JSON 覆盖，键缺席即保留 true。
	c.Schedule.CheckinEnabled = true
	// 方案 B 两个开关**故意不在这里赋 true**：Load 先取 Default() 再被 JSON 覆盖，
	// 键缺席即保留这里的零值 false → 升级后现网完全沿用旧策略，必须显式写 true 才启用
	// （见 Config.Pool 上的发布门槛说明）。
	c.Schedule.KeepaliveEnabled = true
	c.Schedule.BalanceRefreshEnabled = true
	c.Schedule.BalanceRefreshMinutes = 5
	c.Upstream.TimeoutSeconds = 120
	// 域名自动跟进缺省开：上游换域名时面板自己能跟上（见 internal/upstream/domains.go）。
	// 与 schedule 那几个开关同一套「缺省 true 靠这里赋值、JSON 显式 false 才关」的写法。
	c.Upstream.HostDiscovery = true
	c.Upstream.HostDiscoveryHours = 6
	c.Pool.MaxInFlight = 3
	c.Pool.BreakerThreshold = 3
	c.Pool.BreakerCooldown = "10m"
	c.Pool.BreakerCooldownMax = "2h"
	c.Pool.DegradeThreshold = 5
	c.Pool.DegradeCooldown = "10m"
	c.Pool.DegradeCooldownMax = "2h"
	// 延迟归因 / 退避阶梯 / 多级选号管线缺省关（发布门槛）：键缺席 = 旧行为，显式 true 才启用。
	// 三个字段不在这里赋 true，靠 Go 零值 false 表达「未启用」。
	c.Pool.IdleWeightPerHour = 0.5
	c.Pool.IdleWeightMax = 5
	c.Pool.ExpiringSoon = "168h"
	// 出口回退（方案 E）缺省关：enabled 不在这里赋 true；只写策略缺省值，
	// 免得开启后还要再补一堆时长/跳数字段。edges 为空同样是关闭。
	c.Egress.CatalogTTL = "1h"
	c.Egress.MaxHops = 2
	c.Egress.MaxSteps = 2
	c.Egress.TotalBudget = "8s"
	c.SessionSticky.Enabled = true
	c.SessionSticky.TTL = "30m"
	c.SessionSticky.GCInterval = "5m"
	c.Prompt.Mode = "passthrough"
	// 请求归档保留/上限：写在这里（而不是只在 normalize 里补），否则 Default() 与
	// ParseBody 的结果不一致，RestartFields 每次保存都误报一条「需重启」。
	c.Logging.RequestArchiveRetentionDays = 7
	c.Logging.RequestArchiveMaxMB = 64
	// 记录调用来源（IP/UA）缺省开：与同族的 workbuddy2api-panel 一致（那边也是显式 true）。
	// 「显式 false 才关闭」靠这里赋值实现——JSON 里键缺席时字段保留本值，写 false 则覆盖。
	c.Logging.RequestClientInfo = true
	// T2 兜底（M2）缺省开，名单缺省放 agent-v3 已验证可用的模型。
	// 与 pool_circuit_enabled 同一套「键缺席=开」写法：Default() 先赋 true，JSON 显式 false 才关。
	enabled := true
	c.T2FallbackEnabled = &enabled
	// M4：T2 主力化缺省由 normalize() 落定——transport_priority 缺省 t2_first、
	// t2_models 缺省 ["*"]、t2_normalize_device_headers 缺省 true。
	return c
}

// normalizeT2ModelList 把模型名单规范成小写去重形态（M4）。保留 "*" 通配。
func normalizeT2ModelList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, m := range in {
		m = strings.ToLower(strings.TrimSpace(m))
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	return out
}

// DefaultT2FallbackModels 内置 agent-v3 自动兜底的缺省模型名单。
//
// 只列在 create_agent_task 通道实测可用、且底座模型一致的条目（M1 冒烟：非流式/流式/
// tool_calls/-max 全 200）。名单外的模型不会自动切 T2——宁可 503 也不把请求发到上游
// 可能不支持的通道上。
var DefaultT2FallbackModels = []string{"deepseek-v4.1-flash-1214"}

// Load 从 path 读配置，再用 TW2A_* env 覆盖。path 为空或不存在时用默认 + env。
func Load(path string) (*Config, error) {
	c := Default()
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				// 配置文件可选：不存在 → 纯默认 + env
				c = Default()
			} else {
				return nil, fmt.Errorf("read config: %w", err)
			}
		} else if err := json.Unmarshal(raw, c); err != nil {
			return nil, fmt.Errorf("parse config: %w", err)
		}
	}
	applyEnv(c)
	if err := c.normalize(); err != nil {
		return nil, err
	}
	return c, nil
}

// WriteDefault 在 path 落一份推荐配置（首次运行自动生成，省掉手工复制样例）。api_key 用
// crypto/rand 随机生成：默认监听 0.0.0.0 配空 key 会把网关裸暴露给局域网，随机密钥是安全默认。
// 返回生成的 key 供启动日志透出。已存在时 O_EXCL 原子拒绝覆盖——绝不改写用户配置，
// 所以老配置里空着 api_key 就继续空着（改文件或在面板里填都行）。
func WriteDefault(path string) (string, error) {
	raw := make([]byte, 18)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("gen api_key: %w", err)
	}
	key := "sk-" + base64.RawURLEncoding.EncodeToString(raw)
	c := Default()
	c.APIKey = key
	if err := c.normalize(); err != nil {
		return "", err
	}
	out, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal config: %w", err)
	}
	out = append(out, '\n')
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", fmt.Errorf("mkdir config dir: %w", err)
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("write config: %w", err)
	}
	if _, err := f.Write(out); err != nil {
		_ = f.Close()
		_ = os.Remove(path) // 半截 JSON 会让紧接着的 Load 直接 Fatalf，宁可当没生成过
		return "", fmt.Errorf("write config: %w", err)
	}
	if err := f.Close(); err != nil { // 不查 Close：缓冲没落盘也当写成功
		_ = os.Remove(path)
		return "", fmt.Errorf("close config: %w", err)
	}
	return key, nil
}

func applyEnv(c *Config) {
	if v := os.Getenv("TW2A_LISTEN"); v != "" {
		c.Listen = v
	}
	if v := os.Getenv("TW2A_AUTH_DIR"); v != "" {
		c.AuthDir = v
	}
	if v := os.Getenv("TW2A_STATE_FILE"); v != "" {
		c.StateFile = v
	}
	if v := os.Getenv("TW2A_DEFAULT_MODEL"); v != "" {
		c.DefaultModel = v
	}
	if v := os.Getenv("TW2A_PLAN_CREDIT"); v != "" {
		c.Cooldown.PlanCredit = v
	}
	if v := os.Getenv("TW2A_SOFT_RATE"); v != "" {
		c.Cooldown.SoftRate = v
	}
	if v := os.Getenv("TW2A_SOFT_RATE_MAX"); v != "" {
		c.Cooldown.SoftRateMax = v
	}
	if v := os.Getenv("TW2A_CHECKIN_HOURS"); v != "" {
		envHours("TW2A_CHECKIN_HOURS", v, &c.Schedule.CheckinHours)
	}
	if v := os.Getenv("TW2A_KEEPALIVE_HOURS"); v != "" {
		envHours("TW2A_KEEPALIVE_HOURS", v, &c.Schedule.KeepaliveHours)
	}
	if v := os.Getenv("TW2A_TIMEOUT_SECONDS"); v != "" {
		envInt("TW2A_TIMEOUT_SECONDS", v, &c.Upstream.TimeoutSeconds)
	}
	if v := os.Getenv("TW2A_HEADER_TIMEOUT_SECONDS"); v != "" {
		envInt("TW2A_HEADER_TIMEOUT_SECONDS", v, &c.Upstream.HeaderTimeoutSeconds)
	}
	if v := os.Getenv("TW2A_IDLE_TIMEOUT_SECONDS"); v != "" {
		envInt("TW2A_IDLE_TIMEOUT_SECONDS", v, &c.Upstream.IdleTimeoutSeconds)
	}
	if v := os.Getenv("TW2A_USER_AGENT"); v != "" {
		c.Upstream.UserAgent = v
	}
	if v := os.Getenv("TW2A_CLIENT_VERSION"); v != "" {
		c.Upstream.ClientVersion = v
	}
	if v := os.Getenv("TW2A_TLS_FINGERPRINT"); v != "" {
		c.Upstream.TLSFingerprint = v
	}
	if v := os.Getenv("TW2A_MAX_IN_FLIGHT"); v != "" {
		envInt("TW2A_MAX_IN_FLIGHT", v, &c.Pool.MaxInFlight)
	}
	if v := os.Getenv("TW2A_EXPIRING_SOON"); v != "" {
		c.Pool.ExpiringSoon = v
	}
	if v := os.Getenv("TW2A_PROMPT_MODE"); v != "" {
		c.Prompt.Mode = v
	}
	if v := os.Getenv("TW2A_PROMPT_FILE"); v != "" {
		c.Prompt.File = v
	}
}

// parseHours 解析 env 里的时点列表（"9,21" / "9 21" / "[9 21]" 都收）。
// envInt / envHours 环境变量覆盖的解析：合法才生效，非法记一行——静默回落默认值会让运维
// 以为覆盖生效了（配置文件那边策略是 fail fast，env 这里至少要说一句）。
func envInt(name, v string, dst *int) {
	n, err := strconv.Atoi(v)
	if err != nil {
		log.Printf("[config] %s=%q 不是整数，已忽略（用默认值 %d）", name, v, *dst)
		return
	}
	*dst = n
}

func envHours(name, v string, dst *[]int) {
	hours, err := parseHours(v)
	if err != nil {
		log.Printf("[config] %s=%q 不是合法时点列表，已忽略（用默认值 %v）", name, v, *dst)
		return
	}
	*dst = hours
}

func parseHours(v string) ([]int, error) {
	fields := strings.FieldsFunc(v, func(r rune) bool {
		return r == ',' || r == ' ' || r == '[' || r == ']'
	})
	out := make([]int, 0, len(fields))
	for _, f := range fields {
		n, err := strconv.Atoi(f)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

// bindsAllInterfaces listen 是否绑到所有网卡（空主机 / 0.0.0.0 / ::）。
// 解析失败时按最坏情况算：宁可多提示一句，也不让「本机免鉴权」的说明误导运维。
func bindsAllInterfaces(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return true
	}
	return host == "" || host == "0.0.0.0" || host == "::"
}

// normalize 补齐缺省、解析时长、校验范围。非法值一律 fail fast（启动/保存即报错），
// 只有"未设置"才回落默认，避免静默改变行为。
func (c *Config) normalize() error {
	var err error
	if c.PlanCreditDur, err = time.ParseDuration(c.Cooldown.PlanCredit); err != nil {
		return fmt.Errorf("cooldown.plan_credit: %w", err)
	}
	if c.SoftRateDur, err = time.ParseDuration(c.Cooldown.SoftRate); err != nil {
		return fmt.Errorf("cooldown.soft_rate: %w", err)
	}
	if c.Cooldown.SoftRateMax == "" {
		c.Cooldown.SoftRateMax = "2h"
	}
	if c.SoftRateMaxDur, err = time.ParseDuration(c.Cooldown.SoftRateMax); err != nil {
		return fmt.Errorf("cooldown.soft_rate_max: %w", err)
	}
	if c.BreakerCooldownDur, err = time.ParseDuration(c.Pool.BreakerCooldown); err != nil {
		return fmt.Errorf("pool.breaker_cooldown: %w", err)
	}
	if c.BreakerCooldownMaxD, err = time.ParseDuration(c.Pool.BreakerCooldownMax); err != nil {
		return fmt.Errorf("pool.breaker_cooldown_max: %w", err)
	}
	if c.DegradeCooldownDur, err = time.ParseDuration(c.Pool.DegradeCooldown); err != nil {
		return fmt.Errorf("pool.degrade_cooldown: %w", err)
	}
	if c.DegradeCooldownMaxD, err = time.ParseDuration(c.Pool.DegradeCooldownMax); err != nil {
		return fmt.Errorf("pool.degrade_cooldown_max: %w", err)
	}
	if c.SessionTTL, err = time.ParseDuration(c.SessionSticky.TTL); err != nil {
		return fmt.Errorf("session_sticky.ttl: %w", err)
	}
	if c.SessionGCInterval, err = time.ParseDuration(c.SessionSticky.GCInterval); err != nil {
		return fmt.Errorf("session_sticky.gc_interval: %w", err)
	}
	// 空串 = 不启用松绑（0），与「填了坏值」区分：填坏值要报错，别静默关掉。
	if s := strings.TrimSpace(c.SessionSticky.IdleTTL); s != "" {
		if c.SessionIdleTTL, err = time.ParseDuration(s); err != nil {
			return fmt.Errorf("session_sticky.idle_ttl: %w", err)
		}
		if c.SessionIdleTTL < 0 {
			return fmt.Errorf("session_sticky.idle_ttl must be >= 0")
		}
	}
	if c.Pool.ExpiringSoon != "" {
		if c.ExpiringSoonDur, err = time.ParseDuration(c.Pool.ExpiringSoon); err != nil {
			return fmt.Errorf("pool.expiring_soon: %w", err)
		}
	}
	if c.Pool.BreakerThreshold <= 0 {
		c.Pool.BreakerThreshold = 3
	}
	if c.Pool.DegradeThreshold <= 0 {
		c.Pool.DegradeThreshold = 5
	}
	if c.Pool.IdleWeightMax <= 0 {
		c.Pool.IdleWeightMax = 5
	}
	// 流式恢复：未知 mode 必须显式报错，不能静默回退 off
	// ——否则用户以为开了恢复，实际没开，断流照样丢回复。
	switch strings.ToLower(strings.TrimSpace(c.StreamRecovery.Mode)) {
	case "":
		c.StreamRecovery.Mode = "off"
	case "off", "aggregate", "hybrid":
		c.StreamRecovery.Mode = strings.ToLower(strings.TrimSpace(c.StreamRecovery.Mode))
	default:
		return fmt.Errorf("stream_recovery.mode: 未知取值 %q（只认 off / aggregate / hybrid）", c.StreamRecovery.Mode)
	}
	if c.StreamRecovery.FirstTokenTimeoutMs <= 0 {
		c.StreamRecovery.FirstTokenTimeoutMs = 10000
	}
	if c.StreamRecovery.MaxAggregateBytes <= 0 {
		c.StreamRecovery.MaxAggregateBytes = 64 << 20 // 64 MiB
	}
	if c.Pool.MaxInFlight < 0 {
		// 负数不是「不限」：池以 >0 为限流判据，夹成 0 等于把非法值静默变成最宽松档。
		log.Printf("config: pool.max_in_flight=%d 非法（负数），回退默认 3", c.Pool.MaxInFlight)
		c.Pool.MaxInFlight = 3
	}
	// 并发闸（2026-12-07）：0 是「关闭」这个有意义的显式值（= 旧行为），
	// 所以只拒负数——负数既不是「不限」也不是「关闭」，静默夹成 0 会把拼写错误
	// 变成最宽松档，必须报错让人看见。热生效，不需要重启。
	if c.Pool.GlobalMaxInFlight < 0 {
		return fmt.Errorf("pool.global_max_in_flight must be >= 0 (0 = disabled)")
	}
	if c.Pool.ModelMaxInFlight < 0 {
		return fmt.Errorf("pool.model_max_in_flight must be >= 0 (0 = disabled)")
	}
	if c.Pool.QueueCap < 0 {
		return fmt.Errorf("pool.queue_cap must be >= 0 (0 = disabled)")
	}
	if c.Pool.QueueLaneCap < 0 {
		return fmt.Errorf("pool.queue_lane_cap must be >= 0 (0 = unlimited)")
	}
	// 聚合出站速率闸（2026-12-09）：0 = 关闭（旧行为），负数同样不是「不限」，
	// 静默夹成 0 会把拼写错误变成「完全不限速」——恰恰是这一层要防的东西。
	if c.Pool.EgressRPM < 0 {
		return fmt.Errorf("pool.egress_rpm must be >= 0 (0 = disabled)")
	}
	if c.Pool.EgressBurst < 0 {
		return fmt.Errorf("pool.egress_burst must be >= 0 (0 = default 1)")
	}
	// 账号池限流（2026-12-10）：同 egress 的理由——负数不是「不限」，必须报错，
	// 否则手滑写成 -1 会被静默当成 0 关掉整层保护。
	if c.Pool.MaxActiveAccounts < 0 {
		return fmt.Errorf("pool.max_active_accounts must be >= 0 (0 = disabled)")
	}
	if c.Pool.AccountRPM < 0 {
		return fmt.Errorf("pool.account_rpm must be >= 0 (0 = disabled)")
	}
	// 精确积分回传（2026-12-19）：等待上限 0 = 用默认（400 / 2500），负数同样不是「不限」，
	// 必须报错而不是静默当默认。billing.* 启动期读取，改完需重启。
	if c.Billing.CreditsWaitStreamMS < 0 {
		return fmt.Errorf("billing.credits_wait_stream_ms must be >= 0 (0 = default 400)")
	}
	if c.Billing.CreditsWaitBodyMS < 0 {
		return fmt.Errorf("billing.credits_wait_body_ms must be >= 0 (0 = default 2500)")
	}
	if strings.TrimSpace(c.Pool.QueueWait) != "" {
		d, err := time.ParseDuration(c.Pool.QueueWait)
		if err != nil {
			return fmt.Errorf("pool.queue_wait: %w", err)
		}
		if d < 0 {
			return fmt.Errorf("pool.queue_wait must be >= 0")
		}
		c.QueueWaitDur = d
	}
	if w := strings.TrimSpace(c.Pool.PoolCircuitWindow); w != "" {
		d, err := time.ParseDuration(w)
		if err != nil {
			return fmt.Errorf("pool.pool_circuit_window: %w", err)
		}
		if d <= 0 {
			return fmt.Errorf("pool.pool_circuit_window must be > 0")
		}
		c.PoolCircuitWindowDur = d
	}
	// 显式 JSON null 会把非 nil 指针置回 nil：兜底回缺省 true，与「显式 false 才关」语义一致。
	if c.T2FallbackEnabled == nil {
		v := true
		c.T2FallbackEnabled = &v
	}
	// 旧键 t2_fallback_models（M2，弃用保留）：规范化；M4 起不再回填缺省名单
	//（缺省由 t2_models=["*"] 表达，旧键只在 t2_models 为空时作兼容别名）。
	c.T2FallbackModels = normalizeT2ModelList(c.T2FallbackModels)
	// ── M4 传输优先级枚举（transport_priority）与 T2 白名单 ──
	switch strings.ToLower(strings.TrimSpace(c.TransportPriority)) {
	case "":
		// 未显式配置：旧键 t2_fallback_enabled=false → t1_only（兼容别名）；否则缺省 t2_first。
		if c.T2FallbackEnabled != nil && !*c.T2FallbackEnabled {
			c.TransportPriority = "t1_only"
		} else {
			c.TransportPriority = "t2_first"
		}
	case "t2_first", "t1_first", "t1_only", "t2_only":
		c.TransportPriority = strings.ToLower(strings.TrimSpace(c.TransportPriority))
	default:
		return fmt.Errorf("transport_priority: 未知取值 %q（只认 t2_first/t1_first/t1_only/t2_only）", c.TransportPriority)
	}
	// t2_models：空 → 回退旧键 t2_fallback_models；仍空 → ["*"]（全模型）。
	if len(c.T2Models) == 0 && len(c.T2FallbackModels) > 0 {
		c.T2Models = append([]string(nil), c.T2FallbackModels...)
	}
	c.T2Models = normalizeT2ModelList(c.T2Models)
	if len(c.T2Models) == 0 {
		c.T2Models = []string{"*"}
	}
	c.T2ExcludeModels = normalizeT2ModelList(c.T2ExcludeModels)
	// 设备头归一化缺省 true（显式 false 才关）。
	if c.T2NormalizeDeviceHeaders == nil {
		v := true
		c.T2NormalizeDeviceHeaders = &v
	}
	// 签到 pending 窗口（2026-12-07）：空 = 旧行为（本地次日 00:00），逐字节不变。
	// 非法值 fail-closed：回落缺省并打日志——回退门槛是「配置写错不能把 pending 变成
	// 永不重置或立即过期」，宁可回到旧行为也不能让签到卡死在 pending。
	if v := strings.TrimSpace(c.Pool.CheckinPendingWindow); v != "" {
		d, derr := parseWindowDuration(v)
		if derr == nil && d <= 0 {
			// 负值/0s 能解析成 duration，但语义上不是「窗口」：负数等于立刻过期，
			// 0 等于走旧行为却带着「已配置」的假象。一律当非法回落并留痕。
			derr = fmt.Errorf("窗口必须 > 0，got %v", d)
		}
		if derr != nil {
			log.Printf("config: pool.checkin_pending_window=%q 非法（%v），回落缺省「本地次日 00:00」", v, derr)
			c.CheckinPendingWindowDur = 0
		} else if !c.Pool.CheckinDualCooldown {
			// fail-closed（2026-12-08 端到端测试发现的真实缺陷）：调度器只在双冷却打开时
			// 才读写 pending（scheduler.CheckinUID 的 `if gate.Dual` 是唯一写入点），
			// 所以「配了窗口却没开 dual」= 配了完全没生效，面板还会返回保存成功。
			// 这种静默失效比启动报错危险得多（同 egress 的立场），故直接拒绝启动/保存，
			// 让写错的人当场看到。默认路径（窗口为空）不受影响，旧行为逐字节不变。
			return fmt.Errorf("pool.checkin_pending_window=%q 需要同时开启 pool.checkin_dual_cooldown=true："+
				"pending 窗口只在双冷却下生效（不开 dual 时窗口会被忽略，签到仍按旧行为每轮重新 claim）", v)
		} else {
			c.CheckinPendingWindowDur = d
		}
	} else {
		// 清空配置必须复位解析结果。CheckinPendingWindowDur 是 `json:"-"` 的派生字段，
		// Clone/ParseBody 会原样从上一份配置带过来：只清原始串而不复位，面板保存后
		// 显示的是空（旧行为），调度器却仍按旧窗口跑——热更新静默失效。
		c.CheckinPendingWindowDur = 0
	}

	// 出口回退（方案 E）：缺省关闭；空图 = 关闭。非法边/映射 fail fast——写错地区名的
	// 边如果被悄悄丢掉，运维会以为回退开着，其实永远不生效，比启动报错危险得多。
	if c.Egress.CatalogTTL == "" {
		c.Egress.CatalogTTL = "1h"
	}
	if c.EgressCatalogTTL, err = time.ParseDuration(c.Egress.CatalogTTL); err != nil {
		return fmt.Errorf("egress.catalog_ttl: %w", err)
	}
	if c.EgressCatalogTTL <= 0 {
		return fmt.Errorf("egress.catalog_ttl must be > 0")
	}
	if c.Egress.MaxHops < 0 || c.Egress.MaxSteps < 0 {
		return fmt.Errorf("egress.max_hops/max_steps must be >= 0")
	}
	if c.Egress.MaxHops == 0 {
		c.Egress.MaxHops = 2
	}
	if c.Egress.MaxSteps == 0 {
		c.Egress.MaxSteps = 2
	}
	if c.Egress.TotalBudget == "" {
		c.Egress.TotalBudget = "8s"
	}
	if c.EgressTotalBudget, err = time.ParseDuration(c.Egress.TotalBudget); err != nil {
		return fmt.Errorf("egress.total_budget: %w", err)
	}
	if c.EgressTotalBudget < 0 {
		return fmt.Errorf("egress.total_budget must be >= 0")
	}
	if _, err := server.NewFallbackGraph(c.Egress.Edges, c.Egress.Mappings); err != nil {
		return fmt.Errorf("egress: %w", err)
	}

	// 显式 0/负数直接报错（面板填 0 就该得到"必须 > 0"，而不是被静默改成 120）；
	// 键缺席时 Default() 已给 120，所以老配置不会因此启动失败。
	if c.Upstream.TimeoutSeconds <= 0 {
		return fmt.Errorf("upstream.timeout_seconds must be > 0")
	}
	// 首字节缺省回落短超时（保"首字节前换号"语义）；流内空闲缺省走内置大值。
	if c.Upstream.HeaderTimeoutSeconds <= 0 {
		c.Upstream.HeaderTimeoutSeconds = c.Upstream.TimeoutSeconds
	}
	if len(c.Upstream.ModelHeaderTimeoutSeconds) > 0 {
		clean := make(map[string]int, len(c.Upstream.ModelHeaderTimeoutSeconds))
		for k, v := range c.Upstream.ModelHeaderTimeoutSeconds {
			key := strings.ToLower(strings.TrimSpace(k))
			if key == "" || v <= 0 || v > 3600 {
				return fmt.Errorf("upstream.model_header_timeout_seconds[%q]: 须为 1..3600 秒", k)
			}
			clean[key] = v
		}
		c.Upstream.ModelHeaderTimeoutSeconds = clean
	}
	if c.Upstream.IdleTimeoutSeconds <= 0 {
		c.Upstream.IdleTimeoutSeconds = 300
	}
	// 域名刷新周期：0 是「没填」而不是「立即/关闭」，与 timeout 那组同理，缺省补 6 小时。
	if c.Upstream.HostDiscoveryHours <= 0 {
		c.Upstream.HostDiscoveryHours = 6
	}
	// Max 面缺省补 chat_v3：MAX_FUNCTION 空串是「没填」，不是「不换面」——
	// 不换面就等于 Max 永远不生效（面板默认面上游没声明大窗口），那是个静默失效的坑。
	if strings.TrimSpace(c.Upstream.MaxFunction) == "" {
		c.Upstream.MaxFunction = "chat_v3"
	}
	if c.DefaultModel == "" {
		c.DefaultModel = "glm-5.2"
	}
	if c.Logging.RequestArchiveRetentionDays <= 0 {
		c.Logging.RequestArchiveRetentionDays = 7
	}
	if c.Logging.RequestArchiveMaxMB <= 0 {
		c.Logging.RequestArchiveMaxMB = 64
	}
	if c.Listen == "" {
		c.Listen = ":7864"
	}
	if !strings.HasPrefix(c.Listen, ":") && !strings.Contains(c.Listen, ":") {
		// 裸端口补成 ":7864" = 监听**所有网卡**，不是仅本机。默认绑定不动（线上靠它），
		// 只把后果说清楚——运维以为「7864」是本机端口时，面板其实是全网可达的。
		log.Printf("config: listen=%q 是裸端口 → 按所有网卡监听（:%s）；要仅本机请显式写 127.0.0.1:%s",
			c.Listen, c.Listen, c.Listen)
		c.Listen = ":" + c.Listen
	}
	// 空数组/null 会覆盖掉 Default() 的时点（键缺席才保留），在此补齐：
	// 空 = 未配置 → 回落默认；「禁用」一律走 *_enabled=false。
	if len(c.Schedule.CheckinHours) == 0 {
		c.Schedule.CheckinHours = []int{9}
	}
	if len(c.Schedule.KeepaliveHours) == 0 {
		c.Schedule.KeepaliveHours = []int{3}
	}
	if c.Schedule.BalanceRefreshEnabled {
		if c.Schedule.BalanceRefreshMinutes <= 0 {
			c.Schedule.BalanceRefreshMinutes = 5
		}
		c.BalanceRefreshInt = time.Duration(c.Schedule.BalanceRefreshMinutes) * time.Minute
	} else {
		c.BalanceRefreshInt = 0
	}
	if err := c.validateScheduleHours(); err != nil {
		return err
	}
	if err := validateEgressProxies(c.Egress.Proxies); err != nil {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(c.ForceTransport)) {
	case "", "t1", "t2":
		c.ForceTransport = strings.ToLower(strings.TrimSpace(c.ForceTransport))
	default:
		return fmt.Errorf("force_transport: 未知取值 %q（只认 \"\"/t1/t2）", c.ForceTransport)
	}
	return c.normalizePrompt()
}

// validateEgressProxies 在配置加载/保存时就拦住非法出口代理，而不是等到
// 热加载才在日志里发现。与 upstream.SetEgress 的校验规则保持一致
// （协议白名单、必须带主机），但这里不引 upstream 包，避免 cmd/server 依赖反向。
func validateEgressProxies(raw []string) error {
	seen := make(map[string]bool, len(raw))
	for i, s := range raw {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !strings.Contains(s, "://") {
			s = "http://" + s
		}
		u, err := url.Parse(s)
		if err != nil {
			// 不回显原文：原始串可能是 host:port:user:pass，会进日志与面板响应。
			return fmt.Errorf("egress.proxies 第 %d 项解析失败（值已隐藏）", i+1)
		}
		switch u.Scheme {
		case "http", "socks5", "socks5h":
		case "https":
			return fmt.Errorf("egress.proxies: %s 的 https 代理暂未实现，请用 http:// 或 socks5://", redactProxyURL(u))
		default:
			return fmt.Errorf("egress.proxies: %s 的协议 %q 不支持（http/socks5/socks5h）", redactProxyURL(u), u.Scheme)
		}
		if u.Host == "" {
			return fmt.Errorf("egress.proxies: %s 缺少主机", redactProxyURL(u))
		}
		id := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
		if seen[id] {
			return fmt.Errorf("egress.proxies: %s 重复（同一 scheme+host 只能出现一次）", redactProxyURL(u))
		}
		seen[id] = true
	}
	return nil
}

// redactProxyURL 去掉 userinfo 里的密码。解析失败时不要回显原文——
// 原始串里可能就是 host:port:user:pass 这种写法，错误信息会进日志和面板响应。
func redactProxyURL(u *url.URL) string {
	if u == nil {
		return "<无法解析的代理 URL>"
	}
	cp := *u
	if cp.User != nil {
		cp.User = url.User(cp.User.Username())
	}
	return cp.String()
}

// normalizePrompt 校验 prompt.mode 并按 file 加载提示词（custom/append 用）。
// mode 非法 → 报错（不静默回落某一分支）；custom/append 下 file 非空但不可读 → 报错。
func (c *Config) normalizePrompt() error {
	switch m := strings.ToLower(strings.TrimSpace(c.Prompt.Mode)); m {
	case "", "passthrough":
		c.Prompt.Mode = "passthrough"
	case "custom":
		c.Prompt.Mode = "custom"
	case "append":
		c.Prompt.Mode = "append"
	default:
		return fmt.Errorf("prompt.mode: %q 不是合法值（passthrough / custom / append）", c.Prompt.Mode)
	}
	c.PromptText = ""
	if c.Prompt.Mode == "custom" || c.Prompt.Mode == "append" {
		text, err := prompt.Load(c.Prompt.Mode, c.Prompt.File)
		if err != nil {
			return err
		}
		c.PromptText = text
	}
	return nil
}

// validateScheduleHours 校验排程时点落在 0-23，错误信息指向正确的开关。
func (c *Config) validateScheduleHours() error {
	if err := checkHourRange("schedule.checkin_hours", "checkin_enabled", c.Schedule.CheckinHours); err != nil {
		return err
	}
	return checkHourRange("schedule.keepalive_hours", "keepalive_enabled", c.Schedule.KeepaliveHours)
}

func checkHourRange(field, switchKey string, hours []int) error {
	for _, h := range hours {
		if h < 0 || h > 23 {
			return fmt.Errorf("%s: %d 不是合法小时（0-23）；如要关闭该任务请设 schedule.%s=false", field, h, switchKey)
		}
	}
	return nil
}

// Clone 复制配置（含切片），供面板读写，避免改到进程内原件。
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	cp := *c
	cp.Schedule.CheckinHours = append([]int(nil), c.Schedule.CheckinHours...)
	cp.Schedule.KeepaliveHours = append([]int(nil), c.Schedule.KeepaliveHours...)
	cp.Egress.Proxies = append([]string(nil), c.Egress.Proxies...)
	cp.T2FallbackModels = append([]string(nil), c.T2FallbackModels...)
	cp.T2Models = append([]string(nil), c.T2Models...)
	cp.T2ExcludeModels = append([]string(nil), c.T2ExcludeModels...)
	if c.T2NormalizeDeviceHeaders != nil {
		v := *c.T2NormalizeDeviceHeaders
		cp.T2NormalizeDeviceHeaders = &v
	}
	// *bool 必须深拷贝：ParseBody 的 json.Unmarshal 对非 nil 指针是原地覆盖，
	// 共享底层 bool 会把旧配置一起改掉（复审 P1）。
	if c.T2FallbackEnabled != nil {
		v := *c.T2FallbackEnabled
		cp.T2FallbackEnabled = &v
	}
	return &cp
}

// ParseBody 把面板提交的 JSON 合并进当前配置（含 api_key：面板可以改密钥，改完立即生效）。
func ParseBody(base *Config, raw []byte) (*Config, error) {
	if base == nil {
		base = Default()
	}
	c := base.Clone()
	if err := json.Unmarshal(raw, c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if err := c.normalize(); err != nil {
		return nil, err
	}
	return c, nil
}

// RestartFields 列出改了也不会热生效的字段。
//
// 排程整段都在这里：签到时点/开关/周期刷新是 scheduler 启动时读的（没有运行时 setter），
// 面板如实提示"改动需重启"，而不是假装立即生效。会话 GC 周期同理。
// ModelHeaderTimeoutDurations 把按模型的秒表转成 duration 表。
// 键在 normalize() 里已归一为小写（可带 realm: 前缀），这里直接透传。
func (c *Config) ModelHeaderTimeoutDurations() map[string]time.Duration {
	if len(c.Upstream.ModelHeaderTimeoutSeconds) == 0 {
		return nil
	}
	out := make(map[string]time.Duration, len(c.Upstream.ModelHeaderTimeoutSeconds))
	for k, v := range c.Upstream.ModelHeaderTimeoutSeconds {
		if v > 0 {
			out[k] = time.Duration(v) * time.Second
		}
	}
	return out
}

// MaxHeaderTimeoutSeconds 所有模型里的最大首字节上限：只用于 Transport 兜底，
// 真正裁决在 upstream.Client 的请求级定时器（见 SetHeaderPolicy）。
func (c *Config) MaxHeaderTimeoutSeconds() int {
	max := c.Upstream.HeaderTimeoutSeconds
	for _, v := range c.Upstream.ModelHeaderTimeoutSeconds {
		if v > max {
			max = v
		}
	}
	if max <= 0 {
		max = c.Upstream.TimeoutSeconds
	}
	if max <= 0 {
		max = 600
	}
	return max
}

func RestartFields(bound, next *Config) []string {
	out := []string{}
	if bound == nil || next == nil {
		return out
	}
	if next.Listen != bound.Listen {
		out = append(out, "listen")
	}
	if next.AuthDir != bound.AuthDir {
		out = append(out, "auth_dir")
	}
	if next.StateFile != bound.StateFile {
		out = append(out, "state_file")
	}
	if !slices.Equal(next.Schedule.CheckinHours, bound.Schedule.CheckinHours) {
		out = append(out, "schedule.checkin_hours")
	}
	if !slices.Equal(next.Schedule.KeepaliveHours, bound.Schedule.KeepaliveHours) {
		out = append(out, "schedule.keepalive_hours")
	}
	if next.Schedule.CheckinEnabled != bound.Schedule.CheckinEnabled {
		out = append(out, "schedule.checkin_enabled")
	}
	if next.Schedule.KeepaliveEnabled != bound.Schedule.KeepaliveEnabled {
		out = append(out, "schedule.keepalive_enabled")
	}
	if next.Schedule.BalanceRefreshEnabled != bound.Schedule.BalanceRefreshEnabled ||
		next.Schedule.BalanceRefreshMinutes != bound.Schedule.BalanceRefreshMinutes {
		out = append(out, "schedule.balance_refresh")
	}
	if next.SessionSticky.GCInterval != bound.SessionSticky.GCInterval {
		out = append(out, "session_sticky.gc_interval")
	}
	// session_sticky.idle_ttl 不列：它是热项。保存回调（main.go 的 sess.Apply）
	// 已经把新的 IdleTTL 交给 Router，新时长立即生效。列进这里会让面板要求一次
	// 并不需要的重启——用户点完重启，行为一个字都没变。
	// gc_interval 才是真需要重启：Apply 不收它，gcLoop 的 ticker 在启动时定死。
	if next.Pool.DailyReqCap != bound.Pool.DailyReqCap {
		out = append(out, "pool.daily_req_cap")
	}
	if next.KeyQuotaFile != bound.KeyQuotaFile {
		out = append(out, "key_quota_file")
	}
	// 请求归档整段是启动时建的（reqlog.New 之后不再重配）；request_client_info 是热项，不在此列。
	if next.Logging.RequestArchiveEnabled != bound.Logging.RequestArchiveEnabled ||
		next.Logging.RequestArchiveDir != bound.Logging.RequestArchiveDir ||
		next.Logging.RequestArchiveRetentionDays != bound.Logging.RequestArchiveRetentionDays ||
		next.Logging.RequestArchiveMaxMB != bound.Logging.RequestArchiveMaxMB {
		out = append(out, "logging.request_archive")
	}
	// 域名自动跟进的开关与周期：ticker 是启动时起的，改周期要重启；
	// 开/关同理（只影响是否起这个 goroutine）。agent_host 那两个是热项（applyUpstream 里生效）。
	if next.Upstream.HostDiscovery != bound.Upstream.HostDiscovery {
		out = append(out, "upstream.host_discovery")
	}
	if next.Upstream.HostDiscoveryHours != bound.Upstream.HostDiscoveryHours {
		out = append(out, "upstream.host_discovery_hours")
	}
	// billing 段启动期读取（billing.Client 与 credits 开关都在建 handler 时接线），
	// 改任何 billing.* 字段都要重启才生效。
	if next.Billing != bound.Billing {
		out = append(out, "billing")
	}
	return out
}

// parseWindowDuration 解析「窗口时长」串：支持 Go 原生单位（"12h"/"30m"）外加
// 日常写法 "1d"（= 24h）。为什么单独一个函数：time.ParseDuration 不认 d，而运维写
// 「1d」是很自然的事；直接报错会把一个显然的值挡在门外。
func parseWindowDuration(v string) (time.Duration, error) {
	s := strings.TrimSpace(v)
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	// 只把**末尾**的 d 换成 24h：中间出现 d（如 "1d12h"）不猜，交给 ParseDuration 报错。
	if strings.HasSuffix(s, "d") {
		n, err := strconv.ParseFloat(strings.TrimSuffix(s, "d"), 64)
		if err != nil {
			return 0, fmt.Errorf("bad day value %q", s)
		}
		return time.Duration(n * 24 * float64(time.Hour)), nil
	}
	return time.ParseDuration(s)
}

// SaveFile 原子写入配置。api_key 就写面板/文件当前的值——单一来源，不搞第二份。
func SaveFile(path string, c *Config) error {
	out := *c
	raw, err := json.MarshalIndent(&out, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
