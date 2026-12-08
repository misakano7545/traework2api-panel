package scheduler

import (
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
)

// 不变量：byUrgency 的取时口径必须与旧版逐字节一致——每个账号轮到自己时
// 各自取一次「现在」，而不是一轮只取一次快照。
//
// 旧版是循环内 CheckinRoundSkip(st.UID, time.Now())；改成循环外快照后，
// 遍历途中冷却到期的账号会被白白多挡一轮。这里让 u2 的整轮冷却在
// u1→u2 之间到期（List 按 UID 排序，u1 先于 u2），钉住 u2 本轮必须被纳入。
func TestByUrgencyTakesNowPerAccount(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 500}
	srv := f.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at1", RefreshToken: "rt1", ExpiresAt: 9999999999})
	p.Add(&auth.Auth{UID: "u2", AccessToken: "at2", RefreshToken: "rt2", ExpiresAt: 9999999999})

	base := time.Now()
	p.CooldownCheckin("u2", 30*time.Second, "test: 冷却在遍历途中到期")

	s := newTestScheduler(f, p, srv)
	calls := 0
	s.SetNowFunc(func() time.Time {
		calls++
		if calls == 1 {
			return base // u1 轮次：u2 仍在冷却，轮不到它
		}
		return base.Add(2 * time.Minute) // u2 轮次：冷却已到期，必须纳入
	})

	got := s.byUrgency()
	if len(got) != 2 || got[0] != "u1" || got[1] != "u2" {
		t.Fatalf("遍历途中冷却到期的账号本轮就该纳入：got %v（now 取用 %d 次；"+
			"循环外一次快照会把 u2 多挡一轮）", got, calls)
	}
}
