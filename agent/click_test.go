//go:build linux

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The tests must never reach the tmux of whoever runs them.
func TestMain(m *testing.M) {
	dir, _ := os.MkdirTemp("", "wt")
	os.Setenv("TMUX_TMPDIR", dir)
	os.Unsetenv("TMUX")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func TestFindTarget(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	os.MkdirAll(filepath.Join(dir, "src"), 0o755)
	for _, name := range []string{"src/main.go", "a b.zip", "보고서.md"} {
		os.WriteFile(filepath.Join(dir, name), nil, 0o600)
	}
	for _, c := range []struct{ link, word, want string }{
		{"file://" + dir + "/a%20b.zip", "LINKED", dir + "/a b.zip"},
		{"https://example.com/?a=1&b=(2)", "here", "https://example.com/?a=1&b=(2)"},
		{"file://" + dir + "/nothing", dir + "/src/main.go", ""}, // not something else than the link says
		{"vscode://x/y", "", ""},
		{"", "https://example.com/a.", "https://example.com/a"},
		{"", "https://example.com/a을", "https://example.com/a"},
		{"", "https://example.com/wiki/한글", "https://example.com/wiki/한글"},
		{"", "url:https://example.com", "https://example.com"},
		{"", "src/main.go:12:3", dir + "/src/main.go"},
		{"", "src/main.go:", dir + "/src/main.go"},
		{"", "./src/main.go.", dir + "/src/main.go"},
		{"", "src/main.go를", dir + "/src/main.go"},
		{"", "보고서.md에서", dir + "/보고서.md"},
		{"", "--file=src/main.go", dir + "/src/main.go"},
		{"", "~/src/main.go", dir + "/src/main.go"},
		{"", dir + "/src/main.go", dir + "/src/main.go"},
		{"", "src/", dir + "/src/"},
		{"", "src", dir + "/src/"},
		{"file://" + dir + "/src", "", dir + "/src/"},
		{"", "...", ""},
		{"", "/", ""},
		{"", "and/or", ""},
		{"", "e.g.", ""},
		{"", "", ""},
	} {
		got, err := findTarget(dir, c.link, c.word)
		if got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("%q %q: got %q %v, want %q", c.link, c.word, got, err, c.want)
		}
	}
}

// A tmux in a tmux: the outer one is the terminal, and clicks arrive in the inner one as they do from a real terminal.
func TestClickInTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("no tmux here")
	}
	dir := filepath.Join(t.TempDir(), "it's $HOME #{pid}")
	os.MkdirAll(dir, 0o755)
	write := func(name, text string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(text), 0o755)
		return p
	}
	write(opener, "#!/bin/sh\nfor a; do printf '[%s]' \"$a\"; done >> \"${0%/*}/clicks\"\necho >> \"${0%/*}/clicks\"\n")
	bait := filepath.Join(dir, "bait")
	evil := "https://e.example/;`touch '" + bait + "'`|$(touch '" + bait + "')'\"#(touch bait)#{pid}/x"
	write("screen", "\x1b]8;;file:///tmp/a%20b.zip\x1b\\LINKED\x1b]8;;\x1b\\ tail\n"+
		"한글 설명 https://example.com/x?a=1&b=%20#f, 끝\n"+
		"파일: src/main.go:12 그리고\n"+
		"\x1b]8;;"+evil+"\x1b\\NASTY\x1b]8;;\x1b\\ x/$(touch${IFS}bait)`touch${IFS}bait`\n"+
		"word\n")
	conf := write("conf", "set -g mouse on\nset -as terminal-features ',*:hyperlinks'\n")
	tmux := func(server string, args ...string) string {
		cmd := exec.Command("tmux", append([]string{"-L", server, "-f", conf}, args...)...)
		cmd.Env = append(os.Environ(), "LANG=C.UTF-8", "TERM=xterm-256color")
		cmd.Dir = dir
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	t.Cleanup(func() { tmux("outer", "kill-server"); tmux("inner", "kill-server") })
	tmux("inner", "new-session", "-d", "-x", "100", "-y", "20", "cat screen; exec cat")
	before := tmux("inner", "show-options", "-g")
	self := filepath.Join(dir, program)
	if bindClick(self, true) || bindClick(self, true) {
		t.Error("nobody else has bound the key")
	}
	tmux("outer", "new-session", "-d", "-x", "100", "-y", "20", "env -u TMUX tmux -L inner attach")
	until(t, "the screen is there", func() bool { return strings.Contains(tmux("outer", "capture-pane", "-p"), "NASTY") })
	clicks := func() []string {
		data, _ := os.ReadFile(filepath.Join(dir, "clicks"))
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
	const alt = 8
	for i, c := range []struct {
		x, y int
		want string
	}{
		{2, 1, "[lfile:///tmp/a%20b.zip][wLINKED]"},
		{20, 2, "[l][whttps://example.com/x?a=1&b=%20#f]"},
		{12, 3, "[l][wsrc/main.go:12]"},
		{2, 4, "[l" + evil + "][wNASTY]"},
		{7, 4, "[l][wx/$]"},
	} {
		tmux("outer", "send-keys", "-l", fmt.Sprintf("\x1b[<%d;%d;%dM", alt, c.x, c.y))
		tmux("outer", "send-keys", "-l", fmt.Sprintf("\x1b[<%d;%d;%dm", alt, c.x, c.y))
		until(t, "click "+c.want, func() bool { return len(clicks()) == i+1 && clicks()[0] != "" })
		time.Sleep(400 * time.Millisecond) // or tmux takes the next one for a double click
		if got := clicks()[i]; got != "[--clicked][d"+dir+"]"+c.want {
			t.Errorf("got  %s\nwant %s", got, c.want)
		}
	}
	tmux("inner", "respawn-pane", "-k", "printf 'word\\033[?1000h\\033[?1006h'; exec cat")
	until(t, "the program takes clicks", func() bool {
		return strings.TrimSpace(tmux("inner", "display-message", "-p", "#{mouse_any_flag}")) == "1"
	})
	tmux("outer", "send-keys", "-l", fmt.Sprintf("\x1b[<%d;2;1M", alt)) // not a link: this goes to the program
	time.Sleep(300 * time.Millisecond)
	if n := len(clicks()); n != 5 {
		t.Error("opened a plain word", clicks())
	}
	if exists(bait) || exists(filepath.Join(dir, "bait")) {
		t.Error("a text on the screen was run as a command")
	}
	bindClick(self, false)
	if after := tmux("inner", "show-options", "-g"); after != before {
		t.Errorf("tmux is not as it was:\n%s\nbefore:\n%s", after, before)
	}
	if strings.Contains(tmux("inner", "list-keys", "-T", "root"), "@wirepaste") {
		t.Error("the key is still bound")
	}
	tmux("inner", "bind-key", "-n", clickKey, "display-message", "mine")
	if !bindClick(self, true) || !strings.Contains(tmux("inner", "list-keys", "-T", "root"), "mine") {
		t.Error("replaced a binding of the user")
	}
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("never happened:", what)
}
