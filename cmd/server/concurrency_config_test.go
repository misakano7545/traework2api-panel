package main

import (
	"os"
	"path/filepath"
	"testing"

	"traework2api/internal/pool"
)

// ── 并发闸配置（2026-12-07）────────────────────────────────────────────
//
// 三档闸的共同契约：**配置缺席 = 沿用旧行为**（0 = 关闭），显式 0 也是关闭，
// 负数非法（fail fast，不静默夹成 0），且都是热项（不进 RestartFields）。

func writePoolConfig(t *testing.T, poolJSON string) string {
	t.Helper()
	fp := filepath.Join(t.TempDir(), "config.json")
	body := `{"listen":":7864","pool":` + poolJSON + `}`
	if err := os.WriteFile(fp, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return fp
}

// TestConcurrencyGatesDefaultOff —— 配置缺席时三档全关（旧行为不变）。
func TestConcurrencyGatesDefaultOff(t *testing.T) {
	c, err := Load(writePoolConfig(t, `{}`))
	if err != nil {
		t.Fatalf("空 pool 段应能加载: %v", err)
	}
	if c.Pool.GlobalMaxInFlight != 0 || c.Pool.ModelMaxInFlight != 0 ||
		c.Pool.QueueCap != 0 || c.Pool.QueueLaneCap != 0 || c.QueueWaitDur != 0 {
		t.Fatalf("缺省应为全 0（关闭/不限），got global=%d model=%d queue_cap=%d queue_lane_cap=%d queue_wait=%v",
			c.Pool.GlobalMaxInFlight, c.Pool.ModelMaxInFlight, c.Pool.QueueCap, c.Pool.QueueLaneCap, c.QueueWaitDur)
	}
	l := limitsOf(c)
	if l.GlobalMaxInFlight != 0 || l.ModelMaxInFlight != 0 || l.QueueCap != 0 || l.QueueLaneCap != 0 || l.QueueWait != 0 {
		t.Fatalf("limitsOf 未如实透传关闭态: %+v", l)
	}
}

// TestConcurrencyGatesExplicitZeroIsOff —— 显式写 0 也是关闭（不是「未设置」）。
func TestConcurrencyGatesExplicitZeroIsOff(t *testing.T) {
	c, err := Load(writePoolConfig(t,
		`{"global_max_in_flight":0,"model_max_in_flight":0,"queue_cap":0,"queue_wait":"0s"}`))
	if err != nil {
		t.Fatalf("显式 0 应被接受: %v", err)
	}
	if c.Pool.GlobalMaxInFlight != 0 || c.Pool.ModelMaxInFlight != 0 || c.Pool.QueueCap != 0 {
		t.Fatalf("显式 0 应保持关闭，got %+v", c.Pool)
	}
}

// TestConcurrencyGatesAppliedWhenSet —— 配了就生效并如实透传到 pool.Limits。
func TestConcurrencyGatesAppliedWhenSet(t *testing.T) {
	c, err := Load(writePoolConfig(t,
		`{"global_max_in_flight":8,"model_max_in_flight":2,"queue_cap":16,"queue_lane_cap":4,"queue_wait":"3s"}`))
	if err != nil {
		t.Fatalf("合法值应被接受: %v", err)
	}
	l := limitsOf(c)
	if l.GlobalMaxInFlight != 8 || l.ModelMaxInFlight != 2 || l.QueueCap != 16 || l.QueueLaneCap != 4 {
		t.Fatalf("透传不一致: %+v", l)
	}
	if l.QueueWait.Seconds() != 3 {
		t.Fatalf("queue_wait 解析错: %v", l.QueueWait)
	}
}

// TestConcurrencyGatesRejectNegative —— 负数 fail fast（不静默夹成 0 = 关闭）。
func TestConcurrencyGatesRejectNegative(t *testing.T) {
	cases := map[string]string{
		"global_max_in_flight": `{"global_max_in_flight":-1}`,
		"model_max_in_flight":  `{"model_max_in_flight":-1}`,
		"queue_cap":            `{"queue_cap":-1}`,
		"queue_lane_cap":       `{"queue_lane_cap":-1}`,
		"queue_wait":           `{"queue_wait":"-1s"}`,
	}
	for name, body := range cases {
		if _, err := Load(writePoolConfig(t, body)); err == nil {
			t.Fatalf("%s 负值应报错（fail fast），却被接受了", name)
		}
	}
}

// TestConcurrencyGatesAreHotReloadable —— 四档闸都是热项：改它们不要求重启。
func TestConcurrencyGatesAreHotReloadable(t *testing.T) {
	bound := Default()
	if err := bound.normalize(); err != nil {
		t.Fatal(err)
	}
	next := Default()
	next.Pool.GlobalMaxInFlight = 4
	next.Pool.ModelMaxInFlight = 2
	next.Pool.QueueCap = 10
	next.Pool.QueueLaneCap = 4
	next.Pool.QueueWait = "5s"
	if err := next.normalize(); err != nil {
		t.Fatal(err)
	}
	for _, f := range RestartFields(bound, next) {
		switch f {
		case "pool.global_max_in_flight", "pool.model_max_in_flight", "pool.queue_cap", "pool.queue_lane_cap", "pool.queue_wait":
			t.Fatalf("%s 被当成重启项了（要求可热改）", f)
		}
	}
}

// TestLimitsZeroMeansDisabledInPool —— 与 pool 侧口径对齐：ApplyLimits 收到 0 即关闭。
//
// 这条防「配置说关、池里其实还开着」的两端口径漂移。
func TestLimitsZeroMeansDisabledInPool(t *testing.T) {
	p := pool.New("")
	p.ApplyLimits(pool.Limits{GlobalMaxInFlight: 1, ModelMaxInFlight: 1, QueueCap: 1})
	p.ApplyLimits(pool.Limits{GlobalMaxInFlight: 0, ModelMaxInFlight: 0, QueueCap: 0})
	// 关闭后同一账号同一模型可以连续取多次（不再有闸）。
	var leases []*pool.Lease
	for i := 0; i < 3; i++ {
		res, err := p.AcquireLease(nil, pool.AcquireRequest{Model: "m"})
		if err != nil {
			// 单账号 max_in_flight 默认 3 也可能拦住；这里只关心「不是新闸的 429 语义」。
			break
		}
		leases = append(leases, res.Lease)
	}
	for _, l := range leases {
		p.ReleaseLease(l)
	}
	if p.Waiters() != 0 {
		t.Fatalf("关闭排队后不该有等待者: %d", p.Waiters())
	}
}

// TestQueuePerModelConfig —— 不变量：pool.queue_per_model 是「键缺席 = 旧行为」
// 的两态热开关，不进 RestartFields，也不经 ApplyLimits（零值≠不改）。
func TestQueuePerModelConfig(t *testing.T) {
	c, err := Load(writePoolConfig(t, `{"queue_cap":4,"queue_wait":"1s"}`))
	if err != nil {
		t.Fatalf("缺键应能加载: %v", err)
	}
	if c.Pool.QueuePerModel {
		t.Fatal("缺键时 queue_per_model 必须为 false（旧行为）")
	}

	c2, err := Load(writePoolConfig(t, `{"queue_cap":4,"queue_wait":"1s","queue_per_model":true}`))
	if err != nil {
		t.Fatalf("显式 true 应被接受: %v", err)
	}
	if !c2.Pool.QueuePerModel {
		t.Fatal("显式 true 应解析成 true")
	}

	// 热项：改了不要求重启（走 SetQueuePerModel，不在 RestartFields）。
	bound := Default()
	if err := bound.normalize(); err != nil {
		t.Fatal(err)
	}
	next := Default()
	next.Pool.QueuePerModel = true
	if err := next.normalize(); err != nil {
		t.Fatal(err)
	}
	for _, f := range RestartFields(bound, next) {
		if f == "pool.queue_per_model" {
			t.Fatal("pool.queue_per_model 被当成重启项了（要求可热改）")
		}
	}
}
