package scheduler

import (
	"path/filepath"
	"testing"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
)

// 9074 触发的换指纹在轮换开关打开时受限：1 小时内第二次不换（seed 不动）；
// 关开关立刻恢复旧行为（每次都换）。
func TestCheckinPathRotationRespectsLimiter(t *testing.T) {
	dir := t.TempDir()
	f := &fakeUpstream{claimResponse: `{"code":9074,"message":"当前参与用户太多"}`, resourceRemain: 500}
	srv := f.server()
	defer srv.Close()

	p := pool.New(filepath.Join(dir, "state.json"))
	p.SetCheckinDeviceRotation(true)
	p.Add(&auth.Auth{
		UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999,
		FilePath: filepath.Join(dir, "u1.json"),
	})
	s := newTestScheduler(f, p, srv)

	if _, err := s.CheckinUID("u1"); err == nil {
		t.Fatal("9074 应如实报失败")
	}
	if seed := p.AuthByUID("u1").DeviceSeedValue(); seed != 1 {
		t.Fatalf("首次 9074 应换指纹，seed=%d", seed)
	}
	if _, err := s.CheckinUID("u1"); err == nil {
		t.Fatal("第二轮仍应报 9074")
	}
	if seed := p.AuthByUID("u1").DeviceSeedValue(); seed != 1 {
		t.Errorf("1 小时内不该二次换指纹，seed=%d", seed)
	}

	// 热关：恢复旧行为，下一次 9074 立刻换。
	p.SetCheckinDeviceRotation(false)
	if _, err := s.CheckinUID("u1"); err == nil {
		t.Fatal("第三轮仍应报 9074")
	}
	if seed := p.AuthByUID("u1").DeviceSeedValue(); seed != 2 {
		t.Errorf("关闭轮换限频后应每次立即换，seed=%d", seed)
	}
}
