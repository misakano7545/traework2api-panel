package pool

import (
	"testing"

	"traework2api/internal/auth"
)

// TestCriticalSaveErrorsAreSurfaced —— 「返回即已落盘」：写盘失败必须传到调用方。
//
// 这些操作都是运维动作（改权重 / 暂停 / 禁用 / 解冷却 / 删号），面板拿 200
// 就意味着重启后状态还在。旧实现把 saveLockedNow() 的 error 直接丢掉，磁盘写
// 失败仍返回成功 —— 重启后改动凭空消失且没有任何人知道。
//
// 两种写路径都验：开关关闭（同步直写）与打开（异步 writer，enqueueSync 等结果）。
func TestCriticalSaveErrorsAreSurfaced(t *testing.T) {
	for _, async := range []bool{false, true} {
		name := "sync"
		if async {
			name = "async"
		}
		t.Run(name, func(t *testing.T) {
			p, h, _ := newAsyncTestPool(t, async)
			p.Add(&auth.Auth{UID: "u2", AccessToken: "at-u2"})

			h.fail.Store(true)

			if ok, err := p.SetManualWeight("u1", 2); !ok || err == nil {
				t.Fatalf("SetManualWeight 写盘失败应返回 error（内存已改），got ok=%v err=%v", ok, err)
			}
			if ok, err := p.Pause("u1", "test"); !ok || err == nil {
				t.Fatalf("Pause 写盘失败应返回 error，got ok=%v err=%v", ok, err)
			}
			if ok, err := p.Unpause("u1"); !ok || err == nil {
				t.Fatalf("Unpause 写盘失败应返回 error，got ok=%v err=%v", ok, err)
			}
			if err := p.Disable("u1", "test"); err == nil {
				t.Fatal("Disable 写盘失败应返回 error")
			}
			if ok, err := p.Enable("u1"); !ok || err == nil {
				t.Fatalf("Enable 写盘失败应返回 error，got ok=%v err=%v", ok, err)
			}
			if ok, err := p.ClearCooldown("u1"); !ok || err == nil {
				t.Fatalf("ClearCooldown 写盘失败应返回 error，got ok=%v err=%v", ok, err)
			}
			// session-dead 计数只有非 0 时才写盘（Enable 刚把它清零），先制造状态。
			p.NoteSessionDead("u1")
			if err := p.ClearSessionDead("u1"); err == nil {
				t.Fatal("ClearSessionDead 写盘失败应返回 error")
			}
			if err := p.ClearCheckinCooldown("u1"); err == nil {
				t.Fatal("ClearCheckinCooldown 写盘失败应返回 error")
			}
			if _, ok, err := p.Remove("u2"); !ok || err == nil {
				t.Fatalf("Remove 写盘失败应返回 error，got ok=%v err=%v", ok, err)
			}

			// 修好盘以后再操作一次必须恢复正常（错误不能粘住）。
			h.fail.Store(false)
			if ok, err := p.SetManualWeight("u1", 3); !ok || err != nil {
				t.Fatalf("恢复正常后 SetManualWeight 应成功，got ok=%v err=%v", ok, err)
			}
		})
	}
}
