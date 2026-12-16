// headers.go SOLO 三类请求头：对话（SOLOHeaders）/ ug（UgHeaders）/ oauth（OAuthHeaders）。
package upstream

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"traework2api/internal/auth"
)

// harnessUA 是客户端 harness（TTNet 传输栈）发 Agent 链路请求时的 User-Agent。
//
// 2026-12-16 对 Trae CN 3.4.37 抓包：llm_utils_chat 与 batch_get_detail_param 的
// user-agent 都是字面量 "TraeClient/TTNet"（harness.dll 里也是这个字符串，
// crates/transport/common-transport/src/backends/aha/frontier.rs），不再是
// Chromium 家族串；只有 IDE 插件自己发的单条 get_detail_param 还是 Chromium UA。
const harnessUA = "TraeClient/TTNet"

// 出站身份走 identity.go 的运行期覆盖（默认 = 官方客户端的 UA 家族与版本对）。

// SOLOHeaders 设置 llm_utils_chat / get_detail_param 所需的 SOLO 专属头。
//
// 口径 = 2026-10-30 对官方客户端（Trae CN 1.107.1 / Trae 1.107.1）Agent 模式的真请求抓包，
// 两区各自一套，逐项对照见 .reverse/agent_headers_cn_vs_intl.txt。与旧实现相比的变化：
//
//   - UA 按链路：harness（chat / batch）发 TraeClient/TTNet，IDE 单条模型表发 Chromium 串；
//   - Accept 用 */*（流是服务端按 body.stream=true 回的 SSE，不靠 Accept 协商）；
//   - 删掉 X-Cloudide-Token 与 X-Uid —— 客户端在对话链路上都不发这两个；
//   - X-App-Version 按地区版本号（两区都是 appVersion，2026-12-16 抓包：INTL 不再是 "default"）；
//   - 补齐客户端原生网络栈的自证头：x-harness / x-agent-host-type / x-bridge-transport /
//     x-lgw-req-sdk-type / package-type，以及 trace 三件套与 x-ahanet-timeout。
//   - x-request-pin / x-requested-at 由 chatStream 在加密请求体后配对写入（见 bodycrypto.go）。
//
// 这些头里没有一个被验证为「缺了就 400」的硬门槛（旧头打 api5-normal 也是 200），
// 加齐的理由是身份一致性：缺的越多，越像自建代理而不是官方客户端。
func SOLOHeaders(req *http.Request, a *auth.Auth, stream bool) {
	realm := realmOf(a)
	ver := currentIdeVersionFor(realm)

	// 单条 get_detail_param 是 IDE 插件通道（x-plugin-channel: icube-ai），头集与
	// harness 的 chat / batch_get_detail_param 完全不同，单独一套（2026-12-16 抓包）。
	if req.URL.Path == EpModels {
		pluginHeaders(req, a, realm)
		return
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "*/*")
	// stream 不再影响任何头：客户端对两条路径都发 */*，流是 body.stream=true 决定的。
	_ = stream
	// UA 按链路：harness（chat / batch 模型表）发 TraeClient/TTNet；IDE 插件直发的
	// 单条 get_detail_param 仍是 Chromium 家族串。国际版 3.6.24 未抓包确认前保持原样。
	req.Header.Set("User-Agent", soloUA(realm, req.URL.Path))

	at := ""
	if a != nil {
		at = a.JWT() // 读锁快照，防与 RefreshToken 写并发竞态
	}
	if at != "" {
		req.Header.Set("Authorization", "Cloud-IDE-JWT "+at)
		req.Header.Set("X-Ide-Token", at)
	}

	// ── 身份四件套 ──────────────────────────────────────────────────────
	req.Header.Set("X-App-Id", AppID)
	req.Header.Set("X-App-Version", appVersionFor(realm))
	// 版本组按账号地区：国际版是另一套（X-App-Version-Code 必须非空，缺了上游 4001）。
	req.Header.Set("X-App-Version-Code", verCodeFor(realm))
	req.Header.Set("X-Ide-Version", ver)
	req.Header.Set("X-Ide-Version-Code", verCodeFor(realm))
	req.Header.Set("X-Ide-Version-Type", "stable")

	// ── 设备（客户端读真机，这里是常量兜底 + 运维覆盖） ────────────────
	req.Header.Set("X-Device-Type", "windows")
	req.Header.Set("X-Device-Cpu", DeviceCPU)
	req.Header.Set("X-OS-Version", osVersion())
	req.Header.Set("X-Device-Brand", deviceBrand())
	if a != nil {
		if a.MachineID != "" {
			req.Header.Set("X-Machine-Id", a.MachineID)
		}
		if a.DeviceID != "" {
			req.Header.Set("X-Device-Id", a.DeviceID)
		}
	}

	// ── 原生网络栈自证（aha / TTNet 桥） ───────────────────────────────
	// 两区客户端都发 x-harness: 1（2026-12-16 抓包：CN 3.4.37 与 INTL 3.6.24 的
	// llm_utils_chat / batch_get_detail_param 都有；2026-10-30 那次 INTL 没有是旧版差异）。
	req.Header.Set("X-Harness", "1")
	req.Header.Set("X-Agent-Host-Type", "0")
	req.Header.Set("X-Bridge-Transport", "aha")
	req.Header.Set("X-Lgw-Req-Sdk-Type", "3")

	// ── 地区差异化（国内发 lscbd/CN，国际发 stable_i18n + SS-DP） ──────
	applyRealmHeaders(req, a, realm)

	// ── trace / 会话元信息 ─────────────────────────────────────────────
	traceID := ugRandHex(16) // 32 hex，与客户端 x-custom-trace-id 同形
	spanID := ugRandHex(8)   // 16 hex，traceparent 的 parent-id
	req.Header.Set("X-Custom-Trace-Id", traceID)
	// 两区都发 traceparent + x-flow-traceparent（2026-12-16 抓包：INTL 3.6.24 的
	// llm_utils_chat / batch 也有 traceparent 了；旧版 2026-10-30 才只有 CN 有）。
	req.Header.Set("Traceparent", "00-"+traceID+"-"+spanID+"-01")
	req.Header.Set("X-Flow-Traceparent", "04-"+traceID+"-"+spanID+"-01")
	req.Header.Set("X-Request-Id", "req_"+ugUUIDv4())
	// x-ahanet-timeout 是纯传输层超时提示，单独带不影响明文解析（实测 200），留着更像客户端。
	req.Header.Set("X-Ahanet-Timeout", "86400")
	// x-requested-at-ms：CN harness 每条请求都带（毫秒时间戳）；INTL 3.6.24 抓包里没有，
	// 只发国内版（2026-12-16 抓包：CN 的 chat / batch 有，INTL 两处都没有）。
	if realm != auth.RealmIntl {
		req.Header.Set("X-Requested-At-Ms", strconv.FormatInt(time.Now().UnixMilli(), 10))
	}
	// x-trae-exec-review-capability：CN harness 的 exec review 能力声明（3.4.37 抓包
	// llm_utils_chat 有、intl 3.6.24 harness 静态串里没有）。
	if realm != auth.RealmIntl {
		req.Header.Set("X-Trae-Exec-Review-Capability", "exec_review_v1")
	}

	// ── 浏览器栈自证（2026-10-30 抓包，chat 与模型表两条路径都发）──────
	//
	// 这四条在旧的 SOLOHeaders 里完全缺失，是「头看着齐、其实少一层」的主因：
	//   - Referer 用**逻辑**域名 + 同 path（不是 req.URL.Host，见 RefererBaseCN 注释）；
	//   - sec-fetch-* 三件套原先只有 ug 族发，chat 链路上是空的；
	//   - app-version（无 x- 前缀）与 X-App-Version 是两个不同的头，客户端两条都发；
	//   - x-tt-trace-id 是字节跳动的 trace 头，格式 00-<32hex>-<16hex>-01。
	req.Header.Set("Referer", soloReferer(realm, req.URL.RequestURI()))
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Sec-Fetch-Mode", "no-cors")
	req.Header.Set("Sec-Fetch-Site", "none")
	req.Header.Set("App-Version", currentIdeVersionFor(realm))
	req.Header.Set("X-Tt-Trace-Id", soloTtTraceID())
	// 不再发 Connection: keep-alive —— 客户端是 HTTP/2，h2 禁止连接级头（Go 的
	// http2 也会拒）。h1 回退通道里 HTTP/1.1 默认就是 keep-alive，无需显式写。
	// 客户端发四值 gzip, deflate, br, zstd —— 完整复刻。
	// 显式写 Accept-Encoding 会关掉 net/http 的自动解压，解压改由 wire.go 的
	// decodeBody 负责（gzip/deflate 走标准库，br/zstd 走 utls 带进来的两个库）。
	req.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")

	// x-request-pin / x-requested-at（加密载荷的伴随头，值与密文一一配对）不在
	// 这里设：chatStream 用 EncryptChatBody 生成密文后一起写。本函数只设与密文无关的头。
	// 注意配套约束：带上这两条头时 body 必须是密文，否则上游按密文解会回 400
	// {"error":"base64 decode failed"} / "x-request-pin or x-requested-at..."（实测）。
}

// soloUA 按链路给出站 User-Agent（两区一致，2026-12-16 抓包）。
//
//	harness（chat / batch 模型表）  TraeClient/TTNet
//	IDE 直发单条 get_detail_param    Chromium 家族串（CN TraeCN/…，INTL Trae/…）
//
// 面板 upstream.user_agent 覆盖优先于一切。
func soloUA(realm, path string) string {
	if hasUAOverride() {
		return currentUAFor(realm)
	}
	if path == EpModels {
		return currentUAFor(realm)
	}
	return harnessUA
}

// verCodeFor 版本码按地区（2026-12-16 抓包：CN 20261124 / INTL 20261110）。
func verCodeFor(realm string) string {
	if realm == auth.RealmIntl {
		return IdeVersionCodeIntl
	}
	return IdeVersionCode
}

// applyRealmHeaders 两区各自独有的 ug 族头。
//
//	CN   package-type: stable_cn / x-user-region: CN / x-lscbd-aid+platform / X-SS-DP: 787976
//	INTL package-type: stable_i18n / X-SS-DP: 677332 /
//	     x-user-region: <账号区> + store-country-code: <商店国家> + store-country-code-src: uid
//	     国际版**没有** x-lscbd-*（实测）。
//
// 国际版的 x-user-region / store-country-code 是账号属性（客户端读 userInfo.account.
// storeRegion / storeCountryCode，2026-12-16 抓包：SG / kr）；账号字段为空时按
// ApiHost 推导区、国家回落内置默认值。
func applyRealmHeaders(req *http.Request, a *auth.Auth, realm string) {
	if realm == auth.RealmIntl {
		req.Header.Set("Package-Type", "stable_i18n")
		req.Header.Set("X-SS-DP", "677332")
		req.Header.Set("X-User-Region", regionFor(a))
		req.Header.Set("Store-Country-Code", storeCountryCodeFor(a))
		req.Header.Set("Store-Country-Code-Src", "uid")
		return
	}
	req.Header.Set("Package-Type", "stable_cn")
	req.Header.Set("X-User-Region", "CN")
	req.Header.Set("X-Lscbd-Aid", "787976")
	req.Header.Set("X-Lscbd-Platform", "windows")
	req.Header.Set("X-SS-DP", "787976")
}

// regionFor 国际版账号的 x-user-region：账号字段 > ApiHost 推导 > 内置默认 SG。
func regionFor(a *auth.Auth) string {
	if a != nil && a.Region != "" {
		return a.Region
	}
	if a != nil {
		if r := RegionForHost(a.ApiHost); r != "" {
			return r
		}
	}
	return IntlRegionDefault
}

// RegionForHost 按 OAuth host 推导国际版区码（登录回调 host 就带区段）。
// 例：growsg-normal.trae.ai / api-sg-central.trae.ai → SG；useast / us 段 → US。
func RegionForHost(host string) string {
	h := strings.ToLower(host)
	switch {
	case h == "":
		return ""
	case strings.Contains(h, "useast") || strings.Contains(h, ".us.") || strings.HasSuffix(h, "-us.trae.ai") || strings.HasPrefix(h, "us-"):
		return "US"
	case strings.Contains(h, "sg") || strings.Contains(h, "singapore"):
		return "SG"
	}
	return ""
}

// storeCountryCodeFor 国际版账号的 store-country-code：账号字段 > 内置默认 kr。
func storeCountryCodeFor(a *auth.Auth) string {
	if a != nil && a.StoreCountryCode != "" {
		return a.StoreCountryCode
	}
	return IntlStoreCountryDefault
}

// pluginHeaders 单条 get_detail_param 的头集（IDE 插件通道 icube-ai，2026-12-16 抓包）。
//
// 与 harness 那套相比：没有 x-app-version / x-ide-version / x-ide-version-type /
// x-agent-host-type / x-bridge-transport / x-custom-trace-id / traceparent /
// x-flow-traceparent / x-harness / x-user-region(CN) / x-ahanet-timeout / x-requested-at-ms；
// x-ide-version-code 固定 20260212（插件硬编码常量）；x-request-id 是不带 req_ 前缀的 uuid；
// x-os-version 是 URL 编码后的串；UA 是 Chromium 家族串；带 x-plugin-channel: icube-ai。
func pluginHeaders(req *http.Request, a *auth.Auth, realm string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	req.Header.Set("User-Agent", currentUAFor(realm))
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Sec-Fetch-Mode", "no-cors")
	req.Header.Set("Sec-Fetch-Site", "none")

	if a != nil {
		if at := a.JWT(); at != "" {
			req.Header.Set("Authorization", "Cloud-IDE-JWT "+at)
			req.Header.Set("X-Ide-Token", at)
		}
		if a.MachineID != "" {
			req.Header.Set("X-Machine-Id", a.MachineID)
		}
		if a.DeviceID != "" {
			req.Header.Set("X-Device-Id", a.DeviceID)
		}
	}
	req.Header.Set("X-App-Id", AppID)
	req.Header.Set("X-Device-Type", "windows")
	req.Header.Set("X-Device-Cpu", DeviceCPU)
	req.Header.Set("X-Device-Brand", deviceBrand())
	req.Header.Set("X-Os-Version", url.PathEscape(osVersion()))
	req.Header.Set("X-Lgw-Req-Sdk-Type", "3")
	req.Header.Set("X-Plugin-Channel", PluginChannel)
	req.Header.Set("X-Ide-Version-Code", IdeVersionCodePlugin)
	req.Header.Set("App-Version", currentIdeVersionFor(realm))
	req.Header.Set("X-Request-Id", ugUUIDv4())
	req.Header.Set("X-Tt-Trace-Id", soloTtTraceID())
	if realm == auth.RealmIntl {
		req.Header.Set("Package-Type", "stable_i18n")
		req.Header.Set("X-SS-DP", "677332")
		req.Header.Set("Store-Country-Code", storeCountryCodeFor(a))
		req.Header.Set("Store-Country-Code-Src", "uid")
		return
	}
	req.Header.Set("Package-Type", "stable_cn")
	req.Header.Set("X-Lscbd-Aid", "787976")
	req.Header.Set("X-Lscbd-Platform", "windows")
	req.Header.Set("X-SS-DP", "787976")
}

// ── ug 族（签到/积分）的客户端伪装头 ──────────────────────────────────────
//
// 2026-10-02 实测：只带零星设备头（旧版 6 个头）时 claim 接口 100% 回 9074
// 「当前参与用户太多」（fork 三天 ~150 次全灭，连凌晨时段也不通）；换成下面
// 这套完整客户端伪装头 + 按 UID 确定性派生的伪设备身份后实测一次通过。
// 参考 AiCheckin / trae-mate 的实现（派生算法测试向量已交叉验证）。

// ug 族 UA，按地区分。两者都是客户端实测值：
//
//	CN   "VSCode 1.107.1 (TRAE SOLO CN)"  ← 保留：9074 修复时靠这套头一次通过
//	INTL "VSCode 1.107.1 (Trae)"
//
// 注：CN 客户端现在的 UA 其实是 "VSCode 1.107.1 (Trae CN)"（少个 TRAE 全大写、多 CN），
// 但 9074 是设备维度的风控、claim 又是写操作，没有可靠复现就没必要动它。实测 checkin
// status 两个 UA 都 200 且响应逐字一致（2026-10-30），说明鉴权层不按 UA 分支；
// 真要动，先拿一个号验一遍 claim 再说。
const (
	ugUA     = "VSCode 1.107.1 (TRAE SOLO CN)" // 国内版（见上面注释，刻意不动）
	ugUAIntl = "VSCode 1.107.1 (Trae)"         // 国际版，客户端实测
)

// ugUAFor 按地区取 ug 族 UA。
func ugUAFor(realm string) string {
	if realm == auth.RealmIntl {
		return ugUAIntl
	}
	return ugUA
}

// traeDeviceIdentity 按 uid 确定性派生伪设备身份（trae-mate gen2 算法）：
// 同一账号永远同一套标识，服务端按设备维度记账保持稳定。
//
// seed != 0 时把种子拌进派生输入 = 换一整套新标识（面板「换指纹」用：9074 是设备维度
// 风控，换个设备号就能脱开旧标记）。seed == 0 保持历史算法逐位不变，老账号身份不动。
func traeDeviceIdentity(uid string, seed int64) (deviceID, marketUserID, sessionID string) {
	base := uid
	if seed != 0 {
		base = fmt.Sprintf("%s#%d", uid, seed)
	}
	dv := seededStream(base, "devid", 15)
	dev := make([]byte, len(dv))
	for i, b := range dv {
		dev[i] = '0' + b%10
	}
	deviceID = string(dev)

	bs := seededStream(base, "market", 16)
	bs[6] = (bs[6] & 0x0F) | 0x40 // UUID v4 版本位
	bs[8] = (bs[8] & 0x3F) | 0x80 // RFC 4122 variant 位
	h := hex.EncodeToString(bs)
	marketUserID = h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]

	sessionID = hex.EncodeToString(seededStream(base, "sess", 32))[:64]
	return
}

// seededStream 确定性字节流：SHA-256("<salt>:<seed>" ‖ counter_be32) 连续拼接。
func seededStream(seed, salt string, n int) []byte {
	base := []byte(salt + ":" + seed)
	out := make([]byte, 0, n+32)
	for i := 0; len(out) < n; i++ {
		var ctr [4]byte
		binary.BigEndian.PutUint32(ctr[:], uint32(i))
		sum := sha256.Sum256(append(append([]byte{}, base...), ctr[:]...))
		out = append(out, sum[:]...)
	}
	return out[:n]
}

func ugRandHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b) // crypto/rand 在 Linux 上不会失败；失败也仅退化为零值
	return hex.EncodeToString(b)
}

func ugUUIDv4() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0F) | 0x40
	b[8] = (b[8] & 0x3F) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// soloReferer 按地区拼出站 Referer：**逻辑**域名 + 请求自身的 path 与 query。
//
// 2026-10-30 抓包实测（chat 与 batch_get_detail_param 一致）：
//
//	CN   https://trae-api-cn.mchost.guru/api/agent/v3/llm_utils_chat
//	INTL https://coresg-normal.trae.ai/api/agent/v3/llm_utils_chat
//
// 传输域名是 api5-normal(.alisg).mchost.guru，两者不是一回事 —— 别用 req.URL.Host 拼。
func soloReferer(realm, requestURI string) string {
	base := RefererBaseCN
	if realm == auth.RealmIntl {
		base = RefererBaseIntl
	}
	return base + requestURI
}

// soloTtTraceID 生成字节跳动风格的 x-tt-trace-id：00-<32hex>-<16hex>-01。
//
// 抓包样本（2026-10-30）：
//
//	00-8b83d4ec0dee56e4358467ba8e91ffff-8b83d4ec0dee56e4-01
//	00-8b8248f00dee56e4358467bbb4c1ffff-8b8248f00dee56e4-01
//
// 两段的关系固定：第二段 = 第一段前 16 个 hex 字符；第一段末 4 位恒为 ffff。
// 中间的时间/机器段出不来，只保证结构与长度一致。
func soloTtTraceID() string {
	head := ugRandHex(14) + "ffff" // 28 + 4 = 32 hex
	return "00-" + head + "-" + head[:16] + "-01"
}

// UGDeviceID 面板展示用：这个账号 ug 族当前会发出的 X-Device-Id（换指纹后随之变）。
func UGDeviceID(a *auth.Auth) string {
	dev, _, _ := traeDeviceIdentity(a.UID, a.DeviceSeedValue())
	return dev
}

// UgHeaders 设置签到/积分（ug 族）所需头：完整客户端伪装 + 派生设备身份。
//
// 两区的 ug 族头不同，2026-10-30 抓包实测（国际票据从客户端 Agent 抓包里捞的，
// 不是 .trae/trae-jwt-token 那个静态文件 —— 那个在国际网关上是 401 code:1001）：
//
//	CN   api.trae.cn        v2 路径  stable_cn   + x-user-region:CN + x-lscbd-*
//	     UA "VSCode 1.107.1 (Trae CN)"
//	INTL growsg-normal      v1 路径  stable_i18n
//	     UA "VSCode 1.107.1 (Trae)"
//
// 实测结论：**两区 ug 接口都不按这些头分支**（拿国内头打国际网关、拿国际头打国内网关
// 都是 200，响应逐字一致）。分叉的理由是身份一致性，不是功能必需。
//
// 刻意不发的两个（客户端会发，但本仓没有数据源）：
//   - x-user-region：国际版客户端发 SG，但那是账号所在区（US/SG/…），登录回调与
//     auth 文件里都没有这个字段，硬编码等于给所有国际号贴同一个区。
//   - store-country-code(-src)：同理，客户端发 kr 是账号国家，编不出来。
//
// 缺了不影响鉴权（见上一条实测），发错了才是明确的错误信号。
func UgHeaders(req *http.Request, a *auth.Auth) {
	realm := realmOf(a)
	dev, market, sess := traeDeviceIdentity(a.UID, a.DeviceSeedValue())
	h := req.Header
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "*/*")
	h.Set("User-Agent", ugUAFor(realm))
	h.Set("Authorization", "Cloud-IDE-JWT "+a.JWT()) // 读锁快照
	h.Set("X-Market-Client-Id", "VSCode 1.107.1")
	h.Set("X-Market-User-Id", market)
	h.Set("X-Device-Id", dev)
	h.Set("X-Lgw-Req-Sdk-Type", "3")
	h.Set("X-Tt-Trace-Id", "00-"+ugRandHex(8)+"-01")
	h.Set("Vscode-Sessionid", sess)
	h.Set("Sec-Fetch-Dest", "empty")
	h.Set("Sec-Fetch-Mode", "no-cors")
	h.Set("Sec-Fetch-Site", "none")
	h.Set("X-Request-Id", ugUUIDv4())
	applyUgRealmHeaders(h, realm)
	// 与 SOLO 链路同口径：四值完整复刻，解压由 wire.go 的 decodeBody 统一负责。
	h.Set("Accept-Encoding", "gzip, deflate, br, zstd")
}

// applyUgRealmHeaders 两区 ug 族各自独有的头。
func applyUgRealmHeaders(h http.Header, realm string) {
	if realm == auth.RealmIntl {
		h.Set("Package-Type", "stable_i18n")
		h.Set("App-Version", currentIdeVersionFor(realm)) // 3.6.24
		return
	}
	h.Set("Package-Type", "stable_cn")
	h.Set("X-User-Region", "CN")
	h.Set("X-Lscbd-Aid", "787976")
	h.Set("X-Lscbd-Platform", "windows")
	// App-Version 跟客户端对齐：2026-12-16 抓包实测 api.trae.cn 上发的是 3.4.37
	// （旧值 0.1.45 是历史遗留，已经落后好几个季度）。
	h.Set("App-Version", currentIdeVersionFor(realm))
}

// OAuthHeaders 设置 ExchangeToken / GetUserInfo 所需头（无签名，仅 UA）。
func OAuthHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", currentUA())
}
