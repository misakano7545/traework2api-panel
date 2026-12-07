package pool

import (
	"testing"

	"traework2api/internal/auth"
)

// 面板压力条读的是「全池按模型聚合」的快照。这两个方法只读已有状态，
// 所以这里直接铺好 entry.modelInFlight / waitModel，验证聚合与过滤口径：
//   - 在途按模型跨账号求和；
//   - 等待按 waitModel 拆车道（不分道时也一样）；
//   - 0 值/已撤队的不进入结果。
func TestInFlightAndWaitersByModel(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})

	p.mu.Lock()
	e1, e2 := p.byUID["u1"], p.byUID["u2"]
	e1.modelInFlight = map[string]int{"m1": 2, "m2": 1}
	e2.modelInFlight = map[string]int{"m1": 1}
	p.total = 4
	p.waitModel = map[uint64]string{7: "m1", 8: "m3"}
	p.waitQ = []uint64{7, 8}
	p.mu.Unlock()

	inf := p.InFlightByModel()
	if inf["m1"] != 3 || inf["m2"] != 1 {
		t.Fatalf("InFlightByModel=%v，期望 m1=3 m2=1", inf)
	}
	wait := p.WaitersByModel()
	if wait["m1"] != 1 || wait["m3"] != 1 {
		t.Fatalf("WaitersByModel=%v，期望 m1=1 m3=1", wait)
	}
	if got := p.TotalInFlight(); got != 4 {
		t.Fatalf("TotalInFlight=%d，期望 4", got)
	}
	if got := p.Waiters(); got != 2 {
		t.Fatalf("Waiters=%d，期望 2", got)
	}

	// 撤队/释放后聚合必须同步变小（不能留下幽灵计数）。
	p.mu.Lock()
	delete(p.waitModel, 7)
	p.waitQ = []uint64{8}
	e1.modelInFlight["m1"] = 0
	e2.modelInFlight["m1"] = 0
	p.mu.Unlock()
	inf = p.InFlightByModel()
	if _, ok := inf["m1"]; ok {
		t.Fatalf("m1 在途已归零，聚合不该再出现：%v", inf)
	}
	if wait := p.WaitersByModel(); wait["m1"] != 0 {
		t.Fatalf("m1 已撤队，等待数应消失：%v", wait)
	}
}
