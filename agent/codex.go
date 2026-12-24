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
// would believe that the server has a screen. An entry in config.toml takes it away from them again. (Codex 0.110 to
// 0.150 did not follow that entry in every case.)

const (
	tag     = " # wirepaste\n" // ends each of our lines, for uninstall
	header  = "[shell_environment_policy]" + tag
	exclude = `exclude = ["WAYLAND_DISPLAY"]` + tag
	item    = `"WAYLAND_DISPLAY",` + tag
)

func codexDir(env environment) string {
	if filepath.IsAbs(env.Codex) {
		return env.Codex
	}
	return filepath.Join(home(), ".codex")
}

func hasCodex(env environment) bool { return find("codex", env.Path) != "" || exists(codexDir(env)) }

// setUpCodex returns a warning, or "".
func setUpCodex(env environment) string {
	const failed = "codexenv"
	if len(waylandPath()) > 107 || strings.ContainsAny(waylandPath(), "'\n") || os.MkdirAll(codexDir(env), 0o700) != nil {
		return failed // the first two: no socket or no .env can hold such a name
	}
	if w := edit(filepath.Join(codexDir(env), "config.toml"), 0o600, "codexconfig", withExclude); w != "" {
		return w
	}
	news := ""
	w := edit(filepath.Join(codexDir(env), ".env"), 0o600, failed, func(data []byte) ([]byte, string) {
		line := []byte("WAYLAND_DISPLAY='" + waylandPath() + "'" + tag)
		if bytes.Contains(data, line) {
			return nil, ""
		}
		data = ownDisplay.ReplaceAll(data, nil)
		if anyDisplay.Match(data) {
			return nil, failed
		}
		news = "codexnew" // a Codex that is open already has not read it
		return append(endLine(data), line...), ""
	})
	if w != "" {
		return w
	}
	return news
}

func forgetCodex(env environment) {
	edit(filepath.Join(codexDir(env), ".env"), 0o600, "", func(data []byte) ([]byte, string) {
		if !ownDisplay.Match(data) {
			return nil, ""
		}
		return append([]byte{}, ownDisplay.ReplaceAll(data, nil)...), "" // empty, but not nil
	})
	edit(filepath.Join(codexDir(env), "config.toml"), 0o600, "", withoutExclude)
	if env.Codex == "" {
		os.Remove(codexDir(env)) // only if it is empty
	}
}

var (
	ownDisplay = regexp.MustCompile(`(?m)^WAYLAND_DISPLAY=.*` + tag)
	anyDisplay = regexp.MustCompile(`(?m)^\s*(export\s+)?WAYLAND_DISPLAY\s*=`)

	comment    = regexp.MustCompile(`(?m)^[ \t]*#.*$`)
	section    = regexp.MustCompile(`(?m)^[ \t]*\[[ \t]*shell_environment_policy[ \t]*\][ \t\r]*(#.*)?\n`)
	anySection = regexp.MustCompile(`(?m)^[ \t]*\[`)
	excludeKey = regexp.MustCompile(`(?m)^[ \t]*exclude[ \t]*=[ \t]*\[`)
	otherKey   = regexp.MustCompile(`(?m)^[ \t]*["']?(exclude|filters)\b`)
)

func endLine(data []byte) []byte {
	if len(data) > 0 && data[len(data)-1] != '\n' {
		return append(data[:len(data):len(data)], '\n')
	}
	return data
}

// policy finds the part of config.toml that is about the environment of commands, without its header.
func policy(data []byte) (from, to int) {
	head := section.FindIndex(data)
	if head == nil {
		return -1, -1
	}
	if next := anySection.FindIndex(data[head[1]:]); next != nil {
		return head[1], head[1] + next[0]
	}
	return head[1], len(data)
}

// withExclude returns config.toml with the entry added and every other line as it was. It returns nil if there is
// nothing to add, and a warning if that cannot be done without understanding all of TOML.
func withExclude(data []byte) (changed []byte, warning string) {
	const name, unsafe = "shell_environment_policy", "codexconfig"
	data = endLine(data)
	insert := func(at int, text string) []byte {
		return append(append(data[:at:at], text...), data[at:]...)
	}
	plain := comment.ReplaceAll(data, nil)
	if bytes.Contains(plain, []byte("WAYLAND_DISPLAY")) { // from us, or the user followed the warning
		return nil, ""
	}
	if !bytes.Contains(plain, []byte(name)) {
		return insert(len(data), header+exclude), ""
	}
	from, to := policy(data)
	if from < 0 || bytes.Count(plain, []byte(name)) > 1 {
		return nil, unsafe
	}
	switch key := excludeKey.FindIndex(data[from:to]); {
	case key != nil:
		return insert(from+key[1], item), ""
	case otherKey.Match(data[from:to]):
		return nil, unsafe
	}
	return insert(from, exclude), ""
}

func withoutExclude(data []byte) (changed []byte, _ string) {
	from, to := policy(data)
	if from < 0 {
		return nil, ""
	}
	before, inside := data[:from:from], data[from:to]
	if !bytes.Contains(inside, []byte(exclude)) && !bytes.Contains(inside, []byte(item)) {
		return nil, ""
	}
	inside = bytes.Replace(bytes.Replace(inside, []byte(exclude), nil, 1), []byte(item), nil, 1)
	if rest, ours := bytes.CutSuffix(before, []byte(header)); ours && len(bytes.TrimSpace(inside)) == 0 {
		before = rest
	}
	return append(append(before, inside...), data[to:]...), ""
}
