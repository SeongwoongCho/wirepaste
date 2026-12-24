//go:build linux

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestWithAltV(t *testing.T) {
	const key = `"alt+v": "chat:imagePaste"`
	for name, c := range map[string]struct{ in, want, warning string }{
		"empty object":  {`{}`, `{"bindings": [{ "context": "Chat", "bindings": { ` + key + ` } }]}`, ""},
		"other fields":  {`{ "$schema": "x" }`, `{ "bindings": [{ "context": "Chat", "bindings": { ` + key + ` } }], "$schema": "x" }`, ""},
		"empty list":    {`{"bindings": []}`, `{"bindings": [{ "context": "Chat", "bindings": { ` + key + ` } }]}`, ""},
		"other context": {`{"bindings":[{"context":"Global","bindings":{"a":"b"}}]}`, `{"bindings":[{ "context": "Chat", "bindings": { ` + key + ` } },{"context":"Global","bindings":{"a":"b"}}]}`, ""},
		"empty chat":    {`{"bindings":[{"context":"Chat","bindings":{}}]}`, `{"bindings":[{"context":"Chat","bindings":{` + key + `}}]}`, ""},
		"order and layout stay": {
			"{\n  \"bindings\": [\n    {\n      \"context\": \"Chat\",\n      \"bindings\": {\n        \"z\": \"1\",\n        \"a\": \"<2>\"\n      }\n    }\n  ]\n}\n",
			"{\n  \"bindings\": [\n    {\n      \"context\": \"Chat\",\n      \"bindings\": {\n        " + key + ",\n        \"z\": \"1\",\n        \"a\": \"<2>\"\n      }\n    }\n  ]\n}\n", ""},
		"already there":        {`{"bindings":[{"context":"Chat","bindings":{"alt+v":"chat:imagePaste"}}]}`, "", ""},
		"used for another job": {`{"bindings":[{"context":"Chat","bindings":{"alt+v":"chat:cancel"}}]}`, "", "altv"},
		"second chat block":    {`{"bindings":[{"context":"Chat","bindings":{}},{"context":"Chat","bindings":{"alt+v":null}}]}`, "", "altv"},
		"null":                 {`null`, "", "keybindings"},
		"list is null":         {`{"bindings":null}`, "", "keybindings"},
		"not json":             {`{ // comment`, "", "keybindings"},
		"list of numbers":      {`{"bindings":[1]}`, `{"bindings":[{ "context": "Chat", "bindings": { ` + key + ` } },1]}`, ""},
		"chat without keys":    {`{"bindings":[{"context":"Chat"}]}`, "", "keybindings"},
	} {
		got, warning := withAltV([]byte(c.in))
		if string(got) != c.want || warning != c.warning {
			t.Errorf("%s:\n got %q %q\nwant %q %q", name, got, warning, c.want, c.warning)
		}
		if got != nil {
			if again, w := withAltV(got); again != nil || w != "" {
				t.Errorf("%s: a second run changes it again: %q %q", name, again, w)
			}
		}
	}
}

func FuzzWithAltV(f *testing.F) {
	f.Add(`{"bindings":[{"context":"Chat","bindings":{"a":"b"}}]}`)
	f.Add(`{"a":{"bindings":[]},"bindings":[{"context":"Chat","bindings":{}}]}`)
	f.Fuzz(func(t *testing.T, in string) {
		withAltV([]byte(in)) // must not panic; bindAltV checks the result
	})
}

func TestBindAltVKeepsLinkAndMode(t *testing.T) {
	dir := t.TempDir()
	real, link := filepath.Join(dir, "dotfiles.json"), filepath.Join(dir, "keybindings.json")
	os.WriteFile(real, []byte("{}"), 0o600)
	os.Symlink(real, link)
	if w := bindAltV(link); w != "" {
		t.Fatal(w)
	}
	st, _ := os.Lstat(link)
	if st.Mode()&os.ModeSymlink == 0 {
		t.Error("the symlink was replaced")
	}
	if st, _ := os.Stat(real); st.Mode().Perm() != 0o600 {
		t.Error("mode changed to", st.Mode())
	}
	if data, _ := os.ReadFile(real); !strings.Contains(string(data), "alt+v") {
		t.Errorf("not written: %s", data)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".*")); len(left) != 0 {
		t.Error("left behind:", left)
	}
}

func TestSharedHome(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	os.MkdirAll(cacheDir(), 0o700)
	const me, other = "0a0a0a0a-", "0b0b0b0b-"
	put := func(name string, age time.Duration) {
		p := filepath.Join(cacheDir(), name)
		os.WriteFile(p, nil, 0o600)
		os.Chtimes(p, time.Now().Add(-age), time.Now().Add(-time.Hour))
	}
	put(hostTag()+"11111111-"+me+"00000001", 0)
	put("ffffffff-11111111-"+me+"00000002", time.Hour) // died long ago
	if n := elsewhere(""); n != 0 {
		t.Error("nobody is connected elsewhere, but it says", n)
	}
	put("ffffffff-11111111-"+me+"00000003", 5*time.Second)
	put("ffffffff-11111111-"+other+"00000004", 5*time.Second)
	if all, others := elsewhere(""), elsewhere(me[:8]); all != 2 || others != 1 {
		t.Error(all, others)
	}
}

func TestPlace(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	mk := func(p, content string) string {
		p = filepath.Join(root, p)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if content != "" {
			os.WriteFile(p, []byte(content), 0o755)
		}
		return p
	}
	local, tools := filepath.Join(root, ".local/bin"), filepath.Join(root, "tools")
	claude := filepath.Join(root, ".npm/bin")
	mk(".npm/bin/claude", "x")
	mk("tools/x", "x")
	check := func(name string, login, plain []string, wantDir, wantForeign string) {
		t.Helper()
		if dir, foreign := place(login, plain, []string{local, claude}); dir != wantDir || foreign != wantForeign {
			t.Errorf("%s: got %q %q, want %q %q", name, dir, foreign, wantDir, wantForeign)
		}
	}
	check("nothing suitable", []string{tools}, nil, "", "")
	check("next to claude", []string{tools, claude}, nil, claude, "")
	mk(".local/bin/x", "x")
	check("local bin first", []string{claude, local}, nil, local, "")
	check("known to every shell", []string{claude, local}, []string{claude}, claude, "")
	theirs := mk(".local/bin/wl-paste", "#!/bin/sh")
	check("another tool in the way", []string{local, claude}, nil, "", theirs)
	check("before another tool", []string{claude, local}, nil, claude, "")
	mk(".local/bin/wl-paste", mark)
	check("an update stays", []string{claude, local}, []string{claude}, local, "")
}

func TestCodexSettings(t *testing.T) {
	const ours = header + exclude
	for _, c := range []struct{ before, after string }{
		{"", ours},
		{"model = \"x\"\n", "model = \"x\"\n" + ours},
		{"[tui]\na = 1", "[tui]\na = 1\n" + ours},
		{"# [shell_environment_policy]\n", "# [shell_environment_policy]\n" + ours},
		{"[shell_environment_policy]\ninherit = \"core\"\n[tui]\n", "[shell_environment_policy]\n" + exclude + "inherit = \"core\"\n[tui]\n"},
		{"[ shell_environment_policy ] # mine\nignore_default_excludes = true\n", "[ shell_environment_policy ] # mine\n" + exclude + "ignore_default_excludes = true\n"},
		{"[shell_environment_policy]\nexclude = [\"AWS_*\"]\n", "[shell_environment_policy]\nexclude = [" + item + "\"AWS_*\"]\n"},
		{"[shell_environment_policy]\nexclude = []\n", "[shell_environment_policy]\nexclude = [" + item + "]\n"},
	} {
		got, warning := withExclude([]byte(c.before))
		if string(got) != c.after || warning != "" {
			t.Errorf("%q: got %q %q", c.before, got, warning)
		}
		if again, warning := withExclude(got); again != nil || warning != "" {
			t.Errorf("%q: not finished: %q %q", c.before, again, warning)
		}
		if back, _ := withoutExclude(got); string(back) != string(endLine([]byte(c.before))) {
			t.Errorf("%q: came back as %q", c.before, back)
		}
	}
	for _, unsafe := range []string{"shell_environment_policy.inherit = \"all\"\n", "shell_environment_policy = { inherit = \"all\" }\n",
		"[shell_environment_policy]\n[shell_environment_policy.filters]\n\"A\" = \"exclude\"\n", "[shell_environment_policy]\n\"exclude\" = []\n",
		"[shell_environment_policy]\nfilters = {}\n"} {
		if got, warning := withExclude([]byte(unsafe)); got != nil || warning == "" {
			t.Errorf("%q: got %q %q", unsafe, got, warning)
		}
	}
	if got, warning := withExclude([]byte("[shell_environment_policy.filters]\nWAYLAND_DISPLAY = \"exclude\"\n")); got != nil || warning != "" {
		t.Errorf("the user has done it already: got %q %q", got, warning)
	}
	// What the user wrote stays, also inside our section and when it looks like ours.
	if got, _ := withoutExclude([]byte(ours + "inherit = \"core\"\n")); string(got) != header+"inherit = \"core\"\n" {
		t.Errorf("got %q", got)
	}
	if got, _ := withoutExclude([]byte("[shell_environment_policy]\nexclude = [\"WAYLAND_DISPLAY\"]\n")); got != nil {
		t.Errorf("got %q", got)
	}
}

func TestSetUpCodex(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	env := environment{}
	read := func(name string) string {
		data, _ := os.ReadFile(filepath.Join(root, ".codex", name))
		return string(data)
	}
	line := "WAYLAND_DISPLAY='" + root + "/.cache/wirepaste/wayland'" + tag
	if hasCodex(env) {
		t.Error("there is no Codex here")
	}
	if w := setUpCodex(env); w != "codexnew" || read(".env") != line || read("config.toml") != header+exclude {
		t.Errorf("%q %q %q", w, read(".env"), read("config.toml"))
	}
	if w := setUpCodex(env); w != "" || !hasCodex(env) {
		t.Errorf("the second time: %q", w)
	}
	forgetCodex(env)
	if left, err := os.ReadDir(filepath.Join(root, ".codex")); err == nil {
		t.Errorf("left behind: %v", left)
	}
	os.Mkdir(filepath.Join(root, ".codex"), 0o700)
	os.WriteFile(filepath.Join(root, ".codex", ".env"), []byte("OPENAI_API_KEY=x"), 0o600)
	if w := setUpCodex(env); w != "codexnew" || read(".env") != "OPENAI_API_KEY=x\n"+line {
		t.Errorf("%q %q", w, read(".env"))
	}
	forgetCodex(env)
	if read(".env") != "OPENAI_API_KEY=x\n" {
		t.Errorf("%q", read(".env"))
	}
	os.WriteFile(filepath.Join(root, ".codex", ".env"), []byte("WAYLAND_DISPLAY=wayland-0\n"), 0o600)
	if w := setUpCodex(env); w != "codexenv" || read(".env") != "WAYLAND_DISPLAY=wayland-0\n" {
		t.Errorf("another desktop: %q %q", w, read(".env"))
	}
}

// TestWayland speaks the protocol by hand. The end-to-end test does the same with the real Codex.
func TestWayland(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	os.MkdirAll(cacheDir(), 0o700)
	app, err := listen(hostTag()+short("192.0.2.1")+"-00000001-00000001", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	image, types := bytes.Repeat([]byte("image"), 50_000), make(chan string, 9) // more than a pipe holds
	go func() {
		for {
			c, err := app.Accept()
			if err != nil {
				return
			}
			ask := make([]byte, 16)
			if n, _ := c.Read(ask); string(ask[:n]) == "TYPES" {
				io.WriteString(c, <-types)
			} else {
				io.WriteString(c, base64.StdEncoding.EncodeToString(image))
			}
			c.Close()
		}
	}()
	// talk sends requests and returns every event until the first "done", or "closed".
	talk := func(who session, requests ...[]uint32) (events []string, conn *net.UnixConn) {
		pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		if err != nil {
			t.Fatal(err)
		}
		end := func(fd int) *net.UnixConn {
			f := os.NewFile(uintptr(fd), "")
			defer f.Close()
			c, _ := net.FileConn(f)
			return c.(*net.UnixConn)
		}
		conn = end(pair[0])
		t.Cleanup(func() { conn.Close() })
		go serveWayland(end(pair[1]), who)
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		for _, r := range append(requests, []uint32{1, 0, 99}) { // the last one is sync
			m := binary.NativeEndian.AppendUint32(nil, r[0])
			m = binary.NativeEndian.AppendUint32(m, uint32(4+4*len(r[1:]))<<16|r[1])
			for _, v := range r[2:] {
				m = binary.NativeEndian.AppendUint32(m, v)
			}
			conn.Write(m)
		}
		for {
			head := make([]byte, 8)
			if _, err := io.ReadFull(conn, head); err != nil {
				return append(events, "closed"), conn
			}
			what := binary.NativeEndian.Uint32(head[4:])
			rest := make([]byte, what>>16-8)
			io.ReadFull(conn, rest)
			id := binary.NativeEndian.Uint32(head)
			if id == 99 {
				return append(events, "done"), conn
			}
			events = append(events, fmt.Sprintf("%x.%d", id, what&0xffff))
		}
	}
	registry := []uint32{1, 1, 2}
	seat, manager := []uint32{2, 0, 1, 1, 0, 2, 3}, []uint32{2, 0, 2, 1, 0, 1, 4} // bind: number, "", version, id
	device := []uint32{4, 1, 5, 3}
	started := "2.0 2.0 2.0 3.0 3.1 "
	ssh := session{"SSH_CONNECTION=192.0.2.1 5 192.0.2.2 22"}
	for _, c := range []struct {
		name  string
		who   session
		types string
		last  []uint32
		want  string
	}{
		{"an image", ssh, "image/jpeg", nil, started + "5.0 ff000000.0 5.1 done"},
		{"no image", ssh, "none", nil, started + "5.1 done"},
		{"copying a text", ssh, "none", []uint32{4, 0, 6}, started + "5.1 closed"},
		{"ssh -X", append(session{"DISPLAY=:1"}, ssh...), "none", nil, "closed"},
		{"at the server", session{"DISPLAY=:0"}, "", nil, "closed"},
		{"at a server with Wayland", session{"WAYLAND_DISPLAY=wayland-0"}, "", nil, "closed"},
		{"in a container", session{"WAYLAND_DISPLAY=" + waylandPath()}, "image/png", nil, started + "5.0 ff000000.0 5.1 done"},
	} {
		if c.types != "" {
			types <- c.types
		}
		requests := [][]uint32{registry, seat, manager, device}
		if c.last != nil {
			requests = append(requests, c.last)
		}
		if events, _ := talk(c.who, requests...); strings.Join(events, " ") != c.want {
			t.Errorf("%s: got %q, want %q", c.name, strings.Join(events, " "), c.want)
		}
	}
	types <- "image/png"
	_, conn := talk(ssh, registry, seat, manager, device)
	r, w, _ := os.Pipe()
	m := binary.NativeEndian.AppendUint32(nil, 0xff000000)
	m = binary.NativeEndian.AppendUint32(m, 12<<16)
	m = append(m, 0, 0, 0, 0)
	conn.WriteMsgUnix(m, syscall.UnixRights(int(w.Fd())), nil)
	w.Close()
	if got, _ := io.ReadAll(r); !bytes.Equal(got, image) {
		t.Errorf("got %d bytes, want %d", len(got), len(image))
	}
}

func TestWaylandTakesTurns(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	os.MkdirAll(cacheDir(), 0o700)
	serves := func(w *wayland) bool {
		c, err := dial(waylandName)
		if err == nil {
			c.Close()
		}
		now, _ := os.Lstat(waylandPath())
		return err == nil && w.l != nil && os.SameFile(now, w.file)
	}
	var a, b wayland
	a.keep(true)
	b.keep(false)
	if !serves(&a) || b.l != nil {
		t.Error("one is enough")
	}
	b.keep(true) // a new connection
	a.keep(false)
	if !serves(&b) || a.l != nil {
		t.Error("the new one has to take over")
	}
	b.stop()
	b.l.Close()
	a.keep(false)
	if !serves(&a) {
		t.Error("the other one has to step in")
	}
	a.l.Close() // a crash leaves the file behind
	b = wayland{}
	b.keep(false)
	if b.l != nil {
		t.Error("too early")
	}
	old := time.Now().Add(-2 * time.Minute)
	os.Chtimes(waylandPath(), old, old)
	b.keep(false)
	if !serves(&b) {
		t.Error("a dead socket has to be replaced")
	}
}
