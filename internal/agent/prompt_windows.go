//go:build windows

package agent

import (
	"errors"
	"runtime"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"

	"screwlogger/internal/protocol"
)

// The sign-in popup, styled like a UAC prompt: a translucent dark backdrop over
// every monitor (it swallows clicks, so the desktop behind cannot be used) and
// a small dialog centered on the primary monitor asking which designer is
// using the PC. Raw Win32 (the agent has no GUI toolkit). It cannot be closed
// — no close box, Alt+F4 and Esc are ignored, both windows re-assert
// themselves on top every second — until a valid code (and, for a code the
// server does not know yet, a name) is entered.
//
// The backdrop and the dialog are separate windows because a layered
// (translucent) window makes its child controls translucent too; the dialog is
// owned by the backdrop, which keeps it above it.

var (
	gdi32                          = windows.NewLazySystemDLL("gdi32.dll")
	procRegisterClassExW           = user32.NewProc("RegisterClassExW")
	procCreateWindowExW            = user32.NewProc("CreateWindowExW")
	procDefWindowProcW             = user32.NewProc("DefWindowProcW")
	procDestroyWindow              = user32.NewProc("DestroyWindow")
	procGetMessageW                = user32.NewProc("GetMessageW")
	procTranslateMessage           = user32.NewProc("TranslateMessage")
	procDispatchMessageW           = user32.NewProc("DispatchMessageW")
	procIsDialogMessageW           = user32.NewProc("IsDialogMessageW")
	procPostQuitMessage            = user32.NewProc("PostQuitMessage")
	procSetWindowTextW             = user32.NewProc("SetWindowTextW")
	procGetSystemMetrics           = user32.NewProc("GetSystemMetrics")
	procSetWindowPos               = user32.NewProc("SetWindowPos")
	procSetForegroundWindow        = user32.NewProc("SetForegroundWindow")
	procSetFocus                   = user32.NewProc("SetFocus")
	procSetTimer                   = user32.NewProc("SetTimer")
	procShowWindow                 = user32.NewProc("ShowWindow")
	procIsIconic                   = user32.NewProc("IsIconic")
	procLoadCursorW                = user32.NewProc("LoadCursorW")
	procSetProcessDPIAware         = user32.NewProc("SetProcessDPIAware")
	procSetLayeredWindowAttributes = user32.NewProc("SetLayeredWindowAttributes")
	procGetDC                      = user32.NewProc("GetDC")
	procReleaseDC                  = user32.NewProc("ReleaseDC")
	procKeybdEvent                 = user32.NewProc("keybd_event")
	procGetModuleHandleW           = kernel32.NewProc("GetModuleHandleW")
	procCreateFontW                = gdi32.NewProc("CreateFontW")
	procCreateSolidBrush           = gdi32.NewProc("CreateSolidBrush")
	procSetTextColor               = gdi32.NewProc("SetTextColor")
	procSetBkColor                 = gdi32.NewProc("SetBkColor")
	procGetDeviceCaps              = gdi32.NewProc("GetDeviceCaps")
)

const (
	wsPopup        = 0x80000000
	wsVisible      = 0x10000000
	wsChild        = 0x40000000
	wsBorder       = 0x00800000
	wsTabStop      = 0x00010000
	wsExTopmost    = 0x00000008
	wsExToolWindow = 0x00000080
	wsExLayered    = 0x00080000
	lwaAlpha       = 0x00000002
	esUppercase    = 0x0008
	esAutoHScroll  = 0x0080
	ssCenterImage  = 0x0200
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
	wmLButtonDown    = 0x0201
	scClose          = 0xF060
	enChange         = 0x0300
	bnClicked        = 0
	emLimitText      = 0x00C5
	emSetReadOnly    = 0x00CF
	emSetSel         = 0x00B1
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

	backdropAlpha = 150 // 0-255: how dark the dimmed desktop is

	idCode  = 101
	idName  = 102
	idStart = 103
)

var hwndTopmost = ^uintptr(0) // HWND_TOPMOST = (HWND)-1

func rgb(r, g, b uint32) uintptr { return uintptr(r | g<<8 | b<<16) }

// UAC-like palette: a blue header band over a light dialog body.
var (
	colorHeader   = rgb(30, 64, 120)
	colorBody     = rgb(249, 250, 251)
	colorText     = rgb(31, 41, 55)
	colorHint     = rgb(107, 114, 128)
	colorError    = rgb(220, 38, 38)
	colorOnHeader = rgb(255, 255, 255)
)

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
	backdrop    uintptr
	dialog      uintptr
	header      uintptr
	code, name  uintptr
	hint        uintptr
	hintIsError bool
	autoFilled  bool // the name box holds a known code's name (read-only)
	headerBrush uintptr
	bodyBrush   uintptr
	result      protocol.Designer
	done        bool
}

var (
	ui            *promptUI
	dialogWndCB   = syscall.NewCallback(dialogWndProc)
	backdropWndCB = syscall.NewCallback(backdropWndProc)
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
	cursor, _, _ := procLoadCursorW.Call(0, idcArrow)
	black, _, _ := procCreateSolidBrush.Call(rgb(0, 0, 0))
	ui.headerBrush, _, _ = procCreateSolidBrush.Call(colorHeader)
	ui.bodyBrush, _, _ = procCreateSolidBrush.Call(colorBody)

	backdropClass, err := registerClass("ScrewLoggerDesignerBackdrop", backdropWndCB, inst, cursor, black)
	if err != nil {
		return protocol.Designer{}, err
	}
	dialogClass, err := registerClass("ScrewLoggerDesignerPrompt", dialogWndCB, inst, cursor, ui.bodyBrush)
	if err != nil {
		return protocol.Designer{}, err
	}

	// Backdrop: every monitor, translucent black.
	vx, vy := sysMetric(smXVirtualScreen), sysMetric(smYVirtualScreen)
	vw, vh := sysMetric(smCxVirtualScreen), sysMetric(smCyVirtualScreen)
	ui.backdrop = createWindow(wsExTopmost|wsExToolWindow|wsExLayered, backdropClass, "", wsPopup,
		vx, vy, vw, vh, 0, 0, inst)
	if ui.backdrop == 0 {
		return protocol.Designer{}, errors.New("could not create the backdrop window")
	}
	procSetLayeredWindowAttributes.Call(ui.backdrop, 0, backdropAlpha, lwaAlpha)
	procShowWindow.Call(ui.backdrop, 5) // SW_SHOW

	// Dialog: small, centered on the primary monitor, owned by the backdrop.
	s := dpiScale()
	px := func(v float64) int32 { return int32(v * s) }
	w, h := px(460), px(352)
	dx, dy := (sysMetric(smCxScreen)-w)/2, (sysMetric(smCyScreen)-h)/2
	ui.dialog = createWindow(wsExTopmost|wsExToolWindow, dialogClass, "ScrewLogger", wsPopup|wsBorder|wsVisible,
		dx, dy, w, h, ui.backdrop, 0, inst)
	if ui.dialog == 0 {
		procDestroyWindow.Call(ui.backdrop)
		return protocol.Designer{}, errors.New("could not create the dialog window")
	}

	fTitle := makeFont(px(21), 600)
	fText := makeFont(px(15), 400)
	fField := makeFont(px(18), 400)
	fButton := makeFont(px(15), 600)
	mk := func(class, text string, style uintptr, x, y, cw, ch int32, id uintptr, font uintptr) uintptr {
		c := createWindow(0, class, text, wsChild|wsVisible|style, x, y, cw, ch, ui.dialog, id, inst)
		procSendMessageW.Call(c, wmSetFont, font, 1)
		return c
	}
	pad, inner := px(24), w-2*px(24)
	sub := "Enter your designer code to start working."
	if pcName != "" {
		sub = "Enter your designer code to start working on " + pcName + "."
	}
	if allowEscape {
		sub += "  [Test mode: Esc closes]"
	}
	ui.header = mk("STATIC", "   Who is using this PC?", ssCenterImage, 0, 0, w, px(60), 0, fTitle)
	mk("STATIC", sub, 0, pad, px(76), inner, px(40), 0, fText)
	mk("STATIC", "Designer code", 0, pad, px(124), inner, px(22), 0, fText)
	ui.code = mk("EDIT", "", wsBorder|wsTabStop|esUppercase|esAutoHScroll, pad, px(146), px(200), px(32), idCode, fField)
	procSendMessageW.Call(ui.code, emLimitText, protocol.DesignerCodeMax, 0)
	mk("STATIC", "Your name", 0, pad, px(188), inner, px(22), 0, fText)
	ui.name = mk("EDIT", "", wsBorder|wsTabStop|esAutoHScroll, pad, px(210), inner, px(32), idName, fField)
	procSendMessageW.Call(ui.name, emLimitText, protocol.DesignerNameMax, 0)
	ui.hint = mk("STATIC", "", 0, pad, px(252), inner, px(40), 0, fText)
	mk("BUTTON", "Start", bsDefPush|wsTabStop, w-pad-px(112), px(300), px(112), px(34), idStart, fButton)
	ui.setHint(codeHint, false)

	procSetTimer.Call(ui.dialog, 1, 1000, 0)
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
				procDestroyWindow.Call(ui.backdrop) // takes the owned dialog with it
			}
			continue
		}
		if r, _, _ := procIsDialogMessageW.Call(ui.dialog, uintptr(unsafe.Pointer(&m))); r != 0 {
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

const codeHint = "Type your designer code (2-10 characters, no spaces), then press Enter."

func dialogWndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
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
		case id == idName && code == enChange:
			ui.nameChanged()
		case id == idStart && code == bnClicked:
			ui.submit()
		}
		return 0
	case wmCtlColorEdit:
		return 0 // default white edit box
	case wmCtlColorStatic:
		hdc := wParam
		if lParam == ui.header {
			procSetTextColor.Call(hdc, colorOnHeader)
			procSetBkColor.Call(hdc, colorHeader)
			return ui.headerBrush
		}
		color := colorText
		if lParam == ui.hint {
			color = colorHint
			if ui.hintIsError {
				color = colorError
			}
		}
		procSetTextColor.Call(hdc, color)
		procSetBkColor.Call(hdc, colorBody)
		return ui.bodyBrush
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
}

// backdropWndProc: the dimmed desktop. It cannot be closed, and a click on it
// just brings the dialog back to the front.
func backdropWndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	switch uint32(msg) {
	case wmClose:
		return 0
	case wmSysCommand:
		if wParam&0xFFF0 == scClose {
			return 0
		}
	case wmLButtonDown:
		if ui.dialog != 0 {
			ui.bringToFront()
		}
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
}

// bringToFront keeps both windows restored, topmost (dialog above backdrop),
// and the dialog focused when Windows allows it. The Alt tap is the usual way
// for a background process to be allowed to take the foreground.
func (u *promptUI) bringToFront() {
	for _, h := range []uintptr{u.backdrop, u.dialog} {
		if r, _, _ := procIsIconic.Call(h); r != 0 {
			procShowWindow.Call(h, swRestore)
		}
		procSetWindowPos.Call(h, hwndTopmost, 0, 0, 0, 0, swpNoMove|swpNoSize|swpNoActivate|swpShowWindow)
	}
	if fg, _, _ := procGetForegroundWindow.Call(); fg != u.dialog && fg != u.code && fg != u.name {
		procKeybdEvent.Call(vkMenu, 0, 0, 0)
		procSetForegroundWindow.Call(u.dialog)
		procKeybdEvent.Call(vkMenu, 0, keyEventfKeyUp, 0)
		procSetFocus.Call(u.code)
	}
}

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
		u.setHint(codeHint, false)
	}
}

// nameChanged drops anything but letters and spaces as it is typed or pasted,
// so a digit or symbol never reaches the name box.
func (u *promptUI) nameChanged() {
	if u.autoFilled {
		return // a known code's stored name, read-only
	}
	text := controlText(u.name)
	clean := strings.Map(func(r rune) rune {
		if protocol.IsDesignerNameRune(r) {
			return r
		}
		return -1
	}, text)
	if clean == text {
		return
	}
	setText(u.name, clean) // re-enters here once, with nothing left to strip
	n := len(utf16.Encode([]rune(clean)))
	procSendMessageW.Call(u.name, emSetSel, uintptr(n), uintptr(n))
	u.setHint("Your name can contain only letters and spaces.", true)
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
	procDestroyWindow.Call(u.backdrop) // takes the owned dialog with it
}

func (u *promptUI) setHint(text string, isError bool) {
	u.hintIsError = isError
	setText(u.hint, text)
}

func registerClass(name string, proc, inst, cursor, background uintptr) (*uint16, error) {
	className, _ := windows.UTF16PtrFromString(name)
	wc := wndClassExW{wndProc: proc, instance: inst, cursor: cursor, background: background, className: className}
	wc.size = uint32(unsafe.Sizeof(wc))
	if r, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		return nil, err
	}
	return className, nil
}

func createWindow(exStyle uintptr, class any, text string, style uintptr, x, y, w, h int32, parent, id, inst uintptr) uintptr {
	var c *uint16
	switch v := class.(type) {
	case *uint16:
		c = v
	case string:
		c, _ = windows.UTF16PtrFromString(v)
	}
	t, _ := windows.UTF16PtrFromString(text)
	hwnd, _, _ := procCreateWindowExW.Call(exStyle, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(t)), style,
		uintptr(x), uintptr(y), uintptr(w), uintptr(h), parent, id, inst, 0)
	return hwnd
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
