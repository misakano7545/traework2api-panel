package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"traework2api/internal/upstream"
)

func newTestCircuit(now *time.Time) *PoolCircuitBreaker {
	cfg := DefaultCircuitConfig()
	cfg.Now = func() time.Time { return *now }
	return NewPoolCircuitBreaker(&cfg)
}

func TestCircuitThresholdAndOpen(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	b := newTestCircuit(&now)
	if b == nil {
		t.Fatal("breaker nil")
	}
	// 3 个不同账号：仍未触发（阈值 4；单请求 MaxRotate=3 不会误触）
	for _, uid := range []string{"a", "b", "c"} {
		b.Record4011("m1", uid)
	}
	if d := b.Begin("m1"); !d.Allow || d.Probe {
		t.Fatalf("3 accounts should stay closed, got %+v", d)
	}
	// 同 uid 重复不增加 distinct
	b.Record4011("m1", "a")
	if d := b.Begin("m1"); !d.Allow {
		t.Fatalf("dup uid should not trip, got %+v", d)
	}
	// 第 4 个不同账号 → OPEN
	b.Record4011("m1", "d")
	d := b.Begin("m1")
	if d.Allow {
		t.Fatalf("4 distinct accounts should open, got %+v", d)
	}
	if d.RetryAfter <= 0 || d.RetryAfter > 60 {
		t.Fatalf("RetryAfter out of range: %d", d.RetryAfter)
	}
	// 其他模型分桶独立
	if d := b.Begin("m2"); !d.Allow {
		t.Fatalf("other model bucket should be independent, got %+v", d)
	}
}

func TestCircuitWindowExpires(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	b := newTestCircuit(&now)
	b.Record4011("m", "a")
	b.Record4011("m", "b")
	b.Record4011("m", "c")
	now = now.Add(61 * time.Second) // 3 条滑出 60s 窗
	b.Record4011("m", "d")
	if d := b.Begin("m"); !d.Allow {
		t.Fatalf("expired window must not trip: %+v", d)
	}
}

func TestCircuitHalfOpenSingleFlightAndClose(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	b := newTestCircuit(&now)
	for _, uid := range []string{"a", "b", "c", "d"} {
		b.Record4011("m", uid)
	}
	if d := b.Begin("m"); d.Allow {
		t.Fatal("should be open")
	}
	now = now.Add(10*time.Minute + time.Second) // 第一档 10m 到期
	d1 := b.Begin("m")
	if !d1.Allow || !d1.Probe {
		t.Fatalf("expected probe, got %+v", d1)
	}
	// 单飞：并发第二个请求必须拒绝（Retry-After=15）
	d2 := b.Begin("m")
	if d2.Allow || d2.RetryAfter != 15 {
		t.Fatalf("concurrent half-open should be rejected with 15s, got %+v", d2)
	}
	// 探测成功 → CLOSED
	b.RecordSuccess("m")
	if d := b.Begin("m"); !d.Allow || d.Probe {
		t.Fatalf("after probe success should be closed, got %+v", d)
	}
	// CLOSED 下再收 4011 是一个新风暴、重新 10m 档
	for _, uid := range []string{"e", "f", "g", "h"} {
		b.Record4011("m", uid)
	}
	if d := b.Begin("m"); d.Allow {
		t.Fatal("new storm should open again")
	}
	now = now.Add(9 * time.Minute)
	if d := b.Begin("m"); d.Allow {
		t.Fatal("must stay open until 10m")
	}
	now = now.Add(2 * time.Minute)
	if d := b.Begin("m"); !d.Allow || !d.Probe {
		t.Fatalf("10m elapsed should probe, got %+v", d)
	}
}

func TestCircuitProbe4011EscalatesLadder(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	b := newTestCircuit(&now)
	for _, uid := range []string{"a", "b", "c", "d"} {
		b.Record4011("m", uid)
	}
	// 阶梯 10m → 20m → 40m → 60m（封顶）
	want := []time.Duration{20 * time.Minute, 40 * time.Minute, 60 * time.Minute, 60 * time.Minute}
	elapsed := 10 * time.Minute
	for i, w := range want {
		now = now.Add(elapsed + time.Second)
		d := b.Begin("m")
		if !d.Allow || !d.Probe {
			t.Fatalf("step %d: expected probe, got %+v", i, d)
		}
		b.Record4011("m", "probe-uid") // 探测再撞 4011 → 升档
		now = now.Add(w - time.Second)
		if d := b.Begin("m"); d.Allow {
			t.Fatalf("step %d: must stay open before %v", i, w)
		}
		elapsed = 0
	}
	// 封顶后再失败仍 60m
	now = now.Add(time.Second)
	if d := b.Begin("m"); !d.Allow || !d.Probe {
		t.Fatalf("capped ladder should probe, got %+v", d)
	}
	b.Record4011("m", "probe-uid")
	now = now.Add(59 * time.Minute)
	if d := b.Begin("m"); d.Allow {
		t.Fatal("capped 60m must hold")
	}
	now = now.Add(2 * time.Minute)
	if d := b.Begin("m"); !d.Allow || !d.Probe {
		t.Fatalf("after 60m should probe, got %+v", d)
	}
}

func TestCircuitProbeInconclusiveReleasesSlot(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	b := newTestCircuit(&now)
	for _, uid := range []string{"a", "b", "c", "d"} {
		b.Record4011("m", uid)
	}
	now = now.Add(10*time.Minute + time.Second)
	if d := b.Begin("m"); !d.Probe {
		t.Fatal("expected probe")
	}
	// 探测因非 4011 本地失败结束：保持 HALF_OPEN、不升档、释放单飞位
	b.ReleaseProbe("m")
	d := b.Begin("m")
	if !d.Allow || !d.Probe {
		t.Fatalf("slot should be released for next real request, got %+v", d)
	}
	// 下一个请求探测成功 → CLOSED
	b.RecordSuccess("m")
	if d := b.Begin("m"); !d.Allow || d.Probe {
		t.Fatalf("should be closed, got %+v", d)
	}
}

func TestCircuitNilSafe(t *testing.T) {
	var b *PoolCircuitBreaker
	if d := b.Begin("m"); !d.Allow {
		t.Fatal("nil breaker must allow")
	}
	b.Record4011("m", "a")
	b.RecordSuccess("m")
	b.ReleaseProbe("m")
}

func TestCircuitErrIs4011(t *testing.T) {
	if circuitErrIs4011(nil) {
		t.Fatal("nil err")
	}
	if !circuitErrIs4011(errors.New(`{"code":4011,"message":"x"}`)) {
		t.Fatal("body 4011 not detected")
	}
	if circuitErrIs4011(errors.New(`{"code":429}`)) {
		t.Fatal("429 should not match")
	}
	if !circuitErrIs4011(&upstream.SOLOStreamError{Code: 4011, Msg: "rate limit"}) {
		t.Fatal("SSE 4011 rate limit should match")
	}
	if circuitErrIs4011(&upstream.SOLOStreamError{Code: 4011, Msg: "access_rejected [U002]"}) {
		t.Fatal("U002 准入拒绝不应计入池级 4011 熔断")
	}
	if circuitErrIs4011(&upstream.Error{Kind: upstream.ErrNone, Status: http.StatusForbidden,
		Msg: `{"code":4011,"message":"access_rejected [U002]"}`}) {
		t.Fatal("HTTP U002 准入拒绝不应计入池级 4011 熔断")
	}
}

func TestWriteCircuitOpen503(t *testing.T) {
	h := &Handler{}
	w := httptest.NewRecorder()
	h.writeCircuitOpen(w, CircuitDecision{RetryAfter: 15, State: "half_open"}, "m1")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d", w.Code)
	}
	if w.Header().Get("Retry-After") != "15" {
		t.Fatalf("Retry-After=%q", w.Header().Get("Retry-After"))
	}
	if !strings.Contains(w.Body.String(), "pool_circuit_open") {
		t.Fatalf("body=%s", w.Body.String())
	}
}
