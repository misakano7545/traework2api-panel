package pool

import (
	"testing"
	"time"
)

// TestLiveModelCool 钉住 G12 的展示口径：
// 只列未过期项；全过期/空 map 返回 nil（让 omitempty 生效，
// 面板才能区分"没有冷却"和"冷却到某时"）。
func TestLiveModelCool(t *testing.T) {
	now := time.Now()
	future := now.Add(5 * time.Minute)
	past := now.Add(-5 * time.Minute)

	if got := liveModelCool(nil, now); got != nil {
		t.Fatalf("空 map 应返回 nil，得 %v", got)
	}
	if got := liveModelCool(map[string]time.Time{"a": past}, now); got != nil {
		t.Fatalf("全过期应返回 nil，得 %v", got)
	}

	m := map[string]time.Time{"live": future, "dead": past}
	got := liveModelCool(m, now)
	if len(got) != 1 {
		t.Fatalf("应只剩 1 个未过期项，得 %v", got)
	}
	if _, ok := got["live"]; !ok {
		t.Fatalf("未过期项 live 应保留，得 %v", got)
	}
	if _, ok := got["dead"]; ok {
		t.Fatalf("过期项 dead 不该出现，得 %v", got)
	}
	// 不能改到原 map（只读快照，不能影响池内状态）
	if len(m) != 2 {
		t.Fatalf("原 map 被改动: %v", m)
	}
}
