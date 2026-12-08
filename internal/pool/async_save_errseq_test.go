package pool

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"traework2api/internal/auth"
)

// P1（复核）：**过期快照写盘成功不能清掉「更新快照写失败」的错误**。
//
// 时序（真实运维动作，非人为构造）：
//  1. 慢盘下 writer 正在写快照 S0；
//  2. 期间又产生快照 S_old（含 u1），因 writer 忙 → 只进 pending 槽位；
//  3. 此刻执行 Remove(u1)：它要「返回即已落盘」，于是走同步队列 S_new（不含 u1）。
//     慢盘注入让这次写失败 → 错误被记录，errSeq=S_new.seq；
//  4. writer 接着把 pending 里的 S_old 写成功 —— 但 S_old 比失败点更旧，
//     磁盘上 u1 又回来了，此时**绝不能**清错。
//
// 老实现无条件 record(nil) 清错 → 面板 healthy=true 而盘上留着已删账号（假绿）。

type markerHook struct {
	delay time.Duration
	// marker 非空时：写入内容不含该标记 → 判定为「失败」（模拟这一类写入失败）。
	marker []byte
	n      atomic.Int64
	ok     atomic.Int64
}

func (h *markerHook) hook(path string, raw []byte) error {
	h.n.Add(1)
	if h.delay > 0 {
		time.Sleep(h.delay)
	}
	if len(h.marker) > 0 && !bytes.Contains(raw, h.marker) {
		return errors.New("模拟磁盘写失败（内容不含 u1）")
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return err
	}
	h.ok.Add(1)
	return nil
}

func TestAsyncSaveStaleSuccessKeepsError(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	h := &markerHook{delay: 150 * time.Millisecond}

	p := New(fp)
	p.writeHook = h.hook
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at-u1"})
	p.Add(&auth.Auth{UID: "u2", AccessToken: "at-u2"})
	p.SetCredits("u1", 100)
	p.SetCredits("u2", 100)
	p.SetSelectionPipeline(true) // 取号会推进选号表 → 触发落盘
	// sidecar 要有内容才测得到「盘上留着 u1」：人工权重只存 sidecar。
	if _, err := p.SetManualWeight("u1", 1.5); err != nil {
		t.Fatalf("SetManualWeight(u1): %v", err)
	}
	if _, err := p.SetManualWeight("u2", 2.5); err != nil {
		t.Fatalf("SetManualWeight(u2): %v", err)
	}

	p.SetAsyncStateSave(true)
	t.Cleanup(func() { _ = p.Close() })

	// 1) 让 writer 忙起来（S0）：等它真的进入写盘状态。
	forcePersistNextPick(p)
	if a := p.Pick(); a == nil {
		t.Fatal("应有可选中账号")
	} else {
		p.Release(a.UID)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !p.StateSaveErrorStatus().Writing {
		time.Sleep(2 * time.Millisecond)
	}
	if !p.StateSaveErrorStatus().Writing {
		t.Fatal("writer 没有进入写盘状态（前提不成立）")
	}

	// 2) writer 忙的时候再产一份快照：它只能进 pending 槽位（seq 比 S0 新）。
	forcePersistNextPick(p)
	if a := p.Pick(); a == nil {
		t.Fatal("应有可选中账号")
	} else {
		p.Release(a.UID)
	}
	seqOld := curSaveSeq(p)

	// 3) 现在让「不含 u1 的写入」失败，并删号（同步写盘 → 会进 syncQ 并被 writer 优先处理）。
	h.marker = []byte(`"u1"`)
	if _, ok, err := p.Remove("u1"); !ok {
		t.Fatal("Remove 应找到 u1")
	} else if err == nil {
		t.Fatal("盘已坏，删号的同步落盘必须报错（否则调用方以为已落盘）")
	}

	// 4) 等 writer 排空：它会把 pending 里的 S_old 写成功（S_old 比失败点旧）。
	waitIdle(t, p, 10*time.Second)

	st := p.StateSaveErrorStatus()
	if st.Error == "" {
		t.Fatalf("旧快照（seq=%d）写成功把错误清掉了 → 假绿；当前 %+v", seqOld, st)
	}
	if st.Healthy {
		t.Fatalf("Healthy 应为 false（磁盘仍是失败前内容）: %+v", st)
	}
	if st.SavedSeq >= st.ErrSeq {
		t.Fatalf("前提不成立：应仍落后于失败点 saved=%d err=%d", st.SavedSeq, st.ErrSeq)
	}
	if !st.CatchingUp {
		t.Fatalf("应标 catching_up（写有成功但还没追平失败点）: %+v", st)
	}

	// 盘上确实还留着已删的 u1（这正是「不能清错」的原因）。
	raw, err := os.ReadFile(SidecarPath(fp))
	if err != nil {
		t.Fatalf("读 sidecar: %v", err)
	}
	if !bytes.Contains(raw, []byte(`"u1"`)) {
		t.Fatalf("前提不成立：旧快照应已把 u1 写回 sidecar:\n%s", raw)
	}

	// 5) 修好盘之后再产生一份**更新**的快照：这次成功必须转绿（证明不是永久红）。
	h.marker = nil
	forcePersistNextPick(p)
	if a := p.Pick(); a == nil {
		t.Fatal("删号后仍应有 u2 可选")
	} else {
		p.Release(a.UID)
	}
	waitIdle(t, p, 10*time.Second)

	st = p.StateSaveErrorStatus()
	if st.Error != "" {
		t.Fatalf("seq 追平失败点后的成功写盘应清错，否则就是永久红: %+v", st)
	}
	if !st.Healthy || st.CatchingUp {
		t.Fatalf("应转绿且不再 catching_up: %+v", st)
	}
	if st.SavedSeq < st.ErrSeq {
		t.Fatalf("saved_seq 应已追平/越过失败点: %+v", st)
	}
	// 磁盘也该被纠正（u1 不再出现）。
	raw, err = os.ReadFile(SidecarPath(fp))
	if err != nil {
		t.Fatalf("读 sidecar: %v", err)
	}
	if bytes.Contains(raw, []byte(`"u1"`)) {
		t.Fatalf("追平后 sidecar 仍残留 u1:\n%s", raw)
	}
}

// TestAsyncSaveErrorStatusEdgeCases 派生位的枚举：无错误 / 纯失败 / 正在追平。
func TestAsyncSaveErrorStatusEdgeCases(t *testing.T) {
	mk := func(errStr string, saved, errSeq, memSeq uint64) StateSaveErrorStatus {
		st := StateSaveErrorStatus{Error: errStr, SavedSeq: saved, ErrSeq: errSeq}
		st.fillDerived(memSeq)
		return st
	}
	if st := mk("", 5, 0, 5); !st.Healthy || st.CatchingUp || st.Lagging {
		t.Fatalf("无错误且已追平内存应健康: %+v", st)
	}
	if st := mk("boom", 3, 7, 7); st.Healthy || !st.CatchingUp {
		t.Fatalf("写失败且未追平 → 不健康 + catching_up: %+v", st)
	}
	if st := mk("boom", 7, 7, 7); st.Healthy || st.CatchingUp || st.Lagging {
		t.Fatalf("已追平但错误未清（不该发生）: %+v", st)
	}
	if st := mk("boom", 3, 7, 9); !st.Lagging {
		t.Fatalf("落后于内存应标 lagging: %+v", st)
	}
}
