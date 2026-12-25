// Package server 暴露 OpenAI 兼容 HTTP 接口，内部驱动 pool 挑号 + upstream 转发。
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/billing"
	"traework2api/internal/httpauth"
	"traework2api/internal/keyquota"
	"traework2api/internal/pool"
	"traework2api/internal/prompt"
	"traework2api/internal/reqlog"
	"traework2api/internal/session"
	"traework2api/internal/upstream"
	"traework2api/internal/usage"
)

// t2StreamModeWarn 一次性日志：T2 跳过 stream_recovery 聚合/混合模式的提示。
var t2StreamModeWarn sync.Once

// t2ModelAllowed 该上游模型名（config_name）是否在 T2 兜底白名单里（忽略大小写/两侧空白）。
func t2ModelAllowed(model string, list []string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return false
	}
	for _, x := range list {
		if strings.ToLower(strings.TrimSpace(x)) == m {
			return true
		}
	}
	return false
}

// t2CapableFor M4：综合 Runtime 判断某模型是否允许走 T2。
// 用 t2_models（支持 "*"）+ t2_exclude_models（最高优先）；t2_models 为空时回退旧键
// t2_fallback_models；两者都空 = 全模型允许（配合 normalize 已把 t2_models 填成 ["*"]）。
// 含图请求自 M4 图片上传链路接入后照常可走 T2（见 agent_v3_images.go），不再按图挡。
func t2CapableFor(rt Runtime, model string, hasImages bool) bool {
	_ = hasImages
	models := rt.T2Models
	if len(models) == 0 {
		models = rt.T2FallbackModels
	}
	return t2AllowedFor(model, false, models, rt.T2ExcludeModels)
}

// isHeaderTimeoutErr 首字节（响应头）超时错误：T1 文案 "header timeout after ..."、
// T2 文案 "agent_v3 header timeout after ..."，都含 "header timeout"。
// HALF_OPEN 探测失败（超时要升档重开并同请求切 T2）用这个判据把超时与其它传输错区分开。
func isHeaderTimeoutErr(err error) bool {
	if err == nil {
		return false
	}
	// 上游 HTTP 失败体里也可能出现 "header timeout" 字样：那种错误已被包装成
	// *upstream.Error（带状态码/分类），不是本地首包超时，不能当探针失败降级（复审 P2）。
	var ue *upstream.Error
	if errors.As(err, &ue) {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "header timeout")
}

// probeHeaderTimeout T1/T2 HALF_OPEN 探测用的首包超时：取模型默认与 ProbeHeaderTimeout 的较小者。
// 探测请求不能被 T1 假死卡住并锁死单飞槽（agy 方案 §3.3：收紧到 8~10s）。
func (h *Handler) probeHeaderTimeout(model string) time.Duration {
	base := h.cfg.Upstream.HeaderTimeoutFor(model)
	if pt := h.cfg.PoolCircuit.ProbeHeaderTimeoutDur(); pt > 0 && (base <= 0 || pt < base) {
		return pt
	}
	return base
}

// Config handler 依赖。
type Config struct {
	Pool         *pool.Pool
	PoolCircuit  *PoolCircuitBreaker // 池级 4011 短熔断；nil = 不启用（测试零影响）
	Upstream     *upstream.Client
	APIKey       string        // 空 = 不鉴权
	MaxRotate    int           // 单请求最多换号次数，默认 3
	RefreshSkew  time.Duration // token 预刷新窗口，默认 24h
	DefaultModel string        // 默认 glm-5.2
	PromptMode   string        // passthrough / custom / append
	PromptText   string        // custom/append 用的提示词文本
	// MaxFunction 开启 Max 上下文时把出站 function 换到哪个面（默认 chat_v3）。
	//
	// 为什么必须换面：Max 变体只在部分上游面上**声明**了更大的窗口。2026-10-15 全表实测
	// （782 条明细）——solo_work_lite（本面板默认面）12 个 __max 条目、0 个窗口更大；
	// solo_coder 36 个、0 个；而 chat_v3 20 个里 20 个更大（116k→1000k）。
	// 换面不影响可调用性（本仓 2026-10-04 已实测 function 不是约束：4 模型 × 4 轴 16/16 全 200）。
	MaxFunction string
	Session     *session.Router // 可选，会话粘性（同一会话粘同一账号）
	Panel       http.Handler    // 可选，/panel/
	Usage       *usage.Recorder // 可选，逐请求用量台账（按 账号×模型×时间片 分桶）
	// RequestLog 可选，请求级指标/归档（nil = 不记录）。RequestClientInfo 决定事件里
	// 是否填调用来源（IP/UA）——比 token 计数敏感，运营可自行决定是否落盘。
	RequestLog        *reqlog.Recorder
	RequestClientInfo bool
	// Keys 多密钥（2026-12-04）：非空时优先于 APIKey，每把可带每日请求上限。
	// 与 APIKey 同时存在时 Keys 生效（APIKey 留作单一密钥的兼容入口）。
	Keys []keyquota.Key
	// KeyQuota Key 级日用量计数器；nil = 不做 Key 级限流。
	KeyQuota *keyquota.Counter
	// QuotaTotal 百分比配额的分母（所有 key 合计的日请求总量）。
	// 0 = 未配置：此时 "30%" 这类写法解析不出绝对值，按「不限」处理。
	QuotaTotal int64
	// Billing 计费账单回查（2026-12-04）：把上游 SSE 报 0 的缓存命中，
	// 事后从 /api/v1/commercial/get_session_usage 补回来。
	// nil = 不启用。回查是**异步**的，绝不阻塞响应。
	Billing *billing.Client
	// BillingMaxConcurrency 同时在跑的回查数上限（0 = 用缺省 16）。
	// 名额满时这次回查直接跳过并计一次 skipped，不排队、不阻塞响应。
	BillingMaxConcurrency int
	// CreditsEnabled 开启后，在响应收尾前有界同步回查一次账单，把本轮**真实结算
	// 积分**写进 usage.credit（供 magpie 等下游展示）。默认 false（opt-in），
	// 且必须 Billing != nil（即配置 billing.enabled=true）才有意义。
	// 拿不到已落账的精确值时省略 credit，绝不写估算值（避免与下轮账单差分重复计费）。
	CreditsEnabled bool
	// CreditWaitStream / CreditWaitBody 流式收尾帧前 / 非流式响应前等待账单落账
	// 的上限。0 时回落到 creditWaitStreamDefault / creditWaitBodyDefault。
	CreditWaitStream time.Duration
	CreditWaitBody   time.Duration
	// StreamMode 流式失败恢复模式：off（默认，现行为）/ aggregate / hybrid。
	// 见 cmd/server/config.go 的 StreamRecovery 注释。
	StreamMode string
	// StreamFirstTokenTimeout 仅 hybrid 用：首字等待上限，超时转聚合。
	StreamFirstTokenTimeout time.Duration
	// StreamMaxAggregateBytes 聚合缓冲上限（0 = 用缺省 64 MiB）。
	StreamMaxAggregateBytes int64
	// ForceTransport 临时测试开关（M1）："t2" 强制对话/响应请求走内置 agent-v3 传输
	// （POST /api/agent/v3/create_agent_task）；"" = 默认 T1（llm_utils_chat）。
	// M2 接入熔断自动路由后由 t2_fallback_enabled + 熔断路由取代。
	ForceTransport string
	// T2FallbackEnabled 内置 agent-v3（T2）兜底总开关（M2）：true 时 T1 熔断 OPEN / 单次
	// 4011 由面板内部改走 T2；false = 旧行为（T1 OPEN 直接 503）。热生效（Runtime 同步）。
	T2FallbackEnabled bool
	// T2FallbackModels 允许自动切 T2 的模型名单（上游 config_name，忽略大小写）。
	T2FallbackModels []string
	// TransportPriority M4 传输优先级枚举：t2_first(缺省)/t1_first/t1_only/t2_only。
	// 空 = 按旧字段推断（T2FallbackEnabled=true → t1_first，否则 t1_only）。
	TransportPriority string
	// T2Models / T2ExcludeModels M4 T2 模型白名单（支持 "*"）/ 黑名单（最高优先）。
	T2Models        []string
	T2ExcludeModels []string
	// T2NormalizeDeviceHeaders M4：T2 设备头归一化（15 位 device / 64 hex machine）。
	T2NormalizeDeviceHeaders bool
	// 冷却/熔断/在途等池参数不在这里：它们在 pool.Limits（pool.ApplyLimits 热改），
	// 由 pool 自己持有，避免"参数在 handler、执行在 pool"的两处漂移。
}

// maxBodyBytes 请求体大小上限（8MB），超过返回 413。
const maxBodyBytes = 8 << 20

// errBodyTooLarge 请求体超过 maxBodyBytes。
var errBodyTooLarge = errors.New("request body too large")

// readCappedBody 读请求体并限长：三套入站协议共用同一口限（超限返回 errBodyTooLarge）。
// 用 LimitReader 在**读取前**就截断——早期 /v1/responses、/v1/messages 直接 io.ReadAll，
// 原始超大体先整个进内存才轮到检查，是持 key 即可触发的内存 DoS。
func readCappedBody(r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxBodyBytes {
		return nil, errBodyTooLarge
	}
	return body, nil
}

// Handler 主路由。
type Handler struct {
	cfg  Config
	mux  *http.ServeMux
	rtMu sync.RWMutex

	// paidMu 同时护两张表：
	//   paidFree   账号 uid → 是否 Free 付费身份（懒查一次，进程内缓存）
	//   planDenied "realm/模型" → 上游真回过 1005 的模型（进程内，不落盘）
	paidMu     sync.Mutex
	paidFree   map[string]bool
	planDenied map[string]time.Time

	// billSem 回查并发名额（复审 P1#5）。nil = 不启用回查。
	billSem chan struct{}

	// realmCat 出口目录快照（方案 E 第 1 层）。每次 fetchDynamicModels 成功时
	// 冻结一版不可变快照；跨区回退只能拿它当「目标地区有这个模型」的证据。
	// 与 dynamicModelsCache 不同：那是可变在线索引，这是请求内固定版本的只读副本。
	realmCat realmCatalogHolder

	// fallback 出口回退有向图 + 策略（方案 E 第 2/3 层）。零值 = 空图 = 关闭。
	fallback fallbackState

	// salts T2 conversation_id 的 (AccountUID, ClientKey) 级盐存储（M4 缺口①）：
	// scope 含 AccountUID+Salt → 换号换 ID、同号 4011 可换盐重试。
	salts *upstream.ConvSaltStore
}

// NewHandler 构建 handler。
func NewHandler(cfg Config) *Handler {
	if cfg.MaxRotate <= 0 {
		cfg.MaxRotate = 3
	}
	if cfg.RefreshSkew <= 0 {
		cfg.RefreshSkew = 24 * time.Hour
	}
	if cfg.DefaultModel == "" {
		cfg.DefaultModel = upstream.DefaultConfigName
	}
	if cfg.StreamMaxAggregateBytes <= 0 {
		cfg.StreamMaxAggregateBytes = 64 << 20 // 兜底缺省 64 MiB（与 config.normalize 一致）
	}
	if cfg.Upstream != nil {
		cfg.Upstream.SetT2NormalizeDeviceHeaders(cfg.T2NormalizeDeviceHeaders)
	}
	h := &Handler{cfg: cfg, mux: http.NewServeMux(), paidFree: map[string]bool{}, planDenied: map[string]time.Time{}, salts: upstream.NewConvSaltStore()}
	if cfg.Billing != nil {
		// 回查名额：够用又不至于把上游打满。0/负值退回缺省。
		n := cfg.BillingMaxConcurrency
		if n <= 0 {
			n = billConcurrencyDefault
		}
		h.billSem = make(chan struct{}, n)
	}
	h.mux.HandleFunc("POST /v1/chat/completions", h.withAuth(h.chatCompletions))
	h.mux.HandleFunc("POST /v1/responses", h.withAuth(h.responses))
	h.mux.HandleFunc("POST /v1/messages", h.withAnthropicAuth(h.messages))
	h.mux.HandleFunc("POST /messages", h.withAnthropicAuth(h.messages))
	// Claude Code 每轮都问一次输入 token 数（上下文预算），上游没有对应端点，
	// 本地估算；缺这条会回 404，客户端只能退回自己的粗估。
	h.mux.HandleFunc("POST /v1/messages/count_tokens", h.withAnthropicAuth(h.countTokens))
	h.mux.HandleFunc("POST /messages/count_tokens", h.withAnthropicAuth(h.countTokens))
	h.mux.HandleFunc("GET /v1/models", h.withAuth(h.models))
	h.mux.HandleFunc("GET /status", h.withAuth(h.status))
	h.mux.HandleFunc("GET /healthz", h.healthz)
	// 认证债务单独一条探针：用 HTTP 状态码给 Uptime Kuma / 负载均衡直接用，
	// 不必依赖 JSON path 断言（各版本面板的断言语法不一致，运维容易配错）。
	h.mux.HandleFunc("GET /healthz/auth", h.healthzAuth)
	if cfg.Panel != nil {
		mountPanel(h.mux, cfg.Panel)
	}
	return h
}

func mountPanel(mux *http.ServeMux, p http.Handler) {
	mux.Handle("/panel/", p)
	mux.HandleFunc("/panel", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/panel/", http.StatusPermanentRedirect)
	})
}

// MountPanel 在 NewHandler 之后挂上面板。
func (h *Handler) MountPanel(p http.Handler) {
	if h != nil && p != nil {
		mountPanel(h.mux, p)
	}
}

// Models 复用 /v1/models 的动态缓存与静态回退。
func (h *Handler) Models() []map[string]any { return h.modelList() }

// Runtime handler 侧可热改的设置（池参数在 pool 里，见 Config 注释）。
type Runtime struct {
	DefaultModel string
	PromptMode   string
	PromptText   string
	// MaxFunction 空 = 用 DefaultMaxFunction（chat_v3）。
	MaxFunction string
	// APIKey 空 = 不鉴权。整份 Runtime 一起套用，所以"面板里把密钥清空"也能立即生效。
	APIKey string
	// ForceTransport M1 临时测试开关（""/"t1" = T1，"t2" = 强制 T2）；热生效。
	ForceTransport string
	// T2FallbackEnabled / T2FallbackModels M2 自动切 T2 兜底（热生效）。
	T2FallbackEnabled bool
	T2FallbackModels  []string
	// M4 传输优先级与 T2 白名单/黑名单/设备头归一化（热生效）。
	TransportPriority        string
	T2Models                 []string
	T2ExcludeModels          []string
	T2NormalizeDeviceHeaders bool
	// Keys 多密钥（2026-12-04）：非空时优先于 APIKey。每项含名字与配额，
	// 名字用于配额记账（面板可读），Secrets 是给 httpauth 做常量时间比较的。
	// 为空 = 退回单 APIKey 的老行为（含「都不配 = 不鉴权」）。
	Keys []keyquota.Key
	// Quota 多密钥的日用量计数器；nil = 不做 Key 级限流。
	Quota *keyquota.Counter
	// QuotaTotal 百分比配额的**分母**（所有 key 合计的日请求总量）。
	// 0 = 未配置：此时 "30%" 这类写法解析不出绝对值，按「不限」处理。
	QuotaTotal int64
}

// keyList 返回 runtime 里的密钥明文列表与对应名字（无多密钥配置时退回单 APIKey）。
func (rt Runtime) keyList() (secrets, names []string) {
	if len(rt.Keys) > 0 {
		for _, k := range rt.Keys {
			secrets = append(secrets, k.Secret)
			names = append(names, k.Name)
		}
		return secrets, names
	}
	if rt.APIKey != "" {
		return []string{rt.APIKey}, []string{"default"}
	}
	return nil, nil
}

// quotaOf 该 Key 名字的日上限（**已解析成绝对次数**）；找不到返回 0 = 不限。
//
// 百分比形态在这里落地：以 Runtime.QuotaTotal 为分母。总量没配（<=0）时
// Resolve 返回 0 = 不限（由启动日志告警，见 main.go）。
func (rt Runtime) quotaOf(name string) int64 {
	for _, k := range rt.Keys {
		if k.Name == name {
			return k.DailyRequests.Resolve(rt.QuotaTotal)
		}
	}
	return 0
}

// DefaultMaxFunction 未配置时用哪个面上发 Max（客户端自己的主对话面）。
const DefaultMaxFunction = "chat_v3"

// maxSuffix /v1/models 里 Max 档的公开模型名后缀（<模型>-max）：选了它就等于开 Max。
// 上游内部的 __max 变体名不外发（那两个是不同层的东西，混用会让客户端抄到上游内部名）。
const maxSuffix = "-max"

// ApplyRuntime 立即改默认模型、出站提示词改写与 API 密钥（面板保存配置时调用）。
func (h *Handler) ApplyRuntime(rt Runtime) {
	h.rtMu.Lock()
	defer h.rtMu.Unlock()
	if rt.DefaultModel != "" {
		h.cfg.DefaultModel = rt.DefaultModel
	}
	h.cfg.PromptMode, h.cfg.PromptText = rt.PromptMode, rt.PromptText
	h.cfg.MaxFunction = rt.MaxFunction
	h.cfg.APIKey = rt.APIKey
	h.cfg.ForceTransport = rt.ForceTransport
	h.cfg.T2FallbackEnabled = rt.T2FallbackEnabled
	h.cfg.T2FallbackModels = rt.T2FallbackModels
	h.cfg.TransportPriority = rt.TransportPriority
	h.cfg.T2Models = rt.T2Models
	h.cfg.T2ExcludeModels = rt.T2ExcludeModels
	h.cfg.T2NormalizeDeviceHeaders = rt.T2NormalizeDeviceHeaders
	// 热生效必须同时下发给 upstream Client（复审 P0：只在 applyUpstream 设不够，
	// 面板热改也要立刻作用于后续 T2 请求）。
	if h.cfg.Upstream != nil {
		h.cfg.Upstream.SetT2NormalizeDeviceHeaders(rt.T2NormalizeDeviceHeaders)
	}
	// 多密钥：面板保存配置时一并套用（与 api_key 同一条路，热生效）。
	// 注意 Keys 用「传了就覆盖」而不是「非空才覆盖」：否则面板上清空 Keys、
	// 退回单密钥这条路径永远走不通。
	h.cfg.Keys = rt.Keys
	if rt.Quota != nil {
		h.cfg.KeyQuota = rt.Quota
	}
}

func (h *Handler) runtime() Runtime {
	h.rtMu.RLock()
	defer h.rtMu.RUnlock()
	return Runtime{
		DefaultModel: h.cfg.DefaultModel,
		PromptMode:   h.cfg.PromptMode,
		PromptText:   h.cfg.PromptText,
		MaxFunction:  h.cfg.MaxFunction,
		APIKey:       h.cfg.APIKey,
		// ForceTransport 一起读回：ApplyRuntime 写了不读等于开关失效。
		ForceTransport: h.cfg.ForceTransport,
		// T2 自动兜底（M2）：同样一起读回，否则热开关失效。
		T2FallbackEnabled: h.cfg.T2FallbackEnabled,
		T2FallbackModels:  h.cfg.T2FallbackModels,
		// M4：传输优先级与 T2 白名单/黑名单/设备头归一化（热生效，必须读回）。
		TransportPriority:        h.cfg.TransportPriority,
		T2Models:                 h.cfg.T2Models,
		T2ExcludeModels:          h.cfg.T2ExcludeModels,
		T2NormalizeDeviceHeaders: h.cfg.T2NormalizeDeviceHeaders,
		// Keys/Quota 必须在这里一起返回：只写给 cfg 不读出来，
		// authOK 拿到的永远是空表 → 配额静默失效（这是实现时真踩到的）。
		Keys:  h.cfg.Keys,
		Quota: h.cfg.KeyQuota,
		// QuotaTotal 也要一起返回：quotaOf 用它解析百分比，漏了就等于
		// 所有 "30%" 都退化成「不限」（这是 Keys 漏读同一个坑）。
		QuotaTotal: h.cfg.QuotaTotal,
	}
}

// maxFunction 出站 Max 用哪个面；没配就是 chat_v3。
func (h *Handler) maxFunction() string {
	if fn := strings.TrimSpace(h.runtime().MaxFunction); fn != "" {
		return fn
	}
	return DefaultMaxFunction
}

// applyPrompt 出站前按模式改写系统提示词；passthrough（默认）原样返回。
func (h *Handler) applyPrompt(body []byte) []byte {
	rt := h.runtime()
	switch rt.PromptMode {
	case "custom":
		return prompt.Rewrite(body, rt.PromptText)
	case "append":
		return prompt.Append(body, rt.PromptText)
	}
	return body
}

// authOK 校验 Bearer 密钥并顺带做 **Key 级日配额**判定（2026-12-04）。
//
// 与旧行为的关系：
//   - 无多密钥配置时退化为「单 APIKey」原逻辑，配额不生效（quotaOf 返回 0 = 不限）；
//   - 两者都不配 = 不鉴权，恒放行。
//
// 配额是**预占**语义：放行即 +1，不等请求结束（见 keyquota.Counter.Allow）。
// 超限时调用方回 429（与上游限流同一码，客户端天然知道要退避）。
//
// 返回 (放行, Key 名)。Key 名用于台账/面板；未鉴权时为 ""。
func (h *Handler) authOK(r *http.Request) (string, bool) {
	rt := h.runtime()
	secrets, names := rt.keyList()
	if len(secrets) == 0 {
		return "", true // 未启用鉴权（仅本机用）
	}
	name, ok := httpauth.MatchKey(r, secrets, names)
	if !ok {
		return "", false
	}
	// 单密钥（旧配置）不记配额：没配上限，也就没有记账的意义。
	if len(rt.Keys) == 0 || rt.Quota == nil {
		return name, true
	}
	allow, _, _ := rt.Quota.Allow(name, time.Now(), rt.quotaOf(name))
	return name, allow
}

func (h *Handler) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name, ok := h.authOK(r)
		if !ok {
			// 密钥本身无效与「额度用尽」是两件事，必须分开回：
			// 前者改 key 才能解决，后者等到明天就恢复（客户端可按 429 退避）。
			if name == "" {
				writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key")
				return
			}
			writeOpenAIError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "daily request quota exhausted for this API key")
			return
		}
		next(w, r)
	}
}

func (h *Handler) healthz(w http.ResponseWriter, r *http.Request) {
	accounts := h.cfg.Pool.List()
	healthy := 0
	for _, a := range accounts {
		if !a.Disabled && !a.Cooling && !a.Paused {
			healthy++
		}
	}
	// 保持 200 语义：这是**存活**探针（Docker HEALTHCHECK 直接打它），
	// 单号冷却/重启加载中都不该被判成容器死亡；无号可用由 chat 的 503 表达。
	auth := h.cfg.Pool.AuthSummary()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":             "ok",
		"healthy":            healthy,
		"total":              len(accounts),
		"reauth_required":    auth.ReauthRequired,
		"restricted":         auth.Restricted,
		"session_dead":       auth.SessionDead,
		"access_expiring_7d": auth.AccessExpiring7d,
		"access_expiring_3d": auth.AccessExpiring3d,
		"zero_credit":        auth.ZeroCredit,
		"low_credit":         auth.LowCredit,
	})
}

// healthzAuth 认证债务专用探针：0 待重登且 0 封禁才 200。
//
// 刻意不把 access_expiring_7d 计入失败：保活链路正常时会自动续期，把它变成
// 7×24 红灯会让真正的「已死待重登」被淹掉。倒计时只作为字段透出。
func (h *Handler) healthzAuth(w http.ResponseWriter, r *http.Request) {
	auth := h.cfg.Pool.AuthSummary()
	status := http.StatusOK
	if auth.ReauthRequired > 0 || auth.Restricted > 0 {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, auth)
}

func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts": h.cfg.Pool.List(),
	})
}

// ---------------------------------------------------------------------------
// 模型映射
// ---------------------------------------------------------------------------

// mapModel 将客户端传入的 model 映射为 config_name（SPEC §4.5）：
//
//	"glm-5.2"（config_name）        → 直接转发
//	"glm-5.2__dev"（内部名）        → 去掉后缀映射回 config_name
//	"auto" / ""                     → 默认模型
//	其他未知                        → 400
func (h *Handler) mapModel(model, realm string) (string, error) {
	model = strings.TrimSpace(model)
	if model == "" || model == "auto" {
		// 网页端的「TraeWork Auto Model」= 各地区各自的旗舰：国际账号上没有 glm-5.2，
		// 反之国内账号上没有 gpt-5.2。国内版保留面板里可配的默认模型。
		if realm == auth.RealmIntl {
			return upstream.DefaultConfigNameIntl, nil
		}
		return h.runtime().DefaultModel, nil
	}
	// 去掉内部名后缀（__dev / __max 等）
	base := model
	if i := strings.Index(model, "__"); i >= 0 {
		base = model[:i]
	}
	if canon, ok := h.resolveKnownModel(base); ok {
		return canon, nil
	}
	// 宽松匹配：下划线 → 横线，大小写不敏感（deepseek_v4_pro → DeepSeek-V4-Pro）
	norm := normalizeModelName(base)
	if canon, ok := h.resolveKnownModel(norm); ok {
		return canon, nil
	}
	// 上游表里没有：查客户端别名（claude-* / gpt-4o …），照社区实现的别名表做法。
	if alias, ok := aliasModel(realm, norm); ok {
		return alias, nil
	}
	return "", fmt.Errorf("unknown model %q", model)
}

// normalizeModelName 将下划线命名的内部名归一化为 config_name 风格（横线分隔）。
func normalizeModelName(s string) string {
	parts := strings.Split(s, "_")
	for i, p := range parts {
		if p == "" {
			continue
		}
		parts[i] = strings.ToUpper(p[:1]) + strings.ToLower(p[1:])
	}
	return strings.Join(parts, "-")
}

// resolveKnownModel 在模型表里按「大小写不敏感」找这个裸名，命中就返回**表里的规范 id**。
// 列表 id 带 realm 前缀（见 modelList），剥掉前缀再比：客户端带不带前缀都认。
// 客户端抄的是网页端显示名（GPT-5.4 / MiniMax-M2.7 / GLM-5.2），大小写跟表里不一样；
// 出站必须用表里的规范名，否则上游回 4001。
func (h *Handler) resolveKnownModel(model string) (string, bool) {
	for _, m := range h.modelList() {
		id, _ := m["id"].(string)
		if _, bare := resolveModel(id); strings.EqualFold(bare, model) {
			return bare, true
		}
	}
	return "", false
}

// 静态官方模型表（上游拉取失败时的回退快照）。
// 只列账号可选的官方模型：与 upstream.pickOfficialModels 同一口径，
// 不含 is_invisible_to_user 的内部子代理、custom_model_* 槽位与 summary。
// context_length 取上游 context_window_tokens.dev。
// 快照口径 = 版本码 20260811（k3 已放量）；上游的可见集合会随版本码/灰度漂移，
// 动态拉取始终是权威来源，这里只是拉不到时的兜底。
var staticModels = []map[string]any{
	{"id": "Doubao-Seed-Evolving", "object": "model", "created": 1753600000, "owned_by": "trae-solo", "context_length": 256000},
	{"id": "Doubao-Seed-2.1-Pro", "object": "model", "created": 1753600000, "owned_by": "trae-solo", "context_length": 256000},
	{"id": "Doubao-Seed-2.1-Turbo", "object": "model", "created": 1753600000, "owned_by": "trae-solo", "context_length": 256000},
	{"id": "step-5-preview", "object": "model", "created": 1753600000, "owned_by": "trae-solo", "context_length": 200000},
	{"id": "glm-5.3", "object": "model", "created": 1753600000, "owned_by": "trae-solo", "context_length": 200000},
	{"id": "glm-5.2", "object": "model", "created": 1753600000, "owned_by": "trae-solo", "context_length": 200000},
	{"id": "deepseek-v4.1-flash", "object": "model", "created": 1753600000, "owned_by": "trae-solo", "context_length": 200000},
	{"id": "DeepSeek-V4-Flash-Official", "object": "model", "created": 1753600000, "owned_by": "trae-solo", "context_length": 200000},
	{"id": "DeepSeek-V4-Pro-Official", "object": "model", "created": 1753600000, "owned_by": "trae-solo", "context_length": 200000},
	{"id": "kimi-k3", "object": "model", "created": 1753600000, "owned_by": "trae-solo", "context_length": 200000},
	{"id": "kimi-k2.7-code", "object": "model", "created": 1753600000, "owned_by": "trae-solo", "context_length": 200000},
	{"id": "kimi-k2.6", "object": "model", "created": 1753600000, "owned_by": "trae-solo", "context_length": 200000},
	{"id": "minimax-m3", "object": "model", "created": 1753600000, "owned_by": "trae-solo", "context_length": 200000},
	{"id": "qwen3.8-max", "object": "model", "created": 1753600000, "owned_by": "trae-solo", "context_length": 200000},
	{"id": "qwen-3.7-plus", "object": "model", "created": 1753600000, "owned_by": "trae-solo", "context_length": 200000},
}

// dynamicModelsCache 动态模型缓存（成功 1h / 失败负缓存 5min）。
var dynamicModelsCache struct {
	sync.RWMutex
	ids []upstream.ModelInfo
	// realmByModel 模型 → 归属地区（国际版模型国内号接不了，选号要用它过滤）。
	realmByModel map[string]string
	// pickOnlyByModel 批量视图独有（聊天配置表里没有）的模型：出站要去掉 config_name，
	// 否则上游 4001。见 upstream.ModelInfo.PickOnly 的实测说明。
	pickOnlyByModel map[string]bool
	// fnByModel 模型 → 所属通道（solo_work_lite / solo_coder）：出站 function 跟着模型走。
	fnByModel map[string]string
	// maxVariantByModel 模型 → 上游给的 __max 变体名（**只在真有更大窗口时才登记**）。
	// 键是裸 config_name，值形如 "glm-5.2__max"（原样取自上游表，不拼）。
	maxVariantByModel map[string]string
	// paidOnlyByModel 订阅专享模型（上游 identity_list 里没有 Free 身份）：
	// Free 号调它必回 1005，请求入口就拒，别烧上游也别冷却账号。
	// 键是 "realm/模型"：同一个名字两个地区档位可以不同（intl:glm-5.2 要订阅、cn:glm-5.2 免费），
	// 按裸名存会把 intl 的付费身份覆盖掉。
	paidOnlyByModel map[string]bool
	fetched         time.Time
	lastFail        time.Time
}

const (
	dynamicModelsTTL        = time.Hour
	modelsFetchFailCooldown = 5 * time.Minute
)

func (h *Handler) models(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   h.modelList(),
	})
}

// modelList 动态获取模型列表并包装成 OpenAI 格式；失败回退静态表。
// applyRate 写入基准倍率，并把「倍率 0」翻成显式 free 标记。
//
// 上游用把基准倍率压到 0 表示限时免费；倍率 0 本来就在载荷里，但前端用真值判断
// （0 在 JS 里是假值）会把它渲染成「—」，唯一的信息正好被抹掉。nil = 上游没给，
// 与「给了 0」是两件事，不能一起当限免。
func applyRate(entry map[string]any, rate *float64) {
	if rate == nil {
		return
	}
	entry["credit_rate"] = *rate
	if *rate == 0 {
		entry["free"] = true
	}
}

func (h *Handler) modelList() []map[string]any {
	if infos := h.fetchDynamicModels(); len(infos) > 0 {
		out := make([]map[string]any, 0, len(infos))
		for _, mi := range infos {
			// realm 前缀是网关路由协议（见 resolve_model.go）：两侧都带前缀，
			// 客户端把 id 原样回传就带上了地区，不用猜。
			// 地区取自条目自身：同名模型两个地区各有一条，裸名反查会混。
			realm := mi.Realm
			if realm == "" {
				realm = auth.RealmCN
			}
			entry := map[string]any{
				"id":             realm + ":" + mi.ID,
				"object":         "model",
				"created":        1753600000,
				"owned_by":       "trae-solo",
				"context_length": mi.ContextWindow,
			}
			if entry["context_length"] == 0 {
				entry["context_length"] = 131072
			}
			// 思考相关字段按上游原值透出（OpenAI 客户端忽略未知键，面板用它显示「能力 / 思考」）。
			if mi.Capability != "" {
				entry["capability"] = mi.Capability
			}
			if mi.Thinking != "" {
				entry["thinking"] = mi.Thinking
			}
			if mi.Effort != "" {
				entry["reasoning_effort_config"] = mi.Effort
			}
			// 面板模型页要用的字段：展示名 / 最大输出 / 所属通道（仅面板消费，网关客户端忽略）。
			if mi.Name != "" {
				entry["name"] = mi.Name
			}
			if mi.MaxTokens > 0 {
				entry["max_output_tokens"] = mi.MaxTokens
			}
			if mi.Function != "" {
				entry["function"] = mi.Function
			}
			// 客户端选择器视图带来的权威元数据（面板消费）：声明上下文双口径、积分倍率、
			// 多模态、以及「客户端已隐藏但本仓仍放行」的上代标记。
			if mi.ContextMax > 0 {
				entry["context_length_max"] = mi.ContextMax
			}
			// Max 可用性（网关客户端据此决定要不要发 max_context / __max 后缀）。
			// 只有上游真给了更大的窗口才报 true —— solo_work_lite 那 12 个「有 __max 名、
			// 窗口没变大」的条目报 false，否则客户端开了也不增长，属于骗人。
			if mi.MaxAvailable() {
				entry["max_available"] = true
				entry["max_model"] = mi.MaxModelName
			}
			applyRate(entry, mi.Rate)
			if mi.SupportsImage != nil {
				entry["supports_image"] = *mi.SupportsImage
			}
			if mi.Legacy {
				entry["legacy"] = true
				entry["legacy_reason"] = mi.LegacyWhy
			}
			// 订阅专享：上游 identity_list 里没有 Free(0)。Free 号调它必 1005，
			// 面板据此打「需订阅」标记，别让用户以为是自己配错了。
			if mi.PaidOnly {
				entry["paid_only"] = true
			}
			out = append(out, entry)
			// Max 档另列一条 <模型>-max：客户端直接选这个名字就能开大窗口，不必发
			// max_context —— 那个字段在 /v1/responses 与 /v1/messages 的键白名单里会被
			// 丢掉（选模型名在三个入站面上都生效）。
			if mi.MaxAvailable() {
				twin := make(map[string]any, len(entry)+1)
				for k, v := range entry {
					twin[k] = v
				}
				twin["id"] = realm + ":" + mi.ID + maxSuffix
				twin["context_length"] = mi.ContextMax
				twin["max"] = true
				out = append(out, twin)
			}
		}
		return out
	}
	return staticModels
}

// fetchDynamicModels 拉模型列表（get_detail_param），缓存 1h。
// 池里出现过的每个地区（realm）各拉一份并合并：国内版与国际版的模型表不是同一张，
// 只拉一边会让另一边的模型在 /v1/models 与 mapModel 校验里凭空消失。
func (h *Handler) fetchDynamicModels() []upstream.ModelInfo {
	dynamicModelsCache.RLock()
	if len(dynamicModelsCache.ids) > 0 && time.Since(dynamicModelsCache.fetched) < dynamicModelsTTL {
		out := dynamicModelsCache.ids
		dynamicModelsCache.RUnlock()
		return out
	}
	if !dynamicModelsCache.lastFail.IsZero() && time.Since(dynamicModelsCache.lastFail) < modelsFetchFailCooldown {
		dynamicModelsCache.RUnlock()
		return nil
	}
	dynamicModelsCache.RUnlock()

	var merged []upstream.ModelInfo
	realmByModel := map[string]string{}
	fnByModel := map[string]string{}
	pickOnlyByModel := map[string]bool{}
	maxVariantByModel := map[string]string{}
	paidOnlyByModel := map[string]bool{}
	seen := map[string]bool{}
	done := map[string]bool{} // 已拿到模型表的地区（同地区只取第一份成功的）
	var failed []string       // 拉取失败的账号，末尾统一记一次日志
	for _, acct := range h.realmReps() {
		realm := acct.Realm()
		if done[realm] {
			continue
		}
		// 只读探询不占在途名额：这里若带租约，几次列模型就会把账号占到不可用。
		infos, err := h.cfg.Upstream.FetchModels(acct)
		if err != nil {
			// 单个账号失败不能放弃整个地区：一个失效号曾让国际版 46 个模型全部从
			// /v1/models 消失，而日志里一个字都没有。继续试同地区的下一个账号。
			failed = append(failed, realm+"/"+acct.UID)
			continue
		}
		done[realm] = true
		for _, mi := range infos {
			// 订阅专享按「地区/模型」登记：同名模型两个地区档位可以不同
			// （intl:glm-5.2 要订阅、cn:glm-5.2 免费）。
			if mi.PaidOnly {
				paidOnlyByModel[realm+"/"+mi.ID] = true
			}
			// 同名模型在两个地区**都可能存在，且不是同一个东西**（deepseek-v4.1-flash /
			// minimax-m2.7 / kimi-k2.5 …）。按裸名去重会把后到的地区整份吃掉：实测 intl
			// 版这三个模型因此从 /v1/models 彻底消失（客户端能选、代理没有）。
			// 所以每个 (地区, 模型) 各留一条，地区随条目自己走（ModelInfo.Realm）。
			key := realm + "/" + mi.ID
			if seen[key] {
				continue
			}
			seen[key] = true
			mi.Realm = realm
			merged = append(merged, mi)
			// 裸名归属只记先到的那个，给「不带前缀」的请求兜底（老客户端零回归）。
			if _, ok := realmByModel[mi.ID]; !ok {
				realmByModel[mi.ID] = realm
			}
			fnByModel[key] = mi.Function
			if mi.PickOnly {
				pickOnlyByModel[key] = true
			}
			// 只登记「真有更大窗口」的：max_available=false 的模型进不了这张表，
			// 客户端就算发了 max_context 也只会被如实忽略（不会发一个上游认不出的名字）。
			if mi.MaxAvailable() {
				maxVariantByModel[key] = mi.MaxModelName
			}
		}
	}
	if len(failed) > 0 {
		log.Printf("[models] %d 个账号拉模型表失败（同地区已换号重试）: %s",
			len(failed), strings.Join(failed, ", "))
	}
	if len(merged) == 0 {
		dynamicModelsCache.Lock()
		dynamicModelsCache.lastFail = time.Now()
		dynamicModelsCache.Unlock()
		return nil
	}
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = merged
	dynamicModelsCache.realmByModel = realmByModel
	dynamicModelsCache.fnByModel = fnByModel
	dynamicModelsCache.pickOnlyByModel = pickOnlyByModel
	dynamicModelsCache.maxVariantByModel = maxVariantByModel
	dynamicModelsCache.paidOnlyByModel = paidOnlyByModel
	dynamicModelsCache.fetched = time.Now()
	dynamicModelsCache.lastFail = time.Time{}
	dynamicModelsCache.Unlock()
	// 目录证据（方案 E）：同一份结果冻结成不可变快照，供跨区回退判定使用。
	// 必须放在上面释放 dynamicModelsCache 之后——快照构造只读 merged，不需要那把锁；
	// 反过来在锁内做（并可能被下游读到）就会给「目录锁 → 取池锁」留出路径。
	h.installRealmCatalog(merged)
	return merged
}

// modelRealm 该模型归属的地区；未知返回空（= 不限制选号，交给上游判）。
// modelPickOnly 该模型是不是「只在客户端批量视图里可见」（聊天配置表没有它）。
// 是的话出站必须去掉 config_name：传了上游回 4001。
func (h *Handler) modelPickOnly(realm, model string) bool {
	dynamicModelsCache.RLock()
	defer dynamicModelsCache.RUnlock()
	return dynamicModelsCache.pickOnlyByModel[realm+"/"+model]
}

func (h *Handler) modelRealm(model string) string {
	dynamicModelsCache.RLock()
	defer dynamicModelsCache.RUnlock()
	return dynamicModelsCache.realmByModel[model]
}

// modelFunction 该模型属于哪条出站通道（solo_work_lite / solo_coder）；未知返回空（用默认）。
func (h *Handler) modelFunction(realm, model string) string {
	dynamicModelsCache.RLock()
	defer dynamicModelsCache.RUnlock()
	return dynamicModelsCache.fnByModel[realm+"/"+model]
}

// modelMaxVariant 该模型的 Max 变体名（形如 "glm-5.2__max"）；没有更大窗口时返回空。
//
// 返回的是**上游表里的原值**，不是拼出来的——全表 417 条变体名里 99 条不满足 ID+后缀
// （见 upstream.variantNames 的实测说明）。取不到就是空，调用方按「该模型没有 Max」处理。
func (h *Handler) modelMaxVariant(realm, model string) string {
	dynamicModelsCache.RLock()
	defer dynamicModelsCache.RUnlock()
	return dynamicModelsCache.maxVariantByModel[realm+"/"+model]
}

// modelPaidOnly 该模型在该地区是不是订阅专享：目录说（identity_list 里没有 Free），
// 或者上游真回过 1005（h.planDenied）。
func (h *Handler) modelPaidOnly(realm, model string) bool {
	key := realm + "/" + model
	dynamicModelsCache.RLock()
	known := dynamicModelsCache.paidOnlyByModel[key]
	dynamicModelsCache.RUnlock()
	if known {
		return true
	}
	h.paidMu.Lock()
	defer h.paidMu.Unlock()
	return time.Since(h.planDenied[key]) < planDeniedTTL
}

// planDeniedTTL 学到「1005 = 订阅专享」的有效期。与模型目录同一量级：
// 上游可能改了档位（限免活动、放量），永久记着会让一个模型再也调不回来。
const planDeniedTTL = time.Hour

// markPaidOnly 把「上游真的回了 1005」的模型学成订阅专享。
// 存在 handler 上而不是目录缓存里：目录每小时整体替换，且它是全局状态（测试之间会串）。
func (h *Handler) markPaidOnly(realm, model, uid string) {
	key := realm + "/" + model
	h.paidMu.Lock()
	h.planDenied[key] = time.Now()
	h.paidMu.Unlock()
	log.Printf("WARN: %s 调 %s 被上游 1005 拒（模型级权益），已记为订阅专享，不罚号", uid, key)
}

// accountFree 该账号是不是 Free 付费身份。查一次记住，查不到不记（下次还能再试）。
//
// 只有请求订阅专享模型时才会走到这里，所以每个账号一生最多问一次 pay_status，
// 不在热路径上。锁内发 HTTP 是故意的：这能保证 50 个并发请求只问一次上游，
// 代价是这一个请求多等一次往返（~200ms），而重复问会触发上游 3004 突发限流。
func (h *Handler) accountFree(a *auth.Auth) bool {
	h.paidMu.Lock()
	defer h.paidMu.Unlock()
	if v, ok := h.paidFree[a.UID]; ok {
		return v
	}
	id, known, err := h.cfg.Upstream.PayIdentity(a)
	if err != nil || !known {
		// 不知道就按「不是 Free」放行——老行为，最多的代价是这一次白跑。
		return false
	}
	free := id == 0
	h.paidFree[a.UID] = free
	return free
}

// realmHasPaidAccount 该地区有没有订阅档账号。有的话订阅专享模型还能试它。
func (h *Handler) realmHasPaidAccount(realm string) bool {
	for _, st := range h.cfg.Pool.List() {
		a := h.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.Realm() != realm {
			continue
		}
		if !h.accountFree(a) {
			return true
		}
	}
	return false
}

// setModelNameInBody 只换出站 model（变体名），config_name 保持裸名不动。
//
// 2026-10-15 实测：body{config_name:"glm-5.2", model:"glm-5.2__dev"|"glm-5.2__max"}
// 在 solo_work_lite / chat_v3 / solo_agent 三个面上都是 200 + 正文 + usage，
// 也就是说「变体住 model、slot 名住 config_name」这个形状上游认。
func setModelNameInBody(body []byte, modelName string) []byte {
	if strings.TrimSpace(modelName) == "" {
		return body
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	obj["model"] = modelName
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}

// setFunctionInBody 把出站 function 换成该模型所属通道（PrepareBody 不覆盖显式 function）。
func setFunctionInBody(body []byte, fn string) []byte {
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	obj["function"] = fn
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}

// realmReps 池里每个地区的**候选账号**（按 UID 升序，跳过禁用/暂停的号）。
//
// 拉模型表只读 token，不看冷却，所以冷却中的号照样能用；但**禁用/暂停的号凭据多半已失效**，
// 它们若排在地区首位且只取一个，整个地区的模型表会静默消失（见 fetchDynamicModels 的逐号重试）。
func (h *Handler) realmReps() []*auth.Auth {
	var out []*auth.Auth
	for _, st := range h.cfg.Pool.List() {
		if st.Disabled || st.Paused {
			continue
		}
		if a := h.cfg.Pool.AuthByUID(st.UID); a != nil {
			out = append(out, a)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// chat
// ---------------------------------------------------------------------------

// setModelInBody 出站 model/config_name 一起在这里定（PrepareBody 不再补默认值，见那边注释）。
//
// pickOnly=true 表示该模型只在客户端批量视图里可见、账号聊天配置表里没有它：**必须不带
// config_name**——实测传 config_name=<自己> 上游回 4001「param is invalid」，不传正常出正文
// （2026-10-04，glm-5.3-flash / qwen3.8-flash / kimi-k2.8-preview / glm-5.3-flashx）。
// 聊天配置表里有的模型（glm-5.2 等）仍照旧带 config_name=model，不动现有报文形状。
func setModelInBody(body []byte, configName string, pickOnly bool) []byte {
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	obj["model"] = configName
	if pickOnly {
		delete(obj, "config_name")
	} else if _, has := obj["config_name"]; !has {
		obj["config_name"] = configName
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}

// setSlotInBody 把 body 换成「槽位 + 具体模型」：上游拿 config_name 找槽位、
// 拿 model 找槽位里的具体模型（PrepareBody 不再覆盖显式 config_name）。
func setSlotInBody(body []byte, r upstream.SlotRoute) []byte {
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	obj["config_name"] = r.Slot
	obj["model"] = r.Model
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}

// chatRequest 请求体里要用的几个字段（解析一次，别在多处重复 peek）。
type chatRequest struct {
	Stream bool   `json:"stream"`
	Model  string `json:"model"`
	// MaxContext 网关侧显式开 Max 上下文（客户端原生写法是在模型名后加 __max，
	// 两种等价，见 chatCompletions 里的判定）。未知字段，OpenAI 客户端会忽略。
	MaxContext bool `json:"max_context"`
	// Tools 只用来数个数（面板「工具」列要的是声明量）：工具名与参数不入日志。
	Tools []json.RawMessage `json:"tools"`
}

func (h *Handler) chatCompletions(w http.ResponseWriter, r *http.Request) {
	body, err := readCappedBody(r)
	if errors.Is(err, errBodyTooLarge) {
		writeOpenAIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds 8MB limit")
		return
	}
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	var peek chatRequest
	_ = json.Unmarshal(body, &peek)
	// SSE 一旦对客户端开口（首帧心跳的注释帧也算），错误就只能以协议内 error 帧收尾，
	// 不能再回 JSON 错误体（见 ssecommit.go）。包在最外层：upstream 的注释帧/正文帧与
	// handler 的错误体都经过同一份「是否已开口」记录。
	if peek.Stream {
		w = &sseCommitWriter{ResponseWriter: w}
	}
	// 不传 model 时补全默认模型：mapModel 虽然也会兜底到默认 config_name，但那一步
	// 只决定**发出去**用什么，shownModel 仍是空 → 运行日志的 model 列、响应体的
	// model 字段都空着（升级后一直在冒这种「cn: 」空行）。补全后两处都有名字。
	if strings.TrimSpace(peek.Model) == "" {
		peek.Model = h.runtime().DefaultModel
	}
	// 声明数先落账：后面任何一步失败（400/换号耗尽）也留得下「这轮本来要用工具」。
	if tr := traceFrom(r); tr != nil {
		tr.ToolsDeclared = len(peek.Tools)
	}

	// 地区前缀（[realm:]model）在这里剥掉：后面 mapModel / 出站 body / 台账都用裸名。
	realm, bareModel := resolveModel(peek.Model)
	// 显式出口（方案 E）：Header / query 与模型前缀同级——客户端明确指定了走哪个区，
	// 这个请求就**永不回退**（前缀在下面判定，两者任一出现都算否决）。
	// 值合法时同时改路由；值非法时只否决回退、不改路由（客户端表态了，就别猜）。
	explicitRealm, explicitByHeader := explicitRealmFromRequest(r)
	// 请求记录 = 最终地区 + 客户端要的名字（-max 后缀下面会被剥掉，先留一份）。realm 要等
	// 两次兜底才定死，所以闭包复写：mapModel 报 400 提前返回时也要带上名字。
	shownModel := bareModel
	setTraceModel := func() {
		if tr := traceFrom(r); tr != nil {
			tr.Model = realm + ":" + shownModel
		}
	}
	prefixed := bareModel != peek.Model
	if !prefixed {
		if explicitRealm != "" {
			// Header/query 指定的出口优先于目录归属猜测：客户端比目录更知道
			// 自己要哪个区（例如用国内号调只有国际版才有的别名）。
			realm = explicitRealm
		} else if r := h.modelRealm(strings.TrimSpace(bareModel)); r != "" {
			// 裸名：按模型表里该名字的归属地区兜底（表里没有 = 国内版，老客户端零回归）。
			realm = r
		}
	}

	// 会话键必须在改写提示词之前取：改写会动 messages，之后取会让键漂移。
	sessKey := session.ExtractKey(body)

	// Max 上下文判定必须在 mapModel 之前：mapModel 会把 __max 后缀剥掉（那是内部名），
	// 剥完就再也看不出客户端要的是 Max 档。三种等价写法都认：max_context:true、
	// 上游内部名后缀 __max、以及 /v1/models 单独列出的公开名 <模型>-max。
	bareModel = strings.TrimSpace(bareModel)
	maxOn := peek.MaxContext ||
		strings.HasSuffix(strings.ToLower(bareModel), "__max")
	if low := strings.ToLower(bareModel); strings.HasSuffix(low, maxSuffix) {
		// -max 也是模型真名的一部分（Qwen3.8-Max 在上游表里 ID 就叫 qwen3.8-max）。
		// 剥完不是已知模型就说明它是真名，别剥——剥了会变成不存在的 qwen3.8，直接 400。
		stripped := low[:len(low)-len(maxSuffix)]
		if _, known := h.resolveKnownModel(stripped); known {
			bareModel, maxOn = stripped, true
		}
	}

	configName, err := h.mapModel(bareModel, realm)
	if err != nil {
		setTraceModel()
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	// 裸名经别名落到别的地区（如 Gemini-3.1-Pro-Preview → gemini-3.1-pro）：地区以模型为准，
	// 否则会拿国内号去接国际模型。带前缀/显式 Header 的请求由客户端定地区，不动。
	if !prefixed && !explicitByHeader {
		if r := h.modelRealm(configName); r != "" {
			realm = r
		}
	}

	// 订阅专享模型 + 该地区全是 Free 号：入口就拒。
	//
	// 上游对这类模型回 1005「plan 权益不足」，而 1005 在老逻辑里是「账号没额度」→ 冷却整号
	// 12 小时。实测（2026-10-21，单国际号）4 个免费模型连打 4/4 全 200，再打一次
	// gpt-6.1-sol 就把整个号冷却到次日，剩下 34 个能用的国际模型一起 503。
	// 计划是按模型给的，罚却是按号罚的，这里把它挡在发请求之前。
	// 判据与回退候选过滤共用 modelBlockedByPlan（同一条件只写一遍）。
	if h.modelBlockedByPlan(realm, configName) {
		log.Printf("拒绝订阅专享模型 %s：%s 地区没有订阅档账号（Free 号调它必 1005，不罚号）", configName, realm)
		writeOpenAIError(w, http.StatusForbidden, "model_requires_subscription",
			"model "+configName+" requires a paid Trae subscription; every account in this realm is a Free plan")
		return
	}

	// 台账用**解析后的**上游模型名（config_name）：客户端可能发 cn:glm-5.2 或别名，
	// 按入站原样分桶会把同一个模型在面板上拆成多行，别名还查不到单价（积分显示 —）。
	// 请求记录（tr.Model）记 realm + 客户端裸名 —— 面板上直接看得出这次走的是国内还是国际，
	// 两边口径不同是故意的。
	setTraceModel()
	peek.Model = configName

	// 入口路由（M2，2026-12-22）：按 (Transport, Model) 双桶状态决定本次请求起始传输，
	// 在选号 / 并发闸 / 排队之前判定，被拒时立刻 503 + Retry-After（T1、T2 双 OPEN 才拒）。
	//   - force_transport=t2（M1 临时测试开关）→ 直接走 T2；
	//   - 默认走 T1；T1 OPEN（或半开探测在途/本次不合格探针）时，若本模型可走 T2
	//     （t2_fallback_enabled + 白名单 + 非图片）由面板内部改走 T2，不再对外 503；
	//   - T1 HALF_OPEN 到期：合格探针（请求体 ≤ ProbeMaxBytes）占单飞探测位（Probe=true），
	//     失败由同一请求同号切 T2 兜底（不向客户端报错）。
	t2rt := h.runtime()
	forceT2 := strings.EqualFold(strings.TrimSpace(t2rt.ForceTransport), "t2")
	// M4：传输优先级枚举（t2_first 缺省 / t1_first / t1_only / t2_only）；空按旧 M2 字段推断。
	priority := effectiveTransportPriority(t2rt.TransportPriority, t2rt.T2FallbackEnabled)
	// 含图只检测一次：跨区换模型时白名单按目标模型重算，但图片是请求本身的属性。
	hasImages := upstream.ChatBodyHasImages(body)
	// 含图不再强制 T1：T2 已接图片上传链路（get_resource_upload_url → PUT → commit，
	// 见 agent_v3_images.go）；此前「含图硬禁 T2」是在 T2 不支持图片时的防丢图措施，
	// 现在 CN 号 T1 全被拒（4011）时带图请求只能靠 T2 活。
	t2Capable := forceT2 || t2CapableFor(t2rt, configName, hasImages)
	var cd CircuitDecision
	if forceT2 {
		cd = h.cfg.PoolCircuit.BeginT(TransportT2, configName)
	} else {
		probeOK := len(body) <= h.cfg.PoolCircuit.ProbeMaxBodyBytes()
		cd = h.cfg.PoolCircuit.RoutePriority(priority, configName, t2Capable, probeOK)
	}
	if !cd.Allow {
		h.writeCircuitOpen(w, cd, configName)
		return
	}
	circuitProbe := cd.Probe
	startTransport := cd.Transport
	if startTransport == "" {
		startTransport = TransportT1
	}
	probeActive := false
	probeTransport, probeModel := startTransport, configName
	// 兜底释放必须**无条件注册**：入口探针与跨区探针都会置 probeActive，
	// 客户端取消/容量满/panic 等提前退出路径都要把占位放掉，否则目标模型的
	// HALF_OPEN 单飞槽会永久悬空（复审 P0）。正常收口会先把 probeActive 置 false。
	defer func() {
		if probeActive {
			h.cfg.PoolCircuit.ReleaseProbeT(probeTransport, probeModel)
		}
	}()
	if circuitProbe {
		// HALF_OPEN 单飞探测：本跳最多试 1 个号，失败不连撞。
		// 探测失败重开（Record4011T/FailProbeT/Success）会清占位；其余失败在**首跳
		// 探测尝试收口时立即释放**（probeActive=false）——不能把释放拖到同号切 T2 /
		// 跨区回退之后，否则会误清下一轮探针的占位（复审 P1）。
		probeActive = true
	}
	maxRotate := h.cfg.MaxRotate

	// 出站报文一律从**入站原始 body** 构造：换区时会用同一份 origBody 重建，
	// 不在上一轮出站结果上叠加（槽位/通道/function 都是地区相关的）。
	// 显式拷贝一份：即使某个改写函数复用了底层数组，也不会污染重建源。
	origBody := append([]byte(nil), body...)
	body, maxApplied := h.buildOutboundBody(origBody, outboundSpec{realm: realm, configName: configName, maxOn: maxOn}, sessKey)
	// Max 上下文：两种开法等价——模型名后缀 __max（客户端原生写法，mapModel 会把后缀
	// 剥掉，所以判定必须在剥之前用 bareModel）或请求体 max_context:true。
	//
	// 没有更大窗口的模型**如实忽略**并留日志，不报错也不硬发：上游表里 solo_work_lite
	// 面有 12 个条目带 __max 名却与 dev 同窗口，发了等于没发，报错又会让客户端白挂。
	if maxOn {
		if maxApplied {
			log.Printf("[max] uid入站模型=%s 出站 model=%s function=%s", configName, h.modelMaxVariant(realm, configName), h.maxFunction())
		} else {
			log.Printf("WARN: [max] %s 没有更大的 Max 窗口（上游表无 __max 或与 dev 同窗口），本请求按默认档发出", configName)
		}
	}

	tried := map[string]bool{}
	var lastErr error
	// capacityErr 记「健康号都在忙」造成的失败（新并发闸开启时才可能出现）：
	// 这种情况一个号都没试过，结尾要回 429 + Retry-After，而不是谎报 503。
	var capacityErr error
	// 延迟归因账本（方案 B）：失败先记在这里，只有换号后完整成功才结算。
	// 请求结束（成功已结算/耗尽/取消）时把剩下的丢弃——没有反例就不定罪。
	// 开关关闭时账本为 nil（noteFailure 直接走旧的即时记账），行为与旧版逐位一致。
	var bl *blameLedger
	if h.cfg.Pool != nil && h.cfg.Pool.Limits().DeferredBlame {
		bl = &blameLedger{}
	}
	defer h.discardBlames(bl, traceFrom(r))
	// 出口序列（方案 E）：第一跳永远是入站地区；后面的跳必须有图 + 目录证据 +
	// 客户端未显式指定出口。空图/开关关闭/显式出口时 hops 为空 —— 下面就是原来的
	// 单区轮转，行为逐位不变。
	pending := h.fallbackSnapshot()
	fallbackAt := time.Now()
	var hops []FallbackStep
	if pending.Enabled() && !prefixed && !explicitByHeader {
		catalogState := pending.CatalogState(fallbackAt)
		hops = pending.Steps(realm, configName, false, fallbackAt)
		if len(hops) > 0 {
			// fail-open 真的生效了（目录不可用但仍有回退）：必须打 WARN，否则运维
			// 只会看到「回退在工作」，不知道每一步都是没有目录证据的盲跳。
			if catalogState == "stale" || catalogState == "missing" {
				log.Printf("WARN egress fallback: 目录证据不可用（%s），catalog_fail_open=true，"+
					"按 edges 继续回退 %s:%s 备选出口 %d 个（目标模型未经目录验证）",
					catalogState, realm, configName, len(hops))
			}
			log.Printf("[fallback] %s:%s 备选出口 %d 个（图v%d 目录v%d）",
				realm, configName, len(hops), pending.Graph.Version(), pending.Catalog.Version())
		}
	}

	type egressTarget struct{ realm, model string }
	targets := make([]egressTarget, 0, 1+len(hops))
	targets = append(targets, egressTarget{realm: realm, model: configName})
	for _, st := range hops {
		targets = append(targets, egressTarget{realm: st.Realm, model: st.Model})
	}

	for hi, tgt := range targets {
		hopBody := body
		hopPeek := peek
		hopSess := sessKey
		if hi > 0 {
			// 总时限只挡「开始新的出口」，不硬砍正在跑的流。
			if pending.Policy.TotalBudget > 0 && time.Since(fallbackAt) > pending.Policy.TotalBudget {
				log.Printf("[fallback] 总时限 %v 用尽，停止后续出口", pending.Policy.TotalBudget)
				break
			}
			// 目标地区「订阅专享 + 无槽位旁路」必回 1005：跳过，别把另一个号也罚一遍。
			// 这里只读内存目录，不查 pay_status（回退路径不联网）。
			if h.fallbackBlockedByPlan(tgt.realm, tgt.model) {
				log.Printf("[fallback] 跳过 %s:%s（目录标记订阅专享，且无槽位旁路）", tgt.realm, tgt.model)
				continue
			}
			// 换区必须从**原始请求**重建报文（不能用上一跳改写过的 body）。
			// 粘性键按出口分域，但分域键只用于本地的选号/绑定，不写进上游报文：
			// 把 \x00exit:xxx 塞进 session_id 会让上游的会话归并/账单看到一个
			// 从未返回过的 id，是跨区路径不该引入的副作用。
			hopSess = sessionKeyForExit(sessKey, tgt.realm)
			hopBody, _ = h.buildOutboundBody(origBody,
				outboundSpec{realm: tgt.realm, configName: tgt.model, maxOn: maxOn}, sessKey)
			hopPeek.Model = tgt.model
			if tr := traceFrom(r); tr != nil {
				tr.Model = tgt.realm + ":" + shownModel
			}
			log.Printf("[fallback] 换区 %s:%s → %s:%s（第 %d 跳，目录v%d 图v%d）",
				realm, configName, tgt.realm, tgt.model, hi, pending.Catalog.Version(), pending.Graph.Version())
		}
		capacityErr = nil
		noHealthy := false
		var hopErr error
		// 本跳是否可走 T2：首跳用入口结论；跨区按**目标模型**重算白名单（复审 P1：
		// 不能拿首跳 configName 的结论去决定 tgt.model 的传输）。
		hopT2Capable := t2Capable
		if hi > 0 {
			hopT2Capable = forceT2 || t2CapableFor(t2rt, tgt.model, hasImages)
		}
		// M2 传输状态：首跳用入口路由结果；跨区回退的目标模型是另一个桶，
		// 必须按目标模型再过一次熔断闸——否则 T1/T2 双 OPEN 时会被跨区路径击穿（复审 P1）。
		hopTransport := startTransport
		hopProbe := false
		if hi > 0 {
			var hopCD CircuitDecision
			if forceT2 {
				hopCD = h.cfg.PoolCircuit.BeginT(TransportT2, tgt.model)
			} else {
				probeOK := len(hopBody) <= h.cfg.PoolCircuit.ProbeMaxBodyBytes()
				hopCD = h.cfg.PoolCircuit.RoutePriority(priority, tgt.model, hopT2Capable, probeOK)
			}
			if !hopCD.Allow {
				log.Printf("[fallback] 跳过 %s:%s（目标传输熔断中 state=%s）", tgt.realm, tgt.model, hopCD.State)
				lastErr = &upstream.Error{Kind: upstream.ErrSoftRate, Status: http.StatusServiceUnavailable,
					Msg: "pool_circuit_open: target transport circuit open for " + tgt.model}
				continue
			}
			hopTransport = hopCD.Transport
			if hopTransport == "" {
				hopTransport = TransportT1
			}
			if hopCD.Probe {
				// 本跳单飞探针：与入口探针同语义（收紧首包超时、失败同请求切 T2 不报错）。
				// 上一跳若因「无可用号」提前收口而留下未释放的探针占位，必须先放掉，
				// 否则换成本跳探针后旧占位永远悬空（复审 P1 的同类生命周期问题）。
				if probeActive {
					h.cfg.PoolCircuit.ReleaseProbeT(probeTransport, probeModel)
				}
				probeActive = true
				probeTransport = hopTransport
				probeModel = tgt.model
				hopProbe = true
			}
		}
		// 总预算（agy 方案 §3.2）：T1→T2 同号切换与换号共享 maxRotate，不放大请求数。
		attempts := 0
		probePending := false
		if hi == 0 {
			probePending = circuitProbe
		} else if hopProbe {
			probePending = true
		}
		hopMaxRotate := maxRotate
		if probePending && hopMaxRotate > 1 {
			// 单飞探针（入口或跨区）：本跳只试 1 个号，失败不连撞。
			// 注意判据是 probePending 而不是 hopProbe——首跳探针同样要收紧，
			// 但不能反过来把 maxRotate 本身改写掉（那会连带锁死后续跨区跳的轮转上限，复审 P2）。
			hopMaxRotate = 1
		}
		for attempts < hopMaxRotate {
			attempts++
			// 按地区 + 按模型选号：国际版模型只有国际号能做，反之亦然；
			// 该号刚在这个模型上吃过 429 的也跳过（上游 429 只限一个模型）。
			acct, release, acqErr := h.acquireAccount(r.Context(), tried, hopSess, tgt.realm, tgt.model, hopTransport)
			if acqErr != nil {
				// 客户端已经走了：不写响应（写了也没人收），直接收口。
				// 排队中取消是最常见的一条，绝不能把它记成「容量不足」去 429。
				if errors.Is(acqErr, context.Canceled) || errors.Is(acqErr, context.DeadlineExceeded) {
					return
				}
				if errors.Is(acqErr, pool.ErrNoHealthy) {
					noHealthy = true
					break // 本区没有可用号 → 可以换区；没有下一跳就结尾回 503
				}
				// 容量满（429）：号都在忙，不是「本区没有」。没试到任何号，
				// 换号轮转也没意义，且换区只会把另一个地区的并发额度一起打满。
				capacityErr = acqErr
				break
			}
			if acct == nil {
				break
			}
			tried[acct.UID] = true
			if tr := traceFrom(r); tr != nil && tr.Account == "" {
				tr.Account = accountLabel(acct.UID, acct.Nickname)
			}
			// defer 而不是顺序调用：attempt 内任何 panic（上游客户端、续写器）都会跳过顺序
			// 调用，把这一号的在途名额永久漏掉；闭包让每个号各 defer 一次。
			var done bool
			var err error
			attemptTransport := hopTransport
			// 入口单飞探针只属于首跳首次尝试；T1/T2 探针都要收紧首包超时、
			// 超时都要升档重开（复审 P0：原条件漏掉 T2 探针，导致 T2 假死锁死单飞槽）。
			probeThis := probePending
			probePending = false
			switched := false
			t2Probed := false
			t2SaltRetried := false
			recordAttempt4011 := func(transport string, e error) {
				if e == nil || !circuitErrIs4011(e) {
					return
				}
				// M4 缺口①：T2 首包前撞 4011 → 轮换该账号会话盐，同号换盐重试时
				// conversation_id 立刻换新（4011 强绑定创建账号的旧 ID）。
				if transport == TransportT2 {
					var ep uint32
					if t := traceFrom(r); t != nil {
						ep = t.SaltEpoch
					}
					h.rotateT2Salt(acct.UID, hopSess, ep)
				}
				if h.cfg.PoolCircuit == nil {
					return
				}
				var seCounted *upstream.SOLOStreamError
				if errors.As(e, &seCounted) && seCounted.Code == 4011 {
					return // 流内 4011 已由 handleStreamErrorT 记过，避免同一尝试双计数
				}
				h.cfg.PoolCircuit.Record4011T(transport, hopPeek.Model, acct.UID)
			}
			func() {
				defer release()
				done, err = h.attempt(r.Context(), w, acct, hopBody, hopPeek, hopSess, traceFrom(r), shownModel, bl, attemptTransport, probeThis)
				if !done {
					// 先记账（HTTP 级 4011 / 探针超时升档）再释放探针占位：Record4011T
					// 在 HALF_OPEN 下要靠 probeInFlight 判断「探针失败立刻升档」，顺序
					// 反了会漏判并打开并发抢探针的竞态窗口（复审 P1）。
					recordAttempt4011(attemptTransport, err)
				}
				if probeThis && probeActive {
					// 首跳探测尝试收口：FailProbeT 必须在释放之前（它要看到 probeInFlight），
					// 释放必须在切 T2 / 跨区之前（复审 P1：否则会误清下一轮探针）。
					if !done && err != nil && isHeaderTimeoutErr(err) {
						// 必须与占位/释放用同一桶键（probeTransport/probeModel）：
						// buildOutboundBody 可能改写模型名，用 hopPeek.Model 会打错桶（复审 P2）。
						h.cfg.PoolCircuit.FailProbeT(probeTransport, probeModel)
					}
					h.cfg.PoolCircuit.ReleaseProbeT(probeTransport, probeModel)
					probeActive = false
				}
				if done || err == nil {
					return
				}
				// T2 首包前 4011：先同号换盐重试一次（trae2api-hub #41/#42：4011 可能
				// 绑定 conversation_id，换新盐 = 换新 conversation_id；只一次，防放大）。
				// 盐已在上面的 recordAttempt4011 里轮换，重进 attempt 就会用新 ID。
				// 探针不参与（单飞探针只试这一次）；同样吃 attempts 预算。
				if !t2SaltRetried && attemptTransport == TransportT2 && circuitErrIs4011(err) &&
					!errors.Is(err, upstream.ErrEgressLimited) && !isRequestLevelError(err) &&
					!probeThis && attempts < hopMaxRotate {
					t2SaltRetried = true
					attempts++
					done, err = h.attempt(r.Context(), w, acct, hopBody, hopPeek, hopSess, traceFrom(r), shownModel, bl, TransportT2, false)
					if done {
						return
					}
					recordAttempt4011(TransportT2, err)
					if err == nil {
						return
					}
				}
				// M4 同号切传输（方案 §3.1/§3.3）：首包前撞 4011（单次即切，不等凑 4 号）
				// 或 HALF_OPEN 探针失败 → 复用当前账号租约立刻改走兜底传输，不换号。
				//   - t2_first（缺省）：起点 T2 → 兜底 T1（T1 恒 capable，不受白名单限制）；
				//   - t1_first（M2 旧行为）：起点 T1 → 兜底 T2（需 hopT2Capable）；
				//   - t1_only / t2_only / forceT2：无兜底，直接返回由外层换号/报错。
				fallbackTransport := ""
				if !forceT2 {
					switch priority {
					case TransportPriorityT2First:
						if attemptTransport == TransportT2 {
							fallbackTransport = TransportT1
						}
					case TransportPriorityT1First:
						if attemptTransport == TransportT1 && hopT2Capable {
							fallbackTransport = TransportT2
						}
					}
				}
				if fallbackTransport == "" {
					return
				}
				if !circuitErrIs4011(err) && !(probeThis && isHeaderTimeoutErr(err)) {
					return
				}
				if errors.Is(err, upstream.ErrEgressLimited) || isRequestLevelError(err) {
					return
				}
				// 总预算共享不放大：切传输也吃一次 MaxRotate；唯一例外是探针兜底
				// （探针失败不能让客户端报错，maxRotate=1 时也要给它一次兜底）。
				// 预算先查再 BeginT：否则超预算时会把兜底的 HALF_OPEN 探针位带上又
				// 立刻释放，白白制造一次状态跃迁（复审 P2）。
				if !probeThis && attempts >= hopMaxRotate {
					return
				}
				d2 := h.cfg.PoolCircuit.BeginT(fallbackTransport, hopPeek.Model)
				if !d2.Allow {
					return
				}
				if !probeThis {
					attempts++
				}
				switched = true
				attemptTransport = fallbackTransport
				if d2.Probe {
					// 兜底也处于 HALF_OPEN：本次顺带当它的单飞探针；成功/4011 由
					// RecordSuccessT/Record4011T 关桶，其余失败由这里释放占位。
					t2Probed = true
					defer h.cfg.PoolCircuit.ReleaseProbeT(fallbackTransport, hopPeek.Model)
				}
				done, err = h.attempt(r.Context(), w, acct, hopBody, hopPeek, hopSess, traceFrom(r), shownModel, bl, attemptTransport, d2.Probe)
				if done {
					return
				}
				recordAttempt4011(attemptTransport, err)
				if d2.Probe && isHeaderTimeoutErr(err) {
					h.cfg.PoolCircuit.FailProbeT(fallbackTransport, hopPeek.Model)
				}
			}()
			if switched {
				// 本请求剩余轮转直接走兜底传输（不再回试失败的起点）。
				hopTransport = attemptTransport
			}
			if done {
				// 已经写给客户端（含流式已下发数据帧后的就地收尾）：
				// 无论成败都不能再换区——客户端已经看到一部分回答了。
				return
			}
			if err != nil {
				// 4011 与探针失败的熔断记账已在闭包内按「本次尝试的传输」完成
				// （recordAttempt4011 / FailProbeT），这里不再重复记，避免双计数。
				// 本机出口速率闸挡住：**立刻停，不换号、不换区**。
				// 令牌是出口级的，换哪个号都要等同一个桶，继续轮转只会
				// 把剩下的号各等 30s（复审 P1-1：原先会一路轮转到底，最后
				// 报成「账号都不可用」的 503，客户端既等不到也看不懂）。
				// 直接 429 + Retry-After，客户端按标准退避重试。
				if errors.Is(err, upstream.ErrEgressLimited) {
					w.Header().Set("Retry-After", strconv.Itoa(h.cfg.Upstream.EgressRetryAfterSeconds()))
					writeOpenAIError(w, http.StatusTooManyRequests,
						"rate_limit_exceeded",
						"本机出口速率闸：请求过于频繁，请稍后重试")
					return
				}
				// 调用方参数错（4xx，与账号无关，同 4001/4011 那一类）：如实回上游状态码，
				// 不再换号——换号只会把每个号都罚一次降权，最后还谎报成「号都不可用」。
				var ue *upstream.Error
				if errors.As(err, &ue) && (ue.Kind == upstream.ErrClient || ue.Kind == upstream.ErrNone) {
					// 参数类错误只回原话，出站报文形状要留一行：上游说「param is invalid」
					// 时，没有形状就只能猜是哪个字段（2026-11-04 astrbot 4001 实测）。
					t := traceFrom(r)
					tid := ""
					if t != nil {
						tid = t.ID
					}
					log.Printf("WARN: 上游请求级错误 rid=%s model=%s status=%d err=%s body=%s",
						tid, shownModel, ue.Status, ue.Msg, bodyShape(hopBody))
					writeOpenAIError(w, ue.Status, "upstream_rejected", ue.Msg)
					return
				}
				hopErr = err
				lastErr = err
			}
			if t2Probed {
				// T2 探针已失败（升档 OPEN 或已释放回 HALF_OPEN）：本跳不能再用
				// 其他号直接打 T2 绕过熔断门禁，退出本跳轮转（复审 P2）。
				break
			}
		}
		// 本跳未消费的探针占位（拿到探针位却因 ErrNoHealthy/容量满提前 break，
		// 或跨区换了目标模型）必须立刻释放，不能拖到整条请求结束——否则上一跳
		// 模型的半开探测会被整条跨区请求阻塞（复审 P1）。
		if probeActive {
			h.cfg.PoolCircuit.ReleaseProbeT(probeTransport, probeModel)
			probeActive = false
		}
		if hi+1 >= len(targets) {
			break
		}
		// 换区只看「本区是否真的耗尽」：一个号都没拿到（ErrNoHealthy），或拿到号但全失败。
		// 容量满不算耗尽；请求级错误（参数/模型不存在）换区也会被同一份请求再拒一次，
		// 更不能跨区——这两种情况都停在原地区。
		if capacityErr != nil || isRequestLevelError(hopErr) {
			break
		}
		if !noHealthy && hopErr == nil {
			break
		}
	}
	// 上游明确说是「这个模型/通道不行」（4001 参数、4011 通道限流…）时，
	// 别再报「账号都不可用」——号是好的，是请求本身被上游拒了。照实回上游的原话。
	// 4011 现在按模型级软冷却处理（见 solosse.go）：全池都撞 4011 时仍回 429 + 上游原话，
	// 不要退化成「账号都不可用」的 503。
	if lastErr != nil {
		var se *upstream.SOLOStreamError
		if errors.As(lastErr, &se) && (se.Kind() == upstream.ErrNone ||
			(se.Kind() == upstream.ErrSoftRate && se.Code == 4011)) {
			t := traceFrom(r)
			tid := ""
			if t != nil {
				tid = t.ID
			}
			log.Printf("WARN: 上游请求级错误 rid=%s model=%s err=%s body=%s",
				tid, shownModel, se.Error(), bodyShape(body))
			writeOpenAIError(w, http.StatusTooManyRequests, "upstream_rejected", se.Error())
			return
		}
	}
	// 请求已取消（客户端断开/超时）：没人收响应，不再写错误体，也不再排队。
	if r.Context().Err() != nil {
		return
	}
	if capacityErr != nil && lastErr == nil {
		// 健康号都在忙 / 排队满 / 排队超时：429 + Retry-After，让客户端按退避重试
		// （而不是以为号都挂了）。错误码分开，便于客户端与面板区分「该等」与「该退避」。
		code := "capacity_exceeded"
		switch {
		case errors.Is(capacityErr, pool.ErrQueueFull):
			code = "queue_full"
		case errors.Is(capacityErr, pool.ErrQueueTimeout):
			code = "queue_timeout"
		}
		w.Header().Set("Retry-After", "1")
		writeOpenAIError(w, http.StatusTooManyRequests, code,
			"upstream capacity saturated (all healthy accounts busy): "+capacityErr.Error())
		return
	}
	msg := "all accounts unavailable (cooling/disabled)"
	if lastErr != nil {
		msg += ": " + lastErr.Error()
	}
	writeOpenAIError(w, http.StatusServiceUnavailable, "no_healthy_account", msg)
}

// bodyShape 描述出站报文形状：上游回「param is invalid」时，状态码与文案都指不出是
// 哪个字段，只有键名、角色序列、消息里多余字段、内容块类型、工具名能定位。
// 只列形状，正文不进日志。
func bodyShape(body []byte) string {
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil {
		return fmt.Sprintf("%dB(不可解析)", len(body))
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	roles := map[string]int{}
	odd := map[string]int{}
	parts := map[string]int{}
	msgs, _ := obj["messages"].([]any)
	for _, mi := range msgs {
		m, _ := mi.(map[string]any)
		roles[fmt.Sprint(m["role"])]++
		for k := range m {
			switch k {
			case "role", "content", "tool_calls", "tool_call_id", "name":
			default:
				odd["msg."+k]++
			}
		}
		if arr, ok := m["content"].([]any); ok {
			for _, pi := range arr {
				p, _ := pi.(map[string]any)
				parts[fmt.Sprint(p["type"])]++
			}
		}
	}
	names := make([]string, 0, 8)
	if ts, ok := obj["tools"].([]any); ok {
		for _, ti := range ts {
			t, _ := ti.(map[string]any)
			fn, _ := t["function"].(map[string]any)
			names = append(names, fmt.Sprint(fn["name"]))
		}
	}
	sort.Strings(names)
	return fmt.Sprintf("%dB keys=%v msgs=%d roles=%v 多余字段=%v 内容块=%v tools=%v",
		len(body), keys, len(msgs), roles, odd, parts, names)
}

// acquireAccount 挑一个账号并占用在途名额（租约版）：会话粘性命中优先，否则按权重挑。
//
// 返回的 release 必须在这次尝试结束（无论成败、含 panic）后调用一次——在途名额泄漏
// 会把账号慢慢挤出池（达到 max_in_flight 后不再可选）。release 走 ReleaseLease，
// 幂等且引用原 entry：账号在请求结束前被删掉时，全池计数不会漏。
//
// 错误语义（见 pool.AcquireLease）：
//   - pool.ErrNoHealthy → 没有可用账号，调用方回 503（旧语义）；
//   - pool.ErrCapacity   → 健康号都在忙（全池闸/账号×模型闸满），调用方回 429；
//   - 其它（排队相关）同样按 429 处理。
func (h *Handler) acquireAccount(ctx context.Context, tried map[string]bool, sessKey, realm, model, transport string) (*auth.Auth, func(), error) {
	sticky := ""
	if sessKey != "" && h.cfg.Session != nil {
		if uid, ok := h.cfg.Session.Resolve(sessKey); ok && !tried[uid] {
			sticky = uid
		}
	}
	res, err := h.cfg.Pool.AcquireLease(ctx, pool.AcquireRequest{
		Tried:     tried,
		Realm:     realm,
		Model:     model,
		Sticky:    sticky,
		Transport: transport,
	})
	if err != nil {
		if res.StickyDropped && sessKey != "" && h.cfg.Session != nil {
			// 粘住的号不可用（冷却/禁用/在途满/地区不符）→ 解绑，本轮重新分配。
			h.cfg.Session.Unbind(sessKey)
		}
		return nil, func() {}, err
	}
	if res.StickyDropped && sessKey != "" && h.cfg.Session != nil {
		// 粘住的号没选中（容量满等）→ 解绑，否则下一轮还会拿着它重试。
		h.cfg.Session.Unbind(sessKey)
	}
	lease := res.Lease
	return res.Auth, func() { h.cfg.Pool.ReleaseLease(lease) }, nil
}

// attempt 对一个账号跑一次完整尝试：预刷新 token → 出站 → 分类记账 → 写响应。
//
// done=true 表示响应已写给客户端，调用方必须停止轮转；err 非 nil 表示这次尝试失败、
// 可以换下一个号（错误只用于最终 503 的说明文案）。
// shown 是回给客户端的模型名（剥掉地域前缀的客户端名字，可能带 -max）；peek.Model
// 到这一步已是内部 config_name，只能进台账，不能拿去回显。
func (h *Handler) attempt(ctx context.Context, w http.ResponseWriter, acct *auth.Auth, body []byte, peek chatRequest, sessKey string, tr *reqTrace, shown string, bl *blameLedger, transport string, probe bool) (bool, error) {
	refreshed, err := h.cfg.Upstream.RefreshTokenIfNeeded(acct, h.cfg.RefreshSkew)
	if err != nil {
		// 本机出口速率闸挡住（刷新请求同样要过出口令牌）：不是账号的问题。
		// 这里若按下面 else 分支记 NoteError，等于「自己的限速把健康号罚下线」；
		// 原样上抛，外层识别 ErrEgressLimited 后直接 429、不轮转（复审 P1）。
		if errors.Is(err, upstream.ErrEgressLimited) {
			return false, err
		}
		var ue *upstream.Error
		if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead {
			// 一次 401 不杀号：连续 NoteSessionDead 达阈值才禁用（阈值见 pool）。
			h.cfg.Pool.NoteSessionDead(acct.UID)
		} else {
			// token 刷新失败不是一次对话调用，不计用量；但账号本身有问题，按罚号记一次。
			h.cfg.Pool.NoteError(acct.UID)
		}
		return false, err
	}
	if refreshed {
		if err := acct.SaveAtomic(); err != nil {
			// refreshToken 每次换票都**轮换**：新值只有落盘成功才算真到手。写失败就只留在
			// 内存里，重启后拿旧 token 去换 → 上游判失效 → 账号被自动禁用，日志里查不到原因。
			log.Printf("token 落盘失败 uid=%s（重启后需重新登录该账号）: %v", acct.UID, err)
		}
		// 刷新成功 = 号还活着，清连续失效计数（没有真刷新就不清，否则每请求清零，
		// 连续计数永远到不了禁用阈值）。
		h.cfg.Pool.ClearSessionDead(acct.UID)
	}

	attemptStart := time.Now()
	var (
		rc       io.ReadCloser
		status   int
		respBody []byte
		terr     error
		t2req    *upstream.AgentV3Request
	)
	if tr != nil {
		tr.Transport = transport
	}
	isT2 := transport == TransportT2
	if isT2 {
		// M1 临时测试开关 force_transport=t2：改走内置 agent-v3（create_agent_task）。
		// body 是 buildOutboundBody 后的出站 OpenAI 方言报文体：messages/tools 原样可用；
		// 模型键取 peek.Model（裸 config_name，与 sidecar 的 MODEL_KEY 同口径）；
		// effort 沿用 sidecar 口径（显式 reasoning_effort 优先，否则 -max/__max → extra_high）。
		payload := map[string]any{}
		if jerr := json.Unmarshal(body, &payload); jerr != nil {
			// 本地出站体解析失败与账号无关：ErrNone 让外层直接终止，不换号、不罚号、
			// 也不把失败记到随机选中的 acct.UID 账上。
			return false, &upstream.Error{Kind: upstream.ErrNone, Status: http.StatusBadGateway,
				Msg: "agent-v3: outbound body is not a JSON object"}
		}
		eff := upstream.AgentV3Effort(shown, payload)
		if eff != "extra_high" {
			if m, ok := payload["model"].(string); ok && m != "" {
				if e2 := upstream.AgentV3Effort(m, payload); e2 == "extra_high" {
					eff = e2
				}
			}
		}
		// ExplicitSession 只收客户端显式会话标识：sessKey 可能是本地内容派生键（d- 前缀），
		// 直接喂给 agent-v3 会让不同对话撞同一个 conversation_id；派生路径交给
		// BuildAgentV3Request 按首条用户消息自行推导稳定 UUID。
		explicitSess := ""
		if sessKey != "" && !session.IsDerived(sessKey) {
			explicitSess = sessKey
		}
		// M4 conversation_id scope：必含 AccountUID + Salt（缺口①，社区 trae2api-hub #39 /
		// dsh #1400：conversation_id 绑定创建账号，跨号复用必 4011 并级联全池冷却）。
		// ClientKey 取 SessionSticky key，否则用本次 reqID（每次独立）。
		convScope := ""
		if acct.UID == "" {
			// 防御底线：AccountUID 为空时禁用空 scope 派生全局共享 ID，退化为随机 UUID。
			log.Printf("WARN: agent-v3 T2 请求 AccountUID 为空，conversation_id 退化为随机（禁空 scope 共享）")
			convScope = "anon:" + ugUUIDForScope()
		} else {
			clientKey := sessKey
			if clientKey == "" || session.IsDerived(clientKey) {
				clientKey = ""
			}
			if clientKey == "" {
				// 无显式会话键：用请求内随机盐，绝不写全局盐表（复审 P0：一次性 reqID
				// 会打爆有界表并驱逐活跃长会话的盐）。同请求 4011 时由外层切 T1 兜底。
				convScope = "trae-v3:" + acct.UID + ":nosess:" + ugUUIDForScope()
			} else {
				salt, epoch := h.salts.Get(acct.UID, clientKey)
				convScope = "trae-v3:" + acct.UID + ":" + clientKey + ":" + salt
				if tr != nil {
					tr.SaltEpoch = epoch // 4011 回调用它做 CAS 轮换
				}
			}
		}
		av3, berr := upstream.BuildAgentV3Request(acct, payload, upstream.AgentV3Options{
			ModelKey:        peek.Model,
			Effort:          eff,
			ExplicitSession: explicitSess,
			SessionScope:    convScope,
			UploadImage: func(data []byte, mime string) (string, error) {
				return h.cfg.Upstream.UploadImage(acct, data, mime)
			},
		})
		if berr != nil {
			var ae *upstream.AgentV3Error
			if errors.As(berr, &ae) {
				// 本地不可表达（一期含图等）：请求级 400，不罚号、不换号、不记账号失败账。
				return false, &upstream.Error{Kind: upstream.ErrNone, Status: http.StatusBadRequest, Msg: ae.Msg}
			}
			// 本地模板/序列化异常：同样与账号无关（ErrNone），避免被外层当 ErrServer 换号罚号。
			return false, &upstream.Error{Kind: upstream.ErrNone, Status: http.StatusBadGateway, Msg: berr.Error()}
		}
		t2req = av3
		if probe {
			rc, status, respBody, terr = h.cfg.Upstream.AgentV3StreamWithHeaderTimeout(acct, av3.Body, peek.Model, h.probeHeaderTimeout(peek.Model))
		} else {
			rc, status, respBody, terr = h.cfg.Upstream.AgentV3Stream(acct, av3.Body, peek.Model)
		}
	} else if probe {
		// HALF_OPEN 探针：收紧首包超时（agy 方案 §3.3），T1 假死时尽快改走 T2。
		rc, status, respBody, terr = h.cfg.Upstream.ChatStreamWithHeaderTimeout(acct, body, h.probeHeaderTimeout(peek.Model))
	} else {
		rc, status, respBody, terr = h.cfg.Upstream.ChatStream(acct, body)
	}
	if terr != nil {
		_ = h.noteUsageT(acct.UID, peek.Model, transport, attemptStart, false, nil, tr)
		// 本机出口速率闸挡住：这是**我们自己的限速**，既不是账号的问题也不是上游故障。
		// 走下面的 ErrServer 分支会把这个号记进 breaker（连败达阈就出池），
		// 等于「自己限速把健康号罚下线」，必须单独放行。
		// 换号也没用：令牌是出口级的，换哪个号都要等同一个桶，所以原样上抛。
		if errors.Is(terr, upstream.ErrEgressLimited) {
			return false, terr
		}
		if probe && isHeaderTimeoutErr(terr) {
			// HALF_OPEN 探针首包超时 = T1 假死（端点级），不是账号故障：不罚号。
			// 调用方会 FailProbeT 升档重开并同请求切 T2 兜底。
			return false, terr
		}
		// 传输层失败与 5xx 同族：同样先进 blame，等换号成功再定罪。
		h.noteFailureT(acct.UID, peek.Model, transport, upstream.ErrServer, bl)
		return false, terr
	}
	if status >= 400 {
		kind := upstream.Classify(status, string(respBody))
		_ = h.noteUsageT(acct.UID, peek.Model, transport, attemptStart, false, nil, tr)
		// T2 的 4011（含 HTTP 403 access_rejected）走封顶 15 分钟的阶梯软冷却：
		// soft_rate_max（缺省 2h）会把健康号按端点级拒绝锁死两小时。
		if kind == upstream.ErrSoftRate && transport == TransportT2 &&
			upstream.BusinessCodeOf(string(respBody)) == 4011 {
			h.cfg.Pool.CooldownSoft4011ModelT(acct.UID, transport, peek.Model, "4011 rate limit")
		} else {
			h.noteFailureT(acct.UID, peek.Model, transport, kind, bl)
		}
		return false, &upstream.Error{Kind: kind, Status: status, Msg: string(respBody)}
	}

	if peek.Stream {
		// 纯聚合模式（stream_recovery.mode=aggregate）：先把整条回复攒完，
		// 成功后才合成 SSE 下发。断流/流内错误都发生在下发之前 → 可以无损换号。
		// 代价是 TTFT 变成完整回答耗时，默认关闭。
		// 纯聚合：直接攒完再下发。
		if isT2 && (h.cfg.StreamMode == "aggregate" || h.cfg.StreamMode == "hybrid") {
			t2StreamModeWarn.Do(func() {
				log.Printf("[agent-v3] T2 暂未接入 stream_recovery.mode=%s，先按直通流式处理（M1 已知限制）", h.cfg.StreamMode)
			})
		}
		if !isT2 && h.cfg.StreamMode == "aggregate" {
			// 聚合期间整条回答还没生成完，客户端会静默十几秒。补注释帧保活，
			// 否则 Codex/ZCode 这类客户端会以为连接僵死而主动断开
			// （headKeepaliveInterval 当初就是为同一个原因加的）。
			kw := newKeepaliveWriter(w, upstream.HeadKeepaliveInterval())
			defer kw.Stop()
			return h.attemptAggregated(ctx, kw, acct, body, peek, rc, attemptStart, tr, shown, sessKey, bl, transport)
		}
		// 混合：先预读到「首字出现」或「超时」为止。
		//   首字来得快 → 退回真流式（TTFT 与 off 模式一致，rc 已被包成
		//   「已缓冲 + 剩余」，下游 ContinueReader 照常工作）；
		//   迟迟不来 → 此时客户端一个字节都还没收到，转聚合以保留换号能力。
		// 关键：不重发请求，预读到的字节原样交给下游继续消费。
		if !isT2 && h.cfg.StreamMode == "hybrid" {
			pf := upstream.PrefetchFirstToken(rc, h.cfg.StreamFirstTokenTimeout, h.cfg.StreamMaxAggregateBytes)
			if pf.Err != nil || pf.TimedOut {
				// 超时或预读失败：转聚合（失败时聚合侧会立刻报错 → 换号）。
				// 预取阶段同样是静默窗口，补保活。
				kw := newKeepaliveWriter(w, upstream.HeadKeepaliveInterval())
				defer kw.Stop()
				return h.attemptAggregated(ctx, kw, acct, body, peek, pf.Reader, attemptStart, tr, shown, sessKey, bl, transport)
			}
			rc = pf.Reader // 看到首字：走真流式
		}
		if !isT2 {
			h.cfg.Pool.NoteSuccessModelT(acct.UID, transport, peek.Model)
		}
		// 流内业务错误（1005 plan/5xx 等）→ 冷却账号，错误信息注入 SSE。
		streamErr := false
		stat := &upstream.StreamStat{}
		// 精确积分结算：终态 done 写收尾帧前同步查一次账单（有界 400ms）。
		// 结果暂存，供 noteUsage 后的缓存回填复用，避免再打一次账单。
		var settledTC billing.TurnCredit
		settledOK := false
		// 只有功能**实际启用**时才挂钩（M1）：credits_enabled=false 时 stat.SettleUsage
		// 保持 nil，solosse 走既有帧序（usage 挂 finish 帧），零行为变化。
		if h.cfg.CreditsEnabled && h.cfg.Billing != nil {
			stat.SettleUsage = func(u map[string]any) {
				sw, _ := h.creditWaits()
				if tc, ok := h.settleTurnCredit(ctx, acct, body, stat, u, sw); ok {
					settledTC, settledOK = tc, true
				}
			}
		}
		onErr := func(se *upstream.SOLOStreamError) {
			streamErr = true
			h.handleStreamErrorT(acct.UID, peek.Model, transport, se, bl)
		}
		var usg map[string]any
		var serr error
		var t2dec *upstream.AgentV3Decoder
		if isT2 {
			// T2：agent-v3 SSE → 统一 EventDecoder → 同一套 OpenAI SSE / 记账引擎。
			// 不包 ContinueReader：agent-v3 是 128k 输出，没有 SOLO 32000 硬截断。
			t2dec = upstream.NewAgentV3Decoder(rc, t2req.AllowedNames)
			usg, serr = upstream.StreamDecoderWithErrorModel(w, t2dec, onErr, stat, shown)
			_ = t2dec.Close() // 关闭 rc
			// 流没走到 turn_completion / done 就结束（客户端断开、4011/1005 错误帧、
			// 截断、空流）→ 上游任务还在跑：尽力 interrupt，别让它继续占这个号的并发。
			h.interruptT2IfUnfinished(acct, t2dec)
		} else {
			// 截断自动续写（见 upstream/continue.go）：SOLO 32000 硬截断（done 仍报 stop）
			// 时同账号同模型补发「已输出内容+续写指令」，多段拼成一条客户端可见流；
			// 续写失败/显式限额/工具分片 → 自动降级为旧行为（截断终态）。
			cont := upstream.NewContinueReader(h.cfg.Upstream, acct, body, rc)
			usg, serr = upstream.StreamWithErrorModel(w, cont, onErr, stat, shown)
			cont.Close()
			rc.Close()
		}
		if tr != nil {
			tr.ToolCalls = stat.ToolCalls
		}
		// 空流（上游 200 但零模型事件）：这次尝试一个字节都没写给客户端，
		// 换号重试比把空回复当成功更合适（照 Trae2api-cn 的「首事件前空响应可重试」）。
		// 注意不能算 NoteError：空转不是账号故障，罚它会白白把好号熔断掉。
		if errors.Is(serr, upstream.ErrEmptyStream) {
			_ = h.noteUsageT(acct.UID, peek.Model, transport, attemptStart, false, nil, tr)
			return false, serr
		}
		// T2 流在 turn_completion 前中断但已有正文：streamOptsDec 已补 finish_reason=length
		// 终态并写出了数据帧（响应已提交）→ 只能就地收尾，绝不能换号（换号会往同一条
		// 已提交的 200 流里再拼一套帧）。usage 按失败记。
		if errors.Is(serr, upstream.ErrAgentV3Truncated) {
			_ = h.noteUsageT(acct.UID, peek.Model, transport, attemptStart, false, usg, tr)
			if sessKey != "" && h.cfg.Session != nil {
				h.cfg.Session.Unbind(sessKey)
			}
			return true, nil
		}
		// 首包门（照 agent2api forward.rs 的 prefetch_head）：流内错误落在第一帧、
		// 一个字节都还没写出时，solosse 只把它交回来、不写下发 —— 这次尝试对客户端
		// 完全透明，换号重试即可（账号已在 onErr 里按分类罚过）。
		if serr != nil {
			var se *upstream.SOLOStreamError
			if errors.As(serr, &se) {
				_ = h.noteUsageT(acct.UID, peek.Model, transport, attemptStart, false, nil, tr)
				return false, serr
			}
		}
		// 传输层失败（读错误 / 首字节超时 / 上游断连）：一个数据帧都没写给客户端就换号——
		// 这条流对客户端还不存在，换号是最干净的恢复。
		// 判据必须是 dataCommitted（写过真正的数据帧），不是 committed（写过任意字节）：
		// 首帧心跳会先写 `: keepalive` 注释帧，那时客户端一个字都还没收到，完全来得及换号。
		// 2026-12-06 修正：此前用 committed，等于让一个纯保活帧把重试能力吃掉。
		// 已经下发过数据帧就只能就地收尾；solosse 在上抛前已补了截断终态，客户端拿到的是
		// 一个说得清的结果（finish_reason=length），不会停在半截。
		if serr != nil {
			if c, ok := w.(interface{ dataCommitted() bool }); ok && !c.dataCommitted() {
				_ = h.noteUsageT(acct.UID, peek.Model, transport, attemptStart, false, nil, tr)
				return false, serr
			}
		}
		// 流内 error 事件走 onErr 回调后 serr 仍是 nil，所以成败要看**两处**：返回的 err
		// 与回调有没有触发过。不看回调会把 1005 记成成功；反过来拿「有没有 token_usage」
		// 当判据又会把「正文完整但没给 usage」的回复记成失败并解绑会话粘性。
		ok := serr == nil && !streamErr
		scope := h.noteUsageT(acct.UID, peek.Model, transport, attemptStart, ok, usg, tr)
		if ok && isT2 {
			// T2 首事件可能是裸 JSON 错误（4011/1005）或空流，成功必须等整条流确认没有流内错误。
			h.cfg.Pool.NoteSuccessModelT(acct.UID, transport, peek.Model)
		}
		if ok {
			// 池级 4011 短熔断：完整成功（流走完且无流内错误）→ 让 HALF_OPEN 探测收敛 CLOSED。
			if h.cfg.PoolCircuit != nil {
				h.cfg.PoolCircuit.RecordSuccessT(transport, peek.Model)
			}
			// 完整成功（流走完且没有流内错误）才结算延迟归因：半截流不算反例。
			h.settleBlame(bl, acct.UID, peek.Model, tr)
			// 缓存命中回填：只有成功且有 usage 才查（失败轮没有账单）。
			// 账单口径的 session_id 优先取上游 metadata，其次取客户端自报（复审 P1#4：
			// 不能用粘性路由键 sessKey——那里塞的是 conversation_id，账单查不到）。
			billSess := h.billingSessionID(body, stat.SessionID)
			if settledOK {
				// 缓存命中已随 usage 由上面 noteUsage 计过一次（settleTurnCredit 写进了
				// usage.cache_read_input_tokens），这里不能再 AddCacheHit，否则 CH/CHN 双计。
				if h.cfg.Billing != nil {
					h.cfg.Billing.AlignDelta(h.cfg.Upstream.AgentBaseFor(acct), acct.UID, billSess, settledTC.TotalIn, settledTC.TotalCR)
				}
			} else {
				h.backfillCacheHitT(acct.UID, peek.Model, transport, billSess, scope, usg)
			}
			h.bindSession(sessKey, acct.UID)
		} else if sessKey != "" && h.cfg.Session != nil {
			h.cfg.Session.Unbind(sessKey)
		}
		return true, nil
	}

	var (
		resp map[string]any
		stat *upstream.StreamStat
	)
	if isT2 {
		// T2 非流式：agent-v3 事件解码器聚合（同一个字节上限 StreamMaxAggregateBytes）。
		dec := upstream.NewAgentV3Decoder(upstream.CappedReadCloser(rc, h.cfg.StreamMaxAggregateBytes), t2req.AllowedNames)
		resp, stat, err = upstream.AggregateDecoderStat(dec)
		_ = dec.Close()
		h.interruptT2IfUnfinished(acct, dec)
	} else {
		// 非流式也走续写器：`Aggregate` 的 finish_reason 初值就是 "stop"，且它没有
		// 「见过 done 吗」的概念 —— 上游干净 EOF 不给 done、或撞 cap 假报 stop 时，
		// 非流式会把半个回答当完整答复写回（流式那侧的三种救援一个都不生效）。
		// ContinueReader 产出的是 SOLO SSE，Aggregate 正好吃这个格式；它补的
		// done{"finish_reason":"length"} 会被聚合成 length，客户端据此知道输出被截断。
		cont := upstream.NewContinueReader(h.cfg.Upstream, acct, body, rc)
		resp, stat, err = upstream.AggregateStat(cont)
		cont.Close()
		rc.Close() // 已完全消费，立即释放上游连接（防轮转 continue 泄漏 body）
	}
	if err != nil {
		var se *upstream.SOLOStreamError
		if errors.As(err, &se) {
			// 流内错误与 HTTP 级错误走同一张分类表（handleStreamError→noteFailure），
			// 同时由 handleStreamError 统一记池级 4011 熔断，避免与旋转循环双计数。
			_ = h.noteUsageT(acct.UID, peek.Model, transport, attemptStart, false, nil, tr)
			h.handleStreamErrorT(acct.UID, peek.Model, transport, se, bl)
			return false, err
		}
		if errors.Is(err, upstream.ErrEmptyStream) || errors.Is(err, upstream.ErrAgentV3Truncated) {
			// 同上：空转/未收尾可换号重试，但不算账号故障（不 NoteError）。
			_ = h.noteUsageT(acct.UID, peek.Model, transport, attemptStart, false, nil, tr)
			return false, err
		}
		_ = h.noteUsageT(acct.UID, peek.Model, transport, attemptStart, false, nil, tr)
		writeOpenAIError(w, http.StatusBadGateway, "upstream_parse", err.Error())
		return true, err
	}
	h.settleBlame(bl, acct.UID, peek.Model, tr)
	h.cfg.Pool.NoteSuccessModelT(acct.UID, transport, peek.Model)
	if h.cfg.PoolCircuit != nil {
		h.cfg.PoolCircuit.RecordSuccessT(transport, peek.Model)
	}
	if tr != nil {
		tr.ToolCalls = toolCallCount(resp)
	}
	usg2 := usageOf(resp)
	scope2 := h.noteUsageT(acct.UID, peek.Model, transport, attemptStart, true, usg2, tr)
	billSess2 := h.billingSessionID(body, stat.SessionID)
	// 非流式：noteUsage 之后、writeJSON 之前同步结算（复审 P2：防止被覆写）。
	// 拿到精确值就直接复用其缓存增量并跳过异步回填（复审 P1-5）。
	_, cwb := h.creditWaits()
	if tc, ok := h.settleTurnCredit(ctx, acct, body, stat, usg2, cwb); ok {
		if tc.CacheRead > 0 && h.cfg.Usage != nil {
			h.cfg.Usage.AddCacheHitT(scope2, acct.UID, peek.Model, transport, tc.CacheRead)
		}
		if h.cfg.Billing != nil {
			h.cfg.Billing.AlignDelta(h.cfg.Upstream.AgentBaseFor(acct), acct.UID, billSess2, tc.TotalIn, tc.TotalCR)
		}
	} else {
		h.backfillCacheHitT(acct.UID, peek.Model, transport, billSess2, scope2, usg2)
	}
	h.bindSession(sessKey, acct.UID)
	// 上游聚合响应里 model 恒为空串（SOLO 不透传）；OpenAI 规范要求回显客户端要的
	// 模型名，部分 SDK 会拿它做校验/路由，空着会踩坑。
	resp["model"] = shown
	writeJSON(w, http.StatusOK, resp)
	return true, nil
}

// attemptAggregated aggregate / hybrid 两种模式的统一实现：
// 先把整条回复聚合完，成功后才合成 SSE 下发。
//
// 两种模式的区别只在**入口**：hybrid 会先做一次首字预取（PrefetchFirstToken），
// 首字来得快就直接退回真流式（TTFT 不受影响），迟迟不来才进到这里。
// 到了这里，语义完全一致——断流/流内错误都还没下发任何数据帧，可以无损换号。
//
// 返回 (true, nil) 表示已写给客户端；返回 (false, err) 表示这次尝试失败，调用方可换号。
func (h *Handler) attemptAggregated(ctx context.Context, w http.ResponseWriter, acct *auth.Auth, body []byte,
	peek chatRequest, src io.ReadCloser, attemptStart time.Time, tr *reqTrace,
	shown, sessKey string, bl *blameLedger, transport string) (bool, error) {

	if src == nil {
		return false, errors.New("aggregate: nil upstream body")
	}
	// 必须包 ContinueReader：SOLO 有 32000 硬截断（done 仍报 stop），
	// 那种情况是「该续写」而不是「该换号」。不包的话聚合模式会把半截
	// 回答当完整答复下发——比 off 模式还差（off 模式会续写）。
	// ContinueReader 在 SOLO SSE 层之下，两种模式共用同一份。
	cont := upstream.NewContinueReader(h.cfg.Upstream, acct, body, src)
	resp, stat, aerr := upstream.AggregateStatCapped(cont, h.cfg.StreamMaxAggregateBytes)
	src.Close()
	if aerr != nil {
		// 一个数据帧都没写，换号对客户端完全透明。
		// 空流不算账号故障（同真流式那条：罚号会把好号白白熔断）。
		if !errors.Is(aerr, upstream.ErrEmptyStream) {
			var se *upstream.SOLOStreamError
			if errors.As(aerr, &se) {
				h.handleStreamErrorT(acct.UID, peek.Model, transport, se, bl)
			}
		}
		_ = h.noteUsageT(acct.UID, peek.Model, transport, attemptStart, false, nil, tr)
		return false, aerr
	}
	if tr != nil {
		tr.ToolCalls = stat.ToolCalls
	}
	usg := usageOf(resp)
	h.settleBlame(bl, acct.UID, peek.Model, tr)
	h.cfg.Pool.NoteSuccessModelT(acct.UID, transport, peek.Model)
	if h.cfg.PoolCircuit != nil {
		h.cfg.PoolCircuit.RecordSuccessT(transport, peek.Model)
	}
	// 聚合 SSE 的 credit 必须在收尾 chunk 写出前补进 usage：挂到 stat 钩子，
	// 由 StreamAggregated 在收尾帧前回调（有界 400ms）。
	var aggTC billing.TurnCredit
	aggOK := false
	// 只在功能实际启用时才挂钩（M1）；否则聚合 SSE 也保持既有帧序。
	if h.cfg.CreditsEnabled && h.cfg.Billing != nil {
		stat.SettleUsage = func(u map[string]any) {
			sw, _ := h.creditWaits()
			if tc, ok := h.settleTurnCredit(ctx, acct, body, stat, u, sw); ok {
				aggTC, aggOK = tc, true
			}
		}
	}
	// 合成并下发。走到这里已经确定成功，失败只能是写客户端断连。
	if werr := upstream.StreamAggregated(w, resp, stat, shown); werr != nil {
		_ = h.noteUsageT(acct.UID, peek.Model, transport, attemptStart, true, usg, tr)
		return true, nil // 已下发，不能再换号
	}
	scope := h.noteUsageT(acct.UID, peek.Model, transport, attemptStart, true, usg, tr)
	billSess := h.billingSessionID(body, stat.SessionID)
	if aggOK {
		// 同上：聚合路径的 noteUsage 在 StreamAggregated 之后，已计入写进 usage 的命中数。
		if h.cfg.Billing != nil {
			h.cfg.Billing.AlignDelta(h.cfg.Upstream.AgentBaseFor(acct), acct.UID, billSess, aggTC.TotalIn, aggTC.TotalCR)
		}
	} else {
		h.backfillCacheHitT(acct.UID, peek.Model, transport, billSess, scope, usg)
	}
	h.bindSession(sessKey, acct.UID)
	return true, nil
}

// noteFailure 按错误类型记账（HTTP 级与流内错误共用这一张表）：
//   - 1005 权益不足 → 计划硬冷却（plan_credit）；
//   - 429/4008 限流 → 软冷却（指数退避到 soft_rate_max）；
//   - 401 session 失效 → 连续达阈值才禁用；
//   - 5xx → 熔断计数；
//   - 其余 4xx（参数/404 等）→ 降权计数，不罚号；
//   - ErrNone（模型/参数问题，如 4001）→ 不记账：与账号无关，写进去只会污染状态。
//
// 延迟归因（bl != nil）只覆盖「5xx / 其余 4xx」两族：先记进请求账本，等换号后
// 完整成功再一次性结算。429/401/1005 语义独立，仍在各自分支即时生效。
func (h *Handler) noteFailure(uid, model string, kind upstream.ErrKind, bl *blameLedger) {
	h.noteFailureT(uid, model, TransportT1, kind, bl)
}

// noteFailureT 同 noteFailure，按 transport 隔离模型软冷却键（M2：T1 撞 429 不连坐 T2）。
func (h *Handler) noteFailureT(uid, model, transport string, kind upstream.ErrKind, bl *blameLedger) {
	switch kind {
	case upstream.ErrNone:
		// no-op
	case upstream.ErrClient:
		// 调用方 4xx（参数/未识别的业务码，11101 这类）与账号无关：罚号只会把好号推向
		// 降权→熔断，而真正该做的是把上游状态码如实回给调用方（见 chatCompletions 的
		// fail-fast 分支）。
		// no-op
	case upstream.ErrPlanLimit:
		// 1005 是**模型级**拒绝（「这个模型的权益你的档没有」），不是账号没额度：
		// 实测同一账号上，订阅专享模型回 1005 的同时几十个免费模型照常 200
		// （intl:gpt-6.1-sol、intl:Dola-Seed-2.0-Code 各一次，两次都把整个地区冷了 12h，
		// 其中一次让国际号 17 天没成功过一次）。
		// 计划按模型给、罚却按号罚，罚错的代价是整个地区不可用，罚对只省一次失败调用，
		// 所以一律不罚号：把这个模型学成「该地区订阅专享」，下一轮入口直接 403。
		realm := ""
		if a := h.cfg.Pool.AuthByUID(uid); a != nil {
			realm = a.Realm()
		}
		h.markPaidOnly(realm, model, uid)
	case upstream.ErrSoftRate:
		// 429 只限**账号×模型**：实测同一账号上，被限流的模型回 429 的同时
		// 别的模型照常出正文。记成账号级会让「换个模型继续用」失效，
		// 一个模型的限流放大成全池瘫痪（TraeWorkAssistant #206 同款）。
		// 4054（模型请求失败请稍后重试）也归这里：它同样是模型侧瞬态，
		// 同账号别的模型可能照常可用，按账号×模型冷却才不会连坐。
		h.cfg.Pool.CooldownSoftModelT(uid, transport, model, "soft rate / 4054 transient")
	case upstream.ErrSessionDead:
		h.cfg.Pool.NoteSessionDead(uid)
	case upstream.ErrServer:
		if h.deferBlame(bl, uid, model, pool.BlameBreaker, "server "+kind.String()) {
			return
		}
		h.cfg.Pool.NoteError(uid)
	default:
		if h.deferBlame(bl, uid, model, pool.BlameDegrade, "4xx "+kind.String()) {
			return
		}
		h.cfg.Pool.NoteDegrade(uid)
	}
}

// deferBlame 把可延迟族的失败记进请求账本。返回 true 表示「这次不要即时罚号」。
func (h *Handler) deferBlame(bl *blameLedger, uid, model string, fam pool.BlameFamily, reason string) bool {
	if bl == nil {
		return false
	}
	bl.record(uid, model, fam, reason)
	return true
}

// bindSession 会话粘性绑定：只有真的产出回复才绑，失败继续留在池里轮换。
func (h *Handler) bindSession(sessKey, uid string) {
	if sessKey != "" && h.cfg.Session != nil {
		h.cfg.Session.Bind(sessKey, uid)
	}
}

// billingSessionID 选账单回查用的 session_id（复审 P1#4）。
//
// 上游 metadata 事件里的 session_id 是**账单的真实聚合键**，优先用它；
// 客户端自报的 session_id / metadata.session_id 只在缺少上游值时兜底。
// 绝不能用粘性路由键 sessKey：那里优先塞的是 conversation_id，账单按它查
// 恒为空；而把 session_id 塞进粘性键又会改变账号路由（另一个 P1）。
func (h *Handler) billingSessionID(body []byte, upstreamSessionID string) string {
	return session.BillingSessionID(body, upstreamSessionID)
}

// handleStreamError 流式响应中的上游业务错误 → pool 状态机。
//
// 与 HTTP 级错误同一张分类表：Kind() 现在能区分「模型/参数问题」（ErrNone，不记账）
// 与「限流/会话失效/服务端」，所以不再需要"一律按罚号计数"的粗口径。
func (h *Handler) handleStreamError(uid, model string, se *upstream.SOLOStreamError, bl *blameLedger) {
	h.handleStreamErrorT(uid, model, TransportT1, se, bl)
}

// interruptT2IfUnfinished 尽力取消还在上游跑着的 agent-v3 任务。
//
// 上游 create_agent_task 是服务端任务：SSE 流被我们关掉（客户端断开、4011/1005 错误帧、
// 截断、空流、换号重试）后任务不会自己停，会继续占该账号并发、还继续烧积分。官方客户端
// 点「停止」就是 POST /api/agent/v3/interrupt；这里只在流没走到 turn_completion / done
// 时补发一次，成功收尾的请求永不触发（TaskFinished 为真）。
func (h *Handler) interruptT2IfUnfinished(acct *auth.Auth, dec *upstream.AgentV3Decoder) {
	if dec == nil || acct == nil {
		return
	}
	tid := dec.TaskID()
	if tid == "" || dec.TaskFinished() {
		return
	}
	if ierr := h.cfg.Upstream.AgentV3Interrupt(acct, tid); ierr != nil {
		log.Printf("[agent-v3] interrupt task=%s uid=%s 失败: %v", tid, acct.UID, ierr)
	} else {
		// 留一行成功日志：断流/换号时到底有没有把上游任务取消掉，运维要看得到。
		log.Printf("[agent-v3] 未收尾流已 interrupt task=%s uid=%s", tid, acct.UID)
	}
}

// handleStreamErrorT 同 handleStreamError，按 transport 归桶（M2）。
func (h *Handler) handleStreamErrorT(uid, model, transport string, se *upstream.SOLOStreamError, bl *blameLedger) {
	// 池级 4011 短熔断：流内 error 帧（含已下发数据、外层循环不再换号的情况）也要计数。
	if h.cfg.PoolCircuit != nil && se != nil && se.Code == 4011 {
		h.cfg.PoolCircuit.Record4011T(transport, model, uid)
	}
	// T2 流内 4011：封顶 15 分钟的阶梯软冷却（同 HTTP 级 4011 的口径）。
	if se != nil && se.Code == 4011 && transport == TransportT2 && se.Kind() == upstream.ErrSoftRate {
		h.cfg.Pool.CooldownSoft4011ModelT(uid, transport, model, "4011 rate limit")
		return
	}
	h.noteFailureT(uid, model, transport, se.Kind(), bl)
}

// noteUsage 把一次出站尝试记进用量台账。
//
// 失败尝试也要记（请求数与失败数）——重试放大正是靠这一列才在面板里看得见；
// 但「刷新 token 失败」不记：那不是一次对话调用，记进去只会让用量虚高。
// ok 以「上游是否给了 usage」为准：流内 error 事件（如 1005）响应体正常写完、
// 函数返回 nil，只有 token_usage 才证明这次真的产出了回复。
func (h *Handler) noteUsage(uid, model string, started time.Time, ok bool, upstreamUsage map[string]any, tr *reqTrace) string {
	return h.noteUsageT(uid, model, TransportT1, started, ok, upstreamUsage, tr)
}

// noteUsageT 同 noteUsage，按 transport 写独立用量桶（M2：T2 桶键带 |t2 后缀）。
func (h *Handler) noteUsageT(uid, model, transport string, started time.Time, ok bool, upstreamUsage map[string]any, tr *reqTrace) string {
	// 延迟下界 1ms：本地极快响应算 TPS 时不能除以 0。
	latencyMs := time.Since(started).Milliseconds()
	if latencyMs < 1 {
		latencyMs = 1
	}
	d := usage.Delta{LatencyMs: latencyMs, HasLatency: true}
	if pt, has := numField(upstreamUsage, "prompt_tokens"); has {
		d.PromptTokens, d.HasPromptTokens = pt, true
	}
	if ct, has := numField(upstreamUsage, "completion_tokens"); has {
		d.CompletionTokens, d.HasCompletion = ct, true
		if ct > 0 {
			d.TokensPerSecond, d.HasTPS = float64(ct)*1000/float64(latencyMs), true
		}
	}
	if tt, has := numField(upstreamUsage, "total_tokens"); has {
		d.TotalTokens, d.HasTotal = tt, true
	}
	// 缓存命中：SOLO 的 token_usage 用 cache_read_input_tokens 报命中量。
	//
	// 只有 > 0 才算「观测到缓存」：Trae 对这个键永远返回、值恒为 0，
	// 若把「键存在」当成有样本，就会 CHN++（这里）+ CHN++（backfill 成功时），
	// 同一个请求被算成两个缓存样本，面板命中率直接减半。
	// 键存在但为 0 等于「没有缓存信息」，此时交给 backfillCacheHit 去账单里取真值。
	if ch, has := numField(upstreamUsage, "cache_read_input_tokens"); has && ch > 0 {
		d.CacheHitTokens, d.HasCacheHit = ch, true
	}
	// 请求记录（面板「运行日志」页的请求表）与用量台账吃同一个 Delta：token/积分/缓存命中
	// 在这里一次性带上，避免两处各算一遍再对不上。失败尝试同样带 token（上游有时在错误
	// 响应里也回了 usage），积分则由单价估算——和台账的「积分≈」是同一套口径。
	//
	// 先喂请求记录、再写台账：台账 recorder 为 nil（未接用量）时请求记录仍要有 token，
	// 否则这两件事被隐式绑在一起——「没用量台账」会顺带让运行日志的请求行也变成 tok=-。
	tr.addUsage(model, d)
	if h.cfg.Usage == nil {
		return ""
	}
	// 桶键在这里一次算定并返回给调用方：回查补的缓存命中必须落进同一个桶。
	// 两边各自取 time.Now() 会在跨整点的长请求上把分子分母拆到两个小时。
	//
	// 用 started（请求**发起**时刻）而不是完成时刻（复审 P1#1）：一小时长的流式请求
	// 若按完成时间写，PT/CT 与回填的 CH 都会落到下一个小时，与「发起那一刻」的
	// 其他请求错开。started 由 attempt 在出站前取，同一次尝试的所有记账共用它。
	h.cfg.Usage.AddT(started, uid, model, transport, d, ok)
	return usage.HourScope(started)
}

const (
	// 缺省对齐 magpie trae 插件 BILLING_WAIT：流式收尾 400ms、非流式 2500ms。
	// 账单落账慢的部署可用 billing.credits_wait_stream_ms 覆盖（本机实测 1500ms 命中更稳）。
	creditWaitStreamDefault = 400 * time.Millisecond
	creditWaitBodyDefault   = 2500 * time.Millisecond
)

// creditWaits 返回生效的流式/非流式等待上限（0 回落缺省）。
func (h *Handler) creditWaits() (time.Duration, time.Duration) {
	s, b := h.cfg.CreditWaitStream, h.cfg.CreditWaitBody
	if s <= 0 {
		s = creditWaitStreamDefault
	}
	if b <= 0 {
		b = creditWaitBodyDefault
	}
	return s, b
}

// settleTurnCredit 在响应收尾前同步回查一次账单，把本轮**真实结算积分**写进
// usage["credit"]（单数，magpie 等下游按它展示消耗积分）。
//
// 返回 (TurnCredit, true) 表示已写入；false 表示拿不到可归属本轮的精确值——
// 调用方必须保留原样（**绝不写估算值**，否则会与后续账单差分重复计费）。
//
// 并发与超时（复审 P0-2）：
//   - 非阻塞抢占 billSem：名额满直接放弃（少报一轮优于拖慢主链路）；
//   - ctx 派生自客户端请求，客户端断开立刻放弃；
//   - 账单查询在 billing.Client 内部用独立门闩按会话串行，不持 Client 级锁。
func (h *Handler) settleTurnCredit(ctx context.Context, acct *auth.Auth, body []byte,
	stat *upstream.StreamStat, usage map[string]any, wait time.Duration) (billing.TurnCredit, bool) {
	if !h.cfg.CreditsEnabled || h.cfg.Billing == nil || usage == nil || acct == nil ||
		h.cfg.Upstream == nil || stat == nil {
		return billing.TurnCredit{}, false
	}
	// M4: 自动续写若跨了多个上游 session，账单按会话累计，单查最后一段会把整轮
	// 积分错归（甚至漏掉前段）；出现多个不同 session 时整轮省略精确值。
	if len(stat.SessionIDs) > 1 {
		return billing.TurnCredit{}, false
	}
	// 账单口径的 session_id 延迟到这里取：流式 metadata 事件在 done 之前到达，
	// 回调触发时 stat.SessionID 已就绪（复审 P0-3）。
	billSess := h.billingSessionID(body, stat.SessionID)
	if billSess == "" {
		return billing.TurnCredit{}, false
	}
	if h.billSem != nil {
		select {
		case h.billSem <- struct{}{}:
			defer func() { <-h.billSem }()
		default:
			h.cfg.Billing.NoteSkip()
			return billing.TurnCredit{}, false
		}
	}
	base := h.cfg.Upstream.AgentBaseFor(acct)
	token := acct.JWT()
	if base == "" || token == "" {
		return billing.TurnCredit{}, false
	}
	pt, _ := numField(usage, "prompt_tokens")
	ct, _ := numField(usage, "completion_tokens")
	tc, ok := h.cfg.Billing.FetchTurnCredits(ctx, base, token, acct.UID, billSess, pt, ct, wait)
	if !ok {
		return billing.TurnCredit{}, false
	}
	// 与 magpie trae 插件 withBilling 对齐：magpie 账本读单数 credit；
	// 同时写复数 credits 兼容按 OpenAI 惯例读该字段的客户端。
	usage["credit"] = tc.Credits
	usage["credits"] = tc.Credits
	// 账单里的真实缓存命中回填到响应（上游 SSE 该字段恒 0，见 billing.go 顶注）：
	// 仅当账单给出正值且响应未报缓存时补，避免覆盖上游已给的非零值。
	if tc.CacheRead > 0 {
		if cur, _ := numField(usage, "cache_read_input_tokens"); cur <= 0 {
			usage["cache_read_input_tokens"] = tc.CacheRead
			usage["cached_tokens"] = tc.CacheRead
			if det, ok := usage["prompt_tokens_details"].(map[string]any); ok {
				if c, _ := numField(det, "cached_tokens"); c <= 0 {
					det["cached_tokens"] = tc.CacheRead
				}
			} else {
				usage["prompt_tokens_details"] = map[string]any{"cached_tokens": tc.CacheRead}
			}
			delete(usage, "magpie_cache_unknown")
		}
	}
	return tc, true
}

// billConcurrencyDefault 回查并发上限缺省值（配置 billing.max_concurrency 可改）。
//
// 复审 P1#5：回查是「每条成功请求一个新 goroutine」，而单次回查最长
// billing.DefaultTimeout。上游持续慢时 goroutine 数随 QPS 线性上涨，
// 既压上游也顶内存。这里用定长信号量兜住：满则**跳过**这次回查（少报一次
// 命中优于拖垮主链路），并记一个 skipped 诊断计数。
const billConcurrencyDefault = 16

// BillConcurrencyDefault 供启动日志等处复用同一缺省值（复审 P2：
// 日志必须打实际生效值，不能打原始配置）。
const BillConcurrencyDefault = billConcurrencyDefault

// backfillCacheHit 异步回查计费账单，把 SSE 报 0 的缓存命中补进台账（2026-12-04）。
//
// 为什么必须回查：Trae 的 SSE token_usage 里 cache_read_input_tokens 恒为 0，
// 真实命中只在 /api/v1/commercial/get_session_usage 的 extra_info 里
// （实测 333 prompt / 256 cache_read；多轮会话稳定 97~99%）。
// 不回查 = 面板长期把「命中 97%」显示成 0%，等于系统性低估自己。
//
// billSess 必须是**账单口径的 session_id**，不是粘性路由键（复审 P1#4）：
// 账单按上游真实 session_id 聚合，拿 conversation_id 去查恒为空。
// 取值优先级（见 callers）：
//  1. 上游 SSE metadata 事件里的 session_id（最可靠，账单就是按它记的）；
//  2. 客户端请求体里显式写的 session_id / metadata.session_id；
//  3. 都没有 → 不查（宁可不报，也不拿错 ID 去撞别人的账单）。
//
// 校验：账单按 session 累计，FetchDelta 以「本会话累计期望值」对账，
// 只有账单 input 追上本轮期望值才采纳（首轮精确相等，后续取差值）。
// 对不上就丢弃：账单按 (账号, session) 聚合，并发/重试会串账，
// 把别人的命中算到这轮头上比不报更糟。
//
// 全程异步：起 goroutine，超时与 ctx 共用 billing.Client.Timeout()（复审 P1#6，
// 两处不一致时短的那个先截断，配置写多大都等于没写）；
// 任何失败都静默保留 SSE 原值，主链路完全不受影响。
func (h *Handler) backfillCacheHit(uid, model, billSess, scope string, upstreamUsage map[string]any) {
	h.backfillCacheHitT(uid, model, TransportT1, billSess, scope, upstreamUsage)
}

// backfillCacheHitT 同 backfillCacheHit，按 transport 回填同一个桶键（M2）。
func (h *Handler) backfillCacheHitT(uid, model, transport, billSess, scope string, upstreamUsage map[string]any) {
	if h.cfg.Billing == nil || h.cfg.Usage == nil || billSess == "" || upstreamUsage == nil {
		return
	}
	pt, ok := numField(upstreamUsage, "prompt_tokens")
	if !ok || pt <= 0 {
		return
	}
	// 上游已经报了非零命中 → 无需回查（省一次请求）。
	if cr, has := numField(upstreamUsage, "cache_read_input_tokens"); has && cr > 0 {
		return
	}
	if cr, has := numField(upstreamUsage, "cached_tokens"); has && cr > 0 {
		return
	}
	// 有界并发（复审 P1#5）：拿不到名额就跳过，绝不排队。
	// 名额在**解析账号之前**抢：跳过的代价必须比一次 pool 查询更低。
	//
	// billSem 为 nil 说明 Handler 是直接构造的（测试）而没走 NewHandler：
	// 此时不做限流，行为与「未配置上限」一致。
	if h.billSem != nil {
		select {
		case h.billSem <- struct{}{}:
		default:
			h.cfg.Billing.NoteSkip()
			return
		}
	}

	go func() {
		if h.billSem != nil {
			defer func() { <-h.billSem }()
		}
		// 账号在 goroutine 里解析：pool 查询失败不该占用名额，也不该在响应路径上。
		if h.cfg.Pool == nil || h.cfg.Upstream == nil {
			return
		}
		a := h.cfg.Pool.AuthByUID(uid)
		if a == nil {
			return
		}
		base := h.cfg.Upstream.AgentBaseFor(a)
		token := a.JWT()
		if base == "" || token == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), h.cfg.Billing.Timeout())
		defer cancel()
		// FetchDelta 而不是 Fetch+Verify：账单按 session 累计，
		// 严格相等只有首轮能过，后续轮全被丢（实测 3 轮只补进 1 轮）。
		bill, ok := h.cfg.Billing.FetchDelta(ctx, base, token, uid, billSess, pt)
		if !ok || bill.CacheReadTok <= 0 {
			return
		}
		h.cfg.Usage.AddCacheHitT(scope, uid, model, transport, bill.CacheReadTok)
	}()
}

// toolCallCount 数非流式聚合响应里 choices[0].message.tool_calls 的条数。
// 两种组包形态都要认：路径不同组出来的值可能是 []any（JSON 直读）或 []map[string]any，
// 只认一种会恒记 0（线上冒烟抓到过）。
func toolCallCount(resp map[string]any) int {
	choices, _ := resp["choices"].([]any)
	if len(choices) == 0 {
		return 0
	}
	c0, _ := choices[0].(map[string]any)
	msg, _ := c0["message"].(map[string]any)
	switch tc := msg["tool_calls"].(type) {
	case []any:
		return len(tc)
	case []map[string]any:
		return len(tc)
	}
	return 0
}

// usageOf 取聚合响应里的 usage（上游没给时为 nil，不伪造）。
func usageOf(resp map[string]any) map[string]any {
	m, _ := resp["usage"].(map[string]any)
	return m
}

// numField 读 usage 里的整数字段：JSON 解出来是 float64，探针/测试里可能是 int。
func numField(m map[string]any, key string) (int64, bool) {
	if m == nil {
		return 0, false
	}
	switch v := m[key].(type) {
	case float64:
		return int64(v), true
	case int:
		return int64(v), true
	case int64:
		return v, true
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n, true
		}
	}
	return 0, false
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeOpenAIError(w http.ResponseWriter, status int, code, msg string) {
	// 流已经开口（首帧注释帧/正文帧已写出）：状态码改不动了，只能在协议内收尾。
	// 往 SSE 流里追加裸 JSON 就是「客户端莫名断流」的另一种形态（见 ssecommit.go）。
	if c, ok := w.(interface{ committed() bool }); ok && c.committed() {
		writeSSEErrorFrame(w, status, code, msg)
		return
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    "api_error",
			"code":    code,
		},
	})
}
