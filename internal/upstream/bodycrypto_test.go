package upstream

import (
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"
)

// EncryptChatBody / DecryptChatBody 必须互为逆，且形状与客户端抓包一致：
// base64(nonce[12] || ct || tag[16])，pin 16 hex，requested-at 是 Unix 秒。
func TestEncryptChatBodyRoundTrip(t *testing.T) {
	pt := []byte(`{"function":"solo_work_lite","messages":[{"role":"user","content":[{"type":"text","text":"你好"}]}],"stream":true}`)
	body, pin, at, err := EncryptChatBody(pt)
	if err != nil {
		t.Fatal(err)
	}
	if len(pin) != 16 {
		t.Errorf("pin=%q 应为 16 hex", pin)
	}
	if _, err := hex.DecodeString(pin); err != nil {
		t.Errorf("pin=%q 不是 hex: %v", pin, err)
	}
	if _, err := strconv.ParseInt(at, 10, 64); err != nil {
		t.Errorf("requested-at=%q 应为 Unix 秒: %v", at, err)
	}
	blob, err := base64.StdEncoding.DecodeString(body)
	if err != nil {
		t.Fatalf("body 不是 base64: %v", err)
	}
	if want := 12 + len(pt) + 16; len(blob) != want {
		t.Errorf("密文长度=%d want %d（12 nonce + %d 明文 + 16 tag）", len(blob), want, len(pt))
	}
	got, err := DecryptChatBody(body, pin, at)
	if err != nil {
		t.Fatalf("回解失败: %v", err)
	}
	if string(got) != string(pt) {
		t.Errorf("明文不一致: %q", got)
	}

	// 每次请求 salt/nonce 随机：两次加密的 pin 必须不同。
	_, pin2, _, _ := EncryptChatBody(pt)
	if pin2 == pin {
		t.Error("两次加密的 salt 相同（应为随机）")
	}

	// 破坏 AAD（改 requested-at）必须验签失败。
	if _, err := DecryptChatBody(body, pin, at+"0"); err == nil {
		t.Error("AAD 不匹配时应验签失败")
	}
}

// 固定 salt/nonce/ts 的黄金向量（期望值由独立 Python cryptography 算出）：
// 钉住 BASE_KEY 与算法参数（nonce 前置、tag 后置、aad=unix 秒、key[0:8]^=salt）。
func TestMasticateGoldenVector(t *testing.T) {
	salt := []byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77}
	nonce := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	ts := "1797412777"
	body, pin, at, err := masticateSeal([]byte(`{"hello":"世界"}`), salt, nonce, ts)
	if err != nil {
		t.Fatal(err)
	}
	const want = "AAECAwQFBgcICQoLbDW6zOhFb3y+2EU5Dwq+VYFhl3jTLaOIWqQ/ocXcs7Grcw=="
	if body != want {
		t.Errorf("黄金向量不符\n got=%s\nwant=%s", body, want)
	}
	if pin != "0011223344556677" || at != ts {
		t.Errorf("pin=%q at=%q", pin, at)
	}
	if !strings.HasPrefix(masticateBaseKeyHex, "6195f24ca4d430f8") {
		t.Error("BASE_KEY 被改动了")
	}
}
