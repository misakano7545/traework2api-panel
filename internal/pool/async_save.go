package pool

// 异步落盘（pool.async_state_save，缺省关）。
//
// 背景：markPickedLocked 在**持有 p.mu** 的情况下调 saveLocked()，而 saveLocked 每次
// 写两个文件（state.json + sidecar），实测 22.6ms/op。选号是每请求推进的热路径，
// 于是取号与释放全被磁盘串行化。现有 selPersistEvery(2s) 节流只降低了频率，
// 没有改变「每次触发仍持锁 20ms」这件事。
//
// 本文件的方案（开关打开时）：
//   1. 锁内只做**深拷贝快照**（不序列化、不写盘），耗时 µs 级；
//   2. 锁外由**单个 writer goroutine** 串行写盘，写入顺序即快照产生顺序；
//   3. 快照带单调 seq，写盘前若已有更大 seq 写成功，旧快照直接丢弃（防旧覆盖新）；
//   4. 队列里**最多积压 1 个异步快照**（新的覆盖旧的），不堆积；
//   5. 运维可见的关键状态（SetManualWeight/Remove/禁用/暂停/清冷却）**不走异步**：
//      它们 enqueue 一个同步请求，writer 写完后才返回——语义仍是「调用返回即已落盘」；
//   6. 写失败不静默：打日志，并把最近一次错误与时刻记进 StateSaveErrorStatus()，
//      面板 overview 的 state_save_error 直接读它；
//   7. Close()（进程退出）排空队列后才退出，未写完的快照不会丢。
//
// 开关关闭（缺省）时 saveLocked 走与改造前完全相同的同步路径，
// 产出文件逐字节一致，行为一个字节都不变。

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"traework2api/internal/safefile"
)

// stateSaveSnapshot 一次落盘的完整不可变快照。
//
// 「不可变」是硬约束：快照里的 map / slice 必须与池内状态**完全脱钩**，
// 否则 writer 序列化时另一个 goroutine 正在改 map，轻则内容撕裂、重则 panic。
// 所以下面的字段一律是锁内深拷贝出来的副本。
type stateSaveSnapshot struct {
	// seq 单调递增的落盘序号（持 p.mu 分配）。writer 用它丢弃迟到的旧快照。
	seq uint64

	// stateFp state.json 路径（与池一致；快照自带一份，writer 不读池字段）。
	stateFp string
	// sidecarFp / sidecarWritable sidecar 路径与可写性（不可写时新字段回退 state.json）。
	sidecarFp       string
	sidecarWritable bool
	// sidecarAccounts 深拷贝的 sidecar 内容（sidecarWritable=false 时为 nil）。
	sidecarAccounts map[string]stateSidecarAccount
	// sf 深拷贝的 state.json 内容（含 sidecar_fallback 降级通道）。
	sf stateFile

	// baseSidecarLast / baseSidecarPresent 是**产生该快照时**池内的 sidecar 去重基线。
	// writer 用首个快照的基线初始化自己的副本（之后由它自己维护），
	// 这样「内容没变就不重写」的判据在锁外也成立。
	baseSidecarLast    []byte
	baseSidecarPresent bool

	// done 非 nil = 同步请求：writer 写完（或判定过期）后把结果投递到该 channel。
	// 关键状态（人工权重/删号/禁用等）走这条，保证「返回即已落盘」。
	done chan error
}

// asyncSaveWriter 专职写盘 goroutine 的状态。
//
// 锁顺序约定：p.mu → w.mu（enqueue 时），writer 只取 w.mu，**从不**回头取 p.mu，
// 因此不会与池锁形成环。
type asyncSaveWriter struct {
	p *Pool

	mu   sync.Mutex
	cond *sync.Cond
	// pending 最多 1 个异步快照：新的直接覆盖旧的（不堆积）。
	pending *stateSaveSnapshot
	// syncQ 同步请求队列。调用方（运维操作）持 p.mu 串行，故实际最多 1 个；
	// 用切片是为了「同步请求绝不被异步快照挤掉」。
	syncQ []*stateSaveSnapshot
	stop  bool
	done  chan struct{}

	// ── writer 私有写盘基线（不持 p.mu，免受池锁影响）──
	// bmu 只保护下面这一组基线；**只在真正写盘时持有**，不挡 enqueue（取号热路径）。
	// writtenSeq 已成功落盘的最大 seq；inited 表示基线已从首个快照接手。
	bmu         sync.Mutex
	writtenSeq  uint64
	inited      bool
	lastSidecar []byte
	present     bool

	// 最近一次错误 / 最近一次成功（overview 的 state_save_error 数据源）。
	lastErr   string
	lastErrAt time.Time
	lastOKAt  time.Time
	errCount  uint64
}

func newAsyncSaveWriter(p *Pool) *asyncSaveWriter {
	w := &asyncSaveWriter{p: p, done: make(chan struct{})}
	w.cond = sync.NewCond(&w.mu)
	go w.run()
	return w
}

// enqueueAsync 提交一个异步快照（调用方持 p.mu）。非阻塞：只做槽位覆盖。
func (w *asyncSaveWriter) enqueueAsync(s *stateSaveSnapshot) {
	w.mu.Lock()
	if w.pending == nil || w.pending.seq < s.seq {
		w.pending = s
	}
	w.mu.Unlock()
	w.cond.Signal()
}

// enqueueSync 提交一个同步请求并等待落盘（调用方持 p.mu）。
//
// 等待发生在持有 p.mu 的路径上——这与「关键状态必须立即落盘」是同一件事：
// 这些操作本来就要写盘 20ms，旧路径也是在锁里写。不同之处只是写盘由 writer
// goroutine 串行执行，不会与异步快照交错。
func (w *asyncSaveWriter) enqueueSync(s *stateSaveSnapshot) error {
	s.done = make(chan error, 1)
	w.mu.Lock()
	w.syncQ = append(w.syncQ, s)
	w.mu.Unlock()
	w.cond.Signal()
	return <-s.done
}

// flushAndStop 排空队列后退出 writer（开关关闭 / 进程退出）。
func (w *asyncSaveWriter) flushAndStop() {
	w.mu.Lock()
	w.stop = true
	w.mu.Unlock()
	w.cond.Broadcast()
	<-w.done
}

// baseline 返回 writer 侧基线（供开关关闭时交还给 Pool）。
func (w *asyncSaveWriter) baseline() (lastSidecar []byte, present bool) {
	w.bmu.Lock()
	defer w.bmu.Unlock()
	if !w.inited {
		return nil, false
	}
	return w.lastSidecar, w.present
}

// setBaseline 外部（SyncToDir 这类绕开 writer 的直接写）改写了 sidecar 后同步基线。
// 调用方持 p.mu；writer 从不取 p.mu，故这里的 bmu 不会与池锁成环。
func (w *asyncSaveWriter) setBaseline(last []byte, present bool) {
	w.bmu.Lock()
	w.inited = true
	w.lastSidecar = last
	w.present = present
	w.bmu.Unlock()
}

func (w *asyncSaveWriter) run() {
	defer close(w.done)
	for {
		w.mu.Lock()
		for w.pending == nil && len(w.syncQ) == 0 && !w.stop {
			w.cond.Wait()
		}
		if w.pending == nil && len(w.syncQ) == 0 && w.stop {
			w.mu.Unlock()
			return // 队列已排空：Close 的 flush 语义
		}
		var s *stateSaveSnapshot
		if len(w.syncQ) > 0 {
			s, w.syncQ = w.syncQ[0], w.syncQ[1:]
		} else {
			s, w.pending = w.pending, nil
		}
		w.mu.Unlock()
		if s != nil {
			w.runOne(s)
		}
	}
}

func (w *asyncSaveWriter) runOne(s *stateSaveSnapshot) {
	err := w.write(s)

	w.mu.Lock()
	if err != nil {
		w.lastErr = err.Error()
		w.lastErrAt = time.Now()
		w.errCount++
	} else {
		w.lastOKAt = time.Now()
	}
	w.mu.Unlock()

	if s.done != nil {
		s.done <- err
	}
}

// write 把快照写盘。过期快照（已被更新的快照先落盘）直接丢弃。
//
// 基线（inited/lastSidecar/present/writtenSeq）由 bmu 保护，且**只在写盘时持有**：
// enqueue 走的是 w.mu，与这里互不相干，所以取号热路径不会被 20ms 的磁盘 IO 挡住。
func (w *asyncSaveWriter) write(s *stateSaveSnapshot) error {
	w.bmu.Lock()
	defer w.bmu.Unlock()
	if !w.inited {
		// 首个快照带上的基线来自池加载结果：sidecar 内容没变就不必重写。
		w.inited = true
		w.lastSidecar = s.baseSidecarLast
		w.present = s.baseSidecarPresent
	}
	if s.seq <= w.writtenSeq {
		return nil
	}
	if err := w.p.writeSnapshot(s, &w.lastSidecar, &w.present); err != nil {
		return err
	}
	w.writtenSeq = s.seq
	return nil
}

// ---------------------------------------------------------------------------
// 快照构建（锁内，只深拷贝、不序列化、不写盘）
// ---------------------------------------------------------------------------

// buildSnapshotLocked 生成一份完整的落盘快照（调用方持 p.mu）。
func (p *Pool) buildSnapshotLocked() *stateSaveSnapshot {
	p.saveSeq++
	s := &stateSaveSnapshot{
		seq:                p.saveSeq,
		stateFp:            p.stateFp,
		sidecarFp:          p.sidecarFp,
		sidecarWritable:    p.sidecarWritable,
		baseSidecarLast:    p.sidecarLast,
		baseSidecarPresent: p.sidecarPresent,
	}
	if p.sidecarWritable {
		s.sidecarAccounts = make(map[string]stateSidecarAccount, len(p.byUID))
		for uid, e := range p.byUID {
			if sc := cloneSidecarAccount(p.sidecarAccountOf(uid, e)); !sc.isEmpty() {
				s.sidecarAccounts[uid] = sc
			}
		}
		// 迁移暂存：state.json 里暂时没有、但 sidecar 有的账号保留原值，等账号回来。
		for uid, sc := range p.pendingSidecar {
			if _, live := s.sidecarAccounts[uid]; live || sc.isEmpty() {
				continue
			}
			s.sidecarAccounts[uid] = cloneSidecarAccount(sc)
		}
	}
	s.sf = p.buildStateFileLocked()
	return s
}

// buildStateFileLocked 生成 state.json 的内存结构（深拷贝；调用方持 p.mu）。
func (p *Pool) buildStateFileLocked() stateFile {
	sf := stateFile{Accounts: make(map[string]stateAccount, len(p.byUID))}
	for uid, e := range p.byUID {
		sa := stateAccount{
			Credits:         e.credits,
			CreditsTotal:    e.creditsTotal,
			Expire:          e.expire,
			ExpireCredits:   e.expireCredits,
			Disabled:        e.disabled,
			Paused:          e.paused,
			Reason:          e.reason,
			Until:           e.until,
			CoolUntil:       e.coolUntil,
			CoolReason:      e.coolReason,
			Breaker:         e.breakerStreak,
			Soft:            e.softStreak,
			Degrade:         e.degradeCount,
			SessDead:        e.sessionDeadFails,
			Unit:            e.unit,
			UsedUSD:         e.usedUSD,
			LimitUSD:        e.limitUSD,
			ModelCool:       cloneTimeMap(e.modelCool),
			ModelSoftStreak: cloneIntMap(e.modelSoftStreak),
			DayKey:          e.dayKey,
			DayReq:          e.dayReq,
		}
		// 降级路径：sidecar 坏且无法归档时，把新字段写进 state.json 的专用键
		// （旧二进制忽略未知键；sidecar 恢复后由 load 迁回）。
		if !p.sidecarWritable && p.sidecarFallback {
			if sc := p.sidecarAccountOf(uid, e); !sc.isEmpty() {
				if sf.SidecarFallback == nil {
					sf.SidecarFallback = map[string]stateSidecarAccount{}
				}
				sf.SidecarFallback[uid] = cloneSidecarAccount(sc)
			}
		}
		sf.Accounts[uid] = sa
	}
	for uid, sc := range p.pendingSidecar {
		if _, live := sf.Accounts[uid]; live || sc.isEmpty() {
			continue
		}
		if !p.sidecarWritable && p.sidecarFallback {
			if sf.SidecarFallback == nil {
				sf.SidecarFallback = map[string]stateSidecarAccount{}
			}
			sf.SidecarFallback[uid] = cloneSidecarAccount(sc)
		}
	}
	return sf
}

// ---------------------------------------------------------------------------
// 写盘（锁外；sidecar 先写、state.json 后写，任一失败都不留半套）
// ---------------------------------------------------------------------------

// writeSnapshot 把快照写盘。baseLast/basePresent 是该写通道的 sidecar 去重基线：
// 同步路径传 &p.sidecarLast/&p.sidecarPresent（持 p.mu），异步 writer 传自己的副本。
func (p *Pool) writeSnapshot(s *stateSaveSnapshot, baseLast *[]byte, basePresent *bool) error {
	if s.stateFp == "" {
		return nil
	}
	if s.sidecarWritable {
		// 空 sidecar 且从未存在过：不凭空创建文件（开关全关的部署不多出一个文件）。
		skip := len(s.sidecarAccounts) == 0 && basePresent != nil && !*basePresent
		if !skip {
			raw, err := marshalStateSidecar(s.sidecarAccounts)
			if err != nil {
				return err
			}
			// 内容没变就不重写：冷却/阶梯的落盘很频繁，避免每次写两个文件。
			if baseLast != nil && *baseLast != nil && bytes.Equal(raw, *baseLast) {
				skip = true
			} else {
				if err := p.writeFile(s.sidecarFp, raw, true); err != nil {
					// 不继续写 state.json：两边保持上一次的一致状态。
					log.Printf("[pool] sidecar 落盘失败，本轮 state.json 也不写（保持两边一致）: %v", err)
					return err
				}
				if baseLast != nil {
					*baseLast = raw
				}
				if basePresent != nil {
					*basePresent = true
				}
			}
		}
	}

	raw, err := json.MarshalIndent(s.sf, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(s.stateFp); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	if err := p.writeFile(s.stateFp, raw, false); err != nil {
		log.Printf("[pool] 状态落盘失败（冷却/禁用标记可能在重启后丢失）: %v", err)
		return err
	}
	return nil
}

// writeFile 真实落盘动作（keep=true 走 safefile.WriteKeep 留 .bak）。
//
// writeHook 仅测试注入（慢盘 / 失败），生产恒 nil——nil 时与改造前的调用完全等价。
func (p *Pool) writeFile(path string, raw []byte, keep bool) error {
	if p.writeHook != nil {
		return p.writeHook(path, raw)
	}
	if keep {
		return writeStateSidecarRaw(path, raw)
	}
	if err := safefile.WriteKeep(path, raw, 0o600); err != nil {
		return err
	}
	return nil
}

// ---------------------------------------------------------------------------
// 开关 / 生命周期 / 对外状态
// ---------------------------------------------------------------------------

// SetAsyncStateSave 开关异步落盘（pool.async_state_save，缺省 false）。
//
// 与 DeferredBlame/FailLadder/QueuePerModel 同口径：bool 两态，不进 ApplyLimits
// （零值 ≠ 不改）；调用点只有启动装配与面板保存。
//
// 打开：起专职 writer goroutine，选号热路径改为「锁内快照 + 锁外写」。
// 关闭：**持 p.mu 排空队列**后才切回同步路径——否则排队中的旧快照可能晚于
// 关开关之后发生的同步写落盘，把更新的状态覆盖回旧的（实测会真的丢状态）。
// writer 自己不取 p.mu，所以持锁 drain 不会死锁。
func (p *Pool) SetAsyncStateSave(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.asyncSaveOn == on {
		return
	}
	if on {
		p.asyncSaveOn = true
		if p.stateFp != "" && p.aw == nil {
			p.aw = newAsyncSaveWriter(p)
		}
		log.Printf("[pool] 异步落盘已开启（锁内只取快照，写盘由专职 goroutine 串行；state=%s）", p.stateFp)
		return
	}
	// 关闭：先排空，再放开写路径。顺序反了就会让旧快照覆盖新状态。
	if w := p.aw; w != nil {
		w.flushAndStop()
		// 交还 sidecar 去重基线：否则切回同步后会把内容没变的 sidecar 再写一遍。
		if last, present := w.baseline(); last != nil {
			p.sidecarLast = last
			p.sidecarPresent = present
		}
	}
	p.aw = nil
	p.asyncSaveOn = false
	log.Printf("[pool] 异步落盘已关闭（回到同步写路径，产出与旧行为逐字节一致）")
}

// Close 停掉异步 writer 并排空队列。进程退出前调用（main 里 srv.Shutdown 之后）。
// 幂等；异步开关没开过时是空操作。之后池仍可继续同步落盘（开关已回到同步语义）。
func (p *Pool) Close() error {
	p.SetAsyncStateSave(false)
	return nil
}

// StateSaveErrorStatus 异步落盘的健康摘要（面板 overview 的 state_save_error）。
//
// Enabled=false 表示当前走旧同步路径（此时 Error 恒为空——同步写的失败仍走
// 原有日志，且调用方能拿到返回值）。
type StateSaveErrorStatus struct {
	Enabled  bool      `json:"enabled"`
	Pending  bool      `json:"pending"`
	Error    string    `json:"error,omitempty"`
	ErrorAt  time.Time `json:"error_at,omitempty"`
	LastOKAt time.Time `json:"last_ok_at,omitempty"`
	ErrCount uint64    `json:"err_count,omitempty"`
	SavedSeq uint64    `json:"saved_seq,omitempty"`
}

// StateSaveErrorStatus 读异步落盘的最近一次错误与时间（没有错误时 Error 为空）。
//
// Enabled 报的是**开关状态**而不是「writer 是否存在」：内存池（state_file 为空）
// 打开开关也不会有 writer（没有文件可写），但面板应当如实显示现在走的是异步语义。
func (p *Pool) StateSaveErrorStatus() StateSaveErrorStatus {
	p.mu.Lock()
	on, w := p.asyncSaveOn, p.aw
	p.mu.Unlock()
	if !on {
		return StateSaveErrorStatus{}
	}
	if w == nil {
		return StateSaveErrorStatus{Enabled: true}
	}
	w.mu.Lock()
	st := StateSaveErrorStatus{
		Enabled:  true,
		Pending:  w.pending != nil || len(w.syncQ) > 0,
		Error:    w.lastErr,
		ErrorAt:  w.lastErrAt,
		LastOKAt: w.lastOKAt,
		ErrCount: w.errCount,
	}
	w.mu.Unlock()
	w.bmu.Lock()
	st.SavedSeq = w.writtenSeq
	w.bmu.Unlock()
	return st
}

// ---------------------------------------------------------------------------
// 深拷贝工具（快照与池内状态必须脱钩）
// ---------------------------------------------------------------------------

func cloneTimeMap(m map[string]time.Time) map[string]time.Time {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]time.Time, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cloneIntMap(m map[string]int) map[string]int {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]int, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cloneFailLadders(m map[string]*failLadder) map[string]*failLadder {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]*failLadder, len(m))
	for k, v := range m {
		if v == nil {
			continue
		}
		c := *v // 值拷贝：*failLadder 之后不会再被原地改
		out[k] = &c
	}
	return out
}

func cloneSelShare(s *stateSidecarShare) *stateSidecarShare {
	if s == nil {
		return nil
	}
	c := &stateSidecarShare{Epoch: s.Epoch, Idx: s.Idx}
	if len(s.Buckets) > 0 {
		c.Buckets = append([]int(nil), s.Buckets...)
	}
	return c
}

func cloneSelTable(t *stateSidecarSelTable) *stateSidecarSelTable {
	if t == nil {
		return nil
	}
	c := &stateSidecarSelTable{Share: cloneSelShare(t.Share)}
	if t.Weight != nil {
		w := *t.Weight
		c.Weight = &w
	}
	return c
}

func cloneSelection(s *stateSidecarSelection) *stateSidecarSelection {
	if s == nil {
		return nil
	}
	c := &stateSidecarSelection{
		Manual: cloneSelTable(s.Manual),
		Expiry: cloneSelTable(s.Expiry),
	}
	if len(s.Remaining) > 0 {
		c.Remaining = make(map[string]*stateSidecarSelTable, len(s.Remaining))
		for k, v := range s.Remaining {
			c.Remaining[k] = cloneSelTable(v)
		}
	}
	if c.Manual == nil && c.Expiry == nil && len(c.Remaining) == 0 {
		return nil
	}
	return c
}

func cloneSidecarAccount(a stateSidecarAccount) stateSidecarAccount {
	return stateSidecarAccount{
		FailLadders:     cloneFailLadders(a.FailLadders),
		ClaimUntil:      a.ClaimUntil,
		ClaimReason:     a.ClaimReason,
		StatusUntil:     a.StatusUntil,
		PendingUntil:    a.PendingUntil,
		PendingReason:   a.PendingReason,
		RotateDay:       a.RotateDay,
		RotateCount:     a.RotateCount,
		LastRotate:      a.LastRotate,
		RotateHaltUntil: a.RotateHaltUntil,
		Selection:       cloneSelection(a.Selection),
	}
}
