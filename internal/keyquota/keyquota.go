// Package keyquota 按网关密钥记日请求量，实现「Key 级每日配额」。
//
// 为什么单独成包、且**不复用 internal/usage**：
//   - usage 的桶键是 (时间片, 账号, 模型)，加一维 Key 会让 Snapshot 的
//     ByAccount/ByModel/Totals 三条聚合路径要么重复计数、要么各自去重，
//     是所有改法里最容易出错的一处（审查时点出的最高风险项）。
//   - 配额只需要两件事：今天用了多少、上限多少。用一个 (日, key) 的扁平计数
//     就够，且天然不会有聚合歧义。
//
// 语义与 pool 的单号日上限一致：
//   - **预占**：放行的那一刻就 +1，不等请求结束。并发涌入时若等结果再记，
//     多个请求会各自看到「还没到上限」而一起越过去。
//   - **失败也计入**：限制的是打上游的次数，不是成功回复数。
//   - 跨日按**本地日历日**清零，与 usage 的 dayLayout 同一口径（用户直觉的本地日）。
package keyquota

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// dayLayout 与 usage.Recorder 的日桶格式一致（本地日历日）。
const dayLayout = "2006-01-02"

// Key 一条网关密钥及其配额。Name 是给人看的标识，也是计数键。
type Key struct {
	Name          string `json:"name"`
	Secret        string `json:"key"`
	DailyRequests int64  `json:"daily_requests"` // 0 = 不限
}

// state 落盘结构。
type state struct {
	Day  string           `json:"day"`
	Used map[string]int64 `json:"used"`
}

// Counter 是 (日, Key) 维度的日用计数器。
type Counter struct {
	mu sync.Mutex
	fp string // 空 = 不落盘（测试/未启用）
	st state
}

// New 构建计数器；fp 非空时加载旧状态（读不出来就当作空，不阻断启动：
// 配额是软性治理，坏文件不该让网关起不来）。
func New(fp string) *Counter {
	c := &Counter{fp: fp}
	if fp != "" {
		if raw, err := os.ReadFile(fp); err == nil {
			var s state
			if json.Unmarshal(raw, &s) == nil {
				c.st = s
			}
		}
	}
	return c
}

// Allow 判断该 Key 今天是否还能放行**一次**，放行则同时占用额度。
// name 为空时用 "-" 作为计数键（保持行为可预期，而不是静默不计数）。
//
// 返回值 (放行, 已用, 上限)。上限为 0 表示不限，恒放行。
func (c *Counter) Allow(name string, now time.Time, cap int64) (bool, int64, int64) {
	if c == nil {
		return true, 0, 0
	}
	if name == "" {
		name = "-"
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	d := now.Format(dayLayout)
	if c.st.Day != d {
		// 跨日清零：以**日键变化**为准，而不是定时任务。某天没人调也不会
		// 留着旧计数把第二天锁死。
		c.st.Day = d
		c.st.Used = map[string]int64{}
	}
	if c.st.Used == nil {
		c.st.Used = map[string]int64{}
	}
	used := c.st.Used[name]
	if cap > 0 && used >= cap {
		return false, used, cap
	}
	c.st.Used[name] = used + 1
	c.saveLocked()
	return true, used + 1, cap
}

// Snapshot 当前各 Key 的当日用量（面板展示用，只读不改）。
func (c *Counter) Snapshot(now time.Time) map[string]int64 {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.st.Day != now.Format(dayLayout) {
		return map[string]int64{} // 跨日了，旧数据不再有意义
	}
	out := make(map[string]int64, len(c.st.Used))
	for k, v := range c.st.Used {
		out[k] = v
	}
	return out
}

// Save 立即落盘（测试用；正常路径由 Allow 内部自行落盘）。
func (c *Counter) Save() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.saveLocked()
}

// Used 该 Key 今天的已用次数（跨日或未知返回 0）。
func (c *Counter) Used(name string, now time.Time) int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.st.Day != now.Format(dayLayout) {
		return 0
	}
	return c.st.Used[name]
}

// saveLocked 原子落盘（写临时文件 + rename，避免读到半截 JSON）。
// 失败只忽略：配额计数丢了最多是多放行几次，不该让请求失败。
func (c *Counter) saveLocked() {
	if c.fp == "" {
		return
	}
	raw, err := json.Marshal(c.st)
	if err != nil {
		return
	}
	if dir := filepath.Dir(c.fp); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return
		}
	}
	tmp := c.fp + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, c.fp)
}