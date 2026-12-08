package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// TestQueueLaneCapOmittedFromDefaultConfig —— 缺省 0 的键不落盘。
//
// queue_lane_cap 是可选新档：省略 = 不限（旧行为）。若 json tag 不带 omitempty，
// 默认配置序列化会多出一个 "queue_lane_cap": 0，老部署升级后保存一次配置就
// 凭空多键（运维 diff 噪音，且与「键缺席 = 旧行为」的发布口径不一致）。
// 这里锁住三件事：默认不写该键、默认配置回读后再序列化与原文件逐字节一致、
// 显式设置后必须写出来（omitempty 别把非零值也吞了）。
func TestQueueLaneCapOmittedFromDefaultConfig(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "config.json")
	if _, err := WriteDefault(fp); err != nil {
		t.Fatalf("WriteDefault: %v", err)
	}
	orig, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(orig, []byte(`"queue_lane_cap"`)) {
		t.Fatal("缺省 0 不该写进默认配置（json tag 缺 omitempty？）")
	}

	c, err := Load(fp)
	if err != nil {
		t.Fatalf("默认配置应能回读: %v", err)
	}
	if c.Pool.QueueLaneCap != 0 {
		t.Fatalf("缺键应为 0（不限），got %d", c.Pool.QueueLaneCap)
	}

	again := filepath.Join(dir, "config2.json")
	if err := SaveFile(again, c); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	raw2, err := os.ReadFile(again)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(orig, raw2) {
		t.Fatalf("默认配置回读再序列化后与原文件字节不一致\nwant=%s\ngot=%s", orig, raw2)
	}

	// 非零值必须照常写出来：omitempty 只吞零值。
	c.Pool.QueueLaneCap = 4
	set := filepath.Join(dir, "config3.json")
	if err := SaveFile(set, c); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	raw3, err := os.ReadFile(set)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw3, []byte(`"queue_lane_cap": 4`)) {
		t.Fatalf("显式设置 4 应写进配置，got=%s", raw3)
	}
}
