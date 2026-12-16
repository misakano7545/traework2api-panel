// egress.go 出站 IP 池：让每个账号从自己的出口 IP 出去。
//
// 关键约束：本仓的 TLS 握手被 DialTLSContext 接管（见 wire.go / tls.go），
// 目的是保住 aha/TTNet 的 ClientHello。http.Transport.Proxy 走的是「Proxy 模式
// 自己握手」的路径，标准库在 Proxy 模式下**不会再调 DialTLSContext** ——
// 一挂 Proxy，指纹立刻退回 crypto/tls，JA3/JA4 变成脚本栈形态，最贵的那层伪装白丢。
//
// 所以这里自己做：
//
//	net.Dial → CONNECT(host:port) → handshakeOver(raw) → headConn → Transport
//
// 分片策略是「一号一 IP」，不是「一请求一 IP」：
//   - 同一个账号（稳定 UID）永远落在同一片，绑定写在 egressBind 里；
//   - 出口身份是 URL 派生出的稳定 ID，不是池内下标 —— 池中间增删不会让别的号换 IP；
//   - 每片一条独立 *http.Transport，连接池互不干扰；
//   - 匿名请求（域名发现等）轮转出口但**不占绑定**，不会饿死真实账号。
//
// 为什么不随机轮换：同一个号一会儿从纽约、一会儿法兰克福出去，
// 在风控眼里比一个稳定 IP 更像异常。要摊开的是**不同账号**，不是同一账号。
//
// 出口挂了：绑定出口进入冷却，该账号失败关闭（不换 IP）；连续坏超过 rebindAfter
// 才重新分配。冷却恢复后仍回原出口，避免「故障时换 IP、恢复又跳回来」的抖动。
package upstream

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"traework2api/internal/auth"
)

// egressExit 是一个出口的不可变快照。id 由 scheme+host 派生，与池内位置无关；
// transport 闭包捕获这个值，热更新后旧连接仍走旧出口，不会串代。
type egressExit struct {
	id   uint64
	u    *url.URL
	note string // 脱敏后的展示串，永远不含密码
}

var (
	egressMu sync.RWMutex

	egressPool []egressExit
	// egressGen 每次 SetEgress 自增。Transport 只回写同代冷却状态，
	// 避免旧一代的拨号失败污染新一代的出口健康度。
	egressGen uint64

	// 分片 Transport 缓存键是「出口 id + base 指纹」：不同 base（聊天 / 余额 /
	// 发现各自有超时与连接池参数）绝不能共用同一条 Transport，否则先建的那条
	// 会把自己的 ResponseHeaderTimeout 套到别的请求上。
	egressShard     map[egressShardKey]*wireLink
	egressAnonShard map[egressShardKey]*wireLink
	egressBind      map[string]uint64    // 账号键 → 出口 id（粘性绑定）
	egressOwner     map[uint64]string    // 出口 id → 账号键（反查，防一号多片/多号同片）
	egressBad       map[uint64]time.Time // 出口故障冷却截止
	egressBadSince  map[uint64]time.Time // 本轮连续故障开始时间（用于长期坏后重绑）
	egressAnonSeq   uint64
)

const (
	// egressBadTTL 出口失败后的冷却时长。太短等于没有保护，太长会让
	// 偶发抖动的住宅 IP 白白闲置半小时。
	egressBadTTL = 5 * time.Minute
	// egressRebindAfter 绑定出口连续坏超过这个时长才允许换片。
	// 5 分钟内的抖动一律失败关闭：换 IP 比短暂失败更像风控信号。
	egressRebindAfter = 15 * time.Minute
)

func init() {
	egressResetLocked()
}

func egressResetLocked() {
	egressShard = map[egressShardKey]*wireLink{}
	egressAnonShard = map[egressShardKey]*wireLink{}
	egressBind = map[string]uint64{}
	egressOwner = map[uint64]string{}
	egressBad = map[uint64]time.Time{}
	egressBadSince = map[uint64]time.Time{}
}

// SetEgress 设置出口代理列表，支持 http:// 与 socks5://（https 代理暂未实现）。
//
// 空列表 = 关闭出口池，全部直连（默认行为）。
// 解析失败是原子的：旧池原样保留，调用方必须如实报「沿用旧池」而不是「全部直连」。
// 热生效：换配置会关掉旧分片的空闲连接；仍然存在的出口保留账号绑定。
// ValidateEgressProxies 只做解析校验，不改任何全局状态。
// 配置保存前调用它，避免「写进文件了、热加载才发现代理 URL 非法」。
func ValidateEgressProxies(raw []string) error {
	_, err := parseEgressProxies(raw)
	return err
}

func parseEgressProxies(raw []string) ([]egressExit, error) {
	parsed := make([]egressExit, 0, len(raw))
	seen := make(map[uint64]bool, len(raw))
	for i, s := range raw {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !strings.Contains(s, "://") {
			s = "http://" + s
		}
		u, err := url.Parse(s)
		if err != nil {
			// 不能 %w 包装：*url.Error 的 Error() 里带原始 URL，
			// 而原始串可能写成 host:port:user:pass。这里只报位置与原因类型。
			_ = err
			return nil, fmt.Errorf("出口代理第 %d 项解析失败（值已隐藏）", i+1)
		}
		switch u.Scheme {
		case "http", "socks5", "socks5h":
		case "https":
			// 不是不支持，是没实现：dialViaProxy 只做明文 CONNECT，
			// 对 https 代理还得先跟代理端点握手一次 TLS。接受它却按明文发，
			// 属于「配置看起来生效、协议其实是错的」，宁可在加载时报错。
			return nil, fmt.Errorf("出口代理 %q: https 代理需要先与代理端点建 TLS（暂未实现），请改用 http:// 或 socks5://", redactProxyString(s))
		default:
			return nil, fmt.Errorf("出口代理 %q 的协议 %q 不支持（http/socks5/socks5h）", redactProxyString(s), u.Scheme)
		}
		if u.Host == "" {
			return nil, fmt.Errorf("出口代理 %q 缺少主机", redactProxyString(s))
		}
		id := egressIDOf(u)
		if seen[id] {
			// 同一个 scheme+host 配了两遍：只保留第一条，避免两个账号被分到同一出口
			continue
		}
		seen[id] = true
		parsed = append(parsed, egressExit{id: id, u: u, note: redactProxy(u)})
	}
	return parsed, nil
}

func SetEgress(raw []string) error {
	parsed, err := parseEgressProxies(raw)
	if err != nil {
		return err
	}

	egressMu.Lock()
	defer egressMu.Unlock()

	// 旧分片必须显式关空闲连接：否则旧出口的长连接还会被复用，
	// 「换了配置还在旧 IP 上」这种问题排查起来非常费劲。
	for _, tr := range egressShard {
		tr.CloseIdleConnections()
	}
	for _, tr := range egressAnonShard {
		tr.CloseIdleConnections()
	}

	oldBind := egressBind
	egressPool = parsed
	egressGen++
	egressResetLocked()
	// 保留仍然存在的出口上的账号绑定：扩池/改顺序不应该让任何账号换 IP。
	keep := make(map[uint64]bool, len(parsed))
	for _, ex := range parsed {
		keep[ex.id] = true
	}
	for key, id := range oldBind {
		if keep[id] {
			egressBind[key] = id
			egressOwner[id] = key
		}
	}
	return nil
}

// EgressCount 当前生效的出口数量（0 = 直连）。
func EgressCount() int {
	egressMu.RLock()
	defer egressMu.RUnlock()
	return len(egressPool)
}

// EgressList 当前出口的地址列表（脱敏，不含密码），按展示串排序。
func EgressList() []string {
	egressMu.RLock()
	defer egressMu.RUnlock()
	out := make([]string, 0, len(egressPool))
	for _, ex := range egressPool {
		out = append(out, ex.note)
	}
	sort.Strings(out)
	return out
}

// ReleaseEgressKey 释放账号的出口绑定。账号被删除/停用后必须调用，
// 否则该出口会被永久占住，后来账号可能一直失败关闭。
func ReleaseEgressKey(key string) {
	if key == "" {
		return
	}
	egressMu.Lock()
	defer egressMu.Unlock()
	if id, ok := egressBind[key]; ok {
		delete(egressBind, key)
		if egressOwner[id] == key {
			delete(egressOwner, id)
		}
	}
}

// egressKeyOf 从请求里认出「这是哪个账号」：ctx 标注 > Authorization > 其它账号头。
//
// 注意：必须在 headerCaseTransport 改头名**之前**调用。clientHeaderCase 会把
// 未登记的头回落成小写，而 Header.Get 只认规范写法，改完再取 Authorization 是空串，
// 所有账号会一起落到第 0 片（踩过）。
// egressKeyCtx 是「这个请求属于哪个账号」的显式标注。
//
// 不能只看 Authorization：access token 会轮换（refreshLocked 换票、面板重登都会换），
// 而 refresh 请求本身在 OAuth 路径上**根本带 Authorization**。只按 token 分片的结果是
// 「聊天走住宅 7 号出口、换票走 0 号出口」—— 同一个号同时出现在两个地区，
// 上游判号最硬的信号就是这条（CLIProxyAPI 专门为它写了 resolveAuthProxyURLStrict）。
type egressKeyCtx struct{}

// WithEgressKey 把账号级稳定身份挂到 ctx 上，优先级高于任何请求头。
// 传空串等于不标注，回落到原有推断。
func WithEgressKey(ctx context.Context, key string) context.Context {
	if key == "" {
		return ctx
	}
	return context.WithValue(ctx, egressKeyCtx{}, key)
}

// AccountKey 取账号的稳定标识：优先 UID，其次落盘文件名，最后昵称。
// 三个都空时返回空串（调用方退回按请求头推断）。
func AccountKey(a *auth.Auth) string {
	if a == nil {
		return ""
	}
	if a.UID != "" {
		return "uid:" + a.UID
	}
	if a.FilePath != "" {
		return "file:" + filepath.Base(a.FilePath)
	}
	if a.Nickname != "" {
		return "nick:" + a.Nickname
	}
	return ""
}

// tagEgress 给出站请求打上账号稳定键。nil 安全（NewRequest 失败时 err 分支会先返回）。
func tagEgress(req *http.Request, a *auth.Auth) *http.Request {
	if req == nil {
		return req
	}
	return req.WithContext(WithEgressKey(req.Context(), AccountKey(a)))
}

func egressKeyOf(r *http.Request) string {
	if r == nil {
		return ""
	}
	if v, ok := r.Context().Value(egressKeyCtx{}).(string); ok && v != "" {
		return v
	}
	if v := r.Header.Get("Authorization"); v != "" {
		return v
	}
	for _, h := range []string{"X-Account-Id", "X-Uid", "X-User-Id"} {
		if v := r.Header.Get(h); v != "" {
			return h + ":" + v
		}
	}
	return ""
}

// egressIDOf 出口的稳定身份：scheme + host（含端口），忽略路径与凭据。
// 改密码/换用户名不应该让账号换 IP；换 host 才是真的换出口。
func egressIDOf(u *url.URL) uint64 {
	h := fnv.New64a()
	h.Write([]byte(strings.ToLower(u.Scheme))) //nolint:errcheck
	h.Write([]byte("://"))                     //nolint:errcheck
	h.Write([]byte(strings.ToLower(u.Host)))   //nolint:errcheck
	return h.Sum64()
}

// redactProxy 返回不含密码的展示串；用户名保留，便于区分同 host 的不同账号。
func redactProxy(u *url.URL) string {
	if u == nil {
		return ""
	}
	cp := *u
	if cp.User != nil {
		cp.User = url.User(cp.User.Username())
	}
	return cp.String()
}

func redactProxyString(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		return "<unparsable proxy>"
	}
	return redactProxy(u)
}

// egressShardKey 标识一条分片 Transport：同一出口 + 同一 base 才可复用。
type egressShardKey struct {
	exit uint64
	base *http.Transport
}

// egressFailTransport 是「池非空但没有可用出口」时的失败关闭实现。
// 绝不能返回 nil —— nil 在调用方语义里等于「直连」，那正好把账号漏到本机 IP 上。
type egressFailTransport struct{ err error }

func (t egressFailTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, t.err }

// egressTransportFor 返回该请求应当使用的 Transport；nil = 出口池为空（直连）。
func egressTransportFor(base *http.Transport, key string) http.RoundTripper {
	// 热路径：已绑定且出口健康时只读锁直接返回。
	if key != "" {
		egressMu.RLock()
		if id, ok := egressBind[key]; ok {
			if tr, ok := egressShard[egressShardKey{exit: id, base: base}]; ok && !egressCoolingLocked(id, time.Now()) {
				egressMu.RUnlock()
				return tr
			}
		}
		egressMu.RUnlock()
	}

	egressMu.Lock()
	defer egressMu.Unlock()
	if len(egressPool) == 0 {
		return nil
	}
	if key == "" {
		// 匿名请求（域名发现等）轮转出口，但绝不写 egressBind/egressOwner。
		// 否则一个 "anon" 会把某个出口永久占住，真实账号首选该片时被饿死。
		return egressAnonTransportLocked(base)
	}
	ex, ok := egressResolveLocked(key, time.Now())
	if !ok {
		return egressFailTransport{err: errors.New("egress: 没有只属于该账号的可用出口（池满、绑定出口冷却或全池不可用），按失败关闭处理")}
	}
	sk := egressShardKey{exit: ex.id, base: base}
	if tr, ok := egressShard[sk]; ok {
		return tr
	}
	tr := shardTransport(base, ex, egressGen)
	egressShard[sk] = tr
	return tr
}

func egressCoolingLocked(id uint64, now time.Time) bool {
	until, ok := egressBad[id]
	return ok && now.Before(until)
}

func egressExitByIDLocked(id uint64) (egressExit, bool) {
	for _, ex := range egressPool {
		if ex.id == id {
			return ex, true
		}
	}
	return egressExit{}, false
}

// egressResolveLocked 选出账号该用的出口。必须持写锁。
//
// 规则：
//  1. 已有绑定 → 只认绑定；出口冷却时失败关闭（不换 IP）；连续坏超过
//     egressRebindAfter 才解除绑定重新分配。
//  2. 无绑定 → rendezvous 排名里挑第一个「不冷却、未被其他账号占用」的出口。
func egressResolveLocked(key string, now time.Time) (egressExit, bool) {
	if id, ok := egressBind[key]; ok {
		if ex, found := egressExitByIDLocked(id); found {
			if !egressCoolingLocked(id, now) {
				return ex, true
			}
			if since, ok := egressBadSince[id]; !ok || now.Sub(since) < egressRebindAfter {
				return egressExit{}, false
			}
			// 长期故障：解除绑定，允许换片；旧出口的冷却保留，不影响别人。
			delete(egressBind, key)
			if egressOwner[id] == key {
				delete(egressOwner, id)
			}
		} else {
			// 出口已从配置里移除：解除绑定，下面重新分配。
			delete(egressBind, key)
			if egressOwner[id] == key {
				delete(egressOwner, id)
			}
		}
	}

	for _, ex := range egressRanking(key) {
		if egressCoolingLocked(ex.id, now) {
			continue
		}
		if owner, ok := egressOwner[ex.id]; ok && owner != key {
			continue
		}
		egressBind[key] = ex.id
		egressOwner[ex.id] = key
		return ex, true
	}
	return egressExit{}, false
}

// egressAnonTransportLocked 给匿名请求轮转一个出口，不占用绑定。
// 先挑没人占用的出口，实在没有才复用已占用的（内部请求，不构成账号身份）。
func egressAnonTransportLocked(base *http.Transport) http.RoundTripper {
	now := time.Now()
	n := len(egressPool)
	if n == 0 {
		return nil
	}
	pick := func(skipOwned bool) (egressExit, bool) {
		for i := 0; i < n; i++ {
			idx := int((egressAnonSeq + uint64(i)) % uint64(n))
			ex := egressPool[idx]
			if egressCoolingLocked(ex.id, now) {
				continue
			}
			if skipOwned {
				if _, owned := egressOwner[ex.id]; owned {
					continue
				}
			}
			egressAnonSeq = uint64(idx) + 1
			return ex, true
		}
		return egressExit{}, false
	}
	ex, ok := pick(true)
	if !ok {
		ex, ok = pick(false)
	}
	if !ok {
		return egressFailTransport{err: errors.New("egress: 所有出口都在冷却，匿名请求失败关闭")}
	}
	ak := egressShardKey{exit: ex.id, base: base}
	if tr, ok := egressAnonShard[ak]; ok {
		return tr
	}
	tr := shardTransport(base, ex, egressGen)
	egressAnonShard[ak] = tr
	return tr
}

// egressRanking 用 rendezvous hashing 给出口排名。
//
// 权重 = H(key, exit.id)，节点身份是稳定 ID 而不是数组下标：
// 池中间删一个出口，只有绑定在它上面的账号需要重绑，其余账号不受影响。
// 不用 fnv(key)%n：扩池时 %n 会让绝大多数账号换出口，那本身就像机器批量操作。
func egressRanking(key string) []egressExit {
	type scored struct {
		ex egressExit
		w  uint64
	}
	ranked := make([]scored, 0, len(egressPool))
	var buf [8]byte
	for _, ex := range egressPool {
		h := fnv.New64a()
		h.Write([]byte(key)) //nolint:errcheck
		h.Write([]byte{0})   //nolint:errcheck
		binary.LittleEndian.PutUint64(buf[:], ex.id)
		h.Write(buf[:]) //nolint:errcheck
		ranked = append(ranked, scored{ex: ex, w: h.Sum64()})
	}
	sort.Slice(ranked, func(a, b int) bool { return ranked[a].w > ranked[b].w })
	out := make([]egressExit, len(ranked))
	for i, r := range ranked {
		out[i] = r.ex
	}
	return out
}

// shardTransport 克隆一条 Transport，把它的拨号换成「穿隧道 + utls 握手」。
// ex 与 gen 是创建时的不可变快照：热更新后旧连接继续走旧出口，不串代。
//
// 返回一对 h1+h2（wireLink）：h2 是主通道（与直连一致，ALPN h2+http/1.1），
// h1 回退通道只 offer http/1.1，两边都经同一个出口隧道拨号。
func shardTransport(base *http.Transport, ex egressExit, gen uint64) *wireLink {
	tr := base.Clone()
	insecure := base.TLSClientConfig != nil && base.TLSClientConfig.InsecureSkipVerify

	dial := func(ctx context.Context, addr string) (net.Conn, error) {
		return dialExit(ctx, addr, ex, gen)
	}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dial(ctx, addr)
	}
	tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		raw, err := dial(ctx, addr)
		if err != nil {
			return nil, err
		}
		// 握手阶段也要响应 context 取消：否则下游等 20s deadline，请求已经没人要了。
		done := make(chan struct{})
		stop := context.AfterFunc(ctx, func() { raw.Close(); close(done) })
		conn, err := handshakeALPN(ctx, raw, addr, currentTLSFingerprint(), insecure, alpnForH1())
		if err != nil {
			stop()
			raw.Close()
			return nil, err
		}
		if !stopCancelWatch(stop, done) {
			return nil, errors.New("egress: TLS 握手完成时请求已取消，连接作废")
		}
		return conn, nil
	}
	h2 := newH2Transport(func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialExit(ctx, addr, ex, gen)
	}, insecure, base.IdleConnTimeout)
	return &wireLink{h1: tr, h2: h2}
}

// dialExit 只用指定出口。失败就把它打进冷却，但只回写同代状态；
// 下一次 resolve 会决定失败关闭还是（长期坏）重绑。
func dialExit(ctx context.Context, addr string, ex egressExit, gen uint64) (net.Conn, error) {
	conn, err := dialViaProxy(ctx, ex.u, addr)
	now := time.Now()
	egressMu.Lock()
	if egressGen == gen {
		if _, alive := egressExitByIDLocked(ex.id); alive {
			if err != nil {
				egressBad[ex.id] = now.Add(egressBadTTL)
				if _, ok := egressBadSince[ex.id]; !ok {
					egressBadSince[ex.id] = now
				}
			} else {
				delete(egressBad, ex.id)
				delete(egressBadSince, ex.id)
			}
		}
	}
	egressMu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("出口 %s: %w", ex.note, err)
	}
	return conn, nil
}

// bufferedConn 保留 CONNECT 响应头之后已经读进 bufio.Reader 的字节。
// 代理在 200 之后立刻发数据（如服务端 TLS 数据）时不能丢。
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// stopCancelWatch 停止 ctx 取消监听，并报告连接是否仍然有效。
// stop() 返回 false 表示回调可能已经启动（连接正在/已经被关闭）；
// 此时必须等回调结束并丢弃连接，不能把一条已关闭的连接交还给上层。
func stopCancelWatch(stop func() bool, done <-chan struct{}) bool {
	if stop() {
		return true
	}
	<-done
	return false
}

// dialViaProxy 建立到 addr 的隧道连接（HTTP CONNECT 或 SOCKS5）。
func dialViaProxy(ctx context.Context, proxy *url.URL, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 12 * time.Second, KeepAlive: 30 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", proxy.Host)
	if err != nil {
		return nil, fmt.Errorf("连代理 %s 失败: %w", proxy.Host, err)
	}
	switch proxy.Scheme {
	case "socks5", "socks5h":
		if err := socks5Connect(ctx, conn, proxy, addr); err != nil {
			conn.Close()
			return nil, err
		}
		return conn, nil
	default:
		nc, err := httpConnect(ctx, conn, proxy, addr)
		if err != nil {
			conn.Close()
			return nil, err
		}
		return nc, nil
	}
}

// httpConnect 在已建立的 TCP 上发 CONNECT，读到 200 为止。
// 返回的 conn 可能包了一层，用于保留响应头之后已经缓冲的隧道字节。
func httpConnect(ctx context.Context, conn net.Conn, proxy *url.URL, addr string) (net.Conn, error) {
	var sb strings.Builder
	fmt.Fprintf(&sb, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", addr, addr)
	if proxy.User != nil {
		pw, _ := proxy.User.Password()
		token := base64.StdEncoding.EncodeToString([]byte(proxy.User.Username() + ":" + pw))
		fmt.Fprintf(&sb, "Proxy-Authorization: Basic %s\r\n", token)
	}
	sb.WriteString("Proxy-Connection: keep-alive\r\n\r\n")

	deadline := time.Now().Add(20 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	conn.SetDeadline(deadline) //nolint:errcheck
	// ctx 取消时中断阻塞 I/O；握手成功后必须解除监听，否则请求结束后
	// 这条连接会被误关（Transport 复用连接时 ctx 早已取消）。
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { conn.Close(); close(done) })
	defer func() { stop() }()

	if _, err := conn.Write([]byte(sb.String())); err != nil {
		return nil, fmt.Errorf("CONNECT 写失败: %w", err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return nil, fmt.Errorf("CONNECT 读响应失败: %w", err)
	}
	if resp.StatusCode != 200 {
		// 非 200：响应体不是隧道，可以安全关闭（不 drain 会阻塞的 body 交给 GC）。
		resp.Body.Close() //nolint:errcheck
		return nil, fmt.Errorf("代理 %s 拒绝 CONNECT %s: %s", proxy.Host, addr, resp.Status)
	}
	// 200 的 Body 是隧道本身（读到 EOF 才结束）：绝不能 Close，否则可能
	// 阻塞到 deadline 或吞掉紧随其后的隧道数据。缓冲字节留着给上层读。
	out := conn
	if br.Buffered() > 0 {
		out = &bufferedConn{Conn: conn, r: br}
	}
	if !stopCancelWatch(stop, done) {
		return nil, errors.New("CONNECT 成功时请求已取消，隧道作废")
	}
	conn.SetDeadline(time.Time{}) //nolint:errcheck
	return out, nil
}

// socks5Connect 走 RFC 1928，支持无认证与用户名/密码（RFC 1929）。
func socks5Connect(ctx context.Context, conn net.Conn, proxy *url.URL, addr string) error {
	deadline := time.Now().Add(20 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	conn.SetDeadline(deadline)          //nolint:errcheck
	defer conn.SetDeadline(time.Time{}) //nolint:errcheck
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { conn.Close(); close(done) })
	defer func() { stop() }()

	auth := byte(0x00)
	if proxy.User != nil {
		auth = 0x02
	}
	if _, err := conn.Write([]byte{0x05, 0x01, auth}); err != nil {
		return fmt.Errorf("SOCKS5 握手写失败: %w", err)
	}
	buf := make([]byte, 2)
	if _, err := readFull(conn, buf); err != nil {
		return fmt.Errorf("SOCKS5 握手读失败: %w", err)
	}
	if buf[0] != 0x05 {
		return errors.New("SOCKS5 版本不符")
	}
	switch buf[1] {
	case 0x00:
	case 0x02:
		if proxy.User == nil {
			// 我们没提供凭据，代理却选了用户名/密码方式：拒绝，不能解引用 nil。
			return errors.New("SOCKS5 代理要求用户名密码认证，但配置里没有凭据")
		}
		pw, _ := proxy.User.Password()
		u, p := proxy.User.Username(), pw
		msg := []byte{0x01, byte(len(u))}
		msg = append(msg, u...)
		msg = append(msg, byte(len(p)))
		msg = append(msg, p...)
		if _, err := conn.Write(msg); err != nil {
			return fmt.Errorf("SOCKS5 认证写失败: %w", err)
		}
		rep := make([]byte, 2)
		if _, err := readFull(conn, rep); err != nil {
			return fmt.Errorf("SOCKS5 认证读失败: %w", err)
		}
		if rep[1] != 0x00 {
			return errors.New("SOCKS5 认证被拒绝")
		}
	case 0xFF:
		return errors.New("SOCKS5 代理不接受任何认证方式")
	default:
		return fmt.Errorf("SOCKS5 返回未知认证方式 %#x", buf[1])
	}

	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("目标地址 %q 异常: %w", addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return fmt.Errorf("目标端口 %q 异常: %w", portStr, err)
	}
	req := []byte{0x05, 0x01, 0x00}
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			req = append(req, 0x01)
			req = append(req, v4...)
		} else {
			req = append(req, 0x04)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			return errors.New("SOCKS5 域名过长")
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}
	req = append(req, byte(port>>8), byte(port))
	if _, err := conn.Write(req); err != nil {
		return fmt.Errorf("SOCKS5 请求写失败: %w", err)
	}

	head := make([]byte, 4)
	if _, err := readFull(conn, head); err != nil {
		return fmt.Errorf("SOCKS5 响应读失败: %w", err)
	}
	if head[1] != 0x00 {
		return fmt.Errorf("SOCKS5 连接失败，响应码 %#x", head[1])
	}
	var skip int
	switch head[3] {
	case 0x01:
		skip = 4
	case 0x04:
		skip = 16
	case 0x03:
		one := make([]byte, 1)
		if _, err := readFull(conn, one); err != nil {
			return fmt.Errorf("SOCKS5 域名长度读失败: %w", err)
		}
		skip = int(one[0])
	default:
		return fmt.Errorf("SOCKS5 返回未知地址类型 %#x", head[3])
	}
	tail := make([]byte, skip+2)
	if _, err := readFull(conn, tail); err != nil {
		return fmt.Errorf("SOCKS5 尾部读失败: %w", err)
	}
	if !stopCancelWatch(stop, done) {
		return errors.New("SOCKS5 握手完成时请求已取消，连接作废")
	}
	return nil
}

// readFull 是 io.ReadFull 的薄封装（避免为两行代码多引一个名字）。
func readFull(c net.Conn, b []byte) (int, error) {
	n := 0
	for n < len(b) {
		m, err := c.Read(b[n:])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

var _ = tls.VersionTLS12 // crypto/tls 由 handshakeOver 使用，这里保留引用
