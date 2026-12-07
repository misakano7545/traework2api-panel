package pool

import "sort"

// Balance 账号间请求量均衡度指标（只读纯计算，不碰池状态）。
//
// 为什么需要它（2026-12-07 实测）：18 个号 12651 次请求，光看"总共发了多少"
// 完全看不出分布是否健康。实测 Gini 0.4318 / 峰均比 3.85x / Top1 占 21.4%，
// 说明调度明显偏心——但在此之前面板上没有任何一个数字能暴露这件事。
//
// 三个指标各回答一个问题：
//   - Gini：整体不均程度（0=完全均匀，1=全压一个号）
//   - PeakRatio：最忙的号是平均的几倍（运维直觉更好懂）
//   - TopShare：最忙的号吃掉多少份额（大池子里最敏感）
//
// 只统计 Requests>0 的账号：把 0 请求的号算进分母会人为压低 Gini，
// 掩盖"有几个号根本没被用到"这个更严重的问题——那件事由 ActiveRatio 表达。
type Fairness struct {
	Accounts    int     `json:"accounts"`     // 参与统计的账号数（Requests>0）
	Total       int64   `json:"total"`        // 总请求数
	Gini        float64 `json:"gini"`         // 0..1
	PeakRatio   float64 `json:"peak_ratio"`   // 最大/平均
	TopShare    float64 `json:"top_share"`    // 最大/总量
	ActiveRatio float64 `json:"active_ratio"` // 有请求的账号 / 全部账号
	Max         int64   `json:"max"`
	Min         int64   `json:"min"`
	Mean        float64 `json:"mean"`
}

// ComputeFairness 计算均衡指标。counts 是每个账号的请求数（顺序无关）。
//
// 边界：空输入或总量为 0 时返回零值（前端据此显示「—」，不能显示 0 均衡——
// 那是"很均衡"的假信号）。
func ComputeFairness(counts []int64) Fairness {
	var b Fairness
	b.Accounts = len(counts)
	if len(counts) == 0 {
		return b
	}
	sorted := make([]int64, len(counts))
	copy(sorted, counts)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })

	active := 0
	var sum int64
	for _, c := range sorted {
		if c > 0 {
			active++
			sum += c
		}
	}
	b.Total = sum
	b.ActiveRatio = float64(active) / float64(len(sorted))
	if sum <= 0 || active == 0 {
		return b
	}
	b.Max = sorted[len(sorted)-1]
	b.Min = 0
	for _, c := range sorted {
		if c > 0 {
			b.Min = c
			break
		}
	}
	b.Mean = float64(sum) / float64(active)
	b.PeakRatio = float64(b.Max) / b.Mean
	b.TopShare = float64(b.Max) / float64(sum)

	// Gini 只在活跃账号上算：n 个值、升序，标准式
	//   G = (2*Σ(i*x_i) - (n+1)*Σx_i) / (n*Σx_i)，i 从 1 开始。
	n := int64(active)
	var weighted int64
	idx := int64(0)
	for _, c := range sorted {
		if c <= 0 {
			continue
		}
		idx++
		weighted += idx * c
	}
	b.Gini = float64(2*weighted-(n+1)*sum) / float64(n*sum)
	if b.Gini < 0 {
		b.Gini = 0
	}
	return b
}
