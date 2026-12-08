package pool

import (
	"testing"
	"time"

	"traework2api/internal/auth"
)

// TestAuthStateOf 锁死 authStateOf 的枚举映射。
//
// 这个函数是监控、告警、面板三方共用的唯一判据（不再各自解析 reason 文案），
// 所以用表驱动把它钉死：改判据就必须改这张表，评审也一眼能看出语义变化。
func TestAuthStateOf(t *testing.T) {
	cases := []struct {
		name string
		e    *entry
		want string
	}{
		{"正常", &entry{}, "ok"},
		{"禁用-11140 风控", &entry{disabled: true, reason: "403 code 11140 restricted"}, "restricted"},
		{"禁用-forbidden", &entry{disabled: true, reason: "forbidden"}, "restricted"},
		{"禁用-banned", &entry{disabled: true, reason: "account banned"}, "restricted"},
		{"禁用-unusual activity", &entry{disabled: true, reason: "unusual activity detected"}, "restricted"},
		{"禁用-违规", &entry{disabled: true, reason: "账号违规被封禁"}, "restricted"},
		{"禁用-session 失效", &entry{disabled: true, reason: "session dead"}, "reauth"},
		{"禁用-refresh 失效", &entry{disabled: true, reason: "refresh token revoked"}, "reauth"},
		{"禁用-需重新登录", &entry{disabled: true, reason: "登录态失效，请重新登录"}, "reauth"},
		{"禁用-其它原因", &entry{disabled: true, reason: "manual"}, "disabled"},
		{"累计 401 未达阈值", &entry{sessionDeadFails: 1}, "session_dead"},
		{"禁用优先于计数", &entry{disabled: true, reason: "session dead", sessionDeadFails: 2}, "reauth"},
	}
	for _, c := range cases {
		if got := authStateOf(c.e); got != c.want {
			t.Errorf("%s: authStateOf=%q want %q", c.name, got, c.want)
		}
	}
}

// TestAuthSummaryCounts 验证 AuthSummary 的分桶口径。
//
// 关键不变量：
//   - reauth/restricted 只数**已禁用**的号，且互斥（restricted 优先）
//   - session_dead 只数未禁用、且计数 > 0 的号
//   - access_expiring_7d/3d 统计**所有启用号**的 AT 剩余寿命（Trae 保活正常时不该出现）
//   - zero_credit 是 credits<=0；low_credit 是 0<credits<300
func TestAuthSummaryCounts(t *testing.T) {
	p := New("")
	now := time.Now()

	// 2 个待重登（禁用 + session 类原因）
	p.Add(&auth.Auth{UID: "reauth1", AccessToken: "a1"})
	p.Add(&auth.Auth{UID: "reauth2", AccessToken: "a2"})
	p.Disable("reauth1", "session dead")
	p.Disable("reauth2", "refresh token revoked")

	// 1 个封禁
	p.Add(&auth.Auth{UID: "banned", AccessToken: "a3"})
	p.Disable("banned", "403 code 11140 restricted")

	// 1 个未禁用、AT 还剩 5 天 → 进 7d，不进 3d
	p.Add(&auth.Auth{UID: "exp5d", AccessToken: "a4", ExpiresAt: now.Add(5 * 24 * time.Hour).Unix()})
	p.SetCredits("exp5d", 1000)

	// 1 个未禁用、AT 还剩 2 天 → 7d 和 3d 都进
	p.Add(&auth.Auth{UID: "exp2d", AccessToken: "a5", ExpiresAt: now.Add(2 * 24 * time.Hour).Unix()})
	p.SetCredits("exp2d", 1000)

	// 1 个未禁用但累计了 401（阈值内）
	p.Add(&auth.Auth{UID: "session", AccessToken: "a6"})
	p.NoteSessionDead("session")
	p.SetCredits("session", 1000)

	// 额度分层：0 分 / 299 分 / 300 分
	p.Add(&auth.Auth{UID: "zero", AccessToken: "a7"})
	p.SetCredits("zero", 0)
	p.Add(&auth.Auth{UID: "low", AccessToken: "a8"})
	p.SetCredits("low", 299)
	p.Add(&auth.Auth{UID: "exact300", AccessToken: "a9"})
	p.SetCredits("exact300", 300)

	s := p.AuthSummary()
	if s.ReauthRequired != 2 {
		t.Errorf("reauth_required=%d want 2", s.ReauthRequired)
	}
	if s.Restricted != 1 {
		t.Errorf("restricted=%d want 1", s.Restricted)
	}
	if s.SessionDead != 1 {
		t.Errorf("session_dead=%d want 1", s.SessionDead)
	}
	if s.AccessExpiring7d != 2 {
		t.Errorf("access_expiring_7d=%d want 2", s.AccessExpiring7d)
	}
	if s.AccessExpiring3d != 1 {
		t.Errorf("access_expiring_3d=%d want 1", s.AccessExpiring3d)
	}
	if s.ZeroCredit != 1 {
		t.Errorf("zero_credit=%d want 1", s.ZeroCredit)
	}
	if s.LowCredit != 1 {
		t.Errorf("low_credit=%d want 1（299 算低分，300 不算）", s.LowCredit)
	}
}

// TestAuthSummaryEmptyPool 空池不能 panic，也不能给出非零债务。
func TestAuthSummaryEmptyPool(t *testing.T) {
	s := New("").AuthSummary()
	if s.ReauthRequired != 0 || s.Restricted != 0 || s.SessionDead != 0 ||
		s.AccessExpiring7d != 0 || s.AccessExpiring3d != 0 {
		t.Fatalf("空池应为零值: %+v", s)
	}
}

// TestAuthStateOfMatchesHealthzContract 明确「哪些状态会让 /healthz/auth 变 503」。
//
// 这条不变量写在 handler 里，但判据来自这里；测试放在一起，改任何一边都能被发现。
func TestAuthStateOfMatchesHealthzContract(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "ok", AccessToken: "t1"})
	if s := p.AuthSummary(); s.ReauthRequired != 0 || s.Restricted != 0 {
		t.Fatalf("健康池不该触发 503: %+v", s)
	}

	// renew_dead 类（AT 将到期）不该让探针变红
	p.Add(&auth.Auth{UID: "soon", AccessToken: "t2", ExpiresAt: time.Now().Add(time.Hour).Unix()})
	if s := p.AuthSummary(); s.ReauthRequired != 0 || s.Restricted != 0 {
		t.Fatalf("AT 将到期不该触发 503: %+v", s)
	}

	// 禁用且是 session 类 → 应触发
	p.Disable("ok", "session dead")
	if s := p.AuthSummary(); s.ReauthRequired == 0 {
		t.Fatalf("禁用待重登应触发 503: %+v", s)
	}
}
