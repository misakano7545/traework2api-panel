//go:build !windows

// desktop_other.go 非 Windows 平台的托盘占位：没有系统通知区，保持原行为
// （不自动开浏览器，用户自己访问面板地址）。存在的意义只有一个——让
// `GOOS=linux go build ./...` / `go vet` 能过，CI 不会因为新增桌面文件挂掉。
package main

import "context"

// prepareDesktopUI 非 Windows 上没有控制台窗口需要处理，也不需要 DPI 感知。
func prepareDesktopUI() {}

// startDesktop 非 Windows 上没有系统托盘；服务照原样跑，不额外开浏览器。
func startDesktop(_ context.Context, _ context.CancelFunc, _ string, _ desktopStatsFunc, _ string) {
}
