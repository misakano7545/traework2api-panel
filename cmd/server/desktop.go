// desktop.go 桌面集成（托盘）与平台无关的部分：统计行口径、打开浏览器。
//
// 平台相关的托盘实现见 desktop_windows.go；非 Windows 平台用 desktop_other.go 的
// 空实现占位，保证 `go build ./...` 在任何平台都能过（CI 是 linux）。
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"traework2api/internal/pool"
	"traework2api/internal/usage"
)

// 托盘菜单项 ID（平台无关：菜单模型在 desktop.go 里构建，Windows 只负责渲染）。
const (
	trayIDOpenPanel = 1
	trayIDExit      = 2
	trayIDVersion   = 3
	trayIDCredits   = 4
	trayIDToday     = 5
	trayIDHealth    = 6

	// trayStatsRefreshInterval 后台统计快照刷新间隔。3s 是「点开菜单基本是新的」
	// 与「台账聚合别太频繁」的折中；菜单本身永远读快照，不触发任何计算。
	trayStatsRefreshInterval = 3 * time.Second

	// trayShutdownBudget 关停时等托盘相关 goroutine 归队的预算。
	// 与「图标清理」共用同一个上限：进程退出不该为了附加功能无限期挂住。
	trayShutdownBudget = 2 * time.Second
	// trayStatsLoading 快照尚未生成时的菜单占位。不能留空（菜单像缺功能），
	// 更不能为了填它去同步算一次（那正是 P1-3 要修的卡顿源）。
	trayStatsLoading = "统计加载中…"
)

// errTolerantWriter 吞掉底层写错误。
//
// 存在的理由：Windows 上 FreeConsole 之后 os.Stderr 是个无效句柄，写会返回
// ERROR_INVALID_HANDLE。io.MultiWriter 遇到第一个错误就**停止**往后面的 writer
// 写——不包这一层，日志环（面板「运行日志」页）会跟着一起哑掉。
type errTolerantWriter struct{ w io.Writer }

func (e errTolerantWriter) Write(p []byte) (int, error) {
	if _, err := e.w.Write(p); err != nil {
		return len(p), nil // 假装写成功：控制台没了不该影响日志环
	}
	return len(p), nil
}

// desktopLogTargets 返回日志的两个去处：stderr（人能看）+ 面板日志环。
func desktopLogTargets(extra io.Writer) []io.Writer {
	return []io.Writer{errTolerantWriter{os.Stderr}, extra}
}

// desktopStats 是托盘右键菜单顶部的只读统计行，由主程序按当前数据实时生成。
// 每行都可能为空（数据源不可用时），空行不进菜单。
type desktopStats struct {
	CreditsLine string
	TodayLine   string
	HealthLine  string
}

// desktopStatsFunc 生成一份统计快照。
//
// 由后台刷新 goroutine 以固定间隔调用；**菜单回调不直接调用它**（P1-3：
// pool.List/usage.Snapshot 都是重活，同步调用会冻结消息循环）。单个实现的
// panic 由 safeDesktopStats 隔离，不影响托盘与 HTTP 服务。
type desktopStatsFunc func() desktopStats

// desktopStatsSnapshot 后台刷新、前台只读的统计快照。
//
// 写侧只有刷新 goroutine（整份 struct 一次 Store），读侧是菜单回调（Load），
// 所以 atomic.Pointer 足够；menu 路径不碰 pool/usage 的任何锁与 IO。
type desktopStatsSnapshot struct {
	source  desktopStatsFunc // 刷新源；正常路径只由 run/refresh 调用
	ptr     atomic.Pointer[desktopStats]
	done    chan struct{} // run 退出时关闭；关停路径据此**等待**刷新 goroutine 真正停下
	runOnce sync.Once
}

func newDesktopStatsSnapshot(source desktopStatsFunc) *desktopStatsSnapshot {
	return &desktopStatsSnapshot{source: source, done: make(chan struct{})}
}

// load 只读快照。没有快照（首轮还没算完 / 一直 panic）时返回 false，
// 调用方显示占位文本，绝不为了填内容去同步算一次。
func (s *desktopStatsSnapshot) load() (desktopStats, bool) {
	if s == nil {
		return desktopStats{}, false
	}
	if p := s.ptr.Load(); p != nil {
		return *p, true
	}
	return desktopStats{}, false
}

// refresh 算一次并替换快照。panic 被 safeDesktopStats 吞掉并保留上一份快照
// （有旧值就继续显示旧值，没有就继续显示「加载中」）。
func (s *desktopStatsSnapshot) refresh() {
	if s == nil {
		return
	}
	st, ok := safeDesktopStats(s.source)
	if !ok {
		return
	}
	s.ptr.Store(&st)
}

// run 立即刷新一次，然后按 interval 轮询，直到 ctx 取消。
//
// 退出时关闭 s.done：只 cancel 不等待是不够的——refresh 里可能要等 pool/usage
// 的锁，取消信号插不进去，调用方以为「托盘停了」其实还有一个 goroutine 在跑。
// waitDone 让关停路径把「取消 + 等它真的返回」放进同一个有界预算。
func (s *desktopStatsSnapshot) run(ctx context.Context, interval time.Duration) {
	if s == nil {
		return
	}
	s.runOnce.Do(func() {
		defer close(s.done)
		if interval <= 0 {
			interval = trayStatsRefreshInterval
		}
		s.refresh()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.refresh()
			}
		}
	})
}

// waitDone 有界等待刷新 goroutine 退出。刷新正卡在锁上时不会无限等：
// 超时就返回 false，交给调用方按「清理未确认完成」处理（托盘图标 2s 兜底同源）。
func (s *desktopStatsSnapshot) waitDone(timeout time.Duration) bool {
	if s == nil {
		return true
	}
	if timeout <= 0 {
		timeout = trayShutdownBudget
	}
	select {
	case <-s.done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// safeDesktopStats 执行统计函数并隔离 panic。托盘是附加功能：一份脏数据
// （比如某个账号字段异常）不该把消息循环/进程带走。
func safeDesktopStats(fn desktopStatsFunc) (st desktopStats, ok bool) {
	if fn == nil {
		return st, false
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[tray] 统计生成 panic（已隔离，保留上一份快照）: %v\n%s", r, debug.Stack())
			ok = false
		}
	}()
	return fn(), true
}

// trayMenuItem 是右键菜单的只读模型。平台无关，方便测试直接断言菜单内容。
type trayMenuItem struct {
	ID        int
	Text      string
	Disabled  bool
	Separator bool
}

// trayMenuItems 构建菜单模型。它**只读快照**，不做任何锁/IO——这是「统计慢
// 不能卡住消息循环」的落点。版本行可缺省，统计三行恒在（没数据时是占位或「—」）。
func trayMenuItems(version string, snap *desktopStatsSnapshot) []trayMenuItem {
	items := make([]trayMenuItem, 0, 9)
	if version != "" {
		items = append(items, trayMenuItem{ID: trayIDVersion, Text: "traework2api " + version, Disabled: true})
	}
	credits, today, health := trayStatsTexts(snap)
	items = append(items,
		trayMenuItem{ID: trayIDCredits, Text: credits, Disabled: true},
		trayMenuItem{ID: trayIDToday, Text: today, Disabled: true},
		trayMenuItem{ID: trayIDHealth, Text: health, Disabled: true},
		trayMenuItem{Separator: true},
		trayMenuItem{ID: trayIDOpenPanel, Text: "打开面板"},
		trayMenuItem{Separator: true},
		trayMenuItem{ID: trayIDExit, Text: "退出"},
	)
	return items
}

// trayStatsTexts 读取三行统计。首轮快照未就绪时统一显示「统计加载中…」。
func trayStatsTexts(snap *desktopStatsSnapshot) (credits, today, health string) {
	st, ok := snap.load()
	if !ok {
		return trayStatsLoading, trayStatsLoading, trayStatsLoading
	}
	return st.CreditsLine, st.TodayLine, st.HealthLine
}

// desktopStatsFor 返回「现在」的统计闭包。后台刷新 goroutine 每隔几秒调用一次；
// 每次调用内部只取一次时钟，保证三行看到的是同一时刻（不会小时桶与文案跨点）。
func desktopStatsFor(p *pool.Pool, rec *usage.Recorder) desktopStatsFunc {
	return func() desktopStats {
		return desktopStatsAt(p, rec, time.Now())
	}
}

// desktopStatsAt 用调用方给定的 now 生成三行统计。now 必须由外部传入：
// 跨零点/整点的口径只能靠固定时钟测出来（P1-4），不能在函数内部各自 time.Now()。
// 三行口径全部对齐面板，避免「托盘说一套、面板说一套」：
//
//   - 积分：面板顶部卡片（app.js 的 sCredits）是「非美元账号的 credits 求和 /
//     credits_total 求和」。美元账号按量计费、不可换算，必须排除（与面板同一个
//     isUSD 判据：status.CreditUnit == "usd"）。
//   - 今日：usage 台账按小时桶统计，hours = now 的小时+1 即「今天 00:00 起」，
//     与面板「今天」筛选同源（同一份台账，不另算计数器）。
//   - 健康：与 panel.writeOverview 同一套分类（Disabled / Cooling / 其余算健康），
//     排队取 pressure 那两个数（Waiters / Limits().QueueCap）。
func desktopStatsAt(p *pool.Pool, rec *usage.Recorder, now time.Time) desktopStats {
	if p == nil {
		return desktopStats{}
	}

	list := p.List()
	var credits, creditsTotal int64
	var healthy, cooling int
	for _, st := range list {
		switch {
		case st.Disabled:
			// 禁用号不参与健康计数（与 overview 一致）
		case st.Cooling:
			cooling++
		default:
			healthy++
		}
		// 美元账号不进积分合计（口径不可换算，面板同样排除）
		if st.CreditUnit == "usd" {
			continue
		}
		credits += st.Credits
		creditsTotal += st.CreditsTotal
	}

	creditsLine := "积分：—"
	if len(list) > 0 {
		if creditsTotal > 0 {
			// 与面板顶部卡片同口径：剩余 / 总额（美元账号已排除）
			creditsLine = fmt.Sprintf("积分：%d / %d", credits, creditsTotal)
		} else {
			// 没查到过总额时只显示剩余，与面板「只显示剩余」一致
			creditsLine = fmt.Sprintf("积分：%d", credits)
		}
	}

	todayLine := "今日：—"
	if rec != nil {
		// 小时桶按整点入窗：hours = 当前小时+1 恰好覆盖 [今天 00:00, now]
		snap := rec.SnapshotAt(now, now.Hour()+1, nil)
		todayLine = fmt.Sprintf("今日：%d 次 / %s token",
			snap.Totals.Requests, humanCount(snap.Totals.TotalTokens))
	}

	lim := p.Limits()
	healthLine := fmt.Sprintf("健康 %d/%d · 冷却 %d · 排队 %d/%d",
		healthy, len(list), cooling, p.Waiters(), lim.QueueCap)

	return desktopStats{
		CreditsLine: creditsLine,
		TodayLine:   todayLine,
		HealthLine:  healthLine,
	}
}

// humanCount 把大数字压成 k/m 后缀，托盘菜单宽度有限（纯 ASCII，避免菜单渲染
// 字体差异带来的对不齐）。
func humanCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return strings.TrimSuffix(strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1_000_000), "0"), ".") + "m"
	case n >= 10_000:
		return strings.TrimSuffix(strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1_000), "0"), ".") + "k"
	default:
		return fmt.Sprintf("%d", n)
	}
}

// waitDesktopShutdown 有界等待桌面/托盘 goroutine 收尾。托盘清理（NIM_DELETE、
// DestroyWindow、UnregisterClass）都在它自己的 defer 里，进程若在清理前直接
// os.Exit，通知区会留下「幽灵图标」（要等鼠标划过才消失）。但托盘卡死也不能
// 拖住整个进程退出，所以给一个硬上限。
func waitDesktopShutdown(wg *sync.WaitGroup, timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// openBrowser 打开默认浏览器。托盘双击 / 菜单「打开面板」都走这里——用户显式
// 点击的动作不该被任何开关拦掉（服务本身没有任何自动开浏览器的行为）。
func openBrowser(rawURL string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", rawURL)
	case "darwin":
		cmd = exec.Command("open", rawURL)
	default:
		cmd = exec.Command("xdg-open", rawURL)
	}
	if err := cmd.Start(); err != nil {
		log.Printf("WARN: 打开面板失败，请手动访问 %s: %v", rawURL, err)
		return
	}
	go func() { _ = cmd.Wait() }()
}
