package profile

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func str(s string) *string { return &s }

func newTemp(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "profiles.json")
	return New(path), path
}

func TestNormalize(t *testing.T) {
	cases := []struct {
		name  string
		in    string
		limit int
		want  string
		bad   bool
	}{
		{"trim", "  主力号  ", MaxRemarkRunes, "主力号", false},
		{"empty", "   ", MaxRemarkRunes, "", false},
		{"newline", "a\nb", MaxRemarkRunes, "", true},
		{"tab", "a\tb", MaxRemarkRunes, "", true},
		{"too long", strings.Repeat("组", MaxGroupRunes+1), MaxGroupRunes, "", true},
		{"exact limit", strings.Repeat("组", MaxGroupRunes), MaxGroupRunes, strings.Repeat("组", MaxGroupRunes), false},
		// 按 rune 计数，不是字节：16 个汉字 = 48 字节，仍算 16 个字符。
		{"rune not byte", strings.Repeat("汉", MaxGroupRunes), MaxGroupRunes, strings.Repeat("汉", MaxGroupRunes), false},
	}
	for _, c := range cases {
		got, err := normalize(c.in, c.limit, "备注名")
		if c.bad {
			if err == nil {
				t.Fatalf("%s: 期望报错，实际 %q", c.name, got)
			}
			if !errors.Is(err, ErrBadRequest) {
				t.Fatalf("%s: 错误类型应为 ErrBadRequest，实际 %v", c.name, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: 意外错误 %v", c.name, err)
		}
		if got != c.want {
			t.Fatalf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

func TestPatchPersistsAndReloads(t *testing.T) {
	s, path := newTemp(t)
	got, err := s.Patch("u1", str("主号"), str("付费"))
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if got.Remark != "主号" || got.Group != "付费" {
		t.Fatalf("unexpected entry: %+v", got)
	}

	// 重新打开：资料必须从磁盘回来（进程重启不丢）。
	reloaded := New(path)
	back := reloaded.Get("u1")
	if back.Remark != "主号" || back.Group != "付费" {
		t.Fatalf("reload lost profile: %+v", back)
	}
	if groups := reloaded.Groups(); len(groups) != 1 || groups[0] != "付费" {
		t.Fatalf("unexpected groups: %+v", groups)
	}
}

func TestPatchPartialAndClear(t *testing.T) {
	s, _ := newTemp(t)
	if _, err := s.Patch("u1", str("主号"), str("付费")); err != nil {
		t.Fatal(err)
	}
	// 只改备注：分组必须保持不变（缺失字段 = 不修改）。
	got, err := s.Patch("u1", str("改过的备注"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.Remark != "改过的备注" || got.Group != "付费" {
		t.Fatalf("partial patch broke group: %+v", got)
	}
	// 空串 = 清空该字段。
	got, err = s.Patch("u1", str("  "), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.Remark != "" || got.Group != "付费" {
		t.Fatalf("clear remark failed: %+v", got)
	}
	// 全部清空 → 该 uid 从文件里剔除，不留空对象。
	got, err = s.Patch("u1", nil, str(""))
	if err != nil {
		t.Fatal(err)
	}
	if !got.Empty() || len(s.Snapshot()) != 0 {
		t.Fatalf("entry should be pruned when empty: %+v snapshot=%+v", got, s.Snapshot())
	}
}

func TestPatchRejects(t *testing.T) {
	s, _ := newTemp(t)
	if _, err := s.Patch("", str("x"), nil); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("empty uid should be rejected: %v", err)
	}
	if _, err := s.Patch("u1", nil, nil); !errors.Is(err, ErrNoChange) {
		t.Fatalf("no fields should be ErrNoChange: %v", err)
	}
	if _, err := s.Patch("u1", str(strings.Repeat("a", MaxRemarkRunes+1)), nil); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("too long remark should be rejected: %v", err)
	}
	// 被拒绝的写入不能留下任何痕迹。
	if len(s.Snapshot()) != 0 {
		t.Fatalf("rejected patch must not persist: %+v", s.Snapshot())
	}
}

func TestPatchNoopDoesNotRewrite(t *testing.T) {
	s, path := newTemp(t)
	if _, err := s.Patch("u1", str("主号"), nil); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// 写入同样的值：不落盘（文件字节不变）。
	if _, err := s.Patch("u1", str("主号"), nil); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("no-op patch should not rewrite the file")
	}
}

func TestPruneDropsOrphans(t *testing.T) {
	s, path := newTemp(t)
	for _, uid := range []string{"a", "b", "c"} {
		if _, err := s.Patch(uid, str("x-"+uid), nil); err != nil {
			t.Fatal(err)
		}
	}
	dropped := s.Prune(map[string]bool{"a": true})
	if dropped != 2 {
		t.Fatalf("want 2 dropped, got %d", dropped)
	}
	reloaded := New(path)
	if len(reloaded.Snapshot()) != 1 {
		t.Fatalf("unexpected entries after prune: %+v", reloaded.Snapshot())
	}
	if reloaded.Get("a").Remark != "x-a" {
		t.Fatal("live entry must be kept")
	}
}

func TestRemove(t *testing.T) {
	s, _ := newTemp(t)
	if _, err := s.Patch("u1", str("x"), nil); err != nil {
		t.Fatal(err)
	}
	s.Remove("u1")
	if len(s.Snapshot()) != 0 {
		t.Fatalf("remove failed: %+v", s.Snapshot())
	}
	s.Remove("u1") // 幂等
}

func TestCorruptFileStartsEmpty(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "profiles.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 半截 JSON 不能当空：safefile.Read 会尝试 .bak，没有 .bak 时报错 → 按空启动但不崩。
	s := New(path)
	if len(s.Snapshot()) != 0 {
		t.Fatalf("corrupt file should start empty: %+v", s.Snapshot())
	}
	// 仍然可写：后续保存必须把坏文件留档，不能静默覆盖。
	if _, err := s.Patch("u1", str("x"), nil); err != nil {
		t.Fatalf("patch after corrupt: %v", err)
	}
	// safefile 的规则：坏文件另存为 <path>.bad-<时间戳>（不是 .bak），原字节保留可查。
	matches, err := filepath.Glob(path + ".bad-*")
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected one .bad-* backup, got %v (%v)", matches, err)
	}
	if kept, err := os.ReadFile(matches[0]); err != nil || string(kept) != "{not json" {
		t.Fatalf("bad file bytes should be preserved: %q %v", kept, err)
	}
}

func TestConcurrentPatch(t *testing.T) {
	s, path := newTemp(t)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			uid := "u" + string(rune('a'+i%5))
			if _, err := s.Patch(uid, str("备注"+string(rune('a'+i))), nil); err != nil {
				t.Errorf("patch: %v", err)
			}
		}(i)
	}
	wg.Wait()
	// 并发写完之后，磁盘内容必须能正常解析且与内存一致（不会写出半截 JSON）。
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f file
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("file is not valid json: %v", err)
	}
	if len(f.Entries) != len(s.Snapshot()) {
		t.Fatalf("disk(%d) != memory(%d)", len(f.Entries), len(s.Snapshot()))
	}
}

func TestMemoryOnlyMode(t *testing.T) {
	s := New("")
	if _, err := s.Patch("u1", str("x"), nil); err != nil {
		t.Fatalf("memory-only patch: %v", err)
	}
	if s.Get("u1").Remark != "x" {
		t.Fatal("memory-only store should still work")
	}
}
