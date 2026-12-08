package upstream

import "testing"

// TestClassifyNoBlameWhitelist 钉住「不罚号」白名单的两面：
// 该放行的必须放行（不记账号账），该罚的必须照旧罚 —— 只测一面必翻车。
func TestClassifyNoBlameWhitelist(t *testing.T) {
	pass := []struct {
		name   string
		status int
		body   string
	}{
		{"排队业务码", 400, `{"code":10605,"message":"queued"}`},
		{"排队文案", 403, `{"message":"request isQueued, please retry"}`},
		{"内容审核", 400, `{"code":4000,"message":"content_policy violation"}`},
		{"参数非法", 400, `{"error":{"message":"invalid_parameter: messages[0]"}}`},
		{"模型不存在", 400, `{"message":"Cannot find model xxx"}`},
	}
	for _, c := range pass {
		if got := Classify(c.status, c.body); got != ErrNone {
			t.Errorf("%s: 应判不罚号(ErrNone)，得 %v", c.name, got)
		}
	}

	// 反面：这些必须继续走原来的罚号/冷却路径，不能被白名单吞掉。
	blame := []struct {
		name   string
		status int
		body   string
		want   ErrKind
	}{
		{"429限流", 429, `{"message":"rate limited"}`, ErrSoftRate},
		{"401失效", 401, `{"message":"unauthorized"}`, ErrSessionDead},
		{"5xx", 500, `{"message":"internal error"}`, ErrServer},
		{"1005权益", 403, `{"code":1005,"message":"plan limit"}`, ErrPlanLimit},
		{"普通4xx", 400, `{"message":"something else entirely"}`, ErrClient},
	}
	for _, c := range blame {
		if got := Classify(c.status, c.body); got != c.want {
			t.Errorf("%s: 应判 %v，得 %v（白名单误吞）", c.name, c.want, got)
		}
	}
}
