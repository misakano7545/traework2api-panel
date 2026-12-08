package pool

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"traework2api/internal/safefile"
)

// 新增状态的独立、版本化 sidecar（2026-12-07）。
//
// 背景：B（三族退避阶梯）与 D（签到 claim/status 双冷却、设备轮换限频）引入了
// 一批**只属于新策略**的持久化字段。如果继续写进 state.json，回滚到旧二进制时
// 旧版会用自己认识的结构体整份重写 state.json —— 新字段全部丢失，再升回来
// 只能从零累积（退避档位/待确认的签到记忆都没了）。
//
// 所以这些字段搬到与 state.json 同目录的独立文件：
//
//	state.json        → state.sidecar.json
//
// 语义：
//   - 旧二进制只读写 state.json，完全不知道 sidecar 存在 → sidecar 原样保留。
//   - 新二进制启动时先读 state.json（兼容旧版/旧文件的全部字段），再用 sidecar
//     覆盖其中的新字段。state.json 是底稿，sidecar 是新字段的唯一权威。
//   - sidecar 存在但 state.json 里没有某个账号（state.json 被旧版重写/损坏回退）
//     时，条目先缓存在 pendingSidecar，等 Add/SyncToDir 拿到 auth 后再合并。
//   - 写盘顺序：先原子写 sidecar，成功后才写不含新字段的 state.json。任一步失败
//     都不会留下「state.json 已丢新字段、sidecar 还是旧值」的组合。
//   - 版本不认识（未来版本）→ fail-closed：不合并、不覆盖、不改名，日志报清楚，
//     新字段退回写 state.json，保住当前进程的数据；未来版本的文件留给未来二进制。
//   - 主文件损坏/半截 → 尝试 <path>.bak；两边都不可用才把坏文件改名
//     <path>.corrupt-<时间> 留证，然后从空 sidecar 重新开始（safefile 同口径）。
//
// 版本演进：v1 是当前结构。只做**增量字段**时保持 v1（omitempty + 旧二进制/旧版
// sidecar 读不到就按零值）；删字段/改语义必须升版本，让旧二进制走上面的
// fail-closed 路径而不是误读。
const StateSidecarVersion = 1

// stateSidecarFile sidecar 顶层结构。version 必须显式存在；accounts 按 uid 索引。
type stateSidecarFile struct {
	Version  int                            `json:"version"`
	Accounts map[string]stateSidecarAccount `json:"accounts"`
}

// stateSidecarAccount 单个账号的新增状态。字段名沿用原 state.json 的 JSON 键，
// 便于从旧文件迁移，也方便运维直接比对。
type stateSidecarAccount struct {
	FailLadders map[string]*failLadder `json:"fail_ladders,omitempty"`

	ClaimUntil    time.Time `json:"checkin_claim_until,omitempty"`
	ClaimReason   string    `json:"checkin_claim_reason,omitempty"`
	StatusUntil   time.Time `json:"checkin_status_until,omitempty"`
	PendingUntil  time.Time `json:"checkin_pending_until,omitempty"`
	PendingReason string    `json:"checkin_pending_reason,omitempty"`

	RotateDay       string    `json:"checkin_rotate_day,omitempty"`
	RotateCount     int       `json:"checkin_rotate_count,omitempty"`
	LastRotate      time.Time `json:"checkin_last_rotate,omitempty"`
	RotateHaltUntil time.Time `json:"checkin_rotate_halt_until,omitempty"`

	// Selection 选号三表 + 人工权重（方案 C）。纯内存时重启清零，会让
	// 60 秒份额窗/平滑权重/人工权重全部丢失；随 sidecar 一起持久化。
	Selection *stateSidecarSelection `json:"selection,omitempty"`
}

// stateSidecarShare 份额窗的线格式：**只存窗口起点 + 环形桶计数 + 当前桶号**，
// 不存 countAt 之类的派生值。重启后 countAt(now) 按 now-epoch 的差值自然丢弃
// 过期桶，跨重启衰减与进程内语义一致。
type stateSidecarShare struct {
	Epoch   time.Time `json:"epoch,omitempty"`
	Idx     int       `json:"idx,omitempty"`
	Buckets []int     `json:"buckets,omitempty"`
}

// stateSidecarSelTable 单张选号表的线格式：平滑权重 + 份额窗。
// Weight 用指针是为了区分「观测过且值为 0」（例如 remaining 表里已知无额度）
// 与「这个键还没观测过」——float64 的 omitempty 会把两者都变成 0。
type stateSidecarSelTable struct {
	Weight *float64           `json:"weight,omitempty"`
	Share  *stateSidecarShare `json:"share,omitempty"`
}

// stateSidecarSelection 三张表 + manual 权重。manual 表按 uid 键，expiry 表按
// uid 键，remaining 表按 uid+model 复合键——落盘时拆成账号内的一份，避免把
// 别人的状态写进当前账号条目。
type stateSidecarSelection struct {
	Manual    *stateSidecarSelTable            `json:"manual,omitempty"`
	Expiry    *stateSidecarSelTable            `json:"expiry,omitempty"`
	Remaining map[string]*stateSidecarSelTable `json:"remaining,omitempty"` // 键 = 模型名（空模型为 ""）
}

// isEmpty 该账号是否完全没有新增状态。全空时不写条目——开关关闭的账号不会
// 因为 sidecar 机制凭空多出文件内容。
func (a stateSidecarAccount) isEmpty() bool {
	return len(a.FailLadders) == 0 &&
		a.ClaimUntil.IsZero() && a.ClaimReason == "" &&
		a.StatusUntil.IsZero() &&
		a.PendingUntil.IsZero() && a.PendingReason == "" &&
		a.RotateDay == "" && a.RotateCount == 0 &&
		a.LastRotate.IsZero() && a.RotateHaltUntil.IsZero() &&
		a.Selection == nil
}

// SidecarPath 由 state_file 派生 sidecar 路径：同目录，主名相同，后缀
// ".sidecar.json"。例：./data/state.json → ./data/state.sidecar.json。
// 空路径返回空（New("") 的内存池不落盘）。
func SidecarPath(stateFile string) string {
	if stateFile == "" {
		return ""
	}
	dir, base := filepath.Split(stateFile)
	if ext := filepath.Ext(base); ext != "" {
		base = strings.TrimSuffix(base, ext)
	}
	return filepath.Join(dir, base+".sidecar.json")
}

// stateSidecarStatus sidecar 读取结果分类。
type stateSidecarStatus int

const (
	sidecarAbsent       stateSidecarStatus = iota // 文件不存在（首次启动/从未启用新策略）
	sidecarOK                                     // 版本与结构都可读
	sidecarWrongVersion                           // 合法 JSON，但版本不是本二进制认识的
	sidecarUnreadable                             // 主文件坏且没有可用 .bak
)

// stateSidecarLoad readStateSidecar 的结果。
type stateSidecarLoad struct {
	Status   stateSidecarStatus
	Version  int
	Accounts map[string]stateSidecarAccount
	Path     string
	Detail   string
	// Present 文件是否仍然存在（absent=false；坏文件已改名归档=false）。
	Present bool
	// Writable 本进程是否可以安全地覆盖该文件。unknown version / 坏文件改名失败
	// 时为 false —— fail-closed，宁可本次不落盘也不破坏可能更有价值的文件。
	Writable bool
	// Archived 坏文件被改名到的路径（可观测/取证用）。
	Archived string
}

// readStateSidecar 读取并分类 sidecar。任何失败都不返回 error 给主状态加载：
// 调用方按 Status/Writable 决定是否合并、是否继续写 sidecar。
func readStateSidecar(path string) stateSidecarLoad {
	res := stateSidecarLoad{Path: path, Accounts: map[string]stateSidecarAccount{}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		res.Status = sidecarAbsent
		res.Writable = true
		return res
	}
	if err != nil {
		res.Status = sidecarUnreadable
		res.Detail = err.Error()
		return res // 读不了就绝不覆盖
	}
	res.Present = true

	sf, decErr := decodeStateSidecar(raw)
	if decErr == nil {
		res.Version = sf.Version
		if sf.Version != StateSidecarVersion {
			res.Status = sidecarWrongVersion
			res.Detail = fmt.Sprintf("version=%d（本二进制支持 %d）", sf.Version, StateSidecarVersion)
			return res // fail-closed：不合并、不覆盖、不改名
		}
		res.Status = sidecarOK
		res.Accounts = sf.Accounts
		res.Writable = true
		return res
	}

	// 主文件不可用：先试上一代好副本。bak 也可能是未来版本——那同样不能覆盖。
	bakPath := safefile.Bak(path)
	if bakRaw, bakErr := os.ReadFile(bakPath); bakErr == nil {
		if bakSF, bakDecErr := decodeStateSidecar(bakRaw); bakDecErr == nil {
			res.Version = bakSF.Version
			if bakSF.Version != StateSidecarVersion {
				res.Status = sidecarWrongVersion
				res.Detail = fmt.Sprintf("主文件不可用；备份 version=%d（本二进制支持 %d）", bakSF.Version, StateSidecarVersion)
				return res
			}
			log.Printf("WARN: [pool] sidecar %s 不可用（%s），已回退到 %s", path, describeSidecarRaw(raw, decErr), bakPath)
			res.Status = sidecarOK
			res.Accounts = bakSF.Accounts
			res.Detail = "from .bak"
			res.Writable = true
			return res
		}
	}

	archived, archErr := archiveBrokenSidecar(path)
	res.Status = sidecarUnreadable
	res.Detail = describeSidecarRaw(raw, decErr) + "；无可用 .bak"
	if archErr != nil {
		res.Detail += "；坏文件改名失败: " + archErr.Error()
		return res // 改名失败：保留原文件，禁止覆盖
	}
	res.Archived = archived
	res.Present = false // 坏文件已经挪走，下一轮可以从空 sidecar 开始
	res.Writable = true
	return res
}

// decodeStateSidecar 解析成当前结构。JSON 本身合法但字段类型不对也算解析失败。
func decodeStateSidecar(raw []byte) (stateSidecarFile, error) {
	var sf stateSidecarFile
	if err := json.Unmarshal(raw, &sf); err != nil {
		return sf, err
	}
	if sf.Accounts == nil {
		sf.Accounts = map[string]stateSidecarAccount{}
	}
	return sf, nil
}

// describeSidecarRaw 给日志一句话说清楚坏在哪。
func describeSidecarRaw(raw []byte, decErr error) string {
	switch {
	case len(bytes.TrimSpace(raw)) == 0:
		return "是空文件"
	case !json.Valid(raw):
		return "不是合法 JSON"
	default:
		return "结构不合法: " + decErr.Error()
	}
}

// archiveBrokenSidecar 把坏 sidecar 改名成 .corrupt-<时间>（不删除，留取证）。
// 同一秒内多次损坏时追加序号，不覆盖上一份证据。
func archiveBrokenSidecar(path string) (string, error) {
	stamp := time.Now().Format("20060102-150405")
	var lastErr error
	for i := 0; i < 100; i++ {
		dst := path + ".corrupt-" + stamp
		if i > 0 {
			dst += fmt.Sprintf("-%d", i)
		}
		if _, err := os.Stat(dst); err == nil {
			continue
		}
		if err := os.Rename(path, dst); err != nil {
			lastErr = err
			continue
		}
		return dst, nil
	}
	if lastErr == nil {
		lastErr = errors.New("同名 .corrupt 文件过多")
	}
	return "", lastErr
}

// writeStateSidecar 原子写 sidecar（临时文件 fsync 后 rename，上一代留 .bak）。
// 调用方必须保证 path 非空且当前 sidecar 可写。
func writeStateSidecar(path string, accounts map[string]stateSidecarAccount) error {
	raw, err := marshalStateSidecar(accounts)
	if err != nil {
		return err
	}
	return writeStateSidecarRaw(path, raw)
}

// marshalStateSidecar 生成 sidecar 文件内容（固定版本号 + 缩进，便于人工比对）。
func marshalStateSidecar(accounts map[string]stateSidecarAccount) ([]byte, error) {
	if accounts == nil {
		accounts = map[string]stateSidecarAccount{}
	}
	return json.MarshalIndent(stateSidecarFile{
		Version:  StateSidecarVersion,
		Accounts: accounts,
	}, "", "  ")
}

// writeStateSidecarRaw 原子替换 sidecar 文件。
func writeStateSidecarRaw(path string, raw []byte) error {
	if path == "" {
		return errors.New("sidecar path 为空")
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	return safefile.WriteKeep(path, raw, 0o600)
}

// ---------------------------------------------------------------------------
// 与 Pool 的接线
// ---------------------------------------------------------------------------

// sidecarAccountOf 把 entry 里属于 sidecar 的字段抽出来（含该 uid 的三张选号表）。
// 需要 Pool 是为了读 p.sel（选号表按 uid/uid+model 存在池级，不在 entry 上）。
//
// 单账号路径（SaveSidecar/降级通道）用；批量构造快照请用 sidecarAccountOfLocked，
// 它复用一次性分组的选号表，避免每个 uid 全表扫 remaining（O(n²m)）。
func (p *Pool) sidecarAccountOf(uid string, e *entry) stateSidecarAccount {
	return p.sidecarAccountOfLocked(uid, e, p.selectionSidecarByUIDLocked())
}

// sidecarAccountOfLocked 同上，但选号表由调用方一次性分组后传入（selByUID 可 nil）。
// 调用方持 p.mu。
func (p *Pool) sidecarAccountOfLocked(uid string, e *entry, selByUID map[string]*stateSidecarSelection) stateSidecarAccount {
	s := stateSidecarAccount{
		FailLadders:     e.failLadders,
		ClaimUntil:      e.claimUntil,
		ClaimReason:     e.claimReason,
		StatusUntil:     e.statusUntil,
		PendingUntil:    e.pendingUntil,
		PendingReason:   e.pendingReason,
		RotateDay:       e.rotateDay,
		RotateCount:     e.rotateCount,
		LastRotate:      e.lastRotate,
		RotateHaltUntil: e.rotateHaltUntil,
	}
	if selByUID != nil {
		s.Selection = selByUID[uid]
	}
	return s
}

// selectionSidecarOf 抽取该 uid 在 manual/expiry/remaining 三张表里的状态。
// 三张表全空返回 nil（空值不写条目，沿用 isEmpty 口径）。
func (p *Pool) selectionSidecarOf(uid string) *stateSidecarSelection {
	if p.sel == nil {
		return nil
	}
	out := &stateSidecarSelection{}
	if p.sel.manual != nil {
		out.Manual = selTableSidecarOf(p.sel.manual, uid)
	}
	if p.sel.expiry != nil {
		out.Expiry = selTableSidecarOf(p.sel.expiry, uid)
	}
	if p.sel.remaining != nil {
		// remaining 是 uid+model 复合键：只挑当前 uid 的键，按模型名拆开存。
		prefix := uid + "\x00"
		models := map[string]bool{}
		for k := range p.sel.remaining.weight {
			if strings.HasPrefix(k, prefix) {
				models[strings.TrimPrefix(k, prefix)] = true
			}
		}
		for k := range p.sel.remaining.share {
			if strings.HasPrefix(k, prefix) {
				models[strings.TrimPrefix(k, prefix)] = true
			}
		}
		for model := range models {
			if ent := selTableSidecarOf(p.sel.remaining, remainingKey(uid, model)); ent != nil {
				if out.Remaining == nil {
					out.Remaining = map[string]*stateSidecarSelTable{}
				}
				out.Remaining[model] = ent
			}
		}
	}
	if out.Manual == nil && out.Expiry == nil && len(out.Remaining) == 0 {
		return nil
	}
	return out
}

// selTableSidecarOf 单张表单键的线格式。键没观测过（权重无键且份额窗为空）返回 nil。
// 份额窗只写窗口起点 + 桶计数 + 当前桶号，重启后由 countAt(now) 自然衰减。
func selTableSidecarOf(t *selTable, key string) *stateSidecarSelTable {
	if t == nil {
		return nil
	}
	w, hasWeight := t.weight[key]
	r := t.share[key]
	if !hasWeight && (r == nil || r.epoch.IsZero()) {
		return nil
	}
	ent := &stateSidecarSelTable{}
	if hasWeight {
		w := w
		ent.Weight = &w
	}
	if r != nil && !r.epoch.IsZero() {
		share := &stateSidecarShare{Epoch: r.epoch, Idx: r.idx, Buckets: make([]int, shareBuckets)}
		copy(share.Buckets, r.buckets[:])
		ent.Share = share
	}
	return ent
}

// applySidecarAccount 把 sidecar 条目合并进 entry + 选号三表（sidecar 是权威来源）。
// 调用方持 p.mu（或处于构造期）。
func (p *Pool) applySidecarAccount(uid string, e *entry, s stateSidecarAccount) {
	e.applySidecar(s)
	p.applySelectionSidecar(uid, s.Selection)
}

// applySelectionSidecar 恢复该 uid 的三张选号表。份额窗的 epoch 是绝对时间，
// 装载后第一次 countAt(now) 会按停机时长自动丢桶——不需要也不应该在加载时
// 预计算「当前次数」。
func (p *Pool) applySelectionSidecar(uid string, s *stateSidecarSelection) {
	if s == nil {
		return
	}
	if p.sel == nil {
		p.sel = newSelectionState()
	}
	if s.Manual != nil {
		applySelTableSidecar(p.sel.manual, uid, s.Manual)
	}
	if s.Expiry != nil {
		applySelTableSidecar(p.sel.expiry, uid, s.Expiry)
	}
	for model, ent := range s.Remaining {
		if ent == nil {
			continue
		}
		applySelTableSidecar(p.sel.remaining, remainingKey(uid, model), ent)
	}
}

// applySelTableSidecar 恢复单张表的单键。非法 idx 归零、负计数丢弃（fail-closed：
// 坏值退回「没观测过」，绝不把负数带进权重/份额计算）。
func applySelTableSidecar(t *selTable, key string, ent *stateSidecarSelTable) {
	if t == nil || ent == nil {
		return
	}
	// 条目存在且带权重 = 该键观测过：权重 0 也要保留（remaining 的 0 代表「已知无额度」）。
	if ent.Weight != nil {
		t.weight[key] = *ent.Weight
	}
	if ent.Share == nil || ent.Share.Epoch.IsZero() {
		return
	}
	r := &shareRing{epoch: ent.Share.Epoch, idx: ent.Share.Idx}
	if r.idx < 0 || r.idx >= shareBuckets {
		r.idx = 0
	}
	for i := 0; i < shareBuckets && i < len(ent.Share.Buckets); i++ {
		if v := ent.Share.Buckets[i]; v > 0 {
			r.buckets[i] = v
		}
	}
	t.share[key] = r
}

// applySidecar 把 sidecar 条目合并进 entry（sidecar 是这些字段的权威来源）。
// 调用方持 p.mu（或处于构造期）。
func (e *entry) applySidecar(s stateSidecarAccount) {
	e.failLadders = s.FailLadders
	e.claimUntil = s.ClaimUntil
	e.claimReason = s.ClaimReason
	e.statusUntil = s.StatusUntil
	e.pendingUntil = s.PendingUntil
	e.pendingReason = s.PendingReason
	e.rotateDay = s.RotateDay
	e.rotateCount = s.RotateCount
	e.lastRotate = s.LastRotate
	e.rotateHaltUntil = s.RotateHaltUntil
}

// saveSidecarLocked 把当前池内账号的新增状态整体写入 sidecar。
//
// 整体重建（而不是增量改）是「删号清幽灵」的关键：byUID 是账号是否存在的
// 唯一事实，sidecar 里不在 byUID 的条目（除了 pending 的迁移暂存）一律消失。
// 没有任何新增状态且文件从未存在过时**不创建文件**，开关全关的部署不会凭空
// 多出一个 sidecar。调用方持 p.mu。
func (p *Pool) saveSidecarLocked() error {
	if p.sidecarFp == "" || !p.sidecarWritable {
		return nil
	}
	accounts := map[string]stateSidecarAccount{}
	// 选号表一次性按 uid 分组（单遍）：逐 uid 调 sidecarAccountOf 会为每个号
	// 全表扫 remaining，300 号×10 模型实测 11.7ms/op。
	selByUID := p.selectionSidecarByUIDLocked()
	for uid, e := range p.byUID {
		if s := p.sidecarAccountOfLocked(uid, e, selByUID); !s.isEmpty() {
			accounts[uid] = s
		}
	}
	// 迁移暂存：state.json 里暂时没有、但 sidecar 有的账号保留原值，等账号回来。
	// 账号删除/目录扫描确认消失时由 Remove/SyncToDir 清掉，不会永久滞留。
	for uid, s := range p.pendingSidecar {
		if _, live := accounts[uid]; !live && !s.isEmpty() {
			accounts[uid] = s
		}
	}
	if len(accounts) == 0 && !p.sidecarPresent {
		return nil
	}
	raw, err := marshalStateSidecar(accounts)
	if err != nil {
		return err
	}
	// 内容没变就不重写：冷却/阶梯的 saveLocked 很频繁，避免每次写两个文件。
	// 也顺带减少与「旧二进制同时读 state.json」的窗口。
	if p.sidecarLast != nil && bytes.Equal(raw, p.sidecarLast) {
		return nil
	}
	if err := p.writeFile(p.sidecarFp, raw, true); err != nil {
		return err
	}
	p.sidecarLast = raw
	p.sidecarPresent = true
	return nil
}

// adoptPendingSidecarLocked 账号出现（Add/SyncToDir）时合并迁移暂存的条目。
func (p *Pool) adoptPendingSidecarLocked(e *entry, uid string) {
	if s, ok := p.pendingSidecar[uid]; ok {
		p.applySidecarAccount(uid, e, s)
		delete(p.pendingSidecar, uid)
	}
}
