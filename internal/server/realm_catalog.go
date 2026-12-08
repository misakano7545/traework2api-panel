// realm_catalog.go 出口目录快照（方案 E 第 1 层：目录证据）。
//
// 跨区回退的唯一依据是「目标地区确实有这个模型」。这个判断不能靠猜、更不能在
// 请求路径上现拉——回退必须离线、确定、可复现。所以每次 fetchDynamicModels
// 成功时把结果冻结成一份**不可变快照**（来源 + 抓取时间 + 版本号 + 地区→模型集合），
// 请求开始取一次指针，整个请求期间只看这一版：
//
//   - 目录更新中途不会让同一请求前后判据不一致（版本固定）；
//   - 快照构造完只读，多请求共享，不需要在读的时候持锁；
//   - 更新时间（fetched）参与过期判定：拉表失败/停更时旧快照到期即不再当证据。
//
// 与 dynamicModelsCache 的关系：那边是「在线服务用的可变索引」（每小时的整份替换，
// 供 mapModel/模型列表/选号用），这边是「回退判据的冻结副本」。两者同源但语义不同，
// 所以不共享结构：写索引时顺手装一份快照，读路径各自取各自需要的版本。
package server

import (
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"traework2api/internal/upstream"
)

// RealmCatalog 某个时刻的出口目录快照。构造后所有字段只读，可被并发共享。
type RealmCatalog struct {
	source  string
	fetched time.Time
	version uint64

	// entries realm → (小写模型名 → 上游规范拼写)。
	// 用大小写不敏感索引是因为 mapModel 的已知模型解析本来就是 EqualFold：
	// 客户端抄显示名（GLM-5.2 / glm-5.2）都会落到同一个规范名。证据判「同名」
	// 也必须同一口径，否则目录里明明有的模型会因大小写被判成「无证据」。
	entries map[string]map[string]string
}

// newRealmCatalogFromModels 从一次成功的模型拉取结果构造快照。
// models 里每条带 Realm（见 fetchDynamicModels 的按地区合并）。
func newRealmCatalogFromModels(source string, fetched time.Time, version uint64, models []upstream.ModelInfo) *RealmCatalog {
	entries := make(map[string]map[string]string)
	for _, mi := range models {
		realm := mi.Realm
		if realm == "" {
			realm = defaultRealmForCatalog
		}
		name := strings.TrimSpace(mi.ID)
		if name == "" {
			continue
		}
		m := entries[realm]
		if m == nil {
			m = make(map[string]string)
			entries[realm] = m
		}
		key := strings.ToLower(name)
		// 同一地区大小写不同的重复条目：保留先到的规范拼写（上游表里就是同一个模型）。
		if _, ok := m[key]; !ok {
			m[key] = name
		}
	}
	return &RealmCatalog{source: source, fetched: fetched, version: version, entries: entries}
}

// newRealmCatalogForTest 让测试不用拼 upstream.ModelInfo 也能造快照。
func newRealmCatalogForTest(source string, fetched time.Time, version uint64, models map[string][]string) *RealmCatalog {
	entries := make(map[string]map[string]string, len(models))
	for realm, names := range models {
		m := make(map[string]string, len(names))
		for _, name := range names {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			if _, ok := m[strings.ToLower(name)]; !ok {
				m[strings.ToLower(name)] = name
			}
		}
		entries[realm] = m
	}
	return &RealmCatalog{source: source, fetched: fetched, version: version, entries: entries}
}

// defaultRealmForCatalog 与 modelList 的兜底一致：无 Realm 的条目按国内版算。
const defaultRealmForCatalog = "cn"

// Source 目录来源（如上游端点），随日志/trace 一起出现，便于回溯证据出处。
func (c *RealmCatalog) Source() string {
	if c == nil {
		return ""
	}
	return c.source
}

// FetchedAt 快照抓取完成时刻（过期判定的基准）。
func (c *RealmCatalog) FetchedAt() time.Time {
	if c == nil {
		return time.Time{}
	}
	return c.fetched
}

// Version 快照版本号（每次成功拉表单调递增）。请求内固定，方便日志对账。
func (c *RealmCatalog) Version() uint64 {
	if c == nil {
		return 0
	}
	return c.version
}

// Canonical 查该地区有没有这个模型（大小写不敏感），命中返回目录里的规范拼写。
func (c *RealmCatalog) Canonical(realm, model string) (string, bool) {
	if c == nil || realm == "" {
		return "", false
	}
	m := c.entries[realm]
	if m == nil {
		return "", false
	}
	name, ok := m[strings.ToLower(strings.TrimSpace(model))]
	return name, ok
}

// Has 该地区目录里是否有这个模型。
func (c *RealmCatalog) Has(realm, model string) bool {
	_, ok := c.Canonical(realm, model)
	return ok
}

// Expired 快照是否已不能再当证据。
//
//   - nil / 从未成功拉过（fetched 为零值）→ 过期（没有证据就不能回退）；
//   - ttl <= 0 用缺省 1h（与 dynamicModelsTTL 同量级，但不复用常量：
//     目录证据的有效期是策略参数，允许比在线索引更短）；
//   - 时钟回拨（now 早于 fetched）不算过期——未来时间戳仍是最新证据。
func (c *RealmCatalog) Expired(now time.Time, ttl time.Duration) bool {
	if c == nil || c.fetched.IsZero() {
		return true
	}
	if ttl <= 0 {
		ttl = defaultCatalogTTL
	}
	return now.Sub(c.fetched) > ttl
}

// defaultCatalogTTL 目录证据缺省有效期。
const defaultCatalogTTL = time.Hour

// Realms 快照覆盖的地区（排序，日志/测试用）。
func (c *RealmCatalog) Realms() []string {
	if c == nil {
		return nil
	}
	out := make([]string, 0, len(c.entries))
	for realm := range c.entries {
		out = append(out, realm)
	}
	sort.Strings(out)
	return out
}

// realmCatalogHolder Handler 上的目录快照槽。
//
// 用 atomic.Pointer 而不是 RWMutex：读路径只需要「取当前指针」这一件事，
// 取完立刻脱离锁/原子域。**绝不能**在持有任何目录读锁时去调 pool 的取号方法——
// 取号会拿 pool.mu，目录更新（fetchDynamicModels）又会去问上游，两者叠在一起就是
// 一条「目录更新等上游、取号等目录」的跨层死锁链。本类型只暴露「装载/取指针」，
// 请求侧取到指针后与目录再无交互。
type realmCatalogHolder struct {
	cur atomic.Pointer[RealmCatalog]
	seq atomic.Uint64
}

// installRealmCatalog 冻结一份新快照。只在 fetchDynamicModels 成功路径调用。
func (h *Handler) installRealmCatalog(models []upstream.ModelInfo) *RealmCatalog {
	c := newRealmCatalogFromModels(upstream.EpModels, time.Now(), h.realmCat.seq.Add(1), models)
	h.realmCat.cur.Store(c)
	return c
}

// realmCatalogSnapshot 取当前目录快照指针（可能为 nil = 还没成功拉过表）。
// 调用方拿到后必须立即返回，不得在持锁状态下继续取号。
func (h *Handler) realmCatalogSnapshot() *RealmCatalog {
	return h.realmCat.cur.Load()
}
