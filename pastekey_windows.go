package main

import (
	"log"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// Windows Terminal keeps Ctrl+V for itself. If there is only an image in the clipboard, it has nothing to paste, and
// Claude Code never hears of the key. So the app takes the key at that moment and presses Alt+V instead, which every
// terminal passes on.
//
// It asks Windows for this one key, and only while a terminal is in front, an image is in the clipboard and a server is
// connected. There is no hook that would see other keys.

var (
	registerHotKey       = user32.NewProc("RegisterHotKey")
	unregisterHotKey     = user32.NewProc("UnregisterHotKey")
	sendInput            = user32.NewProc("SendInput")
	keyState             = user32.NewProc("GetAsyncKeyState")
	mapKey               = user32.NewProc("MapVirtualKeyW")
	getForeground        = user32.NewProc("GetForegroundWindow")
	getClassName         = user32.NewProc("GetClassNameW")
	getWindowThread      = user32.NewProc("GetWindowThreadProcessId")
	getCursorPos         = user32.NewProc("GetCursorPos")
	openProcess          = kernel32.NewProc("OpenProcess")
	queryFullProcessName = kernel32.NewProc("QueryFullProcessImageNameW")
)

const (
	keyShift, keyCtrl, keyAlt = 0x10, 0x11, 0x12

	hotkeyID = 1
	cfText   = 13 // CF_UNICODETEXT
)

// terminals maps programs to whether they keep Ctrl+V for themselves. In the others Ctrl+V already gets through, and
// programs such as vim use it. Those whose menu opens with Alt+V are missing.
var terminals = map[string]bool{
	"windowsterminal": true, "conemu": true, "conemu64": true, "console": true,
	"wezterm-gui": false, "alacritty": false, "mintty": false, "putty": false, "kitty": false, "hyper": false, "tabby": false, "rio": false,
}

// front names the program whose window is in front. The windows of the old console belong to whatever runs in them.
func front() string {
	window, _, _ := getForeground.Call()
	if window == 0 {
		return ""
	}
	if classOf(window) == "ConsoleWindowClass" {
		return "console"
	}
	var id uint32
	getWindowThread.Call(window, uintptr(unsafe.Pointer(&id)))
	const limitedInformation = 0x1000
	process, _, _ := openProcess.Call(limitedInformation, 0, uintptr(id))
	if process == 0 {
		return ""
	}
	defer syscall.CloseHandle(syscall.Handle(process))
	var name [1024]uint16
	size := uint32(len(name))
	if ok, _, _ := queryFullProcessName.Call(process, 0, uintptr(unsafe.Pointer(&name)), uintptr(unsafe.Pointer(&size))); ok == 0 {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(filepath.Base(syscall.UTF16ToString(name[:]))), ".exe")
}

func classOf(window uintptr) string {
	var name [257]uint16
	getClassName.Call(window, uintptr(unsafe.Pointer(&name)), uintptr(len(name)))
	return syscall.UTF16ToString(name[:])
}

// wanted says whether the paste key has to come to this app now. Text in the clipboard belongs to the terminal.
func (d *desktop) wanted(key string) bool {
	keeps, known := terminals[front()]
	if key == altV || !known || key == "ctrl+v" && (!keeps || available(cfText)) || !d.app.connected() {
		return false
	}
	mime, _ := clipboardType()
	return mime != ""
}

// register takes the paste key or gives it back.
func (d *desktop) register() {
	key := pasteKey()
	if !d.wanted(key) {
		key = ""
	}
	if key == d.registered {
		return
	}
	if d.registered != "" {
		unregisterHotKey.Call(d.hidden, hotkeyID)
		d.registered = ""
	}
	if key != "" {
		const noRepeat = 0x4000
		code, modifiers := virtualKey(key)
		if ok, _, err := registerHotKey.Call(d.hidden, hotkeyID, modifiers|noRepeat, code); ok == 0 {
			log.Println("paste key:", err) // another program has it
			return
		}
		d.registered = key
	}
}

// virtualKey translates "ctrl+v" for RegisterHotKey.
func virtualKey(key string) (code, modifiers uintptr) {
	for _, part := range strings.Split(key, "+") {
		number, err := strconv.Atoi(part[1:])
		switch {
		case part == "alt":
			modifiers |= 1
		case part == "ctrl":
			modifiers |= 2
		case part == "shift":
			modifiers |= 4
		case part[0] == 'f' && err == nil:
			code = uintptr(0x70 + number - 1)
		default:
			code = uintptr(strings.ToUpper(part)[0])
		}
	}
	return code, modifiers
}

type keyEvent struct {
	kind       uint32
	_          uint32
	code, scan uint16
	flags      uint32
	time       uint32
	extra      uintptr
	_          [8]byte
}

func keyEvents(events ...int) (list []keyEvent) {
	for _, e := range events { // negative: the key goes up
		const keyboard, up = 1, 2
		k := keyEvent{kind: keyboard, code: uint16(max(e, -e))}
		if e < 0 {
			k.flags = up
		}
		scan, _, _ := mapKey.Call(uintptr(k.code), 0)
		k.scan = uint16(scan)
		list = append(list, k)
	}
	return list
}

// pressAltV lists what to press while the user still holds the keys of another shortcut.
func pressAltV(ctrl, alt, shift bool) (events []int) {
	var again []int
	if ctrl {
		events, again = append(events, -keyCtrl), append(again, keyCtrl)
	}
	if shift {
		events, again = append(events, -keyShift), append(again, keyShift)
	}
	if alt {
		events = append(events, 'V', -'V')
	} else {
		events = append(events, keyAlt, 'V', -'V', -keyAlt)
	}
	return append(events, again...)
}

// paste runs when the user has pressed the paste key.
func (d *desktop) paste() {
	key := d.registered
	events := pressAltV(held(keyCtrl), held(keyAlt), held(keyShift))
	if key == "" || !d.wanted(key) { // another window has come to the front just now, and the key belongs there
		d.register()
		code, _ := virtualKey(pasteKey())
		events = []int{int(code), -int(code)}
	}
	list := keyEvents(events...)
	sendInput.Call(uintptr(len(list)), uintptr(unsafe.Pointer(&list[0])), unsafe.Sizeof(list[0]))
}
