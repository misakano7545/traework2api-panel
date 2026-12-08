package pool

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"traework2api/internal/auth"
)

// TestAsyncSaveStateSaveErrorShape overview 的 state_save_error 必须能 JSON 化，
// 且关闭时只出现 enabled=false（前端据此决定是否显示告警条）。
func TestAsyncSaveStateSaveErrorShape(t *testing.T) {
	p := New(filepath.Join(t.TempDir(), "state.json"))
	p.Add(&auth.Auth{UID: "u1"})

	raw, err := json.Marshal(p.StateSaveErrorStatus())
	if err != nil {
		t.Fatalf("state_save_error 不可 JSON 化: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if v, ok := m["enabled"]; !ok || v != false {
		t.Fatalf("关闭时应有 enabled=false，got %s", raw)
	}
	if _, has := m["error"]; has {
		t.Fatalf("没有错误时不该出现 error 键（前端按存在与否显示）: %s", raw)
	}

	p.SetAsyncStateSave(true)
	defer p.Close()
	raw, _ = json.Marshal(p.StateSaveErrorStatus())
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if v, _ := m["enabled"].(bool); !v {
		t.Fatalf("开启后 enabled 应为 true: %s", raw)
	}
}

// TestAsyncSaveToggleKeepsBaseline 反复开关不丢状态，也不把 sidecar 写坏。
func TestAsyncSaveToggleKeepsBaseline(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	p := New(fp)
	p.SetFailLadder(true)
	p.Add(&auth.Auth{UID: "u1"})

	for i := 0; i < 3; i++ {
		p.SetAsyncStateSave(true)
		p.NoteError("u1")
		waitSavedSeq(t, p, curSaveSeq(p), 3e9)
		p.SetAsyncStateSave(false)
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
	if _, err := os.Stat(SidecarPath(fp)); err != nil {
		t.Fatalf("sidecar 应存在: %v", err)
	}
}
