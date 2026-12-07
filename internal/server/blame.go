package server

import (
	"log"
	"sort"
	"strconv"
	"strings"

	"traework2api/internal/pool"
)

// 延迟归因（deferred blame，方案 B 第一段）。
//
// 旧策略是「一试即罚」：某个号这一次回了 5xx，就立刻给它记一笔熔断计数。
// 但一次失败既可能是这个号真的坏了，也可能只是这次请求撞上了上游的瞬态抖动——
// 后者罚下去只会把好号推向熔断，等换到下一个号才发现请求本来就能成功。
//
// 新策略把「失败」与「定罪」拆开：
//   - 失败发生时只记进**本请求**的账本（blameLedger），不动账号状态；
//   - 同一出口（uid）× 同一模型换号后**完整成功**，才一次性结算——成功的那条从账本里
//     划掉，其余失败才真正落账；
//   - 换号耗尽 / 客户端取消 / 单号池没有第二选择 → 丢弃账本（只留日志明细），
//     因为「没有反例」不足以证明是哪个号坏了。
//
// 账本是请求内的局部变量，绝不跨请求共享；结算由 pool 在 p.mu 内一次完成。
// 429/401/1005 不走这条路（模型窗口 / 账号失效 / 权益各有独立语义）。

// blameItem 一条合并后的归因：同 (uid, model, 族) 的多次失败合并成一笔。
type blameItem struct {
	uid    string
	model  string
	fam    pool.BlameFamily
	count  int
	seq    uint64 // 记账序号：结算时用它隔离「迟到的结果」
	reason string
}

// blameLedger 一次请求内的失败账本。零值可用。
type blameLedger struct {
	items []blameItem
	seq   uint64
}

// record 记一次可延迟的失败。重复的 (uid, model, 族) 合并计数。
func (l *blameLedger) record(uid, model string, fam pool.BlameFamily, reason string) {
	if l == nil {
		return
	}
	l.seq++
	for i := range l.items {
		it := &l.items[i]
		if it.uid == uid && it.model == model && it.fam == fam {
			it.count++
			it.seq = l.seq
			it.reason = reason
			return
		}
	}
	l.items = append(l.items, blameItem{
		uid: uid, model: model, fam: fam, count: 1, seq: l.seq, reason: reason,
	})
}

// settle 结算：以**当前序号**为界。
//
//   - 与成功出口同 (uid, model) 的条目直接划掉（它就是被换掉的那个号，且模型相同，
//     说明这次失败确实是它的问题——成功证明了请求本身没问题）；
//   - 其余同模型条目按 (uid, 族) 聚合成 pool.Blame，交给 pool 一次落账；
//   - **其它模型**的条目留在账本里：一次跨模型成功不能给另一个模型上的失败定罪
//     （那也是「没有反例」），请求结束时随 discard 一并只留明细；
//   - 序号大于本次快照的条目**留在账本里**（迟到的结果不参与这次结算）。
//
// 返回待落账的归因；调用方负责调用 pool.SettleBlames。
func (l *blameLedger) settle(uid, model string) []pool.Blame {
	if l == nil {
		return nil
	}
	return l.settleAt(uid, model, l.seq)
}

// settleAt 同 settle，但显式指定结算边界序号（测试与「迟到结果」隔离用）。
func (l *blameLedger) settleAt(uid, model string, upto uint64) []pool.Blame {
	if l == nil || len(l.items) == 0 {
		return nil
	}
	kept := make([]blameItem, 0, len(l.items))
	byKey := map[string]*pool.Blame{}
	order := make([]string, 0, len(l.items))
	for _, it := range l.items {
		if it.seq > upto || it.model != model {
			kept = append(kept, it) // 迟到的结果 / 别的模型：不参与这次结算
			continue
		}
		if it.uid == uid {
			continue // 成功出口自己：划掉
		}
		key := it.uid + "\x00" + it.fam.String()
		b, ok := byKey[key]
		if !ok {
			b = &pool.Blame{UID: it.uid, Model: it.model, Family: it.fam, Reason: it.reason}
			byKey[key] = b
			order = append(order, key)
		}
		b.Count += it.count
		if it.reason != "" && !strings.Contains(b.Reason, it.reason) {
			b.Reason = strings.TrimSpace(b.Reason + ";" + it.reason)
		}
	}
	l.items = kept
	out := make([]pool.Blame, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UID != out[j].UID {
			return out[i].UID < out[j].UID
		}
		return out[i].Family < out[j].Family
	})
	return out
}

// takeAll 取出全部条目（请求结束丢弃用；不罚号）。
func (l *blameLedger) takeAll() []blameItem {
	if l == nil || len(l.items) == 0 {
		return nil
	}
	out := l.items
	l.items = nil
	return out
}

// pending 账本里还剩多少条（诊断/测试用）。
func (l *blameLedger) pending() int {
	if l == nil {
		return 0
	}
	n := 0
	for _, it := range l.items {
		n += it.count
	}
	return n
}

// settleBlame 成功点调用：把「成功出口」以外的归因一次性落账。
//
// 这是整个延迟归因唯一的落账入口——只有走到这里才真正罚号。
func (h *Handler) settleBlame(bl *blameLedger, uid, model string, tr *reqTrace) {
	if bl == nil || h.cfg.Pool == nil {
		return
	}
	items := bl.settle(uid, model)
	if len(items) == 0 {
		return
	}
	n := h.cfg.Pool.SettleBlames(items)
	if n > 0 {
		log.Printf("[blame] settle after %s/%s success: %d account(s) penalized (request=%s)",
			uid, model, n, traceID(tr))
	}
}

// discardBlames 兜底：请求结束时账本里还有东西（换号耗尽 / 取消 / 单号池），
// 按约定**不罚号**，但把明细写进日志——否则「为什么这个号一直报错却没人管」无从查起。
func (h *Handler) discardBlames(bl *blameLedger, tr *reqTrace) {
	if bl == nil {
		return
	}
	items := bl.takeAll()
	if len(items) == 0 {
		return
	}
	parts := make([]string, 0, len(items))
	for _, it := range items {
		parts = append(parts, it.uid+"/"+it.model+" "+it.fam.String()+" x"+strconv.Itoa(it.count)+" ("+it.reason+")")
	}
	log.Printf("WARN: [blame] discard (no proven culprit) request=%s: %s",
		traceID(tr), strings.Join(parts, ", "))
}

// traceID 取请求追踪 ID（可能没有 trace，返回 "-"）。
func traceID(tr *reqTrace) string {
	if tr == nil || tr.ID == "" {
		return "-"
	}
	return tr.ID
}

