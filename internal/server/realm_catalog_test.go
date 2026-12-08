package server

// realm_catalog_test.go 目录证据（方案 E 第 1 层）的判据固化：
//
//   - 快照只读、版本单调、抓取时间可过期；
//   - 查模型大小写不敏感（与 mapModel 的 EqualFold 口径一致），命中返回规范拼写；
//   - fetchDynamicModels 成功时冻结快照；失败不产生新版本（旧快照过期后自然失效）。

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/upstream"
)

func TestRealmCatalogLookups(t *testing.T) {
	now := time.Now()
	c := newRealmCatalogForTest("test", now, 7, map[string][]string{
		auth.RealmCN:   {"glm-5.2", "DeepSeek-V4-Flash"},
		auth.RealmIntl: {"GPT-5.2"},
	})

	if got, ok := c.Canonical(auth.RealmCN, "GLM-5.2"); !ok || got != "glm-5.2" {
		t.Fatalf("大小写不敏感命中失败：got=%q ok=%v", got, ok)
	}
	if got, ok := c.Canonical(auth.RealmIntl, "gpt-5.2"); !ok || got != "GPT-5.2" {
		t.Fatalf("国际版规范拼写应取自目录：got=%q ok=%v", got, ok)
	}
	// 跨区不能串：同名模型必须有目标地区的目录证明。
	if c.Has(auth.RealmIntl, "glm-5.2") {
		t.Fatal("国内模型不应被国际目录证明")
	}
	if c.Has(auth.RealmCN, "gpt-5.2") {
		t.Fatal("国际模型不应被国内目录证明")
	}
	if c.Has("unknown", "glm-5.2") {
		t.Fatal("不存在的地区不应命中")
	}

	var nilCat *RealmCatalog
	if nilCat.Has(auth.RealmCN, "glm-5.2") {
		t.Fatal("nil 快照不得命中")
	}
	if nilCat.Source() != "" || nilCat.Version() != 0 || !nilCat.FetchedAt().IsZero() {
		t.Fatal("nil 快照的元信息应为零值")
	}
}

func TestRealmCatalogExpiry(t *testing.T) {
	now := time.Now()
	fresh := newRealmCatalogForTest("test", now.Add(-30*time.Minute), 1, map[string][]string{auth.RealmCN: {"m"}})
	if fresh.Expired(now, time.Hour) {
		t.Fatal("30 分钟前的快照在 1h TTL 内不应过期")
	}
	if !fresh.Expired(now, 10*time.Minute) {
		t.Fatal("30 分钟前的快照在 10m TTL 下应过期")
	}
	// ttl<=0 用缺省 1h。
	old := newRealmCatalogForTest("test", now.Add(-2*time.Hour), 2, map[string][]string{auth.RealmCN: {"m"}})
	if !old.Expired(now, 0) {
		t.Fatal("2 小时前的快照在缺省 TTL 下应过期")
	}
	// 从未成功拉过表（零值时间）不能当证据。
	never := newRealmCatalogForTest("test", time.Time{}, 3, map[string][]string{auth.RealmCN: {"m"}})
	if !never.Expired(now, time.Hour) {
		t.Fatal("零值抓取时间必须判过期（无证据不回退）")
	}
	if !(*RealmCatalog)(nil).Expired(now, time.Hour) {
		t.Fatal("nil 快照必须判过期")
	}
}

// TestFetchDynamicModelsInstallsCatalog 拉表成功 → 冻结快照；再拉一次版本 +1。
func TestFetchDynamicModelsInstallsCatalog(t *testing.T) {
	resetModelCache(t)

	p := testPoolWith(
		&auth.Auth{UID: "c1-cn", AccessToken: "at-cn", ExpiresAt: 9999999999},
		&auth.Auth{UID: "i1-intl", AccessToken: "at-intl", ExpiresAt: 9999999999, Domain: "www.trae.ai"},
	)
	up := sameModelUpstream(t)
	h := NewHandler(Config{Pool: p, Upstream: up})

	h.fetchDynamicModels()
	cat := h.realmCatalogSnapshot()
	if cat == nil {
		t.Fatal("拉表成功却没有冻结目录快照")
	}
	if cat.Source() != upstream.EpModels {
		t.Fatalf("快照来源=%q want %q", cat.Source(), upstream.EpModels)
	}
	if cat.Version() != 1 {
		t.Fatalf("首个快照版本=%d want 1", cat.Version())
	}
	if cat.FetchedAt().IsZero() {
		t.Fatal("快照抓取时间不得为零值")
	}
	if !cat.Has(auth.RealmCN, "shared-model") || !cat.Has(auth.RealmIntl, "shared-model") {
		t.Fatalf("两个地区都应有目录证据：realms=%v", cat.Realms())
	}

	// 清缓存后重新拉一次：新快照版本必须比旧的大（请求侧据此固定版本对账）。
	resetModelCache(t)
	h.fetchDynamicModels()
	if v := h.realmCatalogSnapshot().Version(); v != 2 {
		t.Fatalf("第二次快照版本=%d want 2", v)
	}
}

// TestFetchDynamicModelsFailureKeepsOldCatalog：拉表全失败时不覆盖已有证据。
// 旧证据会按 TTL 自然过期，而不是被一次失败永久毁掉。
func TestFetchDynamicModelsFailureKeepsOldCatalog(t *testing.T) {
	resetModelCache(t)

	p := testPoolWith(&auth.Auth{UID: "c1-cn", AccessToken: "at-cn", ExpiresAt: 9999999999})
	failUp := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 500,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"code":500}`)),
			}, nil
		})},
		AgentHost: "https://fake.example", UgHost: "https://fake.example",
		OAuthHost: "https://fake.example", ClientID: upstream.ClientID,
	}
	h := NewHandler(Config{Pool: p, Upstream: failUp})

	// 先装一份「上一轮」的证据（模拟历史成功）。
	cat := newRealmCatalogForTest("test", time.Now(), 9, map[string][]string{auth.RealmCN: {"glm-5.2"}})
	h.realmCat.cur.Store(cat)

	if got := h.fetchDynamicModels(); got != nil {
		t.Fatalf("全失败不应返回模型，got=%d", len(got))
	}
	if h.realmCatalogSnapshot() != cat {
		t.Fatal("拉表失败不得覆盖已有目录快照")
	}
}
