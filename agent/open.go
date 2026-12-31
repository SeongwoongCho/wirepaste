//go:build linux

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// When somebody clicks a link, Claude Code on Linux runs the program that BROWSER names. For a file it runs dbus-send,
// which asks the file manager of the desktop to show it. If the user has turned that on in the app, both names are
// links to this program, and what was clicked opens on the user's own computer:
//
//	Claude Code -> wirepaste-open or dbus-send -> unix socket -> "wl-paste --wirepaste run" -> ssh -> desktop app
//
// For a file only its name goes this way. The app then fetches it with "wl-paste --wirepaste read", over a connection
// of its own, so that a big file does not keep a paste waiting.

const (
	opener   = "wirepaste-open"
	dbusSend = "dbus-send"
	program  = "wl-paste" // what the two are links to
)

// ---- the two programs ----

func openCommand(args []string) {
	if len(args) != 1 || args[0] == "" || args[0] == "--help" {
		fatal("usage: " + opener + " <web address or file>")
	}
	s := session(os.Environ())
	if s.atDesktop() {
		execReal("xdg-open", args, s.without("BROWSER")) // which may be this program
	}
	target := args[0]
	if !isWeb.MatchString(target) {
		var err error
		if target, err = fileToOpen(target); err != nil {
			fatal(err)
		}
	}
	if err := askToOpen(target, s); err != nil {
		fatal(err)
	}
}

func dbusSendCommand(args []string) {
	s := session(os.Environ())
	if file := fileToShow(args); file != "" && !s.atDesktop() {
		target, err := fileToOpen(file)
		if err == nil {
			err = askToOpen(target, s)
		}
		if err == nil {
			return
		}
		fmt.Fprintln(os.Stderr, "wirepaste:", err)
	}
	execReal(dbusSend, args, s)
	fatal("there is no other " + dbusSend + " on this server")
}

// fileToShow returns the file that a file manager is asked to show, or "" if this call is about something else.
func fileToShow(args []string) (file string) {
	const manager = "org.freedesktop.FileManager1"
	if !has(args, "--dest="+manager) || !has(args, manager+".ShowItems") {
		return ""
	}
	for _, a := range args {
		if list, ok := strings.CutPrefix(a, "array:string:"); ok && file == "" {
			file, _, _ = strings.Cut(list, ",file://")
		}
	}
	return file
}

var (
	isWeb    = regexp.MustCompile(`(?i)^https?://`)
	position = regexp.MustCompile(`:\d+(:\d+)?$`) // file.go:12:3
)

// fileToOpen returns the full path of a file, given as a path or as a file:// address.
func fileToOpen(name string) (string, error) {
	if u, err := url.Parse(name); err == nil && u.Scheme == "file" {
		if host, _ := os.Hostname(); u.Host != "" && u.Host != "localhost" && u.Host != host {
			return "", errors.New("this file is on another computer: " + u.Host)
		}
		name = u.Path
	}
	p, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	if short := position.ReplaceAllString(p, ""); !exists(p) && exists(short) {
		p = short
	}
	f, err := openRegular(p)
	if err != nil {
		return "", err
	}
	f.Close()
	return p, nil
}

func openRegular(p string) (*os.File, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0) // a pipe would wait for its other end
	if err != nil {
		return nil, err
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("not a file: " + p)
	}
	return f, nil
}

var refusals = map[string]string{
	"off":     "opening links and files is turned off in the settings of wirepaste on your computer",
	"local":   "this leads to an address of the server itself, which your computer cannot reach",
	"address": "wirepaste does not open this address",
	"often":   "too many links and files at once; try again in a minute",
}

func askToOpen(target string, s session) error {
	answer, _, err := query("OPEN "+base64.StdEncoding.EncodeToString([]byte(target))+"\n", links(hostTag(), s))
	switch {
	case err != nil:
		return err
	case answer == "ok":
		return nil
	case refusals[answer] != "":
		return errors.New(refusals[answer])
	}
	return errors.New("the desktop app sent an answer from another version")
}

// atDesktop tells whether the user sits in front of this server. Things have to open here then.
func (s session) atDesktop() bool {
	return (s.wayland() || s.get("DISPLAY") != "") && s.from() == ""
}

func (s session) without(key string) (kept session) {
	for _, v := range s {
		if !strings.HasPrefix(v, key+"=") {
			kept = append(kept, v)
		}
	}
	return kept
}

// ---- read ----

// read sends a file to the app: a line with its size, and then the file as it is.
func read(args []string) error {
	if len(args) == 0 {
		return errors.New("a file name is missing")
	}
	name, err := base64.RawURLEncoding.DecodeString(args[0]) // no shell on the way can stumble over it
	if err != nil {
		return err
	}
	f, err := openRegular(string(name))
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	report(map[string]int64{"size": st.Size()})
	_, err = io.CopyN(os.Stdout, f, st.Size()) // a log may grow meanwhile
	return err
}

// ---- install ----

func settingsFile(env environment) string {
	return filepath.Join(filepath.Dir(keybindings(env)), "settings.json")
}

// setUpOpen puts the two links next to our wl-paste and tells Claude Code about the one for web pages. Sessions that
// are open already notice both.
func setUpOpen(dir string, env environment, claude bool) (warnings []string) {
	for _, name := range []string{opener, dbusSend} {
		p := filepath.Join(dir, name)
		if to, _ := os.Readlink(p); to == program {
			continue
		}
		if _, err := os.Lstat(p); err == nil || os.Symlink(program, p) != nil { // somebody else's stays
			warnings = append(warnings, "openfiles "+p)
		}
	}
	if d := find(dbusSend, env.Path); d != "" && !ours(filepath.Join(d, dbusSend)) && len(warnings) == 0 {
		warnings = append(warnings, "openfiles "+filepath.Join(d, dbusSend))
	}
	if !claude {
		return warnings
	}
	if w := edit(settingsFile(env), 0o644, "opensettings", func(data []byte) ([]byte, string) {
		return withBrowser(data, filepath.Join(dir, opener))
	}); w != "" {
		warnings = append(warnings, w)
	}
	return warnings
}

func forgetOpen(dir string, env environment) {
	edit(settingsFile(env), 0o644, "", func(data []byte) ([]byte, string) { return withoutBrowser(data), "" })
	for _, name := range []string{opener, dbusSend} {
		if to, _ := os.Readlink(filepath.Join(dir, name)); to == program {
			os.Remove(filepath.Join(dir, name))
		}
	}
}

// member finds the value of a key in a JSON object: where it starts and ends, or zeros. ok is false if data is not an
// object.
func member(data []byte, key string) (at [2]int, ok bool) {
	d := json.NewDecoder(bytes.NewReader(data))
	if t, err := d.Token(); err != nil || t != json.Delim('{') || !json.Valid(data) {
		return at, false
	}
	for d.More() {
		name, err := d.Token()
		var value json.RawMessage
		if err != nil || d.Decode(&value) != nil {
			return at, false
		}
		if name == key { // the last one counts
			end := int(d.InputOffset())
			if at = [2]int{end - len(value), end}; !bytes.Equal(data[at[0]:at[1]], value) {
				return at, false
			}
		}
	}
	return at, true
}

const browser = "BROWSER"

// withBrowser returns settings.json with the variable added and every other byte as it was, or nil if there is nothing
// to add.
func withBrowser(data []byte, path string) (changed []byte, warning string) {
	const failed = "opensettings"
	if len(bytes.TrimSpace(data)) == 0 {
		data = []byte("{}\n")
	}
	quoted, _ := json.Marshal(path)
	line := `"` + browser + `": ` + string(quoted)
	env, ok := member(data, "env")
	if !ok {
		return nil, failed
	}
	if env[1] == 0 {
		return insertInto(data, 0, len(data), `"env": { `+line+` }`), ""
	}
	now, ok := member(data[env[0]:env[1]], browser)
	switch from, to := env[0]+now[0], env[0]+now[1]; {
	case !ok:
		return nil, failed
	case now[1] == 0:
		return insertInto(data, env[0], env[1], line), ""
	case bytes.Equal(data[from:to], quoted):
		return nil, ""
	case ourBrowser(data[from:to]): // in the folder where it was before
		return bytes.Join([][]byte{data[:from], quoted, data[to:]}, nil), ""
	}
	return nil, "openbrowser"
}

func ourBrowser(value []byte) bool { return bytes.HasSuffix(value, []byte("/"+opener+`"`)) }

// withoutBrowser returns settings.json without what withBrowser added, or nil if it is not there.
func withoutBrowser(data []byte) []byte {
	env, ok := member(data, "env")
	if !ok || env[1] == 0 {
		return nil
	}
	inner := data[env[0]:env[1]]
	now, ok := member(inner, browser)
	if !ok || now[1] == 0 || !ourBrowser(inner[now[0]:now[1]]) {
		return nil
	}
	if rest := withoutMember(inner, browser, now); len(bytes.TrimSpace(rest[1:len(rest)-1])) > 0 {
		return bytes.Join([][]byte{data[:env[0]], rest, data[env[1]:]}, nil)
	}
	data = withoutMember(data, "env", env)
	if string(data) == "{}\n" { // there was no file before
		return []byte{}
	}
	return data
}

// withoutMember cuts a key, its value and one comma out of a JSON object.
func withoutMember(data []byte, key string, value [2]int) []byte {
	const space = " \t\r\n"
	from, to := bytes.LastIndex(data[:value[0]], []byte(`"`+key+`"`)), value[1]
	if from < 0 { // the key is written in another way, such as "\u0065nv"
		return data
	}
	if rest := bytes.TrimLeft(data[to:], space); rest[0] == ',' {
		to = len(data) - len(bytes.TrimLeft(rest[1:], space))
	} else if before := bytes.TrimRight(data[:from], space); before[len(before)-1] == ',' {
		from = len(before) - 1
	}
	return append(append([]byte{}, data[:from]...), data[to:]...)
}
