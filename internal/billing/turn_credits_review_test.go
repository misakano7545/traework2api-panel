package billing

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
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
// 同 key 两路真实并发（A 已进 HTTP 等账单、B 随后 enter 并在门闩上排队）时，两个
// 调用都必须省略（oks==0）—— 账单累计值可能已混进后到者的轮次，归属无法证明，
// 宁缺勿错归。并发结束后基线照常推进：下一轮账单涨到 1.8 应差分报出 0.8。
// 旧断言只写 oks<=1（把 contended 改恒 false 变异后仍绿）；这里确定性要求 oks==0。
func TestFetchTurnCreditsConcurrentSameSession(t *testing.T) {
	body10 := sessionEnvelope(map[string]any{"chat": "1.0"}, 1.0, 100, 20, 0)
	body18 := sessionEnvelope(map[string]any{"chat": "1.8"}, 1.8, 180, 30, 0)
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var hits, phase int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&hits, 1)
		if atomic.LoadInt32(&phase) == 0 {
			if n <= 2 {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-release
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body10)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body18)
	}))
	defer srv.Close()
	c := newTurnTestClient(t)
	key := srv.URL + "|uid-c|sess-c"

	type res struct {
		tc TurnCredit
		ok bool
	}
	// 先起 A 并等它进入 HTTP（此刻 A 的进场快照必为 contended=false），再起 B：
	// 若同时起跑，调度交错时两路可能在进场快照就都看到 refs>0，删掉结尾复查也
	// 会偶然变绿（agy 第二轮复审 F2）。
	first := make(chan res, 1)
	go func() {
		tc, ok := c.FetchTurnCredits(context.Background(), srv.URL, "tok", "uid-c", "sess-c", 100, 20, 2*time.Second)
		first <- res{tc, ok}
	}()
	<-entered
	second := make(chan res, 1)
	go func() {
		tc, ok := c.FetchTurnCredits(context.Background(), srv.URL, "tok", "uid-c", "sess-c", 100, 20, 2*time.Second)
		second <- res{tc, ok}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for c.turn.activeCount(key) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("second billing call did not enter: active=%d", c.turn.activeCount(key))
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(release)

	for _, ch := range []chan res{first, second} {
		r := <-ch
		if r.ok || r.tc.Credits != 0 {
			t.Fatalf("concurrent same-session must omit both (oks must be 0): tc=%+v ok=%v", r.tc, r.ok)
		}
	}

	// 基线照常推进：并发结束后下一轮（账单 1.8）应差分报出 0.8。
	atomic.StoreInt32(&phase, 1)
	tc, ok := c.FetchTurnCredits(context.Background(), srv.URL, "tok", "uid-c", "sess-c", 100, 20, time.Second)
	if !ok {
		t.Fatal("next turn after contention should report")
	}
	if math.Abs(tc.Credits-0.8) > 1e-9 {
		t.Fatalf("next turn credits=%v want 0.8 (baseline must advance through contention)", tc.Credits)
	}
}

// TestFetchTurnCreditsContendedAtEntryStillOmits 钉住 M3 的「进场快照」：
// 进场瞬间同 key 有别的结算在跑（refs>0），即使那一轮在本次返回前就结束，
// 也必须按进场快照省略 —— 账单累计可能已经混入那一轮的积分。
// 把进场 contended 改恒 false 时本用例必红。
func TestFetchTurnCreditsContendedAtEntryStillOmits(t *testing.T) {
	body := sessionEnvelope(map[string]any{"chat": "1.0"}, 1.0, 100, 20, 0)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	c := newTurnTestClient(t)
	key := srv.URL + "|uid-e|sess-e"

	g, _, _ := c.turn.enterGate(key) // 另一路结算在进场前已经在跑（refs=1）
	go func() {
		<-entered
		c.turn.releaseGate(key, g) // 它在我们的 HTTP 返回前就结束
		time.Sleep(20 * time.Millisecond)
		close(release)
	}()

	tc, ok := c.FetchTurnCredits(context.Background(), srv.URL, "tok", "uid-e", "sess-e", 100, 20, time.Second)
	if ok || tc.Credits != 0 {
		t.Fatalf("contended at entry must omit even if the other finishes first: tc=%+v ok=%v", tc, ok)
	}
}

// TestFetchTurnCreditsLateJoinerTimeoutStillContends 钉住 F1（agy 第二轮复审）：
// 先到者 A 已进场（contended=false）并在等账单；后到者 B 进场后因 wait 超时
// 提前离场（refs 落回 1）。B 的轮次可能已汇入同一条账单累计，A 也必须省略。
// 只看瞬时 active 的实现会在这里漏判（B 离开后 active 回到 1）。
func TestFetchTurnCreditsLateJoinerTimeoutStillContends(t *testing.T) {
	body := sessionEnvelope(map[string]any{"chat": "1.0"}, 1.0, 100, 20, 0)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	c := newTurnTestClient(t)

	type res struct {
		tc TurnCredit
		ok bool
	}
	aOut := make(chan res, 1)
	go func() {
		tc, ok := c.FetchTurnCredits(context.Background(), srv.URL, "tok", "uid-l", "sess-l", 100, 20, 3*time.Second)
		aOut <- res{tc, ok}
	}()
	<-entered // A 已过进场快照（contended=false）并卡在 HTTP 等账单

	// B：同 key 后到，wait=100ms 在门闩上等到 ctx 超时提前离场。
	if tc, ok := c.FetchTurnCredits(context.Background(), srv.URL, "tok", "uid-l", "sess-l", 100, 20, 100*time.Millisecond); ok {
		t.Fatalf("late joiner with tiny wait should not report: %+v", tc)
	}
	close(release)

	r := <-aOut
	if r.ok || r.tc.Credits != 0 {
		t.Fatalf("late joiner left before recheck but overlapped the window: A must omit, got %+v ok=%v", r.tc, r.ok)
	}
}
