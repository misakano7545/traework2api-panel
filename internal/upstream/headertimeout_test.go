package upstream

import (
	"testing"
	"time"
)

// TestHeaderTimeoutFor 锁死按模型的首字节超时查表语义。
//
// Transport 的 ResponseHeaderTimeout 只作为「所有模型最大值」兜底，真正的裁决在
// 请求级定时器 → 全部走这里取值。键归一化（大小写、realm 前缀）一旦漏掉，配置就
// 静默不生效：用户看不到报错，只看到「配了也没用」。
func TestHeaderTimeoutFor(t *testing.T) {
	c := &Client{}
	c.SetHeaderPolicy(300*time.Second, map[string]time.Duration{
		"glm-5.3":                300 * time.Second,
		"deepseek-v4.1-flash":    600 * time.Second,
		"cn:glm-5.3-flash":       240 * time.Second,
		"global:Doubao-Seed-2.1": 480 * time.Second,
		"ignored-zero":           0,
		"ignored-negative":       -5 * time.Second,
	})

	cases := []struct {
		model string
		want  time.Duration
	}{
		{"glm-5.3", 300 * time.Second},
		{"GLM-5.3", 300 * time.Second},                // 大小写不敏感
		{"cn:glm-5.3", 300 * time.Second},             // realm 前缀被剥掉
		{"cn:glm-5.3-flash", 240 * time.Second},       // 精确到域的键
		{"global:doubao-seed-2.1", 480 * time.Second}, // 域 + 大小写同时归一
		{"unknown-model", 300 * time.Second},          // 未命中回落默认值
		{"ignored-zero", 300 * time.Second},           // <=0 的配置项被丢弃
	}
	for _, c2 := range cases {
		if got := c.HeaderTimeoutFor(c2.model); got != c2.want {
			t.Errorf("HeaderTimeoutFor(%q)=%v want %v", c2.model, got, c2.want)
		}
	}
}

// TestHeaderTimeoutForFallback 未注入任何策略时必须给正兜底。
//
// 请求路径用 time.AfterFunc，传 0 会立刻触发——那会把每个请求都判成首字节超时。
func TestHeaderTimeoutForFallback(t *testing.T) {
	c := &Client{}
	if got := c.HeaderTimeoutFor("anything"); got <= 0 {
		t.Fatalf("兜底必须为正, got %v", got)
	}
}

// TestNormalizeModelKey 单独验证归一化规则（配置面与查表面必须同口径）。
func TestNormalizeModelKey(t *testing.T) {
	cases := map[string]string{
		"GLM-5.3-Flash":      "glm-5.3-flash",
		"  cn:glm-5.3  ":     "glm-5.3",
		"intl:DeepSeek-V4":   "deepseek-v4",
		"global:DeepSeek-V4": "deepseek-v4",
		"":                   "",
	}
	for in, want := range cases {
		if got := normalizeModelKey(in); got != want {
			t.Errorf("normalizeModelKey(%q)=%q want %q", in, got, want)
		}
	}
}
