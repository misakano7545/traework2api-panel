package main

import (
	"strings"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
	"traework2api/internal/usage"
)

// 托盘菜单三行的口径契约：数值必须和面板同源，格式固定到可肉眼核对。
func TestDesktopStatsLines(t *testing.T) {
	p := pool.New("")
	rec := usage.New("")

	stats := desktopStatsFor(p, rec)()
	if stats.CreditsLine != "积分：—" {
		t.Errorf("空池积分行=%q，想要 积分：—（没号也要有一行，否则菜单像缺功能）", stats.CreditsLine)
	}
	if stats.HealthLine != "健康 0/0 · 冷却 0 · 排队 0/0" {
		t.Errorf("空池健康行=%q", stats.HealthLine)
	}
	if !strings.HasPrefix(stats.TodayLine, "今日：0 次 / 0") {
		t.Errorf("空台账今日行=%q", stats.TodayLine)
	}

	// 两个国内账号 + 一个国际版（usd）账号：usd 的额度不可换算，必须排除在积分合计外。
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.Add(&auth.Auth{UID: "u3"})
	p.SetCreditsExpire("u1", 300, 1000, 0)
	p.SetCreditsExpire("u2", 200, 1000, 0)
	p.Cooldown("u2", pool.CoolPlan, time.Hour, "plan limit")

	// 今天 00:30 的两次请求（一次成功一次失败），总量 12345 token。
	now := time.Now()
	t0 := time.Date(now.Year(), now.Month(), now.Day(), 0, 30, 0, 0, now.Location())
	rec.Add(t0, "u1", "m", usage.Delta{TotalTokens: 12000, HasTotal: true}, true)
	rec.Add(t0, "u2", "m", usage.Delta{TotalTokens: 345, HasTotal: true}, false)

	got := desktopStatsFor(p, rec)()
	if got.CreditsLine != "积分：500 / 2000" {
		t.Errorf("积分行=%q，想要 积分：500 / 2000", got.CreditsLine)
	}
	if got.HealthLine != "健康 2/3 · 冷却 1 · 排队 0/0" {
		t.Errorf("健康行=%q，想要 健康 2/3 · 冷却 1 · 排队 0/0", got.HealthLine)
	}
	if got.TodayLine != "今日：2 次 / 12.3k token" {
		t.Errorf("今日行=%q，想要 今日：2 次 / 12.3k token", got.TodayLine)
	}
}

func TestHumanCount(t *testing.T) {
	cases := map[int64]string{
		0: "0", 999: "999", 10000: "10k", 12345: "12.3k",
		1_000_000: "1m", 1_840_000_000: "1840m",
	}
	for in, want := range cases {
		if got := humanCount(in); got != want {
			t.Errorf("humanCount(%d)=%q want %q", in, got, want)
		}
	}
}
