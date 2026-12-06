package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// 两个标记的语义必须分开（2026-12-06 伪流式/聚合重试引入）：
//   - wrote：写过任意字节，含 `: keepalive`。只说明 HTTP 200 已经开出去；
//   - dataWrote：写过真正的数据帧。它才说明内容已经交给客户端。
//
// 换号判据必须是 dataWrote。早期拿 wrote 当判据，等于让一个纯保活帧把重试能力吃掉：
// 首帧心跳会在等上游第一个数据帧的空窗里先写注释帧，那时客户端一个字都还没收到。
func TestSSECommitWriterKeepaliveIsNotDataCommit(t *testing.T) {
	rec := httptest.NewRecorder()
	c := &sseCommitWriter{ResponseWriter: rec}

	// 只有保活注释帧：HTTP 已开（committed），但数据没下发（!dataCommitted）。
	if _, err := c.Write([]byte(": keepalive\n\n")); err != nil {
		t.Fatalf("write keepalive: %v", err)
	}
	if !c.committed() {
		t.Fatal("写了注释帧，committed 应为 true（200 已经开出去，不能再写裸 JSON 错误）")
	}
	if c.dataCommitted() {
		t.Fatal("只写了保活注释帧，dataCommitted 必须为 false —— 否则换号重试被白白吃掉")
	}

	// 第一个真实数据帧之后，才允许判定「内容已交给客户端」。
	chunk := `data: {"choices":[{"delta":{"content":"hi"}}]}` + "\n\n"
	if _, err := c.Write([]byte(chunk)); err != nil {
		t.Fatalf("write chunk: %v", err)
	}
	if !c.dataCommitted() {
		t.Fatal("写了 chat.completion.chunk，dataCommitted 应为 true")
	}
}

// 一次 Write 里混着注释帧与数据帧（保活与首帧被同一个 bufio 刷出）时，
// 只要其中有数据帧就算已提交。
func TestSSECommitWriterMixedWriteCountsAsData(t *testing.T) {
	rec := httptest.NewRecorder()
	c := &sseCommitWriter{ResponseWriter: rec}
	if _, err := c.Write([]byte(": keepalive\n\ndata: [DONE]\n\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if !c.dataCommitted() {
		t.Fatal("混合写入里有 data: [DONE]，应算数据已下发")
	}
}

// 空写与纯空白不应把流标成已提交。
func TestSSECommitWriterBlankWriteNotData(t *testing.T) {
	rec := httptest.NewRecorder()
	c := &sseCommitWriter{ResponseWriter: rec}
	if _, err := c.Write([]byte("\n\n   \n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if c.dataCommitted() {
		t.Fatal("纯空白不应算数据帧")
	}
}

// event: error 也是客户端可见的收尾帧，必须算已下发——否则会在 error 之后
// 又去换号，客户端会收到第二份回答。
func TestSSECommitWriterErrorEventCountsAsData(t *testing.T) {
	rec := httptest.NewRecorder()
	c := &sseCommitWriter{ResponseWriter: rec}
	writeSSEErrorFrame(c, http.StatusBadGateway, "upstream_parse", "boom")
	if !c.dataCommitted() {
		t.Fatal("event: error 已写给客户端，应算数据已下发")
	}
}
