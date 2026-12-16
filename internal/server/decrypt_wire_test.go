package server

import (
	"net/http"

	"traework2api/internal/upstream"
)

// decryptWireBody 把假上游抓到的 llm_utils_chat 出站体还原成明文。
//
// 网关出站对话体现在是客户端同款 masticate 密文（AES-256-GCM，见
// upstream.EncryptChatBody），假的 roundTrip 里拿到的 raw 是 base64 密文；
// 断言报文内容前必须用请求头里的 x-request-pin / x-requested-at 解开。
// 没有 pin 的请求（模型表等非对话路径）原样返回。
func decryptWireBody(r *http.Request, raw []byte) []byte {
	pin := r.Header.Get("X-Request-Pin")
	if pin == "" {
		return raw
	}
	plain, err := upstream.DecryptChatBody(string(raw), pin, r.Header.Get("X-Requested-At"))
	if err != nil {
		return raw
	}
	return plain
}
