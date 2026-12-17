// Package panel 同进程管理页：账号池、模型、配置、日志。
package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"traework2api/internal/httpauth"
	"traework2api/internal/pool"
	"traework2api/internal/profile"
	"traework2api/internal/reqlog"
	"traework2api/internal/scheduler"
	"traework2api/internal/upstream"
	"traework2api/internal/usage"
)

// Config 面板依赖。AuthDir 用进程启动时的目录，改配置里的路径要重启才生效。
type Config struct {
	Pool      *pool.Pool
	Upstream  *upstream.Client
	Scheduler *scheduler.Scheduler
	AuthDir   string
	APIKey    string
	Version   string
	// BindAll listen 绑了所有网卡（空密钥时面板对全网开放，不只是本机）——app.js 的提示要分开说。
	BindAll bool
	Logs    *Ring
	Models  func() []map[string]any
	Usage   *usage.Recorder // 可选，用量台账
	// Profile 可选，本地面板资料（备注名 / 分组）。nil = 该接口 501、列表不带资料。
	// 独立文件而非写进凭证：凭证是上游密钥，改动它等于参与 token 生命周期。
	Profile *profile.Store
	// RequestLog 可选，请求级指标/归档（运行日志页的「请求记录」）。nil = 该接口 501。
	RequestLog *reqlog.Recorder
	ConfigPath string
	LoadConfig func() (any, error)
	SaveConfig func(raw []byte) ([]string, error)
	// Egress 可选，出口回退状态摘要（overview 的 egress 字段）。nil = 不展示。
	Egress func() map[string]any
}

// Panel 挂在 /panel/ 下，pattern 使用完整路径。
type Panel struct {
	cfg     Config
	mux     *http.ServeMux
	started time.Time
	logs    *Ring

	// apiKey 随配置热改（面板保存配置后 ApplyAPIKey）。独立存一份而不是读 cfg.APIKey：
	// cfg 是 New 时复制进来的快照，配置改了它不会变。
	keyMu  sync.RWMutex
	apiKey string

	loginMu sync.Mutex
	logins  map[string]loginSession
}

// New 构建面板。Logs 为空时自建一个环，但 main 应传入和标准日志共用的那个。
func New(cfg Config) *Panel {
	if cfg.Logs == nil {
		cfg.Logs = NewRing(400)
	}
	p := &Panel{
		cfg:     cfg,
		apiKey:  cfg.APIKey,
		mux:     http.NewServeMux(),
		started: time.Now(),
		logs:    cfg.Logs,
		logins:  map[string]loginSession{},
	}
	p.mux.HandleFunc("GET /panel/{$}", p.index)
	p.mux.HandleFunc("GET /panel/api.js", p.apiScript)
	p.mux.HandleFunc("GET /panel/app.js", p.appScript)
	p.mux.HandleFunc("GET /panel/theme.js", p.themeScript)
	p.mux.HandleFunc("GET /panel/api/overview", p.withAuth(p.overview))
	p.mux.HandleFunc("GET /panel/api/logs", p.withAuth(p.logsHandler))
	p.mux.HandleFunc("GET /panel/api/error_summary", p.withAuth(p.errorSummary))
	p.mux.HandleFunc("GET /panel/api/request_logs", p.withAuth(p.requestLogs))
	p.mux.HandleFunc("GET /panel/api/models", p.withAuth(p.models))
	p.mux.HandleFunc("GET /panel/api/packages", p.withAuth(p.packages))
	p.mux.HandleFunc("GET /panel/api/usage", p.withAuth(p.usage))
	p.mux.HandleFunc("POST /panel/api/usage/save", p.withAuth(p.usageSave))
	p.mux.HandleFunc("GET /panel/api/config", p.withAuth(p.getConfig))
	p.mux.HandleFunc("POST /panel/api/config", p.withAuth(p.saveConfig))
	p.mux.HandleFunc("POST /panel/api/login/start", p.withAuth(p.loginStart))
	p.mux.HandleFunc("POST /panel/api/login/finish", p.withAuth(p.loginFinish))
	// refreshToken 直登：不经过浏览器把号加进来（授权页只认浏览器本机的 127.0.0.1 回调，
	// 公网回跳实测被拒，见 login.go 顶部——所以这条路是唯一的免粘贴方案）。
	p.mux.HandleFunc("POST /panel/api/login/refresh", p.withAuth(p.loginRefresh))
	p.mux.HandleFunc("POST /panel/api/checkin", p.withAuth(p.checkinAll))
	p.mux.HandleFunc("POST /panel/api/balance", p.withAuth(p.balanceAll))
	p.mux.HandleFunc("POST /panel/api/keepalive", p.withAuth(p.keepaliveAll))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/checkin", p.withAuth(p.accountCheckin))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/balance", p.withAuth(p.accountBalance))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/disable", p.withAuth(p.accountDisable))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/enable", p.withAuth(p.accountEnable))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/pause", p.withAuth(p.accountPause))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/unpause", p.withAuth(p.accountUnpause))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/clear-cooldown", p.withAuth(p.accountClear))
	// 换 ug 族设备指纹（手动解 9074 风控标记）。
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/rotate-device", p.withAuth(p.accountRotateDevice))
	p.mux.HandleFunc("POST /panel/api/accounts/rotate-device-all", p.withAuth(p.rotateDeviceAll))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/remove", p.withAuth(p.accountRemove))
	// 人工权重（方案 C 的三张表之一）：面板唯一的入口。0 = 取消配置。
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/weight", p.withAuth(p.accountWeight))
	// 资料是面板本地维护的展示信息，与凭证、运行状态互不影响，因此单独走 PATCH。
	p.mux.HandleFunc("PATCH /panel/api/accounts/{uid}/profile", p.withAuth(p.accountProfile))
	// 运维单号动作与批量导入（见 ops.go）。导入端点收「回调链接」或「凭证 JSON」裸文本。
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/refresh", p.withAuth(p.accountRefreshToken))
	p.mux.HandleFunc("GET /panel/api/accounts/{uid}/json", p.withAuth(p.accountCredential))
	// 账号诊断（方案 B 第三段，2026-12-08，只读）：三族退避阶梯 + 模型级冷却 +
	// 选号表摘要 + 签到三闸。刻意**不**进 overview——档位/到期时间只在「何时恢复、
	// 要不要手动处理」时才有用，铺在首屏每行上只是噪声。
	p.mux.HandleFunc("GET /panel/api/accounts/{uid}/diagnostics", p.withAuth(p.accountDiagnostics))
	p.mux.HandleFunc("POST /panel/api/accounts/import", p.withAuth(p.accountImport))
	p.mux.HandleFunc("GET /panel/api/checkin_status", p.withAuth(p.checkinStatus))
	// 设备凭证（DeviceProof，2026-12-07）：本机扫描 / 绑定 / 本地 dry-run。
	// 三个端点都不返回私钥，只回 deviceId 与公钥指纹。
	p.mux.HandleFunc("GET /panel/api/device_credentials", p.withAuth(p.listDeviceCredentials))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/device-bind", p.withAuth(p.accountBindDevice))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/device-dryrun", p.withAuth(p.accountDeviceProof))
	// 指纹诊断（2026-12-04，只读）：把「哪套指纹真的发给了哪个上游」摊开。
	// 起因：面板只有 device_seed 一个旋钮，看起来像「换指纹」，但 SOLO 主链路
	// 的 X-Device-Id 来自登录时固化的 DeviceID，换 seed 对它完全无效。
	p.mux.HandleFunc("GET /panel/api/fingerprint", p.withAuth(p.fingerprintReport))
	return p
}

func (p *Panel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	p.mux.ServeHTTP(w, r)
}

func (p *Panel) authorized(r *http.Request) bool {
	want := p.key()
	if want == "" {
		// 空密钥 = 只信本机。写操作再收一道同源：本机浏览器上的任意网页都能发跨站简单
		// 请求（表单/fetch），RemoteAddr 依旧是回环，只看 IP 等于对它们全放行——实测
		// 跨站 POST .../remove 会真把凭证删掉。读操作保持原样。
		if !isLoopback(r) {
			return false
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			return true
		}
		return sameOrigin(r)
	}
	return httpauth.VerifyBearer(r, want)
}

// key 当前生效的面板密钥（空 = 不鉴权）。
func (p *Panel) key() string {
	p.keyMu.RLock()
	defer p.keyMu.RUnlock()
	return p.apiKey
}

// ApplyAPIKey 换面板密钥，立即生效（面板保存配置改了 api_key 时调用）。
func (p *Panel) ApplyAPIKey(k string) {
	p.keyMu.Lock()
	p.apiKey = k
	p.keyMu.Unlock()
}

// sameOrigin 写请求是不是面板自己发的：浏览器跨站请求一定带自己的 Origin/Referer，
// 落不到本机或面板自己的 host 上就拒。非浏览器客户端（curl）不带这两个头，放行。
func sameOrigin(r *http.Request) bool {
	ref := r.Header.Get("Origin")
	if ref == "" {
		ref = r.Header.Get("Referer")
	}
	if ref == "" {
		return true
	}
	u, err := url.Parse(ref)
	if err != nil {
		return false
	}
	h := u.Hostname()
	// r.Host 可能带端口、也可能是反代域名：只比主机名部分。
	if hh, _, err := net.SplitHostPort(r.Host); err == nil {
		return strings.EqualFold(h, hh)
	}
	return strings.EqualFold(h, r.Host)
}

// isLoopback 请求是否来自本机。见过转发头就直接判否：隧道/反代（Cloudflare、nps、frp）
// 会把 RemoteAddr 变成 127.0.0.1 并补上转发头，那时「空 key = 仅本机」等于对公众全放行。
func isLoopback(r *http.Request) bool {
	if r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Real-Ip") != "" || r.Header.Get("Forwarded") != "" {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (p *Panel) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 面板 API 一律不缓存：/panel/api/config 的响应体里是明文密钥，/overview 里有账号状态。
		w.Header().Set("Cache-Control", "no-store")
		if !p.authorized(r) {
			writeErr(w, http.StatusUnauthorized, "missing or invalid API key")
			return
		}
		next(w, r)
	}
}

// usagePanelHours 账号池「用量」列的统计窗口，与用量视图默认窗口一致。
const usagePanelHours = 72

// accountRow 账号状态 + 窗口内的用量汇总。嵌入后 JSON 平铺，前端仍按 uid/credits/... 读账号字段，
// 用量在 a.usage（无记录时为 null）。
type accountRow struct {
	pool.Status
	Usage *usage.Agg `json:"usage,omitempty"`
	// 累计口径（不受用量视图窗口影响），字段名与 wb 对齐：
	// 池级重试放大/坏号靠「成功 / 失败 + 在途（Status.InFlight）」一眼可见。
	SuccessCount int64     `json:"success_count,omitempty"`
	ErrTotal     int64     `json:"err_total,omitempty"`
	LastSuccess  time.Time `json:"last_success,omitempty"`
	// ug 族设备指纹（签到/积分用的那套，按 uid + 种子派生）：面板展示 + 「换指纹」用。
	// 9074 是设备维度风控，换一个设备号就能脱开旧标记（star620/TraeTools 的做法）。
	DeviceID   string `json:"device_id,omitempty"`
	DeviceSeed int64  `json:"device_seed,omitempty"`
	// TokenExpiresAt access token 到期时刻（Unix 秒）。与 Status.Expire（积分包到期）不是
	// 一回事：那个是「积分什么时候作废」，这个是「这张票还能用多久」。
	TokenExpiresAt int64 `json:"token_expires_at,omitempty"`
	// 本地面板资料（profiles.json）。空值省略，前端按「没设过」显示。
	// 放在 accountRow 而不是 pool.Status：运行状态回答「能不能用」，资料回答「这是哪个号」，
	// 混在一起会让所有读 Status 的地方都多背两个展示字段。
	Remark string `json:"remark,omitempty"`
	Group  string `json:"group,omitempty"`
	// 方案 C 选号管线摘要（manual 表）。
	// manual_weight=配置的人工权重；window_count=60s 份额窗计数；
	// under_service=(计数+1)/EMA（越小越欠服务）；ema=平滑权重。
	// 契约（2026-12-08 起）：
	//   - window_count / under_service / ema **不带 omitempty**：管线关闭时固定输出 0，
	//     前端据此区分「字段存在但为 0」与「旧后端没有这个字段」。
	//   - under_service 数学上恒 >0（(count+1)/EMA），0 只表示「EMA 未观测」，
	//     前端在 ema<=0 时显示「—」而不是「0.000（越小越优先）」。
	//   - manual_weight 仍 omitempty：未配置就不出现，避免把「没设过」渲染成 0。
	ManualWeight float64 `json:"manual_weight,omitempty"`
	WindowCount  int     `json:"window_count"`
	UnderService float64 `json:"under_service"`
	EMA          float64 `json:"ema"`
}

func (p *Panel) overview(w http.ResponseWriter, r *http.Request) { p.writeOverview(w, nil) }

// pressureRow 分模型的并发压力（只读快照）。
type pressureRow struct {
	Model    string `json:"model"`
	InFlight int    `json:"in_flight"`
	Max      int    `json:"max"`
	Waiting  int    `json:"waiting"`
}

// pressure 组装 overview.pressure。
//
// 三个数字回答的是「现在能不能接单、要不要加号」：全池在途 vs 全池上限、
// 排队人数 vs 队列上限；models 给出「哪个模型压住了」。全部读池已有的只读
// 方法（TotalInFlight/InFlightByModel/WaitersByModel），不新增任何池状态；
// 上限每次现取 Limits()，面板热改后下一轮轮询即反映。
//
// models 只列有在途或有等待的模型，按在途降序，最多 8 项——面板是给人看的，
// 把几十个 0/0 的模型铺上去只会淹没真正有压力的那两三个。
func (p *Panel) pressure() map[string]any {
	lim := p.cfg.Pool.Limits()
	inFlight := p.cfg.Pool.InFlightByModel()
	waiting := p.cfg.Pool.WaitersByModel()

	rows := make([]pressureRow, 0, len(inFlight)+len(waiting))
	seen := make(map[string]bool, len(inFlight)+len(waiting))
	for m, n := range inFlight {
		if n <= 0 && waiting[m] <= 0 {
			continue
		}
		seen[m] = true
		rows = append(rows, pressureRow{Model: m, InFlight: n, Max: lim.ModelMaxInFlight, Waiting: waiting[m]})
	}
	for m, w := range waiting {
		if seen[m] || w <= 0 {
			continue
		}
		rows = append(rows, pressureRow{Model: m, InFlight: inFlight[m], Max: lim.ModelMaxInFlight, Waiting: w})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].InFlight != rows[j].InFlight {
			return rows[i].InFlight > rows[j].InFlight
		}
		return rows[i].Waiting > rows[j].Waiting
	})
	if len(rows) > 8 {
		rows = rows[:8]
	}

	return map[string]any{
		"global_in_flight": p.cfg.Pool.TotalInFlight(),
		"global_max":       lim.GlobalMaxInFlight,
		"queue_len":        p.cfg.Pool.Waiters(),
		"queue_cap":        lim.QueueCap,
		"models":           rows,
	}
}

// writeOverview 面板首屏 JSON。extra 让动作类端点（签到）把「本次发生了什么」搭车带回：
// 前端一次请求就拿到账号状态 + 结果，不必再猜本次拿了多少分。
func (p *Panel) writeOverview(w http.ResponseWriter, extra map[string]any) {
	list := p.cfg.Pool.List()
	var healthy, cooling, disabled int
	for _, st := range list {
		switch {
		case st.Disabled:
			disabled++
		case st.Cooling:
			cooling++
		default:
			healthy++
		}
	}
	// 用量列与用量视图同源（同一份台账、同一窗口）：另存一份每账号累计计数器早晚会和台账
	// 对不上，届时运维得先分辨该信哪个。台账为空/无调用时 usage 缺席，前端显示「—」。
	rows := make([]accountRow, len(list))
	for i, st := range list {
		rows[i] = accountRow{Status: st}
		// 选号摘要：管线开启时填真实快照；关闭时 SelectionSnapshot 返回零值，
		// 三字段按契约固定输出 0（不带 omitempty），manual_weight 因 omitempty 省略。
		if sel := p.cfg.Pool.SelectionSnapshot(st.UID); sel.Manual != (pool.SelectionTableSnapshot{}) {
			rows[i].ManualWeight = sel.Manual.Weight
			rows[i].WindowCount = sel.Manual.WindowCount
			rows[i].UnderService = sel.Manual.UnderService
			rows[i].EMA = sel.Manual.EMA
		}
		if a := p.cfg.Pool.AuthByUID(st.UID); a != nil {
			rows[i].DeviceID = upstream.UGDeviceID(a)
			rows[i].DeviceSeed = a.DeviceSeedValue()
			rows[i].TokenExpiresAt = a.ExpiresAtValue()
		}
		if p.cfg.Profile != nil {
			if e := p.cfg.Profile.Get(st.UID); !e.Empty() {
				rows[i].Remark, rows[i].Group = e.Remark, e.Group
			}
		}
	}
	for _, a := range p.cfg.Usage.Snapshot(usagePanelHours, p.nicks()).ByAccount {
		for i := range rows {
			if rows[i].UID != a.Key {
				continue
			}
			agg := a.Agg
			rows[i].Usage = &agg
			// 成功数 = 全历史请求 - 全历史失败：台账每次尝试都记一次，成败都由那一个
			// ok 标记决定，不另算一份计数器。
			if a.Life != nil {
				rows[i].SuccessCount = a.Life.Requests - a.Life.Errors
				rows[i].ErrTotal = a.Life.Errors
			}
			rows[i].LastSuccess = a.LastOK
			break
		}
	}
	// agent 基址现状：上游换域名时这里是第一现场（自动发现 > 显式配置 > 内置常量）。
	hostInfo := map[string]any{}
	if p.cfg.Upstream != nil {
		cn, intl, source, at := p.cfg.Upstream.AgentHosts()
		hostInfo["agent_host_cn"] = cn
		hostInfo["agent_host_intl"] = intl
		hostInfo["agent_host_source"] = source
		if !at.IsZero() {
			hostInfo["agent_host_discovered_at"] = at.Format(time.RFC3339)
		}
	}
	// key=有密钥；loopback=空密钥且只绑本机；open=空密钥但绑了所有网卡（面板"本机免鉴权"
	// 的说明此时是错的，前端按这个字段分开提示）。
	scope := "key"
	if p.key() == "" {
		scope = "loopback"
		if p.cfg.BindAll {
			scope = "open"
		}
	}
	body := map[string]any{
		"version":       p.cfg.Version,
		"uptime_sec":    int(time.Since(p.started).Seconds()),
		"auth_required": p.key() != "",
		"auth_scope":    scope,
		"total":         len(list),
		"healthy":       healthy,
		"cooling":       cooling,
		"disabled":      disabled,
		"usage_hours":   usagePanelHours,
		"accounts":      rows,
		// 调度均衡度（G7）：只看请求数分布，不改任何池状态。
		// 实测 2026-12-07：18 号 12651 请求，Gini 0.4318 / 峰均比 3.85x / Top1 21.4%
		// ——之前面板上没有任何数字能暴露"调度偏心"这件事。
		"fairness": fairnessOf(rows),
		// 选号管线是否开启：前端据此决定要不要显示「人工权重」输入框
		// （管线关闭时权重配了也不参与选号，显示会误导）。
		"pipeline_enabled": p.cfg.Pool.Limits().SelectionPipeline,
		// 并发压力（D）：全池在途/上限、排队人数/上限、分模型明细。全部读池的
		// 只读快照方法，不新增池状态；global_max/queue_cap 每次现取 Limits，
		// 面板热改后下一轮轮询立即反映（不用重启）。
		"pressure": p.pressure(),
	}
	// 异步落盘健康度：开关打开时这里给出最近一次写失败（含时刻）与最近成功时刻。
	// 写失败绝不能静默——磁盘满/权限坏时状态会停在旧值，运维必须看得见。
	// 开关关闭时这个对象只有 enabled=false 一项（同步写的错误仍由调用方日志体现）。
	body["state_save_error"] = p.cfg.Pool.StateSaveErrorStatus()
	for k, v := range hostInfo {
		body[k] = v
	}
	// 排程现状（下次签到/保活几点）：面板首屏就能看到，不必翻日志猜。
	if p.cfg.Scheduler != nil {
		body["schedule"] = p.cfg.Scheduler.Status()
	}
	// 出口回退摘要（egress）：目录证据是否新鲜、fail-open 是否开着。
	if p.cfg.Egress != nil {
		body["egress"] = p.cfg.Egress()
	}
	for k, v := range extra {
		body[k] = v
	}
	writeJSON(w, http.StatusOK, body)
}

// nicks 池内 uid→昵称，仅供展示（不含任何凭证）。
func (p *Panel) nicks() map[string]string {
	nicks := map[string]string{}
	for _, st := range p.cfg.Pool.List() {
		if st.Nickname != "" {
			nicks[st.UID] = st.Nickname
		}
	}
	return nicks
}

func (p *Panel) logsHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"entries": p.logs.Snapshot()})
}

// errorSummary 把日志环里的告警/故障行按「账号 × 类型 × 模型」聚合（对齐 WorkBuddy 面板）。
func (p *Panel) errorSummary(w http.ResponseWriter, r *http.Request) {
	entries := p.logs.Snapshot()
	lines := make([]LogLine, 0, len(entries))
	for _, e := range entries {
		lines = append(lines, LogLine{Text: e.Text, TS: e.TS})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"rows":       AggregateErrors(lines),
		"scanned":    len(entries),
		"updated_at": time.Now().Format("15:04:05"),
	})
}

func (p *Panel) models(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Models == nil {
		writeErr(w, http.StatusNotImplemented, "models unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": p.cfg.Models()})
}

// packages 返回全部账号的积分包构成，供「积分构成」视图对比。
// 逐账号**实时**查上游（同 balanceAll 的口径），失败的单列出来不拖累其余账号——
// 一个号凭证过期不该让整页空白。
//
// 口径感知：国内返回积分包（remain/size 是积分），国际返回美元包（remain_usd/limit_usd）。
// 实测国际 Free plan 就是一条 basic_usage_limit=1（$1）、已用 $0.00059 的包，
// 老代码只认 credits_limit 会把它整条跳过 → 面板显示「无积分套餐」，那是假象。
func (p *Panel) packages(w http.ResponseWriter, r *http.Request) {
	type item struct {
		UID      string `json:"uid"`
		Nickname string `json:"nickname,omitempty"`
		Realm    string `json:"realm,omitempty"`
		// CreditUnit 账号级口径，键名与 overview（pool.Status）**必须一致**。
		// 曾经这里叫 unit、overview 叫 credit_unit，前端 isUSD() 只认后者 →
		// 构成视图里美元号被判成积分号，整张卡显示 0（= 用户看到的那个 0）。
		// 同概念两个键名就是这类静默失效的来源，所以这里有 TestPackagesUnitKeyMatchesOverview 兜着。
		CreditUnit string                   `json:"credit_unit"`
		Remain     int64                    `json:"remain"`
		Size       int64                    `json:"size"`
		UsedUSD    float64                  `json:"used_usd,omitempty"`
		LimitUSD   float64                  `json:"limit_usd,omitempty"`
		Packages   []upstream.CreditPackage `json:"packages"`
		Error      string                   `json:"error,omitempty"`
	}
	list := p.cfg.Pool.List()
	out := make([]item, len(list))

	// 并发拉取 + 每账号独立 12s 超时。串行 + 共享主 HTTP 的旧实现在高并发 chat
	// 期间被 SSE 长流的连接池饿死：4 个号串行 × 每个 120s 超时 = 面板等 8 分钟。
	// 现在并发 + Fast 通道（独立 Transport、15s 超时）+ 外层 ctx 兜底，单号慢不拖累整页。
	type result struct {
		idx int
		it  item
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	ch := make(chan result, len(list))
	for i, st := range list {
		i, st := i, st
		go func() {
			it := item{UID: st.UID, Nickname: st.Nickname, Realm: st.Realm,
				CreditUnit: upstream.UnitCredit, Packages: []upstream.CreditPackage{}}
			a := p.cfg.Pool.AuthByUID(st.UID)
			if a == nil {
				it.Error = "凭证不可用"
				ch <- result{i, it}
				return
			}
			type pkRes struct {
				packs []upstream.CreditPackage
				u     upstream.EntUsage
				err   error
			}
			pkCh := make(chan pkRes, 1)
			go func() {
				packs, u, err := p.cfg.Upstream.BalancePackagesFast(a)
				pkCh <- pkRes{packs, u, err}
			}()
			select {
			case <-ctx.Done():
				it.Error = "查询超时（上游/连接池被占）"
			case r2 := <-pkCh:
				if r2.err != nil {
					it.Error = r2.err.Error()
				} else {
					it.Packages = r2.packs
					it.CreditUnit = r2.u.Unit
					it.Remain, it.Size = r2.u.Remain, r2.u.Total
					it.UsedUSD, it.LimitUSD = r2.u.UsedUSD, r2.u.LimitUSD
				}
			}
			ch <- result{i, it}
		}()
	}
	for range list {
		r2 := <-ch
		out[r2.idx] = r2.it
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": out})
}

// requestLogs 请求记录取数：优先读 JSONL 归档（可跨重启）；归档未开时回落到进程内最近 100 条
// metrics.recent——否则「归档默认关」会让这一页永远空白，看起来像功能没做。
// 筛选（关键字/结果）在前端做（一页最多 1000 条，零延迟）。
func (p *Panel) requestLogs(w http.ResponseWriter, r *http.Request) {
	if p.cfg.RequestLog == nil {
		writeErr(w, http.StatusNotImplemented, "request logger not available")
		return
	}
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 1000 {
		limit = 1000
	}
	// 筛选在服务端做（不是前端筛已拉取的条目）：时间区间落在更早的时段时，
	// 「最近 N 条」里根本没有那些记录，只能让归档按区间取。判据与归档读盘共用
	// reqlog.Filter，开/关归档两条路径口径一致。
	q := r.URL.Query()
	flt := reqlog.Filter{
		Outcome:   q.Get("outcome"),
		Account:   q.Get("account"),
		Model:     q.Get("model"),
		ClientIP:  q.Get("client_ip"),
		UserAgent: q.Get("user_agent"),
		From:      parseTimeParam(q.Get("from")),
		To:        parseTimeParam(q.Get("to")),
	}
	snap := p.cfg.RequestLog.Snapshot()
	entries, err := p.cfg.RequestLog.ReadArchive(limit, flt)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// archived 报的是「归档是不是这次取数的来源」（=归档开着），不是「这次取到了几条」：
	// 带筛选条件时「区间内没有记录」是一个真实结果，按条数判断会把它错误地回落成
	// 内存里的最近 N 条，把筛选条件之外的请求显示出来。
	archived := snap.Archive.Enabled
	if !archived {
		// 归档未开：回落到进程内最近事件，同一套筛选条件照过（倒序与归档一致）。
		entries = entries[:0]
		for _, e := range snap.Recent {
			if flt.Match(e) {
				entries = append(entries, e)
			}
		}
		if len(entries) > limit {
			entries = entries[:limit]
		}
	}
	if entries == nil {
		entries = []reqlog.Event{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"metrics":  snap,
		"entries":  entries,
		"limit":    limit,
		"archived": archived,
	})
}

// parseTimeParam 解析时间区间参数：unix 秒 / unix 毫秒 / RFC3339 / 本地
// "2006-01-02T15:04"（datetime-local 的原始值）。空串或不可解析都返回零值，
// 零值在 reqlog.Filter 里表示「不过滤这一端」。
func parseTimeParam(v string) time.Time {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n <= 0 {
			return time.Time{}
		}
		if n > 1e12 {
			return time.UnixMilli(n)
		}
		return time.Unix(n, 0)
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t
	}
	if t, err := time.ParseInLocation("2006-01-02T15:04", v, time.Local); err == nil {
		return t
	}
	return time.Time{}
}

// usage 返回逐请求用量聚合。hours 查询参数控制统计窗口（默认 72，上限 1440=60 天，
// 显式 hours=0 表示全部历史）：汇总卡片/按账号/按模型/时序**全部**按同一窗口统计。
func (p *Panel) usage(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Usage == nil {
		writeErr(w, http.StatusNotImplemented, "usage recorder not available")
		return
	}
	hours := 72
	if v := r.URL.Query().Get("hours"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			hours = n
		}
	}
	if hours > 1440 {
		hours = 1440
	}
	writeJSON(w, http.StatusOK, p.cfg.Usage.Snapshot(hours, p.nicks()))
}

// usageSave 立即把内存里的用量桶落盘（正常由后台 30s 防抖刷新负责）。
func (p *Panel) usageSave(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Usage == nil {
		writeErr(w, http.StatusNotImplemented, "usage recorder not available")
		return
	}
	p.cfg.Usage.Save()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (p *Panel) getConfig(w http.ResponseWriter, r *http.Request) {
	if p.cfg.LoadConfig == nil {
		writeErr(w, http.StatusNotImplemented, "config api not available")
		return
	}
	cfg, err := p.cfg.LoadConfig()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "load config failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": p.cfg.ConfigPath, "config": cfg})
}

func (p *Panel) saveConfig(w http.ResponseWriter, r *http.Request) {
	if p.cfg.SaveConfig == nil {
		writeErr(w, http.StatusNotImplemented, "config api not available")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read body failed")
		return
	}
	restart, err := p.cfg.SaveConfig(raw)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if restart == nil {
		restart = []string{}
	}
	log.Printf("panel: config saved restart_fields=%d", len(restart))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "restart_required": restart})
}

func (p *Panel) checkinAll(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Scheduler == nil {
		writeErr(w, http.StatusNotImplemented, "scheduler unavailable")
		return
	}
	results, errs := p.cfg.Scheduler.RunCheckinNow()
	if len(errs) != 0 {
		writeErr(w, checkinErrorStatus(errs[0]), publicErr(errs[0]))
		return
	}
	p.writeOverview(w, map[string]any{"checkin": results})
}

// keepaliveAll 立即对全账号刷一遍 token（保活）。不花积分：只刷新凭证，不调对话。
func (p *Panel) keepaliveAll(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Scheduler == nil {
		writeErr(w, http.StatusNotImplemented, "scheduler unavailable")
		return
	}
	p.cfg.Scheduler.RunRefreshNow()
	p.overview(w, r)
}

func (p *Panel) balanceAll(w http.ResponseWriter, r *http.Request) {
	failed := 0
	for _, st := range p.cfg.Pool.List() {
		if err := p.refreshBalance(st.UID); err != nil {
			failed++
			log.Printf("panel: balance uid=%s failed", st.UID)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "failed": failed, "accounts": p.cfg.Pool.List()})
}

func (p *Panel) accountCheckin(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	if p.cfg.Scheduler == nil {
		writeErr(w, http.StatusNotImplemented, "scheduler unavailable")
		return
	}
	res, err := p.cfg.Scheduler.CheckinUID(uid)
	if errors.Is(err, scheduler.ErrDisabled) {
		writeErr(w, http.StatusConflict, "account disabled")
		return
	}
	if errors.Is(err, scheduler.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	if err != nil {
		writeErr(w, checkinErrorStatus(err), publicErr(err))
		return
	}
	st, _ := p.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "status": res.Status, "earned": res.Credits, "grants": res.Grants, "account": st,
	})
}

func (p *Panel) accountBalance(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	if err := p.refreshBalance(uid); err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, scheduler.ErrNotFound) {
			code = http.StatusNotFound
		}
		writeErr(w, code, publicErr(err))
		return
	}
	st, _ := p.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": st})
}

func (p *Panel) accountDisable(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	if _, exists := p.cfg.Pool.Status(uid); !exists {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	if err := p.cfg.Pool.Disable(uid, "disabled from panel"); err != nil {
		writeErr(w, http.StatusInternalServerError, "已生效但落盘失败（重启会回退）: "+publicErr(err))
		return
	}
	log.Printf("panel: disabled uid=%s", uid)
	st, _ := p.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": st})
}

// accountEnable 重新启用被禁用的账号（启用后立刻参与选号）。
func (p *Panel) accountEnable(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	old, exists := p.cfg.Pool.Status(uid)
	if !exists {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	if !old.Disabled {
		writeErr(w, http.StatusConflict, "account not disabled")
		return
	}
	ok, err := p.cfg.Pool.Enable(uid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "已生效但落盘失败（重启会回退）: "+publicErr(err))
		return
	}
	if !ok {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	log.Printf("panel: enabled uid=%s", uid)
	st, _ := p.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": st})
}

// accountPause 暂停选号：只挡 Pick，签到/保活/余额刷新照常（与禁用的全下线是两回事）。
func (p *Panel) accountPause(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	if _, exists := p.cfg.Pool.Status(uid); !exists {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	ok, err := p.cfg.Pool.Pause(uid, "paused from panel")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "已生效但落盘失败（重启会回退）: "+publicErr(err))
		return
	}
	if !ok {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	log.Printf("panel: paused uid=%s", uid)
	st, _ := p.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": st})
}

// accountUnpause 恢复选号。
func (p *Panel) accountUnpause(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	old, exists := p.cfg.Pool.Status(uid)
	if !exists {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	if !old.Paused {
		writeErr(w, http.StatusConflict, "account not paused")
		return
	}
	if _, err := p.cfg.Pool.Unpause(uid); err != nil {
		writeErr(w, http.StatusInternalServerError, "已生效但落盘失败（重启会回退）: "+publicErr(err))
		return
	}
	log.Printf("panel: unpaused uid=%s", uid)
	st, _ := p.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": st})
}

func (p *Panel) accountClear(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	st, exists := p.cfg.Pool.Status(uid)
	if !exists {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	if st.Disabled {
		writeErr(w, http.StatusConflict, "account disabled")
		return
	}
	ok, err := p.cfg.Pool.ClearCooldown(uid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "已生效但落盘失败（重启会回退）: "+publicErr(err))
		return
	}
	if !ok {
		writeErr(w, http.StatusConflict, "not cooling")
		return
	}
	log.Printf("panel: cooldown cleared uid=%s", uid)
	st, _ = p.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": st})
}

// accountWeight 设置人工权重（方案 C 的 manual 表）。0 = 取消配置。
//
// 管线关闭时直接 409：manual 表只有管线会读，此时写进去既不生效也不可见，
// 静默接受会让人以为「配了权重就按权重分流」，而实际仍走旧的加权随机。
func (p *Panel) accountWeight(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	if _, exists := p.cfg.Pool.Status(uid); !exists {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	if !p.cfg.Pool.Limits().SelectionPipeline {
		writeErr(w, http.StatusConflict, "selection pipeline disabled")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<10))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read body failed")
		return
	}
	wgt, err := parseWeightPatch(raw)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	ok, err = p.cfg.Pool.SetManualWeight(uid, wgt)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "已生效但落盘失败（重启会回退）: "+publicErr(err))
		return
	}
	if !ok {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	// 回读而不是回显入参：池内会把超过上限的值夹到 manualWeightCap，
	// 前端要显示真正生效的那个数。
	applied := p.cfg.Pool.ManualWeight(uid)
	log.Printf("panel: manual weight uid=%s requested=%v applied=%v", uid, wgt, applied)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "manual_weight": applied})
}

// parseWeightPatch 只认 {"weight": <number>}，其余键一律拒绝：
// 手滑多发一个字段却静默忽略，会让人以为改成功了（与 profile 的契约同口径）。
func parseWeightPatch(raw []byte) (float64, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var body map[string]json.RawMessage
	if err := dec.Decode(&body); err != nil {
		return 0, fmt.Errorf("请求体不是合法 JSON 对象")
	}
	if dec.More() {
		return 0, fmt.Errorf("请求体只能有一个 JSON 对象")
	}
	rawW, ok := body["weight"]
	if !ok {
		return 0, fmt.Errorf("缺少 weight 字段")
	}
	for k := range body {
		if k != "weight" {
			return 0, fmt.Errorf("不认识的字段 %q（只认 weight）", k)
		}
	}
	// json.Number 的坑：Unmarshal 到 json.Number **也接受 JSON 字符串**（"5" 会被
	// 原样塞进 Number 再 Float64 成功），于是「非法值 400」的口径被绕过。先按 token
	// 形状判：必须以数字或负号开头、且不是字符串/布尔/null。
	tok := bytes.TrimSpace(rawW)
	if len(tok) == 0 || (tok[0] != '-' && (tok[0] < '0' || tok[0] > '9')) {
		return 0, fmt.Errorf("weight 必须是 JSON 数字（不接受字符串 %s）", tok)
	}
	var num json.Number
	if err := json.Unmarshal(rawW, &num); err != nil {
		return 0, fmt.Errorf("weight 必须是数字")
	}
	v, err := num.Float64()
	if err != nil {
		return 0, fmt.Errorf("weight 必须是数字")
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("weight 必须是有限数字")
	}
	if v < 0 {
		return 0, fmt.Errorf("weight 不能为负（0 = 取消配置）")
	}
	return v, nil
}

// accountProfile 改本地资料（备注名 / 分组）。契约见 profile 包注释：
// 字段缺失 = 不改；"" = 清空；null / {} / 未知字段一律 400。
// 资料只是展示信息，不动凭证与运行状态——所以单独一条 PATCH，不挂在现有的
// enable/pause/clear 那一族动作上（那些都会改选号行为）。
func (p *Panel) accountProfile(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Profile == nil {
		writeErr(w, http.StatusNotImplemented, "profile api not available")
		return
	}
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	if _, exists := p.cfg.Pool.Status(uid); !exists {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<10))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read body failed")
		return
	}
	remark, group, err := parseProfilePatch(raw)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	entry, err := p.cfg.Profile.Patch(uid, remark, group)
	if err != nil {
		// 校验失败是 400；落盘失败是 500——用户必须知道「这次没改成功」。
		status := http.StatusInternalServerError
		if errors.Is(err, profile.ErrBadRequest) || errors.Is(err, profile.ErrNoChange) {
			status = http.StatusBadRequest
		}
		writeErr(w, status, err.Error())
		return
	}
	log.Printf("panel: profile updated uid=%s group=%q remark_set=%v", uid, entry.Group, entry.Remark != "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "remark": entry.Remark, "group": entry.Group})
}

// parseProfilePatch 只认 remark / group 两个键，其余一律拒绝：
// 前端手滑多发一个字段，静默忽略会让人以为改成功了。
func parseProfilePatch(raw []byte) (remark, group *string, err error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var body map[string]json.RawMessage
	if err := dec.Decode(&body); err != nil {
		return nil, nil, fmt.Errorf("请求体不是合法 JSON 对象")
	}
	if dec.More() {
		return nil, nil, fmt.Errorf("请求体只能有一个 JSON 对象")
	}
	if len(body) == 0 {
		return nil, nil, fmt.Errorf("没有要修改的字段")
	}
	for key := range body {
		if key != "remark" && key != "group" {
			return nil, nil, fmt.Errorf("不认识的字段：%s", key)
		}
	}
	read := func(key string) (*string, error) {
		raw, ok := body[key]
		if !ok {
			return nil, nil // 缺失 = 不改
		}
		// 必须显式挡 null：json.Unmarshal 把 null 解成 nil 且**不报错**，
		// 那就会被上层读成「字段缺失」→ 悄悄变成 no-op，与契约不符。
		if string(bytes.TrimSpace(raw)) == "null" {
			return nil, fmt.Errorf("%s 不能是 null，要清空请传空串", key)
		}
		var v *string
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("%s 必须是字符串", key)
		}
		if v == nil {
			return nil, fmt.Errorf("%s 必须是字符串", key)
		}
		return v, nil
	}
	if remark, err = read("remark"); err != nil {
		return nil, nil, err
	}
	if group, err = read("group"); err != nil {
		return nil, nil, err
	}
	return remark, group, nil
}

func (p *Panel) accountRemove(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	path, err := authPath(p.cfg.AuthDir, uid)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad uid")
		return
	}
	_, found, saveErr := p.cfg.Pool.Remove(uid)
	if !found {
		if _, statErr := os.Stat(path); statErr != nil {
			writeErr(w, http.StatusNotFound, "account not found")
			return
		}
	}
	// 释放出口绑定：否则该出口会被已删账号永久占住，后续账号首选这片时
	// 只会失败关闭（池大小≈账号数时直接无号可用）。
	upstream.ReleaseEgressKey("uid:" + uid)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		writeErr(w, http.StatusInternalServerError, "remove file failed")
		return
	}
	// 账号删了，资料也跟着删：UID 会被上游复用，留着会把别人的备注挂到新号上。
	// Remove 内部失败只记日志，不影响删除本身（凭证已经删掉，资料残留最多是脏数据）。
	if p.cfg.Profile != nil {
		p.cfg.Profile.Remove(uid)
	}
	if saveErr != nil {
		// 文件已删（重启按目录重建，账号不会回来），但状态文件没写上：
		// 仍然报错，让运维知道运行期状态与磁盘不一致。
		writeErr(w, http.StatusInternalServerError, "账号已删除，但状态落盘失败: "+publicErr(saveErr))
		return
	}
	log.Printf("panel: removed uid=%s", uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (p *Panel) refreshBalance(uid string) error {
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		return scheduler.ErrNotFound
	}
	// 口径感知：国内写积分、国际写美元。老接口 UserEntUsage 对国际号恒返回 0，
	// 面板就会显示成「无额度」——实测国际 Free plan 有 $1 额度、已用 $0.00059。
	u, err := p.cfg.Upstream.UserEntUsageDetail(a)
	if err != nil {
		return err
	}
	p.cfg.Pool.SetBalance(uid, pool.Balance{
		Unit: u.Unit, Remain: u.Remain, Total: u.Total,
		UsedUSD: u.UsedUSD, LimitUSD: u.LimitUSD,
		ExpireCredits: u.ExpireCredits,
	}, u.Expire)
	return nil
}

// rotateDevice 给账号换一套 ug 族设备指纹（种子 +1）并落盘。
//
// 用途：9074「当前参与用户太多」是设备维度风控，换设备号能脱开旧标记。
// **只在用户点按钮时发生**：自动重试业务错误是钉过的红线（见 TestClaimNotRetriedOnBusinessError），
// 这里是显式的人工动作，语义上不是重试。
func (p *Panel) rotateDevice(uid string) error {
	seed, ok, err := p.cfg.Pool.BumpDeviceSeed(uid)
	if !ok {
		return scheduler.ErrNotFound
	}
	if err != nil {
		return err
	}
	log.Printf("panel: rotate device uid=%s seed=%d", uid, seed)
	return nil
}

func (p *Panel) accountRotateDevice(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	if err := p.rotateDevice(uid); err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, scheduler.ErrNotFound) {
			code = http.StatusNotFound
		}
		writeErr(w, code, publicErr(err))
		return
	}
	st, _ := p.cfg.Pool.Status(uid)
	dev := ""
	if a := p.cfg.Pool.AuthByUID(uid); a != nil {
		dev = upstream.UGDeviceID(a)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": st, "device_id": dev})
}

// rotateDeviceAll 一键给全部账号换指纹（风控按设备维度批量标记时用）。
func (p *Panel) rotateDeviceAll(w http.ResponseWriter, r *http.Request) {
	failed := 0
	for _, st := range p.cfg.Pool.List() {
		if err := p.rotateDevice(st.UID); err != nil {
			failed++
			log.Printf("panel: rotate device uid=%s failed: %v", st.UID, err)
		}
	}
	p.writeOverview(w, map[string]any{"rotated_failed": failed})
}

func (p *Panel) uidFrom(w http.ResponseWriter, r *http.Request) (string, bool) {
	uid := r.PathValue("uid")
	if !validUID(uid) {
		writeErr(w, http.StatusBadRequest, "bad uid")
		return "", false
	}
	return uid, true
}

var uidRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func validUID(s string) bool { return uidRE.MatchString(s) }

// authPath 只允许 auths/trae-{uid}.json，拒绝路径穿越。
func authPath(dir, uid string) (string, error) {
	if dir == "" || !validUID(uid) {
		return "", fmt.Errorf("bad uid")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	full := filepath.Join(absDir, "trae-"+uid+".json")
	rel, err := filepath.Rel(absDir, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("bad uid")
	}
	return full, nil
}

func checkinErrorStatus(err error) int {
	var be *upstream.BusinessError
	if errors.As(err, &be) {
		return http.StatusConflict
	}
	return http.StatusBadGateway
}

func publicErr(err error) string {
	if err == nil {
		return ""
	}
	var ue *upstream.Error
	if errors.As(err, &ue) {
		msg := fmt.Sprintf("upstream %s http %d", ue.Kind, ue.Status)
		// 带上上游原话/我们翻的处置：没有它，「刷 token 失败」只剩一个状态码，
		// 运维看不出是「该重登」还是「网络抖动」（换票被拒的四个码就是这么翻出来的）。
		if ue.Msg != "" {
			msg += "：" + ue.Msg
		}
		return msg
	}
	return err.Error()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "encode failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

// fairnessOf 从账号行提取请求数，算均衡指标。
// 只取有成功/失败记录（SuccessCount+ErrTotal>0）的号：从未被选中的号请求数为 0，
// 它们的"没被用到"由 ActiveRatio 表达，不混进 Gini 的分母。
func fairnessOf(rows []accountRow) pool.Fairness {
	counts := make([]int64, 0, len(rows))
	for _, r := range rows {
		n := r.SuccessCount + r.ErrTotal
		if r.Usage != nil {
			n = r.Usage.Requests
		}
		counts = append(counts, n)
	}
	return pool.ComputeFairness(counts)
}
