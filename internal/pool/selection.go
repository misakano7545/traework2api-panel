package pool

import (
	"math"
	"strings"
	"time"
)

// 方案 C：多级选号管线（2026-12-07）。
//
// 旧行为（Limits.SelectionPipeline=false，缺省）是「全候选集上一次加权随机」：
// 积分比例 + 闲置加成 + 快过期硬分桶。它有两个结构性问题：
//   - 只按余额分流量，不看「这个号最近 60 秒已经吃了多少」——突发并发会把权重最高的
//     号在极短时间里打爆（minPickGap 只挡同毫秒，挡不住 60 秒的持续偏斜）；
//   - 快过期是硬分桶：窗口内到期的号独占，但「还剩 167h」与「1h 后到期」待遇完全相同，
//     越逼近到期反而没有更优先。
//
// 管线把偏好拆成有序的层，每层只在**层内非空**时收窄候选，空层原样下沉：
//
//	L0 硬过滤    pickCandidatesLocked：禁用/暂停/冷却/模型冷却/日上限/地区/容量闸。
//	             偏好层只从这份候选集里做子集，永远拿不到被硬闸挡掉的号。
//	L1 健康粘性  会话粘住的号也在候选集里（= 它已通过全部硬闸）→ 直接用它。
//	L2 人工权重  manual[uid]：配了人工权重的号独占抽签，按权重归一化分流量。
//	L3 临期优先  expiry[uid]：窗口内到期的号独占，权重按「临期渐变」从 1 升到 1+cap。
//	L4 剩余额度  remaining[uid,model]：按**单位分别归一**后取最高一档，权重按剩余比例的
//	             平方根（开方压差）。未知余额不是零额：按中性比例参与，且永不因分层被排除。
//	L5 轮转      以上都空 → 回到旧加权随机抽签（drawLocked，含 minPickGap/LRU）。
//
// 三张表各自维护：
//   - smooth 权重：观测值的指数平滑（首次观测直接取观测值，不从 0 爬坡）；
//   - 60 秒份额窗：6 个 10 秒桶滚动计数「本层最近选中了谁几次」。
//
// 层内按 (窗口次数+1)/平滑权重 取最小者 = 最欠服务的号，长期份额收敛到权重比例；
// 权重全为 0 或全被窗口挡下时该层返回空 → 下沉到轮转层。
//
// 份额窗只统计**本层**做出的选择：粘性/轮转层的流量不进表，三张表互不串味。
const (
	// shareWindow 份额窗长度：只看最近 60 秒的层内选中分布。
	shareWindow = 60 * time.Second
	// shareBucket 份额窗分桶粒度：6 个桶滚动，避免逐请求遍历时间戳。
	shareBucket = 10 * time.Second
	// shareBuckets 桶数。
	shareBuckets = int(shareWindow / shareBucket)
	// selSmoothAlpha 平滑系数：新观测占 30%。
	selSmoothAlpha = 0.3
	// selWeightCap 派生层（临期/剩余额度）的权重上限：最多把权重抬到 1+selWeightCap。
	// 防止「余额是别人 100 倍」的号把其余号饿死。
	selWeightCap = 3.0
	// manualWeightCap 人工权重的单值上限：运维手滑写 1e9 也不至于把别人饿死。
	manualWeightCap = 100.0
	// selUnknownRemain 未知余额的中性剩余比例。未知 ≠ 零额：不排除，也不冒充满仓。
	selUnknownRemain = 0.5
	// selRemainTierGap 剩余额度分层的容差：同单位内差距小于该值不拆层。
	selRemainTierGap = 0.25
)

// SelectionLayer 选号管线实际生效的层（诊断/测试用）。
type SelectionLayer string

const (
	SelectLayerHard      SelectionLayer = "hard"
	SelectLayerSticky    SelectionLayer = "sticky"
	SelectLayerManual    SelectionLayer = "manual"
	SelectLayerExpiry    SelectionLayer = "expiry"
	SelectLayerRemaining SelectionLayer = "remaining"
	SelectLayerRotation  SelectionLayer = "rotation"
)

// shareRing 单个键的 60 秒分桶计数。环形 6 桶，写路径推进并清零越界桶；
// 读路径（Peek）只按 epoch 推导有效桶数，不修改任何状态。
type shareRing struct {
	buckets [shareBuckets]int
	idx     int
	epoch   time.Time // 当前桶起点（零值 = 还没记过）
}

func (r *shareRing) advance(now time.Time) {
	if r.epoch.IsZero() {
		r.epoch = now
		return
	}
	steps := int(now.Sub(r.epoch) / shareBucket)
	if steps <= 0 {
		return
	}
	if steps >= shareBuckets {
		r.buckets = [shareBuckets]int{}
		r.idx = 0
		r.epoch = now
		return
	}
	for i := 0; i < steps; i++ {
		r.idx = (r.idx + 1) % shareBuckets
		r.buckets[r.idx] = 0
	}
	r.epoch = r.epoch.Add(time.Duration(steps) * shareBucket)
}

// countAt 窗口内次数（只读）：按「距当前桶已过几个桶」丢掉最旧的桶。
// 边界的桶整桶丢弃（最多少数 10s），对 60s 公平窗足够。
func (r *shareRing) countAt(now time.Time) int {
	if r.epoch.IsZero() {
		return 0
	}
	steps := int(now.Sub(r.epoch) / shareBucket)
	if steps < 0 {
		return 0
	}
	if steps >= shareBuckets {
		return 0
	}
	n := 0
	for i := 0; i < shareBuckets-steps; i++ {
		n += r.buckets[(r.idx-i+shareBuckets)%shareBuckets]
	}
	return n
}

func (r *shareRing) note(now time.Time) {
	r.advance(now)
	r.buckets[r.idx]++
}

// selTable 一张独立的加权状态表：平滑权重 + 60 秒份额窗。
// 三张表（manual/expiry/remaining）各自一份实例，键空间不同，互不串味。
type selTable struct {
	weight map[string]float64
	share  map[string]*shareRing
}

func newSelTable() *selTable {
	return &selTable{weight: map[string]float64{}, share: map[string]*shareRing{}}
}

// value 取平滑权重；没观测过就用本次观测值（首次直接落值，不从 0 爬坡）。
func (t *selTable) value(key string, observed float64) float64 {
	if v, ok := t.weight[key]; ok {
		return v
	}
	return observed
}

func (t *selTable) observe(key string, observed float64) {
	old, ok := t.weight[key]
	if !ok {
		t.weight[key] = observed
		return
	}
	t.weight[key] = old + selSmoothAlpha*(observed-old)
}

func (t *selTable) count(key string, now time.Time) int {
	if r := t.share[key]; r != nil {
		return r.countAt(now)
	}
	return 0
}

func (t *selTable) notePick(key string, now time.Time) {
	r := t.share[key]
	if r == nil {
		r = &shareRing{}
		t.share[key] = r
	}
	r.note(now)
}

func (t *selTable) forget(key string) {
	delete(t.weight, key)
	delete(t.share, key)
}

// forgetPrefix 清掉某一前缀下的全部键（remaining 表按 uid+"\x00" 前缀清）。
func (t *selTable) forgetPrefix(prefix string) {
	for k := range t.weight {
		if strings.HasPrefix(k, prefix) {
			delete(t.weight, k)
		}
	}
	for k := range t.share {
		if strings.HasPrefix(k, prefix) {
			delete(t.share, k)
		}
	}
}

// forget 删号清表（三张表一起清；remaining 是 uid+model 复合键，按前缀清）。
func (s *selectionState) forget(uid string) {
	if s == nil {
		return
	}
	s.manual.forget(uid)
	s.expiry.forget(uid)
	s.remaining.forgetPrefix(uid + "\x00")
}

// selectionState 方案 C 的三张独立表（+ 一次性键清理计数）。
type selectionState struct {
	manual    *selTable
	expiry    *selTable
	remaining *selTable
}

func newSelectionState() *selectionState {
	return &selectionState{
		manual:    newSelTable(),
		expiry:    newSelTable(),
		remaining: newSelTable(),
	}
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// remainingKey 剩余额度表的键：账号 × 模型。模型为空（探询/无模型占用）时退化成账号键。
func remainingKey(uid, model string) string { return uid + "\x00" + model }

// unitOf 额度口径归一（空 = 国内积分）。USD 与积分永远不放进同一个归一化分母。
func unitOf(e *entry) string {
	if e.unit == "" {
		return "credit"
	}
	return e.unit
}

// remainRatio 该账号在**自有单位**内的剩余比例；ok=false 表示未知（不是零额）。
//
// 三种情况分开：
//   - 美元号：limitUSD>0 才有分母；没有分母 = 未知。
//   - 积分号：creditsTotal>0 用真实比例；只有余额没有分母（老路径 SetCredits）= 满额；
//     credits 与 creditsTotal 都是 0 = 从没查过余额 → 未知。
//
// 后者是「未知余额不能当零额排除」的关键：新号/没刷新过余额的号不能被当成没额度。
func remainRatio(e *entry) (float64, bool) {
	if e.unit == "usd" {
		if e.limitUSD > 0 {
			return clamp01((e.limitUSD - e.usedUSD) / e.limitUSD), true
		}
		return selUnknownRemain, false
	}
	if e.creditsTotal > 0 {
		return clamp01(float64(e.credits) / float64(e.creditsTotal)), true
	}
	if e.credits > 0 {
		return 1, true
	}
	return selUnknownRemain, false
}

// expiringAmount 该账号在 expire 那天是否真有可花的额度。
// 旧实现只认 credits>0，把美元号（credits 恒 0）与「有到期批次但总额未回填」的号漏掉了。
func expiringAmount(e *entry) bool {
	if e.expire <= 0 {
		return false
	}
	if e.expireCredits > 0 || e.credits > 0 {
		return true
	}
	return e.unit == "usd" && e.limitUSD > e.usedUSD
}

// expiryGradient 临期渐变：窗口边缘 = 1，越接近到期越高，封顶 1+selWeightCap。
//
// 形状用 sqrt(剩余/窗口) 而不是线性：线性下「还剩 6 天」（168h 窗口）已经走到 86%
// 紧迫度，「还剩 1 天」才 99%，两者拉不开差距；sqrt 把陡升压到最后几小时。
func expiryGradient(e *entry, window time.Duration, now time.Time) float64 {
	if window <= 0 || e.expire <= 0 {
		return 1
	}
	left := time.Unix(e.expire, 0).Sub(now)
	if left < 0 {
		left = 0
	}
	if left >= window {
		return 1
	}
	frac := math.Sqrt(float64(left) / float64(window))
	return 1 + selWeightCap*(1-frac)
}

// manualTier 人工权重层：只保留表里配了权重的号（权重 > 0）。一个都没配 → 空层 → 下沉。
// 配了权重的号被硬闸挡掉时它们根本不在候选集里，本层自然让位给普通号。
func manualTier(t *selTable, cands []*entry) []*entry {
	var out []*entry
	for _, e := range cands {
		if t.value(e.a.UID, 0) > 0 {
			out = append(out, e)
		}
	}
	return out
}

// expiringTier 临期层：只保留「有可花额度、且到期时间落在 ExpiringSoon 窗口内」的号。
func (p *Pool) expiringTier(cands []*entry, now time.Time) []*entry {
	if p.lim.ExpiringSoon <= 0 {
		return nil
	}
	var out []*entry
	for _, e := range cands {
		if !expiringAmount(e) {
			continue
		}
		if time.Unix(e.expire, 0).Sub(now) <= p.lim.ExpiringSoon {
			out = append(out, e)
		}
	}
	return out
}

// remainingTier 剩余额度层：**按单位分组**各自取最高一档（USD 与积分不混算），
// 同单位内差距小于 selRemainTierGap 不拆层。未知余额的号一律保留（不能按零额排除）。
func remainingTier(cands []*entry) []*entry {
	best := map[string]float64{}
	for _, e := range cands {
		if r, ok := remainRatio(e); ok {
			if r > best[unitOf(e)] {
				best[unitOf(e)] = r
			}
		}
	}
	out := make([]*entry, 0, len(cands))
	for _, e := range cands {
		r, ok := remainRatio(e)
		if !ok || r >= best[unitOf(e)]-selRemainTierGap {
			out = append(out, e)
		}
	}
	return out
}

// pickLayerLocked 层内挑「最欠服务」的号（调用方持 p.mu）：
//
//	score = (窗口内次数 + 1) / 平滑权重      —— 取最小
//
// 目标份额 target = 窗口总次数 × weight/Σweight；某号次数已比目标多 1 次以上就挡掉，
// 全部候选都被挡（或权重全 0）时返回 nil，调用方下沉到下一层。
//
// advance=false（Peek）只算不推进：不写平滑权重、不记份额窗。
func pickLayerLocked(t *selTable, layer []*entry, keyOf func(*entry) string, weightOf func(*entry) float64, capW float64, now time.Time, advance bool) *entry {
	if len(layer) == 0 {
		return nil
	}
	weights := make([]float64, len(layer))
	counts := make([]int, len(layer))
	var totalW float64
	var totalC int
	for i, e := range layer {
		k := keyOf(e)
		raw := weightOf(e)
		// 用**表里的平滑权重**分配，本次观测只作为新键的初值：临期渐变与
		// 剩余比例都是会跳变的观测（余额一次性回填、窗口边界跨越），直接拿
		// 原始值分配会让一次抖动就把整池流量掰过去。observe 在选中后写回。
		w := t.value(k, raw)
		if raw <= 0 {
			// 已知无额度（剩余比例为 0）或权重被清零：平滑值不能把它复活。
			// 平滑只用于「观测值抖动」，不能覆盖「这个号现在确实没额度」。
			w = 0
		}
		if w < 0 {
			w = 0
		}
		if capW > 0 && w > capW {
			w = capW // 权重封顶
		}
		weights[i] = w
		counts[i] = t.count(k, now)
		totalW += w
		totalC += counts[i]
	}
	if totalW <= 0 {
		return nil // 权重全 0 → 本层不可用
	}
	best := -1
	bestScore := 0.0
	bestUID := ""
	for i, e := range layer {
		if weights[i] <= 0 {
			continue
		}
		target := float64(totalC) * weights[i] / totalW
		if float64(counts[i]) >= target+1 {
			continue // 已超配：本层挡掉
		}
		score := float64(counts[i]+1) / weights[i]
		if best < 0 || score < bestScore-1e-12 ||
			(math.Abs(score-bestScore) <= 1e-12 && e.a.UID < bestUID) {
			best, bestScore, bestUID = i, score, e.a.UID
		}
	}
	if best < 0 {
		return nil // 全被份额窗挡下 → 下沉
	}
	e := layer[best]
	if advance {
		k := keyOf(e)
		t.observe(k, weightOf(e))
		t.notePick(k, now)
	}
	return e
}

// selectLocked 方案 C 选号管线（调用方持 p.mu；cands 已过硬过滤与容量闸）。
//
// sticky 只在这里做「健康粘性」判断：调用方负责保证 sticky 若不在 cands 里，
// 代表它被硬闸挡下（StickyDropped）。本函数绝不把 cands 之外的号放进来。
func (p *Pool) selectLocked(cands []*entry, now time.Time, model, sticky string, advance bool) (*entry, SelectionLayer) {
	if len(cands) == 0 {
		return nil, SelectLayerHard
	}
	sel := p.sel
	if sel == nil {
		// 零值 Pool（内嵌测试/极端构造）：没有三张表 → 退旧抽签，绝不凭空放号。
		return p.drawLocked(cands, now), SelectLayerRotation
	}
	// L1 健康粘性：粘住的号在候选集里 = 已通过全部硬闸 + 容量闸。
	if sticky != "" {
		for _, e := range cands {
			if e.a.UID == sticky {
				return e, SelectLayerSticky
			}
		}
	}
	// L2 人工权重
	if layer := manualTier(sel.manual, cands); len(layer) > 0 {
		if e := pickLayerLocked(sel.manual, layer,
			func(e *entry) string { return e.a.UID },
			func(e *entry) float64 { return sel.manual.value(e.a.UID, 0) },
			manualWeightCap, now, advance); e != nil {
			return e, SelectLayerManual
		}
	}
	// L3 临期优先（渐变权重）
	if layer := p.expiringTier(cands, now); len(layer) > 0 {
		if e := pickLayerLocked(sel.expiry, layer,
			func(e *entry) string { return e.a.UID },
			func(e *entry) float64 { return expiryGradient(e, p.lim.ExpiringSoon, now) },
			1+selWeightCap, now, advance); e != nil {
			return e, SelectLayerExpiry
		}
	}
	// L4 剩余额度（单位分别归一 + 开方压差）
	if layer := remainingTier(cands); len(layer) > 0 {
		if e := pickLayerLocked(sel.remaining, layer,
			func(e *entry) string { return remainingKey(e.a.UID, model) },
			func(e *entry) float64 {
				r, _ := remainRatio(e)
				return selWeightCap * math.Sqrt(clamp01(r))
			},
			selWeightCap, now, advance); e != nil {
			return e, SelectLayerRemaining
		}
	}
	// L5 轮转：旧加权随机抽签（minPickGap / LRU 兜底都在里面）。
	if e := p.drawLocked(cands, now); e != nil {
		return e, SelectLayerRotation
	}
	return nil, SelectLayerHard
}
