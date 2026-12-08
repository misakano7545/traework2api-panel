// desktop.go 桌面集成（托盘）与平台无关的部分：统计行口径、打开浏览器。
//
// 平台相关的托盘实现见 desktop_windows.go；非 Windows 平台用 desktop_other.go 的
// 空实现占位，保证 `go build ./...` 在任何平台都能过（CI 是 linux）。
package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"traework2api/internal/pool"
	"traework2api/internal/usage"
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

// desktopStatsFunc 每次弹菜单时调用一次，实时取值（不缓存、不订阅）。
type desktopStatsFunc func() desktopStats

// safeDesktopStats 执行统计函数并隔离 panic。托盘是附加功能：一份脏数据
// （比如某个账号字段异常）不该把消息循环/进程带走。
func safeDesktopStats(fn desktopStatsFunc) (st desktopStats, ok bool) {
	if fn == nil {
		return st, false
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[tray] 统计生成 panic（已隔离）: %v\n%s", r, debug.Stack())
			ok = false
		}
	}()
	return fn(), true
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

// desktopStatsFor 生成托盘菜单的实时统计行。三行口径全部对齐面板，避免「托盘说
// 一套、面板说一套」：
//
//   - 积分：面板顶部卡片（app.js 的 sCredits）是「非美元账号的 credits 求和 /
//     credits_total 求和」。美元账号按量计费、不可换算，必须排除（与面板同一个
//     isUSD 判据：status.CreditUnit == "usd"）。
//   - 今日：usage 台账按小时桶统计，hours = 当前小时+1 即「今天 00:00 起」，
//     与面板「今天」筛选同源（同一份台账，不另算计数器）。
//   - 健康：与 panel.writeOverview 同一套分类（Disabled / Cooling / 其余算健康），
//     排队取 pressure 那两个数（Waiters / Limits().QueueCap）。
func desktopStatsFor(p *pool.Pool, rec *usage.Recorder) desktopStatsFunc {
	return func() desktopStats {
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
			// 小时桶按整点入窗：hours = 当前小时+1 恰好覆盖 [今天 00:00, 现在]
			snap := rec.Snapshot(time.Now().Hour()+1, nil)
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
