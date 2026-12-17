//go:build windows

package agent

import (
	"errors"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"screwlogger/internal/protocol"
)

// The sign-in popup: a full-screen, always-on-top window asking which designer
// is using the PC. Raw Win32 (the agent has no GUI toolkit). It cannot be
// closed — no close box, Alt+F4 and Esc are ignored, it re-asserts itself on
// top every second — until a valid code (and, for a code the server does not
// know yet, a name) is entered.

var (
	gdi32                   = windows.NewLazySystemDLL("gdi32.dll")
	procRegisterClassExW    = user32.NewProc("RegisterClassExW")
	procCreateWindowExW     = user32.NewProc("CreateWindowExW")
	procDefWindowProcW      = user32.NewProc("DefWindowProcW")
	procDestroyWindow       = user32.NewProc("DestroyWindow")
	procGetMessageW         = user32.NewProc("GetMessageW")
	procTranslateMessage    = user32.NewProc("TranslateMessage")
	procDispatchMessageW    = user32.NewProc("DispatchMessageW")
	procIsDialogMessageW    = user32.NewProc("IsDialogMessageW")
	procPostQuitMessage     = user32.NewProc("PostQuitMessage")
	procSetWindowTextW      = user32.NewProc("SetWindowTextW")
	procGetSystemMetrics    = user32.NewProc("GetSystemMetrics")
	procSetWindowPos        = user32.NewProc("SetWindowPos")
	procSetForegroundWindow = user32.NewProc("SetForegroundWindow")
	procSetFocus            = user32.NewProc("SetFocus")
	procSetTimer            = user32.NewProc("SetTimer")
	procShowWindow          = user32.NewProc("ShowWindow")
	procIsIconic            = user32.NewProc("IsIconic")
	procLoadCursorW         = user32.NewProc("LoadCursorW")
	procSetProcessDPIAware  = user32.NewProc("SetProcessDPIAware")
	procGetDC               = user32.NewProc("GetDC")
	procReleaseDC           = user32.NewProc("ReleaseDC")
	procKeybdEvent          = user32.NewProc("keybd_event")
	procGetModuleHandleW    = kernel32.NewProc("GetModuleHandleW")
	procCreateFontW         = gdi32.NewProc("CreateFontW")
	procCreateSolidBrush    = gdi32.NewProc("CreateSolidBrush")
	procSetTextColor        = gdi32.NewProc("SetTextColor")
	procSetBkColor          = gdi32.NewProc("SetBkColor")
	procGetDeviceCaps       = gdi32.NewProc("GetDeviceCaps")
)

const (
	wsPopup        = 0x80000000
	wsVisible      = 0x10000000
	wsChild        = 0x40000000
	wsClipChildren = 0x02000000
	wsTabStop      = 0x00010000
	wsBorder       = 0x00800000
	wsExTopmost    = 0x00000008
	wsExToolWindow = 0x00000080
	esUppercase    = 0x0008
	esAutoHScroll  = 0x0080
	ssCenter       = 0x0001
	bsDefPush      = 0x0001

	wmDestroy        = 0x0002
	wmClose          = 0x0010
	wmSetFont        = 0x0030
	wmKeyDown        = 0x0100
	wmCommand        = 0x0111
	wmSysCommand     = 0x0112
	wmTimer          = 0x0113
	wmCtlColorEdit   = 0x0133
	wmCtlColorStatic = 0x0138
	scClose          = 0xF060
	enChange         = 0x0300
	bnClicked        = 0
	emLimitText      = 0x00C5
	emSetReadOnly    = 0x00CF
	vkReturn         = 0x0D
	vkEscape         = 0x1B
	vkMenu           = 0x12
	keyEventfKeyUp   = 0x0002

	smCxScreen        = 0
	smCyScreen        = 1
	smXVirtualScreen  = 76
	smYVirtualScreen  = 77
	smCxVirtualScreen = 78
	smCyVirtualScreen = 79

	swpNoSize        = 0x0001
	swpNoMove        = 0x0002
	swpNoActivate    = 0x0010
	swpShowWindow    = 0x0040
	swRestore        = 9
	idcArrow         = 32512
	logPixelsY       = 90
	clearTypeQuality = 5

	idCode  = 101
	idName  = 102
	idStart = 103
)

var hwndTopmost = ^uintptr(0) // HWND_TOPMOST = (HWND)-1

func rgb(r, g, b uint32) uintptr { return uintptr(r | g<<8 | b<<16) }

type wndClassExW struct {
	size       uint32
	style      uint32
	wndProc    uintptr
	clsExtra   int32
	wndExtra   int32
	instance   uintptr
	icon       uintptr
	cursor     uintptr
	background uintptr
	menuName   *uint16
	className  *uint16
	iconSm     uintptr
}

type winMsg struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      struct{ x, y int32 }
	private uint32
}

// promptUI is the popup's state. One popup per process, driven from the thread
// that runs RunDesignerPrompt, so a package-level instance is enough.
type promptUI struct {
	known       map[string]string // code -> name
	allowEscape bool
	hwnd        uintptr
	code, name  uintptr
	hint        uintptr
	hintIsError bool
	autoFilled  bool // the name box holds a known code's name (read-only)
	bg, panelBg uintptr
	result      protocol.Designer
	done        bool
}

var (
	ui          *promptUI
	promptWndCB = syscall.NewCallback(promptWndProc)
)

// RunDesignerPrompt shows the popup and blocks until a designer is entered.
// known is the server's registry (a known code fills in its name). pcName is
// shown so the designer can tell which PC is asking. allowEscape is for testing
// only: it lets Esc close the popup without an answer.
func RunDesignerPrompt(known []protocol.Designer, pcName string, allowEscape bool) (protocol.Designer, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	procSetProcessDPIAware.Call()

	ui = &promptUI{known: map[string]string{}, allowEscape: allowEscape}
	for _, d := range known {
		ui.known[d.Code] = d.Name
	}
	inst, _, _ := procGetModuleHandleW.Call(0)
	ui.bg, _, _ = procCreateSolidBrush.Call(rgb(17, 24, 39))
	ui.panelBg = ui.bg
	cursor, _, _ := procLoadCursorW.Call(0, idcArrow)
	className, _ := windows.UTF16PtrFromString("ScrewLoggerDesignerPrompt")
	wc := wndClassExW{
		wndProc: promptWndCB, instance: inst, cursor: cursor,
		background: ui.bg, className: className,
	}
	wc.size = uint32(unsafe.Sizeof(wc))
	if r, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		return protocol.Designer{}, err
	}

	vx, vy := sysMetric(smXVirtualScreen), sysMetric(smYVirtualScreen)
	vw, vh := sysMetric(smCxVirtualScreen), sysMetric(smCyVirtualScreen)
	title, _ := windows.UTF16PtrFromString("ScrewLogger - who is using this PC?")
	hwnd, _, err := procCreateWindowExW.Call(wsExTopmost|wsExToolWindow, uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(title)), wsPopup|wsVisible|wsClipChildren,
		uintptr(vx), uintptr(vy), uintptr(vw), uintptr(vh), 0, 0, inst, 0)
	if hwnd == 0 {
		return protocol.Designer{}, err
	}
	ui.hwnd = hwnd

	// Layout: a column centered on the primary monitor (which starts at 0,0 in
	// virtual-screen coordinates; child positions are relative to the window).
	s := dpiScale()
	px := func(v float64) int32 { return int32(v * s) }
	colW := px(520)
	x0 := -vx + (sysMetric(smCxScreen)-colW)/2
	y := -vy + sysMetric(smCyScreen)/2 - px(200)

	fTitle := makeFont(px(34), 600)
	fText := makeFont(px(17), 400)
	fField := makeFont(px(24), 400)
	fButton := makeFont(px(19), 600)

	mk := func(class, text string, style uintptr, x, y, w, h int32, id uintptr, font uintptr) uintptr {
		c, _ := windows.UTF16PtrFromString(class)
		t, _ := windows.UTF16PtrFromString(text)
		h1, _, _ := procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(t)),
			wsChild|wsVisible|style, uintptr(x), uintptr(y), uintptr(w), uintptr(h), hwnd, id, inst, 0)
		procSendMessageW.Call(h1, wmSetFont, font, 1)
		return h1
	}
	sub := "Enter your designer code to start working."
	if pcName != "" {
		sub = "Enter your designer code to start working on " + pcName + "."
	}
	if allowEscape {
		sub += "  [TEST MODE - Esc closes]"
	}
	mk("STATIC", "Who is using this PC?", ssCenter, x0, y, colW, px(50), 0, fTitle)
	y += px(62)
	mk("STATIC", sub, ssCenter, x0, y, colW, px(48), 0, fText)
	y += px(66)
	mk("STATIC", "Designer code", 0, x0, y, colW, px(26), 0, fText)
	y += px(28)
	ui.code = mk("EDIT", "", wsBorder|wsTabStop|esUppercase|esAutoHScroll, x0, y, px(140), px(40), idCode, fField)
	procSendMessageW.Call(ui.code, emLimitText, protocol.DesignerCodeMax, 0)
	y += px(56)
	mk("STATIC", "Your name", 0, x0, y, colW, px(26), 0, fText)
	y += px(28)
	ui.name = mk("EDIT", "", wsBorder|wsTabStop|esAutoHScroll, x0, y, colW, px(40), idName, fField)
	procSendMessageW.Call(ui.name, emLimitText, protocol.DesignerNameMax, 0)
	y += px(54)
	ui.hint = mk("STATIC", "", 0, x0, y, colW, px(48), 0, fText)
	y += px(56)
	mk("BUTTON", "Start", bsDefPush|wsTabStop, x0+colW-px(160), y, px(160), px(46), idStart, fButton)
	ui.setHint("Type your 2-3 letter code, then press Enter.", false)

	procSetTimer.Call(hwnd, 1, 1000, 0)
	ui.bringToFront()
	procSetFocus.Call(ui.code)

	var m winMsg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		if m.message == wmKeyDown && m.wParam == vkReturn {
			ui.submit()
			continue
		}
		if m.message == wmKeyDown && m.wParam == vkEscape {
			if ui.allowEscape {
				procDestroyWindow.Call(hwnd)
			}
			continue
		}
		if r, _, _ := procIsDialogMessageW.Call(hwnd, uintptr(unsafe.Pointer(&m))); r != 0 {
			continue
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	if !ui.done {
		return protocol.Designer{}, errors.New("closed without an answer")
	}
	return ui.result, nil
}

func promptWndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	switch uint32(msg) {
	case wmClose:
		return 0 // no closing (Alt+F4)
	case wmSysCommand:
		if wParam&0xFFF0 == scClose {
			return 0
		}
	case wmTimer:
		ui.bringToFront()
		return 0
	case wmCommand:
		id, code := wParam&0xFFFF, (wParam>>16)&0xFFFF
		switch {
		case id == idCode && code == enChange:
			ui.codeChanged()
		case id == idStart && code == bnClicked:
			ui.submit()
		}
		return 0
	case wmCtlColorStatic, wmCtlColorEdit:
		hdc := wParam
		if uint32(msg) == wmCtlColorEdit {
			return 0 // default white edit box
		}
		color := rgb(229, 231, 235)
		if lParam == ui.hint {
			color = rgb(156, 163, 175)
			if ui.hintIsError {
				color = rgb(248, 113, 113)
			}
		}
		procSetTextColor.Call(hdc, color)
		procSetBkColor.Call(hdc, rgb(17, 24, 39))
		return ui.panelBg
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
}

// bringToFront keeps the popup restored, topmost, and (when Windows allows)
// focused. The Alt tap is the usual way for a background process to be allowed
// to take the foreground.
func (u *promptUI) bringToFront() {
	if r, _, _ := procIsIconic.Call(u.hwnd); r != 0 {
		procShowWindow.Call(u.hwnd, swRestore)
	}
	procSetWindowPos.Call(u.hwnd, hwndTopmost, 0, 0, 0, 0, swpNoMove|swpNoSize|swpNoActivate|swpShowWindow)
	if fg, _, _ := procGetForegroundWindow.Call(); fg != u.hwnd && !u.isChild(fg) {
		procKeybdEvent.Call(vkMenu, 0, 0, 0)
		procSetForegroundWindow.Call(u.hwnd)
		procKeybdEvent.Call(vkMenu, 0, keyEventfKeyUp, 0)
		procSetFocus.Call(u.code)
	}
}

func (u *promptUI) isChild(h uintptr) bool { return h != 0 && (h == u.code || h == u.name) }

// codeChanged fills in the name of a known code (read-only: a code keeps the
// name first registered with it) and frees the name box for a new code.
func (u *promptUI) codeChanged() {
	code := strings.ToUpper(strings.TrimSpace(controlText(u.code)))
	if name, ok := u.known[code]; ok {
		setText(u.name, name)
		procSendMessageW.Call(u.name, emSetReadOnly, 1, 0)
		u.autoFilled = true
		u.setHint("Welcome back, "+name+". Press Enter to start.", false)
		return
	}
	if u.autoFilled { // the code no longer matches: drop the filled-in name
		setText(u.name, "")
		procSendMessageW.Call(u.name, emSetReadOnly, 0, 0)
		u.autoFilled = false
	}
	if len(code) >= protocol.DesignerCodeMin {
		u.setHint("New code? Type your name too, then press Enter.", false)
	} else {
		u.setHint("Type your 2-3 letter code, then press Enter.", false)
	}
}

func (u *promptUI) submit() {
	code, err := protocol.NormalizeDesignerCode(controlText(u.code))
	if err != nil {
		u.setHint(capitalize(err.Error())+".", true)
		procSetFocus.Call(u.code)
		return
	}
	name, ok := u.known[code]
	if !ok {
		if name, err = protocol.NormalizeDesignerName(controlText(u.name)); err != nil {
			u.setHint(capitalize(err.Error())+".", true)
			procSetFocus.Call(u.name)
			return
		}
	}
	u.result, u.done = protocol.Designer{Code: code, Name: name}, true
	procDestroyWindow.Call(u.hwnd)
}

func (u *promptUI) setHint(text string, isError bool) {
	u.hintIsError = isError
	setText(u.hint, text)
}

func setText(hwnd uintptr, text string) {
	p, _ := windows.UTF16PtrFromString(text)
	procSetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(p)))
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func sysMetric(i uintptr) int32 {
	r, _, _ := procGetSystemMetrics.Call(i)
	return int32(r)
}

func dpiScale() float64 {
	dc, _, _ := procGetDC.Call(0)
	defer procReleaseDC.Call(0, dc)
	dpi, _, _ := procGetDeviceCaps.Call(dc, logPixelsY)
	if dpi == 0 {
		return 1
	}
	return float64(dpi) / 96
}

func makeFont(height int32, weight int32) uintptr {
	face, _ := windows.UTF16PtrFromString("Segoe UI")
	f, _, _ := procCreateFontW.Call(uintptr(-height), 0, 0, 0, uintptr(weight), 0, 0, 0, 1, 0, 0,
		clearTypeQuality, 0, uintptr(unsafe.Pointer(face)))
	return f
}
