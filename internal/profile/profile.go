// Package profile 按 UID 保存本地面板资料（备注名 / 分组）。
//
// 为什么不写进凭证文件（auths/trae-*.json）：
//   - auth.saveAtomicLocked 是**白名单重建**：整份文件用 map 重新拼装后再落盘，
//     卖家凭证里任何我们不认识的扩展字段都会在下一次 token 刷新时被丢掉；
//   - Auth.mu 是**对象级**锁，挡不住「两个 *Auth 指向同一路径」时的互相覆盖，
//     而 Pool.Add/SyncToDir 会替换 e.a，旧指针仍可能把旧快照写回去。
//
// 为什么不写进 state.json：池状态是运行态，账号从池里移除（或用户重置换状态）
// 会把资料一起带走；而备注/分组是用户手工维护的**资产**，不该被运维动作抹掉。
//
// 所以资料独立落 data/profiles.json，按 UID 索引，与凭证、状态三条链路互不干扰。
package profile

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"traework2api/internal/safefile"
)

// 校验上限（按 rune 计，先 TrimSpace 再计数）。
const (
	MaxRemarkRunes = 64
	MaxGroupRunes  = 32
)

// 未分组筛选用值：真实分组名不允许为空，所以不会与它冲突。
const UngroupedFilter = "__ungrouped__"

// Entry 单个账号的资料。
type Entry struct {
	Remark string `json:"remark,omitempty"`
	Group  string `json:"group,omitempty"`
}

// Empty 报告这条资料是否什么都没设（用于 prune，避免文件里堆空对象）。
func (e Entry) Empty() bool { return e.Remark == "" && e.Group == "" }

// file 落盘结构。带版本号，方便以后加字段时判断。
type file struct {
	Version int              `json:"version"`
	Saved   string           `json:"saved,omitempty"`
	Entries map[string]Entry `json:"entries"`
}

const fileVersion = 1

// Store 并发安全的资料库。所有写操作先落盘再发布到内存：落盘失败时调用方拿到
// error，面板不会看到「内存改了但磁盘没写」的假成功。
type Store struct {
	mu      sync.RWMutex
	path    string
	entries map[string]Entry
}

// New 创建资料库。path 为空时只存内存（测试用，不落盘）。
func New(path string) *Store {
	s := &Store{path: path, entries: map[string]Entry{}}
	if path != "" {
		s.load()
	}
	return s
}

// load 读盘。文件不存在是常态（首次运行）；读不出来只记日志后按空资料启动——
// 资料缺失只影响显示，不该拦住网关服务起来。
func (s *Store) load() {
	raw, err := safefile.Read(s.path, validFile)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("[profile] 资料文件 %s 读不出来（按空资料启动，重新保存会覆盖）: %v", s.path, err)
		}
		return
	}
	var f file
	if err := json.Unmarshal(raw, &f); err != nil {
		log.Printf("[profile] 资料文件 %s 解析失败（按空资料启动）: %v", s.path, err)
		return
	}
	for uid, e := range f.Entries {
		uid = strings.TrimSpace(uid)
		if uid == "" || e.Empty() {
			continue
		}
		s.entries[uid] = e
	}
	log.Printf("[profile] 已加载 %d 条账号资料（%s）", len(s.entries), s.path)
}

func validFile(b []byte) bool {
	var f file
	return json.Unmarshal(b, &f) == nil
}

// Get 取单个账号资料（缺失返回零值）。
func (s *Store) Get(uid string) Entry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.entries[strings.TrimSpace(uid)]
}

// Snapshot 返回全部资料的副本（uid → Entry），供 overview 批量填充。
func (s *Store) Snapshot() map[string]Entry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]Entry, len(s.entries))
	for uid, e := range s.entries {
		out[uid] = e
	}
	return out
}

// Groups 返回当前出现过的分组名（去重、去空、按字典序），供面板筛选下拉。
func (s *Store) Groups() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	seen := map[string]bool{}
	out := make([]string, 0, len(s.entries))
	for _, e := range s.entries {
		if e.Group == "" || seen[e.Group] {
			continue
		}
		seen[e.Group] = true
		out = append(out, e.Group)
	}
	sort.Strings(out)
	return out
}

// Patch 局部更新一个账号的资料。指针为 nil 表示「本次不改这个字段」，
// 指向空串表示「清空」。两个字段都为 nil 时返回 ErrNoChange。
// 先落盘、成功后才更新内存：不会出现内存与磁盘不一致。
func (s *Store) Patch(uid string, remark, group *string) (Entry, error) {
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return Entry{}, fmt.Errorf("%w: uid 为空", ErrBadRequest)
	}
	if remark == nil && group == nil {
		return Entry{}, fmt.Errorf("%w: 没有要修改的字段", ErrNoChange)
	}
	nextRemark, err := normalize(*firstNonNil(remark, ""), MaxRemarkRunes, "备注名")
	if err != nil {
		return Entry{}, err
	}
	nextGroup, err := normalize(*firstNonNil(group, ""), MaxGroupRunes, "分组")
	if err != nil {
		return Entry{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.entries[uid]
	next := cur
	if remark != nil {
		next.Remark = nextRemark
	}
	if group != nil {
		next.Group = nextGroup
	}
	if next == cur {
		return cur, nil // 无实际变化，不写盘
	}

	candidate := make(map[string]Entry, len(s.entries)+1)
	for k, v := range s.entries {
		candidate[k] = v
	}
	if next.Empty() {
		delete(candidate, uid)
	} else {
		candidate[uid] = next
	}
	if err := s.saveLocked(candidate); err != nil {
		return Entry{}, err
	}
	s.entries = candidate
	return next, nil
}

// Remove 删除一个账号的资料（账号被删时调用）。落盘失败不阻塞删除流程，只记日志。
func (s *Store) Remove(uid string) {
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.entries[uid]; !ok {
		return
	}
	candidate := make(map[string]Entry, len(s.entries))
	for k, v := range s.entries {
		if k != uid {
			candidate[k] = v
		}
	}
	if err := s.saveLocked(candidate); err != nil {
		log.Printf("[profile] 删除 %s 的资料落盘失败: %v", uid, err)
		return
	}
	s.entries = candidate
}

// Prune 剔除已不在账号池里的资料（启动对齐 + 面板删除账号后清理）。
// 账号文件被手工删掉时，资料不该永远留在文件里排队等下一次 UID 撞上。
func (s *Store) Prune(live map[string]bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	candidate := make(map[string]Entry, len(s.entries))
	dropped := 0
	for uid, e := range s.entries {
		if live[uid] {
			candidate[uid] = e
			continue
		}
		dropped++
	}
	if dropped == 0 {
		return 0
	}
	if err := s.saveLocked(candidate); err != nil {
		log.Printf("[profile] 清理 %d 条孤儿资料落盘失败: %v", dropped, err)
		return 0
	}
	s.entries = candidate
	return dropped
}

// saveLocked 原子落盘（调用方持写锁）。path 为空 = 纯内存模式，直接成功。
func (s *Store) saveLocked(entries map[string]Entry) error {
	if s.path == "" {
		return nil
	}
	f := file{Version: fileVersion, Entries: entries}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(s.path); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	// WriteKeep：上一代留成 .bak，临时文件 fsync 后 rename（掉电不留全零文件）。
	if err := safefile.WriteKeep(s.path, raw, 0o600); err != nil {
		return fmt.Errorf("保存账号资料失败: %w", err)
	}
	return nil
}

// 错误分类，供 handler 映射 HTTP 状态码。
var (
	ErrBadRequest = errors.New("bad request")
	ErrNoChange   = errors.New("no change")
)

// normalize 校验并归一化一个资料字段：TrimSpace → 拒绝控制字符/换行 → 按 rune 计长。
// 空串是合法值（表示清空）。
func normalize(v string, limit int, label string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", nil
	}
	for _, r := range v {
		// 单行名称：换行/制表/其他控制字符会破坏面板表格与日志行。
		if r == '\n' || r == '\r' || r == '\t' || unicode.IsControl(r) {
			return "", fmt.Errorf("%w: %s不能包含换行或控制字符", ErrBadRequest, label)
		}
	}
	if !utf8.ValidString(v) {
		return "", fmt.Errorf("%w: %s不是合法的 UTF-8", ErrBadRequest, label)
	}
	if n := utf8.RuneCountInString(v); n > limit {
		return "", fmt.Errorf("%w: %s最多 %d 个字符（当前 %d）", ErrBadRequest, label, limit, n)
	}
	return v, nil
}

func firstNonNil(p *string, fallback string) *string {
	if p != nil {
		return p
	}
	return &fallback
}
