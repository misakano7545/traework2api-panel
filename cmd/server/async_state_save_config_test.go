package main

import (
	"testing"
)

// TestAsyncStateSaveConfig —— 不变量：pool.async_state_save 是「键缺席 = 旧行为」
// 的两态热开关，不进 RestartFields，也不经 ApplyLimits（零值 ≠ 不改）。
//
// 为什么钉这条：这个开关决定「取号是否被磁盘串行化」，默认必须关（上线行为
// 逐字节不变），且必须能热改（关掉时要立刻排空队列，不能等重启）。
func TestAsyncStateSaveConfig(t *testing.T) {
	c, err := Load(writePoolConfig(t, `{}`))
	if err != nil {
		t.Fatalf("缺键应能加载: %v", err)
	}
	if c.Pool.AsyncStateSave {
		t.Fatal("缺键时 async_state_save 必须为 false（旧行为：锁内同步写）")
	}

	c2, err := Load(writePoolConfig(t, `{"async_state_save":true}`))
	if err != nil {
		t.Fatalf("显式 true 应被接受: %v", err)
	}
	if !c2.Pool.AsyncStateSave {
		t.Fatal("显式 true 应解析成 true")
	}

	// 热项：改了不要求重启（走 SetAsyncStateSave，不在 RestartFields）。
	bound := Default()
	if err := bound.normalize(); err != nil {
		t.Fatal(err)
	}
	next := Default()
	next.Pool.AsyncStateSave = true
	if err := next.normalize(); err != nil {
		t.Fatal(err)
	}
	for _, f := range RestartFields(bound, next) {
		if f == "pool.async_state_save" {
			t.Fatal("pool.async_state_save 被当成重启项了（要求可热改）")
		}
	}
}
