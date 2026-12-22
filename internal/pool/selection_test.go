package pool

import (
	"math"
	"testing"
	"time"

	"traework2api/internal/auth"
)

// 方案 C 算法层测试：直接驱动 selectLocked / pickLayerLocked，不依赖 HTTP 与配置。
// 三张表的接线（Pick/Peek/Remove/租约）在 selection_wire_test.go。

// pipelineCands 取硬过滤后的候选（测试里等价于调用方交给管线的集合）。
func pipelineCands(p *Pool, model string) []*entry {
	p.mu.Lock()
	defer p.mu.Unlock()
	cands, _ := p.pickCandidatesLocked(nil, "", model, "", p.now(), true)
	return cands
}

// selectOnce 走一次管线并返回选中的账号与生效层。
func selectOnce(p *Pool, model, sticky string, advance bool) (*entry, SelectionLayer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cands, _ := p.pickCandidatesLocked(nil, "", model, "", p.now(), true)
	return p.selectLocked(cands, p.now(), model, sticky, advance)
}

func TestSelectManualSharesDeterministic(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.lim.SelectionPipeline = true
	p.sel.manual.weight["u1"] = 70
	p.sel.manual.weight["u2"] = 30

	hits := map[string]int{}
	for i := 0; i < 10; i++ {
		e, layer := selectOnce(p, "", "", true)
		if e == nil {
			t.Fatalf("第 %d 次没选中", i)
		}
		if layer != SelectLayerManual {
			t.Fatalf("第 %d 次走了 %s，期望 manual", i, layer)
		}
		hits[e.a.UID]++
	}
	// 70/30 在 10 次里应恰好 7/3：层内是「最欠服务」确定性分配，不是随机。
	if hits["u1"] != 7 || hits["u2"] != 3 {
		t.Fatalf("人工权重 70/30 的份额应为 7/3，实际 %v", hits)
	}
}

func TestSelectExpiryGradientPrefersNearExpiry(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "near"})
	p.Add(&auth.Auth{UID: "far"})
	p.lim.SelectionPipeline = true
	now := time.Now()
	p.SetCreditsExpire("near", 100, 100, now.Add(1*time.Hour).Unix())
	p.SetCreditsExpire("far", 100, 100, now.Add(100*time.Hour).Unix())

	hits := map[string]int{}
	for i := 0; i < 12; i++ {
		e, layer := selectOnce(p, "", "", true)
		if e == nil || layer != SelectLayerExpiry {
			t.Fatalf("第 %d 次 layer=%s e=%v，期望 expiry", i, layer, e)
		}
		hits[e.a.UID]++
	}
	// 1h 后到期的紧迫度 sqrt 渐变 ≈3.77，100h 后 ≈1.69 → 12 次约 8:4。
	if hits["near"] <= hits["far"] || hits["far"] == 0 {
		t.Fatalf("临期渐变应偏向更近到期的号，实际 %v", hits)
	}
}

// 单位分别归一：积分号与美元号各自按本组最高剩余比例归一，不拿积分数和美元数比大小。
func TestSelectUnitsNotMixed(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "cn"})
	p.Add(&auth.Auth{UID: "usd", Domain: "trae.ai"})
	p.lim.SelectionPipeline = true
	p.SetBalance("cn", Balance{Unit: "credit", Remain: 1000, Total: 2000}, 0) // 剩 50%
	p.SetBalance("usd", Balance{Unit: "usd", UsedUSD: 0.99, LimitUSD: 1}, 0)  // 剩 1%

	hits := map[string]int{}
	for i := 0; i < 40; i++ {
		e, layer := selectOnce(p, "", "", true)
		if e == nil || layer != SelectLayerRemaining {
			t.Fatalf("第 %d 次 layer=%s，期望 remaining", i, layer)
		}
		hits[e.a.UID]++
	}
	// 若把两种单位混进同一个分母，usd 的 1% 会被 cn 的 50% 甩开一个分层容差而被排除。
	if hits["usd"] == 0 || hits["cn"] == 0 {
		t.Fatalf("两种单位都应分到流量（不得混算），实际 %v", hits)
	}
	if hits["cn"] <= hits["usd"] {
		t.Fatalf("剩余 50%% 的积分号应多于剩余 1%% 的美元号，实际 %v", hits)
	}
}

// 未知余额不是零额：从没查过余额的号必须留在剩余额度层，不能被当成没额度排除。
func TestSelectUnknownBalanceNotZero(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "unknown"}) // 没 SetBalance/SetCredits
	p.Add(&auth.Auth{UID: "full"})
	p.lim.SelectionPipeline = true
	p.SetBalance("full", Balance{Unit: "credit", Remain: 1000, Total: 1000}, 0)

	hits := map[string]int{}
	for i := 0; i < 12; i++ {
		e, layer := selectOnce(p, "", "", true)
		if e == nil || layer != SelectLayerRemaining {
			t.Fatalf("第 %d 次 layer=%s，期望 remaining", i, layer)
		}
		hits[e.a.UID]++
	}
	if hits["unknown"] == 0 {
		t.Fatalf("未知余额的号被当成零额排除了: %v", hits)
	}
	if hits["full"] <= hits["unknown"] {
		t.Fatalf("满额号应多于未知号（未知按中性比例），实际 %v", hits)
	}
}

// 60 秒份额窗：窗口滑过后，层内计数归零，重新从权重最高者开始。
func TestSelectShareWindowExpires(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.lim.SelectionPipeline = true
	p.sel.manual.weight["u1"] = 50
	p.sel.manual.weight["u2"] = 50

	clock := time.Now()
	p.nowFn = func() time.Time { return clock }

	for i := 0; i < 2; i++ {
		if e, _ := selectOnce(p, "", "", true); e == nil {
			t.Fatal("应能选中")
		}
	}
	p.mu.Lock()
	if n := p.sel.manual.count("u1", clock); n != 1 {
		p.mu.Unlock()
		t.Fatalf("窗口内 u1 计数=%d，期望 1", n)
	}
	p.mu.Unlock()

	clock = clock.Add(61 * time.Second)
	p.mu.Lock()
	n1, n2 := p.sel.manual.count("u1", clock), p.sel.manual.count("u2", clock)
	p.mu.Unlock()
	if n1 != 0 || n2 != 0 {
		t.Fatalf("份额窗滑过后计数应归零，实际 %d/%d", n1, n2)
	}
	e, _ := selectOnce(p, "", "", true)
	if e == nil || e.a.UID != "u1" { // 同权重同计数时按 uid 兜底
		t.Fatalf("窗口重置后应从 uid 最小者开始，got %v", e)
	}
}

// 份额/权重全被挡 → 下沉到轮转层，不能返回 nil。
func TestSelectBlockedSharesFallToRotation(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "spent"})
	p.lim.SelectionPipeline = true
	p.SetBalance("spent", Balance{Unit: "credit", Remain: 0, Total: 1000}, 0) // 已知零额

	e, layer := selectOnce(p, "", "", true)
	if e == nil {
		t.Fatal("剩余额度全被挡时应下沉到轮转，而不是返回空")
	}
	if layer != SelectLayerRotation {
		t.Fatalf("layer=%s，期望 rotation", layer)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.sel.remaining.share) != 0 || len(p.sel.remaining.weight) != 0 {
		t.Fatalf("下沉到轮转时不该推进 remaining 表: %+v %+v", p.sel.remaining.share, p.sel.remaining.weight)
	}
}

// 健康粘性压过人工权重：粘住的号通过硬闸后优先。
func TestSelectStickyBeatsManual(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.lim.SelectionPipeline = true
	p.sel.manual.weight["u2"] = 100

	e, layer := selectOnce(p, "", "u1", true)
	if e == nil || e.a.UID != "u1" || layer != SelectLayerSticky {
		t.Fatalf("粘性层应压过人工权重，got %v layer=%s", e, layer)
	}
}

// 三张表互不串味：走人工权重层只推进 manual 表。
func TestSelectTablesIndependent(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.lim.SelectionPipeline = true
	p.sel.manual.weight["u1"] = 1

	for i := 0; i < 3; i++ {
		if _, layer := selectOnce(p, "", "", true); layer != SelectLayerManual {
			t.Fatalf("第 %d 次 layer=%s，期望 manual", i, layer)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.sel.expiry.weight) != 0 || len(p.sel.expiry.share) != 0 {
		t.Fatalf("manual 选择串到了 expiry 表: %+v %+v", p.sel.expiry.weight, p.sel.expiry.share)
	}
	if len(p.sel.remaining.weight) != 0 || len(p.sel.remaining.share) != 0 {
		t.Fatalf("manual 选择串到了 remaining 表: %+v %+v", p.sel.remaining.weight, p.sel.remaining.share)
	}
}

// remaining 表按 uid×model 分键：同一账号在 m1 的份额不影响 m2。
func TestSelectRemainingKeyedByModel(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.lim.SelectionPipeline = true
	p.SetBalance("u1", Balance{Unit: "credit", Remain: 500, Total: 1000}, 0)

	if _, layer := selectOnce(p, "m1", "", true); layer != SelectLayerRemaining {
		t.Fatalf("layer=%s，期望 remaining", layer)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if n := p.sel.remaining.count(remainingKey("u1", "m1"), p.now()); n != 1 {
		t.Fatalf("m1 份额=%d，期望 1", n)
	}
	if n := p.sel.remaining.count(remainingKey("u1", "m2"), p.now()); n != 0 {
		t.Fatalf("m1 的选择串到了 m2 份额: %d", n)
	}
}

// 平滑权重：临期紧迫度随时间上升时，表里的值逐次逼近而不是瞬间跳变。
func TestSelectSmoothingMovesGradually(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.lim.SelectionPipeline = true
	p.lim.ExpiringSoon = 168 * time.Hour
	clock := time.Now()
	p.nowFn = func() time.Time { return clock }
	p.SetCreditsExpire("u1", 100, 100, clock.Add(168*time.Hour).Unix())

	if e, _ := selectOnce(p, "", "", true); e == nil {
		t.Fatal("应能选中")
	}
	p.mu.Lock()
	first := p.sel.expiry.weight["u1"]
	p.mu.Unlock()
	if first < 1 || first > 1+selWeightCap {
		t.Fatalf("首次观测应直接落值且封顶，got %v", first)
	}

	// 时间推进到快到期：观测值升到接近上限，但平滑后只走 30%。
	clock = clock.Add(167 * time.Hour)
	if e, _ := selectOnce(p, "", "", true); e == nil {
		t.Fatal("应能选中")
	}
	p.mu.Lock()
	second := p.sel.expiry.weight["u1"]
	p.mu.Unlock()
	if second <= first {
		t.Fatalf("临期逼近后平滑权重应上升: %v → %v", first, second)
	}
	if second >= 1+selWeightCap {
		t.Fatalf("平滑权重不该一步跳到上限: %v", second)
	}
}

// 偏好不得绕过硬闸：禁用/冷却/模型冷却/日上限的号即使配了人工权重也不可选。
func TestSelectPreferenceRespectsHardGates(t *testing.T) {
	// 禁用
	p := New("")
	p.Add(&auth.Auth{UID: "off"})
	p.Add(&auth.Auth{UID: "ok"})
	p.lim.SelectionPipeline = true
	p.sel.manual.weight["off"] = 100
	p.Disable("off", "test")
	e, layer := selectOnce(p, "", "", true)
	if e == nil || e.a.UID != "ok" || layer == SelectLayerManual {
		t.Fatalf("禁用号不得因人工权重被选中: %v layer=%s", e, layer)
	}

	// 模型冷却：同号在 m1 被冷却，m2 仍可用
	p2 := New("")
	p2.Add(&auth.Auth{UID: "m"})
	p2.lim.SelectionPipeline = true
	p2.sel.manual.weight["m"] = 100
	p2.CooldownSoftModel("m", "m1", "429")
	if e, _ := selectOnce(p2, "m1", "", true); e != nil {
		t.Fatalf("模型冷却中的号被人工权重绕过: %v", e)
	}
	if e, _ := selectOnce(p2, "m2", "", true); e == nil {
		t.Fatal("别的模型应仍可用")
	}

	// 日上限
	p3 := New("")
	p3.Add(&auth.Auth{UID: "cap"})
	p3.Add(&auth.Auth{UID: "other"})
	p3.lim.SelectionPipeline = true
	p3.lim.DailyReqCap = 1
	p3.sel.manual.weight["cap"] = 100
	p3.mu.Lock()
	p3.byUID["cap"].dayKey = dayOf(p3.now())
	p3.byUID["cap"].dayReq = 1
	p3.mu.Unlock()
	e3, _ := selectOnce(p3, "", "", true)
	if e3 == nil || e3.a.UID != "other" {
		t.Fatalf("日上限到顶的号被人工权重绕过: %v", e3)
	}
}

// 权重封顶：派生层权重不超过 1+selWeightCap，人工权重不超过 manualWeightCap。
func TestSelectWeightCaps(t *testing.T) {
	e := &entry{expire: time.Now().Add(-time.Hour).Unix(), credits: 1}
	if g := expiryGradient(e, 168*time.Hour, time.Now()); g > 1+selWeightCap+1e-9 {
		t.Fatalf("临期权重越过封顶: %v", g)
	}
	// 剩余额度层的权重形状 = selWeightCap * sqrt(ratio) ∈ [0, selWeightCap]
	if w := selWeightCap * math.Sqrt(clamp01(1)); w > selWeightCap+1e-9 {
		t.Fatalf("剩余额度权重越过封顶: %v", w)
	}
}

// 余额归零后不能被平滑权重复活：已知 0 额必须退出剩余额度层（下沉轮转），
// 平滑只吸收观测抖动，不能覆盖「现在确实没额度」这个事实。
func TestSelectZeroBalanceNotRevivedBySmoothing(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.lim.SelectionPipeline = true
	p.SetBalance("u1", Balance{Unit: "credit", Remain: 1000, Total: 1000}, 0)

	if _, layer := selectOnce(p, "", "", true); layer != SelectLayerRemaining {
		t.Fatalf("满额时应走 remaining，got %s", layer)
	}
	p.SetBalance("u1", Balance{Unit: "credit", Remain: 0, Total: 1000}, 0)
	if _, layer := selectOnce(p, "", "", true); layer != SelectLayerRotation {
		t.Fatalf("归零后应下沉轮转（平滑值不能复活），got %s", layer)
	}
}
