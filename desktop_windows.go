package main

import (
	"log"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// desktop is what Windows shows of the app: the window, the icon next to the clock, and the paste key. The system wants
// all of it on one thread, which waits for messages in run.
type desktop struct {
	app    *app
	work   chan func() // for that thread
	hidden uintptr     // a window that nobody sees; it gets the messages
	small  uintptr     // the icon, in two sizes
	large  uintptr

	window  uintptr       // 0 while it is closed
	gone    chan struct{} // closed together with the window
	control *com          // ICoreWebView2Controller, once it is ready
	first   string        // the address to show then
	ready   *readyHandler // kept here, because WebView2 calls it later

	icon       bool   // it is next to the clock
	tip        string // what it says
	explorer   uint32 // the message that the taskbar has started again
	registered string // the paste key that comes to this app now

	hover     *hover
	marks     []uintptr // windows over what a click would open
	markOpens func()    // a click on them
}

var desk *desktop

const (
	wmDestroy         = 0x0002
	wmSize            = 0x0005
	wmSetFocus        = 0x0007
	wmClose           = 0x0010
	wmContextMenu     = 0x007B
	wmDPIChanged      = 0x02E0
	wmHotkey          = 0x0312
	wmClipboardUpdate = 0x031D
	wmUser            = 0x0400
	wmWork            = 0x8000 // there is something in desktop.work
	wmIcon            = 0x8001 // somebody uses the icon next to the clock
)

var (
	registerClass     = user32.NewProc("RegisterClassExW")
	createWindow      = user32.NewProc("CreateWindowExW")
	defWindowProc     = user32.NewProc("DefWindowProcW")
	destroyWindow     = user32.NewProc("DestroyWindow")
	getMessage        = user32.NewProc("GetMessageW")
	translateMessage  = user32.NewProc("TranslateMessage")
	dispatchMessage   = user32.NewProc("DispatchMessageW")
	postMessage       = user32.NewProc("PostMessageW")
	registerMessage   = user32.NewProc("RegisterWindowMessageW")
	showWindowProc    = user32.NewProc("ShowWindow")
	isIconic          = user32.NewProc("IsIconic")
	setForeground     = user32.NewProc("SetForegroundWindow")
	allowForeground   = user32.NewProc("AllowSetForegroundWindow")
	setWindowPos      = user32.NewProc("SetWindowPos")
	getClientRect     = user32.NewProc("GetClientRect")
	getSystemDPI      = user32.NewProc("GetDpiForSystem")
	getSystemMetrics  = user32.NewProc("GetSystemMetrics")
	systemParameters  = user32.NewProc("SystemParametersInfoW")
	loadImage         = user32.NewProc("LoadImageW")
	loadIcon          = user32.NewProc("LoadIconW")
	loadCursor        = user32.NewProc("LoadCursorW")
	createPopupMenu   = user32.NewProc("CreatePopupMenu")
	appendMenu        = user32.NewProc("AppendMenuW")
	trackPopupMenu    = user32.NewProc("TrackPopupMenu")
	destroyMenu       = user32.NewProc("DestroyMenu")
	listenToClipboard = user32.NewProc("AddClipboardFormatListener")
	setWinEventHook   = user32.NewProc("SetWinEventHook")

	getModuleHandle  = kernel32.NewProc("GetModuleHandleW")
	uiLanguage       = kernel32.NewProc("GetUserDefaultUILanguage")
	notifyIcon       = shell32.NewProc("Shell_NotifyIconW")
	registryValue    = advapi32.NewProc("RegGetValueW")
	createSolidBrush = syscall.NewLazyDLL("gdi32.dll").NewProc("CreateSolidBrush")
	windowAttribute  = syscall.NewLazyDLL("dwmapi.dll").NewProc("DwmSetWindowAttribute")
)

func wide(s string) *uint16 {
	p, _ := syscall.UTF16PtrFromString(s)
	return p
}

// startDesktop returns when the paste key works and the window can be opened.
func startDesktop(a *app) {
	d := &desktop{app: a, work: make(chan func(), 64)}
	ready := make(chan struct{})
	go d.run(ready)
	<-ready
	if d.hidden != 0 { // otherwise nobody is logged in at a screen, and the browser has to do
		desk = d
		desktopChanged()
	}
}

// do hands work to the thread of the windows.
func (d *desktop) do(f func()) {
	d.work <- f
	postMessage.Call(d.hidden, wmWork, 0, 0)
}

func (d *desktop) wait(f func()) {
	done := make(chan struct{})
	d.do(func() { f(); close(done) })
	<-done
}

func (d *desktop) run(ready chan struct{}) {
	runtime.LockOSThread()
	const apartment = 2
	coInitialize.Call(0, apartment)
	instance, _, _ := getModuleHandle.Call(0)
	const smallWidth, largeWidth = 49, 11
	d.small, d.large = appIcon(instance, smallWidth), appIcon(instance, largeWidth)

	const arrow = 32512
	cursor, _, _ := loadCursor.Call(0, arrow)
	color := uintptr(0xdce5e8) // the background of the page, as blue, green and red
	if dark() {
		color = 0x171a17
	}
	brush, _, _ := createSolidBrush.Call(color)
	class := windowClass{proc: syscall.NewCallback(d.message), instance: instance, icon: d.large, cursor: cursor, background: brush, name: wide(className), small: d.small}
	class.size = uint32(unsafe.Sizeof(class))
	registerClass.Call(uintptr(unsafe.Pointer(&class)))
	again, _, _ := registerMessage.Call(uintptr(unsafe.Pointer(wide("TaskbarCreated"))))
	d.explorer = uint32(again)
	d.hidden, _, _ = createWindow.Call(0, uintptr(unsafe.Pointer(wide(className))), uintptr(unsafe.Pointer(wide("wirepaste background"))), 0, 0, 0, 0, 0, 0, 0, instance, 0)
	d.hover = startHover(d)
	close(ready)
	if d.hidden == 0 {
		return
	}
	listenToClipboard.Call(d.hidden)
	const foreground = 3 // another window has come to the front
	setWinEventHook.Call(foreground, foreground, 0, syscall.NewCallback(func(hook, event, window, object, child, thread, at uintptr) uintptr {
		d.register()
		d.watchTerminal()
		return 0
	}), 0, 0, 0)

	var msg struct {
		window, message, w, l uintptr
		time                  uint32
		x, y                  int32
		_                     uint32
	}
	for {
		if more, _, _ := getMessage.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0); int32(more) <= 0 {
			return
		}
		translateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		dispatchMessage.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

const className = "wirepaste"

// windowClass is WNDCLASSEXW.
type windowClass struct {
	size, style                        uint32
	proc                               uintptr
	classExtra, windowExtra            int32
	instance, icon, cursor, background uintptr
	menu, name                         *uint16
	small                              uintptr
}

func appIcon(instance, metric uintptr) uintptr {
	const image, first, fallback = 1, 1, 32512
	size, _, _ := getSystemMetrics.Call(metric)
	icon, _, _ := loadImage.Call(instance, first, image, size, size, 0)
	if icon == 0 { // built without build.sh
		icon, _, _ = loadIcon.Call(0, fallback)
	}
	return icon
}

func dark() bool {
	const dword = 0x10
	light, size := uint32(1), uint32(4)
	registryValue.Call(uintptr(syscall.HKEY_CURRENT_USER), uintptr(unsafe.Pointer(wide(`Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`))),
		uintptr(unsafe.Pointer(wide("AppsUseLightTheme"))), dword, 0, uintptr(unsafe.Pointer(&light)), uintptr(unsafe.Pointer(&size)))
	return light == 0
}

func (d *desktop) korean() bool {
	if chosen := d.options().Language; chosen != "" {
		return chosen == "ko"
	}
	id, _, _ := uiLanguage.Call()
	return id&0x3FF == 0x12
}

func (d *desktop) message(window uintptr, message uint32, w uintptr, l uintptr) uintptr {
	switch {
	case message == wmWork:
		for {
			select {
			case f := <-d.work:
				f()
				continue
			default:
			}
			return 0
		}
	case message == wmHotkey:
		d.paste()
		return 0
	case message == wmClipboardUpdate:
		d.register()
		return 0
	case message == wmIcon:
		d.iconUsed(uint32(l) & 0xFFFF)
		return 0
	case message == d.explorer && window == d.hidden:
		d.icon = false
		d.refresh()
		return 0
	case window != d.window || window == 0:
	case message == wmSize:
		const minimized = 1
		if w == minimized && d.icon && d.options().HideMinimized {
			d.show(false)
		}
		d.fit(w != minimized)
	case message == wmDPIChanged:
		if r := *(**rect)(unsafe.Pointer(&l)); r != nil { // where the window should go on a screen with another scale
			const noOrder, noActivate = 0x4, 0x10
			setWindowPos.Call(window, 0, uintptr(r.left), uintptr(r.top), uintptr(r.right-r.left), uintptr(r.bottom-r.top), noOrder|noActivate)
		}
		return 0
	case message == wmSetFocus:
		d.focus()
		return 0
	case message == wmClose:
		d.closeWindow()
		return 0
	case message == wmDestroy: // by somebody else
		d.forget()
	}
	result, _, _ := defWindowProc.Call(window, uintptr(message), w, l)
	return result
}

func (d *desktop) options() settings {
	d.app.mu.Lock()
	defer d.app.mu.Unlock()
	return d.app.settings
}

// ---- the window

// showWindow opens the window of the app, or brings it to the front. It says false if there is none; then the page has
// to go to a browser.
func showWindow(url string) (ok bool) {
	if desk == nil {
		return false
	}
	desk.wait(func() { ok = desk.open(url) })
	return ok
}

func (d *desktop) open(url string) bool {
	if d.window != 0 {
		d.show(true)
		return true
	}
	library := webview()
	if library == nil {
		return false
	}
	const wantWidth, wantHeight, normalDPI = 780, 860, 96
	dpi, _, _ := getSystemDPI.Call()
	width, height := int32(wantWidth*dpi/normalDPI), int32(wantHeight*dpi/normalDPI)
	const workArea = 0x30
	var area rect
	if ok, _, _ := systemParameters.Call(workArea, 0, uintptr(unsafe.Pointer(&area)), 0); ok != 0 {
		width, height = min(width, area.right-area.left), min(height, area.bottom-area.top)
	}
	x, y := area.left+(area.right-area.left-width)/2, area.top+(area.bottom-area.top-height)/2
	const overlapped = 0x00CF0000
	instance, _, _ := getModuleHandle.Call(0)
	d.window, _, _ = createWindow.Call(0, uintptr(unsafe.Pointer(wide(className))), uintptr(unsafe.Pointer(wide("wirepaste"))), overlapped,
		uintptr(x), uintptr(y), uintptr(width), uintptr(height), 0, 0, instance, 0)
	if d.window == 0 {
		return false
	}
	d.gone, d.first = make(chan struct{}), url
	if dark() {
		const darkTitle = 20
		on := uint32(1)
		windowAttribute.Call(d.window, darkTitle, uintptr(unsafe.Pointer(&on)), 4)
	}
	if !d.load(library) {
		d.closeWindow()
		return false
	}
	d.show(true)
	return true
}

func (d *desktop) show(visible bool) {
	const hide, show, restore = 0, 5, 9
	if !visible {
		showWindowProc.Call(d.window, hide)
		return
	}
	how := uintptr(show)
	if small, _, _ := isIconic.Call(d.window); small != 0 {
		how = restore
	}
	showWindowProc.Call(d.window, how)
	setForeground.Call(d.window)
}

func (d *desktop) closeWindow() {
	window, control := d.window, d.control
	d.forget()
	if control != nil {
		control.call(controllerClose)
		control.call(comRelease)
	}
	if window != 0 {
		destroyWindow.Call(window)
	}
}

func (d *desktop) forget() {
	if d.window != 0 {
		close(d.gone)
	}
	d.window, d.control = 0, nil
}

// closeDesktop is for the end of the program: Windows would leave the icon there until somebody touches it.
func closeDesktop() {
	if desk != nil {
		desk.wait(func() {
			desk.hideIcon()
			desk.closeWindow()
		})
	}
}

// leave lets the user read the last words of the app after Uninstall, and deletes the program when it has ended. unread
// means that the window lists something to do by hand.
func leave(unread bool) {
	if desk != nil {
		var gone chan struct{}
		desk.wait(func() {
			if desk.hideIcon(); desk.window != 0 {
				gone = desk.gone
			}
		})
		if gone != nil {
			enough := time.After(3 * time.Second)
			if unread {
				enough = nil
			}
			select {
			case <-gone:
			case <-enough:
			}
		}
	}
	closeDesktop()
	deleteApp()
}

// passFocus lets the running app come to the front, because the user has just started this one.
func passFocus() {
	const anybody = 0xFFFFFFFF
	allowForeground.Call(anybody)
}

// ---- the icon next to the clock

type notifyIconData struct {
	size                uint32
	window              uintptr
	id, flags, callback uint32
	icon                uintptr
	tip                 [128]uint16
	state, stateMask    uint32
	info                [256]uint16
	version             uint32
	infoTitle           [64]uint16
	infoFlags           uint32
	guid                syscall.GUID
	balloon             uintptr
}

const (
	iconAdd, iconModify, iconDelete, iconVersion = 0, 1, 2, 4

	iconSelect    = wmUser     // a click
	iconKeySelect = wmUser + 1 // Enter or space
)

func (d *desktop) iconData() *notifyIconData {
	const message, icon, tip, showTip, version4 = 1, 2, 4, 0x80, 4
	n := &notifyIconData{window: d.hidden, id: 1, flags: message | icon | tip | showTip, callback: wmIcon, icon: d.small, version: version4}
	n.size = uint32(unsafe.Sizeof(*n))
	text, _ := syscall.UTF16FromString(d.tip)
	copy(n.tip[:len(n.tip)-1], text)
	return n
}

func (d *desktop) notify(what uintptr) bool {
	ok, _, _ := notifyIcon.Call(what, uintptr(unsafe.Pointer(d.iconData())))
	return ok != 0
}

func (d *desktop) hideIcon() {
	if d.icon {
		d.notify(iconDelete)
	}
	d.icon = false
}

// desktopChanged follows a change of the connections or the settings.
func desktopChanged() {
	if desk != nil {
		desk.do(desk.refresh)
	}
}

func (d *desktop) refresh() {
	d.register()
	d.watchTerminal()
	tip := "wirepaste"
	var live []string
	d.app.mu.Lock()
	links, gone := slices.Clone(d.app.links), d.app.gone
	d.app.mu.Unlock()
	for _, l := range links {
		if l.connected() {
			live = append(live, l.get().name())
		}
	}
	switch {
	case len(live) > 0:
		tip += ": " + strings.Join(live, ", ")
	case len(links) > 0 && d.korean():
		tip += ": 연결 안 됨"
	case len(links) > 0:
		tip += ": not connected"
	}
	changed := tip != d.tip
	d.tip = tip
	switch {
	case gone || d.options().NoTray:
		d.hideIcon()
	case !d.icon: // fails while the taskbar is still starting; it sends a message then
		if d.icon = d.notify(iconAdd); d.icon {
			d.notify(iconVersion)
		}
	case changed:
		d.notify(iconModify)
	}
}

func (d *desktop) iconUsed(event uint32) {
	const showItem, quitItem = 1, 2
	switch event {
	case iconSelect, iconKeySelect:
		d.openAgain()
	case wmContextMenu:
		show, quit := "Open wirepaste", "Quit"
		if d.korean() {
			show, quit = "wirepaste 열기", "종료"
		}
		menu, _, _ := createPopupMenu.Call()
		appendMenu.Call(menu, 0, showItem, uintptr(unsafe.Pointer(wide(show))))
		appendMenu.Call(menu, 0, quitItem, uintptr(unsafe.Pointer(wide(quit))))
		var at struct{ x, y int32 }
		getCursorPos.Call(uintptr(unsafe.Pointer(&at)))
		setForeground.Call(d.hidden) // or the menu would stay when the user clicks somewhere else
		const rightButton, answer = 0x2, 0x100
		item, _, _ := trackPopupMenu.Call(menu, rightButton|answer, uintptr(at.x), uintptr(at.y), 0, d.hidden, 0)
		destroyMenu.Call(menu)
		switch item {
		case showItem:
			d.openAgain()
		case quitItem:
			go d.app.quit()
		}
	}
}

func (d *desktop) openAgain() {
	if url := d.app.windowURL(); !d.open(url) {
		openURL(url)
	}
}

// ---- the window's inside

// WebView2 shows the page. It is a part of Windows 11, and Windows 10 got it with Edge. Microsoft's loader for it is a
// DLL that would have to come with this app; it does no more than this.
func webview() *syscall.LazyProc {
	for _, root := range []syscall.Handle{syscall.HKEY_LOCAL_MACHINE, syscall.HKEY_CURRENT_USER} {
		const text, in32bit = 0x2, 0x20000
		var folder [1024]uint16
		size := uint32(unsafe.Sizeof(folder))
		if code, _, _ := registryValue.Call(uintptr(root), uintptr(unsafe.Pointer(wide(`SOFTWARE\Microsoft\EdgeUpdate\ClientState\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}`))),
			uintptr(unsafe.Pointer(wide("EBWebView"))), text|in32bit, 0, uintptr(unsafe.Pointer(&folder)), uintptr(unsafe.Pointer(&size))); code != 0 {
			continue
		}
		file := syscall.UTF16ToString(folder[:]) + `\EBWebView\x64\EmbeddedBrowserWebView.dll`
		const besideIt = 8 // it needs other files from its own folder
		if h, _, _ := loadLibrary.Call(uintptr(unsafe.Pointer(wide(file))), 0, besideIt); h == 0 {
			continue
		}
		if p := syscall.NewLazyDLL(file).NewProc("CreateWebViewEnvironmentWithOptionsInternal"); p.Find() == nil {
			return p
		}
	}
	return nil
}

var loadLibrary = kernel32.NewProc("LoadLibraryExW")

// Places of the functions in their tables, from WebView2.h.
const (
	comAddRef, comRelease = 1, 2

	environmentCreateController = 3

	controllerPutVisible = 4
	controllerPutBounds  = 6
	controllerMoveFocus  = 12
	controllerClose      = 24
	controllerGetView    = 25

	viewGetSettings = 3
	viewNavigate    = 5

	settingsPutStatusBar = 10
	settingsPutDevTools  = 12
)

// readyHandler is a COM object. WebView2 calls it when it has made what it was asked for.
type readyHandler struct {
	methods *[4]uintptr
	id      syscall.GUID
	done    func(code uintptr, made *com)
}

var (
	unknown         = syscall.GUID{Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	environmentDone = syscall.GUID{Data1: 0x4E8A3389, Data2: 0xC9D8, Data3: 0x4BD2, Data4: [8]byte{0xB6, 0xB5, 0x12, 0x4F, 0xEE, 0x6C, 0xC1, 0x4D}}
	controllerDone  = syscall.GUID{Data1: 0x6C4819F3, Data2: 0xC9B7, Data3: 0x4260, Data4: [8]byte{0x81, 0x27, 0xC9, 0xF5, 0xBD, 0xE7, 0xF6, 0x8C}}

	readyMethods = [4]uintptr{
		syscall.NewCallback(func(h *readyHandler, id *syscall.GUID, out **readyHandler) uintptr {
			if *id != h.id && *id != unknown {
				const noInterface = 0x80004002
				*out = nil
				return noInterface
			}
			*out = h
			return 0
		}),
		syscall.NewCallback(func(h *readyHandler) uintptr { return 1 }), // desktop keeps it
		syscall.NewCallback(func(h *readyHandler) uintptr { return 1 }),
		syscall.NewCallback(func(h *readyHandler, code uintptr, made *com) uintptr { h.done(code, made); return 0 }),
	}
)

// load starts WebView2 in the new window. If that fails later on, the page goes to a browser after all.
func (d *desktop) load(create *syscall.LazyProc) bool {
	window := d.window
	failed := func(code uintptr, made *com) bool {
		if int32(code) >= 0 && made != nil {
			return false
		}
		if d.window == window { // and the user has not closed it
			log.Printf("the window stays empty (%#x), so the page goes to the browser", code)
			d.closeWindow()
			openURL(d.app.windowURL())
		}
		return true
	}
	d.ready = &readyHandler{&readyMethods, environmentDone, func(code uintptr, environment *com) {
		if failed(code, environment) || d.window != window {
			return
		}
		d.ready = &readyHandler{&readyMethods, controllerDone, func(code uintptr, control *com) {
			if failed(code, control) {
				return
			}
			if d.window != window { // closed in the meantime
				control.call(controllerClose)
				return
			}
			control.call(comAddRef)
			d.control = control
			var view, options *com
			control.call(controllerGetView, uintptr(unsafe.Pointer(&view)))
			if view == nil {
				failed(0, nil)
				return
			}
			defer view.call(comRelease)
			if view.call(viewGetSettings, uintptr(unsafe.Pointer(&options))); options != nil {
				options.call(settingsPutStatusBar, 0)
				options.call(settingsPutDevTools, 0)
				options.call(comRelease)
			}
			d.fit(true)
			view.call(viewNavigate, uintptr(unsafe.Pointer(wide(d.first))))
			d.focus()
			begin := time.Now().UnixNano()
			time.AfterFunc(20*time.Second, func() { // the part of WebView2 that draws the page can crash too
				d.do(func() {
					if d.app.looked.Load() < begin {
						failed(0, nil)
					}
				})
			})
		}}
		if err := environment.call(environmentCreateController, window, uintptr(unsafe.Pointer(d.ready))); err != nil {
			failed(uintptr(err.(syscall.Errno)), nil)
		}
	}}
	code, _, _ := create.Call(1, 0, uintptr(unsafe.Pointer(wide(webviewDir()))), 0, uintptr(unsafe.Pointer(d.ready)))
	return int32(code) >= 0
}

// fit makes the page as large as the window.
func (d *desktop) fit(visible bool) {
	if d.control == nil {
		return
	}
	if !visible {
		d.control.call(controllerPutVisible, 0)
		return
	}
	var r rect
	getClientRect.Call(d.window, uintptr(unsafe.Pointer(&r)))
	d.control.call(controllerPutBounds, uintptr(unsafe.Pointer(&r)))
	d.control.call(controllerPutVisible, 1)
}

func (d *desktop) focus() {
	if d.control != nil {
		const byProgram = 0
		d.control.call(controllerMoveFocus, byProgram)
	}
}
