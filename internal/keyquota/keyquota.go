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
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// dayLayout 与 usage.Recorder 的日桶格式一致（本地日历日）。
const dayLayout = "2006-01-02"

// Key 一条网关密钥及其配额。Name 是给人看的标识，也是计数键。
type Key struct {
	Name   string `json:"name"`
	Secret string `json:"key"`
	// DailyRequests 日配额：**绝对次数或百分比**（2026-12-04 增加百分比）。
	//
	//	"daily_requests": 2000    绝对次数
	//	"daily_requests": "30%"   占 key_quota_total_daily 的 30%
	//	省略 / 0                  不限
	//
	// 为什么要百分比形态：总量调大调小时，绝对数得逐个改，容易漏改出一把
	// 超额的 key；写百分比则跟着总量自动缩放。
	DailyRequests Quota `json:"daily_requests"`
}

// Quota 日配额的两种表达（绝对次数 / 百分比），二选一。
//
// 反序列化同时接受数字与带 % 的字符串，让手写 config.json 两种写法都能直接用。
type Quota struct {
	Abs int64   // 绝对次数
	Pct float64 // 百分比 0-100（>0 时优先于 Abs）
	Set bool    // 显式配置过（区分「写了 0」与「没写」）
}

// UnmarshalJSON 接受 2000 / "2000" / "30%" / null。
func (q *Quota) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		return nil
	}
	if s[0] == '"' {
		var str string
		if err := json.Unmarshal(b, &str); err != nil {
			return err
		}
		str = strings.TrimSpace(str)
		if str == "" {
			return nil
		}
		if strings.HasSuffix(str, "%") {
			v, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(str, "%")), 64)
			if err != nil {
				return fmt.Errorf("daily_requests %q: %w", str, err)
			}
			// 0-100 之外一律拒绝：>100 会让单 key 额度超过总量，<0 没意义。
			// 宁可启动报错，也不要静默算出一个奇怪的上限。
			if v < 0 || v > 100 {
				return fmt.Errorf("daily_requests 百分比须在 0-100 之间: %q", str)
			}
			q.Pct, q.Abs, q.Set = v, 0, true
			return nil
		}
		v, err := strconv.ParseInt(str, 10, 64)
		if err != nil {
			return fmt.Errorf("daily_requests %q: 既不是数字也不是百分比", str)
		}
		q.Abs, q.Pct, q.Set = v, 0, true
		return nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("daily_requests %s: %w", s, err)
	}
	if f < 0 {
		return fmt.Errorf("daily_requests 不能为负: %s", s)
	}
	q.Abs, q.Pct, q.Set = int64(f), 0, true
	return nil
}

// MarshalJSON 按原形态写回：百分比写 "30%"，否则写数字。
func (q Quota) MarshalJSON() ([]byte, error) {
	if !q.Set {
		return []byte("0"), nil
	}
	if q.Pct > 0 {
		return json.Marshal(fmt.Sprintf("%g%%", q.Pct))
	}
	return json.Marshal(q.Abs)
}

// Resolve 把配额口径解析成**绝对次数**。
//
// total <= 0（没配总量）时百分比无法落地：返回 0 = 不限，由调用方在启动日志里
// 告警。为什么不默认封死：这是自建网关，配额是治理手段不是安全边界；
// 配错了让它放开跑，比让整条链路 429 到不可用要好。
func (q Quota) Resolve(total int64) int64 {
	if q.Pct > 0 {
		if total <= 0 {
			return 0
		}
		return int64(float64(total) * q.Pct / 100)
	}
	return q.Abs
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
