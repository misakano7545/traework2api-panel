package upstream

import (
	"io"
	"strings"
	"testing"
	"time"
)

func mkRC(s string) io.ReadCloser { return io.NopCloser(strings.NewReader(s)) }

const metaOnly = "event:metadata\ndata:{\"session_id\":\"s1\"}\n\nevent:timing_cost\ndata:{\"name\":\"x\"}\n\n"

// 首字来得快：判定为「看到首字」，且已缓冲字节一个不少地交回去。
func TestPrefetchSeesFirstToken(t *testing.T) {
	src := metaOnly + "event:output\ndata:{\"response\":\"你好\"}\n\nevent:done\ndata:{}\n\n"
	r := PrefetchFirstToken(mkRC(src), 2*time.Second, 0)
	if r.Err != nil || r.TimedOut || !r.SawFirst {
		t.Fatalf("应看到首字: %+v", r)
	}
	got, _ := io.ReadAll(r.Reader)
	if string(got) != src {
		t.Fatalf("缓冲字节必须完整交回，got=%q", string(got))
	}
}

// 只有 metadata/timing_cost 不算首字：必须一直等到超时。
func TestPrefetchTimeoutWithoutFirstToken(t *testing.T) {
	// 用一个「慢但不断」的 reader：先给 meta，然后阻塞到超时。
	pr, pw := io.Pipe()
	go func() {
		pw.Write([]byte(metaOnly))
		time.Sleep(300 * time.Millisecond)
		pw.Write([]byte("event:output\ndata:{\"response\":\"迟到的首字\"}\n\n"))
		pw.Close()
	}()
	r := PrefetchFirstToken(pr, 80*time.Millisecond, 0)
	if !r.TimedOut || r.SawFirst {
		t.Fatalf("应超时且未看到首字: %+v", r)
	}
	if r.Err != nil {
		t.Fatalf("超时不该带错误: %v", r.Err)
	}
	// 关键：缓冲里已有 metadata，后续聚合必须能继续读到迟到的那帧（不重发请求）。
	rest, _ := io.ReadAll(r.Reader)
	if !strings.Contains(string(rest), "迟到的首字") {
		t.Fatalf("超时后应能继续读到上游剩余内容，got=%q", string(rest))
	}
}

// 首字是思考链也算（reasoning_content 先于正文是常态）。
func TestPrefetchReasoningCountsAsFirstToken(t *testing.T) {
	src := metaOnly + "event:output\ndata:{\"reasoning_content\":\"先想一想\"}\n\n"
	r := PrefetchFirstToken(mkRC(src), 2*time.Second, 0)
	if !r.SawFirst {
		t.Fatalf("思考链应算首字: %+v", r)
	}
}

// 空 output 不算首字（上游会发 response:"" 的占位帧）。
func TestPrefetchEmptyOutputIsNotFirstToken(t *testing.T) {
	src := metaOnly + "event:output\ndata:{\"response\":\"\"}\n\n"
	pr, pw := io.Pipe()
	go func() { pw.Write([]byte(src)); time.Sleep(300 * time.Millisecond); pw.Close() }()
	r := PrefetchFirstToken(pr, 80*time.Millisecond, 0)
	if r.SawFirst {
		t.Fatal("空 output 不该算首字")
	}
}

// 超限必须报错（尚未下发，调用方可以换号）。
func TestPrefetchTooLarge(t *testing.T) {
	src := "event:metadata\ndata:{\"" + strings.Repeat("x", 5000) + "\"}\n\n"
	r := PrefetchFirstToken(mkRC(src), 2*time.Second, 1000)
	if r.Err == nil {
		t.Fatal("超过缓冲上限应报错")
	}
}
