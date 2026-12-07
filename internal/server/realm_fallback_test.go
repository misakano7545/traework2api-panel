package server

// realm_fallback_test.go 回退图（方案 E 第 2 层）的判据固化。
//
// 这里全是纯函数测试：不建 Handler、不打上游。重点是把「什么情况下**不**回退」
// 钉死——回退是异常路径，宽松一寸，线上就会多出一堆无法解释的跨区账单。

import (
	"net/http/httptest"
	"testing"
	"time"

	"traework2api/internal/auth"
)

func testCatalog(now time.Time) *RealmCatalog {
	return newRealmCatalogForTest("test", now, 3, map[string][]string{
		auth.RealmCN:   {"glm-5.2", "qwen3.8-max"},
		auth.RealmIntl: {"glm-5.2", "dola-seed-2.0-code"},
	})
}

func mustGraph(t *testing.T, edges []FallbackEdge, mappings []FallbackMapping) *FallbackGraph {
	t.Helper()
	g, err := NewFallbackGraph(edges, mappings)
	if err != nil {
		t.Fatalf("NewFallbackGraph: %v", err)
	}
	return g
}

func enabledPolicy() FallbackPolicy {
	return FallbackPolicy{Enabled: true, CatalogTTL: time.Hour, MaxHops: 2, MaxSteps: 2}
}

// TestFallbackStepsBidirectionalCycle 双向环必须终止且只走一遍对端。
// 没有 visited 时 cn→intl→cn→… 会一直排下去（配置上环是最自然的写法）。
func TestFallbackStepsBidirectionalCycle(t *testing.T) {
	now := time.Now()
	cat := testCatalog(now)
	g := mustGraph(t, []FallbackEdge{
		{From: auth.RealmCN, To: auth.RealmIntl},
		{From: auth.RealmIntl, To: auth.RealmCN},
	}, nil)

	steps := g.Steps(cat, auth.RealmCN, "glm-5.2", false, enabledPolicy(), now)
	if len(steps) != 1 || steps[0].Realm != auth.RealmIntl {
		t.Fatalf("cn 出发应只得到 intl 一步，got=%+v", steps)
	}
	back := g.Steps(cat, auth.RealmIntl, "glm-5.2", false, enabledPolicy(), now)
	if len(back) != 1 || back[0].Realm != auth.RealmCN {
		t.Fatalf("intl 出发应只得到 cn 一步（不能弹回出发地），got=%+v", back)
	}
}

// TestFallbackStepsNoEvidence 图里有边但目标目录没有该模型 → 不回退。
func TestFallbackStepsNoEvidence(t *testing.T) {
	now := time.Now()
	cat := testCatalog(now)
	g := mustGraph(t, []FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, nil)

	if steps := g.Steps(cat, auth.RealmCN, "cn-only-model", false, enabledPolicy(), now); len(steps) != 0 {
		t.Fatalf("目标地区无目录证据却产生了回退：%+v", steps)
	}
	// 目录整个没覆盖目标地区也一样（Has 为 false）。
	onlyCN := newRealmCatalogForTest("test", now, 4, map[string][]string{auth.RealmCN: {"glm-5.2"}})
	if steps := g.Steps(onlyCN, auth.RealmCN, "glm-5.2", false, enabledPolicy(), now); len(steps) != 0 {
		t.Fatalf("目标地区无目录快照却产生了回退：%+v", steps)
	}
}

// TestFallbackStepsExpiredCatalog 目录过期 → 整份证据作废，一步都不回退。
func TestFallbackStepsExpiredCatalog(t *testing.T) {
	now := time.Now()
	cat := testCatalog(now.Add(-2 * time.Hour))
	g := mustGraph(t, []FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, nil)

	if steps := g.Steps(cat, auth.RealmCN, "glm-5.2", false, enabledPolicy(), now); len(steps) != 0 {
		t.Fatalf("过期目录仍被当证据：%+v", steps)
	}
	// 从未成功拉过表的 nil 快照同样不能回退。
	if steps := g.Steps(nil, auth.RealmCN, "glm-5.2", false, enabledPolicy(), now); len(steps) != 0 {
		t.Fatalf("nil 目录仍被当证据：%+v", steps)
	}
}

// TestFallbackStepsExplicitVeto 显式出口（前缀/Header/query）→ 永不回退。
func TestFallbackStepsExplicitVeto(t *testing.T) {
	now := time.Now()
	cat := testCatalog(now)
	g := mustGraph(t, []FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, nil)
	if steps := g.Steps(cat, auth.RealmCN, "glm-5.2", true, enabledPolicy(), now); len(steps) != 0 {
		t.Fatalf("explicit=true 仍产生回退：%+v", steps)
	}
}

// TestExplicitRealmFromRequest Header/query 都算显式否决；非法值也否决但不改路由。
func TestExplicitRealmFromRequest(t *testing.T) {
	cases := []struct {
		name     string
		target   string
		headers  map[string]string
		want     string
		present  bool
	}{
		{name: "header-intl", target: "/v1/chat/completions", headers: map[string]string{"X-TW2A-Realm": "intl"}, want: auth.RealmIntl, present: true},
		{name: "header-alias-global", target: "/v1/chat/completions", headers: map[string]string{"X-Trae-Realm": "Global"}, want: auth.RealmIntl, present: true},
		{name: "query-cn", target: "/v1/chat/completions?realm=cn", want: auth.RealmCN, present: true},
		{name: "query-alias", target: "/v1/chat/completions?trae_realm=international", want: auth.RealmIntl, present: true},
		{name: "invalid-value-still-veto", target: "/v1/chat/completions", headers: map[string]string{"X-TW2A-Realm": "mars"}, want: "", present: true},
		{name: "none", target: "/v1/chat/completions", want: "", present: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", tc.target, nil)
			for k, v := range tc.headers {
				r.Header.Set(k, v)
			}
			got, present := explicitRealmFromRequest(r)
			if got != tc.want || present != tc.present {
				t.Fatalf("got=(%q,%v) want=(%q,%v)", got, present, tc.want, tc.present)
			}
		})
	}
}

// TestFallbackStepsMappingPriority 有映射时用映射的名字，但仍须目标目录证明；
// 同名可用的模型也必须在目标目录里（大小写不敏感，取目录里的规范拼写）。
func TestFallbackStepsMappingPriority(t *testing.T) {
	now := time.Now()
	// 国际目录里既有映射目标 dola-seed-2.0-code，也有同名 glm-5.2。
	cat := testCatalog(now)
	g := mustGraph(t, []FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, []FallbackMapping{
		{FromRealm: auth.RealmCN, Model: "qwen3.8-max", ToRealm: auth.RealmIntl, ToModel: "dola-seed-2.0-code"},
	})

	steps := g.Steps(cat, auth.RealmCN, "qwen3.8-max", false, enabledPolicy(), now)
	if len(steps) != 1 {
		t.Fatalf("映射后应有一步：%+v", steps)
	}
	if steps[0].Model != "dola-seed-2.0-code" || !steps[0].ViaMapping {
		t.Fatalf("映射未优先：%+v", steps)
	}

	// 映射目标在目标目录缺失 → 跳过（不能因为「有映射」就免证据）。
	missing := newRealmCatalogForTest("test", now, 5, map[string][]string{auth.RealmIntl: {"glm-5.2"}})
	if got := g.Steps(missing, auth.RealmCN, "qwen3.8-max", false, enabledPolicy(), now); len(got) != 0 {
		t.Fatalf("映射目标无目录证据仍回退：%+v", got)
	}

	// 无映射但同名存在：用目录里的规范拼写。
	same := g.Steps(cat, auth.RealmCN, "GLM-5.2", false, enabledPolicy(), now)
	if len(same) != 1 || same[0].Model != "glm-5.2" || same[0].ViaMapping {
		t.Fatalf("同名回退应取目录规范拼写：%+v", same)
	}
}

// TestFallbackStepsDisabledAndEmpty 开关关/空图都=完全不回退（旧行为）。
func TestFallbackStepsDisabledAndEmpty(t *testing.T) {
	now := time.Now()
	cat := testCatalog(now)
	g := mustGraph(t, []FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, nil)

	pol := enabledPolicy()
	pol.Enabled = false
	if steps := g.Steps(cat, auth.RealmCN, "glm-5.2", false, pol, now); len(steps) != 0 {
		t.Fatalf("Enabled=false 仍回退：%+v", steps)
	}

	empty := mustGraph(t, nil, nil)
	if !empty.Empty() {
		t.Fatal("无边的图必须是 Empty")
	}
	if steps := empty.Steps(cat, auth.RealmCN, "glm-5.2", false, enabledPolicy(), now); len(steps) != 0 {
		t.Fatalf("空图仍回退：%+v", steps)
	}
}

// TestFallbackStepsMaxHopsAndSteps 跳数/步数上限生效。
func TestFallbackStepsMaxHopsAndSteps(t *testing.T) {
	now := time.Now()
	cat := testCatalog(now)
	g := mustGraph(t, []FallbackEdge{
		{From: auth.RealmCN, To: auth.RealmIntl, Order: 1},
	}, nil)

	pol := enabledPolicy()
	pol.MaxHops = 0 // 用缺省 2；单边不应受影响
	if steps := g.Steps(cat, auth.RealmCN, "glm-5.2", false, pol, now); len(steps) != 1 {
		t.Fatalf("单边一步：%+v", steps)
	}
	pol.MaxSteps = 1
	pol.MaxHops = 1
	if steps := g.Steps(cat, auth.RealmCN, "glm-5.2", false, pol, now); len(steps) != 1 {
		t.Fatalf("MaxSteps=1：%+v", steps)
	}
}

// TestFallbackGraphValidation 非法地区/空端点必须报错（fail fast，不静默丢边）。
func TestFallbackGraphValidation(t *testing.T) {
	if _, err := NewFallbackGraph([]FallbackEdge{{From: auth.RealmCN, To: "mars"}}, nil); err == nil {
		t.Fatal("未知地区应报错")
	}
	if _, err := NewFallbackGraph([]FallbackEdge{{From: "", To: auth.RealmIntl}}, nil); err == nil {
		t.Fatal("空 from 应报错")
	}
	if _, err := NewFallbackGraph(nil, []FallbackMapping{{FromRealm: auth.RealmCN, Model: "m", ToRealm: "mars"}}); err == nil {
		t.Fatal("映射目标地区未知应报错")
	}
	if _, err := NewFallbackGraph(nil, []FallbackMapping{
		{FromRealm: auth.RealmCN, Model: "m", ToRealm: auth.RealmIntl},
		{FromRealm: auth.RealmCN, Model: "M", ToRealm: auth.RealmIntl},
	}); err == nil {
		t.Fatal("同一模型大小写重复映射应报错")
	}
}

// TestFallbackGraphVersionByContent 版本只随内容变：写法顺序不同 → 同版本。
func TestFallbackGraphVersionByContent(t *testing.T) {
	a := mustGraph(t, []FallbackEdge{
		{From: auth.RealmCN, To: auth.RealmIntl, Order: 2},
		{From: auth.RealmCN, To: auth.RealmIntl, Order: 1},
	}, nil)
	b := mustGraph(t, []FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl, Order: 1}}, nil)
	if a.Version() == 0 || a.Version() != b.Version() {
		t.Fatalf("同内容版本应相同：a=%d b=%d", a.Version(), b.Version())
	}
	c := mustGraph(t, []FallbackEdge{{From: auth.RealmIntl, To: auth.RealmCN}}, nil)
	if c.Version() == a.Version() {
		t.Fatal("不同内容版本不应相同")
	}
}

// TestFallbackEdgeOrder 多条边按 order 升序；同 order 按配置出现顺序。
func TestFallbackEdgeOrder(t *testing.T) {
	// 只有两个合法地区，重复边会被去重；这里用「先配 intl 再配 intl」验证 order
	// 最小值生效，同时验证解析顺序稳定（不 panic、不重复）。
	g := mustGraph(t, []FallbackEdge{
		{From: auth.RealmCN, To: auth.RealmIntl, Order: 9},
		{From: auth.RealmCN, To: auth.RealmIntl, Order: 1},
	}, nil)
	if got := g.edges[auth.RealmCN]; len(got) != 1 || got[0] != auth.RealmIntl {
		t.Fatalf("去重结果=%v", got)
	}
}
