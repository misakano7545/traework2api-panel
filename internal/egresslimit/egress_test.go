package egresslimit

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newTestLimiter(rpm, burst int) (*Limiter, *fakeClock) {
	l := New(rpm, burst)
	clk := &fakeClock{t: time.Unix(0, 0)}
	l.now = clk.Now
	return l, clk
}

func tryAcquire(l *Limiter, d time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return l.Acquire(ctx, DirectKey)
}

func TestDisabledPasses(t *testing.T) {
	l, _ := newTestLimiter(0, 1)
	if l.Enabled() {
		t.Fatal("rpm=0 应该是关闭")
	}
	for i := 0; i < 50; i++ {
		if err := tryAcquire(l, time.Millisecond); err != nil {
			t.Fatalf("关闭时第 %d 次被挡: %v", i, err)
		}
	}
}

func TestNilLimiter(t *testing.T) {
	var l *Limiter
	if l.Enabled() {
		t.Fatal("nil 不该 enabled")
	}
	if err := l.Acquire(context.Background(), DirectKey); err != nil {
		t.Fatalf("nil 应放行: %v", err)
	}
}

func TestBurstThenBlock(t *testing.T) {
	l, _ := newTestLimiter(60, 2) // 1/s，桶容量 2
	for i := 0; i < 2; i++ {
		if err := tryAcquire(l, 10*time.Millisecond); err != nil {
			t.Fatalf("第 %d 个令牌应立即可用: %v", i, err)
		}
	}
	// 第三个：需要 1s 补充，短超时必失败
	if err := tryAcquire(l, 20*time.Millisecond); err == nil {
		t.Fatal("桶空后应等待，短超时不该拿到令牌")
	}
}

func TestRefillAfterAdvance(t *testing.T) {
	l, clk := newTestLimiter(60, 1) // 1/s
	if err := tryAcquire(l, time.Millisecond); err != nil {
		t.Fatalf("首个令牌: %v", err)
	}
	if err := tryAcquire(l, 10*time.Millisecond); err == nil {
		t.Fatal("桶空不该放行")
	}
	clk.Advance(1100 * time.Millisecond)
	if err := tryAcquire(l, 10*time.Millisecond); err != nil {
		t.Fatalf("1.1s 后应补出令牌: %v", err)
	}
}

func TestTokensCapAtBurst(t *testing.T) {
	l, clk := newTestLimiter(60, 2)
	clk.Advance(time.Hour) // 大量时间过去，只能补到 burst
	n := 0
	for i := 0; i < 2; i++ {
		if err := tryAcquire(l, 10*time.Millisecond); err == nil {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("容量 2 应放出 2 个，实际 %d", n)
	}
	if err := tryAcquire(l, 10*time.Millisecond); err == nil {
		t.Fatal("不应超过 burst")
	}
}

func TestKeysAreIsolated(t *testing.T) {
	l, _ := newTestLimiter(60, 1)
	if err := l.Acquire(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := l.Acquire(ctx, "b"); err != nil {
		t.Fatalf("不同出口应独立计: %v", err)
	}
}

func TestSetRateOffAndOn(t *testing.T) {
	l, _ := newTestLimiter(60, 1)
	if !l.Enabled() {
		t.Fatal("应为开")
	}
	l.SetRate(0, 1)
	if l.Enabled() {
		t.Fatal("SetRate(0) 应关闭")
	}
	if err := tryAcquire(l, time.Millisecond); err != nil {
		t.Fatalf("关闭后应放行: %v", err)
	}
	l.SetRate(60, 1)
	if !l.Enabled() {
		t.Fatal("应重新开启")
	}
}

// SetRate 热改必须唤醒等待者：否则关闸/大幅调高后，等待者仍要睡到超时。
func TestSetRateWakesWaiters(t *testing.T) {
	l, _ := newTestLimiter(1, 1) // 极慢：1 条/分钟
	if err := tryAcquire(l, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		// 不设短超时：若没被唤醒，会一直等（测试靠外层 watchdog 失败）
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		done <- l.Acquire(ctx, DirectKey)
	}()
	time.Sleep(30 * time.Millisecond)
	l.SetRate(0, 1) // 关闸 → 应立即放行
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("关闸后等待者应立即放行，实际 %v", err)
		}
	case <-time.After(700 * time.Millisecond):
		t.Fatal("SetRate 没有唤醒等待者")
	}
}

func TestRateReadback(t *testing.T) {
	l, _ := newTestLimiter(90, 1)
	rpm, burst := l.Rate()
	if rpm != 90 || burst != 1 {
		t.Fatalf("回读 %d/%d", rpm, burst)
	}
	l.SetRate(120, 0) // burst 0 → 1
	rpm, burst = l.Rate()
	if rpm != 120 || burst != 1 {
		t.Fatalf("回读 %d/%d", rpm, burst)
	}
}

func TestTransportCounts(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
	}))
	defer srv.Close()

	l, _ := newTestLimiter(2, 2) // 只够 2 条
	tr := &Transport{Base: http.DefaultTransport, Limiter: l}
	c := &http.Client{Transport: tr, Timeout: 5 * time.Second}

	for i := 0; i < 2; i++ {
		resp, err := c.Get(srv.URL)
		if err != nil {
			t.Fatalf("第 %d 条应成功: %v", i, err)
		}
		resp.Body.Close()
	}
	if hits != 2 {
		t.Fatalf("应发出 2 条，实际 %d", hits)
	}
}

func TestTransportPassthroughHeaderTimeout(t *testing.T) {
	base := &http.Transport{}
	tr := &Transport{Base: base}
	tr.SetResponseHeaderTimeout(7 * time.Second)
	if base.ResponseHeaderTimeout != 7*time.Second {
		t.Fatalf("未透传: %v", base.ResponseHeaderTimeout)
	}
}

func TestConcurrentNoOversubscribe(t *testing.T) {
	l, _ := newTestLimiter(1, 5) // 1 条/分钟，桶里 5 个
	var mu sync.Mutex
	got := 0
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := tryAcquire(l, 20*time.Millisecond); err == nil {
				mu.Lock()
				got++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if got < 1 || got > 5 {
		t.Fatalf("容量 5 应放出 1..5 个，实际 %d", got)
	}
}
