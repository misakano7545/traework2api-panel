package pool

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"traework2api/internal/auth"
)

// sidecarAccountOfLegacy 是「逐 uid 调 sidecarAccountOf」的老实现，只用于等价性对照。
// 它内部走 selectionSidecarOf(uid)：对每个 uid 扫一遍 remaining 的全部键（O(n²m)）。
func (p *Pool) sidecarAccountOfLegacy(uid string, e *entry) stateSidecarAccount {
	return p.sidecarAccountOfLocked(uid, e, map[string]*stateSidecarSelection{uid: p.selectionSidecarOf(uid)})
}

// buildSidecarLegacy 逐 uid 构造（老路径），用于与单遍分组做逐字节对照。
func (p *Pool) buildSidecarLegacy() map[string]stateSidecarAccount {
	out := map[string]stateSidecarAccount{}
	for uid, e := range p.byUID {
		if s := p.sidecarAccountOfLegacy(uid, e); !s.isEmpty() {
			out[uid] = s
		}
	}
	return out
}

// TestSidecarBatchGroupingMatchesLegacy 单遍分组必须与「逐 uid 全表扫」产出完全一致。
//
// 这是 P2-6 重构的正确性判据：性能优化不能改语义。特别覆盖**空模型键**
// （显式取号/健康检查没有模型维度，键是 "uid\x00"）——它曾经在单遍版本里被漏掉，
// 表现是「重启后 remaining 权重凭空消失」。
func TestSidecarBatchGroupingMatchesLegacy(t *testing.T) {
	const nAcc, nModel = 300, 10
	p := New("")
	p.SetSelectionPipeline(true)
	now := time.Now()
	for i := 0; i < nAcc; i++ {
		uid := fmt.Sprintf("u%03d", i)
		p.Add(&auth.Auth{UID: uid})
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := 0; i < nAcc; i++ {
		uid := fmt.Sprintf("u%03d", i)
		// manual / expiry 各留一部分，remaining 每个号 10 个模型 + 1 个空模型键。
		if i%3 == 0 {
			p.sel.manual.weight[uid] = 1.5
			p.sel.manual.notePick(uid, now)
		}
		if i%4 == 0 {
			p.sel.expiry.observe(uid, 1.8)
		}
		for m := 0; m < nModel; m++ {
			k := remainingKey(uid, fmt.Sprintf("model-%d", m))
			p.sel.remaining.observe(k, 2.0)
			p.sel.remaining.notePick(k, now)
		}
		if i%5 == 0 {
			empty := remainingKey(uid, "")
			p.sel.remaining.observe(empty, 1.4)
			p.sel.remaining.notePick(empty, now)
		}
	}

	startA := time.Now()
	want := p.buildSidecarLegacy()
	dA := time.Since(startA)

	selByUID := p.selectionSidecarByUIDLocked()
	startB := time.Now()
	got := map[string]stateSidecarAccount{}
	for uid, e := range p.byUID {
		if sc := p.sidecarAccountOfLocked(uid, e, selByUID); !sc.isEmpty() {
			got[uid] = cloneSidecarAccount(sc)
		}
	}
	dB := time.Since(startB)

	if len(want) != len(got) {
		t.Fatalf("条目数不一致：legacy=%d batch=%d", len(want), len(got))
	}
	for uid, w := range want {
		g, ok := got[uid]
		if !ok {
			t.Fatalf("%s 在单遍分组里丢了", uid)
		}
		if !reflect.DeepEqual(w, g) {
			t.Fatalf("%s 内容不一致：\nlegacy=%+v\nbatch =%+v", uid, w, g)
		}
	}
	// 空模型键必须被保留（曾经漏过）。
	if sel := got["u000"].Selection; sel == nil || sel.Remaining[""] == nil {
		t.Fatalf("空模型键丢失：%+v", got["u000"].Selection)
	}
	t.Logf("规模 %d 号 × %d 模型：legacy %0.2fms → 单遍 %0.2fms（%.1fx）",
		nAcc, nModel, float64(dA.Microseconds())/1000, float64(dB.Microseconds())/1000,
		float64(dA)/float64(dB))
}
