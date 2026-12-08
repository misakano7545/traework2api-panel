package panel

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"traework2api/internal/pool"
)

// TestAPIScriptServed：api.js 是独立静态资源，先保证它能单独取到。
// 接线（index.html 引入 + app.js 调用）与这个路由解耦：路由先行，任何一个
// 环节缺失都不该拖累另一个环节的验收。
func TestAPIScriptServed(t *testing.T) {
	p := New(Config{Pool: pool.New(""), Version: "test"})
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/panel/api.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/panel/api.js code=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Fatalf("Content-Type=%q", ct)
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Error("静态脚本也要带安全响应头")
	}
	body := rec.Body.String()
	// 回放的必须是真身：三个锚点分别对应「挂全局」「统一出口」「可选去重」。
	for _, want := range []string{"root.API", "function request(", "dedupeKey"} {
		if !strings.Contains(body, want) {
			t.Errorf("api.js 缺少 %q（路由回放的必须是真身，不是占位）", want)
		}
	}
}
