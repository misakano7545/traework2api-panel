package server

import (
	"testing"
	"time"
)

// M2：入口路由按 (Transport, Model) 双桶决策——T1 OPEN 时内部改走 T2，
// 只有 T1、T2 同时不可用才 503。
func TestCircuitRouteDualBucket(t *testing.T) {
	now := time.Unix(1797900000, 0)
	b := newTestCircuit(&now)

	// T1 CLOSED：默认走 T1，不占探测位。
	if d := b.Route("m", true, true); !d.Allow || d.Transport != TransportT1 || d.Probe {
		t.Fatalf("closed route = %+v", d)
	}

	// T1 群体 4011（4 个不同账号）→ OPEN，但 T2 可用 → 改走 T2，不对外 503。
	for _, uid := range []string{"a", "b", "c", "d"} {
		b.Record4011T(TransportT1, "m", uid)
	}
	if d := b.Route("m", true, true); !d.Allow || d.Transport != TransportT2 || d.Probe {
		t.Fatalf("T1 open + t2Capable route = %+v", d)
	}

	// 模型不可走 T2（白名单外 / 含图）：只能拒。
	if d := b.Route("m", false, true); d.Allow {
		t.Fatalf("T1 open + !t2Capable 应拒绝: %+v", d)
	}

	// T2 也 OPEN → 双 OPEN 才拒。
	for _, uid := range []string{"a", "b", "c", "d"} {
		b.Record4011T(TransportT2, "m", uid)
	}
	d := b.Route("m", true, true)
	if d.Allow || d.State == "" || d.RetryAfter <= 0 {
		t.Fatalf("双 OPEN 应拒绝并带 Retry-After: %+v", d)
	}
}

// T2 的 4011 风暴不得污染 T1 桶（隔离冷却的传输维度）。
func TestCircuitBucketsIsolatedByTransport(t *testing.T) {
	now := time.Unix(1797900000, 0)
	b := newTestCircuit(&now)
	for _, uid := range []string{"a", "b", "c", "d"} {
		b.Record4011T(TransportT2, "m", uid)
	}
	if d := b.Route("m", false, true); !d.Allow || d.Transport != TransportT1 || d.Probe {
		t.Fatalf("T2 open 不应影响 T1: %+v", d)
	}
	// 另一个模型也不受影响。
	if d := b.Route("other", false, true); !d.Allow || d.Transport != TransportT1 {
		t.Fatalf("不同模型应共享 CLOSED: %+v", d)
	}
}

// 到期被动单飞：首个合格请求成为 T1 探针；探测在途时其余请求直接吃 T2；
// 超长请求（canProbe=false）不占探针位，T1 保持 OPEN。
func TestCircuitHalfOpenProbe(t *testing.T) {
	now := time.Unix(1797900000, 0)
	b := newTestCircuit(&now)
	for _, uid := range []string{"a", "b", "c", "d"} {
		b.Record4011T(TransportT1, "m", uid)
	}
	// 第一档 10m 到期 + 超长请求（canProbe=false）→ 走 T2，且不占探针位。
	now = now.Add(11 * time.Minute)
	if d := b.Route("m", true, false); !d.Allow || d.Transport != TransportT2 || d.Probe {
		t.Fatalf("超长请求不应当探针: %+v", d)
	}
	// 合格请求成为探针。
	d := b.Route("m", true, true)
	if !d.Allow || d.Transport != TransportT1 || !d.Probe {
		t.Fatalf("到期后首个合格请求应为 T1 探针: %+v", d)
	}
	// 探测在途：其余请求不能并发探 T1，直接走 T2。
	if d2 := b.Route("m", true, true); !d2.Allow || d2.Transport != TransportT2 {
		t.Fatalf("探测在途应改走 T2: %+v", d2)
	}
	// 探针成功 → T1 CLOSED，路由回到 T1。
	b.RecordSuccessT(TransportT1, "m")
	if d3 := b.Route("m", true, true); !d3.Allow || d3.Transport != TransportT1 || d3.Probe {
		t.Fatalf("探针成功后应回 T1: %+v", d3)
	}
}

// 探针首包超时 → FailProbeT 升档重开（下一档 20m），期间请求走 T2 不报错。
func TestCircuitProbeFailureEscalates(t *testing.T) {
	now := time.Unix(1797900000, 0)
	b := newTestCircuit(&now)
	for _, uid := range []string{"a", "b", "c", "d"} {
		b.Record4011T(TransportT1, "m", uid)
	}
	now = now.Add(11 * time.Minute)
	if d := b.Route("m", true, true); !d.Probe {
		t.Fatalf("want probe, got %+v", d)
	}
	b.FailProbeT(TransportT1, "m")
	// 升档后仍在 OPEN：请求继续走 T2。
	if d := b.Route("m", true, true); !d.Allow || d.Transport != TransportT2 || d.Probe {
		t.Fatalf("升档后应走 T2: %+v", d)
	}
	// 10m 后仍是 OPEN（档位已是 20m），不立刻再探。
	now = now.Add(11 * time.Minute)
	if d := b.Route("m", true, true); !d.Allow || d.Transport != TransportT2 {
		t.Fatalf("第二档未到期不应探测: %+v", d)
	}
	now = now.Add(10 * time.Minute)
	if d := b.Route("m", true, true); !d.Probe || d.Transport != TransportT1 {
		t.Fatalf("第二档到期应再探: %+v", d)
	}
}

// t2Capable=false 且 canProbe=false（热关 T2 / 白名单外 / 含图）时，到期仍必须放行
// T1 探针——否则这些请求永远拿不到恢复机会，等同永久 503 活锁（复审 P1 回归）。
func TestCircuitNoT2StillProbesT1(t *testing.T) {
	now := time.Unix(1797900000, 0)
	b := newTestCircuit(&now)
	for _, uid := range []string{"a", "b", "c", "d"} {
		b.Record4011T(TransportT1, "m", uid)
	}
	now = now.Add(11 * time.Minute)
	d := b.Route("m", false, false)
	if !d.Allow || d.Transport != TransportT1 || !d.Probe {
		t.Fatalf("无 T2 兜底时到期应放行 T1 探针: %+v", d)
	}
	// 无在途探针时 FailProbeT/RecordSuccessT 是 no-op（不得凭空升档/关桶）。
	b.ReleaseProbeT(TransportT1, "m")
	b.FailProbeT(TransportT1, "m")
	b.Record4011T(TransportT1, "m", "late")
	b.RecordSuccessT(TransportT1, "m")
	if d2 := b.Route("m", false, false); !d2.Allow || !d2.Probe || d2.Transport != TransportT1 {
		t.Fatalf("释放后仍应可再探，且不应被迟到的 FailProbeT/Record4011T/RecordSuccessT 打断: %+v", d2)
	}
	// 探针成功 → CLOSED。
	b.RecordSuccessT(TransportT1, "m")
	if d3 := b.Route("m", false, false); !d3.Allow || d3.Transport != TransportT1 || d3.Probe {
		t.Fatalf("探针成功后应 CLOSED: %+v", d3)
	}
}

// T2 自身 OPEN 到期：T1 仍 OPEN 时，T2 应放行自己的单飞探针（Transport=T2, Probe=true），
// 并发请求被分流拒绝；T2 探测成功 → 只关 T2 桶。
func TestCircuitT2HalfOpenProbe(t *testing.T) {
	now := time.Unix(1797900000, 0)
	b := newTestCircuit(&now)
	// 先让 T2 OPEN（t0+10m 到期），5 分钟后再让 T1 OPEN（t0+15m 到期）：
	// 到 t0+11m 时 T2 已到期、T1 仍未到期 → 应放行 T2 自己的单飞探针。
	for _, uid := range []string{"a", "b", "c", "d"} {
		b.Record4011T(TransportT2, "m", uid)
	}
	now = now.Add(5 * time.Minute)
	for _, uid := range []string{"a", "b", "c", "d"} {
		b.Record4011T(TransportT1, "m", uid)
	}
	now = now.Add(6 * time.Minute)
	d := b.Route("m", true, true)
	if !d.Allow || d.Transport != TransportT2 || !d.Probe {
		t.Fatalf("T1 未到期、T2 到期应放行 T2 单飞探针: %+v", d)
	}
	// T2 探测在途：再来请求应被拒（T1 OPEN 未到期、T2 单飞已占）。
	if d2 := b.Route("m", true, true); d2.Allow {
		t.Fatalf("T2 探测在途应拒绝并发: %+v", d2)
	}
	b.RecordSuccessT(TransportT2, "m")
	if d3 := b.Route("m", true, true); !d3.Allow || d3.Transport != TransportT2 || d3.Probe {
		t.Fatalf("T2 恢复后应继续走 T2: %+v", d3)
	}
}

// Usable 只认 CLOSED；nil 接收器安全回落到「可用」（未启用熔断 = 不干预）。
func TestCircuitUsable(t *testing.T) {
	var nilB *PoolCircuitBreaker
	if !nilB.Usable(TransportT1, "m") {
		t.Fatalf("nil 熔断器应视为可用")
	}
	now := time.Unix(1797900000, 0)
	b := newTestCircuit(&now)
	if !b.Usable(TransportT1, "m") {
		t.Fatalf("CLOSED 应可用")
	}
	for _, uid := range []string{"a", "b", "c", "d"} {
		b.Record4011T(TransportT1, "m", uid)
	}
	if b.Usable(TransportT1, "m") {
		t.Fatalf("OPEN 不可直接派发")
	}
	if !b.Usable(TransportT2, "m") {
		t.Fatalf("T2 桶不受 T1 影响")
	}
	now = now.Add(11 * time.Minute)
	b.Route("m", false, false) // 进入 HALF_OPEN（占探针位）
	if b.Usable(TransportT1, "m") {
		t.Fatalf("HALF_OPEN 不可直接派发（要走 Route 拿探针位）")
	}
}
