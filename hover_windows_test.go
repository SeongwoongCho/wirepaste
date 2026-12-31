package main

import (
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// fakeTerminal plays the part of Windows Terminal: it answers through tables of functions, as COM objects do.
type fakeRange struct {
	methods  *[32]uintptr
	from, to int // letters of the screen, which has 80 in a row
}

var (
	fakeScreen = []string{"see src/main.go now", "a picture in /tmp/it's.png here"}
	fakeGrid   = grid{100, 50, 960, 20}
	fakeAlive  int
	fakeKept   []*fakeRange

	arrayCreate = oleaut32.NewProc("SafeArrayCreateVector")
	newString   = oleaut32.NewProc("SysAllocString")

	rangeMethods, patternMethods, listMethods [32]uintptr
)

func newFakeRange(from, to int) *fakeRange {
	r := &fakeRange{&rangeMethods, from, to}
	fakeKept = append(fakeKept, r) // Windows holds pointers that Go does not see
	fakeAlive++
	return r
}

func fakeTerminal() *com {
	release := syscall.NewCallback(func(*fakeRange) uintptr { fakeAlive--; return 0 })
	rangeMethods[comRelease], listMethods[comRelease] = release, release
	patternMethods[patternRangeFromPoint] = syscall.NewCallback(func(this, at uintptr, out **fakeRange) uintptr {
		x, y := int32(at), int32(at>>32)
		letter := int(y-50)/20*80 + int(x-100)/12
		*out = newFakeRange(letter, letter)
		return 0
	})
	patternMethods[patternVisibleRanges] = syscall.NewCallback(func(this uintptr, out **fakeRange) uintptr {
		*out = newFakeRange(0, 0)
		(*out).methods = &listMethods
		return 0
	})
	listMethods[rangesGet] = syscall.NewCallback(func(this, i uintptr, out **fakeRange) uintptr {
		*out = newFakeRange(0, 160)
		return 0
	})
	rangeMethods[rangeExpand] = syscall.NewCallback(func(r *fakeRange, unit uintptr) uintptr {
		size := map[uintptr]int{unitCharacter: 1, unitLine: 80}[unit]
		r.from -= r.from % size
		r.to = r.from + size
		return 0
	})
	rangeMethods[rangeMoveEndpoint] = syscall.NewCallback(func(r *fakeRange, end uintptr, other *fakeRange, otherEnd uintptr) uintptr {
		r.to = other.to
		return 0
	})
	rangeMethods[rangeRectangles] = syscall.NewCallback(func(r *fakeRange, out *uintptr) uintptr {
		const doubles = 5
		array, _, _ := arrayCreate.Call(doubles, 0, 4)
		var data *[4]float64
		arrayAccessData.Call(array, uintptr(unsafe.Pointer(&data)))
		*data = [4]float64{fakeGrid.left, fakeGrid.top, float64(r.to-r.from) * 12, fakeGrid.height}
		arrayUnaccess.Call(array)
		*out = array
		return 0
	})
	rangeMethods[rangeText] = syscall.NewCallback(func(r *fakeRange, most uintptr, out *uintptr) uintptr {
		line := fakeScreen[r.from/80]
		line += strings.Repeat(" ", 80-len(line))
		*out, _, _ = newString.Call(uintptr(unsafe.Pointer(wide(line[r.from%80 : r.from%80+r.to-r.from]))))
		return 0
	})
	pattern := newFakeRange(0, 0)
	pattern.methods = &patternMethods
	fakeAlive--
	return (*com)(unsafe.Pointer(pattern))
}

func TestReadTerminal(t *testing.T) {
	text := fakeTerminal()
	g, err := gridOf(text)
	if g != fakeGrid || err != nil {
		t.Fatal(g, err)
	}
	if got := textBetween(text, point{100 + 4*12 + 6, 60}, point{100 + 14*12 + 6, 60}); got != "src/main.go" {
		t.Errorf("read %q", got)
	}
	var h hit
	h.Cols = 80
	h.Marks = append(h.Marks, struct {
		Row, From, To int
		Text          string
	}{1, 13, 26, "/tmp/it's.png"})
	marks := g.verify(h, func(from, to point) string { return textBetween(text, from, to) })
	if want := []rect{{256, 70, 412, 90}}; !slices.Equal(marks, want) {
		t.Errorf("got %v, want %v", marks, want)
	}
	if fakeAlive != 0 {
		t.Error(fakeAlive, "objects were not released")
	}
}

// oneDesktop is shared, because Windows keeps one class of windows for the whole program.
var oneDesktop = sync.OnceValue(func() *desktop {
	ready := make(chan struct{})
	d := &desktop{app: &app{}, work: make(chan func(), 64)}
	go d.run(ready)
	<-ready
	return d
})

// The marks are windows that let every click through, unless they have something to open.
func TestMarks(t *testing.T) {
	d := oneDesktop()
	if d.hidden == 0 {
		t.Skip("no desktop here")
	}
	visible, windowRect, windowLong := user32.NewProc("IsWindowVisible"), user32.NewProc("GetWindowRect"), user32.NewProc("GetWindowLongW")
	shown := func() (list []rect) {
		d.wait(func() {
			for _, w := range d.marks {
				if yes, _, _ := visible.Call(w); yes != 0 {
					var r rect
					windowRect.Call(w, uintptr(unsafe.Pointer(&r)))
					list = append(list, r)
				}
				const extended, through = ^uintptr(19), 0x80000 | 0x20
				if style, _, _ := windowLong.Call(w, extended); style&through != through {
					t.Errorf("clicks do not go through: %#x", style)
				}
			}
		})
		return list
	}
	for _, want := range [][]rect{{{300, 200, 420, 220}, {100, 220, 160, 240}}, {{10, 20, 30, 45}}, nil, {{300, 200, 420, 220}}, nil} {
		d.wait(func() { d.mark(want, nil) })
		if got := shown(); !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	}
	front, _, _ := getForeground.Call()
	d.wait(func() { d.mark([]rect{{1, 1, 50, 50}}, nil) })
	if now, _, _ := getForeground.Call(); now != front {
		t.Error("the mark has taken the focus")
	}
	d.wait(func() { d.mark(nil, nil) })

	// With a click of their own they take it, and only once for a double click.
	sendMessage, windowRoot := user32.NewProc("SendMessageW"), func(p point) string {
		w, _, _ := windowFromPoint.Call(p.packed())
		return classOf(w)
	}
	opened := make(chan string, 9)
	places := []rect{{300, 200, 420, 220}, {100, 220, 160, 240}}
	d.wait(func() { d.mark(places, nil) })
	if got := windowRoot(point{310, 210}); got == markClass {
		t.Error("the mouse finds a mark that lets clicks through")
	}
	d.wait(func() { d.mark(places, func() { opened <- "this" }) })
	if got := windowRoot(point{110, 230}); got != markClass {
		t.Errorf("the mouse finds %q", got)
	}
	setCursorPos, mouse := user32.NewProc("SetCursorPos"), user32.NewProc("mouse_event")
	setCursorPos.Call(110, 230)
	const down, up, wheel = 0x2, 0x4, 0x20A
	for range 2 {
		mouse.Call(down, 0, 0, 0, 0)
		mouse.Call(up, 0, 0, 0, 0)
	}
	select {
	case <-opened:
	case <-time.After(3 * time.Second):
		t.Error("the click has opened nothing")
	}
	time.Sleep(300 * time.Millisecond)
	if n := len(opened); n != 0 {
		t.Error("a double click has opened it", n+1, "times")
	}
	if now, _, _ := getForeground.Call(); now != front {
		t.Error("the click has moved the focus")
	}
	sendMessage.Call(d.marks[0], wheel, 0, 0)
	if visible := windowRoot(point{310, 210}); visible == markClass {
		t.Error("the mark is in the way of the wheel")
	}
	d.wait(func() { d.mark(nil, nil) })
}

// Without a terminal nothing is found, and nothing breaks.
func TestWatchNothing(t *testing.T) {
	d := &desktop{app: &app{}, work: make(chan func(), 64)}
	h := startHover(d)
	h.set(true)
	time.Sleep(300 * time.Millisecond)
	h.set(false)
}

// A mark that takes clicks hides the terminal from Windows. The app still has to read what is under it.
func TestFindUnderMark(t *testing.T) {
	d := oneDesktop()
	if d.hidden == 0 {
		t.Skip("no desktop here")
	}
	var window uintptr
	const popup, visible = 0x80000000, 0x10000000
	d.wait(func() {
		window, _, _ = createWindow.Call(0, uintptr(unsafe.Pointer(wide("STATIC"))), 0, popup|visible, 50, 50, 600, 400, 0, 0, 0, 0)
		setForeground.Call(window)
	})
	defer d.wait(func() { destroyWindow.Call(window) })
	if front, _, _ := getForeground.Call(); front != window {
		t.Skip("the window did not come to the front")
	}
	h := &hover{d: d, told: map[string]bool{}, window: window, text: fakeTerminal()}
	fakeAlive++ // this one is released here
	before, text, at := fakeAlive, h.text, point{310, 210}
	rangeRelease := patternMethods[comRelease]
	patternMethods[comRelease] = rangeMethods[comRelease]
	defer func() { patternMethods[comRelease] = rangeRelease }()

	d.wait(func() { d.mark([]rect{{300, 200, 420, 220}}, func() {}) })
	if err := h.find(nil, at); err != nil || h.text != text || fakeAlive != before {
		t.Error("lost the terminal under the mark:", err)
	}
	d.wait(func() { d.mark(nil, nil) })
	d.wait(func() { d.mark([]rect{{300, 200, 420, 220}}, func() {}); destroyWindow.Call(window) })
	if h.find(nil, at); h.text != nil || fakeAlive != before-1 {
		t.Error("kept a terminal that is not in front any more")
	}
	d.wait(func() { d.mark(nil, nil) })
}
