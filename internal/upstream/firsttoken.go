package upstream

import (
	"bytes"
	"io"
	"strings"
	"sync"
	"time"
)

// PrefetchResult 首字预取的结果。
type PrefetchResult struct {
	// Reader 已缓冲的字节在前、上游剩余字节在后；调用方可直接拿去聚合或转发。
	Reader io.ReadCloser
	// SawFirst 是否在超时前看到「首字」。
	SawFirst bool
	// TimedOut 是否因超时而提前返回（SawFirst=false 时才有意义）。
	TimedOut bool
	// Err 预读过程中遇到的错误（上游断流/超长）。非 nil 时 Reader 仍可用，
	// 但调用方通常应直接按失败处理（一个数据帧都还没下发，换号最干净）。
	Err error
}

// PrefetchFirstToken 预读到「首字出现」或「超时」为止，返回一个把已读字节接回去的 Reader。
//
// 为什么需要（2026-12-06，hybrid 模式）：
//   - 纯聚合能无损换号，但 TTFT 变成「完整回答耗时」；
//   - 纯真流式 TTFT 好，但首帧一旦下发就无法换号。
//
// hybrid 用一次预取折中：首字来得快就直接真流式（TTFT 与现在一致），
// 迟迟不来就在尚未下发任何内容时切换到聚合路径，从而保留换号能力。
//
// 关键：**不重发请求**。超时后缓冲里的字节原样交给聚合侧继续消费，
// 否则等于同一个 prompt 让上游算两遍（既费额度又可能命不中缓存）。
//
// 实现约束：上游 body 只能有一个读者。预读 goroutine 是唯一读端，
// 它把数据灌进 channel；返回的 Reader 从「缓冲 + channel」取字节。
// （早期版本让 goroutine 和 Reader 各读一次 src，超时后两边抢读，
//
//	实测超时后读不到剩余内容。）
func PrefetchFirstToken(src io.ReadCloser, timeout time.Duration, maxBuf int64) PrefetchResult {
	if timeout <= 0 {
		return PrefetchResult{Reader: src, TimedOut: true}
	}

	ch := make(chan prefetchChunk, 8)
	quit := make(chan struct{})
	var closeOnce sync.Once

	// 唯一读端。
	go func() {
		for {
			buf := make([]byte, 16*1024)
			n, err := src.Read(buf)
			if n > 0 {
				select {
				case ch <- prefetchChunk{data: buf[:n]}:
				case <-quit:
					return
				}
			}
			if err != nil {
				select {
				case ch <- prefetchChunk{err: err}:
				case <-quit:
				}
				return
			}
		}
	}()

	var acc bytes.Buffer
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		select {
		case c := <-ch:
			if len(c.data) > 0 {
				acc.Write(c.data)
				if maxBuf > 0 && int64(acc.Len()) > maxBuf {
					return PrefetchResult{
						Reader: newBufferedChannelReader(acc.Bytes(), ch, quit, &closeOnce, src),
						Err:    errAggregateTooLarge,
					}
				}
				if hasFirstToken(acc.Bytes()) {
					return PrefetchResult{
						Reader:   newBufferedChannelReader(acc.Bytes(), ch, quit, &closeOnce, src),
						SawFirst: true,
					}
				}
			}
			if c.err != nil {
				r := newBufferedChannelReader(acc.Bytes(), ch, quit, &closeOnce, src)
				if c.err == io.EOF {
					return PrefetchResult{Reader: r, Err: io.EOF}
				}
				return PrefetchResult{Reader: r, Err: c.err}
			}
		case <-timer.C:
			return PrefetchResult{
				Reader:   newBufferedChannelReader(acc.Bytes(), ch, quit, &closeOnce, src),
				TimedOut: true,
			}
		}
	}
}

// prefetchChunk 预读 goroutine 与 channelReader 之间传递的数据块。
type prefetchChunk struct {
	data []byte
	err  error
}

// channelReader 先吐缓冲，再从 channel 取预读 goroutine 后续读到的字节。
type channelReader struct {
	prefix    []byte
	off       int
	ch        <-chan prefetchChunk
	quit      chan struct{}
	closeOnce *sync.Once
	src       io.ReadCloser
	pending   []byte
	err       error
}

func newBufferedChannelReader(prefix []byte, ch chan prefetchChunk, quit chan struct{}, once *sync.Once, src io.ReadCloser) io.ReadCloser {
	// chan prefetchChunk 与 chan struct{data []byte; err error} 是同一类型（别名），可直接用。
	return &channelReader{prefix: prefix, ch: ch, quit: quit, closeOnce: once, src: src}
}

func (c *channelReader) Read(p []byte) (int, error) {
	if c.off < len(c.prefix) {
		n := copy(p, c.prefix[c.off:])
		c.off += n
		return n, nil
	}
	if len(c.pending) > 0 {
		n := copy(p, c.pending)
		c.pending = c.pending[n:]
		return n, nil
	}
	if c.err != nil {
		return 0, c.err
	}
	chunk, ok := <-c.ch
	if !ok {
		c.err = io.EOF
		return 0, io.EOF
	}
	if len(chunk.data) > 0 {
		n := copy(p, chunk.data)
		if n < len(chunk.data) {
			c.pending = chunk.data[n:]
		}
		if chunk.err != nil {
			c.err = chunk.err
		}
		return n, nil
	}
	if chunk.err != nil {
		c.err = chunk.err
		return 0, chunk.err
	}
	return 0, nil
}

func (c *channelReader) Close() error {
	c.closeOnce.Do(func() { close(c.quit) })
	return c.src.Close()
}

// hasFirstToken 扫一遍已缓冲字节，判断是否出现了「首字」。
// 只扫完整事件（以空行结尾），避免把半截 data 行误判成有内容。
func hasFirstToken(buf []byte) bool {
	for {
		i := bytes.Index(buf, []byte("\n\n"))
		if i < 0 {
			return false
		}
		block := buf[:i]
		buf = buf[i+2:]
		if ev := parseEventBlock(block); isFirstTokenEvent(ev) {
			return true
		}
	}
}

// isFirstTokenEvent 判断这一帧是否构成「首字」。
func isFirstTokenEvent(ev *SOLOEvent) bool {
	if ev == nil || ev.Event != "output" {
		return false
	}
	if strings.TrimSpace(ev.Response) != "" || strings.TrimSpace(ev.Reasoning) != "" {
		return true
	}
	tc := strings.TrimSpace(string(ev.ToolCalls))
	return tc != "" && tc != "null" && tc != "[]"
}

// parseEventBlock 从原始块里取出 event 名与 data 负载并解析。
func parseEventBlock(raw []byte) *SOLOEvent {
	var name, data string
	for _, ln := range strings.Split(string(raw), "\n") {
		ln = strings.TrimRight(ln, "\r")
		switch {
		case strings.HasPrefix(ln, "event:"):
			name = strings.TrimSpace(ln[len("event:"):])
		case strings.HasPrefix(ln, "data:"):
			data += strings.TrimSpace(strings.TrimPrefix(ln[len("data:"):], " "))
		}
	}
	ev, err := ParseSOLOLine(name, data)
	if err != nil {
		return &SOLOEvent{Event: name}
	}
	return ev
}
