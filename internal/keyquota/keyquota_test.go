package keyquota

import (
	"testing"
	"time"
)

func fixedDay(t *testing.T, d string) time.Time {
	v, err := time.ParseInLocation("2006-01-02", d, time.Local)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// TestAllowUntilCap —— C 的正面断言：到顶后返回 false，且 used 如实报告。
func TestAllowUntilCap(t *testing.T) {
	c := New("")
	now := fixedDay(t, "2026-12-04")

	for i := int64(1); i <= 3; i++ {
		ok, used, cap := c.Allow("k1", now, 3)
		if !ok {
			t.Fatalf("第 %d 次应放行", i)
		}
		if used != i || cap != 3 {
			t.Fatalf("第 %d 次 used=%d cap=%d，应为 %d/3", i, used, cap, i)
		}
	}
	ok, used, _ := c.Allow("k1", now, 3)
	if ok {
		t.Fatal("已达上限仍放行")
	}
	if used != 3 {
		t.Fatalf("超限后 used 仍应为 3，得到 %d", used)
	}
}

// TestCapZeroIsUnlimited —— 放行面：0 = 不限（默认行为不能被改坏）。
func TestCapZeroIsUnlimited(t *testing.T) {
	c := New("")
	now := fixedDay(t, "2026-12-04")
	for i := 0; i < 100; i++ {
		if ok, _, _ := c.Allow("k1", now, 0); !ok {
			t.Fatalf("cap=0 第 %d 次被挡", i)
		}
	}
}

// TestKeysAreIndependent —— 一把 key 到顶不影响另一把。
func TestKeysAreIndependent(t *testing.T) {
	c := New("")
	now := fixedDay(t, "2026-12-04")
	if ok, _, _ := c.Allow("k1", now, 1); !ok {
		t.Fatal("k1 首次应放行")
	}
	if ok, _, _ := c.Allow("k1", now, 1); ok {
		t.Fatal("k1 到顶后应被挡")
	}
	if ok, _, _ := c.Allow("k2", now, 1); !ok {
		t.Fatal("k2 不该被 k1 连累")
	}
}

// TestResetsNextDay —— 跨日自动清零，不靠定时任务。
func TestResetsNextDay(t *testing.T) {
	c := New("")
	d1 := fixedDay(t, "2026-12-04")
	d2 := fixedDay(t, "2026-12-05")

	if ok, _, _ := c.Allow("k1", d1, 1); !ok {
		t.Fatal("第一天应放行")
	}
	if ok, _, _ := c.Allow("k1", d1, 1); ok {
		t.Fatal("第一天到顶")
	}
	ok, used, _ := c.Allow("k1", d2, 1)
	if !ok {
		t.Fatal("跨日应恢复")
	}
	if used != 1 {
		t.Fatalf("跨日重置后 used=%d，应为 1", used)
	}
}

// TestPersistsAcrossRestart —— 重启不能白送额度。
func TestPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	fp := dir + "/keyquota.json"
	now := fixedDay(t, "2026-12-04")

	c := New(fp)
	if ok, _, _ := c.Allow("k1", now, 2); !ok {
		t.Fatal("首次应放行")
	}
	c.Save()

	c2 := New(fp)
	if got := c2.Used("k1", now); got != 1 {
		t.Fatalf("重启后计数丢失：Used=%d，应为 1", got)
	}
	if ok, used, _ := c2.Allow("k1", now, 2); !ok {
		t.Fatalf("重启后第 2 次应仍放行（used 应为 1，得到 %d）", used)
	}
	// 第 3 次必须被挡：证明前两次的计数没丢
	if ok, _, _ := c2.Allow("k1", now, 2); ok {
		t.Fatal("重启后计数丢失，额度被白送")
	}
}

// TestOldDayIsReplaced —— 跨日只保留一天，旧日计数随日键变化整体丢弃（有界）。
//
// 不做 N 天保留：配额只关心「今天」，历史对判定没有用处，留着只会让文件无限增长。
func TestOldDayIsReplaced(t *testing.T) {
	c := New("")
	d1 := fixedDay(t, "2026-01-01")
	d2 := fixedDay(t, "2026-01-02")

	c.Allow("k1", d1, 100)
	c.Allow("k2", d1, 100)
	c.Allow("k1", d2, 100)

	if got := c.Used("k2", d2); got != 0 {
		t.Fatalf("跨日后应看不到旧 key 的计数，得到 %d", got)
	}
	if got := c.Used("k1", d2); got != 1 {
		t.Fatalf("跨日后应只保留今天的计数，得到 %d", got)
	}
}

// TestNilCounterIsPermissive —— 未启用配额（nil）时恒放行，不能 panic。
func TestNilCounterIsPermissive(t *testing.T) {
	var c *Counter
	ok, _, _ := c.Allow("k1", time.Now(), 1)
	if !ok {
		t.Fatal("nil Counter 应恒放行")
	}
	if got := c.Used("k1", time.Now()); got != 0 {
		t.Fatalf("nil Counter Used 应为 0")
	}
	c.Save() // 不应 panic
}
