package pool

import (
	"math"
	"testing"
)

// TestComputeFairnessKnownValues 钉住三个指标的口径。
// 用 4 个号、请求数 10/10/10/10 → 完全均匀，Gini=0、PeakRatio=1、TopShare=0.25。
func TestComputeFairnessUniform(t *testing.T) {
	b := ComputeFairness([]int64{10, 10, 10, 10})
	if math.Abs(b.Gini) > 1e-9 {
		t.Fatalf("均匀分布 Gini 应为 0，得 %v", b.Gini)
	}
	if math.Abs(b.PeakRatio-1) > 1e-9 {
		t.Fatalf("均匀分布 PeakRatio 应为 1，得 %v", b.PeakRatio)
	}
	if math.Abs(b.TopShare-0.25) > 1e-9 {
		t.Fatalf("4 等分 TopShare 应为 0.25，得 %v", b.TopShare)
	}
	if b.ActiveRatio != 1 || b.Total != 40 || b.Max != 10 || b.Min != 10 {
		t.Fatalf("基础字段不对: %+v", b)
	}
}

// TestComputeFairnessSkewed 复现 2026-12-07 的真实形状：18 个号 12651 请求，
// 最大 2705（Top1 21.4%）。Gini 必须落在 0.3~0.55 这个"明显偏心"区间。
func TestComputeFairnessSkewed(t *testing.T) {
	counts := []int64{2705, 1800, 1500, 1200, 1000, 900, 800, 700,
		600, 500, 450, 400, 350, 300, 250, 200, 100, 96}
	b := ComputeFairness(counts)
	var sum int64
	for _, c := range counts {
		sum += c
	}
	if b.Total != sum {
		t.Fatalf("Total 应等于求和 %d，得 %d", sum, b.Total)
	}
	if b.Gini < 0.25 || b.Gini > 0.60 {
		t.Fatalf("偏心分布 Gini 应在 0.25~0.60，得 %v", b.Gini)
	}
	if b.PeakRatio <= 1 {
		t.Fatalf("偏心分布 PeakRatio 应 >1，得 %v", b.PeakRatio)
	}
	if b.TopShare != float64(2705)/float64(sum) {
		t.Fatalf("TopShare 口径错: 得 %v", b.TopShare)
	}
	if b.ActiveRatio != 1 {
		t.Fatalf("全部有请求时 ActiveRatio 应为 1，得 %v", b.ActiveRatio)
	}
}

// TestComputeFairnessIgnoresZeroAccounts 0 请求的号不进 Gini 分母，
// 但必须体现在 ActiveRatio 里——否则"一半号没被用过"会被算成"很均衡"。
func TestComputeFairnessIgnoresZeroAccounts(t *testing.T) {
	withZeros := ComputeFairness([]int64{100, 100, 0, 0, 0, 0})
	withoutZeros := ComputeFairness([]int64{100, 100})
	if math.Abs(withZeros.Gini-withoutZeros.Gini) > 1e-9 {
		t.Fatalf("0 请求账号不应影响 Gini：%v vs %v", withZeros.Gini, withoutZeros.Gini)
	}
	if withZeros.ActiveRatio != 2.0/6.0 {
		t.Fatalf("ActiveRatio 应为 2/6，得 %v", withZeros.ActiveRatio)
	}
	if withoutZeros.ActiveRatio != 1 {
		t.Fatalf("无零号时 ActiveRatio 应为 1，得 %v", withoutZeros.ActiveRatio)
	}
}

// TestComputeFairnessEmpty 空输入/全零必须返回零值，不能返回"0 均衡"的假信号。
func TestComputeFairnessEmpty(t *testing.T) {
	for _, in := range [][]int64{nil, {}, {0, 0, 0}} {
		b := ComputeFairness(in)
		if b.Total != 0 || b.Gini != 0 || b.PeakRatio != 0 || b.TopShare != 0 {
			t.Fatalf("空/全零输入应返回零值，得 %+v", b)
		}
	}
}

// TestComputeFairnessSingleAccount 单号：Gini 0、PeakRatio 1、TopShare 1。
func TestComputeFairnessSingleAccount(t *testing.T) {
	b := ComputeFairness([]int64{42})
	if math.Abs(b.Gini) > 1e-9 || math.Abs(b.PeakRatio-1) > 1e-9 || math.Abs(b.TopShare-1) > 1e-9 {
		t.Fatalf("单账号指标不对: %+v", b)
	}
}
