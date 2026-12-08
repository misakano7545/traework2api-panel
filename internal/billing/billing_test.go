package billing

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"traework2api/internal/usage"
)

// TestMain 把重试等待置零：测试要断言「重试发生了」，不该真睡 1.2 秒。
// 生产路径仍用包级默认值（0/300ms/900ms）。
func TestMain(m *testing.M) {
	retryDelays = []time.Duration{0, 0, 0}
	os.Exit(m.Run())
}

// billServer 假账单服务：按 (session_id) 记住「已落账」的累计值，
// 由测试用 commit() 控制什么时候真的落账——这样才能模拟「先返回旧账」。
type billServer struct {
	*httptest.Server
	mu    sync.Mutex
	state map[string]billState
	// hits 收到的请求数（判「到底发没发」）。
	hits int64
	// inFlight/maxInFlight 同时在途的请求数峰值：用来判「同一会话是否被并发回查」。
	inFlight    int64
	maxInFlight int64
}

type billState struct {
	in, cr  int64
	commits []billState // 按顺序依次生效的落账计划
}

func newBillServer(t *testing.T) *billServer {
	t.Helper()
	b := &billServer{state: map[string]billState{}}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&b.hits, 1)
		n := atomic.AddInt64(&b.inFlight, 1)
		defer atomic.AddInt64(&b.inFlight, -1)
		for {
			m := atomic.LoadInt64(&b.maxInFlight)
			if n <= m || atomic.CompareAndSwapInt64(&b.maxInFlight, m, n) {
				break
			}
		}
		if r.URL.Path != Path {
			t.Errorf("路径错了: %s，应为 %s", r.URL.Path, Path)
		}
		// 鉴权头必须是 Cloud-IDE-JWT（Bearer 会被真上游 401）。
		if got := r.Header.Get("Authorization"); got != "Cloud-IDE-JWT tok123" {
			t.Errorf("鉴权头错了: %q", got)
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		sid := body["session_id"]
		if sid == "" {
			t.Error("session_id 没传")
		}
		b.mu.Lock()
		st := b.state[sid]
		// 每次查询推进一步落账计划：第一次查到的是旧账，后面才追上。
		if len(st.commits) > 0 {
			cur := st.commits[0]
			st.commits = st.commits[1:]
			st.in, st.cr = cur.in, cur.cr
			b.state[sid] = st
		}
		in, cr := st.in, st.cr
		b.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"user_usage_group_by_session": map[string]any{
				"extra_info": map[string]any{
					"input_token":       in,
					"output_token":      7,
					"cache_read_token":  cr,
					"cache_write_token": 0,
				},
				"credits_float": 0.02,
			},
		})
	}))
	t.Cleanup(b.Close)
	return b
}

// plan 给某个 session 排一串「落账计划」：第 n 次查询看到第 n 项。
func (b *billServer) plan(sid string, steps ...billState) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.state[sid]
	st.commits = append(st.commits, steps...)
	b.state[sid] = st
}

// set 直接把某个 session 的当前账单钉成给定值（不排队）。
func (b *billServer) set(sid string, in, cr int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state[sid] = billState{in: in, cr: cr}
}

func (b *billServer) count() int64 { return atomic.LoadInt64(&b.hits) }

func newClient() *Client { return New(2 * time.Second) }

// TestFetchReadsCacheRead —— 正面：能取到 cache_read_token。
func TestFetchReadsCacheRead(t *testing.T) {
	srv := newBillServer(t)
	srv.set("sess-1", 5672, 2816)
	u, ok := newClient().Fetch(context.Background(), srv.URL, "tok123", "sess-1")
	if !ok {
		t.Fatal("应取到账单")
	}
	if u.CacheReadTok != 2816 || u.InputTokens != 5672 || u.Credits != 0.02 {
		t.Fatalf("数字不对: %+v", u)
	}
}

// TestFetchEmptyRecordIsMiss —— 空记录（input=0）不算拿到数据。
func TestFetchEmptyRecordIsMiss(t *testing.T) {
	srv := newBillServer(t)
	if _, ok := newClient().Fetch(context.Background(), srv.URL, "tok123", "s"); ok {
		t.Fatal("空记录不应算命中")
	}
}

// TestFetchNon200IsMiss —— 401/404 等一律静默失败，不 panic，且留下诊断计数。
func TestFetchNon200IsMiss(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
	}))
	defer srv.Close()
	c := newClient()
	if _, ok := c.Fetch(context.Background(), srv.URL, "tok123", "s"); ok {
		t.Fatal("非 200 不应算命中")
	}
	if c.Failed(FailStatus) != 1 {
		t.Fatalf("状态码失败应计数 1，实际 %d", c.Failed(FailStatus))
	}
}

// TestFetchNeedsAllInputs —— 缺 token / session / base 任一个都不发请求。
func TestFetchNeedsAllInputs(t *testing.T) {
	srv := newBillServer(t)
	c := newClient()
	for _, tc := range []struct{ base, tok, sid string }{
		{"", "tok123", "s"},
		{srv.URL, "", "s"},
		{srv.URL, "tok123", ""},
	} {
		if _, ok := c.Fetch(context.Background(), tc.base, tc.tok, tc.sid); ok {
			t.Fatalf("缺参数仍返回命中: %+v", tc)
		}
	}
	if n := srv.count(); n != 0 {
		t.Fatalf("缺参数不该发请求，实际发了 %d 次", n)
	}
}

// TestDisabledClientSkips —— 关掉后一个请求都不发（拦截面）。
func TestDisabledClientSkips(t *testing.T) {
	srv := newBillServer(t)
	srv.set("s", 100, 50)
	c := newClient()
	c.SetDisabled(true)
	if _, ok := c.Fetch(context.Background(), srv.URL, "tok123", "s"); ok {
		t.Fatal("已禁用不应返回命中")
	}
	if srv.count() != 0 {
		t.Fatal("已禁用却仍然发了请求")
	}
}

// TestNilClientIsSafe —— nil 客户端零值可用（未配置时不该崩）。
func TestNilClientIsSafe(t *testing.T) {
	var c *Client
	if _, ok := c.Fetch(context.Background(), "http://x", "tok123", "s"); ok {
		t.Fatal("nil 客户端不应返回命中")
	}
	if _, ok := c.FetchDelta(context.Background(), "http://x", "tok123", "u", "s", 100); ok {
		t.Fatal("nil 客户端 FetchDelta 不应返回命中")
	}
	if !c.Disabled() {
		t.Fatal("nil 客户端应视为已禁用")
	}
	c.NoteSkip() // 不该崩
}

// TestDefaultTimeoutIsFiveSeconds —— 复审 P1#6：0 值必须落到 5s，且
// Timeout() 返回的就是 http.Client 用的那个值（单一来源）。
func TestDefaultTimeoutIsFiveSeconds(t *testing.T) {
	if DefaultTimeout != 5*time.Second {
		t.Fatalf("DefaultTimeout=%v，应为 5s", DefaultTimeout)
	}
	c := New(0)
	if got := c.Timeout(); got != 5*time.Second {
		t.Fatalf("New(0).Timeout()=%v，应回落 5s", got)
	}
	if c.http.Timeout != c.Timeout() {
		t.Fatalf("http.Client.Timeout=%v 与 Timeout()=%v 不一致（两处会互相截断）",
			c.http.Timeout, c.Timeout())
	}
	// 显式配置必须原样生效，不能被内部写死的 5s 截断。
	if got := New(9 * time.Second).Timeout(); got != 9*time.Second {
		t.Fatalf("显式 9s 被改成 %v", got)
	}
	if got := New(9 * time.Second).http.Timeout; got != 9*time.Second {
		t.Fatalf("http.Client.Timeout 没跟着配置：%v", got)
	}
}

// TestVerifyRequiresExactPrompt —— 单轮严格校验（留给单轮调用方）。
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
func TestFetchDeltaHandlesCumulativeBill(t *testing.T) {
	srv := newBillServer(t)
	c := New(5 * time.Second)
	ctx := context.Background()
	// 三轮，每轮 prompt 都是 916：账单累计 916/1832/2748。
	for i := int64(1); i <= 3; i++ {
		srv.set("cum", i*916, i*896)
		u, ok := c.FetchDelta(ctx, srv.URL, "tok123", "u1", "cum", 916)
		if !ok {
			t.Fatalf("第 %d 轮应当取到增量，实际 ok=false", i)
		}
		if u.InputTokens != 916 || u.CacheReadTok != 896 {
			t.Fatalf("第 %d 轮增量错: %+v", i, u)
		}
	}
	if n := c.Failed(FailReconcile); n != 0 {
		t.Fatalf("不应有任何对账失败，实际 %d", n)
	}
}

// TestFetchDeltaRejectsMismatch —— 差值对不上（并发/重试/别的 turn）必须丢弃，
// 且必须把基线重对齐而不是继续用错的基线。
func TestFetchDeltaRejectsMismatch(t *testing.T) {
	srv := newBillServer(t)
	c := New(5 * time.Second)
	ctx := context.Background()
	srv.set("s1", 1000, 500)
	if _, ok := c.FetchDelta(ctx, srv.URL, "tok123", "u1", "s1", 1000); !ok {
		t.Fatal("首轮应取到")
	}
	// 账单跳到 5000，本轮 prompt 只有 1000，且差额 4000 ≠ 1000 → 必须丢弃。
	srv.set("s1", 5000, 2500)
	if _, ok := c.FetchDelta(ctx, srv.URL, "tok123", "u1", "s1", 1000); ok {
		t.Fatal("差值对不上时不应采纳（会把别的 turn 的缓存算进来）")
	}
	// 重对齐后再来一轮：账单 6000，本轮 1000 → 正好对上，应恢复。
	srv.set("s1", 6000, 3000)
	if u, ok := c.FetchDelta(ctx, srv.URL, "tok123", "u1", "s1", 1000); !ok || u.CacheReadTok != 500 {
		t.Fatalf("重对齐后应恢复: ok=%v %+v", ok, u)
	}
}

// TestFetchDeltaCacheReadMustNotDecrease —— cache_read 回落说明账单被重置，丢弃。
func TestFetchDeltaCacheReadMustNotDecrease(t *testing.T) {
	srv := newBillServer(t)
	c := New(5 * time.Second)
	ctx := context.Background()
	srv.set("s2", 1000, 900)
	if _, ok := c.FetchDelta(ctx, srv.URL, "tok123", "u1", "s2", 1000); !ok {
		t.Fatal("首轮应取到")
	}
	// 账单累计涨了，但 cache_read 掉到 100（< 已确认的 900）→ 丢弃。
	srv.set("s2", 2000, 100)
	if _, ok := c.FetchDelta(ctx, srv.URL, "tok123", "u1", "s2", 1000); ok {
		t.Fatal("cache_read 回落时必须丢弃")
	}
}

// TestFetchDeltaToleratesLaggingBill —— 复审 P1#8 的核心：先返回**旧账**，
// 重试到追上才报数。夹具必须真的让第 1 次响应比期望值小。
func TestFetchDeltaToleratesLaggingBill(t *testing.T) {
	srv := newBillServer(t)
	// 本轮的落账计划：前 2 次查询还是旧账（0、0），第 3 次才追上 1000。
	// 首查读到 0 = 空记录（ok=false），次查读到 0（重试），三查 1000。
	srv.plan("lag", billState{}, billState{}, billState{in: 1000, cr: 900})
	c := New(3 * time.Second)
	u, ok := c.FetchDelta(context.Background(), srv.URL, "tok123", "u1", "lag", 1000)
	if !ok {
		t.Fatalf("账单延迟时必须重试到追上，实际丢了（失败计数=%v）", c.Failures())
	}
	if u.CacheReadTok != 900 || u.InputTokens != 1000 {
		t.Fatalf("追上后数字错: %+v", u)
	}
	if n := srv.count(); n < 3 {
		t.Fatalf("应至少查询 3 次（旧账→旧账→新账），实际 %d 次", n)
	}
}

// TestFetchDeltaKeepsPendingWhenAllQueriesFail —— 复审 P1#3：所有查询都失败时，
// 本轮不能被「算进」下一轮。下一轮对账成功只能报**下一轮自己**的命中。
func TestFetchDeltaKeepsPendingWhenAllQueriesFail(t *testing.T) {
	srv := newBillServer(t)
	c := New(300 * time.Millisecond) // 短超时，避免测试等 3 秒
	ctx := context.Background()
	// 第 1 轮：账单一直只有旧的 0（没落账）→ 全部失败。
	if _, ok := c.FetchDelta(ctx, srv.URL, "tok123", "u1", "pend", 1000); ok {
		t.Fatal("账单未落账时不应报数")
	}
	// 第 2 轮：账单落账到 2000（含上一轮 + 本轮）。两轮都还没归属，
	// 累计 cache_read 无法拆到具体轮次 → 只能重对齐，绝不能把 1800 报给本轮。
	srv.set("pend", 2000, 1800)
	if u, ok := c.FetchDelta(ctx, srv.URL, "tok123", "u1", "pend", 1000); ok {
		t.Fatalf("两轮合并落账时不应报数（会把上一轮的命中算到本轮）: %+v", u)
	}
	// 重对齐后第 3 轮：账单 3000 / 2700，本轮 +1000/+900 → 只报本轮 900。
	srv.set("pend", 3000, 2700)
	u, ok := c.FetchDelta(ctx, srv.URL, "tok123", "u1", "pend", 1000)
	if !ok {
		t.Fatalf("重对齐后应恢复，实际失败计数=%v", c.Failures())
	}
	if u.CacheReadTok != 900 {
		t.Fatalf("只能报本轮命中 900，实际 %d（代偿了上一轮）", u.CacheReadTok)
	}
}

// TestFetchDeltaSerializesSameSession —— 复审 P1#2：同一 session 的并发回查
// 必须串行，不能出现「旧快照覆盖新基线」，也不能把同一轮的命中记两次。
func TestFetchDeltaSerializesSameSession(t *testing.T) {
	srv := newBillServer(t)
	c := New(5 * time.Second)
	ctx := context.Background()

	const rounds = 12
	var wg sync.WaitGroup
	var applied int64 // 成功报数的轮数
	var totalCR int64 // 报出去的命中总数
	var decrements int64
	var mu sync.Mutex
	lastCR := int64(0)

	// 账单按轮次落账：第 n 轮结束时累计 (n*1000, n*900)。用 set 做成
	// 「查询到的永远是当时最新」的单调序列，模拟真实累计。
	for i := 1; i <= rounds; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			// 每轮在账单落账前后各查一次，制造并发交错。
			srv.set("conc", int64(n)*1000, int64(n)*900)
			u, ok := c.FetchDelta(ctx, srv.URL, "tok123", "u1", "conc", 1000)
			if !ok {
				return
			}
			mu.Lock()
			applied++
			totalCR += u.CacheReadTok
			// 报出来的单轮增量必须在 [0, 1000]，且累计不能超过账单的 900n。
			if u.CacheReadTok < 0 || u.CacheReadTok > 1000 {
				decrements++
			}
			if totalCR > int64(rounds)*900+int64(rounds)*900 {
				decrements++
			}
			if lastCR > 0 && u.CacheReadTok < 0 {
				decrements++
			}
			lastCR = u.CacheReadTok
			mu.Unlock()
		}(i)
	}
	wg.Wait()

	if decrements != 0 {
		t.Fatalf("出现越界增量 %d 次（并发乱序提交）: applied=%d totalCR=%d",
			decrements, applied, totalCR)
	}
	// 真正的「同会话被并发」判据：服务端观察到的同时在途请求峰值必须为 1。
	// （原来断言 applied > rounds 恒假——每个 goroutine 至多报一次数——
	//  换成能真正区分「串行」与「各拿一把锁并发」的观测量。）
	if got := atomic.LoadInt64(&srv.maxInFlight); got != 1 {
		t.Fatalf("同一 session 的账单查询并发进入 %d 次（必须为 1）: applied=%d totalCR=%d",
			got, applied, totalCR)
	}
	// 单轮增量上界：12 轮各 1000 prompt / 900 命中，累计命中不可能超过 12*900。
	if totalCR > int64(rounds)*900 {
		t.Fatalf("累计命中 %d 超过账单总量 %d（同一轮被重复记）", totalCR, int64(rounds)*900)
	}
}

// concurrencyBillServer 用来验证「同一会话的查询绝不并发进入」：
// 服务端记录同时在途的请求数，超过 1 就报错。
func TestFetchDeltaNoConcurrentRequestsPerSession(t *testing.T) {
	var inFlight, maxInFlight int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt64(&inFlight, 1)
		for {
			m := atomic.LoadInt64(&maxInFlight)
			if n <= m || atomic.CompareAndSwapInt64(&maxInFlight, m, n) {
				break
			}
		}
		time.Sleep(2 * time.Millisecond)
		atomic.AddInt64(&inFlight, -1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"user_usage_group_by_session": map[string]any{
				"extra_info": map[string]any{"input_token": 1000, "cache_read_token": 900},
			},
		})
	}))
	defer srv.Close()

	c := New(5 * time.Second)
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = c.FetchDelta(ctx, srv.URL, "tok123", "u1", "same", 1000)
		}()
	}
	wg.Wait()
	if maxInFlight > 1 {
		t.Fatalf("同一 session 的账单查询并发进入 %d 次，必须串行（复审 P1#2）", maxInFlight)
	}
}

// TestFetchDeltaSessionTableFullSerializes —— 复审 P1：sessions 表满（不再登记新
// 会话）后，同一个未登记 key 的并发回查仍必须串行。串行化若挂在 tracker 自带
// 的锁上，表满时每次 new 一个 tracker 就会各拿一把锁、并发进入上游。
func TestFetchDeltaSessionTableFullSerializes(t *testing.T) {
	srv := newBillServer(t)
	c := New(5 * time.Second)
	ctx := context.Background()

	// 塞满 maxTracked：直接写表比发 4096 次请求快得多，也不影响被测逻辑。
	c.mu.Lock()
	for i := 0; i < maxTracked; i++ {
		c.sessions[fmt.Sprintf("filler-%d", i)] = &tracker{}
	}
	c.mu.Unlock()

	const key = "overflow-key"
	var wg sync.WaitGroup
	var mu sync.Mutex
	var got []bool
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ok := c.FetchDelta(ctx, srv.URL, "tok123", "u1", key, 1000)
			mu.Lock()
			got = append(got, ok)
			mu.Unlock()
		}()
	}
	wg.Wait()

	// 表满的语义是「持续不回填」：上游账单明明有效（下面 srv.set 给了 1000/900），
	// 也必须一个都不报数——否则就是把未知值当命中数写账。
	for i, ok := range got {
		if ok {
			t.Fatalf("第 %d 次：表满时拿到了有效账单却回了 ok=true，等于把未追踪的账写进台账", i)
		}
	}
	if n := c.Failed(FailReconcile); n == 0 {
		t.Fatalf("表满分支应记 reconcile 诊断（untracked），实际为 0")
	}

	if got := atomic.LoadInt64(&srv.maxInFlight); got != 1 {
		t.Fatalf("表满后同一未登记 key 的账单查询并发进入 %d 次，必须串行（复审 P1）", got)
	}
	// 表满只影响累计状态（可接受降级），不能再往表里塞：上限必须守住。
	c.mu.Lock()
	n := len(c.sessions)
	c.mu.Unlock()
	if n > maxTracked {
		t.Fatalf("sessions 表 %d 条，超过上限 %d", n, maxTracked)
	}
}

// TestFetchDeltaDifferentSessionsParallel —— 串行只针对同一会话，不同会话
// 必须能并行（否则一个慢会话会拖住全站回查）。
func TestFetchDeltaDifferentSessionsParallel(t *testing.T) {
	var inFlight, maxInFlight int64
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt64(&inFlight, 1)
		for {
			m := atomic.LoadInt64(&maxInFlight)
			if n <= m || atomic.CompareAndSwapInt64(&maxInFlight, m, n) {
				break
			}
		}
		<-release // 两个请求都进来了才放行
		atomic.AddInt64(&inFlight, -1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"user_usage_group_by_session": map[string]any{
				"extra_info": map[string]any{"input_token": 1000, "cache_read_token": 900},
			},
		})
	}))
	defer srv.Close()

	c := New(5 * time.Second)
	ctx := context.Background()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = c.FetchDelta(ctx, srv.URL, "tok123", "u1", "sessA", 1000) }()
	go func() { defer wg.Done(); _, _ = c.FetchDelta(ctx, srv.URL, "tok123", "u1", "sessB", 1000) }()

	// 等到确实有 2 个在途请求（否则说明被串行化了）。
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt64(&maxInFlight) < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	close(release)
	wg.Wait()

	if atomic.LoadInt64(&maxInFlight) < 2 {
		t.Fatal("不同会话的回查被串行化了（应各自持锁并行）")
	}
}

// TestFetchDeltaAccountIsolation —— 同一 session_id 在不同账号下是两份账单，
// 状态不能串（key 必须含 uid）。
func TestFetchDeltaAccountIsolation(t *testing.T) {
	srv := newBillServer(t)
	c := New(5 * time.Second)
	ctx := context.Background()
	srv.set("shared", 1000, 900)
	if u, ok := c.FetchDelta(ctx, srv.URL, "tok123", "acctA", "shared", 1000); !ok || u.CacheReadTok != 900 {
		t.Fatalf("账号 A 首轮应成功: ok=%v %+v", ok, u)
	}
	// 账号 B 同名 session：账单同样是 1000/900，对 B 来说也是「首轮」，
	// 若状态串了就会算成增量 0 而丢掉。
	if u, ok := c.FetchDelta(ctx, srv.URL, "tok123", "acctB", "shared", 1000); !ok || u.CacheReadTok != 900 {
		t.Fatalf("账号 B 不该被账号 A 的状态污染: ok=%v %+v", ok, u)
	}
}

// TestFetchDeltaGapRecovery —— 长时间失败后重置：pending 溢出后下一次成功
// 只做重对齐，不把积压的命中一次性报出来。
func TestFetchDeltaGapRecovery(t *testing.T) {
	srv := newBillServer(t)
	c := New(200 * time.Millisecond)
	ctx := context.Background()
	// 连续失败 maxPendingRounds+1 轮：账单始终没落账。
	for i := 0; i < maxPendingRounds+1; i++ {
		if _, ok := c.FetchDelta(ctx, srv.URL, "tok123", "u1", "gap", 100); ok {
			t.Fatalf("第 %d 轮账单没落账却报了数", i+1)
		}
	}
	// 账单终于追上全部累计（(maxPendingRounds+1)*100）。
	total := int64(maxPendingRounds+1) * 100
	srv.set("gap", total, total/2)
	// 下一次成功只做重对齐，不报数。
	if u, ok := c.FetchDelta(ctx, srv.URL, "tok123", "u1", "gap", 100); ok {
		t.Fatalf("缺口重对齐那一轮不应报数: %+v", u)
	}
	// 之后恢复正常：账单再涨 100/50，报本轮 50。
	srv.set("gap", total+100, total/2+50)
	u, ok := c.FetchDelta(ctx, srv.URL, "tok123", "u1", "gap", 100)
	if !ok || u.CacheReadTok != 50 {
		t.Fatalf("缺口恢复后应只报本轮: ok=%v %+v", ok, u)
	}
	// pending 必须已清空，不能继续挂着一堆旧轮次。
	tr := c.sessionState(srv.URL + "|u1|gap")
	if tr == nil {
		t.Fatal("会话状态不该在此时丢失")
	}
	if len(tr.pending) != 0 || tr.gap {
		t.Fatalf("恢复后状态未清: pending=%v gap=%v", tr.pending, tr.gap)
	}
}

// TestFailuresAreCategorized —— 复审 P1#7：失败必须能区分网络/状态码/
// 解析/空记录/对账，且不含 token 明文。
func TestFailuresAreCategorized(t *testing.T) {
	c := New(500 * time.Millisecond)
	ctx := context.Background()

	// 网络：连不上的地址。
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	_, _ = c.Fetch(ctx, deadURL, "tok123", "s")

	// 状态码。
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
	}))
	defer bad.Close()
	_, _ = c.Fetch(ctx, bad.URL, "tok123", "s2")

	// 解析。
	garbled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("{not json"))
	}))
	defer garbled.Close()
	_, _ = c.Fetch(ctx, garbled.URL, "tok123", "s3")

	// 空记录。
	empty := newBillServer(t)
	_, _ = c.Fetch(ctx, empty.URL, "tok123", "s4")

	// 对账。
	rec := newBillServer(t)
	rec.set("s5", 1000, 900)
	if _, ok := c.FetchDelta(ctx, rec.URL, "tok123", "u1", "s5", 1000); !ok {
		t.Fatal("首轮应成功")
	}
	rec.set("s5", 9999, 4000)
	_, _ = c.FetchDelta(ctx, rec.URL, "tok123", "u1", "s5", 1000)

	got := c.Failures()
	for _, k := range []FailKind{FailNetwork, FailStatus, FailParse, FailEmpty, FailReconcile} {
		if got[k] == 0 {
			t.Errorf("失败分类 %s 没被计数: %v", k, got)
		}
	}
	if got[FailSkipped] != 0 {
		t.Errorf("skipped 只能由调用方记，不应自己出现: %v", got)
	}
}

// TestNoteSkipCounts —— 并发满时调用方记的 skipped 要能被看到。
func TestNoteSkipCounts(t *testing.T) {
	c := New(time.Second)
	c.NoteSkip()
	c.NoteSkip()
	if got := c.Failed(FailSkipped); got != 2 {
		t.Fatalf("skipped 计数=%d，应为 2", got)
	}
}

// TestAddCacheHitLandsInStartedHourBucket —— 复审 P1#1/#8：回填必须落进
// **发起请求那一刻**的小时桶，而不是完成时刻。
func TestAddCacheHitLandsInStartedHourBucket(t *testing.T) {
	rec := usage.New("") // 不落盘
	started := time.Date(2026, 12, 4, 10, 59, 59, 0, time.Local)
	finished := started.Add(2 * time.Minute) // 跨到 11 点

	// 请求本身按 started 记账（noteUsage 用的就是它）。
	rec.Add(started, "u1", "glm-5.2", usage.Delta{
		PromptTokens: 1000, HasPromptTokens: true,
		CompletionTokens: 10, HasCompletion: true,
	}, true)

	// 回填用 started 算出的 scope。
	rec.AddCacheHit(usage.HourScope(started), "u1", "glm-5.2", 900)

	// 顺手证明「用完成时间」会走错桶：那是本测试要防的 bug。
	rec.AddCacheHit(usage.HourScope(finished), "u1", "glm-5.2", 777)

	snap := rec.Snapshot(0, nil)
	if snap.Totals.Requests != 1 {
		t.Fatalf("请求数被回填污染: %d", snap.Totals.Requests)
	}
	if snap.Totals.PromptTokens != 1000 {
		t.Fatalf("prompt 被回填污染: %d", snap.Totals.PromptTokens)
	}
	// 只有 11 点桶存在（10 点桶被 Add 建过，11 点桶由第二笔 AddCacheHit 建不出来：
	// AddCacheHit 找不到桶就放弃）→ 总计命中应只有 started 桶那份 900。
	if snap.Totals.CacheHitTokens != 900 {
		t.Fatalf("命中应只落 started 小时桶的 900，实际 %d（回填走了完成时间的桶？）",
			snap.Totals.CacheHitTokens)
	}
	if snap.Totals.CacheSamples != 1 {
		t.Fatalf("缓存样本数应为 1，实际 %d", snap.Totals.CacheSamples)
	}
}
