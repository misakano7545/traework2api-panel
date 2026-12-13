package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
	"traework2api/internal/upstream"
)

// 添加账号（网页登录）时生成的 SOLO 设备号必须在合法域内：
// 十进制 <= 2^52-2。旧实现 randHex(16) 产出 32hex，上游一律回 4011。
func TestLoginStartGeneratesLegalSoloDeviceID(t *testing.T) {
	p := New(Config{Pool: pool.New(""), APIKey: "k"})
	for i := 0; i < 20; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/panel/api/login/start", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer k")
		p.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("start %d: %s", rec.Code, rec.Body)
		}
		var start struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &start); err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(start.URL)
		if err != nil {
			t.Fatal(err)
		}
		dev := u.Query().Get("device_id")
		if !auth.LegalSoloDeviceID(dev) {
			t.Fatalf("device_id=%q 不在合法域（第 %d 次）", dev, i)
		}
		if got := u.Query().Get("x_device_id"); got != dev {
			t.Fatalf("x_device_id=%q 与 device_id=%q 不一致", got, dev)
		}
	}
}

// 导入完整凭证时，原本合法的 machineId/deviceId 必须原样沿用（等于复用官方客户端
// 身份）；旧实现会丢弃它们、改成随机 32hex，导入完就是 4011。
func TestAccountImportKeepsLegalDeviceID(t *testing.T) {
	const uid = "1052649120869927"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/ExchangeToken"):
			w.Write([]byte(`{"Result":{"Token":"at-new","RefreshToken":"rt-new","TokenExpireAt":1786805537000}}`))
		case strings.HasSuffix(r.URL.Path, "/GetUserInfo"):
			w.Write([]byte(`{"Result":{"UserID":"` + uid + `","ScreenName":"nick","EnterpriseID":"ent"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	up := upstream.New()
	up.HTTP = srv.Client()
	up.OAuthHost = srv.URL
	dir := t.TempDir()
	p := New(Config{Pool: pool.New(""), Upstream: up, AuthDir: dir, APIKey: "k", Logs: NewRing(20)})

	const wantDevice = "1096699235599451"
	const wantMachine = "4328802a540b7825916e21b44bf10b22"
	cred := `{"account":{"uid":"` + uid + `","nickname":"nick"},` +
		`"auth":{"accessToken":"at-old","refreshToken":"rt-old","expiresAt":1786805537,` +
		`"uid":"` + uid + `","nickname":"nick","deviceId":"` + wantDevice + `",` +
		`"machineId":"` + wantMachine + `","apiHost":"https://api.trae.cn"}}`

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/panel/api/accounts/import", strings.NewReader(cred))
	req.Header.Set("Authorization", "Bearer k")
	p.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("import %d: %s", rec.Code, rec.Body)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "trae-"+uid+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Auth struct {
			DeviceID  string `json:"deviceId"`
			MachineID string `json:"machineId"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Auth.DeviceID != wantDevice {
		t.Fatalf("deviceId=%q, want %q（导入必须保留合法设备号）", got.Auth.DeviceID, wantDevice)
	}
	if got.Auth.MachineID != wantMachine {
		t.Fatalf("machineId=%q, want %q", got.Auth.MachineID, wantMachine)
	}
}
