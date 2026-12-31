package main

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestGrid(t *testing.T) {
	g := grid{100, 50, 960, 20} // 80 columns of 12
	for _, c := range []struct {
		at          point
		across, row int
		ok          bool
	}{
		{point{100, 50}, 0, 0, true},
		{point{100 + 480, 50 + 45}, hoverAcross / 2, 2, true},
		{point{1059, 60}, 998_958, 0, true},
		{point{1060, 60}, 0, 0, false},
		{point{99, 60}, 0, 0, false},
		{point{200, 49}, 0, 0, false},
	} {
		if across, row, ok := g.place(c.at); across != c.across || row != c.row || ok != c.ok {
			t.Errorf("%v: %d %d %v", c.at, across, row, ok)
		}
	}
	if _, _, ok := (grid{}).place(point{0, 0}); ok {
		t.Error("a terminal without a size")
	}

	// A screen of 80 columns, on which a wide letter takes two of them.
	screen := []string{"see src/main.go now", "한한글글 /tmp/x"}
	read := func(from, to point) string {
		row := []rune(screen[(from.y-50)/20])
		if first, last := (from.x-100)/12, (to.x-100)/12; int(last) < len(row) && from.y == to.y {
			return string(row[first : last+1])
		}
		return ""
	}
	mark := func(cols, row, from, to int, text string) (h hit) {
		h.Cols = cols
		h.Marks = append(h.Marks, struct {
			Row, From, To int
			Text          string
		}{row, from, to, text})
		return h
	}
	if got, want := g.verify(mark(80, 0, 4, 15, "src/main.go"), read), []rect{{148, 50, 280, 70}}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	two := mark(80, 0, 4, 15, "src/main.go")
	two.Marks = append(two.Marks, mark(80, 1, 5, 11, "/tmp/x").Marks...)
	if got := g.verify(two, read); len(got) != 2 {
		t.Error("two rows:", got)
	}
	two.Marks[1].Text = "/tmp/y"
	for name, h := range map[string]hit{
		"another server":  mark(80, 0, 4, 15, "etc/main.go"),
		"another width":   mark(120, 0, 4, 15, "src/main.go"),
		"half of it":      two,
		"nothing there":   mark(80, 0, 30, 33, "abc"),
		"only blanks":     mark(80, 0, 3, 4, " "),
		"no width":        mark(0, 0, 4, 15, "src/main.go"),
		"outside":         mark(80, 0, 4, 81, "src/main.go"),
		"turned around":   mark(80, 0, 15, 4, "src/main.go"),
		"before the left": mark(80, 0, -1, 4, "src"),
		"above":           mark(80, -1, 4, 15, "src/main.go"),
	} {
		if got := g.verify(h, read); got != nil {
			t.Errorf("%s: marked %v", name, got)
		}
	}
}

func TestUnder(t *testing.T) {
	c, lines, out, _ := newTestConn(t)
	l := &Link{state: "connected", ctx: t.Context()}
	l.channel.conn = c
	off := &Link{state: "error", ctx: t.Context()}
	a := &app{links: []*Link{l, off}}
	if got := a.under(1, 2); got != nil {
		t.Error("asked although the setting is off")
	}
	openHere.Store(true)
	defer openHere.Store(false)
	go func() {
		lines.Scan()
		if want := "1 hover NTAwMDAwIDc"; lines.Text() != want { // 500000 7
			t.Errorf("asked %q", lines.Text())
		}
		answer := `[{"cols":80,"target":"/x","marks":[{"row":7,"from":1,"to":3,"text":"/x"}]},{"cols":80,"target":"https://example.com/"},` +
			`{"cols":80,"target":"http://localhost:3000/"},{"cols":80,"target":"file:///x"},{"cols":80,"target":""}]` + "\n"
		io.WriteString(out, "\n@@wirepaste \n"+piece("1", answer)+piece("1", ""))
		for lines.Scan() { // the next one gets no answer
		}
	}()
	text := ""
	for _, h := range a.under(500_000, 7) {
		text += h.Target + fmt.Sprint(h.Marks) + " "
		if h.link != l {
			t.Error("a click would not know the server")
		}
	}
	if want := "/x[{7 1 3 /x}] https://example.com/[] "; text != want {
		t.Errorf("got  %s\nwant %s", text, want)
	}
	begin := time.Now()
	if got := a.under(1, 1); got != nil || time.Since(begin) > 5*time.Second {
		t.Error("a server that does not answer:", got, time.Since(begin))
	}
	if strings.TrimSpace(text) == "" {
		t.Error("nothing")
	}
}
