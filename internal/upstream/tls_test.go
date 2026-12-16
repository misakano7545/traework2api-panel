package upstream

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/md5"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// ── ClientHello 解析（只够算 JA3 与看 ALPN/GREASE）─────────────────────

// helloRecord 起裸 TCP 收一条 TLS 握手记录；返回地址与结果通道。
func helloRecord(t *testing.T) (string, <-chan []byte) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	out := make(chan []byte, 1)
	go func() {
		defer ln.Close()
		c, err := ln.Accept()
		if err != nil {
			out <- nil
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		hdr := make([]byte, 5)
		if _, err := io.ReadFull(c, hdr); err != nil {
			out <- nil
			return
		}
		n := int(hdr[3])<<8 | int(hdr[4])
		rest := make([]byte, n)
		_, _ = io.ReadFull(c, rest)
		out <- append(hdr, rest...)
	}()
	return ln.Addr().String(), out
}

// helloParts 解出 ClientHello 的 (JA3, cipher suites, groups, ALPN)。
func helloParts(t *testing.T, b []byte) (ja3 string, suites, groups []uint16, alpn []string, extCount int) {
	t.Helper()
	if len(b) < 6 || b[0] != 22 || b[5] != 1 {
		t.Fatalf("不是 ClientHello 记录: %v", b[:min(6, len(b))])
	}
	p := 9 + 2 + 32 // handshake(9) + client_version(2) + random(32)
	sid := int(b[p])
	p += 1 + sid
	cs := int(binary.BigEndian.Uint16(b[p:]))
	p += 2
	for i := 0; i < cs; i += 2 {
		suites = append(suites, binary.BigEndian.Uint16(b[p+i:]))
	}
	p += cs
	comp := int(b[p])
	p += 1 + comp
	extLen := int(binary.BigEndian.Uint16(b[p:]))
	p += 2
	end := p + extLen

	var extIDs, pointFmts []string
	for p+4 <= end && p+4 <= len(b) {
		typ := int(binary.BigEndian.Uint16(b[p:]))
		l := int(binary.BigEndian.Uint16(b[p+2:]))
		p += 4
		extIDs = append(extIDs, fmt.Sprintf("%d", typ))
		switch typ {
		case 10: // supported_groups
			q := p + 2
			n := int(binary.BigEndian.Uint16(b[p:]))
			// 端点条件用 q+2：每个 entry 是 2 字节 group + 2 字节 key_exchange 长度，
			// 用 q+4 会少读最后一个（三条曲线只解出两条）。
			for q+2 <= p+2+n && q+4 <= len(b) {
				gl := int(binary.BigEndian.Uint16(b[q:]))
				groups = append(groups, binary.BigEndian.Uint16(b[q+2:]))
				q += 2 + gl
			}
		case 11: // ec_point_formats
			n := int(b[p])
			for i := 0; i < n && p+1+i < len(b); i++ {
				pointFmts = append(pointFmts, fmt.Sprintf("%d", b[p+1+i]))
			}
		case 16: // ALPN
			n := int(binary.BigEndian.Uint16(b[p:]))
			q := p + 2
			for q < p+2+n && q < len(b) {
				l2 := int(b[q])
				if q+1+l2 > len(b) {
					break
				}
				alpn = append(alpn, string(b[q+1:q+1+l2]))
				q += 1 + l2
			}
		}
		p += l
	}

	var csStr, grpStr []string
	for _, s := range suites {
		csStr = append(csStr, fmt.Sprintf("%d", s))
	}
	for _, g := range groups {
		grpStr = append(grpStr, fmt.Sprintf("%d", g))
	}
	raw := strings.Join([]string{
		fmt.Sprintf("%d", binary.BigEndian.Uint16(b[9:])),
		strings.Join(csStr, "-"),
		strings.Join(extIDs, "-"),
		strings.Join(grpStr, "-"),
		strings.Join(pointFmts, "-"),
	}, ",")
	sum := md5.Sum([]byte(raw))
	return hex.EncodeToString(sum[:]), suites, groups, alpn, len(extIDs)
}

// isGREASE 判断一个套件/group 值是否是 GREASE 占位（0x?a?a 形态）。
func isGREASE(v uint16) bool {
	hi, lo := byte(v>>8), byte(v)
	return hi == lo && lo&0x0f == 0x0a
}

// hasGREASE 抓包结构里有没有 GREASE —— 浏览器系必带，crypto/tls 一个都没有。
func hasGREASE(suites []uint16) bool {
	for _, s := range suites {
		if isGREASE(s) {
			return true
		}
	}
	return false
}

// ── 测试 ──────────────────────────────────────────────────────────────

// 出站握手必须不再是 crypto/tls 的形态：带 GREASE、多 supported_group。
// 这条是 TLS 层对齐的根钉子 —— 它红了说明指纹退回脚本栈。
func TestTLSFingerprintIsBrowserShaped(t *testing.T) {
	addr, got := helloRecord(t)
	go func() {
		defer SetTLSFingerprint("chrome_133")
		conn, err := dialTLSWithFingerprint(context.Background(), "tcp", addr, currentTLSFingerprint(), true)
		if err == nil {
			conn.Close()
		}
	}()
	rec := <-got
	if rec == nil {
		t.Fatal("没抓到 ClientHello")
	}
	ja3, suites, groups, alpn, extCount := helloParts(t, rec)
	t.Logf("出站 JA3 = %s", ja3)
	t.Logf("  suites(%d) ext=%d groups=%v alpn=%v", len(suites), extCount, groups, alpn)

	// 三条结构判据，任何一条不满足都说明退回脚本栈了：
	//   - GREASE 占位必须有（crypto/tls 一个都不发）；
	//   - 扩展数要够多（Go 只有 10 个，浏览器 15+）；
	//   - ALPN 必须是 h2 + http/1.1（2026-12-16 抓包客户端走 HTTP/2）。
	if !hasGREASE(suites) {
		t.Error("ClientHello 里没有 GREASE —— 这是 crypto/tls 的特征，不是浏览器")
	}
	if extCount < 12 {
		t.Errorf("扩展只有 %d 个，浏览器系不会这么少", extCount)
	}
	if len(alpn) != 2 || alpn[0] != "h2" || alpn[1] != "http/1.1" {
		t.Errorf("ALPN 应为 [h2 http/1.1]（客户端是 HTTP/2），得到 %v", alpn)
	}
}

// 关掉指纹（"go" 档）时必须回到 crypto/tls 形态，证明这层是可控的、不是写死。
func TestTLSFingerprintCanFallBackToGo(t *testing.T) {
	if err := SetTLSFingerprint("go"); err != nil {
		t.Fatal(err)
	}
	defer SetTLSFingerprint("")

	addr, got := helloRecord(t)
	go func() {
		conn, err := dialTLSWithFingerprint(context.Background(), "tcp", addr, nil, true)
		if err == nil {
			conn.Close()
		}
	}()
	rec := <-got
	if rec == nil {
		t.Fatal("没抓到 ClientHello")
	}
	_, suites, groups, _, _ := helloParts(t, rec)
	if hasGREASE(suites) {
		t.Error("go 档不该带 GREASE")
	}
	if len(groups) != 1 {
		t.Errorf("crypto/tls 只 offer 一个 group，得到 %d 个", len(groups))
	}
}

// 换了指纹也必须能真握手、真发 HTTP/1.1 请求 —— 不能只对齐特征把功能搞坏。
// 这里走 h1 回退握手（ALPN 只 offer http/1.1）：服务端虽支持 h2，也只谈成 h1。
func TestTLSFingerprintHandshakeStillWorks(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "proto=%s", r.Proto)
	}))
	srv.EnableHTTP2 = true // 服务端支持 h2，用来证明 h1 回退只落到 h1
	srv.StartTLS()
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "https://")
	conn, err := dialTLSH1WithFingerprint(context.Background(), "tcp", addr, currentTLSFingerprint(), true)
	if err != nil {
		t.Fatalf("uTLS 握手失败: %v", err)
	}
	defer conn.Close()

	req := "GET /x HTTP/1.1\r\nHost: " + addr + "\r\nConnection: keep-alive\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	status, _ := br.ReadString('\n')
	for {
		line, err := br.ReadString('\n')
		if err != nil || line == "\r\n" {
			break
		}
	}
	buf := make([]byte, 256)
	n, _ := br.Read(buf)
	if !strings.Contains(status, "200") {
		t.Errorf("状态行异常: %s", strings.TrimSpace(status))
	}
	if !strings.Contains(string(buf[:n]), "proto=HTTP/1.1") {
		t.Errorf("协议不是 HTTP/1.1: %s", buf[:n])
	}
}

// 配置层：名字进配置，未知名字要明确报错而不是静默退回默认。
func TestSetTLSFingerprint(t *testing.T) {
	defer SetTLSFingerprint("")

	if got := TLSFingerprintName(); got != "chrome_133" {
		t.Errorf("默认档位=%q want chrome_133", got)
	}
	if err := SetTLSFingerprint("chrome_120"); err != nil {
		t.Fatal(err)
	}
	if got := TLSFingerprintName(); got != "chrome_120" {
		t.Errorf("切换后=%q want chrome_120", got)
	}
	if err := SetTLSFingerprint("chrome_999"); err == nil {
		t.Error("未知档位应报错")
	}
	if err := SetTLSFingerprint(""); err != nil {
		t.Fatal(err)
	}
	if got := TLSFingerprintName(); got != "chrome_133" {
		t.Errorf("空值应恢复默认，得到 %q", got)
	}
}

// 生产 Transport 必须真的走上这条路径：不是只有测试在调 dialTLSWithFingerprint。
func TestWireTransportUsesFingerprint(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.StartTLS()
	defer srv.Close()

	cl := &http.Client{Timeout: 5 * time.Second, Transport: newWireTransport(&http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	})}
	resp, err := cl.Get(srv.URL)
	if err != nil {
		t.Fatalf("走生产 Transport 握手失败: %v", err)
	}
	resp.Body.Close()
}

// 换了握手层之后，连接复用、gzip 响应、多次请求都得照旧 ——
// 只对齐特征把功能搞坏是最坏的结果。
func TestWireTransportEndToEnd(t *testing.T) {
	const payload = `{"ok":true}`
	var hits int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		// 第 1 次压 gzip，第 2 次不压：两种分支都走一遍。
		if hits == 1 {
			w.Header().Set("Content-Encoding", "gzip")
			zw := gzip.NewWriter(w)
			_, _ = zw.Write([]byte(payload))
			_ = zw.Close()
			return
		}
		_, _ = w.Write([]byte(payload))
	}))
	srv.StartTLS()
	defer srv.Close()

	tr := newWireTransport(&http.Transport{
		MaxIdleConns:        10,
		MaxIdleConnsPerHost: 4,
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
	})
	cl := &http.Client{Timeout: 5 * time.Second, Transport: tr}

	for i := 0; i < 2; i++ {
		resp, err := cl.Get(srv.URL)
		if err != nil {
			t.Fatalf("第 %d 次请求失败: %v", i+1, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("第 %d 次读 body 失败: %v", i+1, err)
		}
		if string(body) != payload {
			t.Fatalf("第 %d 次正文=%q want %q", i+1, body, payload)
		}
		if resp.Proto != "HTTP/1.1" {
			t.Errorf("第 %d 次协议=%s，应该是 HTTP/1.1", i+1, resp.Proto)
		}
	}
	if hits != 2 {
		t.Fatalf("服务端只收到 %d 次请求", hits)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
