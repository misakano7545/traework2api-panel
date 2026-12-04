package keyquota

import (
	"encoding/json"
	"testing"
)

// TestQuotaParsesPercentAndAbsolute —— A 的解析面：两种写法都要认。
func TestQuotaParsesPercentAndAbsolute(t *testing.T) {
	cases := []struct {
		in   string
		abs  int64
		pct  float64
		res  int64 // 以 total=10000 解析
	}{
		{`{"daily_requests": 2000}`, 2000, 0, 2000},
		{`{"daily_requests": "2000"}`, 2000, 0, 2000},
		{`{"daily_requests": "30%"}`, 0, 30, 3000},
		{`{"daily_requests": "0%"}`, 0, 0, 0},
		{`{"daily_requests": "100%"}`, 0, 100, 10000},
		{`{"daily_requests": null}`, 0, 0, 0},
		{`{}`, 0, 0, 0},
	}
	for _, c := range cases {
		var k Key
		if err := json.Unmarshal([]byte(c.in), &k); err != nil {
			t.Fatalf("%s 解析失败: %v", c.in, err)
		}
		if got := k.DailyRequests.Resolve(10000); got != c.res {
			t.Fatalf("%s → Resolve=%d，期望 %d", c.in, got, c.res)
		}
	}
}

// TestQuotaRejectsBadPercent —— 拦截面：越界百分比必须报错，不能静默算。
func TestQuotaRejectsBadPercent(t *testing.T) {
	for _, in := range []string{`{"daily_requests": "101%"}`, `{"daily_requests": "-5%"}`, `{"daily_requests": "abc%"}`} {
		var k Key
		if err := json.Unmarshal([]byte(in), &k); err == nil {
			t.Fatalf("%s 应当报错", in)
		}
	}
}

// TestPercentWithoutTotalIsUnlimited —— 放行面：没配总量时百分比退回不限，
// 不能算出 0 把整条链路锁死。
func TestPercentWithoutTotalIsUnlimited(t *testing.T) {
	var k Key
	if err := json.Unmarshal([]byte(`{"daily_requests": "30%"}`), &k); err != nil {
		t.Fatal(err)
	}
	if got := k.DailyRequests.Resolve(0); got != 0 {
		t.Fatalf("无总量时应为 0（不限），得到 %d", got)
	}
}

// TestQuotaMarshalRoundTrip —— 写回保持原形态。
func TestQuotaMarshalRoundTrip(t *testing.T) {
	var k Key
	json.Unmarshal([]byte(`{"name":"a","key":"k","daily_requests":"30%"}`), &k)
	b, _ := json.Marshal(k)
	if !contains(string(b), `"30%"`) {
		t.Fatalf("百分比写回丢了形态: %s", b)
	}
	var k2 Key
	json.Unmarshal([]byte(`{"name":"b","key":"k","daily_requests":500}`), &k2)
	b2, _ := json.Marshal(k2)
	if !contains(string(b2), `500`) {
		t.Fatalf("绝对数写回丢了: %s", b2)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
