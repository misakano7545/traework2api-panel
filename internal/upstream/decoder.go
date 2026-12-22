package upstream

import (
	"bufio"
	"io"
	"strings"
)

// EventDecoder 统一上游流事件解码抽象（agy A2 方案）：T1（SOLO SSE）与
// T2（agent-v3 SSE）各实现一份，下游 streamOpts / AggregateStat 共享同一套消费引擎，
// 事件归一化为 *SOLOEvent。
type EventDecoder interface {
	Next() (*SOLOEvent, error) // io.EOF 表示流正常结束
	Close() error
}

// soloEventDecoder 把 SOLO SSE 字节流解码为 *SOLOEvent（与旧 scanLine 循环逐位一致）。
type soloEventDecoder struct {
	br     *bufio.Reader
	st     sseState
	closer io.Closer
	eof    bool
}

// NewSOLODecoder 包装 T1 SOLO SSE 流。
func NewSOLODecoder(r io.Reader) EventDecoder {
	d := &soloEventDecoder{br: bufio.NewReaderSize(r, 64*1024)}
	if c, ok := r.(io.Closer); ok {
		d.closer = c
	}
	return d
}

func (d *soloEventDecoder) Next() (*SOLOEvent, error) {
	if d.eof {
		return nil, io.EOF
	}
	for {
		line, err := sseLine(d.br)
		if err != nil && err != io.EOF {
			return nil, err
		}
		ev := scanLine(&d.st, strings.TrimRight(line, "\r\n"))
		if err == io.EOF {
			d.eof = true
			if ev != nil {
				return ev, nil
			}
			return nil, io.EOF
		}
		if ev != nil {
			return ev, nil
		}
	}
}

// Close 与 AgentV3Decoder 对齐：底层实现了 io.Closer 就一并关闭。
func (d *soloEventDecoder) Close() error {
	if d.closer != nil {
		return d.closer.Close()
	}
	return nil
}

// CappedReadCloser 给非 SOLO 解码器（T2 聚合路径）在解码前套同一个聚合字节上限。
func CappedReadCloser(rc io.ReadCloser, maxBytes int64) io.ReadCloser {
	if maxBytes <= 0 || rc == nil {
		return rc
	}
	return &cappedReadCloser{cappedReader: &cappedReader{r: rc, remaining: maxBytes}, c: rc}
}

type cappedReadCloser struct {
	*cappedReader
	c io.ReadCloser
}

func (c *cappedReadCloser) Close() error { return c.c.Close() }
