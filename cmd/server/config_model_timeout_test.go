package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// loadFrom 把 JSON 写进临时文件再走真实的 Load 路径（本仓没有内存版 ParseConfig）。
func loadFrom(t *testing.T, raw string) (*Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
		t.Fatalf("写临时配置失败: %v", err)
	}
	return Load(p)
}

// TestModelHeaderTimeoutNormalize 校验新配置项的归一与校验。
//
// 键会被 normalize 成小写并去掉首尾空格；0、负数、>3600、空键名一律拒绝——
// 宁可启动失败，也不要让运维以为配上了而实际没生效。
func TestModelHeaderTimeoutNormalize(t *testing.T) {
	c, err := loadFrom(t, `{
		"upstream": {
			"model_header_timeout_seconds": {
				"  GLM-5.3  ": 300,
				"cn:DeepSeek-V4.1-Flash": 600
			}
		}
	}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := c.Upstream.ModelHeaderTimeoutSeconds["glm-5.3"]; got != 300 {
		t.Errorf("键未归一: %v", c.Upstream.ModelHeaderTimeoutSeconds)
	}
	if got := c.Upstream.ModelHeaderTimeoutSeconds["cn:deepseek-v4.1-flash"]; got != 600 {
		t.Errorf("带域前缀的键未归一: %v", c.Upstream.ModelHeaderTimeoutSeconds)
	}
	if d := c.ModelHeaderTimeoutDurations(); d["glm-5.3"] != 300*time.Second {
		t.Errorf("durations 转换错误: %v", d)
	}
}

// TestModelHeaderTimeoutRejects 非法值必须报错，而不是静默忽略。
func TestModelHeaderTimeoutRejects(t *testing.T) {
	bad := []string{
		`{"upstream":{"model_header_timeout_seconds":{"glm-5.3":0}}}`,
		`{"upstream":{"model_header_timeout_seconds":{"glm-5.3":-1}}}`,
		`{"upstream":{"model_header_timeout_seconds":{"glm-5.3":3601}}}`,
		`{"upstream":{"model_header_timeout_seconds":{"   ":300}}}`,
	}
	for _, raw := range bad {
		if _, err := loadFrom(t, raw); err == nil {
			t.Errorf("应拒绝: %s", raw)
		}
	}
}

// TestModelHeaderTimeoutAbsentIsNoop 不配这个键时行为必须与改动前完全一致。
func TestModelHeaderTimeoutAbsentIsNoop(t *testing.T) {
	c, err := loadFrom(t, `{}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(c.Upstream.ModelHeaderTimeoutSeconds) != 0 {
		t.Errorf("缺省应为空表: %v", c.Upstream.ModelHeaderTimeoutSeconds)
	}
	if d := c.ModelHeaderTimeoutDurations(); d != nil {
		t.Errorf("缺省应返回 nil（全部回落 header_timeout_seconds），got %v", d)
	}
}

// TestMaxHeaderTimeoutSeconds Transport 兜底取「所有模型最大值」，
// 否则慢模型会在 Transport 层被先掐掉，配置等于没生效。
func TestMaxHeaderTimeoutSeconds(t *testing.T) {
	c := Default()
	c.Upstream.HeaderTimeoutSeconds = 240
	c.Upstream.ModelHeaderTimeoutSeconds = map[string]int{
		"glm-5.3": 300,
		"slow":    600,
	}
	if got := c.MaxHeaderTimeoutSeconds(); got != 600 {
		t.Errorf("MaxHeaderTimeoutSeconds=%d want 600", got)
	}

	// 空表时回落 header_timeout_seconds
	c.Upstream.ModelHeaderTimeoutSeconds = nil
	if got := c.MaxHeaderTimeoutSeconds(); got != 240 {
		t.Errorf("空表应回落 header=%d, got %d", 240, got)
	}
}
