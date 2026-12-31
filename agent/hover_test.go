//go:build linux

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCells(t *testing.T) {
	cells, last := cellsOf("\x1b[1;31mab\x1b[0m한\x1b]8;id=1;file:///x\x1b\\e\u0301f\x1b]8;;\x07\x0e\x1b(Bz", 5, 3)
	text := ""
	for _, c := range cells {
		text += fmt.Sprintf("%s@%d,%d+%d%s ", c.text, c.row, c.col, c.width, c.link)
	}
	if want := "a@3,0+1 b@3,1+1 한@3,2+2 e\u0301@3,4+1file:///x f@4,0+1file:///x \x0e@4,1+1 z@4,2+1 "; text != want || last != 4 {
		t.Errorf("got  %q\nwant %q", text, want)
	}
	for _, broken := range []string{"\x1b", "\x1b]8;;x", "\x1b[1", "\x1b(", "\xff\x1b]", "\x1b]\x1b\\"} {
		cellsOf(broken, 5, 0)
	}
}

// What is marked has to be what a click opens there, and has to be on the screen in that place. As in TestClickInTmux,
// an outer tmux is the terminal.
func TestHoverLikeClick(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("no tmux here")
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	write := func(name, text string) {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755)
		os.WriteFile(filepath.Join(dir, name), []byte(text), 0o755)
	}
	long := "a-long-name-" + strings.Repeat("0123456789", 6) + "/end.txt"
	for _, name := range []string{"src/main.go", "보고서/결과.md", long, "right/only.txt", "left/only.txt"} {
		write(name, "")
	}
	write(opener, "#!/bin/sh\nprintf '%s\\n' \"$2\" \"$3\" \"$4\" > \"${0%/*}/click.new\"; mv \"${0%/*}/click.new\" \"${0%/*}/click\"\n")
	write("screen", "src nothing src/main.go:12, (src/main.go) \x1b[1;34msrc\x1b[0m/main.go\n"+
		"\x1b]8;;file://"+dir+"/src/main.go\x1b\\a link 한글\x1b]8;;\x1b\\ 보고서/결과.md에서 https://example.com/a?b=1#c.\n"+
		"xxxxxxxxxxxxxxxxxx "+long+" after\n"+
		"and/or e.g. http://localhost:3000/x\n")
	write("conf", "set -g mouse on\nset -g status-position top\nset -as terminal-features ',*:hyperlinks'\n")
	tmux := func(server string, args ...string) string {
		cmd := exec.Command("tmux", append([]string{"-u", "-L", server, "-f", filepath.Join(dir, "conf")}, args...)...)
		cmd.Env = append(os.Environ(), "LANG=C.UTF-8", "TERM=xterm-256color")
		cmd.Dir = dir
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	t.Cleanup(func() { tmux("outer", "kill-server"); tmux("inner", "kill-server") })
	const cols = 120
	tmux("inner", "new-session", "-d", "-x", "120", "-y", "20", "cd left; cat ../screen; exec cat")
	tmux("inner", "split-window", "-h", "-l", "70", "cat screen; exec cat") // this one is in front
	tmux("outer", "new-session", "-d", "-x", "120", "-y", "20", "env -u TMUX tmux -L inner attach")
	screen := func() string { // tmux draws everything again after a click, so wait until that is over
		for last, end := "", time.Now().Add(5*time.Second); ; time.Sleep(60 * time.Millisecond) {
			now := tmux("outer", "capture-pane", "-p")
			if now == last || time.Now().After(end) {
				return now
			}
			last = now
		}
	}
	until(t, "the screen is there", func() bool { return strings.Count(screen(), "localhost") == 2 })
	at := func(col, row int) []hit { return hover(context.Background(), fmt.Sprint((2*col+1)*across/cols/2, row)) }
	if got := at(52, 1); len(got) != 0 {
		t.Error("marked without the binding:", got)
	}
	bindClick(filepath.Join(dir, program), "")

	// shown reads the terminal, as the app does.
	shown := func(m hitMark) (text string) {
		cells, _ := cellsOf(strings.Split(screen(), "\n")[m.Row], cols, 0)
		for _, c := range cells {
			if c.col >= m.From && c.col < m.To {
				text += c.text
			}
		}
		return text
	}
	lastMark := ""
	compare := func(col, row int) string {
		t.Helper()
		time.Sleep(320 * time.Millisecond) // or tmux takes it for a double click
		os.Remove(filepath.Join(dir, "click"))
		for _, end := range []string{"M", "m"} {
			tmux("outer", "send-keys", "-l", fmt.Sprintf("\x1b[<8;%d;%d%s", col+1, row+1, end))
		}
		want := ""
		for wait := 0; wait < 8 && want == ""; wait++ {
			time.Sleep(50 * time.Millisecond)
			if data, err := os.ReadFile(filepath.Join(dir, "click")); err == nil {
				f := strings.Split(string(data), "\n")
				want, _, _ = findTarget(f[0][1:], f[1][1:], f[2][1:])
			}
		}
		got, hits := "", at(col, row)
		lastMark = ""
		if len(hits) > 0 {
			got = hits[0].Target
			under := false
			for _, m := range hits[0].Marks {
				if s := shown(m); s != m.Text || hits[0].Cols != cols {
					t.Errorf("%d,%d: marks %q where the terminal shows %q", col, row, m.Text, s)
				}
				under = under || m.Row == row && col+1 >= m.From && col < m.To
				lastMark += m.Text
			}
			if !under && !strings.HasSuffix(lastMark, "결과.md") { // the particle after it is not marked
				t.Errorf("%d,%d: the mark is somewhere else: %+v", col, row, hits)
			}
		}
		if got != want || len(hits) > 1 {
			t.Errorf("%d,%d: marks %q, but a click opens %q", col, row, got, want)
		}
		return got
	}
	find := func(text string, from, skip int) (col, row int) {
		for row, line := range strings.Split(screen(), "\n") {
			cells, _ := cellsOf(line, cols, 0)
			for i, c := range cells {
				rest := ""
				for _, c := range cells[i:min(len(cells), i+len(text))] {
					rest += c.text
				}
				if c.col >= from && strings.HasPrefix(rest, text) {
					return c.col + skip, row
				}
			}
		}
		t.Fatalf("%q is not on the screen:\n%s", text, screen())
		return 0, 0
	}
	const right = 50
	main, web := filepath.Join(dir, "src/main.go"), "https://example.com/a?b=1#c"
	for _, c := range []struct {
		text       string
		from, skip int
		want       string
	}{
		{"src nothing", right, 1, filepath.Join(dir, "src") + "/"}, // nothing here takes the click, so a plain word will do
		{"nothing", right, 3, ""},
		{" nothing", right, 0, ""},
		{"src/main.go:12", right, 0, main},
		{"src/main.go:12", right, 13, main},
		{"(src/main.go)", right, 0, main}, // tmux takes the word after it
		{"(src/main.go)", right, 12, ""},
		{"(src/main.go)", right, 5, main},
		{"a link 한글", right, 1, main},
		{"한글", right, 3, main},
		{"보고서/결과", right, 0, "?"},
		{"보고서/결과", right, 8, "?"},
		{"https://ex", right, 9, web},
		{"a-long", right, 2, filepath.Join(dir, long)},
		{"end.txt", right, 2, filepath.Join(dir, long)},
		{"and/or", right, 2, ""},
		{"src/main.go", 0, 2, ""}, // that pane is in another folder
		{"https://ex", 0, 2, web},
		{"│", 0, 0, ""},
	} {
		col, row := find(c.text, c.from, c.skip)
		if got := compare(col, row); c.want != "?" && got != c.want {
			t.Errorf("%q +%d: got %q, want %q", c.text, c.skip, got, c.want)
		} else if c.want == "?" {
			t.Logf("%q +%d: %q", c.text, c.skip, got)
		}
	}
	for _, c := range []struct {
		text string
		skip int
		mark string
	}{{"보고서/결과", 0, "보고서/결과.md"}, {"에서 https", 0, "보고서/결과.md"}, {"https://ex", 3, "https://example.com/a?b=1#c"}, {"src/main.go:12", 3, "src/main.go:12"}} {
		if col, row := find(c.text, right, c.skip); compare(col, row) == "" || lastMark != c.mark {
			t.Errorf("%q: marks %q, want %q", c.text, lastMark, c.mark)
		}
	}
	if got := compare(5, 0); got != "" {
		t.Error("the status line:", got)
	}

	tmux("inner", "resize-pane", "-Z")
	until(t, "one pane fills the window", func() bool { return strings.Count(screen(), "localhost") == 1 })
	col, row := find("src/main.go:12", 0, 4)
	if got := compare(col, row); got != main {
		t.Error("in a zoomed pane:", got)
	}
	tmux("inner", "respawn-pane", "-k", "cat screen; printf '\\033[?1000h\\033[?1006h'; exec cat")
	until(t, "the program takes clicks", func() bool {
		return strings.TrimSpace(tmux("inner", "display-message", "-p", "#{mouse_any_flag}")) == "1" && strings.Contains(screen(), "localhost")
	})
	if col, row = find("src nothing", 0, 1); compare(col, row) != "" {
		t.Error("marked a plain word that the program gets")
	}
	if col, row = find("src/main.go:12", 0, 1); compare(col, row) != main {
		t.Error("in a program that takes clicks")
	}
	begin := time.Now()
	for range 10 {
		at(col, row)
	}
	t.Log("one look takes", time.Since(begin)/10)
	for _, bad := range []string{"", "1", "x y", "-1 0", "1 -1", "1000000 0", "0 99999999"} {
		if got := hover(context.Background(), bad); got == nil || len(got) != 0 {
			t.Errorf("%q: %v", bad, got)
		}
	}
	tmux("inner", "set-option", "-g", "mouse", "off")
	if got := at(col, row); len(got) != 0 {
		t.Error("marked although clicks do not reach tmux:", got)
	}
}
