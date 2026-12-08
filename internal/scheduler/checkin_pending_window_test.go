package scheduler

import (
	"testing"
	"time"

	"traework2api/internal/pool"
)

// 签到 pending 窗口可配（2026-12-07）：0 = 旧行为（本地次日 00:00），>0 = now + 窗口。
//
// 两面都要钉住：
//   - 该拦的：0/未配置时必须**逐字节**等于 pool.NextLocalMidnight（这是回滚门槛）；
//   - 该放行的：12h 时等于 now+12h；热改（SetCheckinPendingWindow）立刻生效，
//     改回 0 又回到次日 0 点。
func TestPendingUntilDefaultIsNextLocalMidnight(t *testing.T) {
	s := New(Config{})
	now := time.Date(2026, 7, 27, 10, 30, 0, 0, time.Local)
	want := pool.NextLocalMidnight(now)
	if got := s.pendingUntil(now); !got.Equal(want) {
		t.Fatalf("缺省应为本地次日 00:00：got %v want %v", got, want)
	}
	if want.Hour() != 0 || want.Minute() != 0 || want.Day() != 28 {
		t.Fatalf("NextLocalMidnight 语义变了？%v", want)
	}
}

func TestPendingUntilConfiguredWindow(t *testing.T) {
	s := New(Config{CheckinPendingWindow: 12 * time.Hour})
	now := time.Date(2026, 7, 27, 10, 30, 0, 0, time.Local)
	if got := s.pendingUntil(now); !got.Equal(now.Add(12 * time.Hour)) {
		t.Fatalf("12h 窗口：got %v want %v", got, now.Add(12*time.Hour))
	}
	// 跨天也照样是 now+12h（不再被 0 点截断）。
	late := time.Date(2026, 7, 27, 22, 0, 0, 0, time.Local)
	if got := s.pendingUntil(late); !got.Equal(late.Add(12 * time.Hour)) {
		t.Fatalf("22:00 + 12h：got %v", got)
	}
}

func TestSetCheckinPendingWindowHot(t *testing.T) {
	s := New(Config{})
	now := time.Date(2026, 7, 27, 10, 30, 0, 0, time.Local)
	if got := s.pendingUntil(now); !got.Equal(pool.NextLocalMidnight(now)) {
		t.Fatalf("初值应为次日 0 点：%v", got)
	}
	s.SetCheckinPendingWindow(2 * time.Hour)
	if got := s.pendingUntil(now); !got.Equal(now.Add(2 * time.Hour)) {
		t.Fatalf("热改为 2h 后应立即生效：%v", got)
	}
	// 负数按 0 处理（= 回到旧行为），不能变成 now-负值 这种「已过期」的窗口。
	s.SetCheckinPendingWindow(-time.Hour)
	if got := s.pendingUntil(now); !got.Equal(pool.NextLocalMidnight(now)) {
		t.Fatalf("负值应归零回落次日 0 点：%v", got)
	}
}
