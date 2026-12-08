package pool

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"traework2api/internal/auth"
)

// Close 不得吞掉关闭路径的写盘错误（2026-12-08 P1 复核）。
//
// 事故：Close 调 SetAsyncStateSave(false) 后**无条件 return nil**。而关闭路径里
// 「终态写」（把最后一次成功写之后的变更补上）恰恰是最关键的一次写——它失败时
// 磁盘就停在旧状态，进程退出后没人知道，下次启动读到的还是旧值。旧实现只打日志，
// 调用方（main 的 defer p.Close()）拿到的永远是 nil。
//
// 修复后：内部 setAsyncStateSave 返回 error（公开签名不变），Close 直接透传。
// 这里钉住四件事：
//  1. 终态写失败 → Close 返回非 nil，且错误里带状态文件名（运维要知道是哪个文件）；
//  2. 一切正常 → Close 返回 nil，且终态确实落盘（不是「返回 nil 但其实没写」）；
//  3. Close 幂等，关掉之后还能重新开启（面板保存会反复切开关）；
//  4. 没有状态文件（state_file 为空）时是空操作，返回 nil。

// TestCloseReportsFinalWriteError 终态写失败必须冒泡到 Close 的返回值。
func TestCloseReportsFinalWriteError(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")

	p := New(fp)
	h := &slowHook{}
	p.writeHook = h.hook
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at-u1"})
	// 开启时的首次补写要成功，否则失败点在「开启」而不是「关闭」。
	p.SetAsyncStateSave(true)
	if st := p.StateSaveErrorStatus(); st.Error != "" {
		t.Fatalf("前置条件：开启阶段不该有写失败，实得 %q", st.Error)
	}

	// 从这里开始磁盘坏掉：Close 的终态写会失败。
	h.fail.Store(true)

	err := p.Close()
	if err == nil {
		t.Fatal("终态写失败时 Close 必须返回错误（旧实现恒 nil，进程退出时磁盘停在旧值也无人知晓）")
	}
	if !strings.Contains(err.Error(), filepath.Base(fp)) {
		t.Fatalf("错误里必须带状态文件名 %q，实得：%v", filepath.Base(fp), err)
	}
	if !strings.Contains(err.Error(), "终态写失败") {
		t.Fatalf("错误应说明是关闭时的终态写失败，实得：%v", err)
	}
}

// TestCloseHealthyReturnsNil 正常路径：返回 nil，且终态真的写到盘上。
func TestCloseHealthyReturnsNil(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")

	p := New(fp)
	h := &slowHook{}
	p.writeHook = h.hook
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at-u1"})
	p.SetAsyncStateSave(true)

	// 开启之后改一次内存：Close 的终态写要把它补上，否则「返回 nil」是假绿。
	p.mu.Lock()
	p.byUID["u1"].credits = 4242
	p.mu.Unlock()

	if err := p.Close(); err != nil {
		t.Fatalf("正常关闭不该报错：%v", err)
	}
	raw, rerr := os.ReadFile(fp)
	if rerr != nil {
		t.Fatalf("读回状态文件失败：%v", rerr)
	}
	if !strings.Contains(string(raw), "4242") {
		t.Fatalf("Close 返回 nil 但终态没落盘（最后一次变更丢了）：%s", raw)
	}
}

// TestCloseIsIdempotentAndReopenable Close 幂等，关掉之后能重新开启（面板反复切开关）。
func TestCloseIsIdempotentAndReopenable(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")

	p := New(fp)
	h := &slowHook{}
	p.writeHook = h.hook
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at-u1"})

	p.SetAsyncStateSave(true)
	if err := p.Close(); err != nil {
		t.Fatalf("第一次关闭不该报错：%v", err)
	}
	// 第二次关闭：开关已经是关的，应该是空操作（幂等），不能因为「没有 writer」报错。
	if err := p.Close(); err != nil {
		t.Fatalf("重复关闭必须幂等返回 nil，实得：%v", err)
	}

	// 重新开启：面板保存配置会来回切，关了必须还能开。
	p.SetAsyncStateSave(true)
	if !p.StateSaveErrorStatus().Enabled {
		t.Fatal("Close 之后 SetAsyncStateSave(true) 没把异步落盘重新打开")
	}
	p.mu.Lock()
	p.byUID["u1"].credits = 777
	p.mu.Unlock()
	if err := p.Close(); err != nil {
		t.Fatalf("重新开启后再关闭不该报错：%v", err)
	}
	raw, rerr := os.ReadFile(fp)
	if rerr != nil {
		t.Fatalf("读回状态文件失败：%v", rerr)
	}
	if !strings.Contains(string(raw), "777") {
		t.Fatalf("重开后关闭没补写终态：%s", raw)
	}
}

// TestCloseWithoutStateFileIsNil 没有状态文件时是空操作：不能凭空造一个错误出来。
func TestCloseWithoutStateFileIsNil(t *testing.T) {
	p := New("")
	p.SetAsyncStateSave(true)
	if err := p.Close(); err != nil {
		t.Fatalf("state_file 为空时 Close 必须返回 nil，实得：%v", err)
	}
}
