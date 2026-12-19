package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/billing"
	"traework2api/internal/upstream"
	"traework2api/internal/usage"
)

// 账单回查里带非零缓存命中：响应 usage 补 cache 字段后，用量台账的 CH/CHN 只能算一次。
// PR #38 原先在流式/聚合分支结算成功后又 AddCacheHit，noteUsage 也已因 usage 里的
// cache_read_input_tokens 计过一次，CH 与样本数被翻倍（命中率失真）。
func TestCreditSettleCountsCacheHitOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stream bool
	}{
		{"stream", true},
		{"json", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			billBody := `{"code":0,"data":{"user_usage_group_by_session":{` +
				`"extra_info":{"input_token":100,"output_token":20,"cache_read_token":80},` +
				`"credits_by_source":{"chat":"0.4"}}}}`
			billSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, billBody)
			}))
			defer billSrv.Close()

			sse := "event:metadata\ndata:{\"model\":\"\",\"session_id\":\"s1\"}\n\n" +
				"event:output\ndata:{\"response\":\"hi\",\"tool_calls\":null}\n\n" +
				"event:token_usage\ndata:{\"prompt_tokens\":100,\"completion_tokens\":20,\"total_tokens\":120,\"cache_read_input_tokens\":0}\n\n" +
				"event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"
			up := &upstream.Client{
				HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 200,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(sse)),
					}, nil
				})},
				AgentHost: billSrv.URL,
				UgHost:    billSrv.URL,
				OAuthHost: billSrv.URL,
				ClientID:  upstream.ClientID,
			}
			rec := usage.New("")
			h := NewHandler(Config{
				Pool:             testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
				Upstream:         up,
				Billing:          billing.New(2 * time.Second),
				Usage:            rec,
				CreditsEnabled:   true,
				CreditWaitStream: 500 * time.Millisecond,
				CreditWaitBody:   500 * time.Millisecond,
			})
			body := `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`
			if tc.stream {
				body = `{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`
			}
			rr := post(h, "/v1/chat/completions", body)
			if rr.Code != 200 {
				t.Fatalf("code=%d body=%s", rr.Code, rr.Body)
			}
			if !strings.Contains(rr.Body.String(), `"credit":0.4`) {
				t.Fatalf("响应未写 usage.credit: %s", rr.Body.String())
			}
			snap := rec.Snapshot(0, nil)
			if snap.Totals.CacheHitTokens != 80 || snap.Totals.CacheSamples != 1 {
				t.Fatalf("缓存命中应只计一次: CH=%d CHN=%d（want 80 / 1）",
					snap.Totals.CacheHitTokens, snap.Totals.CacheSamples)
			}
		})
	}
}
