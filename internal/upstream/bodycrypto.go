// bodycrypto.go 客户端 masticate 请求体加密（llm_utils_chat）。
//
// 2026-12-16 对 Trae CN 3.4.37 / Trae 3.6.24 的 llm_utils_chat 抓包逆向并验证：
//
//	body        = base64_std( nonce[12] || ciphertext || tag[16] )
//	key         = BASE_KEY[32]；key[0:8] ^= salt8
//	nonce       = random(12)
//	aad         = ascii(x-requested-at)      // 秒级 Unix 时间戳，与请求头同串
//	salt8       = x-request-pin              // 16 hex
//	AES-256-GCM(key, nonce, plaintext, aad)
//
// BASE_KEY 是客户端内置常量（harness.dll 里叫 masticate；报错串
// "masticate is enabled but key mics_sj3gy is missing" / "failed to generate
// masticate request pin: AES-256-GCM encryption failed"）。本文件用抓包得到的
// 两条真请求（两区各一）回解出合法明文 JSON 验证过。空 private 请求体（title
// generation）与普通对话共用同一路径与同一方案。
package upstream

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"time"
)

// masticateBaseKeyHex 客户端内置的请求体加密基密钥（32 字节）。
//
// 来源：公开同血统实现（ywconetime/trae2api- crypto.go、ruoxhub/magpie-traecode
// lib/crypto.mjs）给出的常量；本仓用 2026-12-16 抓包的两条真请求独立验证通过
// （CN 3.4.37 与 INTL 3.6.24 的 llm_utils_chat 都能解出 JSON）。
const masticateBaseKeyHex = "6195f24ca4d430f8a4833de7db8dac37d148a084e7464a351ffa68585c16b955"

var masticateBaseKey = func() []byte {
	b, err := hex.DecodeString(masticateBaseKeyHex)
	if err != nil || len(b) != 32 {
		panic("upstream: invalid masticate base key")
	}
	return b
}()

// masticateKey 把 BASE_KEY 的前 8 字节与 salt 异或，得到本次请求的实际密钥。
func masticateKey(salt []byte) []byte {
	k := append([]byte(nil), masticateBaseKey...)
	for i := 0; i < 8 && i < len(salt); i++ {
		k[i] ^= salt[i]
	}
	return k
}

// EncryptChatBody 用客户端同款方案加密 llm_utils_chat 请求体。
//
// 返回的 body 是 base64 密文；pin 是 x-request-pin（16 hex salt）；requestedAt 是
// x-requested-at（Unix 秒，同时作 GCM 的 AAD）。三者必须配对使用，每次调用 salt 与
// nonce 都重新随机。
func EncryptChatBody(plaintext []byte) (body, pin, requestedAt string, err error) {
	salt := make([]byte, 8)
	nonce := make([]byte, 12)
	if _, err = rand.Read(salt); err != nil {
		return "", "", "", err
	}
	if _, err = rand.Read(nonce); err != nil {
		return "", "", "", err
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	return masticateSeal(plaintext, salt, nonce, ts)
}

// masticateSeal 是加密本体（salt / nonce / ts 可注入，供测试固定向量）。
func masticateSeal(plaintext, salt, nonce []byte, ts string) (body, pin, requestedAt string, err error) {
	block, err := aes.NewCipher(masticateKey(salt))
	if err != nil {
		return "", "", "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", "", "", err
	}
	ct := gcm.Seal(nil, nonce, plaintext, []byte(ts))
	blob := make([]byte, 0, len(nonce)+len(ct))
	blob = append(blob, nonce...)
	blob = append(blob, ct...)
	return base64.StdEncoding.EncodeToString(blob), hex.EncodeToString(salt), ts, nil
}

// DecryptChatBody 是 EncryptChatBody 的逆过程（抓包比对与测试用）。
func DecryptChatBody(bodyB64, pinHex, requestedAt string) ([]byte, error) {
	blob, err := base64.StdEncoding.DecodeString(bodyB64)
	if err != nil {
		return nil, err
	}
	if len(blob) < 12+16 {
		return nil, fmt.Errorf("masticate: body too short (%d)", len(blob))
	}
	salt, err := hex.DecodeString(pinHex)
	if err != nil {
		return nil, err
	}
	if len(salt) != 8 {
		return nil, fmt.Errorf("masticate: salt must be 8 bytes, got %d", len(salt))
	}
	block, err := aes.NewCipher(masticateKey(salt))
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce, ct := blob[:12], blob[12:]
	return gcm.Open(nil, nonce, ct, []byte(requestedAt))
}
