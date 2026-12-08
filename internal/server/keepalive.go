package server

import (
	"net/http"
	"sync"
	"time"
)

// keepaliveWriter 在「长时间不产出数据帧」的阶段周期性写 SSE 注释帧。
//
// 为什么必须做：headKeepaliveInterval 的存在就是为了解决「上游预填充大上下文期间
// 一个字节都不写，Codex/ZCode 这类客户端 3.46~4.09s 就自己把连接关了」。
// 聚合模式把这个静默窗口从「首帧前」拉长到「整条回答生成完」（可能十几秒），
// hybrid 的预取阶段同样是一段静默。不补保活的话客户端会以为连接僵死而主动断开，
// 比原来的真流式还差——那等于用一个新故障换掉旧故障。
//
// 注释帧以 ':' 开头，任何 SSE 解析器都忽略，不占事件通道；它只提交 HTTP 200
// （sseCommitWriter.wrote=true），不影响 dataCommitted（换号判据），
// 所以补保活不会吃掉「还没下发内容就换号」的能力。
type keepaliveWriter struct {
	http.ResponseWriter
	mu     sync.Mutex
	closed bool
	stop   chan struct{}
	done   chan struct{}
	once   sync.Once
}

// newKeepaliveWriter 包一层并在后台按 interval 写注释帧。interval<=0 表示不补。
func newKeepaliveWriter(w http.ResponseWriter, interval time.Duration) *keepaliveWriter {
	kw := &keepaliveWriter{
		ResponseWriter: w,
		stop:           make(chan struct{}),
		done:           make(chan struct{}),
	}
	if interval <= 0 {
		close(kw.done)
		return kw
	}
	go kw.loop(interval)
	return kw
}

func (k *keepaliveWriter) loop(interval time.Duration) {
	defer close(k.done)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-k.stop:
			return
		case <-t.C:
			k.mu.Lock()
			if k.closed {
				k.mu.Unlock()
				return
			}
			// 直接写底层：注释帧不需要过 dataCommitted 判定，但要过 sseCommitWriter
			// 的 Write 才能记上「已开口」（否则全失败时还会尝试写裸 JSON 错误体）。
			_, _ = k.ResponseWriter.Write([]byte(": keepalive\n\n"))
			if f, ok := k.ResponseWriter.(http.Flusher); ok {
				f.Flush()
			}
			k.mu.Unlock()
		}
	}
}

// Stop 停止保活并等后台 goroutine 退出。之后本对象不再写任何字节。
func (k *keepaliveWriter) Stop() {
	k.once.Do(func() {
		close(k.stop)
		<-k.done
		k.mu.Lock()
		k.closed = true
		k.mu.Unlock()
	})
}

func (k *keepaliveWriter) WriteHeader(code int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return
	}
	k.ResponseWriter.WriteHeader(code)
}

func (k *keepaliveWriter) Write(p []byte) (int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return len(p), nil
	}
	return k.ResponseWriter.Write(p)
}

func (k *keepaliveWriter) Flush() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if f, ok := k.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
