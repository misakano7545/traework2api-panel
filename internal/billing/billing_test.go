package billing

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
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

// TestFetchDeltaHandlesCumulativeBill —— 账单按 session 累计，必须用增量。
//
// 线上实测：同一 session 打 3 次、每次 prompt 916，账单返回 input_token=2748。
// 旧实现用严格相等，只有第 1 次通过，第 2、3 次全丢（实测 3 轮只补进 1 轮）。
func TestFetchDeltaHandlesCumulativeBill(t *testing.T) {
	// 服务端模拟一条随调用累积的账单
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		// 第 n 次调用：input = n*916，cache_read = n*896
		resp := map[string]any{
			"user_usage_group_by_session": map[string]any{
				"credits_float": float64(n) * 0.01,
				"extra_info": map[string]any{
					"input_token":      n * 916,
					"output_token":     n * 10,
					"cache_read_token": n * 896,
				},
			},
		}
		b, _ := json.Marshal(resp)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	}))
	defer srv.Close()

	c := New(5 * time.Second)
	ctx := context.Background()

	// 三轮，每轮 prompt 都是 916：首轮精确相等，后两轮靠差值
	for i := 1; i <= 3; i++ {
		bill, ok := c.FetchDelta(ctx, srv.URL, "tok", "sess-cumulative", 916)
		if !ok {
			t.Fatalf("第 %d 轮应当取到增量，实际 ok=false", i)
		}
		if bill.InputTokens != 916 {
			t.Fatalf("第 %d 轮 input 增量应为 916，实际 %d", i, bill.InputTokens)
		}
		if bill.CacheReadTok != 896 {
			t.Fatalf("第 %d 轮 cache_read 增量应为 896，实际 %d", i, bill.CacheReadTok)
		}
	}
}

// TestFetchDeltaRejectsMismatch —— 差值对不上（并发/重试/别的 turn）必须丢弃。
func TestFetchDeltaRejectsMismatch(t *testing.T) {
	inputs := []int64{1000, 5000} // 第二次跳得比一次 turn 多很多
	var mu sync.Mutex
	i := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		v := inputs[i]
		if i < len(inputs)-1 {
			i++
		}
		mu.Unlock()
		b, _ := json.Marshal(map[string]any{
			"user_usage_group_by_session": map[string]any{
				"extra_info": map[string]any{
					"input_token": v, "cache_read_token": v / 2,
				},
			},
		})
		_, _ = w.Write(b)
	}))
	defer srv.Close()

	c := New(5 * time.Second)
	ctx := context.Background()
	// 第 1 次：1000 == 1000，取到
	if _, ok := c.FetchDelta(ctx, srv.URL, "tok", "s1", 1000); !ok {
		t.Fatal("首轮应取到")
	}
	// 第 2 次：账单 5000，与上次 1000 差 4000，但本轮 prompt 是 1000 → 必须丢弃
	if _, ok := c.FetchDelta(ctx, srv.URL, "tok", "s1", 1000); ok {
		t.Fatal("差值对不上时不应采纳（会把别的 turn 的缓存算进来）")
	}
}

// TestFetchDeltaCacheReadMustNotDecrease —— cache_read 回落说明账单被重置，丢弃。
func TestFetchDeltaCacheReadMustNotDecrease(t *testing.T) {
	seq := []struct{ in, cr int64 }{{1000, 900}, {2000, 100}} // 第二轮 cr 反而变小
	var mu sync.Mutex
	i := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		s := seq[i]
		if i < len(seq)-1 {
			i++
		}
		mu.Unlock()
		b, _ := json.Marshal(map[string]any{
			"user_usage_group_by_session": map[string]any{
				"extra_info": map[string]any{"input_token": s.in, "cache_read_token": s.cr},
			},
		})
		_, _ = w.Write(b)
	}))
	defer srv.Close()

	c := New(5 * time.Second)
	ctx := context.Background()
	if _, ok := c.FetchDelta(ctx, srv.URL, "tok", "s2", 1000); !ok {
		t.Fatal("首轮应取到")
	}
	if _, ok := c.FetchDelta(ctx, srv.URL, "tok", "s2", 1000); ok {
		t.Fatal("cache_read 回落时必须丢弃")
	}
}

// TestFetchDeltaToleratesLaggingBill —— 账单落账有延迟，必须等它追上再算。
//
// 线上实测（2026-12-04）：4 轮各 2286，账单最终 9144（累计正确），
// 但前几轮查到的还是旧值，导致 4 轮只补进 2 轮。
// 修法：按「我们这边的累计期望值」对账，账单没追上就重试。
func TestFetchDeltaToleratesLaggingBill(t *testing.T) {
	var mu sync.Mutex
	var served int64 // 账单当前已落账到的 input 累计
	pending := int64(0)
	cache := int64(0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		// 第一次查询返回旧账（模拟落账延迟），之后返回新账。
		if pending > 0 {
			served = pending
			pending = 0
		}
		in := served
		cr := cache
		mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{
			"user_usage_group_by_session": map[string]any{
				"credits_float": 0.01,
				"extra_info": map[string]any{
					"input_token":      in,
					"output_token":     10,
					"cache_read_token": cr,
					"cache_write_token": 0,
				},
			},
		})
	}))
	defer srv.Close()

	c := New(3 * time.Second)
	ctx := context.Background()

	// 三轮：每轮 prompt=1000，cache_read 累计 900/1800/2700。
	for i := 0; i < 3; i++ {
		mu.Lock()
		pending = int64(i+1) * 1000
		cache = int64(i+1) * 900
		mu.Unlock()

		u, ok := c.FetchDelta(ctx, srv.URL, "tok", "lag-sess", 1000)
		if !ok {
			t.Fatalf("第 %d 轮在账单延迟下丢了（应重试到追上）", i+1)
		}
		if u.CacheReadTok != 900 {
			t.Fatalf("第 %d 轮 cache_read=%d，期望 900", i+1, u.CacheReadTok)
		}
	}
}

// TestFetchDeltaRealignsAfterGap —— 中间漏了一轮（并发/失败），必须重新对齐而不是算错。
func TestFetchDeltaRealignsAfterGap(t *testing.T) {
	bill := int64(0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"user_usage_group_by_session": map[string]any{
				"credits_float": 0.01,
				"extra_info": map[string]any{
					"input_token": bill, "output_token": 5,
					"cache_read_token": bill, "cache_write_token": 0,
				},
			},
		})
	}))
	defer srv.Close()

	c := New(2 * time.Second)
	ctx := context.Background()

	bill = 1000
	if u, ok := c.FetchDelta(ctx, srv.URL, "tok", "gap", 1000); !ok || u.CacheReadTok != 1000 {
		t.Fatalf("首轮应成功: ok=%v cr=%d", ok, u.CacheReadTok)
	}
	// 中间漏了两轮（账单直接到 4000），我们这边只记 1000+1000=2000 → 对不上。
	bill = 4000
	if _, ok := c.FetchDelta(ctx, srv.URL, "tok", "gap", 1000); ok {
		t.Fatal("累计对不上时必须丢弃，不能把别人的命中算进来")
	}
	// 对齐之后：账单 5000，我们期望 4000+1000=5000 → 恢复。
	bill = 5000
	if _, ok := c.FetchDelta(ctx, srv.URL, "tok", "gap", 1000); !ok {
		t.Fatal("重新对齐后应恢复")
	}
}
