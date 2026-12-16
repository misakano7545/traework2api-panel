// wire.go 出站报文的「线上形态」：HTTP 版本、头名大小写与回退。
//
// 2026-12-16 对两版客户端的真实抓包（Trae CN 3.4.37 / Trae 3.6.24，Agent 模式）：
// 客户端所有出站请求（llm_utils_chat / batch_get_detail_param / TNC …）都是
// **HTTP/2.0**，没有 Connection: keep-alive（h2 禁止连接级头），头名线上恒小写。
// 所以主通道改成 x/net/http2，ALPN 恢复成 h2 + http/1.1（见 tls.go）。
//
// h1 只作回退保留：对端不支持 h2（如测试里的 httptest 服务）或 http:// 明文请求时
// 走 net/http.Transport，那条路上保留头名大小写映射与 headConn 头序重排。
//
// 为什么头名大小写要在 Transport 层改，而不是在 headers.go 里直接写 map：
// net/http 的 Header.Get 只认规范写法；在 RoundTrip 里对**副本**改 key，
// 调用方手里的 req 不受影响，读语义保持标准。
package upstream

import (
	"compress/flate"
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/net/http2"
)

// clientUpperHeaders 是 2026-10-30 抓包里**首字母大写**的那几条。
//
// 客户端其余头一律小写（accept / x-app-id / x-os-version …），Go 默认会把它们写成
// Title-Case，这是最容易被「精确比对」类规则命中的差异。
//
// user-agent 例外：抓包里是小写，但国内通道发小写会被上游判 4011
// 「exceeded the rate limit」（2026-11-01 实测 3/3；同一时刻改回 User-Agent 3/3 全 200，
// 其余头随便小写都不影响）。抓包与放行口径不一致时以放行为准，别再改回小写。
var clientUpperHeaders = map[string]string{
	"host":           "Host",
	"connection":     "Connection",
	"content-length": "Content-Length",
	"referer":        "Referer",
	"user-agent":     "User-Agent",
	"x-ss-dp":        "X-SS-DP",
	"x-helios":       "X-Helios",
	"x-medusa":       "X-Medusa",
	"x-neptune":      "X-Neptune",
}

// clientHeaderCase 把 Go 规范化过的头名还原成客户端线上的写法。
func clientHeaderCase(name string) string {
	lower := strings.ToLower(name)
	if up, ok := clientUpperHeaders[lower]; ok {
		return up
	}
	return lower
}

// dialRawFunc 只建立到 addr 的裸连接（TCP 或经出口代理隧道），不做 TLS。
type dialRawFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// directDial 直连用的裸拨号器。
func directDial() dialRawFunc {
	d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	return d.DialContext
}

// newH2Transport 建一条 HTTP/2 出站：DialTLSContext 用 utls 握手，要求协商到 h2。
//
// 对端不支持 h2（只谈成 http/1.1 或没 ALPN）时返回 errNoH2，由 wireLink 回退到 h1。
func newH2Transport(dialRaw dialRawFunc, insecure bool, idle time.Duration) *http2.Transport {
	return &http2.Transport{
		// 我们显式写了 Accept-Encoding 并自己解压（decodeBody），不让 http2 插手。
		DisableCompression: true,
		IdleConnTimeout:    idle,
		DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
			raw, err := dialRaw(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			conn, err := handshakeALPN(ctx, raw, addr, currentTLSFingerprint(), insecure, alpnForWire())
			if err != nil {
				raw.Close()
				return nil, err
			}
			cs, ok := conn.(interface{ ConnectionState() tls.ConnectionState })
			if !ok || cs.ConnectionState().NegotiatedProtocol != "h2" {
				conn.Close()
				return nil, errNoH2
			}
			return conn, nil
		},
	}
}

// wireLink 一对出站传输：h2 优先，h1 回退（对端只支持 h1 或 http:// 请求）。
type wireLink struct {
	h1 *http.Transport
	h2 *http2.Transport
	// noH2 记住「确认过只支持 h1」的对端（host:port），后续请求直接走 h1，
	// 不再先试一次 h2 握手。
	noH2 sync.Map
}

func (l *wireLink) CloseIdleConnections() {
	l.h1.CloseIdleConnections()
	l.h2.CloseIdleConnections()
}

// RoundTrip 让 wireLink 满足 http.RoundTripper（egressTransportFor 的返回类型）。
// 生产路径由 headerCaseTransport 调 roundTrip 并显式传响应头超时；这里只用默认 0。
func (l *wireLink) RoundTrip(req *http.Request) (*http.Response, error) {
	return l.roundTrip(req, 0)
}

func (l *wireLink) isH1Only(host string) bool {
	_, ok := l.noH2.Load(host)
	return ok
}

// roundTrip 选通道发请求。headerTimeout > 0 时同时管「等响应头」超时：
// net/http.Transport 有 ResponseHeaderTimeout 字段，x/net/http2.Transport 没有，
// 统一在这里用定时器 + context 取消实现（拿到响应头即停表，不影响后面的流式正文）。
func (l *wireLink) roundTrip(req *http.Request, headerTimeout time.Duration) (*http.Response, error) {
	if req.URL.Scheme == "https" && !l.isH1Only(req.URL.Host) {
		resp, err := roundTripWithHeaderTimeout(l.h2, req, headerTimeout)
		if err == nil || !errors.Is(err, errNoH2) {
			return resp, err
		}
		// 对端不支持 h2：记住它，本次改用 h1 重发。
		l.noH2.Store(req.URL.Host, struct{}{})
	}
	return roundTripWithHeaderTimeout(l.h1, req, headerTimeout)
}

// cancelOnCloseBody 在响应体关闭时补调 cancel，回收为响应头超时建的 ctx。
type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// roundTripWithHeaderTimeout 给 RoundTrip 套一个「响应头超时」定时器。
//
// 关键：拿到响应头后只停表，不能 cancel —— 请求 ctx 还挂着响应体（SSE 长流）。
// 成功时把 cancel 挂到 Body.Close 上回收；失败时直接 cancel。
func roundTripWithHeaderTimeout(rt http.RoundTripper, req *http.Request, d time.Duration) (*http.Response, error) {
	if d <= 0 {
		return rt.RoundTrip(req)
	}
	ctx, cancel := context.WithCancel(req.Context())
	timer := time.AfterFunc(d, cancel)
	resp, err := rt.RoundTrip(req.WithContext(ctx))
	if err != nil {
		timer.Stop()
		cancel()
		return nil, err
	}
	timer.Stop()
	resp.Body = &cancelOnCloseBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

// headerCaseTransport 在真正写出前改请求头名、选 h2/h1 通道、选出口分片。
//
// 它不改调用方持有的 *http.Request：Clone 出来的是副本，Header 已深拷贝。
type headerCaseTransport struct {
	base *http.Transport

	directOnce sync.Once
	direct     *wireLink

	hdrMu      sync.RWMutex
	hdrTimeout time.Duration
}

func (t *headerCaseTransport) directLink() *wireLink {
	t.directOnce.Do(func() {
		insecure := t.base.TLSClientConfig != nil && t.base.TLSClientConfig.InsecureSkipVerify
		t.direct = &wireLink{
			h1: t.base,
			h2: newH2Transport(directDial(), insecure, t.base.IdleConnTimeout),
		}
	})
	return t.direct
}

func (t *headerCaseTransport) headerTimeout() time.Duration {
	t.hdrMu.RLock()
	defer t.hdrMu.RUnlock()
	return t.hdrTimeout
}

func (t *headerCaseTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	// 分片的键必须在改头名之前取：clientHeaderCase 对未登记的头回落成小写，
	// 而 Header.Get 只认规范写法（CanonicalMIMEHeaderKey），
	// 改完再取 Authorization 会拿到空串 —— 所有账号一起落到第 0 片。
	shardKey := egressKeyOf(r)
	r2 := r.Clone(r.Context())
	h := make(http.Header, len(r2.Header))
	for k, v := range r2.Header {
		h[clientHeaderCase(k)] = v
	}
	r2.Header = h
	// 出口分片：配了 egress 就按账号走各自的分片（h1+h2 一对），
	// 没配（默认）返回 nil，仍然用直连 link —— 与打补丁前一致。
	var (
		resp *http.Response
		err  error
	)
	if eg := egressTransportFor(t.base, shardKey); eg != nil {
		wl, ok := eg.(*wireLink)
		if !ok {
			// egressFailTransport 之类的失败关闭实现：原样把错误交出去，绝不回落到直连。
			return eg.RoundTrip(r2)
		}
		resp, err = wl.roundTrip(r2, t.headerTimeout())
	} else {
		resp, err = t.directLink().roundTrip(r2, t.headerTimeout())
	}
	if err != nil {
		return nil, err
	}
	return decodeBody(resp)
}

// decodeBody 按 Content-Encoding 包一层解压 reader。
//
// 为什么要自己做：一旦请求侧显式写了 Accept-Encoding，net/http 就不再自动
// 加 gzip、也不再透明解压（transport.go 里 requestedGzip 只在 header 为空时置真）。
// 而客户端发的是多值，不显式写就少一层伪装。
//
// 四种编码都支持：gzip / deflate 走标准库，br 走 andybalholm/brotli，
// zstd 走 klauspost/compress/zstd —— 这两个是 utls 的传递依赖，本来就在树里，
// 所以补齐四值不再额外增重。
func decodeBody(resp *http.Response) (*http.Response, error) {
	enc := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	if enc == "" || enc == "identity" {
		return resp, nil
	}
	var rc io.ReadCloser
	switch enc {
	case "gzip":
		zr, err := gzip.NewReader(resp.Body)
		if err != nil {
			resp.Body.Close()
			return nil, fmt.Errorf("gzip 响应解压失败: %w", err)
		}
		rc = zr
	case "deflate":
		rc = flate.NewReader(resp.Body)
	case "br":
		rc = io.NopCloser(brotli.NewReader(resp.Body))
	case "zstd":
		zr, err := zstd.NewReader(resp.Body)
		if err != nil {
			resp.Body.Close()
			return nil, fmt.Errorf("zstd 响应解压失败: %w", err)
		}
		rc = zstdCloser{zr}
	default:
		resp.Body.Close()
		return nil, fmt.Errorf("不支持的 Content-Encoding %q", enc)
	}
	resp.Body = &decodedBody{Reader: rc, raw: resp.Body}
	// 解压后长度与编码都不再成立，留着会让上层读错。
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
	resp.Uncompressed = true
	return resp, nil
}

// zstdCloser 让 *zstd.Decoder 满足 io.ReadCloser。
type zstdCloser struct{ d *zstd.Decoder }

func (z zstdCloser) Read(p []byte) (int, error) { return z.d.Read(p) }
func (z zstdCloser) Close() error               { z.d.Close(); return nil }

// decodedBody 关掉解压器时一并关掉底层连接，避免 SSE 长流泄漏。
type decodedBody struct {
	io.Reader
	raw io.ReadCloser
}

func (b *decodedBody) Close() error {
	if c, ok := b.Reader.(io.Closer); ok {
		_ = c.Close()
	}
	return b.raw.Close()
}

// SetResponseHeaderTimeout 让热改超时能穿透这层包装。
//
// setHeaderTimeout 原先靠 `hc.Transport.(*http.Transport)` 断言直接改字段；
// 包一层之后那个断言会失败，配置热改就会静默失效。走接口，两种形态都能命中。
// h1 写进 base 字段（net/http 自己读）；h2 没有该字段，由 headerCaseTransport 记一份
// 在 roundTrip 里统一套定时器。
func (t *headerCaseTransport) SetResponseHeaderTimeout(d time.Duration) {
	t.hdrMu.Lock()
	t.hdrTimeout = d
	t.hdrMu.Unlock()
	t.base.ResponseHeaderTimeout = d
}

// newWireTransport 建一个「报文形态贴近官方客户端」的 Transport。
//
//   - https 走 HTTP/2（x/net/http2 + utls ClientHello，ALPN h2+http/1.1）；
//   - h1 回退通道保留 net/http.Transport，显式关掉它的自动 h2（TLSNextProto 置空），
//     握手走 dialTLSH1WithFingerprint（ALPN 只 offer http/1.1）。
func newWireTransport(base *http.Transport) *headerCaseTransport {
	// 显式禁用 net/http 自带的 h2：h2 统一由 wireLink.h2（x/net/http2）走，
	// 这样 h1 与 h2 的握手 ALPN、指纹、DialTLSContext 各自可控。
	base.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	base.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		// 接管握手后 Transport 不再看 TLSClientConfig，这里必须自己继承它的
		// InsecureSkipVerify，否则测试里挂自签证书会直接验签失败。
		insecure := base.TLSClientConfig != nil && base.TLSClientConfig.InsecureSkipVerify
		return dialTLSH1WithFingerprint(ctx, network, addr, currentTLSFingerprint(), insecure)
	}
	return &headerCaseTransport{base: base, hdrTimeout: base.ResponseHeaderTimeout}
}
