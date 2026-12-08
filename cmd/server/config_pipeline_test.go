package main

import (
	"os"
	"path/filepath"
	"testing"
)

// 方案 C 发布门槛：selection_pipeline 缺省关闭，键缺席 = 完全旧抽签。
func TestSelectionPipelineDefaultOff(t *testing.T) {
	if Default().Pool.SelectionPipeline {
		t.Fatal("Default() 里 selection_pipeline 必须为 false（发布门槛）")
	}
	// 老配置文件（没有这个键）→ 仍是 false。
	fp := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(fp, []byte(`{"pool":{"idle_weight_max":3}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(fp)
	if err != nil {
		t.Fatal(err)
	}
	if c.Pool.SelectionPipeline {
		t.Fatal("键缺席时应保持 false")
	}
	// 显式 true 才启用。
	if err := os.WriteFile(fp, []byte(`{"pool":{"selection_pipeline":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = Load(fp)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Pool.SelectionPipeline {
		t.Fatal("显式 true 应启用")
	}
}
