package pool

import (
	"os"
	"strings"
	"testing"
	"time"

	"traework2api/internal/auth"
)

// TestSyncToDirSerializedWithAsyncWriter —— 目录对齐的 sidecar 写入必须走同一条
// writer 队列。
//
// 旧实现绕开 writer 直接写文件、再把新基线塞给 writer：若此刻 writer 正拿着
// **旧快照**在写，旧快照后落盘就把目录对齐结果覆盖掉；而 writer 基线已被改成
// 新内容，后续同内容快照一律被判「没变」跳过 → 磁盘永久停留在错误状态。
//
// 这里用 100ms 的慢盘把 writer 占住，制造「旧快照在飞」的窗口，然后做一次
// 删号对齐，最后要求磁盘上真的没有那个账号（sidecar 与 state.json 都要），
// 且后续快照不会把它复活。
func TestSyncToDirSerializedWithAsyncWriter(t *testing.T) {
	p, h, fp := newAsyncTestPool(t, true)
	p.Add(&auth.Auth{UID: "u2", AccessToken: "at-u2"})
	p.SetCredits("u2", 100)
	// 人工权重是新字段：只有 sidecar 才存得下，state.json 里没有。
	// 不给账号造出新字段的话 sidecar 压根不会生成，测不到这条路径。
	if _, err := p.SetManualWeight("u1", 1.5); err != nil {
		t.Fatalf("SetManualWeight(u1): %v", err)
	}
	if _, err := p.SetManualWeight("u2", 2.5); err != nil {
		t.Fatalf("SetManualWeight(u2): %v", err)
	}
	h.delay = 100 * time.Millisecond

	// 造一份在飞的旧快照（含 u1/u2）。
	forcePersistNextPick(p)
	if a := p.Pick(); a == nil {
		t.Fatal("应有可选中账号")
	} else {
		p.Release(a.UID)
	}

	// writer 还在写旧快照的窗口内做目录对齐：u1 从目录里消失。
	p.SyncToDir([]*auth.Auth{{UID: "u2", AccessToken: "at-u2"}})

	waitIdle(t, p, 5*time.Second)

	sp := SidecarPath(fp)
	scRaw, err := os.ReadFile(sp)
	if err != nil {
		t.Fatalf("应已写出 sidecar: %v", err)
	}
	if strings.Contains(string(scRaw), `"u1"`) {
		t.Fatalf("被删账号 u1 被在飞的旧快照复活到 sidecar:\n%s", scRaw)
	}
	stRaw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatalf("应已写出 state.json: %v", err)
	}
	if strings.Contains(string(stRaw), `"u1"`) {
		t.Fatalf("state.json 里仍残留被删账号 u1:\n%s", stRaw)
	}

	// 再产生一份新快照：基线若不同步，这里会因「内容没变」被跳过，
	// 磁盘就永远停在上面的旧内容。
	forcePersistNextPick(p)
	if a := p.Pick(); a == nil {
		t.Fatal("应有可选中账号")
	} else {
		p.Release(a.UID)
	}
	waitIdle(t, p, 5*time.Second)

	scRaw2, err := os.ReadFile(sp)
	if err != nil {
		t.Fatalf("读 sidecar: %v", err)
	}
	if strings.Contains(string(scRaw2), `"u1"`) {
		t.Fatalf("后续快照把被删账号复活了:\n%s", scRaw2)
	}
	if !strings.Contains(string(scRaw2), `"u2"`) {
		t.Fatalf("u2 应仍在 sidecar 里:\n%s", scRaw2)
	}
}
