package upstream

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"

	"traework2api/internal/auth"
	"traework2api/internal/deviceproof"
)

// 生成一把测试用 EC P-256 私钥 PEM（PKCS#8）。
func genTestKeyPEM(t *testing.T) string {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// 有私钥时先打 v3：请求体必须带 DeviceProof 与 DeviceID，且签名能验过。
func TestRefreshPrefersV3WhenKeyPresent(t *testing.T) {
	keyPEM := genTestKeyPEM(t)
	var sawV3, sawLegacy bool
	var v3Body map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case EpExchangeV3:
			sawV3 = true
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			v3Body = b
			if r.Header.Get("x-cloudide-token") == "" {
				// 头必须存在（可以为空串）；缺失就是 20403
			}
			_, _ = w.Write([]byte(`{"Result":{"Token":"new-at","TokenExpireAt":9999999999000,"RefreshToken":"new-rt"}}`))
		case EpExchange:
			sawLegacy = true
			_, _ = w.Write([]byte(`{"Result":{"Token":"legacy-at"}}`))
		}
	}))
	defer srv.Close()

	c := &Client{ClientID: "ono9krqynydwx5", HTTP: srv.Client()}
	a := &auth.Auth{RefreshToken: "old-rt", ApiHost: srv.URL, DeviceID: "1501272580037859",
		DevicePrivateKeyPEM: keyPEM}

	if err := c.refreshLocked(a); err != nil {
		t.Fatal(err)
	}
	if !sawV3 || sawLegacy {
		t.Fatalf("应只走 v3：v3=%v legacy=%v", sawV3, sawLegacy)
	}
	if v3Body["DeviceID"] != "1501272580037859" || v3Body["PlatformCode"] != PlatformCode {
		t.Fatalf("请求体缺字段: %v", v3Body)
	}
	// 签名必须能被公钥验过（ProofMessage 的第四段是 RefreshToken）
	cred := &deviceproof.Credential{DeviceID: "1501272580037859", PrivateKey: keyPEM}
	raw, _ := json.Marshal(v3Body["DeviceProof"])
	var p deviceproof.Proof
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("DeviceProof 结构不对: %v", err)
	}
	if err := deviceproof.Verify(cred, EpExchangeV3, "ono9krqynydwx5", "old-rt", &p); err != nil {
		t.Fatalf("签名验不过: %v", err)
	}
	if a.AccessToken != "new-at" || a.RefreshToken != "new-rt" {
		t.Fatalf("换票结果没写回: at=%s rt=%s", a.AccessToken, a.RefreshToken)
	}
}

// 没有私钥时退回旧端点（向后兼容：老账号没有设备凭证）。
func TestRefreshFallsBackToLegacyWithoutKey(t *testing.T) {
	var sawV3, sawLegacy bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == EpExchangeV3 {
			sawV3 = true
		} else if r.URL.Path == EpExchange {
			sawLegacy = true
		}
		_, _ = w.Write([]byte(`{"Result":{"Token":"at-legacy"}}`))
	}))
	defer srv.Close()

	c := &Client{ClientID: "x", HTTP: srv.Client()}
	a := &auth.Auth{RefreshToken: "rt", ApiHost: srv.URL}
	if err := c.refreshLocked(a); err != nil {
		t.Fatal(err)
	}
	if sawV3 || !sawLegacy {
		t.Fatalf("无私钥必须只走旧端点：v3=%v legacy=%v", sawV3, sawLegacy)
	}
}

// v3 失败（上游不认签名）→ 必须再试旧端点，不能直接放弃。
func TestRefreshFallsBackWhenV3Rejected(t *testing.T) {
	keyPEM := genTestKeyPEM(t)
	var sawLegacy bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == EpExchangeV3 {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"code":20405,"msg":"device proof invalid"}`))
			return
		}
		sawLegacy = true
		_, _ = w.Write([]byte(`{"Result":{"Token":"at-legacy"}}`))
	}))
	defer srv.Close()

	c := &Client{ClientID: "x", HTTP: srv.Client()}
	a := &auth.Auth{RefreshToken: "rt", ApiHost: srv.URL, DeviceID: "d", DevicePrivateKeyPEM: keyPEM}
	if err := c.refreshLocked(a); err != nil {
		t.Fatal(err)
	}
	if !sawLegacy {
		t.Fatal("v3 被拒后必须回退旧端点")
	}
	if a.AccessToken != "at-legacy" {
		t.Fatalf("应拿到旧端点的票，实际 %q", a.AccessToken)
	}
}
