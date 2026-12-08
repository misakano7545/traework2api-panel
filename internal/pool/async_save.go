package pool

// 异步落盘（pool.async_state_save，缺省关）。
//
// 背景：markPickedLocked 在**持有 p.mu** 的情况下调 saveLocked()，而 saveLocked 每次
// 写两个文件（state.json + sidecar），实测 22.6ms/op。选号是每请求推进的热路径，
// 于是取号与释放全被磁盘串行化。现有 selPersistEvery(2s) 节流只降低了频率，
// 没有改变「每次触发仍持锁 20ms」这件事。
//
// 本文件的方案（开关打开时）：
//  1. 锁内只做**深拷贝快照**（不序列化、不写盘），耗时 µs 级；
//  2. 锁外由**单个 writer goroutine** 串行写盘，写入顺序即快照产生顺序；
//  3. 快照带**池级单调 seq**（跨开关不重置），写盘前若已有更大 seq 写成功，
//     旧快照直接丢弃（防旧覆盖新）；
//  4. 队列里**最多积压 1 个异步快照**（新的覆盖旧的），不堆积；
//  5. 运维可见的关键状态（人工权重/删号/禁用/暂停/清冷却/签到闸门）**不走异步**：
//     它们 enqueue 一个同步请求，writer 写完后才返回——语义仍是「调用返回即已落盘」；
//  6. 写失败不静默：打日志并把错误记进 StateSaveErrorStatus()；**下一次写成功会
//     清空 error/error_at**（健康与否只看 error 是否为空，err_count 只做历史累计）；
//  7. 开关打开时**立刻用当前内存快照入队一次**，保证「面板健康」等价于
//     「磁盘已追上内存」（否则 off 期间的内存变更会被掩盖成假绿）；
//  8. Close()（进程退出）先做一次**终态写**，再排空队列后才退出；终态写失败留痕。
//
// 开关关闭（缺省）时 saveLocked 走与改造前完全相同的同步路径，
// 产出文件逐字节一致，行为一个字节都不变。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"traework2api/internal/safefile"
)

// stateSaveSnapshot 一次落盘的完整不可变快照。
//
// 「不可变」是硬约束：快照里的 map / slice 必须与池内状态**完全脱钩**，
// 否则 writer 序列化时另一个 goroutine 正在改 map，轻则内容撕裂、重则 panic。
// 所以下面的字段一律是锁内深拷贝出来的副本。
type stateSaveSnapshot struct {
	// seq 单调递增的落盘序号（跨开关不重置）。writer 用它丢弃迟到的旧快照。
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
// 锁顺序约定：p.mu → w.mu（enqueue 时），writer 只取 w.mu / w.bmu，**从不**回头取
// p.mu，因此不会与池锁形成环。
//
// 对外状态读取（StateSaveErrorStatus）**不取 w.bmu**：慢盘时 w.bmu 会被整段写盘
// 持有（实测 352ms），面板 overview 每轮都要读，必须无阻塞。
type asyncSaveWriter struct {
	p *Pool

	mu   sync.Mutex
	cond *sync.Cond
	// pending 最多 1 个异步快照：新的直接覆盖旧的（不堆积）。
	pending *stateSaveSnapshot
	// syncQ 同步请求队列。调用方（运维操作）持 p.mu 串行，故实际最多 1 个；
	// 用切片是为了「同步请求绝不被异步快照挤掉」。
	syncQ []*stateSaveSnapshot
	// inFlight 正在写盘（run 取出快照到 runOne 结束）。只由 run 改，持 w.mu。
	inFlight bool
	stop     bool
	done     chan struct{}

	// ── writer 私有写盘基线（不持 p.mu，免受池锁影响）──
	// bmu 只保护下面这一组基线；**只在真正写盘时持有**，不挡 enqueue（取号热路径）。
	bmu         sync.Mutex
	inited      bool
	lastSidecar []byte
	present     bool

	// ── 对外健康度（原子量：读侧永不阻塞）──
	writtenSeq atomic.Uint64 // 已成功落盘的最大 seq（跨开关单调）
	errCount   atomic.Uint64 // 累计写失败次数（只增；健康与否看 lastErr 是否为空）
	lastOKNano atomic.Int64  // 最近一次成功写盘的 UnixNano（0 = 还没成功过）

	// lastErr 当前错误（空 = 健康）。由 statusMu 保护，与写盘的 w.bmu 分开。
	statusMu  sync.Mutex
	lastErr   string
	lastErrAt time.Time
	// errSeq 失败水位：最近一次写失败那个快照的 seq。只有「写成功且 seq >= errSeq」
	// 才允许清错——否则队列里更旧的快照陆续写成功会把错误刷掉，而磁盘仍是失败前的内容。
	errSeq uint64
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

// diskSeq 返回已成功落盘的最大 seq（无锁读）。
func (w *asyncSaveWriter) diskSeq() uint64 { return w.writtenSeq.Load() }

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
		w.inFlight = s != nil
		w.mu.Unlock()
		if s != nil {
			w.runOne(s)
		}
		w.mu.Lock()
		w.inFlight = false
		w.mu.Unlock()
	}
}

func (w *asyncSaveWriter) runOne(s *stateSaveSnapshot) {
	wrote, err := w.write(s)
	switch {
	case err != nil:
		w.recordFailure(s.seq, err)
	case wrote:
		w.recordSuccess(s.seq)
		// wrote=false 且 err=nil = 这份快照已被更新的内容覆盖（迟到旧快照）：
		// 它既不是成功写盘也不是失败，**不能**拿它去清错误水位。
	}
	if s.done != nil {
		s.done <- err
	}
}

// recordFailure 记一次写失败，并把「失败水位」推到该快照的 seq。
func (w *asyncSaveWriter) recordFailure(seq uint64, err error) {
	w.statusMu.Lock()
	w.lastErr = err.Error()
	w.lastErrAt = time.Now()
	if seq > w.errSeq {
		w.errSeq = seq
	}
	w.statusMu.Unlock()
	w.errCount.Add(1)
}

// recordSuccess 记一次**真的写进磁盘**的成功。
//
// 只有 seq 不小于「失败水位」时才清错：一次失败之后，队列里那些**更旧**的快照
// 陆续写成功是常态（同步请求插队、积压快照逐个落盘），它们成功并不代表
// 「失败那一次的内容」已经落盘——那时磁盘上仍是失败前的旧内容。
// 无条件 record(nil) 清错会造成短暂假绿：面板 healthy=true，但盘上还留着
// 已经删掉的账号，要等下一轮才纠正。
//
// seq >= errSeq 才清：seq 是池级单调序号、与内存状态一一对应，写盘顺序虽可能
// 乱（同步插队），但「写成功且序号追平失败点」才等价于「失败的内容已落盘」。
func (w *asyncSaveWriter) recordSuccess(seq uint64) {
	w.statusMu.Lock()
	if seq >= w.errSeq {
		w.lastErr = ""
		w.lastErrAt = time.Time{}
	}
	w.statusMu.Unlock()
	w.lastOKNano.Store(time.Now().UnixNano())
}

// write 把快照写盘。返回 (是否真的写了, 错误)。
//
// 返回值第一个分量是给 record 用的：迟到旧快照被丢弃时**不是**成功写盘，
// 不能拿来清错误水位（见 recordSuccess 的注释）。
//
// 基线（inited/lastSidecar/present）由 bmu 保护，且**只在写盘时持有**：
// enqueue 走的是 w.mu，与这里互不相干，所以取号热路径不会被磁盘 IO 挡住。
func (w *asyncSaveWriter) write(s *stateSaveSnapshot) (bool, error) {
	w.bmu.Lock()
	defer w.bmu.Unlock()
	if !w.inited {
		// 首个快照带上的基线来自池加载结果：sidecar 内容没变就不必重写。
		w.inited = true
		w.lastSidecar = s.baseSidecarLast
		w.present = s.baseSidecarPresent
	}
	if s.seq <= w.writtenSeq.Load() {
		return false, nil // 已有更新的内容落盘：这份是迟到的旧快照
	}
	if err := w.p.writeSnapshot(s, &w.lastSidecar, &w.present); err != nil {
		return false, err
	}
	w.writtenSeq.Store(s.seq)
	return true, nil
}

// ---------------------------------------------------------------------------
// 快照构建（锁内，只深拷贝、不序列化、不写盘）
// ---------------------------------------------------------------------------

// nextSaveSeq 分配下一个落盘序号。**池级**且跨开关不重置：开关关掉再打开，
// saved_seq 仍然单调，运维看到的进度不会倒退（否则"磁盘追上内存"的判据会失真）。
// 调用方持 p.mu。
func (p *Pool) nextSaveSeq() uint64 {
	return p.saveSeq.Add(1)
}

// buildSnapshotLocked 生成一份完整的落盘快照（调用方持 p.mu）。
//
// 只做一遍深拷贝：sidecar 与 state.json 用同一份「已拷贝好的 sidecar 条目」，
// 避免对每个 uid 重复扫描选号表（旧实现 selectionSidecarOf 对每个 uid 全表扫
// remaining，300 号 × 10 模型实测 11.7ms/op 且整段在锁内）。
func (p *Pool) buildSnapshotLocked() *stateSaveSnapshot {
	s := &stateSaveSnapshot{
		seq:                p.nextSaveSeq(),
		stateFp:            p.stateFp,
		sidecarFp:          p.sidecarFp,
		sidecarWritable:    p.sidecarWritable,
		baseSidecarLast:    p.sidecarLast,
		baseSidecarPresent: p.sidecarPresent,
	}
	// 选号表一次性按 uid 分组（O(键数)），供所有账号复用。
	selByUID := p.selectionSidecarByUIDLocked()

	sidecar := make(map[string]stateSidecarAccount, len(p.byUID))
	for uid, e := range p.byUID {
		if sc := cloneSidecarAccount(p.sidecarAccountOfLocked(uid, e, selByUID)); !sc.isEmpty() {
			sidecar[uid] = sc
		}
	}
	// 迁移暂存：state.json 里暂时没有、但 sidecar 有的账号保留原值，等账号回来。
	for uid, sc := range p.pendingSidecar {
		if _, live := sidecar[uid]; live || sc.isEmpty() {
			continue
		}
		sidecar[uid] = cloneSidecarAccount(sc)
	}
	if p.sidecarWritable {
		s.sidecarAccounts = sidecar
	}

	s.sf = p.buildStateFileLocked(sidecar)
	return s
}

// buildStateFileLocked 生成 state.json 的内存结构（深拷贝；调用方持 p.mu）。
//
// sidecar 参数是 buildSnapshotLocked 已经拷好的条目：降级路径（sidecar 不可写）
// 要把它塞进 state.json 的 sidecar_fallback，直接复用同一份拷贝，不再重复扫描。
func (p *Pool) buildStateFileLocked(sidecar map[string]stateSidecarAccount) stateFile {
	sf := stateFile{Accounts: make(map[string]stateAccount, len(p.byUID))}
	for uid, e := range p.byUID {
		sf.Accounts[uid] = stateAccount{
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
	}
	// 降级路径：sidecar 坏且无法归档时，把新字段写进 state.json 的专用键
	// （旧二进制忽略未知键；sidecar 恢复后由 load 迁回）。
	if !p.sidecarWritable && p.sidecarFallback && len(sidecar) > 0 {
		sf.SidecarFallback = make(map[string]stateSidecarAccount, len(sidecar))
		for uid, sc := range sidecar {
			sf.SidecarFallback[uid] = sc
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

// SetAsyncStateSave 开关异步落盘（公开签名保持不变：错误只落日志）。
//
// 与 DeferredBlame/FailLadder/QueuePerModel 同口径：bool 两态，不进 ApplyLimits
// （零值 ≠ 不改）；调用点只有启动装配与面板保存。
//
// 打开：起专职 writer goroutine，**并立刻用当前内存快照入队一次**——否则 off 期间
// 累积的内存变更不会被写盘，「面板健康」就成了假绿（磁盘落后于内存却报绿）。
// 同时把池内 sidecar 基线交给 writer，避免它按旧基线误判「内容没变」。
//
// 关闭：**持 p.mu 排空队列 + 做一次终态写**后才切回同步路径——否则排队中的旧快照
// 可能晚于关开关之后发生的同步写落盘，把更新的状态覆盖回旧的；终态写保证
// 「最后一次成功写之后的变更」不会因为写失败而随开关关闭一起丢。
// writer 自己不取 p.mu，所以持锁 drain 不会死锁。
func (p *Pool) SetAsyncStateSave(on bool) {
	if err := p.setAsyncStateSave(on); err != nil {
		log.Printf("[pool] 异步落盘开关切换失败: %v", err)
	}
}

// setAsyncStateSave 是开关的真正实现。返回值只在**关闭**路径可能非空：
// 终态写（或排空时最后一次写）失败。Close 用它把错误交给进程退出路径；
// SetAsyncStateSave 保持旧行为（错误已在上面与下面各记一条日志）。
func (p *Pool) setAsyncStateSave(on bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.asyncSaveOn.Load() == on {
		return nil
	}
	if on {
		p.asyncSaveOn.Store(true)
		if p.stateFp != "" && p.loadWriter() == nil {
			w := newAsyncSaveWriter(p)
			w.setBaseline(p.sidecarLast, p.sidecarPresent)
			p.awMu.Lock()
			p.aw = w
			p.awMu.Unlock()
			// 补写一次当前内存：让 writtenSeq 从「磁盘实际内容」起步。
			// 用同步请求（等它写完）而不是异步入队：开关返回后必须已经对齐，
			// 否则紧接着读 StateSaveErrorStatus 仍会看到假绿窗口。
			if err := w.enqueueSync(p.buildSnapshotLocked()); err != nil {
				log.Printf("[pool] 异步落盘开启时的首次补写失败（磁盘落后于内存）: %v", err)
			}
		}
		log.Printf("[pool] 异步落盘已开启（锁内只取快照，写盘由专职 goroutine 串行；state=%s）", p.stateFp)
		return nil
	}
	// 关闭：先终态写 + 排空，再放开写路径。顺序反了就会让旧快照覆盖新状态。
	var closeErr error
	if w := p.loadWriter(); w != nil {
		// 终态写：把「最后一次成功写之后的变更」补上（失败由 writer 记进健康度，
		// 这里再打一条日志，因为接下来要切回同步路径，面板可能不再看这个字段）。
		if p.stateFp != "" {
			if err := w.enqueueSync(p.buildSnapshotLocked()); err != nil {
				log.Printf("[pool] 关闭异步落盘时的终态写失败（状态可能停在旧值）: %v", err)
				// 带状态文件名：调用方（Close → 进程退出）只有这一条错误可依。
				closeErr = fmt.Errorf("异步落盘关闭时终态写失败（%s）: %w", p.stateFp, err)
			}
		}
		w.flushAndStop()
		// 交还 sidecar 去重基线：否则切回同步后会把内容没变的 sidecar 再写一遍。
		if last, present := w.baseline(); last != nil {
			p.sidecarLast = last
			p.sidecarPresent = present
		}
		// 记下最后一次错误（同步路径没有健康度字段，至少让日志说清楚）。
		if st := w.status(); st.Error != "" {
			log.Printf("[pool] 异步落盘关闭前最后一次写失败: %s (%s)", st.Error, st.ErrorAt.Format(time.RFC3339))
			if closeErr == nil {
				closeErr = fmt.Errorf("异步落盘关闭前最后一次写失败（%s）: %s", p.stateFp, st.Error)
			}
		}
	}
	p.awMu.Lock()
	p.aw = nil
	p.awMu.Unlock()
	p.asyncSaveOn.Store(false)
	log.Printf("[pool] 异步落盘已关闭（回到同步写路径，产出与旧行为逐字节一致）")
	return closeErr
}

// Close 停掉异步 writer 并排空队列。进程退出前调用（main 里 srv.Shutdown 之后）。
// 幂等；异步开关没开过时是空操作。之后池仍可继续同步落盘（开关已回到同步语义）。
//
// 返回值 = 关闭路径的写盘错误（终态写/排空时最后一次写失败）。旧实现调用
// SetAsyncStateSave(false) 后**恒返回 nil**，进程退出时磁盘停在失败前也没人知道。
func (p *Pool) Close() error {
	return p.setAsyncStateSave(false)
}

// StateSaveErrorStatus 异步落盘的健康摘要（面板 overview 的 state_save_error）。
//
// 语义约定（前端/外部监控按此判读）：
//   - error 非空 = **当前**不健康（最近一次写盘失败且之后还没成功过）；
//   - error 为空 = 当前健康；err_count 只是历史累计失败次数，不代表现在有病；
//   - saved_seq 跨开关单调递增（只在成功落盘后推进）；
//   - pending 包含「排队中」与「正在写」两种。
//
// Enabled=false 表示当前走旧同步路径（此时 Error 恒为空——同步写的失败仍走
// 原有日志，且调用方能拿到返回值）。
type StateSaveErrorStatus struct {
	Enabled  bool      `json:"enabled"`
	Pending  bool      `json:"pending"`
	Writing  bool      `json:"writing"`
	Healthy  bool      `json:"healthy"`
	Lagging  bool      `json:"lagging"`
	Error    string    `json:"error,omitempty"`
	ErrorAt  time.Time `json:"error_at,omitempty"`
	LastOKAt time.Time `json:"last_ok_at,omitempty"`
	ErrCount uint64    `json:"err_count,omitempty"`
	SavedSeq uint64    `json:"saved_seq,omitempty"`
	// ErrSeq 失败水位（最近一次写失败的快照序号，0 = 没失败过）。
	// SavedSeq < ErrSeq 且 Error != "" → 磁盘仍停在失败前的内容。
	ErrSeq uint64 `json:"err_seq,omitempty"`
	// CatchingUp：最近一次写盘成功、但序号还没追平失败点（正在自愈，尚不可信）。
	CatchingUp bool `json:"catching_up,omitempty"`
}

// fillDerived 由 saved_seq / 内存最新 seq 推出「磁盘是否已追上内存」。
// lagging 是外部监控真正该看的那一位：只读 error 会把「还没写到的正常落后」
// 误判成健康，也会把「写失败但队列空」漏掉（那要看 error）。
func (s *StateSaveErrorStatus) fillDerived(memSeq uint64) {
	s.Healthy = s.Error == ""
	s.Lagging = memSeq > s.SavedSeq
	// catching_up：最近写盘是成功的，但内容还落后于失败点（磁盘仍停在失败前状态）。
	// 与「纯失败」区分开：前者是正在自愈的路上，后者是压根没写进去。
	s.CatchingUp = s.Error != "" && s.ErrSeq != 0 && s.SavedSeq < s.ErrSeq
}

// StateSaveErrorStatus 读异步落盘的健康摘要。**无阻塞**：不取写盘锁（w.bmu），
// 慢盘时也不会拖住 overview（旧实现在 20ms 慢盘下实测阻塞 352ms）。
//
// Enabled 报的是**开关状态**而不是「writer 是否存在」：内存池（state_file 为空）
// 打开开关也不会有 writer（没有文件可写），但面板应当如实显示现在走的是异步语义。
func (p *Pool) StateSaveErrorStatus() StateSaveErrorStatus {
	if !p.asyncSaveOn.Load() {
		return StateSaveErrorStatus{}
	}
	w := p.loadWriter()
	if w == nil {
		return StateSaveErrorStatus{Enabled: true}
	}
	st := w.status()
	st.Enabled = true
	st.fillDerived(p.saveSeq.Load())
	return st
}

// loadWriter 读 writer 句柄。用单独的小锁而不是 p.mu：开关切换是低频人工动作，
// 读侧（overview 每轮轮询）不该被落盘路径占住的池锁连坐。
func (p *Pool) loadWriter() *asyncSaveWriter {
	p.awMu.Lock()
	w := p.aw
	p.awMu.Unlock()
	return w
}

// status 读 writer 的健康度（无写盘锁）。调用方自行补 Enabled。
func (w *asyncSaveWriter) status() StateSaveErrorStatus {
	w.mu.Lock()
	writing := w.inFlight
	pending := w.pending != nil || len(w.syncQ) > 0 || writing
	w.mu.Unlock()

	w.statusMu.Lock()
	errStr, errAt, errSeq := w.lastErr, w.lastErrAt, w.errSeq
	w.statusMu.Unlock()

	st := StateSaveErrorStatus{
		Pending:  pending,
		Writing:  writing,
		Error:    errStr,
		ErrorAt:  errAt,
		ErrCount: w.errCount.Load(),
		SavedSeq: w.writtenSeq.Load(),
		ErrSeq:   errSeq,
	}
	if ns := w.lastOKNano.Load(); ns != 0 {
		st.LastOKAt = time.Unix(0, ns)
	}
	return st
}

// ---------------------------------------------------------------------------
// 选号表快照（单遍分组，避免「每个 uid 全表扫 remaining」的 O(n²m)）
// ---------------------------------------------------------------------------

// selectionSidecarByUIDLocked 一次性把三张选号表按 uid 分组（调用方持 p.mu）。
//
// 旧实现 selectionSidecarOf(uid) 对每个 uid 扫一遍 remaining 的全部键，
// 300 号 × 10 模型实测 11.7ms/op 且整段在锁内——异步落盘锁内成本被它吃光。
// 这里改成单遍：manual/expiry 直接按 uid 取，remaining 扫一次键、按 "uid\x00model"
// 拆开归到各自 uid，总复杂度 O(键数)。
func (p *Pool) selectionSidecarByUIDLocked() map[string]*stateSidecarSelection {
	if p.sel == nil {
		return nil
	}
	out := make(map[string]*stateSidecarSelection, len(p.byUID))

	get := func(uid string) *stateSidecarSelection {
		s := out[uid]
		if s == nil {
			s = &stateSidecarSelection{}
			out[uid] = s
		}
		return s
	}

	if p.sel.manual != nil {
		for uid := range p.byUID {
			if ent := selTableSidecarOf(p.sel.manual, uid); ent != nil {
				get(uid).Manual = ent
			}
		}
	}
	if p.sel.expiry != nil {
		for uid := range p.byUID {
			if ent := selTableSidecarOf(p.sel.expiry, uid); ent != nil {
				get(uid).Expiry = ent
			}
		}
	}
	if p.sel.remaining != nil {
		// 只遍历一次键：remaining 的键是 uid+"\x00"+model。
		for key := range p.sel.remaining.weight {
			uid, model, ok := splitRemainingKey(key)
			if !ok {
				continue
			}
			if ent := selTableSidecarOf(p.sel.remaining, key); ent != nil {
				s := get(uid)
				if s.Remaining == nil {
					s.Remaining = map[string]*stateSidecarSelTable{}
				}
				s.Remaining[model] = ent
			}
		}
		for key := range p.sel.remaining.share {
			uid, model, ok := splitRemainingKey(key)
			if !ok {
				continue
			}
			s := get(uid)
			if s.Remaining != nil {
				if _, has := s.Remaining[model]; has {
					continue // weight 那轮已经收进来了
				}
			}
			if ent := selTableSidecarOf(p.sel.remaining, key); ent != nil {
				if s.Remaining == nil {
					s.Remaining = map[string]*stateSidecarSelTable{}
				}
				s.Remaining[model] = ent
			}
		}
	}
	// 空条目一律去掉（沿用 isEmpty 口径：没观测过就不写键）。
	for uid, s := range out {
		if s.Manual == nil && s.Expiry == nil && len(s.Remaining) == 0 {
			delete(out, uid)
		}
	}
	return out
}

// splitRemainingKey 拆 "uid\x00model"。
//
// model 允许为空串（显式取号/健康检查没有模型维度，键就是 "uid\x00"）——
// 这一档必须保留：旧实现按前缀切分，空模型键是能存下来的，漏了等于重启丢权重。
func splitRemainingKey(key string) (uid, model string, ok bool) {
	i := strings.IndexByte(key, '\x00')
	if i <= 0 {
		return "", "", false
	}
	return key[:i], key[i+1:], true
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
