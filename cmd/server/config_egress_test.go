package main

// config_egress_test.go 方案 E 的发布门槛：
//
//   - 键缺席 / enabled=false / edges 为空 = 完全旧行为（单出口轮转）；
//   - 写错的边（未知地区、空 from/to）必须让加载失败——静默丢掉边等于
//     「以为回退开着，其实永远不生效」，比启动报错危险得多；
//   - catalog_ttl / total_budget 是时长字符串，坏值要报错，不能静默变 0。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"traework2api/internal/upstream"
)

func writeCfg(t *testing.T, body string) string {
	t.Helper()
	fp := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(fp, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return fp
}

func TestEgressDefaultOff(t *testing.T) {
	if Default().Egress.Enabled {
		t.Fatal("Default() 里 egress.enabled 必须为 false（发布门槛）")
	}
	c, err := Load(writeCfg(t, `{"pool":{"idle_weight_max":3}}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Egress.Enabled || len(c.Egress.Edges) != 0 {
		t.Fatalf("键缺席时应关闭且空图，got %+v", c.Egress)
	}
	// 策略缺省值仍在（开启后不必再补一堆字段），但不等于启用。
	if c.EgressCatalogTTL <= 0 || c.EgressTotalBudget <= 0 || c.Egress.MaxHops <= 0 {
		t.Fatalf("缺省策略值缺失: ttl=%v budget=%v hops=%d",
			c.EgressCatalogTTL, c.EgressTotalBudget, c.Egress.MaxHops)
	}
}

func TestEgressEnabledParsesGraph(t *testing.T) {
	c, err := Load(writeCfg(t, `{
	  "egress": {
	    "enabled": true,
	    "catalog_ttl": "30m",
	    "max_hops": 1,
	    "max_steps": 1,
	    "total_budget": "3s",
	    "edges": [{"from":"cn","to":"intl","order":1}],
	    "mappings": [{"from_realm":"cn","model":"qwen3.8-max","to_realm":"intl","to_model":"qwen3.8"}]
	  }
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Egress.Enabled || len(c.Egress.Edges) != 1 || len(c.Egress.Mappings) != 1 {
		t.Fatalf("配置未解析: %+v", c.Egress)
	}
	if c.EgressCatalogTTL.String() != "30m0s" || c.EgressTotalBudget.String() != "3s" {
		t.Fatalf("时长解析错: ttl=%v budget=%v", c.EgressCatalogTTL, c.EgressTotalBudget)
	}
}

func TestEgressRejectsBadGraph(t *testing.T) {
	cases := map[string]string{
		"未知地区":   `{"egress":{"enabled":true,"edges":[{"from":"cn","to":"mars"}]}}`,
		"空 from": `{"egress":{"enabled":true,"edges":[{"from":"","to":"intl"}]}}`,
		"坏 ttl":  `{"egress":{"enabled":true,"catalog_ttl":"1 hour"}}`,
		"坏预算":    `{"egress":{"enabled":true,"total_budget":"soon"}}`,
		"重复映射":   `{"egress":{"enabled":true,"mappings":[{"from_realm":"cn","model":"m","to_realm":"intl"},{"from_realm":"cn","model":"M","to_realm":"cn"}]}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeCfg(t, body)); err == nil {
				t.Fatal("非法配置必须报错（fail fast），不能静默降级")
			}
		})
	}
}

// egress 是热项：改图/策略不应要求重启（不进 RestartFields）。
func TestEgressIsHot(t *testing.T) {
	bound, _ := Load(writeCfg(t, `{"egress":{"enabled":true,"edges":[{"from":"cn","to":"intl"}]}}`))
	next, _ := Load(writeCfg(t, `{"egress":{"enabled":false,"edges":[{"from":"intl","to":"cn"}]}}`))
	if got := RestartFields(bound, next); len(got) != 0 {
		t.Fatalf("egress 改动应热生效，却报了重启字段 %v", got)
	}
}

// 代理 URL 的密码不能出现在配置校验错误里——它会进启动日志和面板保存响应。
func TestEgressProxyErrorsRedactPassword(t *testing.T) {
	const secret = "s3cr3t-do-not-log"
	cases := []string{
		fmt.Sprintf(`{"egress":{"proxies":["https://alice:%s@10.0.0.1:8080"]}}`, secret),
		fmt.Sprintf(`{"egress":{"proxies":["gopher://alice:%s@10.0.0.1:8080"]}}`, secret),
		fmt.Sprintf(`{"egress":{"proxies":["http://alice:%s@10.0.0.1:8080","http://bob:%s@10.0.0.1:8080"]}}`, secret, secret),
		fmt.Sprintf(`{"egress":{"proxies":["http://alice:%s@10.0.0.1:badport"]}}`, secret),
	}
	for _, body := range cases {
		_, err := Load(writeCfg(t, body))
		if err == nil {
			t.Fatalf("非法代理配置必须报错：%s", body)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("错误信息泄露了代理密码：%v", err)
		}
		// 脱敏口径是「保留用户名、抹掉密码」——用户名本身不是秘密。
		if strings.Contains(err.Error(), "alice:"+secret) || strings.Contains(err.Error(), "bob:"+secret) {
			t.Fatalf("错误信息回显了 user:pass 原文：%v", err)
		}
	}
}

// url.Parse 的错误文本自带原始 URL；SetEgress 不能把它 %w 出去。
func TestSetEgressParseErrorHidesRawURL(t *testing.T) {
	const secret = "s3cr3t-do-not-log"
	raw := "http://alice:" + secret + "@10.0.0.1:badport"
	err := upstream.SetEgress([]string{raw})
	if err == nil {
		t.Fatal("坏 URL 必须报错")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), raw) {
		t.Fatalf("SetEgress 错误泄露原始 URL：%v", err)
	}
	t.Cleanup(func() { _ = upstream.SetEgress(nil) })
}
