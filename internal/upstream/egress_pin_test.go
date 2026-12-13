package upstream

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// 出口分片的三条硬约束，任何一条破了都等于「一号一 IP」失效：
//  1. 同一个账号键恒定落在同一片（不是同一 token —— token 会轮换）；
//  2. 两个不同账号不共用同一片；
//  3. 没有独占出口时失败关闭，绝不回落直连。
func TestEgressPinning(t *testing.T) {
	t.Cleanup(func() { _ = SetEgress(nil) })
	if err := SetEgress([]string{
		"http://127.0.0.1:7001",
		"http://127.0.0.1:7002",
		"http://127.0.0.1:7003",
	}); err != nil {
		t.Fatalf("SetEgress: %v", err)
	}
	base := &http.Transport{}

	a1 := egressTransportFor(base, "uid:alice")
	a2 := egressTransportFor(base, "uid:alice")
	if a1 == nil || a1 != a2 {
		t.Fatalf("同一账号两次解析必须拿到同一条 Transport：%v vs %v", a1, a2)
	}
	b := egressTransportFor(base, "uid:bob")
	if b == nil || b == a1 {
		t.Fatalf("不同账号不能共用出口：alice=%v bob=%v", a1, b)
	}
	c := egressTransportFor(base, "uid:carol")
	if c == nil || c == a1 || c == b {
		t.Fatalf("第三个账号应拿到第三个出口")
	}
	// 池只有 3 片，第四个账号必须失败关闭。
	d := egressTransportFor(base, "uid:dave")
	if _, ok := d.(egressFailTransport); !ok {
		t.Fatalf("出口耗尽时必须返回失败关闭的 RoundTripper，拿到 %T", d)
	}
	if _, err := d.RoundTrip(&http.Request{}); err == nil {
		t.Fatalf("失败关闭的 RoundTripper 必须报错")
	}
}

// ctx 标注优先于 Authorization：换票后 token 变了，账号键不能跟着变。
func TestEgressKeyPrefersContext(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "https://api.trae.cn/x", nil)
	req.Header.Set("Authorization", "Bearer old-token")
	req = req.WithContext(WithEgressKey(context.Background(), "uid:630659"))
	req.Header.Set("Authorization", "Bearer new-token")
	if got := egressKeyOf(req); got != "uid:630659" {
		t.Fatalf("ctx 键应优先，拿到 %q", got)
	}
}

func makeEgressPool(n int) []string {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, "http://127.0.0.1:"+itoa(7000+i+1))
	}
	return out
}

func egressBindingSnapshot() (map[string]uint64, map[uint64]string) {
	egressMu.RLock()
	defer egressMu.RUnlock()
	b := make(map[string]uint64, len(egressBind))
	for k, v := range egressBind {
		b[k] = v
	}
	o := make(map[uint64]string, len(egressOwner))
	for k, v := range egressOwner {
		o[k] = v
	}
	return b, o
}

// 扩池不能让任何已有账号换 IP：绑定按稳定出口 ID 持久化，不按池内下标重算。
func TestEgressGrowthKeepsBindings(t *testing.T) {
	t.Cleanup(func() { _ = SetEgress(nil) })
	if err := SetEgress(makeEgressPool(39)); err != nil {
		t.Fatalf("SetEgress: %v", err)
	}
	base := &http.Transport{}
	// 一号一出口：39 个出口最多绑 39 个账号，多出来的按失败关闭。
	for i := 0; i < 39; i++ {
		if tr := egressTransportFor(base, "uid:"+itoa(i)); tr == nil {
			t.Fatalf("账号 %d 没分到出口", i)
		}
	}
	before, _ := egressBindingSnapshot()
	if len(before) != 39 {
		t.Fatalf("应绑定 39 个账号，实际 %d", len(before))
	}
	if err := SetEgress(makeEgressPool(40)); err != nil {
		t.Fatalf("SetEgress grow: %v", err)
	}
	after, _ := egressBindingSnapshot()
	moved := 0
	for k, id := range before {
		if after[k] != id {
			moved++
		}
	}
	if moved != 0 {
		t.Fatalf("扩池导致 %d/39 个账号换出口，稳定身份失效", moved)
	}
}

// 缩容时只有绑定在被删出口上的账号重绑，其余账号必须原样保留。
func TestEgressShrinkKeepsSurvivingBindings(t *testing.T) {
	t.Cleanup(func() { _ = SetEgress(nil) })
	if err := SetEgress(makeEgressPool(10)); err != nil {
		t.Fatalf("SetEgress: %v", err)
	}
	base := &http.Transport{}
	for i := 0; i < 10; i++ {
		if tr := egressTransportFor(base, "uid:"+itoa(i)); tr == nil {
			t.Fatalf("账号 %d 没分到出口", i)
		}
	}
	before, _ := egressBindingSnapshot()
	removedURL, _ := url.Parse("http://127.0.0.1:7005")
	removedID := egressIDOf(removedURL)
	pool := makeEgressPool(10)
	if err := SetEgress(append(pool[:4], pool[5:]...)); err != nil {
		t.Fatalf("SetEgress shrink: %v", err)
	}
	// 绑在被删出口上的账号在 SetEgress 时解除绑定，下一次请求重新分配。
	orphan := ""
	for k, id := range before {
		if id == removedID {
			orphan = k
		}
	}
	if orphan == "" {
		t.Fatalf("没有账号绑在被删出口上，用例前提不成立")
	}
	// 一号一出口：9 个存活出口已被另外 9 个账号占满，孤儿号必须失败关闭，
	// 绝不能挤掉别人的出口，也绝不能回落直连。
	orphanTR := egressTransportFor(base, orphan)
	if _, bad := orphanTR.(egressFailTransport); !bad {
		t.Fatalf("出口已占满时孤儿号应失败关闭，拿到 %T", orphanTR)
	}
	// 先核对：除孤儿号外，其余账号的绑定必须原样保留（缩容不影响存活出口）。
	kept, _ := egressBindingSnapshot()
	for k, id := range before {
		if k == orphan {
			continue
		}
		if kept[k] != id {
			t.Fatalf("账号 %s 绑定的存活出口被改了：%d -> %d", k, id, kept[k])
		}
	}

	// 腾出一个出口后，孤儿号应能重新绑定。
	egressMu.Lock()
	var freed uint64
	for _, ex := range egressPool {
		if owner, ok := egressOwner[ex.id]; ok && owner != orphan {
			freed = ex.id
			delete(egressOwner, ex.id)
			delete(egressBind, owner)
			break
		}
	}
	egressMu.Unlock()
	if freed == 0 {
		t.Fatalf("没有可腾出的出口，用例前提不成立")
	}
	if tr := egressTransportFor(base, orphan); tr == nil {
		t.Fatalf("腾出出口后孤儿号应能重新分配")
	}
	after, _ := egressBindingSnapshot()
	if after[orphan] == 0 || after[orphan] == removedID {
		t.Fatalf("孤儿号未重绑，实际 %d", after[orphan])
	}
}

// 匿名请求可以轮转出口，但绝不能写绑定/占用记录，否则会把真实账号饿死。
func TestEgressAnonymousDoesNotBind(t *testing.T) {
	t.Cleanup(func() { _ = SetEgress(nil) })
	if err := SetEgress(makeEgressPool(3)); err != nil {
		t.Fatalf("SetEgress: %v", err)
	}
	base := &http.Transport{}
	for i := 0; i < 12; i++ {
		tr := egressTransportFor(base, "")
		if tr == nil {
			t.Fatalf("匿名请求在池非空时不能直连")
		}
		if _, bad := tr.(egressFailTransport); bad {
			t.Fatalf("匿名请求不应在 3 个健康出口下失败")
		}
	}
	bind, owner := egressBindingSnapshot()
	if len(bind) != 0 || len(owner) != 0 {
		t.Fatalf("匿名请求写了绑定：bind=%v owner=%v", bind, owner)
	}
}

// 代理 URL 里的密码不能出现在展示串或错误信息里。
func TestEgressRedactsCredentials(t *testing.T) {
	t.Cleanup(func() { _ = SetEgress(nil) })
	if err := SetEgress([]string{"http://alice:supersecret@127.0.0.1:7001"}); err != nil {
		t.Fatalf("SetEgress: %v", err)
	}
	list := strings.Join(EgressList(), " ")
	if strings.Contains(list, "supersecret") {
		t.Fatalf("EgressList 泄漏密码: %s", list)
	}
	if !strings.Contains(list, "alice@") {
		t.Fatalf("EgressList 丢了用户名（应保留用于区分同 host）: %s", list)
	}
	err := SetEgress([]string{"https://bob:supersecret@127.0.0.1:7002"})
	if err == nil {
		t.Fatalf("https 代理应报错")
	}
	if strings.Contains(err.Error(), "supersecret") {
		t.Fatalf("错误信息泄漏密码: %v", err)
	}
}

// 配置解析失败必须原子：旧池原样保留，数量与列表都不变。
func TestEgressInvalidConfigKeepsOldPool(t *testing.T) {
	t.Cleanup(func() { _ = SetEgress(nil) })
	if err := SetEgress([]string{"http://127.0.0.1:7001", "http://127.0.0.1:7002"}); err != nil {
		t.Fatalf("SetEgress: %v", err)
	}
	before := strings.Join(EgressList(), "|")
	if err := SetEgress([]string{"http://127.0.0.1:7001", "ftp://127.0.0.1:7003"}); err == nil {
		t.Fatalf("ftp 代理应报错")
	}
	if n := EgressCount(); n != 2 {
		t.Fatalf("配置失败后旧池必须保留 2 个，实际 %d", n)
	}
	if after := strings.Join(EgressList(), "|"); after != before {
		t.Fatalf("配置失败后出口列表变了：%s -> %s", before, after)
	}
}

// 删除账号后释放绑定，出口可以再分给别人。
func TestEgressReleaseKey(t *testing.T) {
	t.Cleanup(func() { _ = SetEgress(nil) })
	if err := SetEgress(makeEgressPool(1)); err != nil {
		t.Fatalf("SetEgress: %v", err)
	}
	base := &http.Transport{}
	first := egressTransportFor(base, "uid:gone")
	if first == nil {
		t.Fatalf("没分到出口")
	}
	ReleaseEgressKey("uid:gone")
	if bind, owner := egressBindingSnapshot(); len(bind) != 0 || len(owner) != 0 {
		t.Fatalf("释放后仍残留绑定：bind=%v owner=%v", bind, owner)
	}
	if second := egressTransportFor(base, "uid:new"); second == nil {
		t.Fatalf("释放后的出口应能再分配")
	}
}

// 代理要求用户名密码但配置没给凭据：必须报错，不能解引用 nil。
func TestSocks5RejectsUserPassWithoutCredentials(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	go func() {
		// net.Pipe 无缓冲：必须先收下 greeting 再回认证方式，否则两边互等。
		buf := make([]byte, 3)
		_, _ = io.ReadFull(server, buf)
		_, _ = server.Write([]byte{0x05, 0x02})
	}()
	u, _ := url.Parse("socks5://127.0.0.1:1080")
	err := socks5Connect(context.Background(), client, u, "example.com:443")
	if err == nil {
		t.Fatalf("没有凭据时应报错")
	}
}

// CONNECT 200 之后紧跟的隧道字节不能被吞掉或误判为「代理多发」。
func TestHTTPConnectKeepsBufferedTunnelBytes(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	go func() {
		br := bufio.NewReader(server)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			if line == "\r\n" {
				break
			}
		}
		_, _ = server.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\nHELLO"))
	}()
	u, _ := url.Parse("http://127.0.0.1:8080")
	conn, err := httpConnect(context.Background(), client, u, "example.com:443")
	if err != nil {
		t.Fatalf("httpConnect: %v", err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("读隧道字节失败: %v", err)
	}
	if string(buf) != "HELLO" {
		t.Fatalf("隧道字节被吞：%q", buf)
	}
}

// ctx 取消要能打断阻塞的 CONNECT 读，而不是等满 20s deadline。
func TestHTTPConnectHonorsContextCancel(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	go func() {
		// 收下请求后什么都不回，模拟卡死的代理。
		buf := make([]byte, 4096)
		_, _ = server.Read(buf)
		time.Sleep(3 * time.Second)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	u, _ := url.Parse("http://127.0.0.1:8080")
	start := time.Now()
	if _, err := httpConnect(ctx, client, u, "example.com:443"); err == nil {
		t.Fatalf("ctx 取消后应返回错误")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("ctx 取消没有打断阻塞读，耗时 %v", d)
	}
}


// 并发解析：所有账号同时打进来，不能 panic、不能一号多片。
func TestEgressConcurrentResolve(t *testing.T) {
	t.Cleanup(func() { _ = SetEgress(nil) })
	if err := SetEgress(makeEgressPool(18)); err != nil {
		t.Fatalf("SetEgress: %v", err)
	}
	base := &http.Transport{}
	const workers = 100
	errs := make(chan string, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := "uid:" + itoa(i%18)
			first := egressTransportFor(base, key)
			for j := 1; j < 50; j++ {
				if got := egressTransportFor(base, key); got != first {
					errs <- key + " 并发解析到不同 Transport"
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
}


func TestHTTPConnectRejectsAlreadyCanceledContext(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	u, _ := url.Parse("http://127.0.0.1:8080")
	if _, err := httpConnect(ctx, client, u, "example.com:443"); err == nil {
		t.Fatalf("ctx 已取消时不能返回可用隧道")
	}
}

// bind / owner 是双向表：任何时刻两边必须一一对应，且只指向现存出口。
func TestEgressBindOwnerInvariant(t *testing.T) {
	t.Cleanup(func() { _ = SetEgress(nil) })
	if err := SetEgress(makeEgressPool(10)); err != nil {
		t.Fatal(err)
	}
	base := &http.Transport{}
	for i := 0; i < 10; i++ {
		_ = egressTransportFor(base, "uid:"+itoa(i))
	}
	_ = SetEgress(makeEgressPool(8))
	_ = egressTransportFor(base, "uid:99")
	ReleaseEgressKey("uid:3")
	egressMu.RLock()
	defer egressMu.RUnlock()
	ids := map[uint64]bool{}
	for _, ex := range egressPool {
		ids[ex.id] = true
	}
	for k, id := range egressBind {
		if !ids[id] {
			t.Fatalf("bind %s 指向不存在的出口 %d", k, id)
		}
		if owner, ok := egressOwner[id]; !ok || owner != k {
			t.Fatalf("bind %s 与 owner 不一致：owner=%q ok=%v", k, owner, ok)
		}
	}
	for id, owner := range egressOwner {
		if k, ok := egressBind[owner]; !ok || k != id {
			t.Fatalf("owner %d 与 bind 不一致：key=%q", id, owner)
		}
	}
}

// 绑定出口连续坏超过 egressRebindAfter 后应允许改绑；否则永远卡死。
func TestEgressRebindsAfterLongCooldown(t *testing.T) {
	t.Cleanup(func() { _ = SetEgress(nil) })
	if err := SetEgress(makeEgressPool(2)); err != nil {
		t.Fatal(err)
	}
	base := &http.Transport{}
	_ = egressTransportFor(base, "uid:x")
	egressMu.Lock()
	old := egressBind["uid:x"]
	egressBad[old] = time.Now().Add(time.Hour)
	egressBadSince[old] = time.Now().Add(-egressRebindAfter - time.Minute)
	egressMu.Unlock()
	_ = egressTransportFor(base, "uid:x")
	egressMu.RLock()
	now := egressBind["uid:x"]
	egressMu.RUnlock()
	if now == old || now == 0 {
		t.Fatalf("长期冷却后仍绑在坏出口：%d -> %d", old, now)
	}
}


// blockingCloseConn 让 Close 阻塞，用来把「取消回调」钉在一个确定的时间点上。
type blockingCloseConn struct {
	net.Conn
	closed  chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *blockingCloseConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	<-c.release
	return c.Conn.Close()
}

// 确定性复现「CONNECT 成功」与「ctx 取消回调」重叠：
// 服务端先 cancel 再写 200，保证 httpConnect 走到 stop 时回调必然已启动；
// 此时回调被 blockingCloseConn 卡在 Close 里，函数必须等待而不是返回可用隧道。
func TestHTTPConnectCancelRacesSuccess(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	bc := &blockingCloseConn{Conn: client, closed: make(chan struct{}), release: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		br := bufio.NewReader(server)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			if line == "\r\n" {
				break
			}
		}
		cancel() // 先取消，回调随即启动并卡在 Close
		_, _ = io.WriteString(server, "HTTP/1.1 200 Connection Established\r\n\r\n")
	}()

	errCh := make(chan error, 1)
	go func() {
		u, _ := url.Parse("http://127.0.0.1:8080")
		_, err := httpConnect(ctx, bc, u, "example.com:443")
		errCh <- err
	}()

	select {
	case <-bc.closed:
	case <-time.After(2 * time.Second):
		t.Fatalf("取消回调没有启动")
	}
	select {
	case err := <-errCh:
		t.Fatalf("回调仍在阻塞时不应返回，得到 err=%v", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(bc.release)
	if err := <-errCh; err == nil {
		t.Fatalf("取消后不得把连接交给上层")
	}
}

// stopCancelWatch 的四种时序，直接钉语义。
func TestStopCancelWatchSemantics(t *testing.T) {
	// ① 回调未启动：stop=true，直接放行
	if !stopCancelWatch(func() bool { return true }, nil) {
		t.Fatalf("回调未启动时应放行")
	}
	// ② 回调已启动且已完成：stop=false，done 已关，等待立即返回，丢弃连接
	done := make(chan struct{})
	close(done)
	if stopCancelWatch(func() bool { return false }, done) {
		t.Fatalf("回调已启动时必须丢弃连接")
	}
	// ③ 回调已启动未完成：stop=false，必须等到 done 关闭才返回
	done2 := make(chan struct{})
	returned := make(chan bool, 1)
	go func() { returned <- stopCancelWatch(func() bool { return false }, done2) }()
	select {
	case <-returned:
		t.Fatalf("回调未结束时不应返回")
	case <-time.After(100 * time.Millisecond):
	}
	close(done2)
	if <-returned {
		t.Fatalf("等待结束后仍必须丢弃连接")
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}
