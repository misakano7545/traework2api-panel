package billing

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// fakeBill 起一个假账单服务，返回给定的 input/cache_read。
func fakeBill(t *testing.T, input, cacheRead int64, status int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != Path {
			t.Errorf("路径错了: %s，应为 %s", r.URL.Path, Path)
		}
		// 鉴权头必须是 Cloud-IDE-JWT（Bearer 会被真上游 401）。
		if got := r.Header.Get("Authorization"); got != "Cloud-IDE-JWT tok123" {
			t.Errorf("鉴权头错了: %q", got)
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["session_id"] == "" {
			t.Error("session_id 没传")
		}
		w.WriteHeader(status)
		if status != 200 {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"user_usage_group_by_session": map[string]any{
				"extra_info": map[string]any{
					"input_token":      input,
					"output_token":     7,
					"cache_read_token": cacheRead,
				},
				"credits_float": 0.02,
			},
		})
	}))
}

// TestFetchReadsCacheRead —— 正面：能取到 cache_read_token。
func TestFetchReadsCacheRead(t *testing.T) {
	srv := fakeBill(t, 5672, 2816, 200)
	defer srv.Close()

	c := New(2 * time.Second)
	u, ok := c.Fetch(context.Background(), srv.URL, "tok123", "sess-1")
	if !ok {
		t.Fatal("应取到账单")
	}
	if u.CacheReadTok != 2816 || u.InputTokens != 5672 {
		t.Fatalf("数字不对: %+v", u)
	}
	if u.Credits != 0.02 {
		t.Fatalf("积分不对: %v", u.Credits)
	}
}

// TestFetchEmptyRecordIsMiss —— 空记录（input=0）不算拿到数据。
func TestFetchEmptyRecordIsMiss(t *testing.T) {
	srv := fakeBill(t, 0, 0, 200)
	defer srv.Close()
	if _, ok := New(time.Second).Fetch(context.Background(), srv.URL, "tok123", "s"); ok {
		t.Fatal("空记录不应算命中")
	}
}

// TestFetchNon200IsMiss —— 401/404 等一律静默失败，不 panic。
func TestFetchNon200IsMiss(t *testing.T) {
	srv := fakeBill(t, 100, 50, 401)
	defer srv.Close()
	if _, ok := New(time.Second).Fetch(context.Background(), srv.URL, "tok123", "s"); ok {
		t.Fatal("非 200 不应算命中")
	}
}

// TestFetchNeedsAllInputs —— 缺 token / session / base 任一个都不发请求。
func TestFetchNeedsAllInputs(t *testing.T) {
	c := New(time.Second)
	for _, tc := range []struct{ base, tok, sid string }{
		{"", "tok123", "s"},
		{"http://x", "", "s"},
		{"http://x", "tok123", ""},
	} {
		if _, ok := c.Fetch(context.Background(), tc.base, tc.tok, tc.sid); ok {
			t.Fatalf("缺参数仍返回命中: %+v", tc)
		}
	}
}

// TestDisabledClientSkips —— 关掉后一个请求都不发（拦截面）。
func TestDisabledClientSkips(t *testing.T) {
	var called bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	defer srv.Close()

	c := New(time.Second)
	c.SetDisabled(true)
	if _, ok := c.Fetch(context.Background(), srv.URL, "tok123", "s"); ok {
		t.Fatal("已禁用不应返回命中")
	}
	if called {
		t.Fatal("已禁用却仍然发了请求")
	}
}

// TestNilClientIsSafe —— nil 客户端零值可用（未配置时不该崩）。
func TestNilClientIsSafe(t *testing.T) {
	var c *Client
	if _, ok := c.Fetch(context.Background(), "http://x", "tok123", "s"); ok {
		t.Fatal("nil 客户端不应返回命中")
	}
	if !c.Disabled() {
		t.Fatal("nil 客户端应视为已禁用")
	}
}

// TestVerifyRequiresExactPrompt —— 核心安全阀：input_token 必须精确等于本轮 prompt。
//
// 这条是防串账的唯一手段：账单按 (账号, session) 聚合，同一会话的并发/重试
// 都会查到别人的记录。不校验就把别的 turn 的缓存算到这轮头上。
func TestVerifyRequiresExactPrompt(t *testing.T) {
	cases := []struct {
		billIn, prompt int64
		want           bool
	}{
		{5672, 5672, true},
		{5672, 5673, false}, // 差 1 也不行
		{5672, 0, false},    // 本轮没 prompt 无从比对
		{0, 100, false},
	}
	for _, c := range cases {
		if got := Verify(Usage{InputTokens: c.billIn}, c.prompt); got != c.want {
			t.Fatalf("Verify(in=%d, prompt=%d)=%v，应为 %v", c.billIn, c.prompt, got, c.want)
		}
	}
}
