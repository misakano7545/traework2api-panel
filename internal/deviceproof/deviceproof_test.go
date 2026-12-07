package deviceproof

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"strings"
	"testing"
	"time"
)

// pepper 表完整性：WOE^VOE 前六字节必须等于参考实现单元测试里写死的期望值。
// 这条能抓住「表抄错/顺序错」这类最难人工发现的问题。
func TestPepperHeadMatchesReference(t *testing.T) {
	want := []byte{77, 212, 194, 230, 184, 49}
	got := tcPepper(false)
	for i, b := range want {
		if got[i] != b {
			t.Fatalf("AES pepper 第 %d 字节 = %d，期望 %d", i, got[i], b)
		}
	}
}

// 自己封一个 tc 信封再解开：这是唯一能在没有真实客户端数据时自证
// 「派生 → AES-CBC → PKCS7 → SHA512 校验」整链正确的方式。
func sealTC(t *testing.T, plain []byte, privateMode bool) string {
	t.Helper()
	random := make([]byte, tcRandomLen)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	key, iv := deriveKeys(random, tcPepper(privateMode))
	sum := sha512.Sum512(plain)
	buf := append(append([]byte{}, sum[:]...), plain...)
	// PKCS7 填充
	pad := aes.BlockSize - len(buf)%aes.BlockSize
	for i := 0; i < pad; i++ {
		buf = append(buf, byte(pad))
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	ct := make([]byte, len(buf))
	cipher.NewCBCEncrypter(blk, iv).CryptBlocks(ct, buf)
	env := append(append(append([]byte{}, tcMagic[:]...), random...), ct...)
	return base64.StdEncoding.EncodeToString(env)
}

func TestTCDecryptRoundTrip(t *testing.T) {
	plain := []byte(`{"privateKey":"-----BEGIN PRIVATE KEY-----\nxx\n-----END PRIVATE KEY-----","deviceId":"123456789012345"}`)
	for _, priv := range []bool{false, true} {
		env := sealTC(t, plain, priv)
		got, err := TCDecrypt(env, priv)
		if err != nil {
			t.Fatalf("privateMode=%v 解密失败: %v", priv, err)
		}
		if string(got) != string(plain) {
			t.Fatalf("privateMode=%v 明文不一致:\n got=%s\nwant=%s", priv, got, plain)
		}
	}
}

// 反例：magic 不对必须拒（否则会把别的东西当凭据解，静默产出垃圾私钥）。
func TestTCDecryptRejectsBadMagic(t *testing.T) {
	env := base64.StdEncoding.EncodeToString(make([]byte, 64))
	if _, err := TCDecrypt(env, false); err == nil {
		t.Fatal("magic 不匹配应当报错")
	}
}

// 反例：篡改密文必须被 SHA512 完整性校验抓住，而不是解出一段乱码当成功。
func TestTCDecryptDetectsTamper(t *testing.T) {
	env := sealTC(t, []byte("hello world"), false)
	raw, _ := base64.StdEncoding.DecodeString(env)
	raw[len(raw)-1] ^= 0xff
	if _, err := TCDecrypt(base64.StdEncoding.EncodeToString(raw), false); err == nil {
		t.Fatal("篡改后应当校验失败")
	}
}

func newTestCred(t *testing.T) *Credential {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	return &Credential{DeviceID: "123456789012345", MachineID: "abc", PrivateKey: pemStr}
}

// 签名原文格式：六段、POST 字面量、ts 是十进制。
func TestProofMessageShape(t *testing.T) {
	got := ProofMessage("/cloudide/api/v3/trae/oauth/ExchangeToken", "cid", "code", 1700000000, "n1")
	want := "POST\n/cloudide/api/v3/trae/oauth/ExchangeToken\ncid\ncode\n1700000000\nn1"
	if got != want {
		t.Fatalf("签名原文格式错:\n got=%q\nwant=%q", got, want)
	}
}

// P1363 签名必须是 64 字节（DER 是 70~72，实测被拒 20405）。
// 这条断言能防止将来有人「顺手」换成 ecdsa.SignASN1。
func TestSignProducesP1363AndVerifies(t *testing.T) {
	cred := newTestCred(t)
	proof, err := Sign(cred, "/p", "cid", "code", time.Unix(1700000000, 0))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(proof.Signature)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 64 {
		t.Fatalf("P1363 签名必须 64 字节，实际 %d（若变长说明退回了 DER）", len(raw))
	}
	if proof.Timestamp != 1700000000 {
		t.Fatalf("Timestamp 应为给定时刻，实际 %d", proof.Timestamp)
	}
	if len(proof.Nonce) != 64 {
		t.Fatalf("nonce 应为 32 字节 hex（64 字符），实际 %d", len(proof.Nonce))
	}
	if err := Verify(cred, "/p", "cid", "code", proof); err != nil {
		t.Fatalf("自签自验应通过: %v", err)
	}
	// 换一个 path 必须验不过：证明签名确实覆盖了 path，不是签了个常量。
	if err := Verify(cred, "/other", "cid", "code", proof); err == nil {
		t.Fatal("path 变了还验得过，说明签名原文没生效")
	}
}

// 私钥与设备号不匹配是 20403 的成因之一，Sign 至少要能识别曲线不对。
func TestSignRejectsWrongCurve(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	cred := &Credential{PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))}
	if _, err := Sign(cred, "/p", "c", "a", time.Now()); err == nil {
		t.Fatal("P-384 私钥应被拒（上游只认 P-256）")
	}
}

// 手工粘贴 SEC1 格式（EC PRIVATE KEY）也要能解析——用户从别处导出的常见形态。
func TestParseSEC1PrivateKey(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Skip("当前 Go 不支持 SEC1 导出")
	}
	pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))
	if _, err := ParsePrivateKey(pemStr); err != nil {
		t.Fatalf("SEC1 PEM 应可解析: %v", err)
	}
	if !strings.Contains(pemStr, "EC PRIVATE KEY") {
		t.Fatal("测试自身构造错误")
	}
}
