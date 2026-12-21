package billing

import (
	"context"
	"encoding/json"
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

// TestFetchTurnCreditsConcurrentSameSession codex 复审 M3（维护者 2026-12-19 加严）：
// 同 key 有并发结算时**两个调用都必须省略**（oks==0）—— 账单累计值已混进多轮，
// 归属无法证明，宁缺勿错归。旧断言只写 oks<=1：门闩把 HTTP 串行化后，第二个本就
// 因账单未增长返回 false，把 contended 改恒 false 变异后用例仍绿。
// 确定性：先手动 enter(key) 模拟同 key 另一路「已在结算中」的请求，两个调用一进入
// 就必然拍到 active>1，不靠 goroutine 赛跑。若 contended 被改恒 false，第一个调用
// 会按无基线 ownCharge 报出 1.0 → 本用例变红。
func TestFetchTurnCreditsConcurrentSameSession(t *testing.T) {
	body := sessionEnvelope(map[string]any{"chat": "1.0"}, 1.0, 100, 20, 0)
	srv, _ := turnBillServer(t, body)
	c := newTurnTestClient(t)

	// 模拟第三路「已在结算中」的请求：active 从 1 起算，两个调用进入时都 >1。
	key := srv.URL + "|uid-c|sess-c"
	c.turn.enter(key)
	defer c.turn.leave(key)

	start := make(chan struct{})
	type res struct {
		tc TurnCredit
		ok bool
	}
	out := make(chan res, 2)
	for i := 0; i < 2; i++ {
		go func() {
			<-start
			tc, ok := c.FetchTurnCredits(context.Background(), srv.URL, "tok", "uid-c", "sess-c", 100, 20, time.Second)
			out <- res{tc, ok}
		}()
	}
	close(start)

	for i := 0; i < 2; i++ {
		r := <-out
		if r.ok || r.tc.Credits != 0 {
			t.Fatalf("contended same-session must not attribute either call (oks must be 0): tc=%+v ok=%v", r.tc, r.ok)
		}
	}

	// 对照：同一账单、无并发（全新 client + 新 key）应正常报 1.0 ——
	// 证明上面的 false 来自 contended，而不是账单本身不合格或实现被改坏。
	ctrl := newTurnTestClient(t)
	tc, ok := ctrl.FetchTurnCredits(context.Background(), srv.URL, "tok", "uid-ctl", "sess-ctl", 100, 20, time.Second)
	if !ok || tc.Credits != 1.0 {
		t.Fatalf("control without contention should report 1.0: ok=%v tc=%+v", ok, tc)
	}
}
