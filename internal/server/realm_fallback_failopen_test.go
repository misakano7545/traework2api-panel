package server

// realm_fallback_failopen_test.go 目录 fail-open（2026-12-07）的两面判据：
//
//   - 缺省（fail-closed）逐字节不变：目录缺失/过期 → 一步都不回退；
//   - fail-open 时无目录仍按 edges 回退，且只认配置里写明的目标（mapping 换名照用，
//     空名字跳过，绝不凭空造）；
//   - 两条硬规则不受影响：显式出口永不回退、已出帧不跨区；
//   - 目录新鲜时 fail-open 不改变证据判据（目标目录没这个模型仍然跳过）；
//   - 摘要把 catalog_state 标成 stale/missing，让运维看得见。

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"testing"
	"time"

	"traework2api/internal/auth"
)

func failOpenPolicy() FallbackPolicy {
	p := enabledPolicy()
	p.CatalogFailOpen = true
	return p
}

// 缺省 fail-closed：目录过期 → 没有候选（回滚门槛，必须逐字节旧行为）。
func TestFailOpenDefaultStillClosed(t *testing.T) {
	now := time.Now()
	stale := newRealmCatalogForTest("test", now.Add(-3*time.Hour), 1, map[string][]string{
		auth.RealmCN:   {"glm-5.2"},
		auth.RealmIntl: {"glm-5.2"},
	})
	g := mustGraph(t, []FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, nil)
	if steps := g.Steps(stale, auth.RealmCN, "glm-5.2", false, enabledPolicy(), now); len(steps) != 0 {
		t.Fatalf("缺省 fail-closed 不该回退，got=%+v", steps)
	}
	// nil 目录同样不回退。
	if steps := g.Steps(nil, auth.RealmCN, "glm-5.2", false, enabledPolicy(), now); len(steps) != 0 {
		t.Fatalf("无目录时 fail-closed 不该回退，got=%+v", steps)
	}
}

// fail-open：目录过期/缺失时仍按 edges 给出目标（名字来自配置）。
func TestFailOpenWithoutCatalogUsesEdges(t *testing.T) {
	now := time.Now()
	g := mustGraph(t, []FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, nil)
	for _, cat := range []*RealmCatalog{
		nil,
		newRealmCatalogForTest("test", now.Add(-3*time.Hour), 1, map[string][]string{auth.RealmCN: {"glm-5.2"}}),
	} {
		steps := g.Steps(cat, auth.RealmCN, "glm-5.2", false, failOpenPolicy(), now)
		if len(steps) != 1 || steps[0].Realm != auth.RealmIntl || steps[0].Model != "glm-5.2" {
			t.Fatalf("fail-open 应给出 1 步 intl/glm-5.2，got=%+v", steps)
		}
	}
}

// fail-open 仍不绕过显式出口否决。
func TestFailOpenExplicitStillNeverFallsBack(t *testing.T) {
	now := time.Now()
	g := mustGraph(t, []FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, nil)
	if steps := g.Steps(nil, auth.RealmCN, "glm-5.2", true, failOpenPolicy(), now); len(steps) != 0 {
		t.Fatalf("显式出口永不回退，got=%+v", steps)
	}
}

// fail-open 不凭空造目标：空图 / 边指向空模型名都跳过。
func TestFailOpenNoEdgesNoTargets(t *testing.T) {
	now := time.Now()
	empty := mustGraph(t, nil, nil)
	if steps := empty.Steps(nil, auth.RealmCN, "glm-5.2", false, failOpenPolicy(), now); len(steps) != 0 {
		t.Fatalf("空图不该造出目标，got=%+v", steps)
	}
	// 起点模型名为空（入站没有模型名）→ 也不该产出「空名字」的出口。
	g := mustGraph(t, []FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, nil)
	if steps := g.Steps(nil, auth.RealmCN, "", false, failOpenPolicy(), now); len(steps) != 0 {
		t.Fatalf("空模型名不该产出目标，got=%+v", steps)
	}
}

// fail-open 只在「目录不可用」时放宽：目录新鲜时仍然要目标地区真有这个模型。
func TestFailOpenFreshCatalogStillNeedsEvidence(t *testing.T) {
	now := time.Now()
	cat := newRealmCatalogForTest("test", now, 1, map[string][]string{
		auth.RealmCN:   {"glm-5.2"},
		auth.RealmIntl: {"qwen3.8-max"}, // 没有 glm-5.2
	})
	g := mustGraph(t, []FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, nil)
	if steps := g.Steps(cat, auth.RealmCN, "glm-5.2", false, failOpenPolicy(), now); len(steps) != 0 {
		t.Fatalf("目录新鲜时仍要证据，got=%+v", steps)
	}
}

// fail-open 下 mapping 换名照用（配置里的目标名是可信输入）。
func TestFailOpenUsesMappingName(t *testing.T) {
	now := time.Now()
	g := mustGraph(t, []FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, []FallbackMapping{
		{FromRealm: auth.RealmCN, Model: "glm-5.2", ToRealm: auth.RealmIntl, ToModel: "glm-5.2-intl"},
	})
	steps := g.Steps(nil, auth.RealmCN, "glm-5.2", false, failOpenPolicy(), now)
	if len(steps) != 1 || steps[0].Model != "glm-5.2-intl" || !steps[0].ViaMapping {
		t.Fatalf("fail-open 应用 mapping 的目标名，got=%+v", steps)
	}
}

// 端到端：目录过期 + fail-open → 真换到目标区；并打出 WARN、摘要是 stale。
func TestFailOpenServesWithStaleCatalog(t *testing.T) {
	up, calls := recordingUpstream(t, func(call int, c wireCall) (int, string, bool) {
		return 200, soloSSE, true
	})
	h := NewHandler(Config{Pool: testPoolWith(intlAuth("i1", "at-intl")), Upstream: up})
	setCatalogForTest(t, h, 3*time.Hour, map[string][]string{
		auth.RealmCN:   {"glm-5.2"},
		auth.RealmIntl: {"glm-5.2"},
	})
	g, err := NewFallbackGraph([]FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pol := failOpenPolicy()
	pol.TotalBudget = time.Minute
	h.SetFallback(pol, g)

	// 摘要必须先如实标 stale（运维看得见「现在是盲跳」）。
	sum := h.EgressSummary()
	if sum["catalog_state"] != "stale" {
		t.Fatalf("catalog_state 应为 stale，got %v", sum["catalog_state"])
	}
	if sum["catalog_fail_open"] != true {
		t.Fatalf("摘要应标出 fail_open=true，got %v", sum["catalog_fail_open"])
	}

	// WARN 日志：fail-open 真生效时必须留痕。
	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(oldOut)

	rec := postChat(t, h, "/v1/chat/completions", chatBody("glm-5.2"), nil)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if len(*calls) != 1 || (*calls)[0].auth != "Cloud-IDE-JWT at-intl" {
		t.Fatalf("应真用国际号，calls=%+v", *calls)
	}
	if !strings.Contains(buf.String(), "WARN egress fallback") ||
		!strings.Contains(buf.String(), "catalog_fail_open=true") {
		t.Fatalf("fail-open 生效时应打 WARN，日志：%s", buf.String())
	}
}

// 端到端：fail-open 也不许绕过「显式出口永不回退」。
func TestFailOpenExplicitExitStillNoFallback(t *testing.T) {
	up, calls := recordingUpstream(t, func(call int, c wireCall) (int, string, bool) {
		t.Errorf("显式出口失败后不该打第二次上游（更不该换区）")
		return 200, soloSSE, true
	})
	h := NewHandler(Config{Pool: testPoolWith(intlAuth("i1", "at-intl")), Upstream: up})
	setCatalogForTest(t, h, 3*time.Hour, nil)
	g, _ := NewFallbackGraph([]FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, nil)
	pol := failOpenPolicy()
	pol.TotalBudget = time.Minute
	h.SetFallback(pol, g)

	rec := postChat(t, h, "/v1/chat/completions", chatBody("cn:glm-5.2"), nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if len(*calls) != 0 {
		t.Fatalf("显式出口不该发出任何上游请求，got %d", len(*calls))
	}
}

// 端到端：fail-open 也不许绕过「已出帧不跨区」。
func TestFailOpenNoCrossRealmAfterStreamFrames(t *testing.T) {
	up, calls := recordingUpstream(t, func(call int, c wireCall) (int, string, bool) {
		if call == 1 {
			return 200, noDoneSeg, true // 有正文、无 done 的断流
		}
		return 200, soloSSE, true
	})
	h := NewHandler(Config{
		Pool:     testPoolWith(cnAuth("c1", "at-cn"), intlAuth("i1", "at-intl")),
		Upstream: up,
	})
	setCatalogForTest(t, h, 3*time.Hour, nil)
	g, _ := NewFallbackGraph([]FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, nil)
	pol := failOpenPolicy()
	pol.TotalBudget = time.Minute
	h.SetFallback(pol, g)

	rec := postChat(t, h, "/v1/chat/completions",
		`{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	for _, c := range *calls {
		if c.auth != "Cloud-IDE-JWT at-cn" {
			t.Fatalf("fail-open 下已出帧仍跨区：出现非 cn 调用 %q", c.auth)
		}
	}
}

// 摘要的状态机：disabled / missing / stale / ok 四档都要能区分。
func TestEgressSummaryCatalogStates(t *testing.T) {
	now := time.Now()
	h := NewHandler(Config{Pool: testPoolWith(cnAuth("c1", "at-cn"))})
	if got := h.EgressSummary()["catalog_state"]; got != "disabled" {
		t.Fatalf("未开回退应 disabled，got %v", got)
	}
	g, _ := NewFallbackGraph([]FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, nil)
	h.SetFallback(enabledPolicy(), g)
	if got := h.EgressSummary()["catalog_state"]; got != "missing" {
		t.Fatalf("从未拉表应 missing，got %v", got)
	}
	h.realmCat.cur.Store(newRealmCatalogForTest("test", now, 1, map[string][]string{auth.RealmCN: {"glm-5.2"}}))
	if got := h.EgressSummary()["catalog_state"]; got != "ok" {
		t.Fatalf("新鲜目录应 ok，got %v", got)
	}
	h.realmCat.cur.Store(newRealmCatalogForTest("test", now.Add(-2*time.Hour), 1, map[string][]string{auth.RealmCN: {"glm-5.2"}}))
	if got := h.EgressSummary()["catalog_state"]; got != "stale" {
		t.Fatalf("过期目录应 stale，got %v", got)
	}
	// 摘要是纯展示数据，必须可 JSON 序列化（overview 直接塞进 map）。
	if _, err := json.Marshal(h.EgressSummary()); err != nil {
		t.Fatalf("摘要应可序列化：%v", err)
	}
}
