package server

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
	"traework2api/internal/upstream"
)

// blameTestPool 造一个「延迟归因开/关」可控的池：熔断阈值钉成 1，
// 这样「结算了一次」和「根本没结算」在状态上立刻可分辨（cooling vs 不 cooling）。
func blameTestPool(deferred bool, auths ...*auth.Auth) *pool.Pool {
	p := testPoolWith(auths...)
	p.SetDeferredBlame(deferred)
	p.ApplyLimits(pool.Limits{BreakerThreshold: 1, DegradeThreshold: 1})
	return p
}

func blameTestAccounts() []*auth.Auth {
	return []*auth.Auth{
		{UID: "bad", AccessToken: "at-bad", ExpiresAt: 9999999999},
		{UID: "good", AccessToken: "at-good", ExpiresAt: 9999999999},
	}
}

// pinBadFirst 让「积分高的先选」，把 bad 钉在第一位。
func pinBadFirst(p *pool.Pool) {
	p.SetCredits("bad", 2000)
	p.SetCredits("good", 1000)
	p.SetRandInt64N(func(int64) int64 { return 0 })
}

func doChat(t *testing.T, h *Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
	return rec
}

// 换号后完整成功 → 只罚真正坏的那个（方案 B 的核心断言）。
func TestDeferredBlameSettlesOnSuccess(t *testing.T) {
	var calls []string
	up := fakeWithPaths(&calls, func(path, authz string) (int, string, bool) {
		if path != upstream.EpChat {
			return 200, `{"user_info":{"config_info_list":[]}}`, false
		}
		if authz == "Cloud-IDE-JWT at-bad" {
			return 503, `{"msg":"upstream boom"}`, false
		}
		return 200, soloSSE, true
	})
	p := blameTestPool(true, blameTestAccounts()...)
	pinBadFirst(p)
	h := NewHandler(Config{Pool: p, Upstream: up})

	rec := doChat(t, h, `{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "你好") {
		t.Fatalf("换号后应成功：code=%d body=%q", rec.Code, rec.Body)
	}
	bad, _ := p.Status("bad")
	good, _ := p.Status("good")
	if !bad.Cooling {
		t.Fatalf("换号成功应结算坏号（阈值 1 → 直接出池），实得 %+v", bad)
	}
	if good.Cooling || good.ErrCount != 0 {
		t.Fatalf("成功出口不该被罚：%+v", good)
	}
}

// 全败 → 丢弃归因，只留失败明细：任何号都不被罚。
func TestDeferredBlameAllFailDiscards(t *testing.T) {
	var calls []string
	up := fakeWithPaths(&calls, func(path, authz string) (int, string, bool) {
		if path != upstream.EpChat {
			return 200, `{"user_info":{"config_info_list":[]}}`, false
		}
		return 503, `{"msg":"upstream boom"}`, false
	})
	p := blameTestPool(true, blameTestAccounts()...)
	h := NewHandler(Config{Pool: p, Upstream: up})

	rec := doChat(t, h, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code == 200 {
		t.Fatalf("全败不该回 200：%s", rec.Body)
	}
	for _, st := range p.List() {
		if st.Cooling || st.ErrCount != 0 || st.Degraded != 0 {
			t.Fatalf("全败没有反例，不该罚号：%+v", st)
		}
	}
	if len(chatCalls(calls)) < 2 {
		t.Fatalf("应换号重试过（每次尝试都留失败明细）：%v", chatCalls(calls))
	}
}

// 单号池：没有第二个号可对照 → 同样丢弃，不罚。
func TestDeferredBlameSingleAccountDiscards(t *testing.T) {
	var calls []string
	up := fakeWithPaths(&calls, func(path, _ string) (int, string, bool) {
		if path != upstream.EpChat {
			return 200, `{"user_info":{"config_info_list":[]}}`, false
		}
		return 503, `{"msg":"upstream boom"}`, false
	})
	p := blameTestPool(true, &auth.Auth{UID: "only", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})

	rec := doChat(t, h, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code == 200 {
		t.Fatalf("单号池全败不该回 200：%s", rec.Body)
	}
	st, _ := p.Status("only")
	if st.Cooling || st.ErrCount != 0 {
		t.Fatalf("单号池失败不该罚号：%+v", st)
	}
}

// 200 空流：不是账号故障，既不能即时罚，也不能进归因账本等结算。
func TestDeferredBlameEmptyStreamNotBlamed(t *testing.T) {
	var calls []string
	up := fakeWithPaths(&calls, func(path, authz string) (int, string, bool) {
		if path != upstream.EpChat {
			return 200, `{"user_info":{"config_info_list":[]}}`, false
		}
		if authz == "Cloud-IDE-JWT at-bad" {
			return 200, "event: metadata\ndata:{\"model\":\"\"}\n\n", true
		}
		return 200, soloSSE, true
	})
	p := blameTestPool(true, blameTestAccounts()...)
	pinBadFirst(p)
	h := NewHandler(Config{Pool: p, Upstream: up})

	rec := doChat(t, h, `{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("空流后应换号成功：code=%d body=%q", rec.Code, rec.Body)
	}
	bad, _ := p.Status("bad")
	if bad.Cooling || bad.ErrCount != 0 || bad.Degraded != 0 {
		t.Fatalf("空流不是账号故障，不该被结算：%+v", bad)
	}
}

// 旧策略与延迟策略在「全败」上必须给出不同结论——这才是开关真正的分界线。
func TestDeferredBlameOffPenalizesEvenWhenAllFail(t *testing.T) {
	var calls []string
	up := fakeWithPaths(&calls, func(path, _ string) (int, string, bool) {
		if path != upstream.EpChat {
			return 200, `{"user_info":{"config_info_list":[]}}`, false
		}
		return 503, `{"msg":"upstream boom"}`, false
	})
	p := blameTestPool(false, &auth.Auth{UID: "only", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})

	rec := doChat(t, h, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code == 200 {
		t.Fatalf("全败不该回 200：%s", rec.Body)
	}
	st, _ := p.Status("only")
	if !st.Cooling {
		t.Fatalf("开关关闭时必须保持旧策略（一试即罚），实得 %+v", st)
	}
}

// 429 仍是**即时**模型窗口：不受延迟归因影响（上游只限这一个模型）。
func TestDeferredBlameKeepsImmediateModelCooldownOn429(t *testing.T) {
	var calls []string
	up := fakeWithPaths(&calls, func(path, _ string) (int, string, bool) {
		if path != upstream.EpChat {
			return 200, `{"user_info":{"config_info_list":[]}}`, false
		}
		return 429, `{"msg":"rate limited"}`, false
	})
	p := blameTestPool(true, &auth.Auth{UID: "only", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})

	rec := doChat(t, h, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code == 200 {
		t.Fatalf("429 不该回 200：%s", rec.Body)
	}
	st, _ := p.Status("only")
	if len(st.ModelCoolUntil) == 0 {
		t.Fatalf("429 应即时给模型窗口，实得 %+v", st)
	}
	if st.Cooling {
		t.Fatalf("429 不该罚成账号级冷却：%+v", st)
	}
}

// 跨模型成功不能给另一个模型的失败定罪（账本层断言）。
func TestBlameLedgerCrossModelSuccessDoesNotConvict(t *testing.T) {
	var l blameLedger
	l.record("a", "model-x", pool.BlameBreaker, "server")
	got := l.settle("b", "model-y")
	if len(got) != 0 {
		t.Fatalf("跨模型成功不该结算其它模型的失败，got %+v", got)
	}
	if l.pending() != 1 {
		t.Fatalf("其它模型的条目应留在账本里，pending=%d", l.pending())
	}
}

// 乱序到达：序号大于结算边界的条目留在账本，等下一次结算。
func TestBlameLedgerLateResultIsolated(t *testing.T) {
	var l blameLedger
	l.record("a", "m", pool.BlameBreaker, "server")
	upto := l.seq
	l.record("b", "m", pool.BlameBreaker, "server") // 「迟到」的失败，序号更大

	got := l.settleAt("c", "m", upto)
	if len(got) != 1 || got[0].UID != "a" {
		t.Fatalf("只该结算边界内的 a，got %+v", got)
	}
	if l.pending() != 1 {
		t.Fatalf("迟到的 b 应留在账本，pending=%d", l.pending())
	}
	// 下一次结算（边界推进）才轮到 b。
	got2 := l.settle("c", "m")
	if len(got2) != 1 || got2[0].UID != "b" {
		t.Fatalf("第二次结算应罚 b，got %+v", got2)
	}
}

// 成功出口自己从账本划掉：不能被自己的失败定罪。
func TestBlameLedgerDropsSuccessfulAccount(t *testing.T) {
	var l blameLedger
	l.record("a", "m", pool.BlameBreaker, "server")
	l.record("b", "m", pool.BlameBreaker, "server")
	got := l.settle("a", "m") // a 最终成功了
	if len(got) != 1 || got[0].UID != "b" {
		t.Fatalf("只该罚 b，got %+v", got)
	}
	if l.pending() != 0 {
		t.Fatalf("a 的条目应被划掉，pending=%d", l.pending())
	}
}

// 客户端取消（context 取消）→ 丢弃归因，不罚号。
func TestDeferredBlameClientCancelDiscards(t *testing.T) {
	var calls []string
	up := fakeWithPaths(&calls, func(path, _ string) (int, string, bool) {
		if path != upstream.EpChat {
			return 200, `{"user_info":{"config_info_list":[]}}`, false
		}
		return 503, `{"msg":"upstream boom"}`, false
	})
	p := blameTestPool(true, blameTestAccounts()...)
	h := NewHandler(Config{Pool: p, Upstream: up})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctx)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req) // 客户端已断开，handler 写不出响应也正常；这里只关心「罚不罚」
	for _, st := range p.List() {
		if st.Cooling || st.ErrCount != 0 {
			t.Fatalf("取消不算反例，不该罚号：%+v", st)
		}
	}
}

// 两个开关同时打开：延迟归因结算进阶梯（而不是旧的即时记账），
// 且换号成功那一刻成功号自己的阶梯被清零。
func TestDeferredBlameFeedsLadder(t *testing.T) {
	var calls []string
	up := fakeWithPaths(&calls, func(path, authz string) (int, string, bool) {
		if path != upstream.EpChat {
			return 200, `{"user_info":{"config_info_list":[]}}`, false
		}
		if authz == "Cloud-IDE-JWT at-bad" {
			return 503, `{"msg":"boom"}`, false
		}
		return 200, soloSSE, true
	})
	p := testPoolWith(
		&auth.Auth{UID: "bad", AccessToken: "at-bad", ExpiresAt: 9999999999},
		&auth.Auth{UID: "good", AccessToken: "at-good", ExpiresAt: 9999999999},
	)
	p.SetDeferredBlame(true)
	p.SetFailLadder(true)
	p.ApplyLimits(pool.Limits{BreakerThreshold: 1, BreakerCooldown: 10 * time.Minute, BreakerCooldownMax: time.Hour})
	p.SetCredits("bad", 2000)
	p.SetCredits("good", 1000)
	p.SetRandInt64N(func(int64) int64 { return 0 })

	h := NewHandler(Config{Pool: p, Upstream: up, StreamMode: "aggregate"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != 200 {
		t.Fatalf("换号后应成功，got %d %s", rec.Code, rec.Body)
	}
	badSt, _ := p.Status("bad")
	if !badSt.Cooling {
		t.Fatalf("结算后 bad 应出池: %+v", badSt)
	}
	if l, ok := badSt.FailLadders["breaker"]; !ok || l.Streak != 1 {
		t.Fatalf("结算应写进阶梯第 1 档: %+v", badSt.FailLadders)
	}
	goodSt, _ := p.Status("good")
	if len(goodSt.FailLadders) != 0 {
		t.Fatalf("成功号不该带阶梯档位: %+v", goodSt.FailLadders)
	}
}
