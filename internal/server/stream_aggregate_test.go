package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"traework2api/internal/auth"
)

// 聚合模式的核心承诺：上游**读错误**（真断流）发生在下发之前，所以可以换号，
// 客户端最终拿到的是一条完整、无缺口、只有一个 [DONE] 的流。
//
// 注意：不能用「缺 done 的干净 EOF」来造断流——那是 SOLO 32000 硬截断，
// 正确行为是**续写**（ContinueReader），不是换号。真断流要用读错误。
func TestStreamAggregateRecoversFromBrokenUpstream(t *testing.T) {
	var calls int
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		calls++
		return 200, soloSSE, true
	})
	// 让第一个账号的响应体读到一半就报错。
	origTransport := up.HTTP.Transport
	up.HTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := origTransport.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		if r.Header.Get("Authorization") != "Cloud-IDE-JWT at1" {
			return resp, nil
		}
		resp.Body = &failingReader{
			inner: resp.Body,
			limit: 30, // 读到第一帧之后立刻断
		}
		return resp, nil
	})
	h := NewHandler(Config{
		Pool: testPoolWith(
			&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999},
			&auth.Auth{UID: "u2", AccessToken: "at2", ExpiresAt: 9999999999},
		),
		Upstream:   up,
		MaxRotate:  3,
		StreamMode: "aggregate",
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	body := rec.Body.String()
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, body)
	}
	if !strings.Contains(body, "你好") {
		t.Fatalf("最终内容缺失:\n%s", body)
	}
	if n := strings.Count(body, "[DONE]"); n != 1 {
		t.Fatalf("[DONE] 应恰好一次，实际 %d 次:\n%s", n, body)
	}
	// 只断言「客户端视角没有重复/缺口」：换号与 ContinueReader 的断流盲重试
	// 都是合法恢复路径（后者在同账号内自救，不会走到换号），不该在这里锁死。
	if n := strings.Count(body, `"role":"assistant"`); n != 1 {
		t.Fatalf("客户端应只看到一条 assistant 开头，实际 %d 条:\n%s", n, body)
	}
	if strings.Count(body, "你") != 1 {
		t.Fatalf("正文应只出现一次（不得重复下发）:\n%s", body)
	}
}

// failingReader 读满 limit 字节后返回错误，模拟网络断流。
type failingReader struct {
	inner io.ReadCloser
	n     int
	limit int
}

func (f *failingReader) Read(p []byte) (int, error) {
	if f.n >= f.limit {
		return 0, io.ErrUnexpectedEOF
	}
	n, err := f.inner.Read(p)
	f.n += n
	return n, err
}

func (f *failingReader) Close() error { return f.inner.Close() }

// 聚合模式下上游整条失败（HTTP 4xx）时，一个数据帧都不该写出去。
func TestStreamAggregateUpstreamRejectWritesNothing(t *testing.T) {
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return 400, `{"code":4001,"msg":"param is invalid"}`, false
	})
	h := NewHandler(Config{
		Pool:       testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream:   up,
		MaxRotate:  1,
		StreamMode: "aggregate",
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if body := rec.Body.String(); strings.Contains(body, "data:") {
		t.Fatalf("失败时不该下发数据帧:\n%s", body)
	}
}

// 默认（off）行为必须一字不改：仍然边解析边下发。
func TestStreamOffModeKeepsStreamingBehaviour(t *testing.T) {
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return 200, soloSSE, true
	})
	h := NewHandler(Config{
		Pool:      testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream:  up,
		MaxRotate: 1,
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "你好") {
		t.Fatalf("code=%d body=%s", rec.Code, body)
	}
	if n := strings.Count(body, "[DONE]"); n != 1 {
		t.Fatalf("[DONE] 应恰好一次，实际 %d 次", n)
	}
}
