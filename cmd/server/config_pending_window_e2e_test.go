package main

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
	"traework2api/internal/scheduler"
	"traework2api/internal/upstream"
)

// pool.checkin_pending_window 的**端到端**：配置串 → ParseBody → scheduler.New →
// CheckinUID 真实入口 → gate 上落到的 pending 到期时刻。
//
// config_pending_window_test.go 只钉到「解析成 duration」；本文件补最后一段：
// 解析结果有没有真的接到调度器、以及在真实入口上是不是那个时刻。
// 之所以值得单测：这一段是 strings→duration→Config→scheduler.Config→pool 的五跳，
// 中间任何一跳写错（例如忘了传 CheckinPendingWindowDur）解析测试都是绿的。

type pendingFakeUpstream struct {
	mu       sync.Mutex
	status   int
	claim    int
	requests []string
}

func (f *pendingFakeUpstream) note(k string) {
	f.mu.Lock()
	f.requests = append(f.requests, k)
	f.mu.Unlock()
}

func (f *pendingFakeUpstream) seq() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

// server 只实现签到链路需要的最小面：status 永远 checked_in=false（复核不翻转 →
// 进 pending），claim 回 9095（设备维度已签，必须靠 status 定论）。
func (f *pendingFakeUpstream) server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/checkin_credits/status"):
			f.note("status")
			f.mu.Lock()
			f.status++
			f.mu.Unlock()
			w.Write([]byte(`{"checked_in":false,"credits":200,"enable":true}`))
		case strings.HasSuffix(r.URL.Path, "/checkin_credits/claim"):
			f.note("claim")
			f.mu.Lock()
			f.claim++
			f.mu.Unlock()
			w.Write([]byte(`{"code":9095,"message":"今日已签到"}`))
		case strings.HasSuffix(r.URL.Path, "/ide_user_ent_usage"):
			w.Write([]byte(`{"is_credits_billing":true,"user_entitlement_pack_list":[{"entitlement_base_info":{"quota":{"credits_limit":500}},"usage":{"credits_amount":0}}]}`))
		case strings.HasSuffix(r.URL.Path, "/ug/activity/info"):
			w.Write([]byte(`{"commercial_activities":[]}`))
		default:
			http.Error(w, "not found", 404)
		}
	}))
}

// schedFromConfigJSON 走真实配置链路建调度器（base 用 Default，等价于启动时读文件）。
//
// 与 main.go 同源：dual/rotation 走 applyCheckinToggles(cfg)（同一个函数），
// 不再硬编码 SetCheckinDualCooldown(true)——那样会把「配置没接上」这类缺陷
// 挡在测试之外（复核 M7 变异就是靠这一点漏过去的）。
func schedFromConfigJSON(t *testing.T, f *pendingFakeUpstream, body string, now time.Time) (*scheduler.Scheduler, *pool.Pool) {
	t.Helper()
	cfg, err := ParseBody(Default(), []byte(body))
	if err != nil {
		t.Fatalf("配置解析失败：%v", err)
	}
	return schedFromConfig(t, f, cfg, now)
}

// schedFromConfig 用一份**已解析**的配置建调度器。单独抽出来，是为了让「上一份
// 配置 → 面板合并出下一份 → 热应用」这条真实链路可以在测试里走完（见清空用例）。
func schedFromConfig(t *testing.T, f *pendingFakeUpstream, cfg *Config, now time.Time) (*scheduler.Scheduler, *pool.Pool) {
	t.Helper()
	srv := f.server()
	t.Cleanup(srv.Close)
	p := pool.New("")
	applyCheckinToggles(p, cfg) // 与 main.go 同一份接线
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	up := &upstream.Client{
		HTTP:      srv.Client(),
		AgentHost: srv.URL,
		UgHost:    srv.URL,
		OAuthHost: srv.URL,
		ClientID:  upstream.ClientID,
	}
	// 与 main.go 完全同一条构造路径（含 CheckinPendingWindowDur 这一跳）。
	sch := scheduler.New(scheduler.Config{
		Pool:                 p,
		Upstream:             up,
		CheckinHours:         cfg.Schedule.CheckinHours,
		KeepaliveHours:       cfg.Schedule.KeepaliveHours,
		CheckinEnabled:       cfg.Schedule.CheckinEnabled,
		KeepaliveEnabled:     cfg.Schedule.KeepaliveEnabled,
		CheckinPendingWindow: cfg.CheckinPendingWindowDur,
	})
	sch.SetNowFunc(func() time.Time { return now })
	return sch, p
}

// 不变量：缺省空串 = 旧行为（本地次日 00:00），且这条路径上**没有** claim 重复。
func TestPendingWindowE2EDefaultIsNextLocalMidnight(t *testing.T) {
	now := time.Date(2026, 7, 27, 10, 30, 0, 0, time.Local)
	f := &pendingFakeUpstream{}
	sch, p := schedFromConfigJSON(t, f, `{"pool":{"checkin_dual_cooldown":true}}`, now)

	res, err := sch.CheckinUID("u1")
	if err != nil {
		t.Fatalf("checkin: %v", err)
	}
	if res.Status != "pending" {
		t.Fatalf("复核未翻转应进 pending，实得 %q（%s）", res.Status, res.Reason)
	}
	g, _ := p.CheckinGate("u1", now)
	if !g.PendingUntil.Equal(pool.NextLocalMidnight(now)) {
		t.Fatalf("缺省窗口应落到本地次日 00:00：got %v want %v", g.PendingUntil, pool.NextLocalMidnight(now))
	}

	// 第二轮（仍在窗口内）：序列里不该出现 claim。
	before := len(f.seq())
	if _, err := sch.CheckinUID("u1"); err != nil {
		t.Fatalf("第二轮：%v", err)
	}
	for i, k := range f.seq()[before:] {
		if k == "claim" {
			t.Fatalf("pending 窗口内不该 claim，序列[%d]=%q", i, k)
		}
	}
	if f.claim != 1 {
		t.Errorf("claim 应只发生 1 次，实得 %d", f.claim)
	}
}

// 不变量：显式 "12h" 真的接到调度器，pending 到期 = now+12h（不被 0 点截断）。
func TestPendingWindowE2EConfigured12h(t *testing.T) {
	now := time.Date(2026, 7, 27, 22, 0, 0, 0, time.Local) // 22:00 起算，跨天
	f := &pendingFakeUpstream{}
	sch, p := schedFromConfigJSON(t, f, `{"pool":{"checkin_pending_window":"12h","checkin_dual_cooldown":true}}`, now)

	if res, err := sch.CheckinUID("u1"); err != nil || res.Status != "pending" {
		t.Fatalf("应进 pending，实得 %q / %v", res.Status, err)
	}
	g, _ := p.CheckinGate("u1", now)
	want := now.Add(12 * time.Hour)
	if !g.PendingUntil.Equal(want) {
		t.Fatalf("12h 窗口应落到 %v，实得 %v（配置没接到调度器？）", want, g.PendingUntil)
	}
	if !g.PendingUntil.After(pool.NextLocalMidnight(now)) {
		t.Errorf("12h 应越过本地 0 点：%v vs %v", g.PendingUntil, pool.NextLocalMidnight(now))
	}
}

// 不变量：非法值 fail-closed —— 不报错、回落到旧行为、并留下可追溯的日志。
// 只测回落不测日志会让「悄悄改了配置却没人知道」这种事故无声通过。
func TestPendingWindowE2EInvalidFallsBackAndLogs(t *testing.T) {
	now := time.Date(2026, 7, 27, 10, 30, 0, 0, time.Local)

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })

	f := &pendingFakeUpstream{}
	sch, p := schedFromConfigJSON(t, f, `{"pool":{"checkin_pending_window":"1d12h","checkin_dual_cooldown":true}}`, now)

	out := buf.String()
	if !strings.Contains(out, "checkin_pending_window") {
		t.Fatalf("非法窗口值必须留日志，实得 %q", out)
	}
	if !strings.Contains(out, "非法") {
		t.Errorf("日志应说明是非法值（否则运维看不出被回落了）：%q", out)
	}

	if res, err := sch.CheckinUID("u1"); err != nil || res.Status != "pending" {
		t.Fatalf("应进 pending，实得 %q / %v", res.Status, err)
	}
	g, _ := p.CheckinGate("u1", now)
	if !g.PendingUntil.Equal(pool.NextLocalMidnight(now)) {
		t.Fatalf("非法值应回落本地次日 00:00：got %v want %v", g.PendingUntil, pool.NextLocalMidnight(now))
	}
}

// 不变量（2026-12-08 补测发现的真实缺陷）：pending 窗口只在双冷却打开时被调度器读取
// （scheduler.CheckinUID 的 `if gate.Dual` 分支才是唯一写 pending 的地方）。而
// pool.checkin_dual_cooldown 缺省 false —— 只配 window、不配 dual 时，窗口**完全不生效**，
// 且旧行为会「每轮重新 claim」。配置契约静默失效比启动报错危险得多，故 fail-closed：
// 解析阶段直接报错，写错的人当场看到，而不是以为窗口在工作。
//
// 两面：该拦的（window 有值 + dual 缺省）必须报错且错误信息点出前置开关；
// 该放行的（window 有值 + dual=true、以及 window 空 + dual 缺省）必须照旧成功。
func TestPendingWindowE2EFailsClosedWithoutDualCooldown(t *testing.T) {
	_, err := ParseBody(Default(), []byte(`{"pool":{"checkin_pending_window":"12h"}}`))
	if err == nil {
		t.Fatal("只配窗口不配 dual 必须 fail-closed 报错（否则窗口静默失效）")
	}
	msg := err.Error()
	if !strings.Contains(msg, "checkin_pending_window") || !strings.Contains(msg, "checkin_dual_cooldown") {
		t.Fatalf("错误信息必须同时点出这两个键，实得 %q", msg)
	}

	// 放行面 1：两个都配上 → 成功，且窗口真的接上了。
	next, err := ParseBody(Default(), []byte(`{"pool":{"checkin_pending_window":"12h","checkin_dual_cooldown":true}}`))
	if err != nil {
		t.Fatalf("dual 已开时不该报错：%v", err)
	}
	if next.CheckinPendingWindowDur != 12*time.Hour {
		t.Fatalf("窗口应解析为 12h，实得 %v", next.CheckinPendingWindowDur)
	}

	// 放行面 2：默认配置（窗口空、dual 缺省）→ 旧行为逐字节不变。
	if _, err := ParseBody(Default(), []byte(`{"pool":{}}`)); err != nil {
		t.Fatalf("默认组合（都不配）必须照旧成功：%v", err)
	}
}

// 不变量：负值/0s 这类「能解析但语义非法」的写法同样回落（不是 now-1h 那种立刻过期）。
func TestPendingWindowE2ENonPositiveFallsBack(t *testing.T) {
	now := time.Date(2026, 7, 27, 10, 30, 0, 0, time.Local)
	for _, raw := range []string{"-3h", "0s"} {
		t.Run(raw, func(t *testing.T) {
			f := &pendingFakeUpstream{}
			sch, p := schedFromConfigJSON(t, f, `{"pool":{"checkin_pending_window":"`+raw+`","checkin_dual_cooldown":true}}`, now)
			if res, err := sch.CheckinUID("u1"); err != nil || res.Status != "pending" {
				t.Fatalf("应进 pending，实得 %q / %v", res.Status, err)
			}
			g, _ := p.CheckinGate("u1", now)
			if !g.PendingUntil.Equal(pool.NextLocalMidnight(now)) {
				t.Fatalf("%q 应回落本地次日 00:00：got %v", raw, g.PendingUntil)
			}
			if g.PendingUntil.Before(now) {
				t.Fatalf("%q 不能变成已过期的窗口：%v", raw, g.PendingUntil)
			}
		})
	}
}

// 不变量（P1，2026-12-08 复审）：从 "12h" 清空后，热应用必须真的回到旧行为。
//
// 走的是与面板保存同一条链路：ParseBody(上一份已生效的配置, 清空 body) → 拿到 next
// → main.go 里那行 sch.SetCheckinPendingWindow(next.CheckinPendingWindowDur)。
// 只断言 next.CheckinPendingWindowDur==0 不够——那只是解析结果，调度器有没有跟着
// 回到 0 点才是用户能看到的行为。
func TestPendingWindowE2EClearResetsSchedulerToLegacy(t *testing.T) {
	now := time.Date(2026, 7, 27, 22, 0, 0, 0, time.Local) // 22:00，12h 窗口与 0 点可区分

	// 第一份：12h 已生效。
	cfg12h, err := ParseBody(Default(), []byte(`{"pool":{"checkin_pending_window":"12h","checkin_dual_cooldown":true}}`))
	if err != nil {
		t.Fatalf("前置配置解析失败：%v", err)
	}
	f := &pendingFakeUpstream{}
	sch, p := schedFromConfig(t, f, cfg12h, now)

	// 面板把窗口清空（dual 保持开着，这是运维最自然的动作）。
	cfgOff, err := ParseBody(cfg12h, []byte(`{"pool":{"checkin_pending_window":""}}`))
	if err != nil {
		t.Fatalf("清空窗口应成功：%v", err)
	}
	if cfgOff.CheckinPendingWindowDur != 0 {
		t.Fatalf("清空后 Dur 应为 0，实得 %v", cfgOff.CheckinPendingWindowDur)
	}
	// main.go SaveConfig 里的那一行。
	sch.SetCheckinPendingWindow(cfgOff.CheckinPendingWindowDur)

	if res, err := sch.CheckinUID("u1"); err != nil || res.Status != "pending" {
		t.Fatalf("应进 pending，实得 %q / %v", res.Status, err)
	}
	g, _ := p.CheckinGate("u1", now)
	if !g.PendingUntil.Equal(pool.NextLocalMidnight(now)) {
		t.Fatalf("清空窗口后应回到本地次日 00:00：got %v want %v（旧 12h 残留？）",
			g.PendingUntil, pool.NextLocalMidnight(now))
	}
	if g.PendingUntil.Equal(now.Add(12 * time.Hour)) {
		t.Fatalf("清空后仍按 12h 落点：热更新静默失效")
	}
}
