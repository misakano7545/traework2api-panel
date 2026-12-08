// Package httpauth 网关与面板共用的 Bearer 鉴权原语。
//
// 单独成包的原因：server（/v1/*、/status）与 panel（/panel/api/*）两处鉴权
// 必须完全同口径——此前各自复制了一份"字符串直接比较"的实现，既容易漂移，
// 又都带计时侧信道。统一到这里后，口径只有一份，且天然常量时间比较。
package httpauth

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"
)

// bearerPrefix 认证方案前缀（大小写敏感，与 HTTP 规范及既有实现一致）。
const bearerPrefix = "Bearer "

// VerifyBearer 校验请求头是否携带正确的 Bearer 密钥。
//
// key 为空表示"未启用鉴权"，恒返回 true（调用方据此放行）。
// 比较用 SHA-256 摘要 + subtle.ConstantTimeCompare：
//   - 常量时间，不因前缀匹配长度而泄露信息；
//   - 先摘要再比较，长度差异被吸收进摘要（不会因长度不同提前返回）；
//   - 摘要本身不可逆，即便有侧信道也拿不到密钥原文。
func VerifyBearer(r *http.Request, key string) bool {
	if key == "" {
		return true
	}
	authz := r.Header.Get("Authorization")
	if !strings.HasPrefix(authz, bearerPrefix) {
		// 缺头/方案不对：仍走一次摘要比较，保持耗时形状一致。
		subtle.ConstantTimeCompare(digest(""), digest(key))
		return false
	}
	tok := authz[len(bearerPrefix):]
	return subtle.ConstantTimeCompare(digest(tok), digest(key)) == 1
}

// digest 返回 s 的 SHA-256（定长 32 字节，供常量时间比较）。
func digest(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

// MatchKey 在**多密钥**场景下返回命中的密钥条目名（2026-12-04）。
//
// keys 为空 = 未启用鉴权，返回 ("", true)。非空时逐个常量时间比较，
// **不在第一个命中就返回**：提前返回会通过耗时泄露「命中的是第几个 key」。
// 命中项的名字由调用方定义（配额记账用它当键）。
//
// 与 VerifyBearer 的关系：VerifyBearer 是单密钥的原语，行为一字不变；
// 本函数是它上面的一层，供需要区分配额主体的调用方使用。
func MatchKey(r *http.Request, keys []string, names []string) (name string, ok bool) {
	if len(keys) == 0 {
		return "", true
	}
	authz := r.Header.Get("Authorization")
	var tok string
	if strings.HasPrefix(authz, bearerPrefix) {
		tok = authz[len(bearerPrefix):]
	}
	// 缺头也走完整轮比较，保持耗时形状一致（与 VerifyBearer 同口径）。
	dt := digest(tok)
	hit := -1
	for i, k := range keys {
		if k == "" {
			continue
		}
		if subtle.ConstantTimeCompare(dt, digest(k)) == 1 {
			hit = i
		}
	}
	if hit < 0 {
		return "", false
	}
	if hit < len(names) && names[hit] != "" {
		return names[hit], true
	}
	return "-", true
}
