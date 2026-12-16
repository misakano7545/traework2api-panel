package server

// realm_fallback_wire_test.go 出口回退的端到端口径（真 Handler + 假上游 + 真池）：
//
//   - 本区没有可用号 → 按图换区，目标地区的号真被用到；
//   - 无目录证据 / 目录过期 → 不换区（503），一个上游请求都不发；
//   - 前缀 / Header / query 显式指定出口 → 永不回退；
//   - 双向环只走一圈（visited 每请求独立）；
//   - 换区报文从**原始请求**重建：intl 槽位/模型名不能带着 cn 的痕迹；
//   - 已经下发过数据帧（客户端看到半截回答）→ 禁止换区；
//   - 参数类 4xx → 禁止换区；
//   - 空图 / 关闭 = 完全旧行为。

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
	"traework2api/internal/upstream"
)

type wireCall struct {
	auth string
	body []byte
}

// recordingUpstream 记录每次对话调用的 Authorization 与请求体；非对话端点回空模型表。
func recordingUpstream(t *testing.T, fn func(call int, c wireCall) (status int, body string, isStream bool)) (*upstream.Client, *[]wireCall) {
	t.Helper()
	calls := &[]wireCall{}
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != upstream.EpChat {
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"user_info":{"config_info_list":[]}}`)),
				}, nil
			}
			raw, _ := io.ReadAll(r.Body)
			c := wireCall{auth: r.Header.Get("Authorization"), body: decryptWireBody(r, raw)}
			*calls = append(*calls, c)
			status, body, isStream := fn(len(*calls), c)
			ct := "application/json"
			if isStream {
				ct = "text/event-stream"
			}
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": []string{ct}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})},
		AgentHost: "https://fake.example",
		UgHost:    "https://fake.example",
		OAuthHost: "https://fake.example",
		ClientID:  upstream.ClientID,
	}
	return up, calls
}

func cnAuth(uid, at string) *auth.Auth {
	return &auth.Auth{UID: uid, AccessToken: at, ExpiresAt: 9999999999}
}

func intlAuth(uid, at string) *auth.Auth {
	return &auth.Auth{UID: uid, AccessToken: at, ExpiresAt: 9999999999, Domain: "https://www.trae.ai"}
}

// setCatalogForTest 清掉动态模型缓存（避免上一用例的表影响 mapModel），再固定一版目录。
func setCatalogForTest(t *testing.T, h *Handler, age time.Duration, perRealm map[string][]string) {
	t.Helper()
	resetModelCache(t)
	h.realmCat.cur.Store(newRealmCatalogForTest("test", time.Now().Add(-age), 1, perRealm))
}

func enableFallback(t *testing.T, h *Handler, edges []FallbackEdge, mappings []FallbackMapping) {
	t.Helper()
	g, err := NewFallbackGraph(edges, mappings)
	if err != nil {
		t.Fatalf("NewFallbackGraph: %v", err)
	}
	h.SetFallback(FallbackPolicy{
		Enabled:     true,
		CatalogTTL:  time.Hour,
		MaxHops:     2,
		MaxSteps:    2,
		TotalBudget: time.Minute,
	}, g)
}

func postChat(t *testing.T, h *Handler, target, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", target, strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func chatBody(model string) string {
	return `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`
}

// 本区耗尽 → 换到有目录证据的目标区，并且真的用目标区的号。
func TestFallbackServesFromTargetRealm(t *testing.T) {
	up, calls := recordingUpstream(t, func(call int, c wireCall) (int, string, bool) {
		return 200, soloSSE, true
	})
	h := NewHandler(Config{Pool: testPoolWith(intlAuth("i1", "at-intl")), Upstream: up})
	setCatalogForTest(t, h, 0, map[string][]string{
		auth.RealmCN:   {"glm-5.2"},
		auth.RealmIntl: {"glm-5.2"},
	})
	enableFallback(t, h, []FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, nil)

	rec := postChat(t, h, "/v1/chat/completions", chatBody("glm-5.2"), nil)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if len(*calls) != 1 {
		t.Fatalf("上游调用 %d 次，期望 1", len(*calls))
	}
	if got := (*calls)[0].auth; got != "Cloud-IDE-JWT at-intl" {
		t.Fatalf("实际用的是 %q，期望国际号", got)
	}
}

// 目标目录没有这个模型 → 不换区，也不打上游。
func TestFallbackNoEvidenceSkips(t *testing.T) {
	up, calls := recordingUpstream(t, func(call int, c wireCall) (int, string, bool) {
		t.Errorf("无证据时不该发上游请求")
		return 200, soloSSE, true
	})
	h := NewHandler(Config{Pool: testPoolWith(intlAuth("i1", "at-intl")), Upstream: up})
	setCatalogForTest(t, h, 0, map[string][]string{
		auth.RealmCN:   {"glm-5.2"},
		auth.RealmIntl: {"qwen3.8-max"}, // 没有 glm-5.2
	})
	enableFallback(t, h, []FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, nil)

	rec := postChat(t, h, "/v1/chat/completions", chatBody("glm-5.2"), nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if len(*calls) != 0 {
		t.Fatalf("无证据仍打上游 %d 次", len(*calls))
	}
}

// 目录过期 → 旧快照不再当证据。
func TestFallbackExpiredCatalogSkips(t *testing.T) {
	up, calls := recordingUpstream(t, func(call int, c wireCall) (int, string, bool) {
		t.Errorf("目录过期时不该发上游请求")
		return 200, soloSSE, true
	})
	h := NewHandler(Config{Pool: testPoolWith(intlAuth("i1", "at-intl")), Upstream: up})
	setCatalogForTest(t, h, 2*time.Hour, map[string][]string{
		auth.RealmCN:   {"glm-5.2"},
		auth.RealmIntl: {"glm-5.2"},
	})
	enableFallback(t, h, []FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, nil)

	rec := postChat(t, h, "/v1/chat/completions", chatBody("glm-5.2"), nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if len(*calls) != 0 {
		t.Fatalf("目录过期仍打上游 %d 次", len(*calls))
	}
}

// 显式出口（前缀 / Header / query）永不回退：客户端已经指定了地区，就别偷偷换。
func TestFallbackExplicitExitNeverFallsBack(t *testing.T) {
	cases := []struct {
		name    string
		target  string
		body    string
		headers map[string]string
	}{
		{"prefix", "/v1/chat/completions", chatBody("cn:glm-5.2"), nil},
		{"header", "/v1/chat/completions", chatBody("glm-5.2"), map[string]string{"X-TW2A-Realm": "cn"}},
		{"query", "/v1/chat/completions?realm=cn", chatBody("glm-5.2"), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up, calls := recordingUpstream(t, func(call int, c wireCall) (int, string, bool) {
				t.Errorf("显式出口下不该发上游请求")
				return 200, soloSSE, true
			})
			h := NewHandler(Config{Pool: testPoolWith(intlAuth("i1", "at-intl")), Upstream: up})
			setCatalogForTest(t, h, 0, map[string][]string{
				auth.RealmCN:   {"glm-5.2"},
				auth.RealmIntl: {"glm-5.2"},
			})
			enableFallback(t, h, []FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, nil)
			rec := postChat(t, h, tc.target, tc.body, tc.headers)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
			}
			if len(*calls) != 0 {
				t.Fatalf("显式出口仍打上游 %d 次", len(*calls))
			}
		})
	}
}

// 双向环 cn↔intl：visited 每请求独立，走一圈就停，不会来回弹。
func TestFallbackBidirectionalCycleVisitsEachRealmOnce(t *testing.T) {
	up, calls := recordingUpstream(t, func(call int, c wireCall) (int, string, bool) {
		return 200, soloSSE, true
	})
	h := NewHandler(Config{Pool: testPoolWith(intlAuth("i1", "at-intl")), Upstream: up})
	setCatalogForTest(t, h, 0, map[string][]string{
		auth.RealmCN:   {"glm-5.2"},
		auth.RealmIntl: {"glm-5.2"},
	})
	enableFallback(t, h, []FallbackEdge{
		{From: auth.RealmCN, To: auth.RealmIntl},
		{From: auth.RealmIntl, To: auth.RealmCN},
	}, nil)

	rec := postChat(t, h, "/v1/chat/completions", chatBody("glm-5.2"), nil)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if len(*calls) != 1 {
		t.Fatalf("双向环应该只成功一次，实际上游调用 %d 次", len(*calls))
	}
}

// 换区必须从原始请求重建：cn 的 glm-5.2 映射到 intl 的 gpt-6-sol 时必须带槽位，
// 且报文体里不能残留 cn 的模型名。
func TestFallbackRebuildsBodyAndSlot(t *testing.T) {
	up, calls := recordingUpstream(t, func(call int, c wireCall) (int, string, bool) {
		return 200, soloSSE, true
	})
	h := NewHandler(Config{Pool: testPoolWith(intlAuth("i1", "at-intl")), Upstream: up})
	setCatalogForTest(t, h, 0, map[string][]string{
		auth.RealmCN:   {"glm-5.2"},
		auth.RealmIntl: {"gpt-6-sol"},
	})
	enableFallback(t, h,
		[]FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}},
		[]FallbackMapping{{FromRealm: auth.RealmCN, Model: "glm-5.2", ToRealm: auth.RealmIntl, ToModel: "gpt-6-sol"}},
	)

	rec := postChat(t, h, "/v1/chat/completions", chatBody("glm-5.2"), nil)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if len(*calls) != 1 {
		t.Fatalf("上游调用 %d 次，期望 1", len(*calls))
	}
	var out map[string]any
	if err := json.Unmarshal((*calls)[0].body, &out); err != nil {
		t.Fatalf("出站报文不是 JSON: %v (%s)", err, (*calls)[0].body)
	}
	if out["config_name"] != "custom_model_gpt-5" {
		t.Errorf("config_name=%v，期望槽位 custom_model_gpt-5", out["config_name"])
	}
	if out["model"] != "openai/gpt-5.6-sol" {
		t.Errorf("model=%v，期望 openai/gpt-5.6-sol", out["model"])
	}
	if strings.Contains(string((*calls)[0].body), "glm-5.2") {
		t.Errorf("换区报文残留原区模型名: %s", (*calls)[0].body)
	}
	// 粘性隔离键只用于本地选号/绑定，不能出现在上游 session_id 里：
	// 上游的会话归并/账单只认它自己见过的 id，分域标记（\x00exit:xxx）是本地概念。
	if sid, ok := out["session_id"].(string); ok && (strings.Contains(sid, "\x00") || strings.Contains(sid, "exit:")) {
		t.Errorf("回退报文把本地粘性分域键写进了上游 session_id: %q", sid)
	}
}

// 已下发数据帧（客户端看到半截回答）→ 就地收尾，禁止换区。
func TestFallbackNoCrossRealmAfterStreamFrames(t *testing.T) {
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
	setCatalogForTest(t, h, 0, map[string][]string{
		auth.RealmCN:   {"glm-5.2"},
		auth.RealmIntl: {"glm-5.2"},
	})
	enableFallback(t, h, []FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, nil)

	rec := postChat(t, h, "/v1/chat/completions",
		`{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	// 断流后的「同号续写」会再打一次上游——那不算换区。这里只认账号归属：
	// 一旦出现国际号，就说明已经下发过数据帧还跨区了。
	for _, c := range *calls {
		if c.auth != "Cloud-IDE-JWT at-cn" {
			t.Fatalf("已下发数据帧后仍换区：出现非 cn 调用 %q", c.auth)
		}
	}
	if !strings.Contains(rec.Body.String(), "半句话") {
		t.Errorf("客户端没收到已下发的数据帧: %s", rec.Body.String())
	}
}

// 参数类 4xx（ErrClient）→ 禁止换区：换区只会被同一份请求再拒一次。
func TestFallbackStopsOnParameterError(t *testing.T) {
	up, calls := recordingUpstream(t, func(call int, c wireCall) (int, string, bool) {
		if call == 1 {
			return 400, `{"code":4001,"message":"invalid parameter"}`, false
		}
		return 200, soloSSE, true
	})
	h := NewHandler(Config{
		Pool:     testPoolWith(cnAuth("c1", "at-cn"), intlAuth("i1", "at-intl")),
		Upstream: up,
	})
	setCatalogForTest(t, h, 0, map[string][]string{
		auth.RealmCN:   {"glm-5.2"},
		auth.RealmIntl: {"glm-5.2"},
	})
	enableFallback(t, h, []FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}, nil)

	rec := postChat(t, h, "/v1/chat/completions", chatBody("glm-5.2"), nil)
	if rec.Code != 400 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if len(*calls) != 1 {
		t.Fatalf("参数错后仍换区：上游调用 %d 次", len(*calls))
	}
}

// 空图 / 开关关闭 = 完全旧行为（单出口，本区没有号就 503，不碰另一个区）。
func TestFallbackEmptyGraphKeepsOldBehavior(t *testing.T) {
	cases := []struct {
		name   string
		policy FallbackPolicy
		edges  []FallbackEdge
	}{
		{"empty-graph", FallbackPolicy{Enabled: true, CatalogTTL: time.Hour}, nil},
		{"disabled", FallbackPolicy{Enabled: false, CatalogTTL: time.Hour},
			[]FallbackEdge{{From: auth.RealmCN, To: auth.RealmIntl}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up, calls := recordingUpstream(t, func(call int, c wireCall) (int, string, bool) {
				t.Errorf("关闭状态下不该打上游")
				return 200, soloSSE, true
			})
			h := NewHandler(Config{Pool: testPoolWith(intlAuth("i1", "at-intl")), Upstream: up})
			setCatalogForTest(t, h, 0, map[string][]string{
				auth.RealmCN:   {"glm-5.2"},
				auth.RealmIntl: {"glm-5.2"},
			})
			g, err := NewFallbackGraph(tc.edges, nil)
			if err != nil {
				t.Fatal(err)
			}
			h.SetFallback(tc.policy, g)

			rec := postChat(t, h, "/v1/chat/completions", chatBody("glm-5.2"), nil)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
			}
			if len(*calls) != 0 {
				t.Fatalf("关闭状态下仍打上游 %d 次", len(*calls))
			}
		})
	}
}

// 会话粘性隔离：同一会话先走 cn 成功后，再回退到 intl 时不能拿 cn 的绑定。
func TestFallbackSessionKeyIsolatedPerExit(t *testing.T) {
	if got := sessionKeyForExit("conv-1", auth.RealmIntl); got == "conv-1" {
		t.Fatalf("回退出口必须用分域键，got=%q", got)
	}
	if got, want := sessionKeyForExit("", auth.RealmIntl), ""; got != want {
		t.Fatalf("空键不变，got=%q", got)
	}
}

// 池只用于构造，避免 unused import（pool 在 testPoolWith 的返回类型里已用到，
// 这里显式引用一次让依赖关系可读）。
var _ = pool.ErrNoHealthy
