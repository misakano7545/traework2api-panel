package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
	"traework2api/internal/upstream"
)

func TestNextFire(t *testing.T) {
	loc := time.Local
	now := time.Date(2026, 7, 27, 10, 0, 0, 0, loc)
	next := nextFire(now, []int{9, 21})
	if next.Hour() != 21 || next.Day() != 27 {
		t.Errorf("next=%v want 21:00 same day", next)
	}
	now = time.Date(2026, 7, 27, 22, 0, 0, 0, loc)
	next = nextFire(now, []int{9, 21})
	if next.Hour() != 9 || next.Day() != 28 {
		t.Errorf("next=%v want 09:00 next day", next)
	}
	now = time.Date(2026, 7, 27, 9, 0, 0, 0, loc)
	next = nextFire(now, []int{9})
	if next.Day() != 28 {
		t.Errorf("exact match should roll to next day: %v", next)
	}
}

func TestNextFireMergesSchedules(t *testing.T) {
	now := time.Date(2026, 7, 27, 20, 0, 0, 0, time.Local)
	next := nextFire(now, []int{9, 21, 22})
	if next.Hour() != 21 {
		t.Errorf("next=%v want 21 (earliest of 21/22)", next)
	}
}

// fakeUpstream 同时模拟 checkin/ent_usage/refresh。
type fakeUpstream struct {
	checkinCalls   atomic.Int32
	claimCalls     atomic.Int32
	refreshCalls   atomic.Int32
	grantCalls     atomic.Int32 // activity/action 的调用次数（日闸用例看它）
	claimResponse  string
	resourceRemain int64
	resourceUsed   int64
	// claimedFor：按账号记录「claim 成功过」（key = Authorization 头）。上游就是这个序
	// （status→claim→status 复核），假上游永远回 false 会让复核永远失败；而用一个全局标志
	// 又会让第二个账号被误当成已签（多账号用例会少签一个号）。
	claimedMu  sync.Mutex
	claimedFor map[string]bool
	// statusFailAt > 0：第 N 次及以后的 status 调用回 500（模拟复核超时/失败）。
	// 既有用例不设（0），行为不变。
	statusFailAt atomic.Int32
	// claim9095：claim 一律回 code 9095「今日已签到」（设备维度已签）。设了它就不会
	// 顺带 markClaimed——9095 的语义正是「本账号其实没签」，靠后面的 status 复核定论。
	claim9095 bool
	// checkinStatusFn 覆盖 status 的 checked_in 结论（参数是当前 isClaimed 的默认值）。
	// 用来钉「claim 之后那次复核 status 的结论直接决定 ok / pending」：
	// 默认的 markClaimed 会让 claim 成功路径的复核自动为 true，反而掩盖复核段被删。
	// nil = 用默认（按 claimedFor 判断），既有用例行为不变。
	checkinStatusFn func(defaultChecked bool) bool
	// reqMu/reqs：按到达顺序记录请求类别（status/claim/ent_usage/grant/refresh/other）。
	// 用来断言「请求序列里没有 claim」——比只数 claim 次数抗并发假阴性：
	// 计数为 0 说不出「这一轮到底走了哪条路」，序列能。
	reqMu sync.Mutex
	reqs  []string
}

// note 记录一条请求类别（server handler 调用）。
func (f *fakeUpstream) note(kind string) {
	f.reqMu.Lock()
	f.reqs = append(f.reqs, kind)
	f.reqMu.Unlock()
}

// reqSeq 返回请求类别序列的副本（并发安全）。
func (f *fakeUpstream) reqSeq() []string {
	f.reqMu.Lock()
	defer f.reqMu.Unlock()
	return append([]string(nil), f.reqs...)
}

// reqSeqSince 返回从第 n 条开始的请求类别序列。
func (f *fakeUpstream) reqSeqSince(n int) []string {
	f.reqMu.Lock()
	defer f.reqMu.Unlock()
	if n < 0 || n > len(f.reqs) {
		n = len(f.reqs)
	}
	return append([]string(nil), f.reqs[n:]...)
}

// reqCount 返回总共收到的请求条数（作序列切片的游标用）。
func (f *fakeUpstream) reqCount() int {
	f.reqMu.Lock()
	defer f.reqMu.Unlock()
	return len(f.reqs)
}

func (f *fakeUpstream) markClaimed(auth string) {
	f.claimedMu.Lock()
	defer f.claimedMu.Unlock()
	if f.claimedFor == nil {
		f.claimedFor = map[string]bool{}
	}
	f.claimedFor[auth] = true
}

func (f *fakeUpstream) isClaimed(auth string) bool {
	f.claimedMu.Lock()
	defer f.claimedMu.Unlock()
	return f.claimedFor[auth]
}

func (f *fakeUpstream) server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/checkin_credits/status"):
			f.note("status")
			n := f.checkinCalls.Add(1)
			if lim := f.statusFailAt.Load(); lim > 0 && n >= lim {
				http.Error(w, "status boom", http.StatusInternalServerError)
				return
			}
			checked := f.isClaimed(r.Header.Get("Authorization"))
			if f.checkinStatusFn != nil {
				checked = f.checkinStatusFn(checked)
			}
			flag := "false"
			if checked {
				flag = "true"
			}
			w.Write([]byte(`{"checked_in":` + flag + `,"credits":200,"enable":true}`))
		case strings.HasSuffix(r.URL.Path, "/checkin_credits/claim"):
			f.note("claim")
			f.claimCalls.Add(1)
			body := f.claimResponse
			if f.claim9095 {
				body = `{"code":9095,"message":"今日已签到"}`
			}
			if body == "" {
				body = `{"code":0,"message":"success"}`
			}
			if strings.Contains(body, `"code":0`) {
				f.markClaimed(r.Header.Get("Authorization"))
			}
			w.Write([]byte(body))
		case strings.HasSuffix(r.URL.Path, "/ide_user_ent_usage"):
			w.Write([]byte(`{"is_credits_billing":true,"user_entitlement_pack_list":[{"entitlement_base_info":{"quota":{"credits_limit":` +
				jsonI64(f.resourceRemain) + `}},"usage":{"credits_amount":` + jsonI64(f.resourceUsed) + `}}]}`))
		// 活动/权益领取：清单回一条券活动，action 回「已领 + 券名」，两条兜底入口都回「暂不可用」
		case strings.HasSuffix(r.URL.Path, "/ug/activity/info"):
			w.Write([]byte(`{"commercial_activities":[{"activity_id":"act_a","activity_type":108,"Enabled":true}]}`))
		case strings.HasSuffix(r.URL.Path, "/ug/activity/action"):
			f.grantCalls.Add(1)
			w.Write([]byte(`{"work_extra":{"granted":true,"prize_text":"测试券"}}`))
		case strings.HasSuffix(r.URL.Path, "/grant_work_benefit"),
			strings.HasSuffix(r.URL.Path, "/work_fission/grant"):
			w.Write([]byte(`{"code":9069,"message":"活动暂不可用"}`))
		case strings.HasSuffix(r.URL.Path, "/ExchangeToken"):
			f.refreshCalls.Add(1)
			w.Write([]byte(`{"Result":{"Token":"newat","RefreshToken":"newrt","TokenExpireAt":1786805537,"TokenExpireDuration":1209600}}`))
		default:
			http.Error(w, "not found: "+r.URL.Path, 404)
		}
	}))
}

func jsonI64(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func newTestScheduler(f *fakeUpstream, p *pool.Pool, srv *httptest.Server) *Scheduler {
	// 账号间间隔在生产是 3~6s 的墙钟等待：测试里置 0，否则每条多账号用例白等十几秒
	// （要验间隔本身的用例自己设）。
	checkinGap, checkinGapJitter = 0, 0
	up := &upstream.Client{
		HTTP:      srv.Client(),
		AgentHost: srv.URL,
		UgHost:    srv.URL,
		OAuthHost: srv.URL,
		ClientID:  upstream.ClientID,
	}
	return New(Config{
		Pool:           p,
		Upstream:       up,
		CheckinHours:   []int{9},
		KeepaliveHours: []int{3},
	})
}

// TestCheckinGrantsOncePerDay 活动领取每天只跑一次：补签扫描每小时都会走到 CheckinUID，
// 不设日闸就是每小时 N 次上游请求/号。第二次调用必须被闸住，且结论仍能回报给面板。
func TestCheckinGrantsOncePerDay(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 500, resourceUsed: 100}
	srv := f.server()
	defer srv.Close()
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	s := newTestScheduler(f, p, srv)

	res, err := s.CheckinUID("u1")
	if err != nil {
		t.Fatalf("checkin: %v", err)
	}
	if !strings.Contains(res.Grants, "测试券") {
		t.Errorf("首次签到应带上活动结论，实得 %q", res.Grants)
	}
	res2, err := s.CheckinUID("u1")
	if err != nil {
		t.Fatalf("checkin 2: %v", err)
	}
	if res2.Grants != "" {
		t.Errorf("同一天第二次不该再领，实得 %q", res2.Grants)
	}
	if n := f.grantCalls.Load(); n != 1 {
		t.Errorf("activity/action 应只打 1 次（日闸），实得 %d", n)
	}
}

func TestRunCheckinReenablesCoolingAccount(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 500, resourceUsed: 120}
	srv := f.server()
	defer srv.Close()

	p := pool.New("")
	a := &auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999}
	p.Add(a)
	p.Cooldown("u1", pool.CoolPlan, time.Hour, "plan limit")

	s := newTestScheduler(f, p, srv)
	s.RunCheckinNow()
	// 2 次 = 签到前探一次 + claim 后复核一次（复核是新增的第三步）。
	if f.checkinCalls.Load() != 2 {
		t.Errorf("checkin status calls=%d want 2", f.checkinCalls.Load())
	}
	if f.claimCalls.Load() != 1 {
		t.Errorf("claim calls=%d", f.claimCalls.Load())
	}
	st, _ := p.Status("u1")
	if st.Cooling {
		t.Errorf("account should be reenabled after checkin with credits: %+v", st)
	}
	if st.Credits != 380 {
		t.Errorf("credits=%d want 380", st.Credits)
	}
}

// 补签循环：Run() 起来后按间隔重扫（没签上的账号下一个整点还有机会）。
// 修的是「一天只在 checkin_hours 打一枪，撞上 9074 就整天白过」。
// 这里让 claim 成功，好观察 tick 在扫；失败后进 5 分钟冷却不再扫是设计如此
// （见 TestCheckinBusinessErrorCoolsAccount）。走 Run() 而不是直接调循环，顺带验接线。
func TestCheckinRetryLoopRescans(t *testing.T) {
	f := &fakeUpstream{
		claimResponse:  `{"code":0,"message":"success"}`,
		resourceRemain: 4500,
	}
	srv := f.server()
	defer srv.Close()
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	s := newTestScheduler(f, p, srv)
	s.mu.Lock()
	s.cfg.CheckinEnabled = true // 与 catch-up 测试同一套写配置的姿势
	// 补签只在「已过当日计划时点」之后放行（见 checkinDue），默认 [9] 会让
	// 凌晨跑的 CI 扫不到东西。本用例要观察的是重扫本身，计划时点设 0 点常开。
	s.cfg.CheckinHours = []int{0}
	s.mu.Unlock()

	old := checkinRetryInterval
	checkinRetryInterval = 20 * time.Millisecond
	defer func() { checkinRetryInterval = old }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)

	// 期望至少两个 tick 各扫一轮。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && f.checkinCalls.Load() < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if got := f.checkinCalls.Load(); got < 2 {
		t.Fatalf("补签扫描次数=%d want ≥2（Run 应起循环并按间隔重扫）", got)
	}
}

// 签到结果要带出「本次拿多少分」：上游 status 的 credits 落到 result.Credits，
// 面板据此回报「+N 分」而不是拿积分包合计冒充。extra_credits 不计入（实测没入账）。
func TestCheckinUIDReportsEarnedCredits(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 4500} // claim 默认成功；status 固定 credits=200
	srv := f.server()
	defer srv.Close()
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", Nickname: "甲", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})

	res, err := newTestScheduler(f, p, srv).CheckinUID("u1")
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if res.Status != "ok" || res.Credits != 200 || res.Nickname != "甲" {
		t.Errorf("结果=%+v want ok/200/甲", res)
	}
}

func TestCheckinUIDReturnsClaimBusinessError(t *testing.T) {
	f := &fakeUpstream{
		claimResponse:  `{"code":9074,"message":"当前参与用户太多，请稍后再试"}`,
		resourceRemain: 4500,
	}
	srv := f.server()
	defer srv.Close()
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})

	_, err := newTestScheduler(f, p, srv).CheckinUID("u1")
	if err == nil || !strings.Contains(err.Error(), "当前参与用户太多") {
		t.Fatalf("err=%v", err)
	}
}

func TestRunCheckinNowReturnsFailures(t *testing.T) {
	f := &fakeUpstream{claimResponse: `{"code":9074,"message":"当前参与用户太多，请稍后再试"}`}
	srv := f.server()
	defer srv.Close()
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})

	_, errs := newTestScheduler(f, p, srv).RunCheckinNow()
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "u1") {
		t.Fatalf("errs=%v", errs)
	}
}

func TestRunCheckinSkipsDisabled(t *testing.T) {
	f := &fakeUpstream{}
	srv := f.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.Disable("u1", "session dead")

	s := newTestScheduler(f, p, srv)
	s.RunCheckinNow()
	if f.checkinCalls.Load() != 0 {
		t.Errorf("disabled account should be skipped, calls=%d", f.checkinCalls.Load())
	}
}

func TestRunRefreshRefreshesTokens(t *testing.T) {
	f := &fakeUpstream{}
	srv := f.server()
	defer srv.Close()

	p := pool.New("")
	a := &auth.Auth{UID: "u1", AccessToken: "old", RefreshToken: "rt", ExpiresAt: 1, ApiHost: srv.URL}
	p.Add(a)

	s := newTestScheduler(f, p, srv)
	s.RunRefreshNow()
	if f.refreshCalls.Load() != 1 {
		t.Errorf("refresh calls=%d", f.refreshCalls.Load())
	}
	if a.AccessToken != "newat" {
		t.Errorf("token not updated: %s", a.AccessToken)
	}
}

func TestRunRefreshRefreshesFreshTokenToo(t *testing.T) {
	// 保活不看剩余有效期：access token 活 14 天，只在过期前 24h 刷等于 refresh 链
	// 十天半个月没人碰，上游一过期就只能重登（掉线）。每天刷一遍才活得久。
	f := &fakeUpstream{}
	srv := f.server()
	defer srv.Close()

	p := pool.New("")
	a := &auth.Auth{UID: "u1", AccessToken: "fresh", RefreshToken: "rt", ExpiresAt: 9999999999, ApiHost: srv.URL}
	p.Add(a)

	s := newTestScheduler(f, p, srv)
	s.RunRefreshNow()
	if f.refreshCalls.Load() != 1 {
		t.Errorf("保活应无条件刷一遍, calls=%d", f.refreshCalls.Load())
	}
	if a.AccessToken != "newat" {
		t.Errorf("token 未更新: %s", a.AccessToken)
	}
}

func TestRunRefreshSessionDeadNeedsThreeStrikes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		w.Write([]byte(`{"code":20101,"msg":"login required"}`))
	}))
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "old", RefreshToken: "rt", ExpiresAt: 1, ApiHost: srv.URL})

	up := &upstream.Client{HTTP: srv.Client(), AgentHost: srv.URL, UgHost: srv.URL, OAuthHost: srv.URL, ClientID: upstream.ClientID}
	s := New(Config{Pool: p, Upstream: up})
	for i := 1; i <= 2; i++ {
		s.RunRefreshNow()
		if st, _ := p.Status("u1"); st.Disabled {
			t.Fatalf("第 %d 次 session 失效就禁用了（一次 401 不该杀号）: %+v", i, st)
		}
	}
	s.RunRefreshNow()
	st, _ := p.Status("u1")
	if !st.Disabled {
		t.Errorf("连续 3 次 session 失效仍不禁用: %+v", st)
	}
}

// failFirstTransport 让第 n 次 claim 在网络层失败（模拟连接被拒）。
type failFirstTransport struct {
	inner    http.RoundTripper
	fail     atomic.Int32
	attempts atomic.Int32
}

func (t *failFirstTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.Contains(r.URL.Path, "/claim") {
		return t.inner.RoundTrip(r)
	}
	t.attempts.Add(1)
	if t.fail.Add(-1) >= 0 {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	}
	return t.inner.RoundTrip(r)
}

func flakyClient(srv *httptest.Server, failures int32) (*upstream.Client, *failFirstTransport) {
	tr := &failFirstTransport{inner: srv.Client().Transport}
	tr.fail.Store(failures)
	return &upstream.Client{
		HTTP:      &http.Client{Transport: tr},
		AgentHost: srv.URL,
		UgHost:    srv.URL,
		OAuthHost: srv.URL,
		ClientID:  upstream.ClientID,
	}, tr
}

// 业务失败必须给账号上冷却，否则下一轮或用户连点会立刻再打一次上游。
func TestCheckinBusinessErrorCoolsAccount(t *testing.T) {
	f := &fakeUpstream{claimResponse: `{"code":9074,"message":"当前参与用户太多，请稍后再试"}`, resourceRemain: 4500}
	srv := f.server()
	defer srv.Close()
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})

	_, _ = newTestScheduler(f, p, srv).CheckinUID("u1")
	st, _ := p.Status("u1")
	if !st.CheckinCooling {
		t.Fatalf("business error must set checkin cooldown: %+v", st)
	}
	// 9074 只是签到接口拥塞，账号的对话额度没事，不能踢出代理选号。
	if st.Cooling {
		t.Fatalf("签到失败不得影响网关选号: %+v", st)
	}
}

// 签到失败不得给网关冷却域塞东西：即便余额为 0（「签到解冻」不生效），
// 也不该因为签到失败把账号踢出代理选号。
func TestCheckinFailureAddsNoGatewayCooldown(t *testing.T) {
	f := &fakeUpstream{claimResponse: `{"code":9074,"message":"congested"}`}
	srv := f.server()
	defer srv.Close()
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})

	_, _ = newTestScheduler(f, p, srv).CheckinUID("u1")
	st, _ := p.Status("u1")
	if st.Cooling {
		t.Fatalf("签到失败把账号踢出了代理选号: %+v", st)
	}
	if !st.CheckinCooling {
		t.Fatalf("签到冷却未生效: %+v", st)
	}
}

// 网络层失败重试一次；业务失败绝不重试（重试只会成倍打上游、触发风控）。
func TestClaimRetriesNetworkError(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 500}
	srv := f.server()
	defer srv.Close()
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})

	up, tr := flakyClient(srv, 1)
	s := New(Config{Pool: p, Upstream: up, CheckinHours: []int{9}})
	if _, err := s.CheckinUID("u1"); err != nil {
		t.Fatalf("retry should recover: %v", err)
	}
	if got := tr.attempts.Load(); got != 2 {
		t.Fatalf("transport attempts=%d want 2 (1 fail + 1 retry)", got)
	}
	if got := f.claimCalls.Load(); got != 1 {
		t.Fatalf("仅重试成功的那次才落到服务端：claim calls=%d want 1", got)
	}
}

func TestClaimNotRetriedOnBusinessError(t *testing.T) {
	f := &fakeUpstream{claimResponse: `{"code":9074,"message":"too many"}`, resourceRemain: 500}
	srv := f.server()
	defer srv.Close()
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})

	_, _ = newTestScheduler(f, p, srv).CheckinUID("u1")
	if got := f.claimCalls.Load(); got != 1 {
		t.Fatalf("claim calls=%d want 1, business failure must not retry", got)
	}
}

// 排程定在 9 点而进程 10 点才起来是常态，不补跑等于当天整天不签。
func TestCatchUpRunsAfterCheckinHour(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 500}
	srv := f.server()
	defer srv.Close()
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})

	s := newTestScheduler(f, p, srv)
	s.mu.Lock()
	s.cfg.CheckinHours = []int{time.Now().Hour()} // 已到点
	s.cfg.CheckinEnabled = true
	s.mu.Unlock()
	s.CatchUp()
	if got := f.checkinCalls.Load(); got != 2 { // 探测 + claim 后复核
		t.Fatalf("catch-up must check in: status calls=%d want 2", got)
	}
}

func TestCatchUpSkipsBeforeCheckinHour(t *testing.T) {
	now := time.Now().Hour()
	if now >= 23 {
		t.Skip("当天已无更晚的整点可构造")
	}
	f := &fakeUpstream{resourceRemain: 500}
	srv := f.server()
	defer srv.Close()
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})

	s := newTestScheduler(f, p, srv)
	s.mu.Lock()
	s.cfg.CheckinHours = []int{now + 1} // 还没到点
	s.mu.Unlock()
	s.CatchUp()
	if got := f.checkinCalls.Load(); got != 0 {
		t.Fatalf("catch-up must not run before the hour: status calls=%d", got)
	}
}

// perAccountUpstream 按 access token 区分账号，记录 claim 顺序。
type perAccountUpstream struct {
	expire map[string]int64 // token -> 最早到期时间
	claims []string         // claim 顺序（token）
}

func (f *perAccountUpstream) server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Cloud-IDE-JWT ")
		switch {
		case strings.HasSuffix(r.URL.Path, "/checkin_credits/status"):
			w.Write([]byte(`{"checked_in":false,"credits":100,"enable":true}`))
		case strings.HasSuffix(r.URL.Path, "/checkin_credits/claim"):
			f.claims = append(f.claims, token)
			w.Write([]byte(`{"code":0,"message":"success"}`))
		case strings.HasSuffix(r.URL.Path, "/ide_user_ent_usage"):
			w.Write([]byte(`{"is_credits_billing":true,"user_entitlement_pack_list":[{"entitlement_base_info":{"quota":{"credits_limit":100}},"usage":{"credits_amount":0},"expire_time":` +
				jsonI64(f.expire[token]) + `}]}`))
		default:
			http.Error(w, "not found: "+r.URL.Path, 404)
		}
	}))
}

// 签到顺序不是池内顺序，而是积分到期紧迫度：最早到期先签。
// 上游对每日签发存在限频约束，把快过期的账号排前面，限频窗口用尽时有效积分留存最大。
func TestCheckinOrdersByEarliestExpiry(t *testing.T) {
	now := time.Now().Unix()
	// u2 更早到期；UID 排序是 u1 在前，所以「池内顺序」与「紧迫度顺序」不同。
	f := &perAccountUpstream{expire: map[string]int64{"tok1": now + 86400*30, "tok2": now + 86400}}
	srv := f.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "tok1", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.Add(&auth.Auth{UID: "u2", AccessToken: "tok2", RefreshToken: "rt", ExpiresAt: 9999999999})

	up := &upstream.Client{HTTP: srv.Client(), AgentHost: srv.URL, UgHost: srv.URL, OAuthHost: srv.URL, ClientID: upstream.ClientID}
	New(Config{Pool: p, Upstream: up, CheckinHours: []int{9}}).RunCheckinNow()

	if len(f.claims) != 2 || f.claims[0] != "tok2" {
		t.Fatalf("claim order=%v want tok2 先（最早到期）", f.claims)
	}
}

// 已过期的包不参与紧迫度：只有 expire_time > now 的包算。
func TestCheckinIgnoresExpiredPackageForOrdering(t *testing.T) {
	now := time.Now().Unix()
	// u1 唯一的包已过期，u2 有未来到期 → u2 更紧迫。
	f := &perAccountUpstream{expire: map[string]int64{"tok1": now - 86400, "tok2": now + 86400*30}}
	srv := f.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "tok1", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.Add(&auth.Auth{UID: "u2", AccessToken: "tok2", RefreshToken: "rt", ExpiresAt: 9999999999})

	up := &upstream.Client{HTTP: srv.Client(), AgentHost: srv.URL, UgHost: srv.URL, OAuthHost: srv.URL, ClientID: upstream.ClientID}
	New(Config{Pool: p, Upstream: up, CheckinHours: []int{9}}).RunCheckinNow()

	if len(f.claims) != 2 || f.claims[0] != "tok2" {
		t.Fatalf("claim order=%v want tok2 先（u1 的包已过期）", f.claims)
	}
}

// 自动轮次跳过签到冷却中的账号，避免对拥塞的上游反复重试。
func TestRunCheckinSkipsAccountsInCheckinCooldown(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 500}
	srv := f.server()
	defer srv.Close()
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.CooldownCheckin("u1", 5*time.Minute, "congested")

	newTestScheduler(f, p, srv).RunCheckinNow()
	if got := f.checkinCalls.Load(); got != 0 {
		t.Fatalf("签到冷却中的账号应被跳过: status calls=%d", got)
	}
}

// 手动单账号签到是明确意图，不被自动轮次的冷却过滤挡住。
func TestManualCheckinIgnoresCheckinCooldown(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 500}
	srv := f.server()
	defer srv.Close()
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.CooldownCheckin("u1", 5*time.Minute, "congested")

	if _, err := newTestScheduler(f, p, srv).CheckinUID("u1"); err != nil {
		t.Fatalf("manual checkin must run: %v", err)
	}
	if got := f.checkinCalls.Load(); got != 2 { // 探测 + claim 后复核
		t.Fatalf("status calls=%d want 2", got)
	}
}

// 周期余额刷新只更新余额，不解除冷却：否则熔断/降权/计划冷却每 5 分钟被清一次。
func TestBalanceRefreshDoesNotUnfreeze(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 500}
	srv := f.server()
	defer srv.Close()
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.CooldownPlan("u1") // 计划冷却中

	s := newTestScheduler(f, p, srv)
	s.RunBalanceRefresh()

	st, _ := p.Status("u1")
	if !st.Cooling {
		t.Fatalf("余额刷新不该解冻: %+v", st)
	}
	if st.Credits != 500 {
		t.Fatalf("余额应被刷新: %+v", st)
	}
}

// TestCheckinRetryDueHonoursSchedule 补签扫描不该抢在计划时点之前。
//
// 上游签到日切是自然日 00:00，补签 loop 每小时无条件扫一遍就会把签到做在
// 00:30，checkin_hours 写的 9 点从此拿不到首签（实测连续 10 天的签到包发放
// 时刻都在 00:30~00:54，分钟偏移还随进程重启漂）。闸门必须是「计划时点之后
// 才补」，而不是「反正在当天就补」。
func TestCheckinRetryDueHonoursSchedule(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 4500}
	srv := f.server()
	defer srv.Close()
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	s := newTestScheduler(f, p, srv)
	day := time.Date(2026, 10, 29, 0, 0, 0, 0, time.Local)

	cases := []struct {
		name  string
		hours []int
		at    time.Time
		want  bool
	}{
		// 计划 9 点：日切（00:00）之后但在计划时点之前 → 不放行
		{"计划9点-凌晨0点半", []int{9}, day.Add(30 * time.Minute), false},
		{"计划9点-8点59", []int{9}, day.Add(8*time.Hour + 59*time.Minute), false},
		{"计划9点-9点整", []int{9}, day.Add(9 * time.Hour), true},
		{"计划9点-晚上", []int{9}, day.Add(21 * time.Hour), true},
		// 多档取最早：过了首档就该补
		{"多档9/21-10点", []int{9, 21}, day.Add(10 * time.Hour), true},
		{"多档9/21-8点", []int{9, 21}, day.Add(8 * time.Hour), false},
		// 计划 0 点：整日可补（老行为）
		{"计划0点-凌晨", []int{0}, day.Add(30 * time.Minute), true},
		// 没配置计划时点 → 不设闸
		{"未配置", nil, day.Add(30 * time.Minute), true},
	}
	for _, c := range cases {
		s.mu.Lock()
		s.cfg.CheckinHours = c.hours
		s.mu.Unlock()
		if got := s.checkinDue(c.at); got != c.want {
			t.Errorf("%s: checkinDue(%s)=%v want %v（hours=%v）",
				c.name, c.at.Format("15:04"), got, c.want, c.hours)
		}
	}
}
