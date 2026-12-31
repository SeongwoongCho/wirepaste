package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"time"
	"unicode"
)

// This is the part of the highlight that does not depend on the system, see hover_windows.go.

const (
	hoverAcross = 1_000_000              // the width of a terminal for the server, which knows the number of columns
	hoverWait   = 700 * time.Millisecond // for the servers
)

// hit is what a click would open, from agent/hover.go.
type hit struct {
	Cols   int    `json:"cols"`
	Target string `json:"target"`
	Marks  []struct {
		Row, From, To int
		Text          string
	} `json:"marks"`
	link *Link
}

// under asks all servers what a click at this place would open.
func (a *app) under(across, row int) (hits []hit) {
	if !openHere.Load() {
		return nil
	}
	a.mu.Lock()
	links := append([]*Link{}, a.links...)
	a.mu.Unlock()
	var mu sync.Mutex
	var all sync.WaitGroup
	for _, l := range links {
		if !l.connected() {
			continue
		}
		all.Add(1)
		go func() {
			defer all.Done()
			ctx, cancel := context.WithTimeout(l.ctx, hoverWait)
			defer cancel()
			var found []hit
			if l.ask(ctx, "hover", fmt.Sprint(across, row), func(from io.Reader) error {
				data, err := io.ReadAll(io.LimitReader(from, 1<<20))
				if err != nil {
					return err
				}
				return json.Unmarshal(data, &found)
			}) != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for _, h := range found {
				if _, _, refused := webAddress(h.Target); strings.HasPrefix(h.Target, "/") || refused == "" {
					h.link = l
					hits = append(hits, h)
				}
			}
		}()
	}
	all.Wait()
	return hits
}

// grid is where the first row of a terminal is on the screen. The others follow below it.
type grid struct{ left, top, width, height float64 }

// place tells in which row a point is, and how far across it.
func (g grid) place(at point) (across, row int, ok bool) {
	x, y := (float64(at.x)-g.left)/g.width, (float64(at.y)-g.top)/g.height
	if !(g.width > 0 && g.height > 0 && x >= 0 && x < 1 && y >= 0 && y < 10_000) {
		return 0, 0, false
	}
	return int(x * hoverAcross), int(y), true
}

// verify returns the places on the screen that the marks stand for, if the terminal shows their text there. It may show
// another server, or something else altogether. read returns what is between the middles of two letters.
func (g grid) verify(h hit, read func(from, to point) string) (places []rect) {
	if h.Cols <= 0 || len(h.Marks) > 20 {
		return nil
	}
	letter := g.width / float64(h.Cols)
	for _, m := range h.Marks {
		if m.From < 0 || m.To <= m.From || m.To > h.Cols || m.Row < 0 || m.Row >= 10_000 {
			return nil
		}
		top := g.top + float64(m.Row)*g.height
		middle := func(col float64) point {
			return point{int32(g.left + col*letter), int32(top + g.height/2)}
		}
		if !sameText(read(middle(float64(m.From)+0.5), middle(float64(m.To)-0.5)), m.Text) {
			return nil
		}
		places = append(places, rect{int32(math.Round(g.left + float64(m.From)*letter)), int32(math.Round(top)),
			int32(math.Round(g.left + float64(m.To)*letter)), int32(math.Round(top + g.height))})
	}
	return places
}

func sameText(a, b string) bool {
	letters := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) || !unicode.IsPrint(r) {
				return -1
			}
			return r
		}, s)
	}
	a, b = letters(a), letters(b)
	return a != "" && a == b
}

type point struct{ x, y int32 }

type rect struct{ left, top, right, bottom int32 }
