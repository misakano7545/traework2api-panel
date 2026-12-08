package pool

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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
//  4. 关键状态同步：SetManualWeight / Remove / 签到闸门 / 轮换计数返回时值已在盘上。
//  5. 写失败：注入失败，state_save_error 置位且不崩；**再成功一次必须自己恢复**。
//  6. 开关语义：off→on 以当前内存补写一次（否则「磁盘落后于内存」被报成健康）。

// slowHook 可注入延迟与失败的写盘替身（生产恒 nil）。
type slowHook struct {
	delay time.Duration
	fail  atomic.Bool
	n     atomic.Int64
}

func (h *slowHook) hook(path string, raw []byte) error {
	h.n.Add(1)
	if h.delay > 0 {
		time.Sleep(h.delay)
	}
	if h.fail.Load() {
		return errors.New("模拟磁盘写失败")
	}
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	return os.WriteFile(path, raw, 0o600)
}

func (h *slowHook) count() int64 { return h.n.Load() }

func newAsyncTestPool(t *testing.T, async bool) (*Pool, *slowHook, string) {
	t.Helper()
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	p := New(fp)
	h := &slowHook{}
	p.writeHook = h.hook
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at-u1"})
	p.SetCredits("u1", 100)
	p.SetSelectionPipeline(true)
	p.SetAsyncStateSave(async)
	t.Cleanup(func() { _ = p.Close() })
	return p, h, fp
}

// waitSavedSeq 等异步 writer 把序号推进到 >= want（最多 d）。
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
		st := p.StateSaveErrorStatus()
		if !st.Pending && !st.Writing {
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

// curSaveSeq 当前快照序号（原子读，测试用）。
func curSaveSeq(p *Pool) uint64 { return p.saveSeq.Load() }

// ── 1) 慢盘：取号不被写盘串行化 ────────────────────────────────────────

// TestAsyncSavePickNotBlockedBySlowDisk 开启后取号不被 25ms/次的写盘串行化。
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

	// 旧路径是「每次选中都持锁写 25ms」→ 20 次至少 500ms。
	if elapsed > 150*time.Millisecond {
		t.Fatalf("异步路径仍被写盘拖慢：20 次取号用了 %v（写盘 %d 次）", elapsed, h.count())
	}
}

// TestAsyncSaveSyncPathStillSlow 关闭时同样的循环必须被写盘拖慢（证明开关有效）。
func TestAsyncSaveSyncPathStillSlow(t *testing.T) {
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

// ── 2) 写序 ──────────────────────────────────────────────────────────

// TestAsyncSaveDiscardsStaleSnapshot 迟到的旧快照不得覆盖新内容。
func TestAsyncSaveDiscardsStaleSnapshot(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	p := New(fp)
	p.Add(&auth.Auth{UID: "u1"})
	p.SetAsyncStateSave(true)
	defer p.Close()

	p.mu.Lock()
	older := p.buildSnapshotLocked()
	// 锁内直接改积分，模拟「快照之后又发生了一次状态变化」。
	if e, ok := p.byUID["u1"]; ok {
		e.credits = 999
	}
	newer := p.buildSnapshotLocked()
	p.mu.Unlock()

	// 先写新的、再投旧的：旧 seq 必须被丢弃。
	if err := p.loadWriter().enqueueSync(newer); err != nil {
		t.Fatalf("写新快照失败: %v", err)
	}
	if err := p.loadWriter().enqueueSync(older); err != nil {
		t.Fatalf("写旧快照失败: %v", err)
	}
	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"credits": 999`) {
		t.Fatalf("旧快照覆盖了新内容: %s", raw)
	}
}

// TestAsyncSavePendingKeepsLatest 队列最多积压 1 个，且保留最新。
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

// ── 3) 重启一致性 / Close flush ──────────────────────────────────────

// TestAsyncSaveRestartKeepsState 写入后立即重启（重新 New + Add），状态不丢。
func TestAsyncSaveRestartKeepsState(t *testing.T) {
	p, _, fp := newAsyncTestPool(t, true)
	p.SetCredits("u1", 4242)
	waitSavedSeq(t, p, curSaveSeq(p), 3*time.Second)

	p2 := New(fp)
	p2.SetSelectionPipeline(true)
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
	if !strings.Contains(string(raw), `"credits": 777`) {
		t.Fatalf("Close 没 flush 未写完的快照: %s", raw)
	}
}

// TestAsyncSaveCloseWritesFinalState 最后一次成功写之后的变更，在 Close 时被补写。
// 这是「写入后重启不丢」的关键：队列空了也要再写一次终态。
func TestAsyncSaveCloseWritesFinalState(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	p := New(fp)
	p.Add(&auth.Auth{UID: "u1"})
	p.SetSelectionPipeline(true)
	p.SetAsyncStateSave(true)

	// 先落一版，再改内存但**不触发**任何落盘（直接改 entry，模拟「改动还没轮到写」）。
	p.SetCredits("u1", 1)
	waitIdle(t, p, 2*time.Second)
	p.mu.Lock()
	p.byUID["u1"].credits = 5555
	p.mu.Unlock()

	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"credits": 5555`) {
		t.Fatalf("Close 没补写内存终态（最后一次成功写之后的变更丢了）: %s", raw)
	}
}

// ── 4) 关键状态同步落盘 ──────────────────────────────────────────────

// TestAsyncSaveManualWeightIsSynchronous SetManualWeight 返回后立刻读文件，值已在盘上。
func TestAsyncSaveManualWeightIsSynchronous(t *testing.T) {
	p, h, fp := newAsyncTestPool(t, true)
	h.delay = 20 * time.Millisecond // 若走异步「只入队」，这里就不会阻塞

	if ok, err := p.SetManualWeight("u1", 0.25); !ok || err != nil {
		t.Fatal("设置人工权重应成功")
	}
	// 人工权重属于 sidecar 字段（不在 state.json 里）。
	raw, err := os.ReadFile(SidecarPath(fp))
	if err != nil {
		t.Fatalf("人工权重没落盘: %v", err)
	}
	if !strings.Contains(string(raw), "0.25") {
		t.Fatalf("人工权重未同步落盘（异步语义会漏）: %s", raw)
	}
}

// TestAsyncSaveCheckinGatesAreSynchronous 签到三个闸门（claim/status/pending）同步落盘：
// 崩溃窗口里丢 claim 冷却 = 重启后再领一次，白烧一次上游配额（9074）。
func TestAsyncSaveCheckinGatesAreSynchronous(t *testing.T) {
	p, h, fp := newAsyncTestPool(t, true)
	h.delay = 15 * time.Millisecond
	sp := SidecarPath(fp)

	p.CooldownCheckinClaim("u1", time.Hour, "9074")
	raw, err := os.ReadFile(sp)
	if err != nil {
		t.Fatalf("claim 冷却没落盘: %v", err)
	}
	if !strings.Contains(string(raw), "checkin_claim_reason") {
		t.Fatalf("claim 冷却未同步落盘: %s", raw)
	}

	p.MarkCheckinPending("u1", time.Now().Add(time.Hour), "wait")
	raw, _ = os.ReadFile(sp)
	if !strings.Contains(string(raw), "checkin_pending_reason") {
		t.Fatalf("pending 窗口未同步落盘: %s", raw)
	}

	p.ClearCheckinGate("u1")
	raw, _ = os.ReadFile(sp)
	if strings.Contains(string(raw), "checkin_pending_reason") {
		t.Fatalf("清闸未同步落盘: %s", raw)
	}
}

// TestAsyncSaveCheckinRotationStaysSynchronous 设备轮换计数必须同步落盘：
// 异步开关打开后，TryBeginCheckinRotation 返回时计数已在盘上（重启后限频不会失效）。
func TestAsyncSaveCheckinRotationStaysSynchronous(t *testing.T) {
	p, h, fp := newAsyncTestPool(t, true)
	p.SetCheckinDeviceRotation(true) // 不打开的话直接放行，测不到落盘
	h.delay = 20 * time.Millisecond

	now := time.Now()
	ok, reason := p.TryBeginCheckinRotation("u1", now)
	if !ok {
		t.Fatalf("首次轮换应放行: %s", reason)
	}
	raw, err := os.ReadFile(SidecarPath(fp))
	if err != nil {
		t.Fatalf("轮换计数没落盘: %v", err)
	}
	if !strings.Contains(string(raw), `"checkin_rotate_count": 1`) {
		t.Fatalf("轮换计数未同步落盘（异步语义会漏）: %s", raw)
	}
	if ok2, r2 := p.TryBeginCheckinRotation("u1", now.Add(time.Minute)); ok2 {
		t.Fatalf("间隔不足仍放行（计数没生效）: %s", r2)
	}
}

// ── 5) 写失败可见 + 恢复后自愈 ───────────────────────────────────────

// TestAsyncSaveErrorIsVisible 写失败被置位、不崩溃；**再成功一次必须自己恢复**。
// 复核实测的 P1：失败后 error 永不清零 → 面板永久红。
func TestAsyncSaveErrorIsVisible(t *testing.T) {
	p, h, fp := newAsyncTestPool(t, true)
	h.fail.Store(true)

	p.SetCredits("u1", 1)
	waitIdle(t, p, 2*time.Second)

	st := p.StateSaveErrorStatus()
	if st.Error == "" {
		t.Fatal("写失败后 state_save_error 应置位")
	}
	if st.Healthy || !st.Lagging {
		t.Fatalf("写失败后应报 healthy=false / lagging=true: %+v", st)
	}
	if st.ErrCount == 0 {
		t.Fatal("err_count 应累计")
	}
	firstErrAt := st.ErrorAt
	if firstErrAt.IsZero() {
		t.Fatal("error_at 应有时刻")
	}

	// 磁盘上不该有半截内容。
	if _, err := os.Stat(fp); err == nil {
		t.Logf("注意：失败注入下文件已存在（首次写前的旧文件），内容不校验")
	}

	// 恢复：再写一次成功，必须自己回到健康（且 error_at 清空）。
	h.fail.Store(false)
	p.SetCredits("u1", 2)
	waitIdle(t, p, 2*time.Second)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st = p.StateSaveErrorStatus()
		if st.Error == "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if st.Error != "" {
		t.Fatalf("写成功后 error 没清空（永久红）: %+v", st)
	}
	if !st.Healthy {
		t.Fatalf("写成功后应报 healthy=true: %+v", st)
	}
	if !st.ErrorAt.IsZero() {
		t.Fatalf("写成功后 error_at 应清零: %v", st.ErrorAt)
	}
	if st.ErrCount == 0 {
		t.Fatal("err_count 是历史累计，恢复后不该归零")
	}
	if st.LastOKAt.IsZero() {
		t.Fatal("last_ok_at 应更新")
	}
	if !strings.Contains(mustRead(t, fp), `"credits": 2`) {
		t.Fatal("恢复后的写入没落盘")
	}
}

// TestAsyncSaveErrorStatusNeverBlocks 慢盘下读健康度不得被写盘阻塞（P2-5：实测 352ms）。
func TestAsyncSaveErrorStatusNeverBlocks(t *testing.T) {
	p, h, _ := newAsyncTestPool(t, true)
	h.delay = 200 * time.Millisecond // 写盘很慢

	p.SetCredits("u1", 1) // 触发一次慢写
	time.Sleep(20 * time.Millisecond)

	start := time.Now()
	for i := 0; i < 50; i++ {
		_ = p.StateSaveErrorStatus()
	}
	elapsed := time.Since(start)
	if elapsed > 50*time.Millisecond {
		t.Fatalf("读健康度被写盘阻塞：50 次用了 %v（写盘 200ms）", elapsed)
	}
	// 正在写盘时 writing 必须为 true（只看 pending 会漏「正在写」）。
	if st := p.StateSaveErrorStatus(); !st.Writing {
		t.Fatalf("慢盘期间应报 writing=true: %+v", st)
	}
}

// ── 6) 开关语义 ─────────────────────────────────────────────────────

// TestAsyncSaveEnableWritesCurrentMemory 开关 off→on 必须以当前内存补写一次。
// 复核实测的 P1：off 期间改内存 → 开 on → 面板报健康但磁盘落后 = 假绿。
func TestAsyncSaveEnableWritesCurrentMemory(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	p := New(fp)
	p.SetSelectionPipeline(true)
	p.Add(&auth.Auth{UID: "u1"})

	// 先只让 u1 落盘（SetCredits 会把当前内存整体写一遍，所以 u2 必须在这次之后加）。
	p.SetCredits("u1", 111)
	raw := mustRead(t, fp)
	if strings.Contains(raw, `"u2"`) {
		t.Fatal("前提不成立：u2 不该已经在盘上")
	}

	// u2 是之后才进池的（Add 不落盘），内存里还改了它的积分。
	p.Add(&auth.Auth{UID: "u2"})
	p.mu.Lock()
	p.byUID["u2"].credits = 222
	p.mu.Unlock()

	// 开开关：必须把当前内存（含 u2）补写上去。
	p.SetAsyncStateSave(true)
	defer p.Close()

	raw = mustRead(t, fp)
	if !strings.Contains(raw, `"u2"`) {
		t.Fatalf("开开关没补写当前内存（磁盘落后于内存却被报健康）: %s", raw)
	}
	if !strings.Contains(raw, `"credits": 222`) {
		t.Fatalf("补写内容不是当前内存: %s", raw)
	}
	st := p.StateSaveErrorStatus()
	if st.Lagging {
		t.Fatalf("补写后不该 lagging: %+v", st)
	}
}

// TestAsyncSaveSavedSeqMonotonicAcrossToggle saved_seq 跨开关必须单调（P2-7）。
func TestAsyncSaveSavedSeqMonotonicAcrossToggle(t *testing.T) {
	p, _, _ := newAsyncTestPool(t, false)

	var prev uint64
	for round := 0; round < 3; round++ {
		p.SetAsyncStateSave(true)
		p.SetCredits("u1", int64(round+1))
		waitIdle(t, p, 2*time.Second)
		seq := p.StateSaveErrorStatus().SavedSeq
		if seq < prev {
			t.Fatalf("第 %d 轮 saved_seq 倒退：%d -> %d", round, prev, seq)
		}
		prev = seq
		p.SetAsyncStateSave(false)
	}
	if prev == 0 {
		t.Fatal("saved_seq 应推进")
	}
}

// TestAsyncSaveDisabledIsFullyOldBehaviour 缺省关闭：不建 writer、不产生 state_save_error、
// 写盘仍在锁内同步完成（与改造前一致），且产出与异步逐字节相同。
func TestAsyncSaveDisabledIsFullyOldBehaviour(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	p := New(fp)
	h := &slowHook{delay: 5 * time.Millisecond}
	p.writeHook = h.hook
	p.Add(&auth.Auth{UID: "u1"})

	p.mu.Lock()
	on, aw := p.asyncSaveOn.Load(), p.loadWriter()
	p.mu.Unlock()
	if on || aw != nil {
		t.Fatal("缺省必须关闭异步落盘")
	}

	p.SetCredits("u1", 5) // 同步写：返回时盘上已有
	raw := mustRead(t, fp)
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

// TestAsyncSaveOutputByteIdentical 同状态下异步与同步产出的两个文件逐字节相同。
// 这是「旧路径一个字节都不许变」的可执行判据：异步只是把写盘挪到锁外，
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
		p.SetCredits("u1", 100)
		p.SetCredits("u2", 200)
		p.SetManualWeight("u2", 0.5)
		p.SetAsyncStateSave(async)
		// 冷却带绝对时刻（now+d），两次 setup 的 time.Now() 必然不同 →
		// 用固定时刻把差异消掉，只比较「内容生成逻辑」是否一致。
		p.mu.Lock()
		if e, ok := p.byUID["u1"]; ok {
			e.setCooldownLocked(fixedNow, "429")
		}
		_ = p.saveLocked() // 两侧都显式落一次（否则同步侧这份改动根本没写盘）
		p.mu.Unlock()
		if async {
			waitIdle(t, p, 3*time.Second)
			_ = p.Close()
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

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s 失败: %v", path, err)
	}
	return string(b)
}

var _ = json.Marshal

// fixedNow 固定时刻：byte-identical 用例里消除 time.Now() 抖动。
var fixedNow = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
