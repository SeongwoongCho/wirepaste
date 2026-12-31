//go:build linux

package main

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Inside tmux, Alt+click opens whatever is under the mouse, in any program: a link, or a text that is an address or the
// name of a file. The user may choose Ctrl+click instead. Windows Terminal keeps that for links, and refuses those to
// files, so there the mark of the app takes the click, see hover_windows.go. All others arrive here.
//
// The key is bound in the running tmux, not in the user's tmux.conf. A binding of the user stays.

const separators = " \"'`()<>[]{}|│,;" // of words

// clickKeys are the names of the choices in tmux, by those in the settings of the app.
var clickKeys = map[string]string{"": "M-MouseDown1Pane", "ctrl": "C-MouseDown1Pane"}

// swapPanes is what tmux does with Ctrl+click if nobody has changed it. That gives way, and comes back afterwards.
const swapPanes = "swap-pane -s @"

// clickBinding is what tmux does after the click. What is on the screen may come from anybody, so it only reaches the
// shell quoted by tmux (q:). A letter comes first, because an empty argument would get lost.
func clickBinding(self string) string {
	var (
		// tmux knows words only by one list for the whole server, so that changes for a moment.
		readWord = `set -gF @wirepaste-separators "#{word-separators}" ; set -g word-separators "` + strings.ReplaceAll(separators, `"`, `\"`) + `" ; ` +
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

// bindClick binds the chosen key in every tmux. It says whether some tmux has a binding of the user there.
func bindClick(self, choice string) (taken bool) {
	key, known := clickKeys[choice]
	if !known {
		key = clickKeys[""]
	}
	eachTmux(func(run func(...string) string) {
		switch bound := binding(run, key); {
		case strings.Contains(bound, "@wirepaste-link"):
			return
		case bound == swapPanes:
			run("set-option", "-g", "@wirepaste-swap", "1")
		case bound != "":
			taken = true
			return
		}
		run("bind-key", "-n", key, clickBinding(filepath.Join(filepath.Dir(self), opener)))
	})
	return taken
}

// unbindClick leaves every tmux as it was.
func unbindClick() {
	eachTmux(func(run func(...string) string) {
		for _, key := range clickKeys {
			if !strings.Contains(binding(run, key), "@wirepaste-link") {
				continue
			}
			run("unbind-key", "-n", key)
			if key == clickKeys["ctrl"] && strings.TrimSpace(run("show-options", "-gqv", "@wirepaste-swap")) == "1" {
				run(append([]string{"bind-key", "-n", key}, strings.Fields(swapPanes)...)...)
			}
		}
		for _, name := range []string{"separators", "link", "word", "swap"} {
			run("set-option", "-gu", "@wirepaste-"+name)
		}
	})
}

// binding returns what tmux does with a key.
func binding(run func(...string) string, key string) string {
	for _, line := range strings.Split(run("list-keys", "-T", "root"), "\n") {
		f := strings.Fields(line)
		if i := slices.Index(f[:min(len(f), 6)], key); i >= 0 {
			return strings.Join(f[i+1:], " ")
		}
	}
	return ""
}

func eachTmux(work func(run func(...string) string)) {
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		return
	}
	for _, socket := range tmuxServers() {
		work(func(args ...string) string {
			out, _ := exec.Command(tmux, append([]string{"-S", socket}, args...)...).Output()
			return string(out)
		})
	}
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
	target, _, err := findTarget(args[0][1:], args[1][1:], args[2][1:])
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

// findTarget makes out what the user means: a link, or a word in the folder dir. Of a word it also tells which part of it
// that is, from one byte up to another one.
func findTarget(dir, link, word string) (target string, part [2]int, err error) {
	if link != "" {
		if isWeb.MatchString(link) {
			return link, part, nil
		}
		if p, err := fileToOpen(link); err == nil {
			return p, part, nil
		}
		return "", part, errNothing
	}
	if web := webInside.FindStringIndex(word); web != nil {
		address := trimSentence(word[web[0]:])
		return address, [2]int{web[0], web[0] + len(address)}, nil
	}
	starts := []int{0}
	if i := strings.IndexByte(word, '='); i >= 0 { // --file=name
		starts = append(starts, i+1)
	}
	for _, start := range starts {
		end := len(word)
		for range 12 { // the end of a sentence, or a Korean particle, may stick to it
			p := word[start:end]
			if rest, ok := strings.CutPrefix(p, "~/"); ok {
				p = filepath.Join(home(), rest)
			}
			if strings.Trim(p, "./") == "" {
				break
			}
			if !filepath.IsAbs(p) && !strings.HasPrefix(p, "file:") {
				p = filepath.Join(dir, p)
			}
			if p, err := fileToOpen(p); err == nil {
				return p, [2]int{start, end}, nil
			}
			last, size := utf8.DecodeLastRuneInString(word[start:end])
			if last < utf8.RuneSelf && (unicode.IsLetter(last) || unicode.IsDigit(last)) {
				break
			}
			end -= size
		}
	}
	return "", part, errNothing
}

// trimSentence takes off what follows an address in a text: a full stop, or a Korean particle. After a slash or an equals
// sign such letters are a part of the address.
func trimSentence(web string) string {
	const marks = ".:!?*"
	web = strings.TrimRight(web, marks)
	end := strings.LastIndexFunc(web, func(r rune) bool { return r < utf8.RuneSelf }) + 1
	if end < len(web) && !strings.ContainsRune("/=", rune(web[end-1])) {
		web = web[:end]
	}
	return strings.TrimRight(web, marks)
}
