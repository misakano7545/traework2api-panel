//go:build windows

// desktop_windows.go Windows 系统托盘：一个隐藏窗口 + Shell_NotifyIcon。
//
// 为什么不用第三方托盘库：这个程序发布形态是单 exe，托盘只需要「图标 + 双击开
// 面板 + 右键菜单 + 退出」四件事，纯 syscall 就够，多一个依赖就多一份发布和
// 供应链风险（参考实现 workbuddy2api-panel 也是同一路线）。
//
// 托盘是**附加**能力：任何一步失败只写日志并返回，HTTP 服务照常跑。
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/png"
	"log"
	"os"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

//go:embed tray.ico
var trayIcon []byte

const (
	trayCallBackMessage = 0x8000 + 1
	trayExitMessage     = 0x8000 + 2

	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004

	nimAdd    = 0
	nimDelete = 2

	mfString    = 0x00000000
	mfGrayed    = 0x00000001
	mfDisabled  = 0x00000002
	mfSeparator = 0x00000800

	tpmRightButton = 0x0002
	tpmReturnCmd   = 0x0100

	wmNull          = 0x0000
	wmDestroy       = 0x0002
	wmClose         = 0x0010
	wmCommand       = 0x0111
	wmContextMenu   = 0x007B
	wmLButtonDblClk = 0x0203
	wmRButtonUp     = 0x0205
	idcArrow        = 32512
	iconResourceV3  = 0x00030000
	trayIconUID     = 1
	trayIconSize    = 32
)

var (
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	user32   = windows.NewLazySystemDLL("user32.dll")
	shell32  = windows.NewLazySystemDLL("shell32.dll")

	procGetModuleHandleW       = kernel32.NewProc("GetModuleHandleW")
	procRegisterClassExW       = user32.NewProc("RegisterClassExW")
	procUnregisterClassW       = user32.NewProc("UnregisterClassW")
	procCreateWindowExW        = user32.NewProc("CreateWindowExW")
	procDestroyWindow          = user32.NewProc("DestroyWindow")
	procDefWindowProcW         = user32.NewProc("DefWindowProcW")
	procGetMessageW            = user32.NewProc("GetMessageW")
	procTranslateMessage       = user32.NewProc("TranslateMessage")
	procDispatchMessageW       = user32.NewProc("DispatchMessageW")
	procPostMessageW           = user32.NewProc("PostMessageW")
	procPostQuitMessage        = user32.NewProc("PostQuitMessage")
	procCreateIconFromResource = user32.NewProc("CreateIconFromResource")
	procDestroyIcon            = user32.NewProc("DestroyIcon")
	procCreatePopupMenu        = user32.NewProc("CreatePopupMenu")
	procEndMenu                = user32.NewProc("EndMenu")
	procAppendMenuW            = user32.NewProc("AppendMenuW")
	procTrackPopupMenu         = user32.NewProc("TrackPopupMenu")
	procDestroyMenu            = user32.NewProc("DestroyMenu")
	procGetCursorPos           = user32.NewProc("GetCursorPos")
	procSetForegroundWindow    = user32.NewProc("SetForegroundWindow")
	procLoadCursorW            = user32.NewProc("LoadCursorW")
	procSetProcessDPIAware     = user32.NewProc("SetProcessDPIAware")
	procShellNotifyIconW       = shell32.NewProc("Shell_NotifyIconW")

	kernel32Console           = windows.NewLazySystemDLL("kernel32.dll")
	procGetConsoleProcessList = kernel32Console.NewProc("GetConsoleProcessList")
	procFreeConsole           = kernel32Console.NewProc("FreeConsole")
)

type point struct {
	X int32
	Y int32
}

type msg struct {
	Hwnd     windows.HWND
	Message  uint32
	WParam   uintptr
	LParam   uintptr
	Time     uint32
	Pt       point
	LPrivate uint32
}

type wndClassExW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     windows.Handle
	HIcon         windows.Handle
	HCursor       windows.Handle
	HbrBackground windows.Handle
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       windows.Handle
}

type notifyIconDataW struct {
	CbSize           uint32
	HWnd             windows.HWND
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            windows.Handle
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UTimeout         uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         windows.GUID
	HBalloonIcon     windows.Handle
}

type trayState struct {
	hwnd     windows.HWND
	panelURL string
	version  string
	stop     context.CancelFunc
	snap     *desktopStatsSnapshot // 后台刷新、菜单只读（见 desktop.go）
	stopOnce sync.Once
}

var currentTray *trayState

// setDpiAwareness 优先用 Per-Monitor DPI Awareness V2（-4）；该 API 在 Win10 1607
// 之前不存在，所以先 FindProc，避免 LazyProc.Call 在旧系统上直接 panic。
func setDpiAwareness() {
	const perMonitorAwareV2 = ^uintptr(3)
	// 这里必须主动 LoadDLL：进程刚启动时 user32 可能还没加载，GetModuleHandle
	// 会失败，直接落到系统级感知（多显示器缩放下菜单会发虚）。
	dll, err := windows.LoadDLL("user32.dll")
	if err == nil {
		if proc, err := dll.FindProc("SetProcessDpiAwarenessContext"); err == nil {
			if ok, _, _ := proc.Call(perMonitorAwareV2); ok != 0 {
				return
			}
		}
	}
	procSetProcessDPIAware.Call()
}

// prepareDesktopUI 在 main 最开头调用：声明 DPI 感知 + 必要时脱离控制台。
//
// FreeConsole 只在**控制台由本进程独占**时执行（GetConsoleProcessList 只返回自己）。
// 双击启动的 exe 正是这种情况——不脱离就会在托盘旁边挂一个黑窗口。而从终端、
// 计划任务或服务启动时，同一个控制台还挂着父进程（n>1），此时**不能**脱离：
// 那会把用户正在看的日志和 Ctrl+C 一起弄丢。这条判据是照搬参考实现时唯一的
// 改动，代价是控制台里跑的形态仍然保留窗口（这正是我们想要的）。
func prepareDesktopUI() {
	// DPI/控制台都是「锦上添花」：任何一步 panic（老系统缺 API、句柄异常）
	// 都不能拦住 HTTP 服务启动。这里独立兜一层，日志留栈方便定位。
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[desktop] 桌面准备 panic（已隔离，继续启动服务）: %v\n%s", r, debug.Stack())
		}
	}()
	setDpiAwareness()
	detachConsoleIfOwned()
}

func detachConsoleIfOwned() {
	var pids [2]uint32
	n, _, _ := procGetConsoleProcessList.Call(uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids)))
	if n == 1 {
		procFreeConsole.Call()
	}
}

// startDesktop 起托盘。注意**不在启动时自动开浏览器**：用户没点就不该弹窗，
// 双击图标/点菜单才打开面板。
//
// 这是托盘 goroutine 的总入口，panic 必须在这里终结：裸 panic 会带走整个进程
// （HTTP 服务陪葬）。内部另有 runTray/trayWndProc 两级兜底，这里保底。
func startDesktop(ctx context.Context, stop context.CancelFunc, panelURL string, stats desktopStatsFunc, version string) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[tray] 托盘 panic（已隔离，HTTP 服务继续）: %v\n%s", r, debug.Stack())
		}
	}()
	runTray(ctx, stop, panelURL, stats, version)
}

func runTray(ctx context.Context, stop context.CancelFunc, panelURL string, stats desktopStatsFunc, version string) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[tray] 托盘主循环 panic（已隔离）: %v\n%s", r, debug.Stack())
		}
	}()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hInstance, _, _ := procGetModuleHandleW.Call(0)
	className, err := windows.UTF16PtrFromString("Traework2APITray" + strconv.Itoa(os.Getpid()))
	if err != nil {
		log.Printf("WARN: 托盘窗口类名无效: %v", err)
		return
	}
	windowName, _ := windows.UTF16PtrFromString("")

	cursor, _, _ := procLoadCursorW.Call(0, idcArrow)
	wc := wndClassExW{
		CbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		LpfnWndProc:   syscall.NewCallback(trayWndProc),
		HInstance:     windows.Handle(hInstance),
		HCursor:       windows.Handle(cursor),
		LpszClassName: className,
	}
	if atom, _, callErr := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); atom == 0 {
		log.Printf("WARN: 注册托盘窗口类失败: %v", callErr)
		return
	}
	// 与创建窗口的 defer 配合：先 DestroyWindow（后注册先执行）再 UnregisterClass。
	// 之前只有 return，早期失败路径会把窗口类/窗口句柄留到进程结束。
	defer procUnregisterClassW.Call(uintptr(unsafe.Pointer(className)), hInstance)

	st := &trayState{panelURL: panelURL, version: version, stop: stop, snap: newDesktopStatsSnapshot(stats)}
	currentTray = st
	defer func() { currentTray = nil }()

	// 统计走后台快照：3s 一次，菜单只读 atomic 值。刷新 goroutine 绑定 trayCtx，
	// runTray 因任何原因返回都会停掉它，不会留下一个孤儿轮询。
	trayCtx, cancelTray := context.WithCancel(ctx)
	defer cancelTray()
	// 关停时不能只 cancel 就走人：refresh 里可能要等 pool/usage 的锁，
	// 取消信号插不进去。这里把「取消 + 等它真的返回」放进同一个有界预算，
	// 超时就打日志（清理未确认完成），绝不无限期挂住进程退出。
	defer func() {
		cancelTray()
		if !st.snap.waitDone(trayShutdownBudget) {
			log.Printf("[tray] 统计刷新 goroutine 在 %s 内未退出（清理未确认完成）", trayShutdownBudget)
		}
	}()
	go st.snap.run(trayCtx, trayStatsRefreshInterval)

	hwnd, _, callErr := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(windowName)),
		0, 0, 0, 0, 0,
		0, 0, hInstance, 0,
	)
	if hwnd == 0 {
		log.Printf("WARN: 创建托盘窗口失败: %v", callErr)
		return
	}
	defer procDestroyWindow.Call(hwnd) // 先于 UnregisterClass 执行（defer LIFO）
	st.hwnd = windows.HWND(hwnd)

	hIcon, err := iconFromICO(trayIcon)
	if err != nil {
		// 图标坏掉也要有托盘：退回系统默认图标，至少「退出」还能点。
		// 用箭头光标冒充图标是**故意的回退**——比没有托盘强（用户仍能右键退出）。
		log.Printf("WARN: 加载内嵌托盘图标失败（改用系统默认图标）: %v", err)
		fallback, _, _ := procLoadCursorW.Call(0, idcArrow)
		hIcon = windows.Handle(fallback)
	}

	tip := "双击打开面板"
	if version != "" {
		tip = "traework2api " + version + " — 双击打开面板"
	}
	tipPtr, _ := windows.UTF16FromString(tip)
	nid := notifyIconDataW{
		HWnd:             st.hwnd,
		UID:              trayIconUID,
		UFlags:           nifMessage | nifIcon | nifTip,
		UCallbackMessage: trayCallBackMessage,
		HIcon:            windows.Handle(hIcon),
	}
	copy(nid.SzTip[:], tipPtr)
	nid.CbSize = uint32(unsafe.Sizeof(nid))

	added, _, callErr := procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	if added == 0 {
		log.Printf("WARN: 添加托盘图标失败: %v", callErr)
		procDestroyIcon.Call(uintptr(hIcon))
		return
	}
	log.Printf("[tray] 托盘图标已添加（双击打开 %s；右键菜单可退出）", panelURL)
	defer func() {
		nid.UFlags = 0
		procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
		procDestroyIcon.Call(uintptr(hIcon))
	}()

	// ctx 取消（Ctrl+C / 菜单退出）→ 给消息循环发退出消息。done 让本 goroutine
	// 在 runTray 因其它原因先返回时立刻结束，不挂在 ctx 上陪进程一辈子。
	done := make(chan struct{})
	defer close(done)
	go func() {
		// 就地隔离：goroutine 里的 panic 不会被调用方的 recover 兜住，
		// 一个 PostMessageW 的意外失败就能把整个网关带走。托盘只是附加功能。
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[tray] 退出通知 goroutine panic（已隔离）: %v\n%s", r, debug.Stack())
			}
		}()
		select {
		case <-ctx.Done():
			procPostMessageW.Call(uintptr(st.hwnd), trayExitMessage, 0, 0)
		case <-done:
		}
	}()

	for {
		var m msg
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if ret == 0 || int32(ret) == -1 { // 0=WM_QUIT；-1=GetMessage 出错
			return
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}

// trayWndProc 是窗口过程。syscall 回调里 panic 会直接掀翻进程，所以整段包一层
// recover：托盘菜单/图标出问题只丢托盘，HTTP 服务必须活着。
func trayWndProc(hwnd windows.HWND, message uint32, wParam, lParam uintptr) (ret uintptr) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[tray] 窗口过程 panic（已隔离）: %v\n%s", r, debug.Stack())
			ret = 0
		}
	}()
	st := currentTray
	switch message {
	case trayCallBackMessage:
		// 默认 NOTIFYICON_VERSION：wParam 是图标 ID，lParam 直接是鼠标消息。
		// （VERSION_4 才会把事件和图标 ID 分别塞进 LOWORD/HIWORD(lParam)。）
		if st == nil || uint32(wParam&0xffffffff) != trayIconUID {
			break
		}
		mouseMsg := uint32(lParam & 0xffffffff)
		trayDebugf("callback mouse=0x%x", mouseMsg)
		switch mouseMsg {
		case wmLButtonDblClk:
			openBrowser(st.panelURL)
		case wmRButtonUp, wmContextMenu:
			showTrayMenu(st)
		}
		return 0
	case wmCommand:
		if st != nil {
			handleTrayCommand(st, uint32(wParam&0xffff))
		}
		return 0
	case wmClose:
		if st != nil {
			st.quit()
		}
		return 0
	case trayExitMessage, wmDestroy:
		// Ctrl+C 走 ctx.Done → PostMessage(trayExitMessage)，不经过 quit()，
		// 所以这里也必须收菜单：否则 TrackPopupMenu 的模态循环还在等用户点击，
		// 消息循环退不出去，托盘清理只能吃满 2s 兜底（真机实测 0.03s vs 2s）。
		procEndMenu.Call()
		procPostQuitMessage.Call(0)
		return 0
	}
	ret, _, _ = procDefWindowProcW.Call(uintptr(hwnd), uintptr(message), wParam, lParam)
	return ret
}

func (s *trayState) quit() {
	s.stopOnce.Do(func() {
		// 关停可能发生在右键菜单还开着的时候（例如外部 WM_CLOSE）：TrackPopupMenu
		// 是模态循环，不主动收菜单的话消息循环要等用户点掉才能返回，托盘清理就只剩
		// 2s 兜底。EndMenu 结束本线程的菜单，让 TrackPopupMenu 立刻返回。
		procEndMenu.Call()
		s.stop()
		procPostMessageW.Call(uintptr(s.hwnd), trayExitMessage, 0, 0)
	})
}

func trayDebugf(format string, args ...any) {
	if os.Getenv("TW2A_TRAY_DEBUG") != "" {
		log.Printf("[tray] "+format, args...)
	}
}

// showTrayMenu 每次弹出都只渲染**快照**：后台 goroutine 每 3s 刷新一次，这里读
// 一个 atomic.Pointer，不碰 pool/usage 的锁与 IO。之前是同步调 stats()，台账大
// 时会把消息循环冻住（点菜单没反应、图标跟着假死）。
func showTrayMenu(st *trayState) {
	trayDebugf("show menu")
	hMenu, _, callErr := procCreatePopupMenu.Call()
	if hMenu == 0 {
		log.Printf("WARN: 创建托盘菜单失败: %v", callErr)
		return
	}
	defer procDestroyMenu.Call(hMenu)

	for _, it := range trayMenuItems(st.version, st.snap) {
		if it.Separator {
			procAppendMenuW.Call(hMenu, mfSeparator, 0, 0)
			continue
		}
		if it.Text == "" {
			continue
		}
		trayDebugf("menu item id=%d disabled=%v text=%q", it.ID, it.Disabled, it.Text)
		ptr, err := windows.UTF16PtrFromString(it.Text)
		if err != nil {
			continue
		}
		flags := uintptr(mfString)
		if it.Disabled {
			flags |= mfGrayed | mfDisabled
		}
		procAppendMenuW.Call(hMenu, flags, uintptr(it.ID), uintptr(unsafe.Pointer(ptr)))
	}

	var pos point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pos)))
	procSetForegroundWindow.Call(uintptr(st.hwnd))
	cmd, _, _ := procTrackPopupMenu.Call(
		hMenu,
		tpmRightButton|tpmReturnCmd,
		uintptr(pos.X), uintptr(pos.Y),
		0, uintptr(st.hwnd), 0,
	)
	// TrackPopupMenu 的经典要求：不往菜单窗口发 WM_NULL，菜单第二次点不出来。
	procPostMessageW.Call(uintptr(st.hwnd), wmNull, 0, 0)
	trayDebugf("menu cmd=%d", cmd)

	handleTrayCommand(st, uint32(cmd))
}

func handleTrayCommand(st *trayState, cmd uint32) {
	switch cmd {
	case trayIDOpenPanel:
		openBrowser(st.panelURL)
	case trayIDExit:
		st.quit()
	}
}

// iconFromICO 把内嵌 ICO 转成 HICON。
//
// tray.ico 里的每个尺寸都是 **PNG 压缩**（Vista 之后的 ICO 支持），而
// CreateIconFromResource 只认 DIB（BITMAPINFOHEADER + 像素 + AND mask），
// 直接把 PNG 字节喂进去会返回 0。这里按目标尺寸挑一项，PNG 的先解码再拼成
// 32bpp DIB（带 alpha），DIB 的（老格式 ICO）原样透传。
func iconFromICO(data []byte) (windows.Handle, error) {
	if len(data) < 6+16 ||
		binary.LittleEndian.Uint16(data[0:2]) != 0 ||
		binary.LittleEndian.Uint16(data[2:4]) != 1 {
		return 0, errors.New("图标文件不是有效的 ICO")
	}
	count := int(binary.LittleEndian.Uint16(data[4:6]))
	if count == 0 {
		return 0, errors.New("图标文件没有图像")
	}

	type entry struct {
		width, size, offset int
	}
	var entries []entry
	for i := 0; i < count; i++ {
		off := 6 + 16*i
		if off+16 > len(data) {
			break
		}
		w := int(data[off])
		if w == 0 { // 0 表示 256
			w = 256
		}
		size := int(binary.LittleEndian.Uint32(data[off+8 : off+12]))
		offset := int(binary.LittleEndian.Uint32(data[off+12 : off+16]))
		if size <= 0 || offset <= 0 || offset+size > len(data) {
			continue
		}
		entries = append(entries, entry{width: w, size: size, offset: offset})
	}
	if len(entries) == 0 {
		return 0, errors.New("图标文件内容不完整")
	}
	// 目标顺序：正好 32px → 比 32 大的里最小的 → 比 32 小的里最大的。
	sort.Slice(entries, func(i, j int) bool {
		ai, aj := rankForTray(entries[i].width), rankForTray(entries[j].width)
		if ai != aj {
			return ai < aj
		}
		if ai == 2 { // 都比 32 小时取最大的（缩得最少）
			return entries[i].width > entries[j].width
		}
		return entries[i].width < entries[j].width
	})
	best := entries[0]

	blob := data[best.offset : best.offset+best.size]
	if isPNG(blob) {
		img, err := png.Decode(bytes.NewReader(blob))
		if err != nil {
			return 0, fmt.Errorf("解码 %dpx PNG 图标失败: %w", best.width, err)
		}
		blob = dibFromImage(img)
	}

	hIcon, _, callErr := procCreateIconFromResource.Call(
		uintptr(unsafe.Pointer(&blob[0])),
		uintptr(len(blob)),
		1,
		iconResourceV3,
	)
	if hIcon == 0 {
		return 0, fmt.Errorf("CreateIconFromResource 失败: %v", callErr)
	}
	return windows.Handle(hIcon), nil
}

// rankForTray 越小越优先。
func rankForTray(width int) int {
	switch {
	case width == trayIconSize:
		return 0
	case width > trayIconSize:
		return 1
	default:
		return 2
	}
}

func isPNG(b []byte) bool {
	return len(b) >= 8 && b[0] == 0x89 && b[1] == 'P' && b[2] == 'N' && b[3] == 'G'
}

// dibFromImage 构造 CreateIconFromResource 需要的 32bpp DIB：BITMAPINFOHEADER
// （biHeight = 2×高，XOR 位图 + AND mask 各一份），像素自下而上 BGRA。
// AND mask 全 0（透明由 alpha 通道决定），屏幕只支持 32bpp 图标。
func dibFromImage(img image.Image) []byte {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil
	}
	andStride := ((w + 31) / 32) * 4
	out := make([]byte, 40+w*h*4+andStride*h)
	le := binary.LittleEndian
	le.PutUint32(out[0:], 40)             // biSize
	le.PutUint32(out[4:], uint32(w))      // biWidth
	le.PutUint32(out[8:], uint32(h*2))    // biHeight = XOR + AND
	le.PutUint16(out[12:], 1)             // biPlanes
	le.PutUint16(out[14:], 32)            // biBitCount
	le.PutUint32(out[20:], uint32(w*h*4)) // biSizeImage
	for y := 0; y < h; y++ {
		row := 40 + y*w*4
		srcY := b.Min.Y + (h - 1 - y) // DIB 自下而上
		for x := 0; x < w; x++ {
			r, g, bl, a := img.At(b.Min.X+x, srcY).RGBA()
			out[row+x*4+0] = byte(bl >> 8)
			out[row+x*4+1] = byte(g >> 8)
			out[row+x*4+2] = byte(r >> 8)
			out[row+x*4+3] = byte(a >> 8)
		}
	}
	return out
}
