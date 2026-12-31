//go:build linux

package main

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// While the user holds Alt, the app marks what an Alt+click would open. It only knows where on the terminal the mouse
// is, and asks here. The answer goes by the same rules as the click itself, see click.go.

// hit is what a click would open in one terminal. Several may be attached to the tmux servers of this account. The app
// finds out which one it sees by the text of the marks.
type hit struct {
	Cols   int       `json:"cols"` // the width of that terminal
	Target string    `json:"target"`
	Marks  []hitMark `json:"marks"`
}

// hitMark is one piece in a row of the terminal, from one column up to another one.
type hitMark struct {
	Row  int    `json:"row"`
	From int    `json:"from"`
	To   int    `json:"to"`
	Text string `json:"text"`
}

// across is the width of a terminal for the app, which does not know the number of columns.
const across = 1_000_000

func tmuxSays(ctx context.Context, socket string, args ...string) string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, "tmux", append([]string{"-u", "-S", socket}, args...)...).Output()
	return string(out)
}

type tmuxPane struct {
	id, dir                  string
	left, top, width, height int
	takesClicks, floats      bool
}

// hover answers "<place in the width> <row>".
func hover(ctx context.Context, place string) []hit {
	hits := []hit{}
	var x, row int
	if n, err := fmt.Sscan(place, &x, &row); n != 2 || err != nil || x < 0 || x >= across || row < 0 {
		return hits
	}
	for _, socket := range tmuxServers() {
		out := tmuxSays(ctx, socket, "list-keys", "-T", "root", ";",
			"list-clients", "-F", tabbed("client", "#{client_width}", "#{client_height}", "#{window_id}", "#{window_offset_x}", "#{window_offset_y}", "#{status}", "#{status-position}", "#{mouse}"), ";",
			"list-panes", "-a", "-F", tabbed("pane", "#{window_id}", "#{pane_id}", "#{pane_left}", "#{pane_top}", "#{pane_width}", "#{pane_height}",
				"#{&&:#{window_zoomed_flag},#{!=:#{pane_active},1}}#{pane_in_mode}", "#{mouse_any_flag}", "#{pane_floating_flag}", "#{pane_current_path}"))
		if !strings.Contains(out, "@wirepaste-link") { // Alt+click is not ours here
			continue
		}
		panes := map[string][]tmuxPane{}
		for _, f := range rows(out, "pane", 10) {
			if strings.Trim(f[6], "0") == "" { // neither hidden behind a zoomed one nor showing its history
				panes[f[0]] = append(panes[f[0]], tmuxPane{f[1], f[9], num(f[2]), num(f[3]), num(f[4]), num(f[5]), f[7] == "1", f[8] == "1"})
			}
		}
		seen := map[string]bool{}
		for _, f := range rows(out, "client", 8) {
			if key := strings.Join(f, " "); seen[key] || f[7] == "0" || f[7] == "off" {
				continue
			} else {
				seen[key] = true
			}
			cols, above := num(f[0]), 0
			if f[6] == "top" && f[5] != "off" {
				above = max(1, num(f[5]))
			}
			dx, dy := num(f[3]), num(f[4])-above // from the terminal to the window in it
			col, line := x*cols/across+dx, row+dy
			if row >= num(f[1]) {
				continue
			}
			var under *tmuxPane
			for _, p := range panes[f[2]] {
				if col >= p.left && col < p.left+p.width && line >= p.top && line < p.top+p.height && (under == nil || p.floats) {
					under = &p
				}
			}
			if under == nil {
				continue
			}
			target, marks := under.look(ctx, socket, col-under.left, line-under.top)
			if target == "" {
				continue
			}
			for i := range marks {
				m := &marks[i]
				m.Row += under.top - dy
				m.From, m.To = max(0, m.From+under.left-dx), min(cols, m.To+under.left-dx)
			}
			hits = append(hits, hit{cols, target, marks})
		}
	}
	return hits
}

func tabbed(fields ...string) string { return strings.Join(fields, "\t") }

// rows finds the lines that tabbed has made.
func rows(out, kind string, fields int) (list [][]string) {
	for _, line := range strings.Split(out, "\n") {
		if f := strings.SplitN(line, "\t", fields+1); f[0] == kind && len(f) == fields+1 {
			list = append(list, f[1:])
		}
	}
	return list
}

func num(s string) int { n, _ := strconv.Atoi(s); return n }

// look finds out what a click opens at a place in this pane.
func (p *tmuxPane) look(ctx context.Context, socket string, col, row int) (target string, marks []hitMark) {
	const around = 5 // a long name may go on in the next rows
	first := max(0, row-around)
	screen := tmuxSays(ctx, socket, "capture-pane", "-p", "-e", "-J", "-t", p.id, "-S", strconv.Itoa(first), "-E", strconv.Itoa(min(p.height-1, row+around)))
	at := first
	for _, line := range strings.Split(screen, "\n") {
		cells, last := cellsOf(line, p.width, at)
		at = last + 1
		if row > last {
			continue
		}
		for i, c := range cells {
			if c.row == row && col >= c.col && col < c.col+c.width {
				return p.target(cells, i)
			}
		}
		return "", nil
	}
	return "", nil
}

func (p *tmuxPane) target(cells []cell, i int) (string, []hitMark) {
	link := cells[i].link
	same := func(c cell) bool { return c.link == link }
	if link == "" {
		same = func(c cell) bool { return c.link == "" && !strings.Contains(separators, c.text) }
		if !same(cells[i]) { // tmux takes the word after it
			if i++; i == len(cells) || !same(cells[i]) {
				return "", nil
			}
		}
	}
	from, to := i, i+1
	for from > 0 && same(cells[from-1]) {
		from--
	}
	for to < len(cells) && same(cells[to]) {
		to++
	}
	word := ""
	for _, c := range cells[from:to] {
		word += c.text
	}
	if link == "" && p.takesClicks && !strings.ContainsAny(word, "/.") {
		return "", nil // the program gets this click
	}
	target, part, err := findTarget(p.dir, link, word)
	if err != nil {
		return "", nil
	}
	var marks []hitMark
	at := 0
	for _, c := range cells[from:to] {
		if at += len(c.text); link == "" && (at <= part[0] || at > part[1]) { // such as a Korean particle after the name
			continue
		}
		if n := len(marks); n == 0 || marks[n-1].Row != c.row {
			marks = append(marks, hitMark{Row: c.row, From: c.col})
		}
		m := &marks[len(marks)-1]
		m.To = c.col + c.width
		m.Text += c.text
	}
	return target, marks
}

// cell is what the terminal shows in one place, or in two for a wide letter.
type cell struct {
	text            string
	row, col, width int
	link            string
}

// cellsOf reads a line of capture-pane, with colors and links in it. A line that is wider than the pane goes on in the
// next row.
func cellsOf(line string, width, row int) (cells []cell, last int) {
	col, link := 0, ""
	for line != "" {
		if line[0] == 0x1b {
			var command string
			if command, line = escape(line); strings.HasPrefix(command, "]8;") {
				_, link, _ = strings.Cut(command[3:], ";")
			}
			continue
		}
		r, size := utf8.DecodeRuneInString(line)
		text, w := line[:size], runeWidth(r)
		line = line[size:]
		if w == 0 {
			if n := len(cells); n > 0 {
				cells[n-1].text += text
			}
			continue
		}
		if col+w > width {
			row, col = row+1, 0
		}
		cells = append(cells, cell{text, row, col, w, link})
		col += w
	}
	return cells, row
}

// escape takes a control sequence off the start of a line, and returns it without what starts and ends it.
func escape(line string) (command, rest string) {
	if len(line) > 1 && line[1] == ']' {
		end, after := strings.Index(line, "\x1b\\"), 2
		if bell := strings.IndexByte(line, 7); bell >= 0 && (end <= 0 || bell < end) {
			end, after = bell, 1
		}
		if end <= 0 {
			return "", ""
		}
		return line[1:end], line[end+after:]
	}
	if len(line) > 1 && line[1] == '[' {
		for i := 2; i < len(line); i++ {
			if line[i] >= '@' && line[i] <= '~' {
				return line[1 : i+1], line[i+1:]
			}
		}
		return "", ""
	}
	if len(line) > 2 && strings.IndexByte("()", line[1]) >= 0 { // another set of letters
		return "", line[3:]
	}
	return "", line[min(2, len(line)):]
}

var wideRunes = &unicode.RangeTable{
	R16: []unicode.Range16{{0x1100, 0x115F, 1}, {0x231A, 0x231B, 1}, {0x2E80, 0x303E, 1}, {0x3041, 0x4DBF, 1}, {0x4E00, 0xA4CF, 1}, {0xA960, 0xA97F, 1},
		{0xAC00, 0xD7A3, 1}, {0xF900, 0xFAFF, 1}, {0xFE30, 0xFE6F, 1}, {0xFF01, 0xFF60, 1}, {0xFFE0, 0xFFE6, 1}},
	R32: []unicode.Range32{{0x1F300, 0x1F64F, 1}, {0x1F680, 0x1F6FF, 1}, {0x1F900, 0x1F9FF, 1}, {0x20000, 0x3FFFD, 1}},
}

// runeWidth is close enough: where the terminal sees it in another way, the app finds another text there and marks nothing.
func runeWidth(r rune) int {
	switch {
	case r < 0x300:
		return 1
	case unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf), r >= 0x1160 && r <= 0x11FF:
		return 0
	case unicode.Is(wideRunes, r):
		return 2
	}
	return 1
}
