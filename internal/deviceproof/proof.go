package deviceproof

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"time"
)

// Proof 是换票请求里要带的设备证明字段。
//
// 字段名必须是 PascalCase（Signature/Timestamp/Nonce）——小写会被服务端 schema 拒；
// Timestamp 必须是 **JSON int**，写成字符串同样被拒（2026-09-16 真机实测）。
type Proof struct {
	Signature string `json:"Signature"`
	Timestamp int64  `json:"Timestamp"`
	Nonce     string `json:"Nonce"`
}

// Credential 一台「设备」的完整身份：deviceId + machineId + EC P-256 私钥 PEM。
//
// deviceId/machineId 与 storage.json 里那份必须一致：20403 就是「票不是这份设备资料
// 签发的」，换了设备号而私钥不换会直接撞它。
type Credential struct {
	DeviceID   string `json:"device_id"`
	MachineID  string `json:"machine_id"`
	PrivateKey string `json:"private_key"` // PKCS#8 PEM
	SourceApp  string `json:"source_app,omitempty"`
}

// ProofMessage 签名原文：六段用 \n 连接。
//
// 注意是 **POST 字面量**，不是实际方法名变量——客户端把方法写死在原文里。
func ProofMessage(path, clientID, authCode string, ts int64, nonce string) string {
	return fmt.Sprintf("POST\n%s\n%s\n%s\n%d\n%s", path, clientID, authCode, ts, nonce)
}

// ParsePrivateKey 接受 PKCS#8 PEM（客户端存的形态）或 SEC1 EC PEM（手工粘贴的常见形态）。
func ParsePrivateKey(pemStr string) (*ecdsa.PrivateKey, error) {
	blk, _ := pem.Decode([]byte(pemStr))
	if blk == nil {
		return nil, errors.New("私钥 PEM 解析失败")
	}
	if k, err := x509.ParsePKCS8PrivateKey(blk.Bytes); err == nil {
		ek, ok := k.(*ecdsa.PrivateKey)
		if !ok {
			return nil, errors.New("私钥不是 ECDSA")
		}
		return ek, nil
	}
	return x509.ParseECPrivateKey(blk.Bytes)
}

// Sign 生成 DeviceProof。
//
// 编码用 **P1363（r||s 固定 64 字节）**：WebCrypto 的标准输出，实测被接受；
// DER（ASN.1 SEQUENCE，约 70~72 字节）实测被拒 20405。
// Go 的 ecdsa.Sign（非 ASN.1 版）正好给 r/s 两个 big.Int，拼起来就是 P1363。
func Sign(cred *Credential, path, clientID, authCode string, now time.Time) (*Proof, error) {
	key, err := ParsePrivateKey(cred.PrivateKey)
	if err != nil {
		return nil, err
	}
	if key.Curve != elliptic.P256() {
		return nil, fmt.Errorf("私钥曲线必须是 P-256，实际 %s", key.Curve.Params().Name)
	}
	nonce, err := randomHex(32)
	if err != nil {
		return nil, fmt.Errorf("nonce 生成失败: %w", err)
	}
	ts := now.Unix()
	msg := ProofMessage(path, clientID, authCode, ts, nonce)
	digest := sha256.Sum256([]byte(msg))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return nil, err
	}
	sig := make([]byte, 64) // P1363：r 32B || s 32B，左补零到定长
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return &Proof{
		Signature: base64.StdEncoding.EncodeToString(sig),
		Timestamp: ts,
		Nonce:     nonce,
	}, nil
}

// Verify 用私钥推导出的公钥验签。只给测试/自检用，线上路径不跑。
func Verify(cred *Credential, path, clientID, authCode string, p *Proof) error {
	key, err := ParsePrivateKey(cred.PrivateKey)
	if err != nil {
		return err
	}
	raw, err := base64.StdEncoding.DecodeString(p.Signature)
	if err != nil {
		return err
	}
	if len(raw) != 64 {
		return fmt.Errorf("P1363 签名应为 64 字节，实际 %d", len(raw))
	}
	r := new(big.Int).SetBytes(raw[:32])
	s := new(big.Int).SetBytes(raw[32:])
	msg := ProofMessage(path, clientID, authCode, p.Timestamp, p.Nonce)
	digest := sha256.Sum256([]byte(msg))
	if !ecdsa.Verify(&key.PublicKey, digest[:], r, s) {
		return errors.New("签名校验失败")
	}
	return nil
}

// MarshalProof 把 Proof 作为整体 JSON 片段嵌入请求体（换票 body 里加一个 DeviceProof 字段）。
func MarshalProof(p *Proof) (json.RawMessage, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(b), nil
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	const hexdigits = "0123456789abcdef"
	out := make([]byte, n*2)
	for i, b := range buf {
		out[i*2] = hexdigits[b>>4]
		out[i*2+1] = hexdigits[b&0x0f]
	}
	return string(out), nil
}
