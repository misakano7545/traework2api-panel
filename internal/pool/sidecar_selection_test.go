package pool

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"traework2api/internal/auth"
)

// ── 选号三表 + 人工权重持久化 ──────────────────────────────────────────
//
// 旧实现三张表与 SetManualWeight 只在内存：重启后 60 秒份额窗、平滑权重、
// 人工权重全部清零，同一天里重启一次流量就会重新打爆同一个号。
//
// 两面覆盖：
//   - 该拦的拦住：空状态不写条目；坏 sidecar 不合并、不崩、不把负数带进计算。
//   - 不该拦的放行：三表与人工权重要能完整读写；份额窗跨重启按绝对时间正确衰减。

func sidecarTestPool(t *testing.T, fp string) *Pool {
	t.Helper()
	p := New(fp)
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at-u1"})
	p.SetCredits("u1", 1000)
	p.SetSelectionPipeline(true)
	return p
}

// 重启后三表（manual/expiry/remaining）与人工权重、份额窗计数都保留。
func TestSelectionStateSurvivesRestart(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "state.json")
	p := sidecarTestPool(t, fp)

	now := time.Now()
	p.mu.Lock()
	p.sel.manual.weight["u1"] = 2.5
	p.sel.manual.notePick("u1", now)
	p.sel.expiry.observe("u1", 1.8)
	p.sel.expiry.notePick("u1", now)
	rem := remainingKey("u1", "m1")
	p.sel.remaining.observe(rem, 2.2)
	p.sel.remaining.notePick(rem, now)
	emptyModel := remainingKey("u1", "")
	p.sel.remaining.observe(emptyModel, 1.4)
	err := p.saveLocked()
	p.mu.Unlock()
	if err != nil {
		t.Fatalf("saveLocked: %v", err)
	}

	p2 := New(fp)
	if got := p2.ManualWeight("u1"); got != 2.5 {
		t.Fatalf("重启后人工权重应保留 2.5，got %v", got)
	}
	p2.mu.RLock()
	defer p2.mu.RUnlock()
	if got := p2.sel.manual.count("u1", now); got != 1 {
		t.Fatalf("manual 份额窗计数应保留 1，got %d", got)
	}
	if got := p2.sel.expiry.weight["u1"]; got != 1.8 {
		t.Fatalf("expiry 平滑权重应保留 1.8，got %v", got)
	}
	if got := p2.sel.expiry.count("u1", now); got != 1 {
		t.Fatalf("expiry 份额窗计数应保留 1，got %d", got)
	}
	if got := p2.sel.remaining.weight[rem]; got != 2.2 {
		t.Fatalf("remaining 权重应保留 2.2，got %v", got)
	}
	if got := p2.sel.remaining.count(rem, now); got != 1 {
		t.Fatalf("remaining 份额窗计数应保留 1，got %d", got)
	}
	if got := p2.sel.remaining.weight[emptyModel]; got != 1.4 {
		t.Fatalf("空模型键的权重应保留 1.4，got %v", got)
	}
	// 存的是窗口起点（绝对时间）而不是派生次数：65 秒后同一份状态自然归零。
	if got := p2.sel.remaining.count(rem, now.Add(65*time.Second)); got != 0 {
		t.Fatalf("份额窗应跨重启按时间衰减，65s 后 got %d", got)
	}
}

// 空状态不写条目；有状态才写；清空后条目消失。两个号对比，避免「整份文件写不写」
// 掩盖「某个号被误写/漏写」。
func TestSelectionSidecarOmitsEmptyEntries(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "state.json")
	p := sidecarTestPool(t, fp)
	p.Add(&auth.Auth{UID: "u2", AccessToken: "at-u2"})
	p.SetCredits("u2", 1000)

	p.mu.Lock()
	err := p.saveLocked()
	p.mu.Unlock()
	if err != nil {
		t.Fatalf("saveLocked: %v", err)
	}
	if _, err := os.Stat(SidecarPath(fp)); !os.IsNotExist(err) {
		t.Fatalf("全空状态不该创建 sidecar，stat err=%v", err)
	}

	p.SetManualWeight("u1", 0.8)
	sc := readStateSidecar(SidecarPath(fp))
	if sc.Status != sidecarOK {
		t.Fatalf("有状态后 sidecar 应可读，got %+v", sc)
	}
	s, ok := sc.Accounts["u1"]
	if !ok || s.Selection == nil || s.Selection.Manual == nil || s.Selection.Manual.Weight == nil {
		t.Fatalf("u1 的人工权重应写入 sidecar: %+v", sc.Accounts)
	}
	if _, ok := sc.Accounts["u2"]; ok {
		t.Fatalf("没有任何状态的 u2 不该写条目: %+v", sc.Accounts)
	}

	p.SetManualWeight("u1", 0)
	sc = readStateSidecar(SidecarPath(fp))
	if _, ok := sc.Accounts["u1"]; ok {
		t.Fatalf("清空人工权重后条目应消失: %+v", sc.Accounts)
	}
}

// 坏 sidecar：不合并、不崩、留取证；归档后新状态能正常写（放行面）。
func TestSelectionSidecarCorruptFailsClosed(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	p := sidecarTestPool(t, fp)
	p.SetManualWeight("u1", 3.5)
	sp := SidecarPath(fp)
	if _, err := os.Stat(sp); err != nil {
		t.Fatalf("前置失败：sidecar 未生成: %v", err)
	}
	if err := os.WriteFile(sp, []byte("{这不是 JSON"), 0o600); err != nil {
		t.Fatal(err)
	}

	p2 := New(fp)
	if got := p2.ManualWeight("u1"); got != 0 {
		t.Fatalf("坏 sidecar 不该被合并，got 人工权重 %v", got)
	}
	if got := p2.Pick(); got == nil || got.UID != "u1" {
		t.Fatalf("主状态必须仍可用，Pick got %v", got)
	}
	p2.Release("u1")
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "state.sidecar.json.corrupt-") {
			found = true
		}
	}
	if !found {
		t.Fatalf("坏 sidecar 应改名留证: %v", ents)
	}

	// 放行面：归档后写入新状态要成功，且能被下一次启动读回。
	p2.SetManualWeight("u1", 1.25)
	sc := readStateSidecar(sp)
	if sc.Status != sidecarOK {
		t.Fatalf("归档后应恢复可写可读，got %+v", sc)
	}
	if s := sc.Accounts["u1"].Selection; s == nil || s.Manual == nil || s.Manual.Weight == nil || *s.Manual.Weight != 1.25 {
		t.Fatalf("新写入的人工权重不对: %+v", sc.Accounts["u1"])
	}
	p3 := New(fp)
	if got := p3.ManualWeight("u1"); got != 1.25 {
		t.Fatalf("重新写入后重启应读回 1.25，got %v", got)
	}
}

// 语义垃圾（idx 越界 / 负数桶 / 超长桶数组）不能让加载 panic，也不能把负数
// 带进权重/份额；非法值退回「没观测过」。
func TestSelectionSidecarSanitizesBadValues(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	p := sidecarTestPool(t, fp)
	p.mu.Lock()
	err := p.saveLocked()
	p.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	// 用结构体序列化构造，避免手写 JSON 的括号错误。
	w15, w05 := 1.5, 0.5
	bad := stateSidecarFile{
		Version: StateSidecarVersion,
		Accounts: map[string]stateSidecarAccount{
			"u1": {Selection: &stateSidecarSelection{
				Expiry: &stateSidecarSelTable{Weight: &w15},
				Remaining: map[string]*stateSidecarSelTable{
					"m1": {
						Weight: &w05,
						Share: &stateSidecarShare{
							Epoch:   time.Now(),
							Idx:     999,
							Buckets: []int{-3, 2, 1, 1, 1, 1, 1, 1},
						},
					},
				},
			}},
		},
	}
	raw, err := json.Marshal(bad)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(SidecarPath(fp), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	p2 := New(fp) // 不得 panic
	p2.mu.RLock()
	defer p2.mu.RUnlock()
	if got := p2.sel.expiry.weight["u1"]; got != 1.5 {
		t.Fatalf("合法权重应保留，got %v", got)
	}
	if got := p2.sel.remaining.weight[remainingKey("u1", "m1")]; got != 0.5 {
		t.Fatalf("remaining 权重应保留，got %v", got)
	}
	// idx 越界归零、负桶丢弃：有效桶为 [0,2,1,1,1,1] → 合计 6。
	if got := p2.sel.remaining.count(remainingKey("u1", "m1"), time.Now()); got != 6 {
		t.Fatalf("非法桶应被消毒（期望 6），got %d", got)
	}
}

// 删号时该 uid 的选号状态要一并从 sidecar 消失：uid 被复用时不能继承旧份额窗。
func TestSelectionSidecarPrunedOnRemove(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "state.json")
	p := sidecarTestPool(t, fp)
	p.Add(&auth.Auth{UID: "u2", AccessToken: "at-u2"})
	p.SetCredits("u2", 1000)
	p.SetManualWeight("u1", 2.0)

	now := time.Now()
	p.mu.Lock()
	p.sel.expiry.observe("u1", 1.5)
	p.sel.expiry.notePick("u1", now)
	p.sel.remaining.observe(remainingKey("u1", "m1"), 1.1)
	p.sel.remaining.notePick(remainingKey("u1", "m1"), now)
	p.mu.Unlock()

	if _, ok, err := p.Remove("u1"); !ok || err != nil {
		t.Fatal("Remove u1 应成功")
	}
	sc := readStateSidecar(SidecarPath(fp))
	if s, ok := sc.Accounts["u1"]; ok {
		t.Fatalf("删号后 sidecar 仍残留选号状态: %+v", s)
	}
	if _, ok := sc.Accounts["u2"]; ok {
		t.Fatal("没配过权重/没有选号状态的 u2 不该被写进 sidecar")
	}
}
