package pool

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// ── 方案 D：限频设备轮换（开关打开）────────────────────────────────

func newRotPool(t *testing.T, fp string) *Pool {
	t.Helper()
	p := New(fp)
	p.SetCheckinDeviceRotation(true)
	p.Add(newDTestAuth("u1"))
	return p
}

// ≤2 次/日 + 间隔 ≥1 小时。
func TestRotationDailyLimitAndGap(t *testing.T) {
	p := newRotPool(t, "")
	base := time.Date(2026, 12, 7, 9, 0, 0, 0, time.Local)

	if ok, reason := p.TryBeginCheckinRotation("u1", base); !ok {
		t.Fatalf("首次轮换应放行：%s", reason)
	}
	p.FinishCheckinRotation("u1", base, nil)

	if ok, _ := p.TryBeginCheckinRotation("u1", base.Add(30*time.Minute)); ok {
		t.Error("间隔不足 1 小时应拒绝")
	}
	if ok, reason := p.TryBeginCheckinRotation("u1", base.Add(61*time.Minute)); !ok {
		t.Fatalf("第二次轮换应放行：%s", reason)
	}
	p.FinishCheckinRotation("u1", base.Add(61*time.Minute), nil)

	if ok, _ := p.TryBeginCheckinRotation("u1", base.Add(122*time.Minute)); ok {
		t.Error("第 3 次轮换应被日上限拒绝")
	}
}

// 计数与 lastRotate 落盘：重启后仍受日限/间隔约束。
func TestRotationPersistsAcrossReload(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "state.json")
	base := time.Date(2026, 12, 7, 9, 0, 0, 0, time.Local)
	p := newRotPool(t, fp)
	if ok, _ := p.TryBeginCheckinRotation("u1", base); !ok {
		t.Fatal("首次轮换应放行")
	}
	p.FinishCheckinRotation("u1", base, nil)

	p2 := newRotPool(t, fp)
	if ok, _ := p2.TryBeginCheckinRotation("u1", base.Add(10*time.Minute)); ok {
		t.Error("重启后间隔约束应仍生效")
	}
	if ok, _ := p2.TryBeginCheckinRotation("u1", base.Add(61*time.Minute)); !ok {
		t.Error("重启后第 2 次（间隔已够）应放行")
	}
	if ok, _ := p2.TryBeginCheckinRotation("u1", base.Add(122*time.Minute)); ok {
		t.Error("重启后日上限应仍生效")
	}
}

// 指纹落盘失败 → 当天停轮换；次日 00:00 自动恢复。
func TestRotationHaltsWhenBumpPersistFails(t *testing.T) {
	p := newRotPool(t, "")
	base := time.Date(2026, 12, 7, 9, 0, 0, 0, time.Local)
	if ok, _ := p.TryBeginCheckinRotation("u1", base); !ok {
		t.Fatal("首次轮换应放行")
	}
	if err := p.FinishCheckinRotation("u1", base, errors.New("auth disk full")); err != nil {
		t.Fatalf("停轮标记落盘不该报错（无 state 文件）: %v", err)
	}
	if ok, _ := p.TryBeginCheckinRotation("u1", base.Add(2*time.Hour)); ok {
		t.Error("落盘失败后当天不应再轮换")
	}
	if ok, reason := p.TryBeginCheckinRotation("u1", NextLocalMidnight(base)); !ok {
		t.Errorf("次日 00:00 应恢复轮换：%s", reason)
	}
}

// 开关关闭：永远放行，且不写轮换计数（旧行为）。
func TestRotationSwitchOffKeepsLegacy(t *testing.T) {
	p := New("")
	p.Add(newDTestAuth("u1"))
	p.SetCheckinDeviceRotation(false)
	base := time.Date(2026, 12, 7, 9, 0, 0, 0, time.Local)
	for i := 0; i < 5; i++ {
		if ok, _ := p.TryBeginCheckinRotation("u1", base.Add(time.Duration(i)*time.Minute)); !ok {
			t.Fatal("关闭态应永远放行")
		}
	}
	st, _ := p.Status("u1")
	if st.CheckinRotateCount != 0 {
		t.Errorf("关闭态不该记轮换次数，实得 %d", st.CheckinRotateCount)
	}
}
