//go:build linux

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestBrowserSetting(t *testing.T) {
	const line = `"BROWSER": "/h/bin/wirepaste-open"`
	for name, c := range map[string]struct{ in, want, warning string }{
		"no file":       {"", `{"env": { ` + line + " }}\n", ""},
		"no env":        {"{\n  \"tui\": \"fullscreen\"\n}\n", "{\n  \"env\": { " + line + " },\n  \"tui\": \"fullscreen\"\n}\n", ""},
		"empty env":     {`{"a":{},"env":{}}`, `{"a":{},"env":{` + line + `}}`, ""},
		"other env":     {`{"env": {"A": "{\"env\":{}}"}, "z": 1}`, `{"env": {` + line + `,"A": "{\"env\":{}}"}, "z": 1}`, ""},
		"env inside":    {`{"hooks":{"env":{"A":"1"}},"env":{"A":"1"}}`, `{"hooks":{"env":{"A":"1"}},"env":{` + line + `,"A":"1"}}`, ""},
		"there":         {`{"env":{` + line + `}}`, "", ""},
		"moved folder":  {`{"env":{"BROWSER": "/old/wirepaste-open","A":"1"}}`, `{"env":{` + line + `,"A":"1"}}`, ""},
		"another one":   {`{"env":{"BROWSER":"firefox"}}`, "", "openbrowser"},
		"env is a list": {`{"env":[]}`, "", "opensettings"},
		"env is null":   {`{"env":null}`, "", "opensettings"},
		"comment":       {`{ // x` + "\n}", "", "opensettings"},
		"list":          {`[]`, "", "opensettings"},
		"two objects":   {`{} {}`, "", "opensettings"},
	} {
		got, warning := withBrowser([]byte(c.in), "/h/bin/wirepaste-open")
		if string(got) != c.want || warning != c.warning {
			t.Errorf("%s:\n got %q %q\nwant %q %q", name, got, warning, c.want, c.warning)
		}
		if got == nil || name == "moved folder" {
			continue
		}
		if again, w := withBrowser(got, "/h/bin/wirepaste-open"); again != nil || w != "" {
			t.Errorf("%s: a second run changes it again: %q %q", name, again, w)
		}
		if back := withoutBrowser(got); string(back) != c.in && name != "empty env" || back == nil {
			t.Errorf("%s: taken back:\n got %q\nwant %q", name, back, c.in)
		}
	}
	for in, want := range map[string]string{ // Claude Code or the user has written the file anew
		"{\n  \"a\": 1,\n  \"env\": {\n    " + line + "\n  }\n}\n":                `{"a":1}`,
		"{\n  \"env\": {\n    \"A\": \"1\",\n    " + line + "\n  }\n}\n":          `{"env":{"A":"1"}}`,
		"{\"env\": {\"A\": \"1\" , " + line + " , \"B\": \"BROWSER\"}, \"b\": 2}": `{"env":{"A":"1","B":"BROWSER"},"b":2}`,
	} {
		got := withoutBrowser([]byte(in))
		var x, y any
		if json.Unmarshal(got, &x) != nil || json.Unmarshal([]byte(want), &y) != nil || asJSON(x) != asJSON(y) {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
	for _, in := range []string{`{}`, ``, `{"env":{}}`, `{"env":{"BROWSER":"firefox"}}`, `{"env":{"BROWSER":1}}`, `nonsense`, `{"env":1}`} {
		if got := withoutBrowser([]byte(in)); got != nil {
			t.Errorf("%q: changed to %q", in, got)
		}
	}
}

func asJSON(v any) string { data, _ := json.Marshal(v); return string(data) }

func FuzzBrowserSetting(f *testing.F) {
	f.Add(`{"env":{"A":"1"},"b":[{}]}`)
	f.Add(`{"env":{},"\u0065nv":{"BROWSER":"x"}}`)
	f.Fuzz(func(t *testing.T, in string) {
		with, _ := withBrowser([]byte(in), "/h/wirepaste-open")
		if with == nil {
			return
		}
		if again, w := withBrowser(with, "/h/wirepaste-open"); again != nil || w != "" {
			t.Skip() // edit does not write such a file
		}
		if back := withoutBrowser(with); len(back) > 0 && !json.Valid(back) {
			t.Errorf("%q\n%q\n%q", in, with, back)
		}
	})
}

func TestSetUpOpen(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin, system := filepath.Join(home, "bin"), filepath.Join(home, "system")
	os.MkdirAll(bin, 0o755)
	os.MkdirAll(system, 0o755)
	os.WriteFile(filepath.Join(bin, program), []byte(mark), 0o755)
	os.WriteFile(filepath.Join(system, dbusSend), []byte("#!/bin/sh\n"), 0o755)
	env := environment{Path: []string{bin, system}}
	before := files(home)
	for i := 0; i < 2; i++ {
		if w := setUpOpen(bin, env, true, ""); len(w) != 0 {
			t.Error("warnings:", w)
		}
	}
	if data, _ := os.ReadFile(settingsFile(env)); !strings.Contains(string(data), bin+"/wirepaste-open") {
		t.Errorf("settings: %s", data)
	}
	forgetOpen(bin, env)
	os.Remove(filepath.Dir(settingsFile(env)))
	if after := files(home); after != before {
		t.Errorf("left behind:\n%s\nbefore:\n%s", after, before)
	}
	if w := setUpOpen(bin, environment{Path: []string{system, bin}}, true, ""); len(w) != 1 || w[0] != "openfiles "+filepath.Join(system, dbusSend) {
		t.Error("the other dbus-send comes first:", w)
	}
	forgetOpen(bin, env)
	theirs := filepath.Join(bin, dbusSend)
	os.WriteFile(theirs, []byte("#!/bin/sh\n"), 0o755)
	if w := setUpOpen(bin, env, true, ""); len(w) != 1 || w[0] != "openfiles "+theirs {
		t.Error("somebody else's dbus-send:", w)
	}
	forgetOpen(bin, env)
	if data, _ := os.ReadFile(theirs); string(data) != "#!/bin/sh\n" {
		t.Errorf("changed somebody else's dbus-send: %q", data)
	}
}

func TestFileToShow(t *testing.T) {
	call := func(what, list string) []string {
		return []string{"--session", "--print-reply", "--dest=org.freedesktop.FileManager1", "--type=method_call",
			"/org/freedesktop/FileManager1", "org.freedesktop.FileManager1." + what, "array:string:" + list, "string:"}
	}
	if got := fileToShow(call("ShowItems", "file:///a,b.png,file:///c.png")); got != "file:///a,b.png" {
		t.Errorf("got %q", got)
	}
	for _, args := range [][]string{nil, {"--help"}, call("ShowFolders", "file:///a"), call("ShowItems", "file:///a")[3:]} {
		if got := fileToShow(args); got != "" {
			t.Errorf("%q: got %q", args, got)
		}
	}
}

func TestFileToOpen(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	odd := filepath.Join(dir, "a b#c%?한.txt")
	os.WriteFile(odd, nil, 0o600)
	os.WriteFile("x.go", nil, 0o600)
	os.WriteFile("y:7", nil, 0o600)
	syscall.Mkfifo("pipe", 0o600)
	for in, want := range map[string]string{
		"x.go": "x.go", "./x.go:12": "x.go", "x.go:12:3": "x.go", "y:7": "y:7",
		"file://" + dir + "/x.go": "x.go", "file://localhost" + dir + "/x.go#L10": "x.go",
		"file://" + dir + "/a%20b%23c%25%3F%ED%95%9C.txt": filepath.Base(odd), odd: filepath.Base(odd),
	} {
		if got, err := fileToOpen(in); err != nil || got != filepath.Join(dir, want) {
			t.Errorf("%q: got %q %v", in, got, err)
		}
	}
	for in, want := range map[string]string{dir: dir + "/", "file://" + dir + "/": dir + "/", "/": "/"} {
		if got, err := fileToOpen(in); err != nil || got != want {
			t.Errorf("%q: got %q %v", in, got, err)
		}
	}
	for _, in := range []string{"pipe", "nothing", "file://elsewhere" + dir + "/x.go", "mailto:a@b.example", "/dev/zero"} {
		if got, err := fileToOpen(in); err == nil {
			t.Errorf("%q: opened as %q", in, got)
		}
	}
}

// The two programs are links to the real one, so this builds it and talks to it the way the app does.
func TestAsk(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, program)
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	for _, name := range []string{opener, dbusSend} {
		os.Symlink(program, filepath.Join(dir, name))
	}
	real := filepath.Join(dir, "real")
	os.Mkdir(real, 0o755)
	os.WriteFile(filepath.Join(real, dbusSend), []byte("#!/bin/sh\necho \"real $*\"\n"), 0o755)
	os.WriteFile(filepath.Join(real, "xdg-open"), []byte("#!/bin/sh\necho \"desktop $* $BROWSER.\"\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\x00two"), 0o600)
	run := func(name string, env []string, args ...string) (string, error) {
		cmd := exec.Command(filepath.Join(dir, name), args...)
		cmd.Env = append([]string{"HOME=" + dir, "PATH=" + dir + ":" + real, "SSH_CONNECTION=1.1.1.1 1 2.2.2.2 2"}, env...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	app := exec.Command(bin, flag, "run", "0a0a0a0a-0b0b0b0b")
	app.Env = []string{"HOME=" + dir, "SSH_CONNECTION=1.1.1.1 1 2.2.2.2 2", "PATH=" + dir}
	in, _ := app.StdinPipe()
	out, _ := app.StdoutPipe()
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	defer app.Wait()
	defer in.Close()
	asked, answer, ready := make(chan string, 9), make(chan string, 9), make(chan bool)
	go func() {
		buf := make([]byte, 64<<10)
		for {
			n, err := out.Read(buf)
			if err != nil {
				return
			}
			for _, l := range strings.Split(string(buf[:n]), "\n") {
				if strings.HasPrefix(l, "READY") {
					close(ready)
				}
				if f := strings.Fields(l); len(f) == 3 && f[0] == "OPEN" {
					target, _ := base64.StdEncoding.DecodeString(f[2])
					asked <- string(target)
					io.WriteString(in, f[1]+" "+<-answer+"\n")
				}
			}
		}
	}()
	<-ready

	show := []string{"--session", "--dest=org.freedesktop.FileManager1", "org.freedesktop.FileManager1.ShowItems", "array:string:file://" + dir + "/a.txt", "string:"}
	big := "https://example.com/?" + strings.Repeat("a", 7000)
	for _, c := range []struct {
		name, answer, want string
		args               []string
	}{
		{opener, "ok", "https://example.com/?a=1&b='2'", []string{"https://example.com/?a=1&b='2'"}},
		{opener, "ok", big, []string{big}},
		{opener, "ok", dir + "/a.txt", []string{"a.txt:3"}},
		{dbusSend, "ok", dir + "/a.txt", show},
	} {
		answer <- c.answer
		if text, err := run(c.name, nil, c.args...); err != nil || text != "" {
			t.Errorf("%s %.60q: %v %s", c.name, c.args, err, text)
		}
		if got := <-asked; got != c.want {
			t.Errorf("%s: asked for %.60q, want %.60q", c.name, got, c.want)
		}
	}
	answer <- "off"
	if text, err := run(opener, nil, "https://example.com"); err == nil || !strings.Contains(text, "turned off") {
		t.Error("off:", text, err)
	}
	answer <- "off"
	if text, err := run(dbusSend, nil, show...); err != nil || !strings.Contains(text, "real --session") {
		t.Error("off, so the real one has its turn:", text, err)
	}
	for len(asked) > 0 {
		<-asked
	}
	for _, args := range [][]string{{"--system", "--print-reply"}, {}} {
		if text, err := run(dbusSend, nil, args...); err != nil || text != strings.TrimSpace("real "+strings.Join(args, " ")) {
			t.Errorf("another call: %q %v", text, err)
		}
	}
	desk := []string{"SSH_CONNECTION=", "DISPLAY=:0", "BROWSER=" + filepath.Join(dir, opener)}
	if text, err := run(opener, desk, "https://example.com"); err != nil || text != "desktop https://example.com ." {
		t.Errorf("at the desktop of the server: %q %v", text, err)
	}
	if text, err := run(dbusSend, desk, show...); err != nil || !strings.HasPrefix(text, "real ") {
		t.Errorf("at the desktop of the server: %q %v", text, err)
	}
	if len(asked) != 0 {
		t.Error("asked the app:", <-asked)
	}

	// Nobody can put a line of their own on the link.
	entries, _ := os.ReadDir(filepath.Join(dir, ".cache", "wirepaste"))
	for _, e := range entries {
		if okLink.MatchString(e.Name()) {
			c, err := net.Dial("unix", filepath.Join(dir, ".cache", "wirepaste", e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			io.WriteString(c, "OPEN eA==\nGET 1\n")
			if got, _ := io.ReadAll(c); len(got) != 0 || len(asked) != 0 {
				t.Errorf("%q", got)
			}
		}
	}

	name := base64.RawURLEncoding.EncodeToString([]byte(dir + "/a.txt"))
	if text, err := run(program, nil, flag, "read", name); err != nil || text != mark+`{"size":7}`+"\none\x00two" {
		t.Errorf("read: %q %v", text, err)
	}
	for _, p := range []string{dir, "/dev/zero", dir + "/nothing"} {
		if text, err := run(program, nil, flag, "read", base64.RawURLEncoding.EncodeToString([]byte(p))); err == nil {
			t.Errorf("read %s: %.80q", p, text)
		}
	}
}

// listed returns every state of a folder that is sent.
func listed(dir string) (all []listing) {
	list(context.Background(), dir, func(l listing) { all = append(all, l) })
	return all
}

func TestList(t *testing.T) {
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "a \"b\"\n한.txt"), []byte("hello"), 0o600)
	os.Symlink("sub", filepath.Join(dir, "link"))
	os.Symlink("nothing", filepath.Join(dir, "dead"))
	os.WriteFile(filepath.Join(dir, "z\xff"), nil, 0o600)
	got := listed(dir + "/sub/..")
	text := ""
	for _, e := range got[len(got)-1].Entries {
		text += strings.TrimSpace(asJSON([]any{e.Name, e.Dir, e.Name == "dead" || e.Dir || e.Size > 0}))
	}
	if want := `["a \"b\"\n한.txt",false,true]["dead",false,true]["link",true,true]["sub",true,true]["z�",false,false]`; text != want || got[0].Path != dir || got[0].Problem != "" {
		t.Errorf("got  %s\nwant %s\n%+v", text, want, got)
	}
	if got := listed(dir + "/nothing"); len(got) != 1 || got[0].Problem == "" || got[0].Entries == nil || got[0].Partial {
		t.Errorf("%+v", got)
	}
}

func TestListBigFolder(t *testing.T) {
	dir := t.TempDir()
	for i := range maxEntries + 500 {
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("%05d", i)), nil, 0o600)
	}
	all := listed(dir)
	got := all[len(all)-1]
	if n := len(got.Entries); n != maxEntries || got.Entries[0].Name != "00000" || got.Entries[n-1].Name != fmt.Sprintf("%05d", n-1) || got.More != 500 || got.Cut || got.Partial {
		t.Error(n, got.Entries[0], got.Entries[n-1], got.More, got.Cut, got.Partial)
	}
}

// On a network drive one file may never answer. The others are shown anyway, and stop ends it.
func TestListSlowDrive(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a", "b", "stuck", "z"} {
		os.WriteFile(filepath.Join(dir, name), nil, 0o600)
	}
	stuck, reached := make(chan bool), make(chan bool)
	stat = func(p string) (os.FileInfo, error) {
		if filepath.Base(p) == "stuck" {
			close(reached)
			<-stuck
		}
		return os.Stat(p)
	}
	defer func() { stat = os.Stat }()
	ctx, stop := context.WithCancel(context.Background())
	var got []listing
	done := make(chan bool)
	go func() {
		defer close(done)
		list(ctx, dir, func(l listing) { got = append(got, l); stop() })
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("still waits")
	}
	<-reached
	close(stuck)
	if len(got) != 1 || !got[0].Partial || len(got[0].Entries) != 3 {
		t.Errorf("%+v", got)
	}
}
