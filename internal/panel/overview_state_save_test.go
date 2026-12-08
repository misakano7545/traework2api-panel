package panel

import (
	"encoding/json"
	"net/http"
	"testing"

	"traework2api/internal/pool"
)

// TestOverviewCarriesStateSaveError overview 必须暴露异步落盘的健康度。
//
// 为什么要钉这条：写盘失败是**静默**的灾难（磁盘满/权限坏时状态停在旧值，
// 重启就丢冷却/禁用标记），所以它必须在首屏可见，而不是只躺在日志里。
func TestOverviewCarriesStateSaveError(t *testing.T) {
	p := pool.New("") // 内存池：不落盘，但开关与状态摘要仍要能读
	pn := New(Config{Pool: p, AuthDir: t.TempDir(), APIKey: opsKey, Version: "test"})

	rec := doOps(t, pn, http.MethodGet, "/panel/api/overview", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("overview code=%d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("overview 解析失败: %v", err)
	}
	raw, ok := body["state_save_error"]
	if !ok {
		t.Fatal("overview 缺 state_save_error（写盘失败会静默）")
	}
	st, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("state_save_error 应是对象，got %T", raw)
	}
	if v, ok := st["enabled"].(bool); !ok || v {
		t.Fatalf("缺省（同步路径）应报 enabled=false: %v", st)
	}

	// 打开异步后 enabled 必须翻成 true，前端才知道「现在走的是异步写」。
	p.SetAsyncStateSave(true)
	defer p.Close()
	rec = doOps(t, pn, http.MethodGet, "/panel/api/overview", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	st, _ = body["state_save_error"].(map[string]any)
	if v, _ := st["enabled"].(bool); !v {
		t.Fatalf("开启后 overview 应报 enabled=true: %v", st)
	}
}
