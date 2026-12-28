//go:build linux

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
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

func TestWithKey(t *testing.T) {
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
		"used for another job": {`{"bindings":[{"context":"Chat","bindings":{"alt+v":"chat:cancel"}}]}`, "", "taken alt+v"},
		"second chat block":    {`{"bindings":[{"context":"Chat","bindings":{}},{"context":"Chat","bindings":{"alt+v":null}}]}`, "", "taken alt+v"},
		"null":                 {`null`, "", "keybindings"},
		"list is null":         {`{"bindings":null}`, "", "keybindings"},
		"not json":             {`{ // comment`, "", "keybindings"},
		"list of numbers":      {`{"bindings":[1]}`, `{"bindings":[{ "context": "Chat", "bindings": { ` + key + ` } },1]}`, ""},
		"chat without keys":    {`{"bindings":[{"context":"Chat"}]}`, "", "keybindings"},
	} {
		got, warning := withKey([]byte(c.in), "alt+v")
		if string(got) != c.want || warning != c.warning {
			t.Errorf("%s:\n got %q %q\nwant %q %q", name, got, warning, c.want, c.warning)
		}
		if got != nil {
			if again, w := withKey(got, "alt+v"); again != nil || w != "" {
				t.Errorf("%s: a second run changes it again: %q %q", name, again, w)
			}
		}
	}
}

func TestWithoutKey(t *testing.T) {
	const line = `"ctrl+g": "chat:imagePaste"`
	for name, before := range map[string]string{
		"nothing yet":  "{}",
		"other fields": `{ "$schema": "x" }`,
		"empty chat":   `{"bindings":[{"context":"Chat","bindings":{}}]}`,
		"other keys":   "{\n  \"bindings\": [\n    { \"context\": \"Chat\", \"bindings\": {\n      \"a\": \"1\",\n      \"b\": null\n    } }\n  ]\n}\n",
		"twice":        `{"bindings":[{"context":"Chat","bindings":{"a":"1"}},{"context":"Chat","bindings":{"a":"1"}}]}`,
		"other place":  `{"note":{"context":"Chat","bindings":{"a":"1"}},"bindings":[{"context":"Chat","bindings":{"a":"1"}}]}`,
	} {
		with, _ := withKey([]byte(before), "ctrl+g")
		without := withoutKey(with, "ctrl+g")
		if strings.Contains(string(without), "ctrl+g") || withoutKey(without, "ctrl+g") != nil || !json.Valid(without) {
			t.Errorf("%s: %s", name, without)
		}
		if strings.Contains(before, "Chat") && string(without) != before {
			t.Errorf("%s:\n got %q\nwant %q", name, without, before)
		}
	}
	for name, in := range map[string]string{
		"not there":     `{"bindings":[{"context":"Chat","bindings":{"alt+v":"chat:imagePaste"}}]}`,
		"another job":   `{"bindings":[{"context":"Chat","bindings":{"ctrl+g":"chat:externalEditor"}}]}`,
		"other context": `{"bindings":[{"context":"Global","bindings":{` + line + `}}]}`,
		"moved":         `{"bindings":[{"context":"Chat","bindings":{"a":"1",` + line + `}}]}`,
		"not json":      `{ // ` + line,
	} {
		if got := withoutKey([]byte(in), "ctrl+g"); got != nil {
			t.Errorf("%s: changed to %s", name, got)
		}
	}
}

func TestChangingTheKey(t *testing.T) {
	file := filepath.Join(t.TempDir(), "keybindings.json")
	bind(file, "alt+v")
	bind(file, optionV)
	unbind(file, []string{"drop=alt+x"}) // was never there
	bind(file, "ctrl+g")
	unbind(file, []string{"drop=ctrl+g", "key=alt+p"})
	bind(file, "alt+p")
	var got struct {
		Bindings []struct{ Bindings map[string]string }
	}
	data, _ := os.ReadFile(file)
	if err := json.Unmarshal(data, &got); err != nil || len(got.Bindings) != 1 {
		t.Fatalf("%v: %s", err, data)
	}
	want := map[string]string{"alt+v": "chat:imagePaste", "√": "chat:imagePaste", "alt+p": "chat:imagePaste"}
	if fmt.Sprint(got.Bindings[0].Bindings) != fmt.Sprint(want) {
		t.Errorf("%s", data)
	}
}

func FuzzWithKey(f *testing.F) {
	f.Add(`{"bindings":[{"context":"Chat","bindings":{"a":"b"}}]}`)
	f.Add(`{"a":{"bindings":[]},"bindings":[{"context":"Chat","bindings":{}}]}`)
	f.Fuzz(func(t *testing.T, in string) {
		if with, _ := withKey([]byte(in), "ctrl+g"); with != nil { // must not panic; edit checks the result
			withoutKey(with, "ctrl+g")
		}
		if without := withoutKey([]byte(in), "a"); without != nil && !json.Valid(without) {
			t.Errorf("%q became %q", in, without)
		}
	})
}

func TestBindKeepsLinkAndMode(t *testing.T) {
	dir := t.TempDir()
	real, link := filepath.Join(dir, "dotfiles.json"), filepath.Join(dir, "keybindings.json")
	os.WriteFile(real, []byte("{}"), 0o600)
	os.Symlink(real, link)
	if w := bind(link, "alt+v"); w != "" {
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
	const ours = header + empty
	const text = "a = \"\"\"\n[shell_environment_policy.set]\n\\\"\"\"\"\"\nb = '#'\n"
	for _, c := range []struct{ before, after string }{
		{"", ours},
		{"model = \"x\"\n", "model = \"x\"\n" + ours},
		{"[tui]\na = 1", "[tui]\na = 1\n" + ours},
		{"# [shell_environment_policy.set]\n", "# [shell_environment_policy.set]\n" + ours},
		{text, text + ours},
		{"[shell_environment_policy]\nexclude = [\"AWS_*\"]\n[tui]\n", "[shell_environment_policy]\nexclude = [\"AWS_*\"]\n[tui]\n" + ours},
		{"[shell_environment_policy.filters]\n\"AWS_*\" = \"exclude\"\n", "[shell_environment_policy.filters]\n\"AWS_*\" = \"exclude\"\n" + ours},
		{"[ shell_environment_policy . set ] # WAYLAND_DISPLAY\nA = \"1\"\n[tui]\n", "[ shell_environment_policy . set ] # WAYLAND_DISPLAY\n" + empty + "A = \"1\"\n[tui]\n"},
		{"a = 'set.WAYLAND_DISPLAY = 1'\n", "a = 'set.WAYLAND_DISPLAY = 1'\n" + ours},
		{"[mcp_servers.x.env]\nWAYLAND_DISPLAY = \"wayland-0\"\n", "[mcp_servers.x.env]\nWAYLAND_DISPLAY = \"wayland-0\"\n" + ours},
	} {
		got, warning := withEmpty([]byte(c.before))
		if string(got) != c.after || warning != "" {
			t.Errorf("%q: got %q %q", c.before, got, warning)
		}
		if again, warning := withEmpty(got); again != nil || warning != "" {
			t.Errorf("%q: not finished: %q %q", c.before, again, warning)
		}
		if back, _ := withoutEmpty(got); string(back) != string(endLine([]byte(c.before))) {
			t.Errorf("%q: came back as %q", c.before, back)
		}
	}
	for _, unsafe := range []string{"shell_environment_policy.inherit = \"all\"\n", "shell_environment_policy = { inherit = \"all\" }\n",
		"[shell_environment_policy]\nset = { A = \"1\" }\n", "[shell_environment_policy]\nset = { A = \"WAYLAND_DISPLAY\" }\n", "[shell_environment_policy]\nset = { A = \", WAYLAND_DISPLAY = \" }\n", "[shell_environment_policy]\n\"set\".A = \"1\"\n", "[shell_environment_policy]\n\"s\\u0065t\" = {}\n",
		"[\"shell_environment_polic\\u0079\"]\n", "[\"shell_environment_policy\"]\n", "a = \"\"\"\n", "a = 'b\n"} {
		if got, warning := withEmpty([]byte(unsafe)); got != nil || warning == "" {
			t.Errorf("%q: got %q %q", unsafe, got, warning)
		}
	}
	for _, done := range []string{"[shell_environment_policy]\nset = { WAYLAND_DISPLAY = \"\" }\n",
		"[shell_environment_policy]\nset = { LANG = \"C.UTF-8\", \"WAYLAND_DISPLAY\" = \"\" }\n",
		"[shell_environment_policy.set]\n\"WAYLAND_DISPLAY\" = \"\"\n"} {
		if got, warning := withEmpty([]byte(done)); got != nil || warning != "" {
			t.Errorf("%q: the user has done it already: got %q %q", done, got, warning)
		}
		if got, _ := withoutEmpty([]byte(done)); got != nil {
			t.Errorf("%q: took away a line of the user: %q", done, got)
		}
	}
	if got, _ := withoutEmpty([]byte(strings.ReplaceAll("[tui]\n"+ours, "\n", "\r\n"))); string(got) != "[tui]\r\n" {
		t.Errorf("other line breaks: %q", got)
	}
	if got, _ := withoutEmpty([]byte(strings.TrimSpace(ours))); got == nil || len(got) > 0 {
		t.Errorf("no line break at the end: %q", got)
	}
	if got, _ := withoutEmpty([]byte(ours + "A = \"1\"\n")); string(got) != header+"A = \"1\"\n" {
		t.Errorf("what the user added later has to stay: %q", got)
	}
}

func TestSetUpCodex(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	runtimeDir = "/nonexistent"
	env := environment{}
	read := func(name string) string {
		data, _ := os.ReadFile(filepath.Join(root, ".codex", name))
		return string(data)
	}
	line := "WAYLAND_DISPLAY='" + root + "/.cache/wirepaste/wayland'" + tag
	if hasCodex(env) {
		t.Error("there is no Codex here")
	}
	if w := setUpCodex(env, false, false); w != "codexnew" || read(".env") != line || read("config.toml") != header+empty {
		t.Errorf("%q %q %q", w, read(".env"), read("config.toml"))
	}
	if w := setUpCodex(env, false, false); w != "" || !hasCodex(env) {
		t.Errorf("the second time: %q", w)
	}
	forgetCodex(env)
	if left, err := os.ReadDir(filepath.Join(root, ".codex")); err == nil {
		t.Errorf("left behind: %v", left)
	}
	if w := setUpCodex(env, true, false); w != "codexnew" || read(".env") != line+sshLine {
		t.Errorf("in a container: %q %q", w, read(".env"))
	}
	if w := setUpCodex(env, true, false); w != "" {
		t.Errorf("in a container, the second time: %q", w)
	}
	forgetCodex(env)
	os.Mkdir(filepath.Join(root, ".codex"), 0o700)
	os.WriteFile(filepath.Join(root, ".codex", ".env"), []byte("OPENAI_API_KEY=x"), 0o600)
	if w := setUpCodex(env, false, false); w != "codexnew" || read(".env") != "OPENAI_API_KEY=x\n"+line {
		t.Errorf("%q %q", w, read(".env"))
	}
	forgetCodex(env)
	if read(".env") != "OPENAI_API_KEY=x\n" {
		t.Errorf("%q", read(".env"))
	}
	os.WriteFile(filepath.Join(root, ".codex", ".env"), []byte("WAYLAND_DISPLAY=wayland-0\n"), 0o600)
	os.Remove(filepath.Join(root, ".codex", "config.toml"))
	if w := setUpCodex(env, false, false); w != "codexenv" || read(".env") != "WAYLAND_DISPLAY=wayland-0\n" || read("config.toml") != "" {
		t.Errorf("another desktop: %q %q", w, read(".env"))
	}
}

// TestWayland speaks the protocol by hand. The end-to-end test does the same with the real Codex.
func TestWayland(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	os.MkdirAll(cacheDir(), 0o700)
	app, err := listen(filepath.Join(cacheDir(), hostTag()+short("192.0.2.1")+"-00000001-00000001"), time.Now())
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
		{"in a container", session{"WAYLAND_DISPLAY=" + waylandPaths()[0]}, "image/png", nil, started + "5.0 ff000000.0 5.1 done"},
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
	runtimeDir = "/nonexistent"
	p := waylandPaths()[0]
	serves := func(w *wayland) bool {
		c, err := net.Dial("unix", p)
		if err == nil {
			c.Close()
		}
		now, _ := os.Lstat(p)
		return err == nil && w.l != nil && os.SameFile(now, w.file)
	}
	a, b := wayland{path: p}, wayland{path: p}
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
	mine := filepath.Join(cacheDir(), "file")
	os.WriteFile(mine, []byte("x"), 0o600)
	c := wayland{path: mine}
	c.keep(true)
	if data, _ := os.ReadFile(mine); c.l != nil || string(data) != "x" {
		t.Error("took the place of a file that is not a socket")
	}
	a.l.Close() // a crash leaves the file behind
	b = wayland{path: p}
	b.keep(false)
	if b.l != nil {
		t.Error("too early")
	}
	old := time.Now().Add(-2 * time.Minute)
	os.Chtimes(p, old, old)
	b.keep(false)
	if !serves(&b) {
		t.Error("a dead socket has to be replaced")
	}
}

func TestEditLeavesOddFilesAlone(t *testing.T) {
	dir := t.TempDir()
	link, pipe := filepath.Join(dir, "link"), filepath.Join(dir, "pipe")
	os.Symlink(filepath.Join(dir, "nothing"), link)
	syscall.Mkfifo(pipe, 0o600)
	for _, p := range []string{link, pipe, dir} {
		if w := edit(p, 0o600, "failed", func([]byte) ([]byte, string) { return []byte("x"), "" }); w != "failed" {
			t.Errorf("%s: got %q", p, w)
		}
	}
	if to, _ := os.Readlink(link); to != filepath.Join(dir, "nothing") {
		t.Error("the link was replaced")
	}
}

func TestTmuxComesFromOurPath(t *testing.T) {
	ours, theirs := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(ours, "tmux"), []byte("#!/bin/sh\necho SSH_CONNECTION=ours $EVIL\n"), 0o755)
	os.WriteFile(filepath.Join(theirs, "tmux"), []byte("#!/bin/sh\necho SSH_CONNECTION=theirs\n"), 0o755)
	t.Setenv("PATH", ours)
	if from := strings.TrimSpace((session{"TMUX=x", "PATH=" + theirs, "EVIL=evil"}).from()); from != "ours" {
		t.Errorf("got %q", from)
	}
}

func FuzzCodexConfig(f *testing.F) {
	f.Add([]byte("a = \"\"\"\n\"\"\"\n[shell_environment_policy]\nexclude = [] # x\n[shell_environment_policy.set]\n[b]\n"))
	f.Add([]byte(header + empty))
	f.Fuzz(func(t *testing.T, data []byte) {
		got, _ := withEmpty(data)
		if got == nil {
			return
		}
		if again, w := withEmpty(got); again != nil || w != "" {
			return // edit does not write such a result
		}
		if back, _ := withoutEmpty(got); !bytes.Contains(data, []byte("# wirepaste")) && !bytes.Equal(back, endLine(data)) {
			t.Errorf("%q came back as %q", data, back)
		}
	})
}

func TestLinks(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	os.MkdirAll(cacheDir(), 0o700)
	other, one, two := short("other host")+"-", short("192.0.2.1")+"-", short("192.0.2.2")+"-"
	for i, name := range []string{hostTag() + one + "00000001-00000001", hostTag() + two + "00000002-00000001", other + two + "00000002-00000002", "wayland"} {
		l, err := listen(filepath.Join(cacheDir(), name), time.Now().Add(time.Duration(i)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
	}
	for _, c := range []struct{ host, from, want string }{
		{hostTag(), "192.0.2.1", "1-1 2-1"}, {hostTag(), "", "2-1 1-1"}, // the one the user came to last
		{"", "192.0.2.1", "1-1 2-2 2-1"}, {"", "", "2-2 2-1 1-1"},
	} {
		var got []string
		for _, name := range links(c.host, session{"SSH_CONNECTION=" + c.from + " 5"}) {
			got = append(got, name[25:26]+"-"+name[34:])
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%q from %q: got %q, want %q", c.host, c.from, got, c.want)
		}
	}
}

func TestSetUpCodexIsAllOrNothing(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	runtimeDir = "/nonexistent"
	os.Mkdir(filepath.Join(root, ".codex"), 0o700)
	os.Symlink("/proc/version", filepath.Join(root, ".codex", ".env")) // can be read, but its folder takes no new file
	if w := setUpCodex(environment{}, false, false); w != "codexenv" || exists(filepath.Join(root, ".codex", "config.toml")) {
		t.Errorf("got %q", w)
	}
	os.Remove(filepath.Join(root, ".codex", ".env"))
	setUpCodex(environment{}, false, false)
	works := files(root)
	other := environment{Codex: filepath.Join(root, "other")} // a second settings folder, which has to be refused
	os.Mkdir(other.Codex, 0o700)
	os.WriteFile(filepath.Join(other.Codex, "config.toml"), []byte("[shell_environment_policy]\nset = { A = \"1\" }\n"), 0o600)
	if w := setUpCodex(other, false, false); w != "codexconfig" {
		t.Errorf("got %q", w)
	}
	os.RemoveAll(other.Codex)
	if now := files(root); works == "" || now != works {
		t.Errorf("the first folder was changed:\n%s\n%s", works, now)
	}
}

func TestRealDesktopIsLeftAlone(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	runtimeDir = filepath.Join(root, "run")
	os.MkdirAll(runtimeDir, 0o700)
	os.WriteFile(filepath.Join(runtimeDir, "wayland-0"), nil, 0o600)
	for _, c := range []struct {
		anyway bool
		want   string
	}{{false, "codexdesktop"}, {true, "codexnew"}, {false, ""}} { // once the user has decided, that stays
		if w := setUpCodex(environment{}, false, c.anyway); w != c.want || exists(filepath.Join(root, ".codex", ".env")) == (c.want == "codexdesktop") {
			t.Errorf("%v: got %q, want %q", c.anyway, w, c.want)
		}
	}
}

func files(dir string) (all string) {
	filepath.Walk(dir, func(p string, st os.FileInfo, err error) error {
		if err == nil && st.Mode().IsRegular() {
			data, _ := os.ReadFile(p)
			all += p + ": " + string(data)
		}
		return nil
	})
	return all
}
