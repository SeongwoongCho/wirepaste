//go:build linux

package main

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Inside tmux, Alt+click opens whatever is under the mouse, in any program: a link, or a text that is an address or the
// name of a file. Ctrl+click is not enough. Windows Terminal keeps it for links and refuses those to files, and tmux 3.7
// swaps panes with it.
//
// The key is bound in the running tmux, not in the user's tmux.conf. A binding of the user stays.

const clickKey = "M-MouseDown1Pane"

// clickBinding is what tmux does after the click. What is on the screen may come from anybody, so it only reaches the
// shell quoted by tmux (q:). A letter comes first, because an empty argument would get lost.
func clickBinding(self string) string {
	const (
		// tmux knows words only by one list for the whole server, so that changes for a moment.
		readWord = `set -gF @wirepaste-separators "#{word-separators}" ; set -g word-separators " \"'` + "`" + `()<>[]{}|│,;" ; ` +
			`set -gF @wirepaste-link "#{mouse_hyperlink}" ; set -gF @wirepaste-word "#{mouse_word}" ; set -gF word-separators "#{@wirepaste-separators}" ; `
		// Where the program takes no clicks, a plain word may be a folder, as in the output of ls.
		isLink = `#{||:#{||:#{!=:#{@wirepaste-link},},#{m/r:[/.],#{@wirepaste-word}}},#{!=:#{mouse_any_flag},1}}`
	)
	return readWord + `if -F "` + isLink + `" { run-shell -b "` + tmuxQuote(self) +
		` --clicked d#{q:pane_current_path} l#{q:@wirepaste-link} w#{q:@wirepaste-word}" } { send-keys -M }`
}

// tmuxQuote writes a path for the shell, inside a string of tmux between double quotes.
func tmuxQuote(p string) string {
	p = "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, `#`, `##`).Replace(p)
}

// tmuxServers names the sockets of the user's running tmux servers.
func tmuxServers() (sockets []string) {
	dir := os.Getenv("TMUX_TMPDIR")
	if dir == "" {
		dir = "/tmp"
	}
	all, _ := filepath.Glob(filepath.Join(dir, "tmux-"+strconv.Itoa(os.Getuid()), "*"))
	for _, p := range all {
		if c, err := net.Dial("unix", p); err == nil { // tmux would start a server that is not there
			c.Close()
			sockets = append(sockets, p)
		}
	}
	return sockets
}

// bindClick binds the key in every tmux, or takes it back. It says whether some tmux has a binding of the user there.
func bindClick(self string, on bool) (taken bool) {
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		return false
	}
	for _, socket := range tmuxServers() {
		run := func(args ...string) string {
			out, _ := exec.Command(tmux, append([]string{"-S", socket}, args...)...).Output()
			return string(out)
		}
		bound := ""
		for _, line := range strings.Split(run("list-keys", "-T", "root"), "\n") {
			if f := strings.Fields(line); len(f) > 3 && has(f[:min(len(f), 6)], clickKey) {
				bound = line
			}
		}
		switch ours := strings.Contains(bound, "@wirepaste-link"); {
		case on && bound == "":
			run("bind-key", "-n", clickKey, clickBinding(filepath.Join(filepath.Dir(self), opener)))
		case on && !ours:
			taken = true
		case !on && ours:
			run("unbind-key", "-n", clickKey)
			for _, name := range []string{"separators", "link", "word"} {
				run("set-option", "-gu", "@wirepaste-"+name)
			}
		}
	}
	return taken
}

// opensHere tells whether the user has turned on opening, see setUpOpen.
func opensHere(self string) bool {
	to, _ := os.Readlink(filepath.Join(filepath.Dir(self), opener))
	return to == program
}

// ---- after a click ----

func clicked(args []string) error {
	if len(args) != 3 || args[0] == "" || args[1] == "" || args[2] == "" {
		return errors.New("wrong arguments")
	}
	target, err := findTarget(args[0][1:], args[1][1:], args[2][1:])
	if err == nil {
		err = askToOpen(target, session(os.Environ()))
	}
	if err != nil { // tmux would run a command in this text, so it never holds anything from the screen
		exec.Command("tmux", "display-message", "-d", "4000", "wirepaste: "+strings.ReplaceAll(err.Error(), "#", "##")).Run()
	}
	return nil
}

var (
	errNothing = errors.New("there is no link or file of this server here")
	webInside  = regexp.MustCompile(`(?i)https?://.*`)
)

// findTarget makes out what the user means: a link, or a word in the folder dir.
func findTarget(dir, link, word string) (string, error) {
	if link != "" {
		if isWeb.MatchString(link) {
			return link, nil
		}
		if p, err := fileToOpen(link); err == nil {
			return p, nil
		}
		return "", errNothing
	}
	if web := webInside.FindString(word); web != "" {
		return trimSentence(web), nil
	}
	tries := []string{word}
	if _, value, ok := strings.Cut(word, "="); ok { // --file=name
		tries = append(tries, value)
	}
	for _, name := range tries {
		if rest, ok := strings.CutPrefix(name, "~/"); ok {
			name = filepath.Join(home(), rest)
		}
		for i := 0; i < 12 && strings.Trim(name, "./") != ""; i++ { // the end of a sentence, or a Korean particle, may stick to it
			p := name
			if !filepath.IsAbs(p) && !strings.HasPrefix(p, "file:") {
				p = filepath.Join(dir, p)
			}
			if p, err := fileToOpen(p); err == nil {
				return p, nil
			}
			last, size := utf8.DecodeLastRuneInString(name)
			if last < utf8.RuneSelf && (unicode.IsLetter(last) || unicode.IsDigit(last)) {
				break
			}
			name = name[:len(name)-size]
		}
	}
	return "", errNothing
}

// trimSentence takes off what follows an address in a text: a full stop, or a Korean particle. After a slash or an equals
// sign such letters are a part of the address.
func trimSentence(web string) string {
	end := strings.LastIndexFunc(web, func(r rune) bool { return r < utf8.RuneSelf }) + 1
	if end < len(web) && !strings.ContainsRune("/=", rune(web[end-1])) {
		web = web[:end]
	}
	return strings.TrimRight(web, ".:!?*")
}
