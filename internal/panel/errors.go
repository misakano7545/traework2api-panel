// errors.go 错误观测：把日志环形缓冲里的故障行按「账号 × 错误类型」聚合。
//
// 为什么不直接看日志：原始日志里几十行同质 WARN，人眼抓不到差异（某个号报错 44 次、
// 另一个只 1 次）。按 (账号, 类型, 模型) 聚合成十几行才读得动。
// 口径对齐 WorkBuddy 面板的同名页，规则换成本仓真实日志文案（见 errors_test.go 样本）。
//
// 数据源：面板日志环（Ring）——不新增存储，时刻取 LogEntry.TS。
package panel

import (
	"regexp"
	"sort"
	"strings"
	"time"
)

// ErrStat 单条「账号 × 错误类型」聚合行。
type ErrStat struct {
	Account    string `json:"account"`
	Kind       string `json:"kind"`
	Code       string `json:"code,omitempty"`
	Model      string `json:"model,omitempty"`
	Count      int    `json:"count"`
	Last       string `json:"last,omitempty"`
	Sev        string `json:"sev"`
	Sample     string `json:"sample,omitempty"`
	SampleFull string `json:"sample_full,omitempty"`
}

const (
	errSampleBytes     = 160
	errSampleFullBytes = 1024

	sevBad  = "bad"
	sevWarn = "warn"
	sevInfo = "info"
)

var (
	errReUpstream = regexp.MustCompile(`upstream (\d{3}) ([a-z_]+)`)
	errReUID      = regexp.MustCompile(`\buid=([^\s:]+)`)
	errReChatUID  = regexp.MustCompile(`^chat_stream uid=([^:]+):`)
	errReCheckin  = regexp.MustCompile(`^checkin (?:[a-z][a-z ]* )?(\S+):`)
	errReModel    = regexp.MustCompile(`model=([^\s:,]+)`)
	errReCode     = regexp.MustCompile(`(?:code=|"code"\s*:\s*"?)(\d+)`)
)

// errTruncate 截断到 n 字节（按 rune 边界），末尾加省略号。
func errTruncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}

// errKindOf 把一行归类为「人话类型 + 上游码 + 严重度」。空类型 = 不参与聚合。
func errKindOf(line string) (kind, code, sev string) {
	switch {
	case strings.Contains(line, "context canceled"), strings.Contains(line, "context cancelled"),
		strings.Contains(line, "ctx cancelled"):
		return "客户端中断", "", sevInfo
	case strings.HasPrefix(line, "PANIC"):
		return "进程 panic", "", sevBad
	case strings.HasPrefix(line, "WARN: 上游请求级错误"):
		if m := errReCode.FindStringSubmatch(line); m != nil {
			return "上游错误(" + m[1] + ")", m[1], sevBad
		}
		return "上游请求错误", "", sevBad
	case strings.HasPrefix(line, "chat_stream "):
		// 成功的流不记（只有故障会在这些分支里带文案）。
		if m := errReUpstream.FindStringSubmatch(line); m != nil {
			token := m[2]
			switch token {
			case "session_dead":
				return "会话失效", m[1], sevBad
			case "soft_rate", "hard_credit":
				return "限流/额度", m[1], sevBad
			case "waf_block":
				return "WAF 拦截", m[1], sevBad
			case "server":
				return "上游 5xx", m[1], sevBad
			default:
				if token == "context_canceled" {
					return "客户端中断", m[1], sevInfo
				}
				return "上游 " + m[1] + " " + token, m[1], sevBad
			}
		}
		switch {
		case strings.Contains(line, "transport error"):
			return "传输失败", "", sevBad
		case strings.Contains(line, "egress rate limited"):
			return "出站限流", "", sevBad
		case strings.Contains(line, "upstream timeout"):
			return "上游超时", "", sevBad
		}
		return "", "", ""
	case strings.HasPrefix(line, "checkin "):
		// 这个前缀下多数行是进度播报（补跑 / 已签 / 换指纹），只有带失败语义的才算故障。
		for _, ok := range []string{": ok +", "already checked in", "status ok", "checked_in=true",
			"补跑", "已过 ", "跳过轮换", "已换设备指纹", "status still checked_in=false"} {
			if strings.Contains(line, ok) {
				return "", "", ""
			}
		}
		if strings.Contains(line, "session dead") {
			return "会话失效", "", sevBad
		}
		return "签到失败", "", sevWarn
	}
	// 其余行只认 WARN/ERR 前缀（INFO 噪音不进汇总）。
	if !strings.HasPrefix(line, "WARN") && !strings.HasPrefix(line, "ERR") {
		// 续写救援是 info 级好消息，但必须能数出来。
		if strings.Contains(line, "[narration]") || strings.Contains(line, "[toolonly]") {
			return "续写救援", "", sevInfo
		}
		return "", "", ""
	}
	switch {
	case strings.Contains(line, "transport error"):
		return "传输失败", "", sevBad
	case strings.Contains(line, "[narration]"), strings.Contains(line, "[toolonly]"):
		return "续写救援", "", sevInfo
	case strings.Contains(line, "[continue]"):
		return "续写降级", "", sevWarn
	case strings.Contains(line, "safefile"):
		return "凭证落盘失败", "", sevWarn
	case strings.Contains(line, "落盘失败"):
		return "状态落盘失败", "", sevWarn
	case strings.Contains(line, "[pool]"):
		return "账号池异常", "", sevWarn
	case strings.Contains(line, "[models]"):
		return "模型目录拉取异常", "", sevWarn
	case strings.Contains(line, "1005"):
		return "订阅专享模型", "1005", sevInfo
	default:
		return "", "", ""
	}
}

// LogLine 聚合输入（Text + 该行时刻）。
type LogLine struct {
	Text string
	TS   time.Time
}

// AggregateErrors 把日志行聚合成「账号 × (类型, 模型)」统计，按 严重度 → 次数 降序。
// 未归类的 WARN/ERR 行归入「其他（未归类）」，绝不静默丢弃。
func AggregateErrors(lines []LogLine) []ErrStat {
	type key struct{ acct, kind, model string }
	agg := map[key]*ErrStat{}
	var order []key

	for _, ln := range lines {
		txt := strings.TrimSpace(ln.Text)
		kind, code, sev := errKindOf(txt)
		if kind == "" {
			// 未归类 ≠ 不重要：新增日志文案时要当场看见它，而不是从汇总里消失。
			// 只对真的是告警/故障的行兜底：checkin 成功行与普通 INFO 行已被前面滤掉。
			if !strings.HasPrefix(txt, "WARN") && !strings.HasPrefix(txt, "ERR") {
				continue
			}
			kind, sev = "其他（未归类）", sevWarn
		}
		acct := ""
		if m := errReChatUID.FindStringSubmatch(txt); m != nil {
			acct = m[1]
		} else if m := errReUID.FindStringSubmatch(txt); m != nil {
			acct = m[1]
		} else if m := errReCheckin.FindStringSubmatch(txt); m != nil {
			acct = m[1]
			if acct == "catch-up" { // 汇总结论行没有账号归属
				acct = ""
			}
		}
		model := ""
		if m := errReModel.FindStringSubmatch(txt); m != nil {
			model = m[1]
		}
		if code == "" {
			if m := errReCode.FindStringSubmatch(txt); m != nil {
				code = m[1]
			}
		}
		k := key{acct, kind, model}
		st, ok := agg[k]
		if !ok {
			st = &ErrStat{Account: acct, Kind: kind, Code: code, Model: model, Sev: sev,
				Sample: errTruncate(txt, errSampleBytes), SampleFull: errTruncate(txt, errSampleFullBytes)}
			agg[k] = st
			order = append(order, k)
		}
		st.Count++
		if !ln.TS.IsZero() {
			st.Last = ln.TS.Format("15:04:05")
		}
	}

	out := make([]ErrStat, 0, len(agg))
	for _, k := range order {
		out = append(out, *agg[k])
	}
	rank := map[string]int{sevBad: 0, sevWarn: 1, sevInfo: 2}
	sort.SliceStable(out, func(i, j int) bool {
		if rank[out[i].Sev] != rank[out[j].Sev] {
			return rank[out[i].Sev] < rank[out[j].Sev]
		}
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Account < out[j].Account
	})
	return out
}
