package upstream

import (
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

var ipRe = regexp.MustCompile(`\b(\d{1,3}(?:\.\d{1,3}){3})\b`)

// TestEgressLive 用真实出口验证「分片按账号粘性 + 隧道上做 utls 握手」。
//
// 需要本机 rotator 在跑（D:\Documents\Code\2api\rotator，7940-7979），默认跳过：
//
//	EGRESS_TEST=1 EGRESS_POOL=http://127.0.0.1:7940,http://127.0.0.1:7943 \
//	  go test ./internal/upstream -run TestEgressLive -v
//
// 断言：
//  1. 不同账号 → 不同出口 IP（分片生效）；
//  2. 同一账号两次 → 同一 IP（粘性生效，不会自己抖）；
//  3. 直连基线只记录不判定 —— 回显站本身可能拒绝本档 TLS 指纹。
//
// 回显站可用 EGRESS_URL 换（默认 ifconfig.me，纯文本）。
func TestEgressLive(t *testing.T) {
	if os.Getenv("EGRESS_TEST") != "1" {
		t.Skip("设置 EGRESS_TEST=1 且本机 rotator 在跑时才执行")
	}
	pool := strings.Split(os.Getenv("EGRESS_POOL"), ",")
	if len(pool) == 0 || strings.TrimSpace(pool[0]) == "" {
		t.Fatalf("EGRESS_POOL 至少要一个出口，当前 %q", os.Getenv("EGRESS_POOL"))
	}
	url := os.Getenv("EGRESS_URL")
	if url == "" {
		url = "https://ifconfig.me/ip"
	}
	hc := &http.Client{
		Timeout:   20 * time.Second,
		Transport: newWireTransport(&http.Transport{MaxIdleConns: 8, MaxIdleConnsPerHost: 4}),
	}
	fetch := func(token string) (string, error) {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := hc.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		m := ipRe.FindStringSubmatch(string(body))
		if m == nil {
			return "", nil
		}
		return m[1], nil
	}

	// 直连基线：清空出口后再打一发，只记录。
	if err := SetEgress(nil); err != nil {
		t.Fatalf("清空 egress: %v", err)
	}
	baseIP, baseErr := fetch("baseline")
	if baseErr != nil {
		t.Logf("直连基线失败（仅记录，不判定）: %v", baseErr)
	} else {
		t.Logf("直连基线出口: %q", baseIP)
	}

	if err := SetEgress(pool); err != nil {
		t.Fatalf("SetEgress: %v", err)
	}
	defer SetEgress(nil) //nolint:errcheck

	a1, err := fetch("account-A")
	if err != nil {
		t.Fatalf("账号 A 第一次失败: %v", err)
	}
	a2, err := fetch("account-A")
	if err != nil {
		t.Fatalf("账号 A 第二次失败: %v", err)
	}
	b1, err := fetch("account-B")
	if err != nil {
		t.Fatalf("账号 B 失败: %v", err)
	}
	t.Logf("A=%q A'=%q B=%q（池 %d 个出口）", a1, a2, b1, len(pool))

	if a1 == "" || b1 == "" {
		t.Fatalf("没取到出口 IP，回显站返回不可解析（换 EGRESS_URL 再试）")
	}
	if a1 != a2 {
		t.Errorf("同一账号两次出口不一致：%s vs %s —— 粘性失效", a1, a2)
	}
	if len(pool) > 1 && a1 == b1 {
		t.Errorf("两个账号共用出口 %s —— 分片没起作用", a1)
	}
	if baseIP != "" && a1 == baseIP {
		t.Errorf("走出口池后 IP 仍是直连的 %s —— 隧道没生效", a1)
	}
}
