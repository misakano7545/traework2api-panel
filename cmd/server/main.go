// main.go traework2api 入口：加载配置 → 构建 pool → 起 HTTP 服务。
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/billing"
	"traework2api/internal/keyquota"
	"traework2api/internal/panel"
	"traework2api/internal/pool"
	"traework2api/internal/profile"
	"traework2api/internal/reqlog"
	"traework2api/internal/scheduler"
	"traework2api/internal/server"
	"traework2api/internal/session"
	"traework2api/internal/upstream"
	"traework2api/internal/usage"
)

// appVersion 面板版本，透出到 /panel/api/overview 的 version（与 workbuddy2api-panel 同口径）。
// 本地构建/源码跑显示 dev；发版由 CI 用 -X main.appVersion=<tag 版本> 注入。
var appVersion = "dev"

// fallbackPolicy 把配置翻成 server 侧的回退策略（唯一转换点：启动与热改走同一个函数）。
// 缺省值在这里兜一层，避免「热改时字段为空」把 MaxHops 变成 0 而静默关掉回退。
func fallbackPolicy(c *Config) server.FallbackPolicy {
	return server.FallbackPolicy{
		Enabled:     c.Egress.Enabled,
		CatalogTTL:  c.EgressCatalogTTL,
		MaxHops:     c.Egress.MaxHops,
		MaxSteps:    c.Egress.MaxSteps,
		TotalBudget: c.EgressTotalBudget,
		// 目录 fail-open 是热项：面板保存后下一次重建策略就生效。
		CatalogFailOpen: c.Egress.CatalogFailOpen,
	}
}

// applyEgress 编译并安装回退图。配置非法返回错误（启动路径 fail fast，
// 热改路径在落盘前就报错）。
func applyEgress(h *server.Handler, c *Config) error {
	g, err := server.NewFallbackGraph(c.Egress.Edges, c.Egress.Mappings)
	if err != nil {
		return err
	}
	h.SetFallback(fallbackPolicy(c), g)
	return nil
}

// limitsOf 把配置翻成池参数（唯一转换点：启动与热改走同一个函数，不会两处漂移）。
func limitsOf(c *Config) pool.Limits {
	return pool.Limits{
		MaxInFlight:        c.Pool.MaxInFlight,
		BreakerThreshold:   c.Pool.BreakerThreshold,
		BreakerCooldown:    c.BreakerCooldownDur,
		BreakerCooldownMax: c.BreakerCooldownMaxD,
		DegradeThreshold:   c.Pool.DegradeThreshold,
		DegradeCooldown:    c.DegradeCooldownDur,
		DegradeCooldownMax: c.DegradeCooldownMaxD,
		IdleWeightPerHour:  c.Pool.IdleWeightPerHour,
		IdleWeightMax:      c.Pool.IdleWeightMax,
		ExpiringSoon:       c.ExpiringSoonDur,
		PlanCooldown:       c.PlanCreditDur,
		SoftCooldown:       c.SoftRateDur,
		SoftCooldownMax:    c.SoftRateMaxDur,
		DailyReqCap:        c.Pool.DailyReqCap,
		// 并发闸（0 = 关闭，负值在 normalize 已拦）。
		GlobalMaxInFlight: c.Pool.GlobalMaxInFlight,
		ModelMaxInFlight:  c.Pool.ModelMaxInFlight,
		QueueCap:          c.Pool.QueueCap,
		QueueLaneCap:      c.Pool.QueueLaneCap,
		// 账号池限流（2026-12-10）：两项都靠 ApplyLimits 的 >= 0 覆盖，
		// 所以这里必须**如实传原值**（包括 0），不能像 bool 那样当哨兵。
		MaxActiveAccounts: c.Pool.MaxActiveAccounts,
		AccountRPM:        c.Pool.AccountRPM,
		QueueWait:         c.QueueWaitDur,
		// 注意：方案 B 的两个开关（DeferredBlame / FailLadder）**不**放在 Limits 里
		// 让 ApplyLimits 消费——ApplyLimits 是「零值 = 不改」的数值语义，bool 的 false
		// 无法区分「不改」与「关掉」。它们由调用点在 ApplyLimits 之后显式 Set*。
	}
}

// applyUpstream 出站身份与超时（启动与热改共用）。
func applyUpstream(up *upstream.Client, c *Config) {
	up.SetTimeouts(
		time.Duration(c.Upstream.TimeoutSeconds)*time.Second,
		// Transport 兜底取「所有模型里的最大值」；实际裁决在请求级定时器（SetHeaderPolicy）。
		time.Duration(c.MaxHeaderTimeoutSeconds())*time.Second,
		time.Duration(c.Upstream.IdleTimeoutSeconds)*time.Second,
	)
	up.SetHeaderPolicy(
		time.Duration(c.Upstream.HeaderTimeoutSeconds)*time.Second,
		c.ModelHeaderTimeoutDurations(),
	)
	// 聚合出站速率闸：启动与热改都走这里，保证不会两处漂移。
	// limiter 由 upstream.New() 一次建好、终身不换（只热改速率），
	// 所以这里只 SetRate，不涉及指针替换，也没有并发创建问题。
	// egress_rpm=0 时 SetRate 关闸（Enabled()==false，Transport 直接放行）。
	up.SetEgressRate(c.Pool.EgressRPM, c.Pool.EgressBurst)
	// M4 缺口②：T2 设备头归一化（15 位 device / 64 hex machine），缺省 true。
	up.SetT2NormalizeDeviceHeaders(c.T2NormalizeDeviceHeaders == nil || *c.T2NormalizeDeviceHeaders)
	upstream.SetIdentity(c.Upstream.UserAgent, c.Upstream.ClientVersion)
	upstream.SetDevice(c.Upstream.DeviceBrand, c.Upstream.OsVersion)
	// TLS 指纹：空 = 内置默认（chrome_133）。值非法只记日志不拦启动 ——
	// 这一层是「更像客户端」的增强，不该成为起不来的单点。
	if err := upstream.SetTLSFingerprint(c.Upstream.TLSFingerprint); err != nil {
		log.Printf("[upstream] TLS 指纹配置无效，沿用当前档位（%s）: %v", upstream.TLSFingerprintName(), err)
	}
	// 出口代理池：空 = 直连。解析失败是原子的（旧池原样保留），日志必须
	// 如实区分「沿用旧池」和「确实直连」，不能让运维按错日志排查。
	if err := upstream.SetEgress(c.Egress.Proxies); err != nil {
		if n := upstream.EgressCount(); n > 0 {
			log.Printf("[upstream] 出口代理配置无效，继续沿用现有 %d 个出口: %v", n, err)
		} else {
			log.Printf("[upstream] 出口代理配置无效，本进程全部直连: %v", err)
		}
	} else if n := upstream.EgressCount(); n > 0 {
		log.Printf("[upstream] 出口分片 %d 个，按账号粘性分配", n)
	}
	// agent 基址：显式配置优先，留空回落内置常量；两者都只是「兜底」——
	// domains.go 的自动发现一旦拿到结果就覆盖它们（见 Client.effectiveAgentBase）。
	// 这里**必须显式写回**（不能只在非空时赋值）：否则面板里清空该项后，旧值会留在
	// 结构体里，用户以为清掉了其实没有。写侧走 SetAgentHosts：请求路径在并发读这两个
	// 字段（applyUpstream 是热路径，配置一改就调）。
	cn, intl := c.Upstream.AgentHost, c.Upstream.AgentHostIntl
	if cn == "" {
		cn = upstream.AgentHost
	}
	if intl == "" {
		intl = upstream.AgentHostIntl
	}
	up.SetAgentHosts(cn, intl)
}

// applyCheckinToggles 把签到域的两个两态开关（方案 D）落到池上。
// 抽成函数是为了让 cmd/server 的端到端测试与启动/热改共用**同一份**接线：
// 若这里写错（例如硬编码 true），启动与热改两条路会一起错，测试也能当场发现。
func applyCheckinToggles(p *pool.Pool, c *Config) {
	p.SetCheckinDualCooldown(c.Pool.CheckinDualCooldown)
	p.SetCheckinDeviceRotation(c.Pool.CheckinDeviceRotation)
}

// usagePathFor 由 state 文件路径推出用量台账路径：同目录、文件名 usage.json。
// 这样 config 里改 state_file 时用量数据跟着走，不用多加一个配置项。
func usagePathFor(stateFile string) string { return stateSibling(stateFile, "usage.json") }

// requestArchiveDir 请求归档目录：显式配置优先，否则 state 文件同级的 requests/。
func requestArchiveDir(cfg *Config) string {
	if d := cfg.Logging.RequestArchiveDir; d != "" {
		return d
	}
	return stateSibling(cfg.StateFile, "requests")
}

// stateSibling 返回与 state 文件同目录的指定文件名路径（相对路径场景回落当前目录）。
func stateSibling(stateFile, name string) string {
	dir := filepath.Dir(stateFile)
	if dir == "" || dir == "." {
		return name
	}
	return filepath.Join(dir, name)
}

func main() {
	cfgPath := flag.String("config", "config.json", "path to config json")
	flag.Parse()

	// 必须在创建任何窗口之前声明 DPI 感知，否则原生托盘菜单在高分屏上会被系统
	// 按位图放大、字体发虚。非 Windows 平台是空实现（见 desktop_other.go）。
	prepareDesktopUI()

	logs := panel.NewRing(400)
	// 走 desktopLogTargets 而不是裸 io.MultiWriter：Windows 双击启动时控制台会被
	// 脱离（见 prepareDesktopUI），stderr 句柄随之失效，裸 MultiWriter 会在第一个
	// writer 报错时连日志环一起断掉。
	log.SetOutput(io.MultiWriter(desktopLogTargets(logs)...))

	// 首次运行自动落一份推荐配置（后面改配置就有文件可编辑/可版本化）。
	if *cfgPath != "" {
		if _, statErr := os.Stat(*cfgPath); os.IsNotExist(statErr) {
			key, err := WriteDefault(*cfgPath)
			if err != nil {
				log.Printf("生成默认配置 %s 失败（继续用内置默认值）: %v", *cfgPath, err)
			} else {
				log.Printf("首次运行：已生成默认配置 %s（已随机生成 api_key）", *cfgPath)
				// 密钥只写 stderr，不进日志环：面板的日志视图里不该出现可用于登录的密钥
				// （环里的脱敏规则是兜底，不是许可）。journalctl / 终端里能看到。
				fmt.Fprintf(os.Stderr, "api_key = %s   （写在 %s 的 api_key 里，也可在面板里改）\n", key, *cfgPath)
			}
		}
	}
	cfg, err := Load(*cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	auths, err := auth.LoadDir(cfg.AuthDir)
	if err != nil {
		log.Fatalf("load auths: %v", err)
	}
	log.Printf("loaded %d account(s) from %s", len(auths), cfg.AuthDir)

	bound := cfg.Clone()
	var cfgMu sync.Mutex

	p := pool.New(cfg.StateFile)
	if sp := pool.SidecarPath(cfg.StateFile); sp != "" {
		log.Printf("[pool] 新增状态 sidecar: %s（版本 %d；旧版只读写 state.json 时保持原样）", sp, pool.StateSidecarVersion)
	}
	p.ApplyLimits(limitsOf(cfg))
	p.SetDeferredBlame(cfg.Pool.DeferredBlame) // 两态开关不进 ApplyLimits（零值≠不改）
	p.SetFailLadder(cfg.Pool.FailLadder)
	p.SetSelectionPipeline(cfg.Pool.SelectionPipeline) // 方案 C 选号管线（缺省关）
	p.SetQueuePerModel(cfg.Pool.QueuePerModel)         // 有界排队按模型分道（缺省关）
	applyCheckinToggles(p, cfg)                        // 方案 D（缺省关）
	p.SetAsyncStateSave(cfg.Pool.AsyncStateSave)       // 异步落盘（缺省关）
	p.SyncToDir(auths)                                 // 对齐：剔除 state.json 中已删除 auth 文件的幽灵账号
	// 退出前排空异步落盘的队列：未写完的快照不能随进程一起丢。
	// Close 在终态写失败时会返回错误（旧实现恒 nil），进程退出前必须留痕。
	defer func() {
		if err := p.Close(); err != nil {
			log.Printf("[pool] 退出前关池失败: %v", err)
		}
	}()

	// 用量台账：进程内累计 + 防抖原子落盘，面板「用量」视图读它。
	usagePath := usagePathFor(cfg.StateFile)
	rec := usage.New(usagePath)
	rec.Start()
	defer rec.Stop()
	log.Printf("[usage] 用量台账 %s（%s）", usagePath, rec.Describe())

	// Key 级日配额：与 usage 台账分开落盘（不同维度，复用会污染聚合口径）。
	kqPath := cfg.KeyQuotaFile
	if strings.TrimSpace(kqPath) == "" {
		kqPath = filepath.Join(filepath.Dir(cfg.StateFile), "keyquota.json")
	}
	// 缓存命中回查（2026-12-04）：默认关闭，配置 billing.enabled=true 才生效。
	var billc *billing.Client
	if cfg.Billing.Enabled {
		to := time.Duration(cfg.Billing.TimeoutSeconds) * time.Second
		billc = billing.New(to)
		n := cfg.Billing.MaxConcurrency
		if n <= 0 {
			n = server.BillConcurrencyDefault
		}
		log.Printf("[billing] 缓存命中回查已启用（超时 %v，并发上限 %d）——SSE 报 0 时异步补真值", to, n)
	}
	kq := keyquota.New(kqPath)
	if len(cfg.Keys) > 0 {
		log.Printf("[keyquota] 多密钥 %d 把，配额台账 %s", len(cfg.Keys), kqPath)
	}

	// 请求记录：内存指标 + 可选 JSONL 归档（面板「运行日志」页的请求记录）。
	// 归档目录缺省为 state 文件同级的 requests/（改 state_file 即跟着搬）。
	rlog := reqlog.New(reqlog.Config{
		Dir:           requestArchiveDir(cfg),
		Enabled:       cfg.Logging.RequestArchiveEnabled,
		RetentionDays: cfg.Logging.RequestArchiveRetentionDays,
		MaxBytes:      int64(cfg.Logging.RequestArchiveMaxMB) << 20,
	})
	defer rlog.Close()
	if cfg.Logging.RequestArchiveEnabled {
		log.Printf("[reqlog] 请求归档 %s（保留 %d 天 / 上限 %d MB）", requestArchiveDir(cfg),
			cfg.Logging.RequestArchiveRetentionDays, cfg.Logging.RequestArchiveMaxMB)
	} else {
		log.Printf("[reqlog] 请求记录仅存内存（最近 100 条）；开启 logging.request_archive_enabled 可跨重启保留")
	}

	up := upstream.New()
	applyUpstream(up, cfg)
	// 账单回查也走同一条出口：不注入的话，报 0 时的回查请求会绕过速率闸，
	// 配置的 egress_rpm 就不等于真实出站量（复审 P1）。
	// 共享同一个 Limiter，所以热改 egress_rpm 会同时作用于两者，无需重启。
	if billc != nil {
		billc.SetEgressLimiter(up.EgressLimiter)
	}

	// 会话粘性：同一会话的多轮请求粘同一账号（上游 prompt 缓存命中）。
	sess := session.New(session.Config{
		Enabled:    cfg.SessionSticky.Enabled,
		TTL:        cfg.SessionTTL,
		GCInterval: cfg.SessionGCInterval,
		IdleTTL:    cfg.SessionIdleTTL,
	})
	defer sess.Stop()

	sch := scheduler.New(scheduler.Config{
		Pool:                   p,
		Upstream:               up,
		CheckinHours:           cfg.Schedule.CheckinHours,
		KeepaliveHours:         cfg.Schedule.KeepaliveHours,
		CheckinEnabled:         cfg.Schedule.CheckinEnabled,
		KeepaliveEnabled:       cfg.Schedule.KeepaliveEnabled,
		BalanceRefreshInterval: cfg.BalanceRefreshInt,
		CheckinPendingWindow:   cfg.CheckinPendingWindowDur,
	})

	poolCircuitEnabled := cfg.Pool.PoolCircuitEnabled == nil || *cfg.Pool.PoolCircuitEnabled
	var poolCircuit *server.PoolCircuitBreaker
	if poolCircuitEnabled {
		cc := server.CircuitConfig{
			Enabled:   true,
			Threshold: cfg.Pool.PoolCircuitThreshold,
			Window:    cfg.PoolCircuitWindowDur,
		}
		if cc.Threshold <= 0 {
			cc.Threshold = 4
		}
		if cc.Window <= 0 {
			cc.Window = 60 * time.Second
		}
		poolCircuit = server.NewPoolCircuitBreaker(&cc)
		log.Printf("[pool-circuit] 池级 4011 短熔断启用：threshold=%d window=%v levels=10m/20m/40m/60m", cc.Threshold, cc.Window)
	} else {
		log.Printf("[pool-circuit] 池级 4011 短熔断已禁用（pool_circuit_enabled=false）")
	}

	t2FallbackEnabled := cfg.T2FallbackEnabled == nil || *cfg.T2FallbackEnabled
	log.Printf("[transport] priority=%s t2_models=%v t2_exclude=%v normalize_device_headers=%v",
		cfg.TransportPriority, cfg.T2Models, cfg.T2ExcludeModels,
		cfg.T2NormalizeDeviceHeaders != nil && *cfg.T2NormalizeDeviceHeaders)

	h := server.NewHandler(server.Config{
		Pool:                     p,
		PoolCircuit:              poolCircuit,
		Upstream:                 up,
		APIKey:                   cfg.APIKey,
		DefaultModel:             cfg.DefaultModel,
		PromptMode:               cfg.Prompt.Mode,
		PromptText:               cfg.PromptText,
		MaxFunction:              cfg.Upstream.MaxFunction,
		Session:                  sess,
		Usage:                    rec,
		RequestLog:               rlog,
		RequestClientInfo:        cfg.Logging.RequestClientInfo,
		Keys:                     cfg.Keys,
		KeyQuota:                 kq,
		Billing:                  billc,
		BillingMaxConcurrency:    cfg.Billing.MaxConcurrency,
		CreditsEnabled:           cfg.Billing.Enabled && cfg.Billing.CreditsEnabled,
		CreditWaitStream:         time.Duration(cfg.Billing.CreditsWaitStreamMS) * time.Millisecond,
		CreditWaitBody:           time.Duration(cfg.Billing.CreditsWaitBodyMS) * time.Millisecond,
		StreamMode:               cfg.StreamRecovery.Mode,
		StreamFirstTokenTimeout:  time.Duration(cfg.StreamRecovery.FirstTokenTimeoutMs) * time.Millisecond,
		StreamMaxAggregateBytes:  cfg.StreamRecovery.MaxAggregateBytes,
		ForceTransport:           cfg.ForceTransport,
		T2FallbackEnabled:        t2FallbackEnabled,
		T2FallbackModels:         cfg.T2FallbackModels,
		TransportPriority:        cfg.TransportPriority,
		T2Models:                 cfg.T2Models,
		T2ExcludeModels:          cfg.T2ExcludeModels,
		T2NormalizeDeviceHeaders: cfg.T2NormalizeDeviceHeaders != nil && *cfg.T2NormalizeDeviceHeaders,
		QuotaTotal:               cfg.KeyQuotaTotalDaily,
	})
	// 出口回退（方案 E）：启动时编译一次图，非法配置直接退出（fail fast）。
	// 缺省（enabled=false / edges 为空）完全关闭，行为与旧版逐位一致。
	if err := applyEgress(h, cfg); err != nil {
		log.Fatalf("egress: %v", err)
	}
	if cfg.Egress.Enabled && len(cfg.Egress.Edges) > 0 {
		log.Printf("[egress] 出口回退已启用：%d 条边 / %d 条映射（catalog_ttl=%v max_hops=%d max_steps=%d budget=%v）",
			len(cfg.Egress.Edges), len(cfg.Egress.Mappings),
			cfg.EgressCatalogTTL, cfg.Egress.MaxHops, cfg.Egress.MaxSteps, cfg.EgressTotalBudget)
	} else {
		log.Printf("[egress] 出口回退关闭（默认；单出口轮转，失败回 503）")
	}
	// 账号资料（备注名/分组）：独立文件，与凭证/池状态互不干扰。
	// 落点跟 state_file 同目录：改 state_file 就是改整个数据目录。
	prof := profile.New(filepath.Join(filepath.Dir(cfg.StateFile), "profiles.json"))
	// 启动时对齐一次：账号文件被手工删掉的，资料不应该永远留着（否则 UID 被复用时
	// 会挂上一个陌生人的备注）。只删不在池里的，不新增也不改已有条目。
	{
		live := make(map[string]bool, len(p.List()))
		for _, st := range p.List() {
			live[st.UID] = true
		}
		if dropped := prof.Prune(live); dropped > 0 {
			log.Printf("[profile] 启动清理：%d 条资料对应的账号已不在池中", dropped)
		}
	}

	var pn *panel.Panel // 先声明：SaveConfig 闭包里要调 pn.ApplyAPIKey，赋值在这之后
	pn = panel.New(panel.Config{
		Pool:       p,
		Upstream:   up,
		Scheduler:  sch,
		AuthDir:    cfg.AuthDir,
		Profile:    prof,
		APIKey:     cfg.APIKey,
		BindAll:    bindsAllInterfaces(cfg.Listen),
		Version:    appVersion,
		Logs:       logs,
		Models:     h.Models,
		Usage:      rec,
		RequestLog: rlog,
		ConfigPath: *cfgPath,
		// 出口回退摘要：每次 overview 现算（目录快照/图都是原子的，不持锁）。
		Egress: h.EgressSummary,
		LoadConfig: func() (any, error) {
			cfgMu.Lock()
			defer cfgMu.Unlock()
			// 如实回显整份配置（含 api_key）：面板显示的就是 config.json 的内容。
			return cfg.Clone(), nil
		},
		SaveConfig: func(raw []byte) ([]string, error) {
			cfgMu.Lock()
			defer cfgMu.Unlock()
			next, err := ParseBody(cfg, raw)
			if err != nil {
				return nil, err
			}
			path := *cfgPath
			if path == "" {
				path = "config.json"
			}
			// 图先在内存里编译成功再落盘：否则文件已改、运行态没改，
			// 面板显示的和实际跑的对不上（egress 是热项，不靠重启兜底）。
			graph, err := server.NewFallbackGraph(next.Egress.Edges, next.Egress.Mappings)
			if err != nil {
				return nil, fmt.Errorf("egress: %w", err)
			}
			if err := SaveFile(path, next); err != nil {
				return nil, err
			}
			*cfg = *next
			// 热生效：池参数、运行期设置、出站身份/超时、会话粘性开关。
			// 排程（时点/开关/余额周期）不走这里，如实报"需重启"（RestartFields）。
			p.ApplyLimits(limitsOf(next))
			p.SetDeferredBlame(next.Pool.DeferredBlame)
			p.SetFailLadder(next.Pool.FailLadder)
			p.SetSelectionPipeline(next.Pool.SelectionPipeline)
			p.SetQueuePerModel(next.Pool.QueuePerModel)
			applyCheckinToggles(p, next)
			p.SetAsyncStateSave(next.Pool.AsyncStateSave) // 异步落盘（两态；关闭时持锁排空队列）
			// pending 窗口是热项：改完下一轮 pending 就按新时长，不要求重启。
			sch.SetCheckinPendingWindow(next.CheckinPendingWindowDur)
			h.SetFallback(fallbackPolicy(next), graph)
			h.ApplyRuntime(server.Runtime{
				DefaultModel:             next.DefaultModel,
				PromptMode:               next.Prompt.Mode,
				PromptText:               next.PromptText,
				MaxFunction:              next.Upstream.MaxFunction,
				APIKey:                   next.APIKey,
				ForceTransport:           next.ForceTransport,
				T2FallbackEnabled:        next.T2FallbackEnabled == nil || *next.T2FallbackEnabled,
				T2FallbackModels:         next.T2FallbackModels,
				TransportPriority:        next.TransportPriority,
				T2Models:                 next.T2Models,
				T2ExcludeModels:          next.T2ExcludeModels,
				T2NormalizeDeviceHeaders: next.T2NormalizeDeviceHeaders != nil && *next.T2NormalizeDeviceHeaders,
			})
			pn.ApplyAPIKey(next.APIKey) // 面板自己也认新密钥，否则保存完就把自己挡在门外
			applyUpstream(up, next)
			sess.Apply(session.Config{Enabled: next.SessionSticky.Enabled, TTL: next.SessionTTL, IdleTTL: next.SessionIdleTTL})
			// 来源记录开关是热项（每次请求现读）；归档段需重启，由 RestartFields 如实报出。
			h.SetRequestClientInfo(next.Logging.RequestClientInfo)
			return RestartFields(bound, next), nil
		},
	})
	h.MountPanel(pn)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go sch.Run(ctx)
	// 启动补跑：排程定在 9 点而进程 10 点才起来是常态，不补跑等于当天整天不签。
	go sch.CatchUp()
	// agent 基址的动态发现（TNC get_domains/v5）：首轮在后台跑，不阻塞启动；
	// 失败或关掉都只是回落常量，不影响出流。见 internal/upstream/domains.go。
	up.StartHostDiscovery(ctx, cfg.Upstream.HostDiscovery,
		time.Duration(cfg.Upstream.HostDiscoveryHours)*time.Hour)

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           h,
		ReadHeaderTimeout: 30 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	host := cfg.Listen
	if strings.HasPrefix(host, ":") {
		host = "127.0.0.1" + host
	}
	panelURL := "http://" + host + "/panel/"
	log.Printf("traework2api listening on %s (api_key=%v) panel %s", cfg.Listen, cfg.APIKey != "", panelURL)

	// 系统托盘（仅 Windows，其它平台是空实现）。放在独立 goroutine：
	// 托盘内部任何一步失败/panic 只写日志并返回，HTTP 服务不受影响。
	// WaitGroup 让退出路径能**有界等待**托盘清理（NIM_DELETE/DestroyWindow/
	// UnregisterClass）跑完——否则通知区会残留图标。
	var trayWG sync.WaitGroup
	trayWG.Add(1)
	go func() {
		defer trayWG.Done()
		startDesktop(ctx, stop, panelURL, desktopStatsFor(p, rec), appVersion)
	}()

	serveErr := srv.ListenAndServe()
	// 无论是信号关停还是监听失败，都先确保 ctx 已取消（幂等），再给托盘最多 2s
	// 收尾；托盘卡死不能拖住整个进程退出。
	stop()
	if !waitDesktopShutdown(&trayWG, 2*time.Second) {
		log.Printf("WARN: 托盘退出超时（2s），继续退出")
	}

	if serveErr != nil && serveErr != http.ErrServerClosed {
		// 不能用 log.Fatalf：它走 os.Exit，会跳过所有 defer——包括 p.Close()
		// （异步落盘未排空的快照就此丢失）。先显式关池再以同样的非零码退出。
		log.Printf("http: %v", serveErr)
		if cerr := p.Close(); cerr != nil {
			log.Printf("[pool] 退出前关池失败: %v", cerr)
		}
		os.Exit(1)
	}
	log.Printf("bye")
}
