package server

import (
	"encoding/base64"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"net/http/httptest"

	"traework2api/internal/upstream"
)

// m4T1SSE 是 T1（SOLO）协议应答，必须带 event:done，否则触发 ContinueReader 断流续写（重复请求）。
const m4T1SSE = "event:metadata\ndata:{\"model\":\"\",\"session_id\":\"s1\"}\n\n" +
	"event:output\ndata:{\"response\":\"你好\"}\n\n" +
	"event:token_usage\ndata:{\"prompt_tokens\":5,\"completion_tokens\":2,\"total_tokens\":7}\n\n" +
	"event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"

// M4：transport_priority 缺省 t2_first；t1_only 硬禁 T2；t2_only 只走 T2。
func TestM4EffectiveTransportPriority(t *testing.T) {
	cases := []struct {
		in       string
		legacyOn bool
		want     string
	}{
		{"", true, TransportPriorityT1First}, // 未配置 + M2 旧字段开 → 旧行为
		{"", false, TransportPriorityT1Only}, // 未配置 + 旧字段关 → 只 T1
		{"t2_first", false, TransportPriorityT2First},
		{"T2_FIRST", false, TransportPriorityT2First},
		{"t1_first", true, TransportPriorityT1First},
		{"t2_only", false, TransportPriorityT2Only},
		{"bogus", true, TransportPriorityT1First}, // 非法值 → 回落旧字段推导
	}
	for _, c := range cases {
		if got := effectiveTransportPriority(c.in, c.legacyOn); got != c.want {
			t.Errorf("effectiveTransportPriority(%q,%v)=%q want %q", c.in, c.legacyOn, got, c.want)
		}
	}
}

// M4：t2_models 白名单（支持 *）+ t2_exclude_models 最高优先 + 含图硬禁。
func TestM4T2AllowedFor(t *testing.T) {
	if !t2AllowedFor("glm-5.2", false, []string{"*"}, nil) {
		t.Error("通配 * 应允许任意模型")
	}
	if !t2AllowedFor("glm-5.2", false, []string{"GLM-5.2"}, nil) {
		t.Error("名单大小写不敏感")
	}
	if t2AllowedFor("glm-5.2", true, []string{"*"}, nil) {
		t.Error("含图必须硬禁 T2")
	}
	if t2AllowedFor("glm-5.2", false, []string{"*"}, []string{"glm-5.2"}) {
		t.Error("黑名单必须高于通配")
	}
	if t2AllowedFor("kimi-k2.6", false, []string{"glm-5.2"}, nil) {
		t.Error("名单外模型不应允许")
	}
	// 复审 P0：cn:/intl: 前缀不得绕过黑名单。
	if t2AllowedFor("cn:claude-3.7-sonnet", false, []string{"*"}, []string{"claude-3.7-sonnet"}) {
		t.Error("cn: 前缀绕过了黑名单")
	}
	if t2AllowedFor("intl:CLAUDE-3.7-SONNET", false, []string{"*"}, []string{"claude-3.7-sonnet"}) {
		t.Error("intl: 前缀+大小写绕过了黑名单")
	}
}

// M4：RoutePriority 对称双桶——t2_first 时 T2 OPEN → 直接走 T1；双 OPEN 才拒。
func TestM4RoutePrioritySymmetric(t *testing.T) {
	now := time.Unix(1797900000, 0)
	b := newTestCircuit(&now)

	// T2 CLOSED：t2_first 走 T2。
	if d := b.RoutePriority(TransportPriorityT2First, "m", true, true); !d.Allow || d.Transport != TransportT2 {
		t.Fatalf("t2_first closed = %+v", d)
	}
	// T1 CLOSED 与 T2 OPEN：t2_first 应直接走 T1。
	for _, uid := range []string{"a", "b", "c", "d"} {
		b.Record4011T(TransportT2, "m", uid)
	}
	if d := b.RoutePriority(TransportPriorityT2First, "m", true, true); !d.Allow || d.Transport != TransportT1 {
		t.Fatalf("T2 OPEN 应回落 T1: %+v", d)
	}
	// 双 OPEN：拒绝。
	for _, uid := range []string{"a", "b", "c", "d"} {
		b.Record4011T(TransportT1, "m", uid)
	}
	if d := b.RoutePriority(TransportPriorityT2First, "m", true, true); d.Allow {
		t.Fatalf("双 OPEN 必须拒绝: %+v", d)
	}
	// t1_only：T1 CLOSED 时也只 T1；t2Capable=false 时仍走 T1。
	b2 := newTestCircuit(&now)
	if d := b2.RoutePriority(TransportPriorityT1Only, "m", true, true); !d.Allow || d.Transport != TransportT1 {
		t.Fatalf("t1_only = %+v", d)
	}
	if d := b2.RoutePriority(TransportPriorityT2First, "m", false, true); !d.Allow || d.Transport != TransportT1 {
		t.Fatalf("t2Capable=false 应 T1: %+v", d)
	}
}

// M4：t2_first 端到端——默认请求直接走 T2，T1 零调用。
func TestM4T2FirstRoutesToT2(t *testing.T) {
	now := time.Unix(1797900000, 0)
	h, n1, n2 := t2TestHandler(t, &now,
		func() t2Reply { return t2Reply{status: 200, body: m4T1SSE, stream: true} },
		func() t2Reply { return t2Reply{status: 200, body: t2TestSSE, stream: true} },
		func(c *Config) {
			c.TransportPriority = TransportPriorityT2First
			c.T2Models = []string{"*"}
		})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, t2ChatRequest(t2ChatBody("")))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "你好") {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if a, b := atomic.LoadInt32(n1), atomic.LoadInt32(n2); a != 0 || b != 1 {
		t.Fatalf("t2_first 应只打 T2：t1=%d t2=%d", a, b)
	}
}

// M4：t2_first 下 T2 首包前 4011 → 同号换盐重试一次 T2，仍 4011 再切 T1 兜底。
func TestM4T2FailoverToT1SameRequest(t *testing.T) {
	now := time.Unix(1797900000, 0)
	h, n1, n2 := t2TestHandler(t, &now,
		func() t2Reply { return t2Reply{status: 200, body: m4T1SSE, stream: true} },
		func() t2Reply { return t2Reply{status: 200, body: t1RateSSE, stream: true} },
		func(c *Config) {
			c.TransportPriority = TransportPriorityT2First
			c.T2Models = []string{"*"}
		})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, t2ChatRequest(t2ChatBody("")))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "你好") {
		t.Fatalf("应由 T1 兜底: code=%d body=%s", rec.Code, rec.Body.String())
	}
	// T2 撞两次 4011（首试 + 同号换盐重试一次，trae2api-hub #41/#42），再切 T1。
	if a, b := atomic.LoadInt32(n1), atomic.LoadInt32(n2); a != 1 || b != 2 {
		t.Fatalf("calls t1=%d t2=%d want 1/2", a, b)
	}
}

// M4：t2_exclude_models 最高优先——即使 t2_models=* 也不得走 T2。
func TestM4ExcludeModelGoesT1(t *testing.T) {
	now := time.Unix(1797900000, 0)
	h, n1, n2 := t2TestHandler(t, &now,
		func() t2Reply { return t2Reply{status: 200, body: m4T1SSE, stream: true} },
		func() t2Reply { return t2Reply{status: 200, body: t2TestSSE, stream: true} },
		func(c *Config) {
			c.TransportPriority = TransportPriorityT2First
			c.T2Models = []string{"*"}
			c.T2ExcludeModels = []string{"glm-5.2"}
		})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, t2ChatRequest(t2ChatBody("")))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if a, b := atomic.LoadInt32(n1), atomic.LoadInt32(n2); a != 1 || b != 0 {
		t.Fatalf("黑名单模型不应走 T2：t1=%d t2=%d", a, b)
	}
}

// M4：含图请求（自图片上传链路接入后）在 t2_first 下走 T2，不再被强制 T1。
func TestM4ImagesGoT2WithUpload(t *testing.T) {
	now := time.Unix(1797900000, 0)
	h, n1, n2 := t2TestHandler(t, &now,
		func() t2Reply { return t2Reply{status: 200, body: m4T1SSE, stream: true} },
		func() t2Reply { return t2Reply{status: 200, body: t2TestSSE, stream: true} },
		func(c *Config) {
			c.TransportPriority = TransportPriorityT2First
			c.T2Models = []string{"*"}
		})
	imgB64 := base64.StdEncoding.EncodeToString([]byte("fakepng"))
	body := `{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"看图"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + imgB64 + `"}}]}]}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, t2ChatRequest(body))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if a, b := atomic.LoadInt32(n1), atomic.LoadInt32(n2); a != 0 || b != 1 {
		t.Fatalf("含图应走 T2：t1=%d t2=%d", a, b)
	}
}

// M4：ConvSaltStore——Get 稳定、Rotate CAS 语义、换盐后 conversation_id 变化。
func TestM4ConvSaltStoreRotate(t *testing.T) {
	s := upstream.NewConvSaltStore()
	salt1, ep1 := s.Get("u1", "sess")
	if salt1 == "" || ep1 != 0 {
		t.Fatalf("initial = %q,%d", salt1, ep1)
	}
	salt2, ep2 := s.Get("u1", "sess")
	if salt1 != salt2 || ep1 != ep2 {
		t.Fatal("Get 应稳定")
	}
	ns, nep, ok := s.Rotate("u1", "sess", ep1)
	if !ok || nep != ep1+1 || ns == salt1 {
		t.Fatalf("rotate = %q,%d,%v", ns, nep, ok)
	}
	// 旧 epoch 再轮换应失败（CAS）。
	if _, _, ok2 := s.Rotate("u1", "sess", ep1); ok2 {
		t.Fatal("过期 epoch 的 CAS 轮换不应成功")
	}
	// 不同账号/不同会话键必须隔离。
	if v, _ := s.Get("u2", "sess"); v == ns {
		t.Fatal("不同账号不应共享盐")
	}
}

// M4：设备头归一化——15 位纯数字 device、64 hex machine，且确定性。
func TestM4NormalizeDeviceHeaders(t *testing.T) {
	if got := upstream.NormalizeDeviceID("123456789012345"); got != "123456789012345" {
		t.Fatalf("合法 15 位应原样：%q", got)
	}
	a := upstream.NormalizeDeviceID("raw-dev-16chars")
	b := upstream.NormalizeDeviceID("raw-dev-16chars")
	if a != b || len(a) != 15 || a[0] == '0' {
		t.Fatalf("归一化 device=%q len=%d", a, len(a))
	}
	for _, ch := range a {
		if ch < '0' || ch > '9' {
			t.Fatalf("device 应全数字：%q", a)
		}
	}
	if got := upstream.NormalizeMachineID(strings.Repeat("a", 64)); got != strings.Repeat("a", 64) {
		t.Fatalf("合法 64 hex 应原样：%q", got)
	}
	m := upstream.NormalizeMachineID("machine-raw")
	if len(m) != 64 {
		t.Fatalf("machine 应 64 hex：%q len=%d", m, len(m))
	}
	for _, ch := range m {
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			t.Fatalf("machine 应小写 hex：%q", m)
		}
	}
}
