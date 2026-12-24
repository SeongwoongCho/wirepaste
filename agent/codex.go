//go:build linux

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Codex reads variables from .env in its settings folder when it starts. One line there sends it to the clipboard in
// wayland.go. The commands that Codex runs must not get this variable, because some of them, matplotlib for one,
// would believe that the server has a screen. An entry in config.toml empties it for them. It is not an "exclude",
// because such a list would replace the one that an administrator may have written in /etc/codex.

const (
	tag    = " # wirepaste\n" // ends each of our lines, for uninstall
	header = "[shell_environment_policy.set]" + tag
	empty  = `WAYLAND_DISPLAY = ""` + tag

	// In a container nothing says that the user came over ssh. Codex would then copy texts to "its" desktop, and not
	// through the terminal, and would log in with a browser there.
	sshLine = "SSH_TTY=''" + tag
)

func codexDir(env environment) string {
	if filepath.IsAbs(env.Codex) {
		return env.Codex
	}
	return filepath.Join(home(), ".codex")
}

func hasCodex(env environment) bool { return find("codex", env.Path) != "" || exists(codexDir(env)) }

// setUpCodex returns a warning, or "". A server with a real desktop is left alone unless the user wants it anyway: Codex
// would lose sight of that desktop when somebody uses it there.
func setUpCodex(env environment, container, anyway bool) string {
	const failed = "codexenv"
	paths := waylandPaths()
	if len(paths[0]) > 107 || strings.ContainsAny(paths[0], "'\n") || os.MkdirAll(codexDir(env), 0o700) != nil {
		return failed // the first two: no socket or no .env can hold such a name
	}
	line := func(p string) string { return "WAYLAND_DISPLAY='" + p + "'" + tag }
	addLine := func(data []byte) ([]byte, string) {
		for _, p := range paths {
			if bytes.Contains(data, []byte(line(p))) {
				return nil, ""
			}
		}
		data = ownDisplay.ReplaceAll(data, nil)
		if anyDisplay.Match(data) {
			return nil, failed
		}
		data = append(endLine(data), line(paths[0])...)
		if container {
			data = append(data, sshLine...)
		}
		return data, ""
	}
	file, news := filepath.Join(codexDir(env), ".env"), ""
	w := edit(file, 0o600, failed, func(data []byte) ([]byte, string) { // only a look, whether it is possible
		change, w := addLine(data)
		if desktops, _ := filepath.Glob(filepath.Join(runtimeDir, "wayland-*")); len(desktops) > 0 && change != nil && !anyway {
			w = "codexdesktop"
		}
		if change != nil {
			news = "codexnew" // a Codex that is open already has not read it
		}
		return nil, w
	})
	if w != "" {
		return w
	}
	// The exception comes first, so that no command ever sees the variable.
	config, added := filepath.Join(codexDir(env), "config.toml"), false
	w = edit(config, 0o600, "codexconfig", func(data []byte) ([]byte, string) {
		changed, w := withEmpty(data)
		added = added || changed != nil
		return changed, w
	})
	if w != "" {
		return w
	}
	if w = edit(file, 0o600, failed, addLine); w != "" {
		if added {
			edit(config, 0o600, "", withoutEmpty)
		}
		return w
	}
	return news
}

func forgetCodex(env environment) {
	for _, dir := range []string{codexDir(env), codexDir(environment{})} { // CODEX_HOME may be newer than our lines
		edit(filepath.Join(dir, ".env"), 0o600, "", func(data []byte) ([]byte, string) {
			if !ownDisplay.Match(data) {
				return nil, ""
			}
			return append([]byte{}, ownDisplay.ReplaceAll(data, nil)...), "" // empty, but not nil
		})
		edit(filepath.Join(dir, "config.toml"), 0o600, "", withoutEmpty)
		if dir != env.Codex {
			os.Remove(dir) // only if there is nothing in it
		}
	}
}

const ending = ` # wirepaste\r?(\n|\z)` // of our lines, also after an editor has changed the line breaks

const escaped = `[^"\\\n]*\\([^"\\\n]|\\.)*` // the inside of a string with a backslash

var (
	ownDisplay = regexp.MustCompile(`(?m)^WAYLAND_DISPLAY='(/run/user/\d+/wirepaste|[^'\n]*/\.cache/wirepaste/wayland)'` + ending + `(SSH_TTY=''` + ending + `)?`)
	anyDisplay = regexp.MustCompile(`(?m)^\s*(export\s+)?WAYLAND_DISPLAY\s*=`)

	policy     = regexp.MustCompile(`(?m)^[ \t]*\[[ \t]*shell_environment_policy[ \t]*(\.[ \t]*(set|filters)[ \t]*)?\][ \t\r]*\n`)
	anySection = regexp.MustCompile(`(?m)^[ \t]*\[`)
	setKey     = regexp.MustCompile(`(?m)^[ \t]*["']?set\b`)
	displayKey = regexp.MustCompile(`(?m)^[ \t]*["']?WAYLAND_DISPLAY\b`)
	escapedKey = regexp.MustCompile(`(?m)^[ \t]*("` + escaped + `"[ \t]*[=.]|\[+[ \t]*"` + escaped + `"[ \t]*[\].])`)
	ownEmpty   = regexp.MustCompile(`(?m)^WAYLAND_DISPLAY = ""` + ending)
	ownHeader  = regexp.MustCompile(`(?m)^\[shell_environment_policy\.set\]` + ending + `\z`)
	byHand     = regexp.MustCompile(`(?m)^[ \t]*set[ \t]*=[ \t]*\{(([^}"'\n]|"[^"\n]*"|'[^'\n]*')*,)?[ \t]*["']?WAYLAND_DISPLAY["']?[ \t]*=`)
)

// code returns config.toml with spaces instead of comments and of strings over several lines, so that what is left
// at the start of a line is a key or a section. ok is false if a string does not end.
func code(data []byte) (plain []byte, ok bool) {
	plain = append([]byte{}, data...)
	for i := 0; i < len(data); {
		end, quote := i+1, data[i]
		switch {
		case quote == '#':
			for end < len(data) && data[end] != '\n' {
				end++
			}
		case quote != '"' && quote != '\'':
			i++
			continue
		default:
			mark := data[i:end]
			if long := bytes.Repeat(mark, 3); bytes.HasPrefix(data[i:], long) {
				mark, end = long, i+3
			}
			for ; end < len(data) && !bytes.HasPrefix(data[end:], mark); end++ {
				if len(mark) == 1 && data[end] == '\n' {
					return nil, false
				}
				if quote == '"' && data[end] == '\\' {
					end++
				}
			}
			if end >= len(data) {
				return nil, false
			}
			end += len(mark)
			if len(mark) == 1 {
				i = end
				continue
			}
			for n := 0; n < 2 && end < len(data) && data[end] == quote; n++ { // these still belong to the text
				end++
			}
		}
		for ; i < end; i++ {
			if plain[i] != '\n' {
				plain[i] = ' '
			}
		}
	}
	return plain, true
}

func endLine(data []byte) []byte {
	if len(data) > 0 && data[len(data)-1] != '\n' {
		return append(data[:len(data):len(data)], '\n')
	}
	return data
}

// sections finds the parts of config.toml about the environment of commands, by name: "", "set" and "filters".
// Each is the place where it starts, after its header, and where it ends.
func sections(plain []byte) map[string][2]int {
	found := map[string][2]int{}
	for _, m := range policy.FindAllSubmatchIndex(plain, -1) {
		end, name := len(plain), ""
		if next := anySection.FindIndex(plain[m[1]:]); next != nil {
			end = m[1] + next[0]
		}
		if m[4] >= 0 {
			name = string(plain[m[4]:m[5]])
		}
		found[name] = [2]int{m[1], end}
	}
	return found
}

// withEmpty returns config.toml with the entry added and every other line as it was. It returns nil if there is
// nothing to add, and a warning if that cannot be done without understanding all of TOML.
func withEmpty(data []byte) (changed []byte, warning string) {
	const unsafe = "codexconfig"
	data = endLine(data)
	plain, ok := code(data)
	if !ok || escapedKey.Match(plain) {
		return nil, unsafe
	}
	found := sections(plain)
	set, isSet := found["set"]
	switch main := found[""]; {
	case displayKey.Match(plain[set[0]:set[1]]), byHand.Match(plain[main[0]:main[1]]): // by us, or by the user
		return nil, ""
	case bytes.Count(plain, []byte("shell_environment_policy")) != len(found), setKey.Match(plain[main[0]:main[1]]):
		return nil, unsafe // it is written in another way somewhere
	case isSet:
		return append(append(data[:set[0]:set[0]], empty...), data[set[0]:]...), ""
	}
	return append(data[:len(data):len(data)], header+empty...), ""
}

func withoutEmpty(data []byte) (changed []byte, _ string) {
	plain, _ := code(data)
	set := sections(plain)["set"]
	before, inside := data[:set[0]], data[set[0]:set[1]]
	if !ownEmpty.Match(inside) {
		return nil, ""
	}
	if inside = ownEmpty.ReplaceAll(inside, nil); len(bytes.TrimSpace(inside)) == 0 {
		before = ownHeader.ReplaceAll(before, nil)
	}
	return bytes.Join([][]byte{before, inside, data[set[1]:]}, nil), ""
}
