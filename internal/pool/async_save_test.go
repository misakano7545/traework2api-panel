package pool

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"traework2api/internal/auth"
)

// 异步落盘（pool.async_state_save）的接线测试。
//
// 覆盖：
//  1. 慢盘注入：开启后取号延迟不受写盘影响；关闭时仍受影响（证明开关真的起作用）。
//  2. 写序：seq 落后的快照不得覆盖新内容；积压槽位只留最新。
//  3. 重启一致性：写入后立即重启，状态不丢；Close 必须 flush 未写完的快照。
//  4. 关键状态同步：SetManualWeight / Remove / 轮换计数返回时值已在盘上。
//  5. 写失败：注入失败，state_save_error 置位、不崩溃，同步路径仍返回错误。
//
// 另钉两条硬要求：缺省关闭 = 完全旧行为；同状态下异步与同步产出一致。

// slowHook 给落盘加固定延迟（模拟慢盘），并记录调用次数。
type slowHook struct {
	mu    sync.Mutex
	delay time.Duration
	calls int
	// fail 非 nil 时所有落盘直接返回该错误（模拟磁盘满/权限坏）。
	fail error
}

func (h *slowHook) hook(path string, raw []byte) error {
	h.mu.Lock()
	h.calls++
	delay, fail := h.delay, h.fail
	h.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	if fail != nil {
		return fail
	}
	return writeStateSidecarRaw(path, raw)
}

func (h *slowHook) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls
}

func newAsyncTestPool(t *testing.T, on bool) (*Pool, *slowHook, string) {
	t.Helper()
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	p := New(fp)
	h := &slowHook{}
	p.writeHook = h.hook
	// 选号管线打开：份额窗推进要持久化，取号热路径才真的会触发落盘。
	p.SetSelectionPipeline(true)
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.SetAsyncStateSave(on)
	t.Cleanup(func() { p.Close() })
	return p, h, fp
}

// waitSavedSeq 等异步 writer 把落盘序号推进到 >= want（最多 d）。
func waitSavedSeq(t *testing.T, p *Pool, want uint64, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if p.StateSaveErrorStatus().SavedSeq >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("异步 writer 在 %v 内没写到 seq>=%d（当前 %+v）", d, want, p.StateSaveErrorStatus())
}

// waitIdle 等异步 writer 把队列排空（最多 d）。
func waitIdle(t *testing.T, p *Pool, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if !p.StateSaveErrorStatus().Pending {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("异步 writer 在 %v 内没排空", d)
}

// forcePersistNextPick 把节流水位清零：让下一次 Pick 一定触发一次落盘。
// 生产里这是 selPersistEvery 的 2 秒节流，测试需要「每次取号都真的写」。
func forcePersistNextPick(p *Pool) {
	p.mu.Lock()
	p.selPersistAt = time.Time{}
	p.mu.Unlock()
}

// curSaveSeq 当前快照序号（持锁读）。
func curSaveSeq(p *Pool) uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.saveSeq
}

// ── 1. 慢盘注入 ──────────────────────────────────────────────────────────

// TestAsyncSavePickNotBlockedBySlowDisk 开启后取号不被写盘串行化。
func TestAsyncSavePickNotBlockedBySlowDisk(t *testing.T) {
	p, h, _ := newAsyncTestPool(t, true)
	h.delay = 25 * time.Millisecond

	start := time.Now()
	for i := 0; i < 20; i++ {
		forcePersistNextPick(p) // 绕过 2s 节流：每次取号都真的产生快照
		a := p.Pick()
		if a == nil {
			t.Fatal("应有可选中账号")
		}
		p.Release(a.UID)
	}
	elapsed := time.Since(start)
	want := curSaveSeq(p)

	// 旧路径是「每次选中都持锁写 25ms」→ 20 次至少 500ms。
	// 异步路径只做快照（µs 级），阈值取 150ms：够宽松，也够区分。
	if elapsed > 150*time.Millisecond {
		t.Fatalf("异步开启后取号仍被写盘拖慢：20 次耗时 %v（写盘 %d 次）", elapsed, h.count())
	}
	waitSavedSeq(t, p, want, 5*time.Second)
	if h.count() == 0 {
		t.Fatal("前提不成立：异步路径一次都没落盘（说明根本没触发快照）")
	}
}

// TestAsyncSaveOffPickBlockedBySlowDisk 关闭时仍是旧行为：取号被写盘串行化。
func TestAsyncSaveOffPickBlockedBySlowDisk(t *testing.T) {
	p, h, _ := newAsyncTestPool(t, false)
	h.delay = 25 * time.Millisecond

	start := time.Now()
	for i := 0; i < 5; i++ {
		forcePersistNextPick(p)
		a := p.Pick()
		if a == nil {
			t.Fatal("应有可选中账号")
		}
		p.Release(a.UID)
	}
	elapsed := time.Since(start)

	// 同步路径：每次选中都持锁写 25ms → 5 次至少 125ms。
	if elapsed < 100*time.Millisecond {
		t.Fatalf("关闭时本该被写盘拖慢，实测 5 次仅 %v（写盘 %d 次）", elapsed, h.count())
	}
}

// ── 2. 写序 ──────────────────────────────────────────────────────────────

// TestAsyncSaveDiscardsStaleSeq 旧 seq 的快照不得覆盖新内容。
func TestAsyncSaveDiscardsStaleSeq(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	p := New(fp)
	p.Add(&auth.Auth{UID: "u1"})

	w := newAsyncSaveWriter(p)
	defer w.flushAndStop()

	p.mu.Lock()
	older := p.buildSnapshotLocked()
	// 锁内直接改积分，模拟「快照之后又发生了一次状态变化」。
	if e, ok := p.byUID["u1"]; ok {
		e.credits = 999
	}
	newer := p.buildSnapshotLocked()
	p.mu.Unlock()

	if older.seq >= newer.seq {
		t.Fatalf("seq 必须单调递增：older=%d newer=%d", older.seq, newer.seq)
	}
	// 先写新的，再写旧的（模拟乱序到达）。
	if err := w.write(newer); err != nil {
		t.Fatalf("写新快照失败: %v", err)
	}
	if err := w.write(older); err != nil {
		t.Fatalf("写旧快照失败: %v", err)
	}

	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	var top stateFile
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("磁盘内容不是合法 state.json: %v", err)
	}
	if got := top.Accounts["u1"].Credits; got != 999 {
		t.Fatalf("旧快照覆盖了新内容：磁盘 credits=%d，期望 999", got)
	}
}

// TestAsyncSavePendingKeepsLatest 积压槽位最多 1 个，且保留最新。
func TestAsyncSavePendingKeepsLatest(t *testing.T) {
	p := New("")
	// 不启 goroutine：只验证入队语义（新的覆盖旧的，不堆积）。
	w := &asyncSaveWriter{p: p}
	w.cond = sync.NewCond(&w.mu)
	w.enqueueAsync(&stateSaveSnapshot{seq: 1})
	w.enqueueAsync(&stateSaveSnapshot{seq: 2})
	w.enqueueAsync(&stateSaveSnapshot{seq: 3})
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pending == nil || w.pending.seq != 3 {
		t.Fatalf("积压槽位应只留最新（seq=3），got %+v", w.pending)
	}
	if len(w.syncQ) != 0 {
		t.Fatalf("异步入队不该进同步队列: %d", len(w.syncQ))
	}
}

// ── 3. 重启一致性 ────────────────────────────────────────────────────────

// TestAsyncSaveSurvivesRestart 异步写完立即重启，状态不丢。
func TestAsyncSaveSurvivesRestart(t *testing.T) {
	p, _, fp := newAsyncTestPool(t, true)
	p.SetCredits("u1", 4242) // 走异步快照
	waitIdle(t, p, 3*time.Second)
	if err := p.Close(); err != nil { // 关闭 = 排空（等价于进程正常退出）
		t.Fatalf("Close 失败: %v", err)
	}

	p2 := New(fp)
	p2.Add(&auth.Auth{UID: "u1"})
	st, ok := p2.Status("u1")
	if !ok {
		t.Fatal("重启后账号丢了")
	}
	if st.Credits != 4242 {
		t.Fatalf("重启后状态丢了：credits=%d，期望 4242", st.Credits)
	}
}

// TestAsyncSaveFlushOnCloseKeepsUnwritten 未写完的快照在 Close 时被 flush 掉。
func TestAsyncSaveFlushOnCloseKeepsUnwritten(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	p := New(fp)
	p.Add(&auth.Auth{UID: "u1"})
	p.SetSelectionPipeline(true)

	h := &slowHook{delay: 40 * time.Millisecond}
	p.writeHook = h.hook
	p.SetAsyncStateSave(true)

	p.SetCredits("u1", 777) // 立刻返回，写盘还在排队
	// 不等它写完就关：Close 必须排空队列。
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatalf("Close 后应已落盘: %v", err)
	}
	var top stateFile
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	if top.Accounts["u1"].Credits != 777 {
		t.Fatalf("Close 没有 flush 未写完的快照：credits=%d", top.Accounts["u1"].Credits)
	}
}

// TestAsyncSaveToggleBackAndForth 开关来回切之后仍能正常落盘并读回。
func TestAsyncSaveToggleBackAndForth(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	p := New(fp)
	p.SetFailLadder(true)
	p.Add(&auth.Auth{UID: "u1"})

	for i := 0; i < 3; i++ {
		p.SetAsyncStateSave(true)
		p.SetCredits("u1", int64(i))
		waitSavedSeq(t, p, curSaveSeq(p), 3*time.Second)
		p.SetAsyncStateSave(false) // 必须排空后才切回同步
	}
	// 切回同步后仍能正常落盘并读回。
	p.SetCredits("u1", 88)

	p2 := New(fp)
	p2.SetFailLadder(true)
	p2.Add(&auth.Auth{UID: "u1"})
	st, ok := p2.Status("u1")
	if !ok {
		t.Fatal("开关来回切之后账号丢了")
	}
	if st.Credits != 88 {
		t.Fatalf("切回同步后的状态没落盘: credits=%d", st.Credits)
	}
}

// ── 4. 关键状态同步 ──────────────────────────────────────────────────────

// TestAsyncSaveManualWeightIsSynchronous 运维操作返回即已落盘（不受异步影响）。
func TestAsyncSaveManualWeightIsSynchronous(t *testing.T) {
	p, h, fp := newAsyncTestPool(t, true)
	h.delay = 20 * time.Millisecond // 让「同步」这件事真的需要等

	if !p.SetManualWeight("u1", 2.5) {
		t.Fatal("SetManualWeight 应成功")
	}
	// 返回后立刻读文件：值必须在盘上，不依赖任何 sleep。
	raw, err := os.ReadFile(SidecarPath(fp))
	if err != nil {
		t.Fatalf("返回后 sidecar 应已存在: %v", err)
	}
	var sc stateSidecarFile
	if err := json.Unmarshal(raw, &sc); err != nil {
		t.Fatal(err)
	}
	acc := sc.Accounts["u1"]
	if acc.Selection == nil || acc.Selection.Manual == nil || acc.Selection.Manual.Weight == nil ||
		*acc.Selection.Manual.Weight != 2.5 {
		t.Fatalf("sidecar 里的人工权重不对: %+v", acc.Selection)
	}
}

// TestAsyncSaveRemoveIsSynchronous 删号也同步落盘：返回后磁盘上已经没有这个号。
func TestAsyncSaveRemoveIsSynchronous(t *testing.T) {
	p, h, fp := newAsyncTestPool(t, true)
	h.delay = 15 * time.Millisecond
	p.SetCredits("u2", 10) // 让 u2 先进盘
	waitIdle(t, p, 3*time.Second)

	if _, ok := p.Remove("u2"); !ok {
		t.Fatal("Remove 应成功")
	}
	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	var top stateFile
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	if _, still := top.Accounts["u2"]; still {
		t.Fatalf("Remove 返回后磁盘上仍有被删账号: %s", raw)
	}
}

// TestAsyncSaveCheckinRotationStaysSynchronous 设备轮换计数必须同步落盘：
// 异步开关打开后，TryBeginCheckinRotation 返回时计数已在盘上（重启后限频不会失效）。
func TestAsyncSaveCheckinRotationStaysSynchronous(t *testing.T) {
	p, h, fp := newAsyncTestPool(t, true)
	p.SetCheckinDeviceRotation(true) // 不开的话 TryBegin 直接放行，测不到落盘
	h.delay = 20 * time.Millisecond

	now := time.Now()
	ok, reason := p.TryBeginCheckinRotation("u1", now)
	if !ok {
		t.Fatalf("首次轮换应放行: %s", reason)
	}
	// 返回后立刻读 sidecar：轮换计数在 sidecar 里，必须已经在文件里。
	raw, err := os.ReadFile(SidecarPath(fp))
	if err != nil {
		t.Fatalf("轮换计数没落盘: %v", err)
	}
	if !strings.Contains(string(raw), `"checkin_rotate_count": 1`) {
		t.Fatalf("轮换计数未同步落盘（异步语义会漏）: %s", raw)
	}
	// 第二次要因为最小间隔被拒——说明计数确实生效。
	if ok2, r2 := p.TryBeginCheckinRotation("u1", now.Add(time.Minute)); ok2 {
		t.Fatalf("间隔不足仍放行（计数没生效）: %s", r2)
	}
}

// ── 5. 写失败可见 ────────────────────────────────────────────────────────

// TestAsyncSaveErrorIsVisible 注入失败：state_save_error 置位、不崩溃。
func TestAsyncSaveErrorIsVisible(t *testing.T) {
	p, h, _ := newAsyncTestPool(t, true)
	h.fail = errors.New("模拟磁盘写失败")

	if st := p.StateSaveErrorStatus(); st.Error != "" {
		t.Fatalf("前提不成立：一开始不该有错误: %+v", st)
	}

	p.SetCredits("u1", 1) // 异步落盘 → 失败
	deadline := time.Now().Add(3 * time.Second)
	var got StateSaveErrorStatus
	for time.Now().Before(deadline) {
		got = p.StateSaveErrorStatus()
		if got.Error != "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got.Error == "" {
		t.Fatal("写失败没有反映到 state_save_error（会静默丢状态）")
	}
	if !strings.Contains(got.Error, "模拟磁盘写失败") {
		t.Fatalf("错误内容不对: %q", got.Error)
	}
	if got.ErrorAt.IsZero() {
		t.Fatal("错误必须带时刻")
	}
	if got.ErrCount == 0 {
		t.Fatal("错误计数没累加")
	}
	if !got.Enabled {
		t.Fatal("开关开着时 enabled 必须为 true")
	}

	// 池必须还能用：失败只影响落盘，不能把取号搞挂。
	if a := p.Pick(); a == nil {
		t.Fatal("写盘失败不该让取号不可用")
	}
	// 同步路径（关键状态）失败也要把错误返回给调用方，而不是吞掉。
	p.mu.Lock()
	err := p.saveLockedNow()
	p.mu.Unlock()
	if err == nil {
		t.Fatal("同步写失败必须返回错误（设备轮换靠它停轮）")
	}
}

// ── 缺省关闭 = 完全旧行为 ────────────────────────────────────────────────

// TestAsyncSaveDisabledIsFullyOldBehaviour 缺省关闭：不建 writer、不产生错误摘要、
// 写盘仍在锁内同步完成（与改造前一致）。
func TestAsyncSaveDisabledIsFullyOldBehaviour(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	p := New(fp)
	h := &slowHook{delay: 5 * time.Millisecond}
	p.writeHook = h.hook
	p.Add(&auth.Auth{UID: "u1"})

	p.mu.Lock()
	on, aw := p.asyncSaveOn, p.aw
	p.mu.Unlock()
	if on || aw != nil {
		t.Fatal("缺省不该开异步落盘")
	}

	p.SetCredits("u1", 5) // 同步写：返回时盘上已有
	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatalf("缺省路径必须同步落盘: %v", err)
	}
	if !strings.Contains(string(raw), `"credits": 5`) {
		t.Fatalf("同步落盘内容不对: %s", raw)
	}
	if st := p.StateSaveErrorStatus(); st.Enabled || st.Error != "" {
		t.Fatalf("关闭时 state_save_error 只应有 enabled=false: %+v", st)
	}
	if h.count() == 0 {
		t.Fatal("前提不成立：缺省路径一次都没写盘")
	}
}

// ── 产出等价 ─────────────────────────────────────────────────────────────

// TestAsyncSaveOutputByteIdentical 同状态下异步与同步产出的两个文件逐字节相同。
// 这是「旧路径一个字节都不许变」的可执行判据：异步只把写盘挪到锁外，
// 内容生成必须仍是同一套逻辑。
func TestAsyncSaveOutputByteIdentical(t *testing.T) {
	setup := func(t *testing.T, async bool) (string, string) {
		t.Helper()
		dir := t.TempDir()
		fp := filepath.Join(dir, "state.json")
		p := New(fp)
		p.SetSelectionPipeline(true)
		p.SetFailLadder(true)
		p.Add(&auth.Auth{UID: "u1"})
		p.Add(&auth.Auth{UID: "u2"})
		p.SetCreditsExpire("u1", 100, 500, 1800000000)
		p.SetManualWeight("u2", 3)
		p.SetAsyncStateSave(async)
		p.SetCredits("u1", 321)
		if async {
			waitSavedSeq(t, p, curSaveSeq(p), 5*time.Second)
		}
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		return fp, SidecarPath(fp)
	}

	fpSync, spSync := setup(t, false)
	fpAsync, spAsync := setup(t, true)

	for _, pair := range [][2]string{{fpSync, fpAsync}, {spSync, spAsync}} {
		a, err := os.ReadFile(pair[0])
		if err != nil {
			t.Fatalf("同步产出读不到 %s: %v", pair[0], err)
		}
		b, err := os.ReadFile(pair[1])
		if err != nil {
			t.Fatalf("异步产出读不到 %s: %v", pair[1], err)
		}
		if string(a) != string(b) {
			t.Fatalf("同步与异步产出不一致（%s vs %s）:\n--- sync ---\n%s\n--- async ---\n%s",
				pair[0], pair[1], a, b)
		}
	}
}
