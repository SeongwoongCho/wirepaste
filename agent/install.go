//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/SeongwoongCho/wirepaste/wire"
)

const backup = ".before-wirepaste" // a wl-paste that was there first, put back by uninstall

type installed struct {
	Agent    string   `json:"agent,omitempty"`
	Foreign  string   `json:"foreign,omitempty"` // another tool's wl-paste; nothing was changed
	Warnings []string `json:"warnings"`
}

// install takes "replace", "container" and "codex", and for Claude Code "key=<paste key>", "drop=<the one before>" and
// "option" for a Mac. "open" lets the user open links and files on their computer; "noopen=<connection id>" without it
// takes that back, unless another computer is connected.
func install(args []string) error {
	replace, container := has(args, "replace"), has(args, "container")
	self, err := os.Executable()
	if err != nil {
		return err
	}
	env := shellEnv(true)
	res := installed{Warnings: []string{}}
	candidates := []string{filepath.Join(home(), ".local", "bin")}
	if d := claudeDir(env.Path); strings.HasPrefix(d, home()+"/") {
		candidates = append(candidates, d)
	}
	if container || os.Getuid() == 0 { // root rarely has ~/.local/bin in PATH
		candidates = append(candidates, "/usr/local/bin")
	}
	claude, codex := claudeDir(env.Path) != "", hasCodex(env)
	dir, foreign := place(env.Path, shellEnv(false).Path, candidates)
	if p := filepath.Join(candidates[0], "wl-paste"); dir == "" && foreign == "" && exists(p) && !ours(p) {
		foreign = p // not in PATH, but still somebody's
	}
	if foreign != "" && !replace {
		res.Foreign = foreign
		report(res)
		return nil
	}
	if foreign != "" {
		dir = filepath.Dir(foreign)
		if exists(foreign + backup) {
			return errors.New(foreign + backup + " is in the way")
		}
		if err := os.Rename(foreign, foreign+backup); err != nil {
			return err
		}
	}
	if dir == "" { // no suitable folder yet
		dir = filepath.Join(home(), ".local", "bin")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		// Many shells add ~/.local/bin to PATH only when it exists at login.
		if codex && !claude {
			// Codex does not look there.
		} else if has(shellEnv(true).Path, dir) {
			res.Warnings = append(res.Warnings, "relogin")
		} else {
			res.Warnings = append(res.Warnings, "path "+dir)
		}
	}
	res.Agent = filepath.Join(dir, "wl-paste")
	fmt.Println() // ends this program if the app has gone away: then the app may have cleaned up here already
	if versionOf(res.Agent) <= wire.AgentVersion {
		mode := os.FileMode(0o755)
		if !strings.HasPrefix(dir, home()+"/") {
			mode = 0o700 // other users of the server pass over it and find what they had before
		}
		if err := copyTo(self, res.Agent, mode); err != nil {
			return err
		}
	}
	for _, d := range env.Path {
		if p := filepath.Join(d, "wl-paste"); exists(p) {
			if !ours(p) {
				res.Warnings = append(res.Warnings, "shadowed "+p)
			}
			break
		}
	}
	if !claude && !codex {
		res.Warnings = append(res.Warnings, "noclaude")
	}
	if codex {
		if w := setUpCodex(env, container, has(args, "codex")); w != "" {
			res.Warnings = append(res.Warnings, w)
		}
	}
	keys := keybindings(env)
	unbind(keys, args)
	settings := claude || exists(filepath.Dir(keys)) || !codex // nothing in there for those who only have Codex
	if settings {
		if key := option(args, "key"); key != "" {
			if w := bind(keys, key); w != "" {
				res.Warnings = append(res.Warnings, w)
			}
		}
		if has(args, "option") {
			bind(keys, optionV)
		}
	}
	if has(args, "open") {
		res.Warnings = append(res.Warnings, setUpOpen(dir, env, settings, option(args, "click"))...)
	} else if id := option(args, "noopen"); okID.MatchString(id) && others(id)+elsewhere("") == 0 {
		forgetOpen(dir, env)
	}
	report(res)
	return nil
}

// place picks a folder that the user's terminals already have in PATH, before any other wl-paste, so that a
// running Claude Code finds the new one at once. It prefers folders that a non-login shell knows too.
// foreign is another tool's wl-paste that has to give way first.
func place(login, plain, candidates []string) (dir, foreign string) {
	block := len(login)
	for i, d := range login {
		if p := filepath.Join(d, "wl-paste"); exists(p) && !ours(p) {
			block, foreign = i, p
			break
		}
	}
	usable := func(d string) bool {
		for i, p := range login {
			if p == d {
				return i < block && writable(d)
			}
		}
		return false
	}
	for _, d := range candidates { // an update stays where it is
		if usable(d) && ours(filepath.Join(d, "wl-paste")) {
			return d, ""
		}
	}
	for _, paths := range [][]string{plain, login} {
		for _, d := range candidates {
			if usable(d) && has(paths, d) {
				return d, ""
			}
		}
	}
	if d := filepath.Dir(foreign); foreign != "" && has(candidates, d) && writable(d) {
		return "", foreign
	}
	return "", ""
}

// versionOf asks an installed copy. Another computer may have brought a newer one.
func versionOf(p string) (version int) {
	if !ours(p) {
		return 0
	}
	out, _ := exec.Command(p, flag, "version").Output()
	json.Unmarshal(bytes.TrimPrefix(bytes.TrimSpace(out), []byte(mark)), &version)
	return version
}

func writable(dir string) bool {
	const wok = 2
	return exists(dir) && syscall.Access(dir, wok) == nil
}

func copyTo(from, to string, mode os.FileMode) error {
	data, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return replaceFile(to, data, mode)
}

// replaceFile never leaves a half-written file behind.
func replaceFile(p string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(p), "."+filepath.Base(p)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if e := tmp.Chmod(mode); err == nil {
		err = e
	}
	if e := tmp.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}

func claudeDir(path []string) string {
	return find("claude", append(append([]string{}, path...), filepath.Join(home(), ".local", "bin"), filepath.Join(home(), ".claude", "local")))
}

// find returns the folder of a program, or "".
func find(program string, path []string) string {
	for _, dir := range path {
		if st, err := os.Stat(filepath.Join(dir, program)); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return dir
		}
	}
	return ""
}

type environment struct {
	Path   []string
	Config string // CLAUDE_CONFIG_DIR
	Codex  string // CODEX_HOME
}

// shellEnv asks the user's own shell what a terminal gets. It starts this program again inside that shell,
// so it needs no shell syntax and works with bash, zsh, fish, tcsh and plain sh alike.
func shellEnv(login bool) environment {
	fallback := environment{Path: filepath.SplitList(os.Getenv("PATH"))}
	self, err := os.Executable()
	if err != nil {
		return fallback
	}
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = passwdShell()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, how := range []string{"-ic", "-c"} { // startup files that go on to zsh or tmux only answer the second one
		cmd := exec.CommandContext(ctx, shell, how, "'"+self+"' "+flag+" env")
		if login {
			cmd.Args[0] = "-" + filepath.Base(shell) // how sshd asks for a login shell
		}
		cmd.Env = append(os.Environ(), "TERM=dumb")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		cmd.WaitDelay = time.Second
		out, _ := cmd.Output()
		for _, line := range strings.Split(string(out), "\n") {
			var env environment
			if text, ok := strings.CutPrefix(line, mark); ok && json.Unmarshal([]byte(text), &env) == nil {
				return env
			}
		}
	}
	return fallback
}

func passwdShell() string {
	data, _ := os.ReadFile("/etc/passwd")
	uid := strconv.Itoa(os.Getuid())
	for _, line := range strings.Split(string(data), "\n") {
		if f := strings.Split(line, ":"); len(f) == 7 && f[2] == uid && f[6] != "" {
			return f[6]
		}
	}
	return "/bin/sh"
}

// edit changes a settings file through links, and with the rights it had before. change returns nil to leave it as it
// is. The result is a warning, or "".
func edit(file string, mode os.FileMode, failed string, change func([]byte) ([]byte, string)) string {
	var data []byte
	if _, err := os.Lstat(file); err == nil {
		file, err = filepath.EvalSymlinks(file)
		if err != nil {
			return failed // a link to nothing
		}
		st, err := os.Stat(file)
		if err != nil || !st.Mode().IsRegular() { // reading a pipe would take forever
			return failed
		}
		mode = st.Mode().Perm()
		if data, err = os.ReadFile(file); err != nil {
			return failed
		}
	} else if !os.IsNotExist(err) {
		return failed
	}
	changed, warning := change(data)
	if changed == nil {
		return warning
	}
	if len(changed) == 0 {
		os.Remove(file) // there was nothing before
		return ""
	}
	if again, w := change(changed); again != nil || w != "" { // did it end up in the right place?
		return failed
	}
	if os.MkdirAll(filepath.Dir(file), 0o755) != nil || replaceFile(file, changed, mode) != nil {
		return failed
	}
	return ""
}

// optionV is what Option+V types on a Mac, unless the terminal is told to use that key as Alt.
const optionV = "√"

// option finds the value of "name=value".
func option(args []string, name string) string {
	for _, a := range args {
		if value, ok := strings.CutPrefix(a, name+"="); ok {
			return value
		}
	}
	return ""
}

func keybindings(env environment) string {
	config := env.Config
	if !filepath.IsAbs(config) {
		config = filepath.Join(home(), ".claude")
	}
	return filepath.Join(config, "keybindings.json")
}

// bind adds a paste key to Claude Code's key bindings. Codex takes Ctrl+V and Alt+V as it is, and no other key.
func bind(file, key string) string {
	return edit(file, 0o644, "keybindings", func(data []byte) ([]byte, string) {
		if len(bytes.TrimSpace(data)) == 0 {
			data = []byte("{}\n")
		}
		return withKey(data, key)
	})
}

// unbind takes back a key that bind has added before the user chose another one.
func unbind(file string, args []string) {
	if key := option(args, "drop"); key != "" {
		edit(file, 0o644, "", func(data []byte) ([]byte, string) { return withoutKey(data, key), "" })
	}
}

func pasteWith(key string) string { return `"` + key + `": "chat:imagePaste"` }

// chatKeys finds the key bindings for the place where people write to Claude Code. blocks is the list of all of them, or
// nil if there is none.
func chatKeys(data []byte, each func(block, keys json.RawMessage, parsed map[string]any)) (blocks json.RawMessage, ok bool) {
	var root map[string]json.RawMessage
	if json.Unmarshal(data, &root) != nil || root == nil {
		return nil, false
	}
	blocks, some := root["bindings"]
	if !some {
		return nil, true
	}
	var list []json.RawMessage
	if json.Unmarshal(blocks, &list) != nil || list == nil {
		return nil, false
	}
	for _, raw := range list {
		var b struct {
			Context  string
			Bindings json.RawMessage
		}
		if json.Unmarshal(raw, &b) != nil || b.Context != "Chat" {
			continue
		}
		var keys map[string]any
		if json.Unmarshal(b.Bindings, &keys) != nil || keys == nil {
			return nil, false
		}
		each(raw, b.Bindings, keys)
	}
	return blocks, true
}

// withKey returns keybindings.json with the binding added and every other byte as it was, or nil if there is
// nothing to add.
func withKey(data []byte, key string) (changed []byte, warning string) {
	block := `{ "context": "Chat", "bindings": { ` + pasteWith(key) + ` } }`
	var chat []json.RawMessage
	bound, taken := false, false
	blocks, ok := chatKeys(data, func(raw, keys json.RawMessage, parsed map[string]any) {
		if cur, is := parsed[key]; is && !bound && !taken {
			bound, taken = cur == "chat:imagePaste", cur != "chat:imagePaste"
		}
		chat = []json.RawMessage{raw, keys}
	})
	switch {
	case !ok:
		return nil, "keybindings"
	case bound:
		return nil, ""
	case taken:
		return nil, "taken " + key
	case blocks == nil:
		return insertFirst(data, `"bindings": [`+block+`]`, data), ""
	case chat == nil:
		return insertFirst(data, block, data, blocks), ""
	}
	return insertFirst(data, pasteWith(key), data, blocks, chat[0], chat[1]), ""
}

// withoutKey returns keybindings.json without the line of withKey, or nil if it is not there.
func withoutKey(data []byte, key string) []byte {
	var found []json.RawMessage
	var from, to int
	line := regexp.MustCompile(regexp.QuoteMeta(pasteWith(key)) + `(,\s*)?`)
	blocks, _ := chatKeys(data, func(raw, keys json.RawMessage, parsed map[string]any) {
		if at := line.FindIndex(keys); at != nil && parsed[key] == "chat:imagePaste" {
			found, from, to = []json.RawMessage{raw, keys}, at[0], at[1]
		}
	})
	if found == nil {
		return nil
	}
	start := offset(data, data, blocks, found[0], found[1])
	changed := append(append([]byte{}, data[:start+from]...), data[start+to:]...)
	if !json.Valid(changed) { // somebody has moved the line
		return nil
	}
	return changed
}

// offset finds the last JSON value in path. Each value is a verbatim part of the one before it.
func offset(data []byte, path ...json.RawMessage) (at int) {
	for _, part := range path {
		at += bytes.Index(data[at:], part)
	}
	return at
}

// insertFirst puts text at the start of the last JSON value in path.
func insertFirst(data []byte, text string, path ...json.RawMessage) []byte {
	at := offset(data, path...)
	return insertInto(data, at, at+len(path[len(path)-1]), text)
}

// insertInto puts text at the start of the JSON object or list between from and to.
func insertInto(data []byte, from, to int, text string) []byte {
	inner := data[from:to]
	open := bytes.IndexAny(inner, "{[") + 1
	at := from + open
	rest := bytes.TrimLeft(inner[open:], " \t\r\n")
	if rest[0] != '}' && rest[0] != ']' {
		space := inner[open : len(inner)-len(rest)]
		text = string(space) + text + ","
	}
	return append(append(append([]byte{}, data[:at]...), text...), data[at:]...)
}
