package main

import (
	"strings"
	"testing"
	"time"
)

// pool.checkin_pending_window（2026-12-07）：缺省空 = 旧行为（本地次日 00:00）。
//
// 两面：
//   - 该放行的："12h" / "1d" / "90m" 解析成对应时长；
//   - 该拦的：空串保持 0（回滚门槛，逐字节旧行为）、非法值不报错而是回落 0 并打日志
//     （fail-closed：配置写错不能让签到卡在 pending）。
func TestCheckinPendingWindowParse(t *testing.T) {
	cases := []struct {
		raw  string
		want time.Duration
	}{
		{"", 0},
		{"12h", 12 * time.Hour},
		{"90m", 90 * time.Minute},
		{"1d", 24 * time.Hour},
		{"2d", 48 * time.Hour},
		{" 6h ", 6 * time.Hour},
	}
	for _, tc := range cases {
		base := Default()
		// 有效窗口值必须同时开 dual（新契约：窗口只在双冷却下生效，配了不开 = fail-closed）。
		body := `{"pool":{"checkin_pending_window":"` + tc.raw + `","checkin_dual_cooldown":true}}`
		if tc.raw == "" {
			body = `{"pool":{"checkin_pending_window":""}}`
		}
		next, err := ParseBody(base, []byte(body))
		if err != nil {
			t.Fatalf("%q: %v", tc.raw, err)
		}
		if next.CheckinPendingWindowDur != tc.want {
			t.Errorf("%q: got %v want %v", tc.raw, next.CheckinPendingWindowDur, tc.want)
		}
	}
}

func TestCheckinPendingWindowInvalidFallsBack(t *testing.T) {
	for _, raw := range []string{"abc", "12", "1d12h", "-3h", "0s"} {
		base := Default()
		body := `{"pool":{"checkin_pending_window":"` + raw + `"}}`
		next, err := ParseBody(base, []byte(body))
		if err != nil {
			t.Fatalf("%q 不该报错（fail-closed 回落）：%v", raw, err)
		}
		if next.CheckinPendingWindowDur != 0 {
			t.Errorf("%q 应回落 0（= 旧行为），got %v", raw, next.CheckinPendingWindowDur)
		}
		// 原始串保留在结构里：面板再保存时不能把它悄悄抹成空，运维才看得见自己写了什么。
		if next.Pool.CheckinPendingWindow != strings.TrimSpace(raw) {
			t.Errorf("%q 原始值应原样保留，got %q", raw, next.Pool.CheckinPendingWindow)
		}
	}
}

// 热项：不列进 RestartFields（面板保存后应立刻生效，不该提示重启）。
func TestCheckinPendingWindowIsHot(t *testing.T) {
	base := Default()
	if err := base.normalize(); err != nil {
		t.Fatal(err)
	}
	next, err := ParseBody(base, []byte(`{"pool":{"checkin_pending_window":"12h","checkin_dual_cooldown":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range RestartFields(base, next) {
		if strings.Contains(f, "checkin_pending_window") {
			t.Fatalf("pending 窗口是热项，不该要求重启：%v", RestartFields(base, next))
		}
	}
}

// P1（2026-12-08 复审发现的真实缺陷）：把窗口从 "12h" 清空后再保存，Dur 必须回到 0。
//
// Dur 是 `json:"-"` 的派生字段，ParseBody 以「上一份已生效的配置」为 base 做 Clone，
// 会把它原样带过来。只清原始串而不复位，面板显示的是空（旧行为）、调度器却仍按
// 12h 跑——热更新静默失效，且没有任何报错。
func TestCheckinPendingWindowClearResetsDur(t *testing.T) {
	base := Default()
	if err := base.normalize(); err != nil {
		t.Fatal(err)
	}
	on, err := ParseBody(base, []byte(`{"pool":{"checkin_pending_window":"12h","checkin_dual_cooldown":true}}`))
	if err != nil {
		t.Fatalf("先配 12h 应成功：%v", err)
	}
	if on.CheckinPendingWindowDur != 12*time.Hour {
		t.Fatalf("前置条件：12h 应解析成 %v，实得 %v", 12*time.Hour, on.CheckinPendingWindowDur)
	}

	off, err := ParseBody(on, []byte(`{"pool":{"checkin_pending_window":""}}`))
	if err != nil {
		t.Fatalf("清空窗口应成功（清空不要求 dual）：%v", err)
	}
	if off.CheckinPendingWindowDur != 0 {
		t.Fatalf("清空后 Dur 必须复位为 0（旧行为），实得 %v（Clone 残留？）", off.CheckinPendingWindowDur)
	}
	if off.Pool.CheckinPendingWindow != "" {
		t.Fatalf("原始串应保持清空，实得 %q", off.Pool.CheckinPendingWindow)
	}
}

// 空配置默认路径：Dur==0 且不报错（「清空复位」不能把默认路径变成需要 dual 才放行）。
func TestCheckinPendingWindowDefaultPathIsZero(t *testing.T) {
	if d := Default(); d.CheckinPendingWindowDur != 0 {
		t.Fatalf("Default() 的 Dur 应为 0，实得 %v", d.CheckinPendingWindowDur)
	}
	next, err := ParseBody(Default(), []byte(`{"pool":{}}`))
	if err != nil {
		t.Fatalf("默认空配置必须照旧成功：%v", err)
	}
	if next.CheckinPendingWindowDur != 0 {
		t.Fatalf("默认空配置 Dur 应为 0，实得 %v", next.CheckinPendingWindowDur)
	}
}
