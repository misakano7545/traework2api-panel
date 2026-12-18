package billing

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestFetchTurnCreditsMissingCreditsNotZero codex 复审 M2：
// 账单记录有 token（已落账）但缺所有积分字段时，必须省略（ok=false），
// 不能把缺失当成 0 积分成功结算并推进基线（否则下轮差分把本轮积分吞掉）。
func TestFetchTurnCreditsMissingCreditsNotZero(t *testing.T) {
	sess := map[string]any{
		"extra_info": map[string]any{
			"input_token":      100,
			"output_token":     20,
			"cache_read_token": 0,
		},
	}
	top := map[string]any{"code": 0, "data": map[string]any{
		"user_usage_group_by_session": sess,
	}}
	raw, _ := json.Marshal(top)
	srv, _ := turnBillServer(t, string(raw))
	c := newTurnTestClient(t)

	// 首轮：ownCharge 成立但无积分字段 → 不报。
	if _, ok := c.FetchTurnCredits(context.Background(), srv.URL, "tok", "uid-m2", "sess-m2", 100, 20, time.Second); ok {
		t.Fatal("missing credits field must return ok=false, not credit 0")
	}

	// 第二轮：账单补上积分字段（同一累计记录），此时基线不应被上一轮的 0 污染。
	body2 := sessionEnvelope(map[string]any{"chat": "0.5"}, 0.5, 100, 20, 0)
	srv2, _ := turnBillServer(t, body2)
	// 复用同一 client 但换 server URL（key 含 base，因此是全新基线）；
	// 这里直接验证全新 key 在有积分时正常返回，确认上面不是把 client 打坏。
	tc, ok := c.FetchTurnCredits(context.Background(), srv2.URL, "tok", "uid-m2b", "sess-m2b", 100, 20, time.Second)
	if !ok || tc.Credits != 0.5 {
		t.Fatalf("follow-up with real credits: ok=%v credits=%v want 0.5", ok, tc.Credits)
	}
}

// TestFetchTurnCreditsConcurrentSameSession codex 复审 M3：
// 同 key 两个并发结算，其中一个必须因归属不明而省略（不能两个都报同一笔差分）。
// 用阻塞式账单服务保证两个请求在门闩处真实重叠（第二个已 enter 并拍到 active=2）。
func TestFetchTurnCreditsConcurrentSameSession(t *testing.T) {
	body := sessionEnvelope(map[string]any{"chat": "1.0"}, 1.0, 100, 20, 0)
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release // 门闩已把 HTTP 串行化；这里只负责拉长第一个请求窗口
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	c := newTurnTestClient(t)

	start := make(chan struct{})
	type res struct {
		tc TurnCredit
		ok bool
	}
	out := make(chan res, 2)
	go func() {
		<-start
		tc, ok := c.FetchTurnCredits(context.Background(), srv.URL, "tok", "uid-c", "sess-c", 100, 20, 3*time.Second)
		out <- res{tc, ok}
	}()
	go func() {
		<-start
		tc, ok := c.FetchTurnCredits(context.Background(), srv.URL, "tok", "uid-c", "sess-c", 100, 20, 3*time.Second)
		out <- res{tc, ok}
	}()
	close(start)

	// 等第一个请求进入 HTTP（此时第二个必然已完成 enter 并阻塞在门闩上）。
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first billing call did not start")
	}
	time.Sleep(100 * time.Millisecond)
	close(release)

	r1 := <-out
	r2 := <-out
	oks := 0
	if r1.ok {
		oks++
	}
	if r2.ok {
		oks++
	}
	if oks > 1 {
		t.Fatalf("concurrent same-session must not both attribute: r1=%+v r2=%+v", r1, r2)
	}
}
