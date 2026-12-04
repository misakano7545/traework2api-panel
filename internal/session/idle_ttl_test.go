package session

import (
	"testing"
	"time"
)

// TestIdleTTLReleasesStaleSession —— 闲置超过 IdleTTL 后不再命中（允许换号）。
func TestIdleTTLReleasesStaleSession(t *testing.T) {
	r := New(Config{Enabled: true, TTL: time.Hour, GCInterval: time.Hour, IdleTTL: 10 * time.Millisecond})
	defer r.Stop()

	r.Bind("k1", "u1")
	if uid, ok := r.Resolve("k1"); !ok || uid != "u1" {
		t.Fatalf("刚绑定应命中: %q %v", uid, ok)
	}

	time.Sleep(30 * time.Millisecond)
	if uid, ok := r.Resolve("k1"); ok {
		t.Fatalf("闲置超 IdleTTL 后不应命中，得到 %q", uid)
	}
}

// TestIdleTTLZeroKeepsOldBehavior —— 放行面：0 = 永粘（旧行为一字不变）。
func TestIdleTTLZeroKeepsOldBehavior(t *testing.T) {
	r := New(Config{Enabled: true, TTL: time.Hour, GCInterval: time.Hour, IdleTTL: 0})
	defer r.Stop()

	r.Bind("k1", "u1")
	time.Sleep(20 * time.Millisecond)
	if uid, ok := r.Resolve("k1"); !ok || uid != "u1" {
		t.Fatalf("IdleTTL=0 时应一直命中: %q %v", uid, ok)
	}
}

// TestIdleTTLDoesNotStealActiveSession —— 活跃会话每轮刷新，不该被松绑。
func TestIdleTTLDoesNotStealActiveSession(t *testing.T) {
	r := New(Config{Enabled: true, TTL: time.Hour, GCInterval: time.Hour, IdleTTL: 50 * time.Millisecond})
	defer r.Stop()

	r.Bind("k1", "u1")
	for i := 0; i < 5; i++ {
		time.Sleep(15 * time.Millisecond) // 每次间隔都短于 IdleTTL
		if uid, ok := r.Resolve("k1"); !ok || uid != "u1" {
			t.Fatalf("第 %d 轮活跃会话被误松绑: %q %v", i, uid, ok)
		}
	}
}

// TestIdleTTLDoesNotDeleteBinding —— 松绑只是本次不命中，绑定本身要留着。
//
// 若这里改成删除，等于强制换号，会彻底破坏粘性与缓存命中。
func TestIdleTTLDoesNotDeleteBinding(t *testing.T) {
	r := New(Config{Enabled: true, TTL: time.Hour, GCInterval: time.Hour, IdleTTL: 10 * time.Millisecond})
	defer r.Stop()

	r.Bind("k1", "u1")
	time.Sleep(30 * time.Millisecond)
	if _, ok := r.Resolve("k1"); ok {
		t.Fatal("应已超时")
	}
	if r.Count() != 1 {
		t.Fatalf("绑定被删除了（Count=%d），应保留", r.Count())
	}
}
