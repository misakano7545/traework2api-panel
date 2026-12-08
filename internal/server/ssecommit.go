// ssecommit.go 记录「SSE 流是否已经对客户端开过口」，并在已开口之后把错误降级成
// 协议内的 error 帧。
//
// 为什么需要：首帧心跳（upstream/solosse.go 的 headKeepaliveInterval）会在等上游第一个
// 数据帧的空窗里先写 `: keepalive` 注释帧——它提交了 200，于是「这次尝试彻底失败、
// 全部号都不可用」时再走 writeOpenAIError 的 JSON 分支，就会把一段裸 JSON 追加进
// 已经开始的 SSE 流：SSE 客户端要么当成脏帧忽略（表现为「流没头没尾地断在那」），
// 要么解析报错整轮失败。裸 JSON 与注释帧在线上看起来一模一样，都是「莫名断了」。
//
// 语义与参考实现 workbuddy2api 的 sseCommitWriter 一致：
//   - 未提交：照旧真实状态码 + JSON 错误体（客户端能按 HTTP 语义重试）；
//   - 已提交：只能在协议内收尾 —— event: error + data: {"error":…} + data: [DONE]，
//     状态码已是 200，改不了。
//
// 并发：所有写入都发生在同一条请求的写路径上（上游 StreamWithError 的写锁退出后
// 才轮到 handler 写错误体），所以这里不再加锁。
package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
)

// sseCommitWriter 包一层 ResponseWriter，记住有没有写过字节（含注释帧）。
//
// 两个标记的语义必须分开（2026-12-06，伪流式/聚合重试引入）：
//   - wrote：写过任意字节，含 `: keepalive` 注释帧。它只说明「HTTP 200 已经开出去了，
//     不能再改状态码、不能再写裸 JSON 错误体」；
//   - dataWrote：写过**真正的数据帧**（chat.completion.chunk / [DONE] / event: error）。
//     它才说明「内容已经交给客户端了」。
//
// 换号重试的判据必须是 dataWrote，不能用 wrote：首帧心跳会在等上游第一个数据帧的空窗里
// 先写注释帧，那时客户端一个字都还没收到，完全来得及换号。早期拿 wrote 当判据，
// 等于让一个纯保活帧把重试能力吃掉。
type sseCommitWriter struct {
	http.ResponseWriter
	wrote     bool
	dataWrote bool
}

func (c *sseCommitWriter) WriteHeader(code int) {
	c.wrote = true
	c.ResponseWriter.WriteHeader(code)
}

func (c *sseCommitWriter) Write(p []byte) (int, error) {
	c.wrote = true
	if isSSEDataFrame(p) {
		c.dataWrote = true
	}
	return c.ResponseWriter.Write(p)
}

// isSSEDataFrame 判定这一段字节是否构成「数据已下发」。
//
// 只认真正会让客户端渲染内容的帧：`data: {...}` / `data: [DONE]` / `event: error`。
// 注释帧（以 ':' 开头）不算。同时容忍一次写入里混着注释帧与数据帧（保活与首帧
// 可能被同一个 bufio 刷出）。
func isSSEDataFrame(p []byte) bool {
	for _, line := range bytes.Split(p, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		if trimmed[0] == ':' { // 注释帧 / keepalive
			continue
		}
		if bytes.HasPrefix(trimmed, []byte("data:")) || bytes.HasPrefix(trimmed, []byte("event:")) {
			return true
		}
	}
	return false
}

func (c *sseCommitWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap 让 http.ResponseController 与测试能拿到原始 writer。
func (c *sseCommitWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// committed 响应是否已经开始（写过任何字节，含保活注释帧）。
// 只用于「还能不能改状态码 / 写裸 JSON 错误体」，**不要**拿它当换号判据。
func (c *sseCommitWriter) committed() bool { return c.wrote }

// dataCommitted 是否已经把**真正的数据帧**下发给客户端。
// 这才是换号重试的判据：保活注释帧不算，客户端那时还没看到任何内容。
func (c *sseCommitWriter) dataCommitted() bool { return c.dataWrote }

// writeSSEErrorFrame 在已开始的 SSE 流里收尾：error 事件 + [DONE]。
//
// 帧格式与 upstream 侧流内错误一致（OpenAI 对象信封）：agent 侧的 SDK（openai-python
// 等）只在 data 里看到 error 键才会抛 APIError，裸字符串会被解析成「模型返回空」。
func writeSSEErrorFrame(w http.ResponseWriter, status int, code, msg string) {
	body, _ := json.Marshal(map[string]any{"error": map[string]any{
		"message": msg,
		"type":    "api_error",
		"code":    code,
		"status":  status,
	}})
	_, _ = io.WriteString(w, "event: error\ndata: "+string(body)+"\n\n")
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}
