// realm_fallback.go 出口回退有向图（方案 E 第 2 层：图 + 显式否决）。
//
// 目标很窄：**同一个模型在本地区耗尽时，按运维配置的有序图换到另一个地区再试一次**。
// 它不是「随便换个出口再赌一把」，每一步都必须同时满足：
//
//  1. 图里确实有这条有向边（按 order 排序，一条边只走一次）；
//  2. 目标地区目录里确实有这个模型（目录证据，见 realm_catalog.go）；
//     显式映射（mapping）只负责换名字——换完仍要目标目录证明，否则仍然跳过；
//  3. 客户端没有显式指定出口（前缀 / Header / query 任一出现 = 永不回退）。
//
// 这里全部是**纯函数**：不联网、不取号、不持任何锁。调用方在请求开始时取一次
// 图与目录指针（版本固定），之后遍历只用这两份不可变数据。visited 是每次调用
// 新建的局部集合——一个请求一份，天然互不干扰；双向环（cn↔intl）靠它终止，
// 跳数上限与总时限是兜底，不是唯一防线。

package server

import (
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/upstream"
)

// FallbackEdge 一条出口回退边：from 地区耗尽时允许尝试 to 地区。
// Order 小的先试；相同 Order 按配置出现顺序（稳定排序）。
type FallbackEdge struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Order int    `json:"order"`
}

// FallbackMapping 目标地区里同一个模型叫什么。
//
// 例：cn 的 qwen3.8-max 在国际版目录里叫 qwen3.8，就配
// {from_realm:"cn", model:"qwen3.8-max", to_realm:"intl", to_model:"qwen3.8"}。
// ToModel 留空 = 同名（等价于不配置，但仍算显式映射，优先级高于同名猜测）。
type FallbackMapping struct {
	FromRealm string `json:"from_realm"`
	Model     string `json:"model"`
	ToRealm   string `json:"to_realm"`
	ToModel   string `json:"to_model"`
}

// FallbackPolicy 回退策略的全部可调项。零值 = 关闭且空图（完全旧行为）。
type FallbackPolicy struct {
	// Enabled 总开关，缺省 false：键缺席/零值都保持旧行为。
	Enabled bool
	// CatalogTTL 目录证据有效期；<= 0 用 defaultCatalogTTL（1h）。
	CatalogTTL time.Duration
	// MaxHops 最多跨几个区（从起始地区算起的边数）；<= 0 用 2。
	MaxHops int
	// MaxSteps 一个请求最多拿几个候选出口；<= 0 用 2。
	MaxSteps int
	// TotalBudget 进入第一个回退出口前的总时限；<= 0 表示不限（仍受 MaxHops 约束）。
	// 语义是「不再**开始**新的出口」，不是硬砍正在跑的流。
	TotalBudget time.Duration
	// CatalogFailOpen 目录 fail-open（2026-12-07）：目录拉取失败/过期时，仍按 edges
	// 里写明的目标出口继续回退，但每一步都没有「目标地区确实有这个模型」的证据。
	// 缺省 false = fail-closed（无证据不回退，与旧行为逐字节一致）。开启时必须打
	// WARN 并在 overview 里标 catalog_state=stale，让运维看得见。
	//
	// 它不绕过两条硬规则：显式出口永不回退、已出帧不跨区（后者在 handler 的
	// done 分支，与策略无关）。也不在没有 edges 时凭空造目标。
	CatalogFailOpen bool
}

const (
	defaultFallbackMaxHops  = 2
	defaultFallbackMaxSteps = 2
	// hardFallbackSteps 兜底上限：即使配置写了个很大的 MaxSteps，一个请求也最多
	// 试这么多个出口——回退是补救，不该变成把请求拖到天荒地老的放大器。
	hardFallbackSteps = 8
)

// FallbackStep 一个可尝试的回退出口。
type FallbackStep struct {
	Realm string
	Model string
	// ViaMapping 该步的模型名来自 mapping（而不是同名直取）。
	ViaMapping bool
	// Hops 距离起始地区的边数（1 = 直接邻区）。
	Hops int
}

type fallbackMappingTarget struct {
	realm string
	model string
}

// FallbackGraph 不可变的有向图 + 模型映射表。
//
// version 由内容算出（同样的配置无论写法顺序如何都是同一版），请求侧把它打进
// 日志即可对账「这次请求看的是哪一版图」。更新走「整份替换指针」，不做原地修改。
type FallbackGraph struct {
	version  uint64
	edges    map[string][]string
	mappings map[string]fallbackMappingTarget // key: fromRealm+"\x00"+lower(model)
}

// NewFallbackGraph 校验并编译边表/映射表。非法配置一律报错（fail fast），
// 不静默跳过——写错地区名的边如果被悄悄丢掉，运维会以为回退开着，其实永远不生效。
func NewFallbackGraph(edges []FallbackEdge, mappings []FallbackMapping) (*FallbackGraph, error) {
	g := &FallbackGraph{
		edges:    make(map[string][]string),
		mappings: make(map[string]fallbackMappingTarget),
	}
	// 去重 + 稳定排序：同一对 (from,to) 配多次以 Order 最小的为准。
	type edgeKey struct{ from, to string }
	type edgeRec struct {
		order int
		seq   int
	}
	seen := map[edgeKey]edgeRec{}
	seq := 0
	for _, e := range edges {
		from := strings.ToLower(strings.TrimSpace(e.From))
		to := strings.ToLower(strings.TrimSpace(e.To))
		if from == "" || to == "" {
			return nil, fmt.Errorf("egress.edges: from/to 不能为空")
		}
		if err := checkFallbackRealm(from); err != nil {
			return nil, fmt.Errorf("egress.edges: %w", err)
		}
		if err := checkFallbackRealm(to); err != nil {
			return nil, fmt.Errorf("egress.edges: %w", err)
		}
		if from == to {
			// 自环毫无意义（同一地区不会「回退」到自己），但也不值得让整个配置启动失败。
			continue
		}
		k := edgeKey{from, to}
		prev, ok := seen[k]
		if !ok || e.Order < prev.order {
			seen[k] = edgeRec{order: e.Order, seq: seq}
		}
		seq++
	}
	type orderedEdge struct {
		from, to string
		order    int
		seq      int
	}
	list := make([]orderedEdge, 0, len(seen))
	for k, rec := range seen {
		list = append(list, orderedEdge{from: k.from, to: k.to, order: rec.order, seq: rec.seq})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].order != list[j].order {
			return list[i].order < list[j].order
		}
		if list[i].seq != list[j].seq {
			return list[i].seq < list[j].seq
		}
		return list[i].to < list[j].to
	})
	for _, e := range list {
		g.edges[e.from] = append(g.edges[e.from], e.to)
	}
	for _, m := range mappings {
		fromRealm := strings.ToLower(strings.TrimSpace(m.FromRealm))
		toRealm := strings.ToLower(strings.TrimSpace(m.ToRealm))
		model := strings.TrimSpace(m.Model)
		if fromRealm == "" || toRealm == "" || model == "" {
			return nil, fmt.Errorf("egress.mappings: from_realm/model/to_realm 不能为空")
		}
		if err := checkFallbackRealm(fromRealm); err != nil {
			return nil, fmt.Errorf("egress.mappings: %w", err)
		}
		if err := checkFallbackRealm(toRealm); err != nil {
			return nil, fmt.Errorf("egress.mappings: %w", err)
		}
		toModel := strings.TrimSpace(m.ToModel)
		if toModel == "" {
			toModel = model
		}
		key := fallbackMappingKey(fromRealm, model)
		if _, dup := g.mappings[key]; dup {
			return nil, fmt.Errorf("egress.mappings: %s:%s 重复配置", fromRealm, model)
		}
		g.mappings[key] = fallbackMappingTarget{realm: toRealm, model: toModel}
	}
	g.version = g.computeVersion()
	return g, nil
}

// checkFallbackRealm 当前只支持已实现的地区出口（cn / intl）。
// 这样写死是有意的：图里出现 third-party 地区也没有账号可接，只会浪费一次尝试。
func checkFallbackRealm(realm string) error {
	if realm == auth.RealmCN || realm == auth.RealmIntl {
		return nil
	}
	return fmt.Errorf("未知地区 %q（只认 %s / %s）", realm, auth.RealmCN, auth.RealmIntl)
}

func fallbackMappingKey(realm, model string) string {
	return realm + "\x00" + strings.ToLower(strings.TrimSpace(model))
}

// computeVersion 内容指纹：边与映射规范化后算 FNV-1a。
// 只用于日志/测试对账，不参与任何路由决策。
func (g *FallbackGraph) computeVersion() uint64 {
	if g == nil {
		return 0
	}
	h := fnv.New64a()
	realms := make([]string, 0, len(g.edges))
	for realm := range g.edges {
		realms = append(realms, realm)
	}
	sort.Strings(realms)
	for _, realm := range realms {
		_, _ = h.Write([]byte("E" + realm + ">"))
		for _, to := range g.edges[realm] {
			_, _ = h.Write([]byte(to + ","))
		}
		_, _ = h.Write([]byte(";"))
	}
	keys := make([]string, 0, len(g.mappings))
	for k := range g.mappings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		m := g.mappings[k]
		_, _ = h.Write([]byte("M" + k + ">" + m.realm + "/" + m.model + ";"))
	}
	return h.Sum64()
}

// Version 图的内容版本。
func (g *FallbackGraph) Version() uint64 {
	if g == nil {
		return 0
	}
	return g.version
}

// Empty 空图 = 关闭。即使 Enabled 写成 true，没有边也没有任何回退发生。
func (g *FallbackGraph) Empty() bool {
	return g == nil || len(g.edges) == 0
}

// Steps 计算本次请求可尝试的回退出口序列。
//
// explicit=true（前缀/Header/query 显式指定出口）时直接返回 nil：显式否决优先于
// 一切策略，客户端说走哪个区就只走哪个区，失败也不偷偷换。
//
// 目录证据：cat 为 nil 或已过期时整份不参与（没有证据就不回退）；每个候选步
// 都要在**目标地区**目录里命中该模型（大小写不敏感），mapping 换名后同样要证明。
func (g *FallbackGraph) Steps(cat *RealmCatalog, startRealm, startModel string, explicit bool, pol FallbackPolicy, now time.Time) []FallbackStep {
	if explicit || g == nil || g.Empty() || !pol.Enabled {
		return nil
	}
	// 目录过期/从未拉到：缺省 fail-closed（没有证据就不回退）。CatalogFailOpen 时
	// 继续走，但每个候选都只用 edges/mappings 里写明的名字，不再问目录要证据。
	stale := cat.Expired(now, pol.CatalogTTL)
	if stale && !pol.CatalogFailOpen {
		return nil
	}
	startRealm = strings.ToLower(strings.TrimSpace(startRealm))
	startModel = strings.TrimSpace(startModel)
	if startRealm == "" || startModel == "" {
		return nil
	}
	maxHops := pol.MaxHops
	if maxHops <= 0 {
		maxHops = defaultFallbackMaxHops
	}
	maxSteps := pol.MaxSteps
	if maxSteps <= 0 {
		maxSteps = defaultFallbackMaxSteps
	}
	if maxSteps > hardFallbackSteps {
		maxSteps = hardFallbackSteps
	}

	// visited 按地区记（不是按模型）：一个出口地区在一次请求里只进一次。
	// 双向环 cn↔intl 因此天然终止；同一地区即使有多个模型映射也不再重复进。
	visited := map[string]bool{startRealm: true}
	type node struct {
		realm string
		model string
		hops  int
	}
	queue := []node{{realm: startRealm, model: startModel}}
	steps := make([]FallbackStep, 0, maxSteps)
	for len(queue) > 0 && len(steps) < maxSteps {
		cur := queue[0]
		queue = queue[1:]
		if cur.hops >= maxHops {
			continue
		}
		for _, next := range g.edges[cur.realm] {
			if visited[next] {
				continue
			}
			targetModel := cur.model
			via := false
			if m, ok := g.mappings[fallbackMappingKey(cur.realm, cur.model)]; ok && m.realm == next {
				targetModel, via = m.model, true
			}
			canon, ok := cat.Canonical(next, targetModel)
			if stale {
				// fail-open：没有目录证据，只认配置里写明的目标（mapping 换名仍是
				// 配置的一部分）。名字为空说明边/映射写坏了——跳过，不凭空造。
				canon, ok = strings.TrimSpace(targetModel), strings.TrimSpace(targetModel) != ""
			}
			if !ok {
				// 无证据（目标目录没有这个模型 / 目录根本没覆盖该区）→ 跳过这条边。
				continue
			}
			visited[next] = true
			steps = append(steps, FallbackStep{
				Realm:      next,
				Model:      canon,
				ViaMapping: via,
				Hops:       cur.hops + 1,
			})
			queue = append(queue, node{realm: next, model: canon, hops: cur.hops + 1})
			if len(steps) >= maxSteps {
				break
			}
		}
	}
	return steps
}

// ---------------------------------------------------------------------------
// 显式出口（永不回退）
// ---------------------------------------------------------------------------

// 显式出口的三种来源。Header 取两个常见拼写：本项目自己的 X-TW2A-Realm 是
// 文档口径，X-Trae-Realm 方便沿用客户端既有习惯；query 认 realm / trae_realm。
var explicitRealmHeaders = []string{"X-TW2A-Realm", "X-Trae-Realm"}
var explicitRealmQueries = []string{"realm", "trae_realm"}

// explicitRealmFromRequest 读取显式出口。
//
// 返回 (realm, present)：
//   - present=true 表示客户端**明确表态**了（哪怕值非法、哪怕值是空的）：
//     这种请求永不回退——客户端要自己掌控出口，就别偷偷替它换区；
//   - realm 为规范化后的地区（cn/intl），无法识别时为空串（只否决，不改变路由）。
//
// 优先级：Header > query（prefix 由调用方处理，它更高）。
func explicitRealmFromRequest(r *http.Request) (string, bool) {
	if r == nil {
		return "", false
	}
	for _, name := range explicitRealmHeaders {
		vals, ok := r.Header[http.CanonicalHeaderKey(name)]
		if !ok {
			continue
		}
		if len(vals) == 0 {
			return "", true
		}
		return normalizeExplicitRealm(vals[0]), true
	}
	if r.URL != nil {
		q := r.URL.Query()
		for _, name := range explicitRealmQueries {
			vals, ok := q[name]
			if !ok {
				continue
			}
			if len(vals) == 0 {
				return "", true
			}
			return normalizeExplicitRealm(vals[0]), true
		}
	}
	return "", false
}

// normalizeExplicitRealm 把客户端写法归一到本项目两个地区名；认不出返回空。
func normalizeExplicitRealm(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case auth.RealmCN, "china", "domestic", "mainland":
		return auth.RealmCN
	case auth.RealmIntl, "international", "global", "int'l":
		return auth.RealmIntl
	}
	return ""
}

// ---------------------------------------------------------------------------
// Handler 侧的图状态
// ---------------------------------------------------------------------------

// fallbackState 图 + 策略的整份替换槽。
//
// 写侧只有配置热更新（低频），读侧每个对话请求一次；用 RWMutex 只为「整份替换
// 不撕裂」，读到的指针本身不可变。**取完快照立即解锁**，绝不在锁内取池锁。
type fallbackState struct {
	mu     sync.RWMutex
	graph  *FallbackGraph
	policy FallbackPolicy
}

// SetFallback 热更新回退图与策略（面板保存配置 / 启动时调用）。
// graph 为 nil 或空图时等价于关闭；policy.Enabled=false 同样关闭（双保险）。
func (h *Handler) SetFallback(policy FallbackPolicy, graph *FallbackGraph) {
	if policy.MaxHops <= 0 {
		policy.MaxHops = defaultFallbackMaxHops
	}
	if policy.MaxSteps <= 0 {
		policy.MaxSteps = defaultFallbackMaxSteps
	}
	h.fallback.mu.Lock()
	h.fallback.policy = policy
	h.fallback.graph = graph
	h.fallback.mu.Unlock()
}

// fallbackSnapshot 一个请求固定下来的图/目录/策略版本。
type fallbackSnapshot struct {
	Catalog *RealmCatalog
	Graph   *FallbackGraph
	Policy  FallbackPolicy
}

// fallbackSnapshot 取当前版本。目录与图分别取一次指针，各自不可变；
// 两者不是同一个配置事务也无妨——版本号会随日志输出，便于事后对账。
func (h *Handler) fallbackSnapshot() fallbackSnapshot {
	h.fallback.mu.RLock()
	graph, policy := h.fallback.graph, h.fallback.policy
	h.fallback.mu.RUnlock()
	return fallbackSnapshot{
		Catalog: h.realmCatalogSnapshot(),
		Graph:   graph,
		Policy:  policy,
	}
}

// Steps 用快照算回退出口（纯函数，不联网、不取号）。
func (s fallbackSnapshot) Steps(startRealm, startModel string, explicit bool, now time.Time) []FallbackStep {
	return s.Graph.Steps(s.Catalog, startRealm, startModel, explicit, s.Policy, now)
}

// Enabled 该快照是否会真的产生回退（空图/关闭/无图都返回 false）。
func (s fallbackSnapshot) Enabled() bool {
	return s.Policy.Enabled && s.Graph != nil && !s.Graph.Empty()
}

// CatalogState 目录证据的当前状态（日志/面板摘要用）：
//
//	disabled —— 回退关闭或图是空的（此时目录状态没有意义）；
//	missing  —— 开着但从未成功拉过表（快照为 nil）；
//	stale    —— 快照过期（超过 CatalogTTL）；
//	ok       —— 有新鲜的目录证据。
func (s fallbackSnapshot) CatalogState(now time.Time) string {
	if !s.Enabled() {
		return "disabled"
	}
	if s.Catalog == nil || s.Catalog.FetchedAt().IsZero() {
		return "missing"
	}
	if s.Catalog.Expired(now, s.Policy.CatalogTTL) {
		return "stale"
	}
	return "ok"
}

// CatalogFailOpen 当前快照是否在目录不可用时仍允许回退。
func (s fallbackSnapshot) CatalogFailOpen() bool { return s.Policy.CatalogFailOpen }

// EdgeCount 图里配置的去重边数（面板摘要用）。
func (g *FallbackGraph) EdgeCount() int {
	if g == nil {
		return 0
	}
	n := 0
	for _, tos := range g.edges {
		n += len(tos)
	}
	return n
}

// EgressSummary 出口回退的只读摘要（面板 overview 的 egress 字段）。
//
// catalog_state 是这里最关键的运维信号：ok = 有新鲜目录证据；stale = 快照过期；
// missing = 从未拉到过；disabled = 回退关闭/空图。stale/missing 且 fail_open=true
// 时回退仍在工作，但每一步都没有「目标地区确实有这个模型」的证据。
func (h *Handler) EgressSummary() map[string]any {
	now := time.Now()
	s := h.fallbackSnapshot()
	out := map[string]any{
		"enabled":           s.Enabled(),
		"catalog_state":     s.CatalogState(now),
		"catalog_fail_open": s.CatalogFailOpen(),
	}
	if s.Graph != nil {
		out["graph_version"] = s.Graph.Version()
		out["edges"] = s.Graph.EdgeCount()
	}
	if ttl := s.Policy.CatalogTTL; ttl > 0 {
		out["catalog_ttl_sec"] = int(ttl.Seconds())
	}
	if c := s.Catalog; c != nil {
		out["catalog_version"] = c.Version()
		out["catalog_source"] = c.Source()
		if f := c.FetchedAt(); !f.IsZero() {
			out["catalog_fetched_at"] = f.Format(time.RFC3339)
		}
	}
	return out
}

// sessionKeyForExit 把会话粘性键按出口分域。
//
// 为什么需要：会话粘性键（conversation_id / prompt_cache_key 派生）原本直连
// 「一个 uid」。跨区回退时如果沿用同一个键，原地区的绑定会被拿去匹配目标地区的
// 账号池（Realm 过滤后必然 StickyDropped → 解绑），而且回退成功后会把目标地区的
// 账号绑到原键上，下一次回原地区又得解绑一次——两个出口来回打架。按地区分域后，
// 每个出口各有一份绑定，互不影响；原出口的键保持原样（零行为变化）。
func sessionKeyForExit(base, realm string) string {
	if base == "" {
		return ""
	}
	return base + "\x00exit:" + realm
}

// isRequestLevelError 是否「请求本身的问题」（参数错 / 模型不存在 / 通道拒绝），
// 这类错误换号或换区都只会被同一份请求再拒一次，必须停在原地如实回给客户端。
//
// 与 chatCompletions 里那两处判断同口径，只是提前到「换区决策」之前：
// HTTP 级看 upstream.Error.Kind；流内错误看 SOLOStreamError.Kind()（它不走 HTTP 状态）。
func isRequestLevelError(err error) bool {
	if err == nil {
		return false
	}
	var ue *upstream.Error
	if errors.As(err, &ue) && (ue.Kind == upstream.ErrClient || ue.Kind == upstream.ErrNone) {
		return true
	}
	var se *upstream.SOLOStreamError
	if errors.As(err, &se) && se.Kind() == upstream.ErrNone {
		return true
	}
	return false
}
