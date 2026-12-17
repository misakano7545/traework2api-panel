package panel

import (
	"testing"
	"time"
)

// 样本全是本仓真实日志文案（见 internal/server、internal/pool/checkin.go）。
func TestAggregateErrorsTraeSamples(t *testing.T) {
	ts := time.Date(2026, 12, 17, 9, 30, 1, 0, time.Local)
	lines := []LogLine{
		// 同一 (账号, 类型, 模型) 两次 → 聚成一行 count=2
		{Text: `chat_stream uid=604101909685468: upstream 401 session_dead body={"code":1001}`, TS: ts},
		{Text: `chat_stream uid=604101909685468: upstream 401 session_dead body={"code":1001}`, TS: ts.Add(time.Second)},
		// 上游请求级错误：无账号，带 model 与业务码
		{Text: `WARN: 上游请求级错误 rid=req-abc model=deepseek-v4.1-flash err=solo error code=4011 msg=rate limit`, TS: ts},
		// 签到失败
		{Text: `checkin claim 253358232317424: upstream soft_rate (http 429): {"code": 3004}`, TS: ts},
		// 续写降级（info 级救援走 WARN 前缀）
		{Text: `WARN: [continue] seg=1 model=x 续写失败（status=500 err=boom）→ 降级为截断终态`, TS: ts},
		{Text: `WARN: [narration] model=x 正文停在预告句上 → 已补一次救援续写`, TS: ts},
		// 噪声：不该进汇总
		{Text: `checkin 159846356757737: already checked in`, TS: ts},
		{Text: `checkin 159846356757737: ok +50`, TS: ts},
		{Text: `checkin catch-up: 已过 9 点签到小时，补跑一轮`, TS: ts},
		{Text: `[grant] 93928512828617 code_fission_202609: code=9090 活动暂不可用`, TS: ts},
		// 未归类 WARN 不能丢
		{Text: `WARN: 某种新文案还没登记`, TS: ts},
	}
	got := AggregateErrors(lines)
	by := map[string]ErrStat{}
	for _, r := range got {
		by[r.Kind+"|"+r.Account] = r
	}
	if r, ok := by["会话失效|604101909685468"]; !ok || r.Count != 2 || r.Model != "" || r.Sev != sevBad {
		t.Errorf("会话失效聚合不对: %+v", r)
	}
	if r, ok := by["上游错误(4011)|"]; !ok || r.Model != "deepseek-v4.1-flash" || r.Code != "4011" {
		t.Errorf("上游请求级错误聚合不对: %+v", r)
	}
	if r, ok := by["签到失败|253358232317424"]; !ok || r.Sev != sevWarn {
		t.Errorf("签到失败聚合不对: %+v", r)
	}
	if r, ok := by["续写降级|"]; !ok || r.Sev != sevWarn {
		t.Errorf("续写降级聚合不对: %+v", r)
	}
	if r, ok := by["续写救援|"]; !ok || r.Sev != sevInfo {
		t.Errorf("续写救援聚合不对: %+v", r)
	}
	if r, ok := by["其他（未归类）|"]; !ok || r.Count != 1 {
		t.Errorf("未归类 WARN 被丢了: %+v", r)
	}
	if len(got) != 6 {
		t.Errorf("期望 6 行聚合，实际 %d: %+v", len(got), got)
	}
	// 排序：bad 在 warn 前，warn 在 info 前
	rank := map[string]int{sevBad: 0, sevWarn: 1, sevInfo: 2}
	for i := 1; i < len(got); i++ {
		if rank[got[i-1].Sev] > rank[got[i].Sev] {
			t.Errorf("严重度排序乱: %+v 在 %+v 前", got[i-1], got[i])
		}
	}
}
