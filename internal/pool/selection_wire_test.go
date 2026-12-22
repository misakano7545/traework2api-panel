package pool

import (
	"context"
	"testing"
	"time"

	"traework2api/internal/auth"
)

// 方案 C 接线测试：管线与 Pool 的 Pick/Peek/粘性/删号/开关的实际连接。
// 算法本身的形状在 selection_test.go。

func newPipePool(t *testing.T, uids ...string) *Pool {
	t.Helper()
	p := New("")
	for _, uid := range uids {
		p.Add(&auth.Auth{UID: uid})
	}
	p.SetSelectionPipeline(true)
	return p
}

// 开关关闭 = 完全旧抽签：人工权重配了也不生效。
func TestPipelineOffIgnoresTables(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	fixedPick(t, p)
	p.SetCredits("u2", 1000) // 旧权重：u2 更高
	p.SetManualWeight("u1", 100)

	if got := p.Pick(); got == nil || got.UID != "u2" {
		t.Fatalf("开关关闭时应走旧抽签（积分最高者），got %v", got)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.sel.manual.share) != 0 {
		t.Fatalf("开关关闭时不该推进三张表: %v", p.sel.manual.share)
	}
}

// 开关打开：人工权重生效，且 Pick 会推进表。
func TestPipelineOnUsesTables(t *testing.T) {
	p := newPipePool(t, "u1", "u2")
	fixedPick(t, p)
	p.SetCredits("u2", 1000)
	p.SetManualWeight("u1", 1)

	got := p.Pick()
	if got == nil || got.UID != "u1" {
		t.Fatalf("人工权重层应压过积分，got %v", got)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if n := p.sel.manual.count("u1", p.now()); n != 1 {
		t.Fatalf("Pick 应推进份额窗，got %d", n)
	}
}

// Peek 只算不推进：不占名额，也不污染三张表与份额窗。
func TestPeekDoesNotAdvanceTables(t *testing.T) {
	p := newPipePool(t, "u1", "u2")
	p.SetManualWeight("u1", 1)

	for i := 0; i < 20; i++ {
		if p.Peek() == nil {
			t.Fatal("Peek 应能选中")
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.sel.manual.weight) != 1 || len(p.sel.manual.share) != 0 {
		t.Fatalf("Peek 不该推进表: weight=%v share=%v", p.sel.manual.weight, p.sel.manual.share)
	}
	if p.total != 0 {
		t.Fatalf("Peek 不该占在途名额，total=%d", p.total)
	}
}

// 删号清表：三张表里该 uid 的键（含 remaining 的 uid×model 复合键）全部清掉。
func TestRemoveClearsSelectionTables(t *testing.T) {
	p := newPipePool(t, "u1", "u2")
	p.SetManualWeight("u1", 1)
	p.SetCreditsExpire("u1", 100, 100, time.Now().Add(time.Hour).Unix())
	p.SetBalance("u1", Balance{Unit: "credit", Remain: 500, Total: 1000}, 0)

	// 三种层各走一次，确保每张表都留下痕迹。
	p.mu.Lock()
	p.sel.expiry.notePick("u1", p.now())
	p.sel.remaining.notePick(remainingKey("u1", "m1"), p.now())
	p.mu.Unlock()

	if _, ok, err := p.Remove("u1"); !ok || err != nil {
		t.Fatal("Remove 应成功")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.sel.manual.weight) != 0 || len(p.sel.manual.share) != 0 {
		t.Fatalf("manual 表没清: %v %v", p.sel.manual.weight, p.sel.manual.share)
	}
	if len(p.sel.expiry.weight) != 0 || len(p.sel.expiry.share) != 0 {
		t.Fatalf("expiry 表没清: %v %v", p.sel.expiry.weight, p.sel.expiry.share)
	}
	if len(p.sel.remaining.weight) != 0 || len(p.sel.remaining.share) != 0 {
		t.Fatalf("remaining 表没清: %v %v", p.sel.remaining.weight, p.sel.remaining.share)
	}
	// 别的号不受影响
	if _, ok := p.byUID["u2"]; !ok {
		t.Fatal("误删了别的号")
	}
}

// 租约路径（对话真实入口）也走管线：粘性命中 + 表推进 + 释放。
func TestAcquireLeaseUsesPipeline(t *testing.T) {
	p := newPipePool(t, "u1", "u2")
	p.SetManualWeight("u2", 1)

	res, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"})
	if err != nil {
		t.Fatalf("取号失败: %v", err)
	}
	if res.Auth == nil || res.Auth.UID != "u2" {
		t.Fatalf("应命中人工权重层，got %+v", res.Auth)
	}
	p.mu.Lock()
	n := p.sel.manual.count("u2", p.now())
	p.mu.Unlock()
	if n != 1 {
		t.Fatalf("租约路径应推进 manual 表，got %d", n)
	}
	p.ReleaseLease(res.Lease)

	// 粘性：粘住的号通过硬闸后直接用它（不进人工权重层）。
	res2, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1", Sticky: "u1"})
	if err != nil {
		t.Fatalf("粘性取号失败: %v", err)
	}
	if res2.Auth == nil || res2.Auth.UID != "u1" || res2.StickyDropped {
		t.Fatalf("粘性命中失败: %+v", res2)
	}
	p.ReleaseLease(res2.Lease)

	// 粘性被硬闸挡住 → 解绑重分配，不能返回 nil。
	p.Disable("u1", "test")
	res3, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1", Sticky: "u1"})
	if err != nil {
		t.Fatalf("粘性失效后应重分配: %v", err)
	}
	if res3.Auth == nil || !res3.StickyDropped {
		t.Fatalf("粘性应被标记丢弃: %+v", res3)
	}
	p.ReleaseLease(res3.Lease)
}

// 全层空：所有偏好层都没有可用候选（只有已花光的号）→ 仍能从轮转层返回。
func TestPipelineAllLayersEmptyFallsBack(t *testing.T) {
	p := newPipePool(t, "spent")
	p.SetBalance("spent", Balance{Unit: "credit", Remain: 0, Total: 100}, 0)

	for i := 0; i < 3; i++ {
		got := p.Pick()
		if got == nil {
			t.Fatal("全层空时轮转层必须兜住，不能返回 nil")
		}
		p.Release(got.UID)
	}
}

// 无号可用：候选集为空时返回 nil（不凭空造号）。
func TestPipelineNoCandidates(t *testing.T) {
	p := newPipePool(t, "u1")
	p.Disable("u1", "test")
	if got := p.Pick(); got != nil {
		t.Fatalf("没有候选时应返回 nil，got %v", got)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	cands, _ := p.pickCandidatesLocked(nil, "", "", "", p.now(), true)
	if e, layer := p.selectLocked(cands, p.now(), "", "", true); e != nil {
		t.Fatalf("空候选不该选中，got %v layer=%s", e, layer)
	}
}

// 热切开关：开→关→开，关掉时不推进表，打开后立刻按新策略选。
func TestPipelineToggleHot(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.SetManualWeight("u2", 1)

	p.SetSelectionPipeline(false)
	fixedPick(t, p)
	p.SetCredits("u1", 1000)
	if got := p.Pick(); got == nil || got.UID != "u1" {
		t.Fatalf("关闭时应走旧权重，got %v", got)
	}
	p.Release("u1")

	p.SetSelectionPipeline(true)
	p.mu.Lock()
	before := len(p.sel.manual.share)
	p.mu.Unlock()
	if got := p.Pick(); got == nil || got.UID != "u2" {
		t.Fatalf("打开后应走人工权重层，got %v", got)
	}
	p.mu.Lock()
	after := len(p.sel.manual.share)
	p.mu.Unlock()
	if after <= before {
		t.Fatalf("打开后应开始推进表: %d → %d", before, after)
	}
}

// 人工权重写入封顶：手滑写 1e9 也不至于把别人饿死。
func TestManualWeightCapApplied(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	if ok, err := p.SetManualWeight("u1", 1e9); !ok || err != nil {
		t.Fatal("SetManualWeight 应成功")
	}
	if got := p.ManualWeight("u1"); got != manualWeightCap {
		t.Fatalf("人工权重应夹到 %v，got %v", manualWeightCap, got)
	}
	if ok, err := p.SetManualWeight("u1", 0); !ok || err != nil || p.ManualWeight("u1") != 0 {
		t.Fatal("权重置 0 应取消配置")
	}
	if ok, _ := p.SetManualWeight("nobody", 1); ok {
		t.Fatal("不在池里的 uid 应返回 false")
	}
}

// 目录扫描判定「号没了」（SyncToDir）与 Remove 同口径：也要清表，
// 否则同名 uid 被重新扫码进来会继承陌生人的权重与份额窗。
func TestSyncToDirClearsSelectionTables(t *testing.T) {
	p := newPipePool(t, "u1", "u2")
	p.SetManualWeight("u1", 1)
	p.mu.Lock()
	p.sel.remaining.notePick(remainingKey("u1", "m1"), p.now())
	p.mu.Unlock()

	p.SyncToDir([]*auth.Auth{{UID: "u2"}})

	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.sel.manual.weight) != 0 || len(p.sel.manual.share) != 0 {
		t.Fatalf("SyncToDir 后 manual 表没清: %v %v", p.sel.manual.weight, p.sel.manual.share)
	}
	if len(p.sel.remaining.share) != 0 || len(p.sel.remaining.weight) != 0 {
		t.Fatalf("SyncToDir 后 remaining 表没清: %v %v", p.sel.remaining.weight, p.sel.remaining.share)
	}
}
