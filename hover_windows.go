package main

import (
	"errors"
	"fmt"
	"log"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// While the user holds Alt over a Windows Terminal, the app marks what an Alt+click there would open. It has no keyboard
// hook: it looks whether Alt is down, and only while such a window is in front. The terminal tells where its rows are.
// The servers get the place of the mouse as a row and a column and answer what is there, see agent/hover.go. Which of
// them the terminal shows is decided here: the text of the answer has to be on the screen in that place.
//
// Alt+click goes through the mark to tmux. If the user has chosen Ctrl+click, the mark takes it: Windows Terminal never
// passes on Ctrl+click on a link, and refuses those to files.

type hover struct {
	d       *desktop
	on      atomic.Bool   // a Windows Terminal is in front, and there is a server to ask
	started chan struct{} // on has become true
	told    map[string]bool

	window uintptr // the terminal under the mark, which is the only thing that Windows finds there
	text   *com
}

// tell writes each thing into the log only once. Nothing of what is on the screen may be in it.
func (h *hover) tell(text string) {
	if !h.told[text] && len(h.told) < 20 {
		h.told[text] = true
		log.Println("highlight:", text)
	}
}

const (
	hoverTick  = 15 * time.Millisecond
	hoverPause = 40 * time.Millisecond  // between two questions
	hoverAgain = 250 * time.Millisecond // the screen may change under a mouse that stays
	hoverCalm  = 120 * time.Millisecond // Ctrl+C is over by then, and shows no mark
)

var (
	windowFromPoint = user32.NewProc("WindowFromPoint")
	getAncestor     = user32.NewProc("GetAncestor")
	setWindowLong   = user32.NewProc("SetWindowLongPtrW")
	setCapture      = user32.NewProc("SetCapture")
	releaseCapture  = user32.NewProc("ReleaseCapture")
	messageBeep     = user32.NewProc("MessageBeep")
	setLayered      = user32.NewProc("SetLayeredWindowAttributes")

	oleaut32         = syscall.NewLazyDLL("oleaut32.dll")
	freeString       = oleaut32.NewProc("SysFreeString")
	arrayDestroy     = oleaut32.NewProc("SafeArrayDestroy")
	arrayAccessData  = oleaut32.NewProc("SafeArrayAccessData")
	arrayUnaccess    = oleaut32.NewProc("SafeArrayUnaccessData")
	arrayUpperBound  = oleaut32.NewProc("SafeArrayGetUBound")
	uiAutomation     = syscall.GUID{Data1: 0xFF48DBA4, Data2: 0x60EF, Data3: 0x4201, Data4: [8]byte{0xAA, 0x87, 0x54, 0x10, 0x3E, 0xEF, 0x59, 0x4E}}
	uiAutomationType = syscall.GUID{Data1: 0x30CBE57D, Data2: 0xD9D0, Data3: 0x452A, Data4: [8]byte{0xAB, 0x13, 0x7A, 0xC5, 0xAC, 0x48, 0x25, 0xEE}}
	textPatternType  = syscall.GUID{Data1: 0x32EBA289, Data2: 0x3583, Data3: 0x42C9, Data4: [8]byte{0x9C, 0x59, 0x3B, 0x6D, 0x9A, 0x1E, 0x9B, 0x6A}}
)

// Places of the functions in their tables, from UIAutomationClient.h.
const (
	automationElementFromPoint = 7

	elementGetPatternAs = 14
	elementClassName    = 30

	patternRangeFromPoint = 3
	patternVisibleRanges  = 6

	rangesLength = 3
	rangesGet    = 4

	rangeExpand       = 6
	rangeRectangles   = 10
	rangeText         = 12
	rangeMoveEndpoint = 15
)

// packed is how Windows on x64 takes a point: both numbers in one.
func (p point) packed() uintptr { return uintptr(uint32(p.x)) | uintptr(uint32(p.y))<<32 }

func (h *hover) set(on bool) {
	if h.on.Swap(on) != on && on {
		select {
		case h.started <- struct{}{}:
		default:
		}
	}
}

// watchTerminal follows which window is in front, and whether there is a server to ask.
func (d *desktop) watchTerminal() {
	d.hover.set(openHere.Load() && front() == "windowsterminal" && d.app.connected())
}

func startHover(d *desktop) *hover {
	h := &hover{d: d, started: make(chan struct{}, 1), told: map[string]bool{}}
	go h.run()
	return h
}

func (h *hover) run() {
	runtime.LockOSThread()
	const multithreaded, inProcess = 0, 1
	coInitialize.Call(0, multithreaded)
	var automation *com
	for range h.started {
		if automation == nil {
			coCreateInstance.Call(uintptr(unsafe.Pointer(&uiAutomation)), 0, inProcess, uintptr(unsafe.Pointer(&uiAutomationType)), uintptr(unsafe.Pointer(&automation)))
			if automation == nil {
				h.tell("Windows has no UI Automation")
				return
			}
		}
		h.watch(automation)
	}
}

func held(key uintptr) bool { state, _, _ := keyState.Call(key); return state&0x8000 != 0 }

// watch runs while a terminal is in front.
func (h *hover) watch(automation *com) {
	var pressed, asked time.Time
	var first, last point // where the mouse was when the key went down, and at the last question
	var places []rect
	var open func()
	drawn, marked := true, false
	clear := func() {
		if marked {
			h.d.do(func() { h.d.mark(nil, nil) })
		}
		pressed, asked, drawn, marked = time.Time{}, time.Time{}, true, false
		h.forget()
	}
	defer clear()
	for ; h.on.Load(); time.Sleep(hoverTick) {
		if !clickKeyHeld() {
			clear()
			continue
		}
		var at point
		getCursorPos.Call(uintptr(unsafe.Pointer(&at)))
		if pressed.IsZero() {
			pressed, first = time.Now(), at
		}
		if age := time.Since(asked); age >= hoverAgain || at != last && age >= hoverPause {
			last, asked = at, time.Now()
			var err error
			if places, open, err = h.look(automation, at); err != nil {
				h.tell(err.Error())
			}
			drawn = false
		}
		if drawn || at == first && time.Since(pressed) < hoverCalm || !h.on.Load() || !clickKeyHeld() {
			continue
		}
		if places, open := places, open; len(places) > 0 || marked {
			h.d.do(func() { h.d.mark(places, open) })
		}
		drawn, marked = true, len(places) > 0
	}
}

// clickKeyHeld tells whether the key for the click is down, and no other one of its kind. AltGr is Ctrl and Alt.
func clickKeyHeld() bool {
	ctrl := openClick() == "ctrl"
	return held(keyCtrl) == ctrl && held(keyAlt) != ctrl && !held(keyShift)
}

func (h *hover) forget() {
	if h.text != nil {
		h.text.call(comRelease)
	}
	h.window, h.text = 0, nil
}

// find gets the terminal under the mouse. h.text is nil if there is none.
func (h *hover) find(automation *com, at point) (err error) {
	const root = 2
	window, _, _ := windowFromPoint.Call(at.packed())
	window, _, _ = getAncestor.Call(window, root)
	front, _, _ := getForeground.Call()
	if classOf(window) == markClass {
		window = h.window
	} else {
		h.forget()
	}
	if window == 0 || window != front {
		h.forget()
	} else if h.text == nil {
		h.window = window
		h.text, err = terminalAt(automation, at)
	}
	return err
}

// look returns the places on the screen to mark while the mouse is at this one. open is nil if the click goes to tmux.
func (h *hover) look(automation *com, at point) (places []rect, open func(), _ error) {
	if err := h.find(automation, at); err != nil || h.text == nil {
		return nil, nil, err
	}
	text := h.text
	g, err := gridOf(text)
	if err != nil {
		return nil, nil, err
	}
	across, row, ok := g.place(at)
	if !ok {
		return nil, nil, nil
	}
	hits := h.d.app.under(across, row)
	for _, hit := range hits {
		if marks := g.verify(hit, func(from, to point) string { return textBetween(text, from, to) }); marks != nil {
			h.tell("the first mark")
			if openClick() == "ctrl" {
				open = func() { hit.link.openMarked(hit.Target) }
			}
			return marks, open, nil
		}
	}
	if len(hits) > 0 {
		h.tell(fmt.Sprintf("a server knows something to open, but the terminal shows another text there (%.1f x %.1f, %d columns)", g.width, g.height, hits[0].Cols))
	}
	return nil, nil, nil
}

// openMarked opens what the user has clicked on a mark.
func (l *Link) openMarked(target string) {
	if answer := l.openTarget(l.ctx, target); answer != "ok" {
		log.Println("the click on the mark opened nothing:", answer)
		messageBeep.Call(0)
	}
}

// terminalAt returns the text of the terminal under the mouse, as IUIAutomationTextPattern. It is nil over anything else,
// such as the tabs.
func terminalAt(automation *com, at point) (*com, error) {
	var element, text *com
	if err := automation.call(automationElementFromPoint, at.packed(), uintptr(unsafe.Pointer(&element))); err != nil || element == nil {
		return nil, err
	}
	defer element.call(comRelease)
	var class *uint16
	element.call(elementClassName, uintptr(unsafe.Pointer(&class)))
	if name := takeString(class); name != "TermControl" {
		return nil, fmt.Errorf("the mouse is over %.40q", name)
	}
	const textPattern = 10014
	err := element.call(elementGetPatternAs, textPattern, uintptr(unsafe.Pointer(&textPatternType)), uintptr(unsafe.Pointer(&text)))
	if err == nil && text == nil {
		err = errors.New("the terminal does not tell its text")
	}
	return text, err
}

// takeString reads a BSTR and frees it.
func takeString(s *uint16) string {
	if s == nil {
		return ""
	}
	defer freeString.Call(uintptr(unsafe.Pointer(s)))
	bytes := *(*uint32)(unsafe.Add(unsafe.Pointer(s), -4))
	return syscall.UTF16ToString(unsafe.Slice(s, bytes/2))
}

const unitCharacter, unitLine = 0, 3

// gridOf measures the first row on the screen.
func gridOf(text *com) (g grid, err error) {
	var ranges, first, box *com
	if err := text.call(patternVisibleRanges, uintptr(unsafe.Pointer(&ranges))); err != nil || ranges == nil {
		return g, errors.Join(errors.New("the terminal does not tell what is visible"), err)
	}
	defer ranges.call(comRelease)
	ranges.call(rangesGet, 0, uintptr(unsafe.Pointer(&first)))
	if first == nil {
		return g, errors.New("nothing is visible in the terminal")
	}
	defer first.call(comRelease)
	first.call(rangeExpand, unitLine)
	if err := first.call(rangeRectangles, uintptr(unsafe.Pointer(&box))); err != nil || box == nil {
		return g, errors.Join(errors.New("the terminal does not tell where its rows are"), err)
	}
	array := uintptr(unsafe.Pointer(box)) // it is a SAFEARRAY, and not an object
	defer arrayDestroy.Call(array)
	var last int32
	var data *[4]float64
	arrayUpperBound.Call(array, 1, uintptr(unsafe.Pointer(&last)))
	if last < 3 {
		return g, errors.New("the first row of the terminal is nowhere")
	}
	arrayAccessData.Call(array, uintptr(unsafe.Pointer(&data)))
	if data == nil {
		return g, errors.New("the first row of the terminal cannot be read")
	}
	defer arrayUnaccess.Call(array)
	return grid{data[0], data[1], data[2], data[3]}, nil
}

// textBetween reads what the terminal shows from one letter to another one.
func textBetween(text *com, from, to point) string {
	var first, last *com
	text.call(patternRangeFromPoint, from.packed(), uintptr(unsafe.Pointer(&first)))
	if first == nil {
		return ""
	}
	defer first.call(comRelease)
	text.call(patternRangeFromPoint, to.packed(), uintptr(unsafe.Pointer(&last)))
	if last == nil {
		return ""
	}
	defer last.call(comRelease)
	const end, everything = 1, ^uintptr(0)
	last.call(rangeExpand, unitCharacter)
	if first.call(rangeMoveEndpoint, end, uintptr(unsafe.Pointer(last)), end) != nil {
		return ""
	}
	var s *uint16
	first.call(rangeText, everything, uintptr(unsafe.Pointer(&s)))
	return takeString(s)
}

// ---- the marks, on the thread of the windows ----

const markClass = "wirepaste mark"

// mark lays a colored glass over these places, and takes all others away. A click on it runs open, or goes through it if
// that is nil.
func (d *desktop) mark(places []rect, open func()) {
	const (
		popup                                              = 0x80000000
		layered, clickThrough, topmost, noTaskbar, noFocus = 0x80000, 0x20, 0x8, 0x80, 0x08000000
		byAlpha, strength                                  = 2, 80
		hide, noActivate, visible                          = 0, 0x10, 0x40
		extendedStyle                                      = ^uintptr(19) // -20
	)
	d.markOpens = open
	instance, _, _ := getModuleHandle.Call(0)
	if d.marks == nil && len(places) > 0 {
		const (
			orange       = 0x1f48d9 // blue, green and red
			hand         = 32649
			doubleClicks = 0x8 // the second click is another message then, and does not open it again
		)
		brush, _, _ := createSolidBrush.Call(orange)
		cursor, _, _ := loadCursor.Call(0, hand)
		class := windowClass{style: doubleClicks, proc: syscall.NewCallback(d.markMessage), instance: instance, cursor: cursor, background: brush, name: wide(markClass)}
		class.size = uint32(unsafe.Sizeof(class))
		registerClass.Call(uintptr(unsafe.Pointer(&class)))
	}
	for len(d.marks) < len(places) {
		window, _, err := createWindow.Call(layered|clickThrough|topmost|noTaskbar|noFocus, uintptr(unsafe.Pointer(wide(markClass))), 0, popup, 0, 0, 0, 0, 0, 0, instance, 0)
		if window == 0 {
			log.Println("highlight:", err)
			return
		}
		setLayered.Call(window, 0, strength, byAlpha)
		d.marks = append(d.marks, window)
	}
	const top = ^uintptr(0)
	for i, window := range d.marks {
		if i >= len(places) {
			showWindowProc.Call(window, hide)
			continue
		}
		style := uintptr(layered | clickThrough | topmost | noTaskbar | noFocus)
		if open != nil {
			style &^= clickThrough
		}
		setWindowLong.Call(window, extendedStyle, style)
		p := places[i]
		setWindowPos.Call(window, top, uintptr(p.left), uintptr(p.top), uintptr(p.right-p.left), uintptr(p.bottom-p.top), noActivate|visible)
	}
}

// markMessage is for marks that take the click.
func (d *desktop) markMessage(window uintptr, message uint32, w uintptr, l uintptr) uintptr {
	const (
		mouseActivate, noActivate = 0x21, 3
		leftDown, leftUp          = 0x201, 0x202
		rightDown, middleDown     = 0x204, 0x207
		wheel, wheelAcross        = 0x20A, 0x20E
	)
	switch message {
	case mouseActivate:
		return noActivate
	case leftDown:
		setCapture.Call(window) // the terminal must not see half a click
		if d.markOpens != nil {
			go d.markOpens()
		}
		return 0
	case leftUp:
		releaseCapture.Call()
		return 0
	case wheel, wheelAcross: // Ctrl and the wheel make the letters of the terminal bigger
		d.mark(nil, nil)
		front, _, _ := getForeground.Call()
		postMessage.Call(front, uintptr(message), w, l)
		return 0
	case rightDown, middleDown:
		d.mark(nil, nil)
		return 0
	}
	result, _, _ := defWindowProc.Call(window, uintptr(message), w, l)
	return result
}
