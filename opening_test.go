package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/SeongwoongCho/wirepaste/wire"
)

func TestWebAddress(t *testing.T) {
	for in, want := range map[string]string{
		"https://example.com":                      "https://example.com",
		"HTTPS://Example.com/A?b=1&c=%20#d":        "https://Example.com/A?b=1&c=%20#d",
		"http://10.0.0.5:8080/x":                   "http://10.0.0.5:8080/x",
		"http://[2001:db8::1]:80/":                 "http://[2001:db8::1]:80/",
		"https://example.com/한":                    "https://example.com/%ED%95%9C",
		`https://example.com/?q="a b"|'c'` + "`\\": `https://example.com/?q=%22a%20b%22%7C'c'%60%5C`,
		"https://localhost.example.com/":           "https://localhost.example.com/",
	} {
		if got, _, refused := webAddress(in); got != want || refused != "" {
			t.Errorf("%q: got %q %q", in, got, refused)
		}
	}
	for in, want := range map[string]string{
		"http://localhost:3000/": "local", "http://LOCALHOST./": "local", "http://a.localhost": "local",
		"http://127.0.0.1": "local", "http://127.8.8.8:1": "local", "http://0.0.0.0": "local", "http://[::1]": "local",
		"http://[::ffff:127.0.0.1]/": "local",
		"https://example.com/login?redirect_uri=http%3A%2F%2Flocalhost%3A45177%2Fcallback&x=1": "local",
		"http://127.1": "address", "http://2130706433": "address", "http://0x7f.0.0.1": "address", "http://0x7f000001/": "address",
		"http://０.0.0.0/": "address", "http://ⓛocalhost/": "address", "http://%6cocalhost/": "address",
		"https://example.com@evil.example/": "address", "https://": "address", "https:///x": "address", "https:example.com": "address",
		"file:///etc/passwd": "address", "javascript:alert(1)": "address", "ms-settings:x": "address", "vscode://x/y": "address", `\\server\share`: "address",
		"--help": "address", "": "address", "https://a.example/\nx": "address", "https://a.example/" + strings.Repeat("a", 9000): "address",
	} {
		if got, _, refused := webAddress(in); refused != want || got != "" {
			t.Errorf("%q: got %q %q, want %q", in, got, refused, want)
		}
	}
}

func TestNameHere(t *testing.T) {
	picture, pdf, text, zero := string(samplePNG()), "%PDF-1.7\n", "#!/bin/sh\necho 안녕\n", "MZ\x90\x00\x03"
	for _, c := range []struct{ file, start, want string }{
		{"/x/plot.png", picture, "plot.png"},
		{"/x/plot.PNG", picture, "plot.PNG"},
		{"/x/plot", picture, "plot.png"},
		{"/x/plot.exe", picture, "plot.exe.png"},
		{"/x/photo.JPEG", "\xff\xd8\xff\xe0 ", "photo.JPEG"},
		{"/x/paper.pdf", pdf, "paper.pdf"},
		{"/x/paper.html", pdf, "paper.html.pdf"},
		{"/x/notes.txt", text, "notes.txt"},
		{"/x/empty", "", "empty.txt"},
		{"/x/run.sh", text, "run.sh.txt"},
		{"/x/run.bat", "@echo off", "run.bat.txt"},
		{"/x/page.html", "<html>", "page.html.txt"},
		{"/x/picture.svg", "<svg>", "picture.svg.txt"},
		{"/x/table.csv", "=cmd|'/c calc'!A0", "table.csv.txt"},
		{"/x/fake.png", text, "fake.png.txt"},
		{"/x/.bashrc", text, "_.bashrc.txt"},
		{"/x/보고서 1.md", text, "보고서 1.md.txt"},
		{"/x/a:b\\c\"d?.txt", text, "a_b_c_d_.txt"},
		{"/x/a\u202egnp.txt", text, "a_gnp.txt"},
		{"/x/a\nb\xff.txt", text, "a_b_.txt"},
		{"/x/CON", text, "_CON.txt"},
		{"/x/nul.tar.txt", text, "_nul.tar.txt"},
		{"/x/console.log", text, "console.log.txt"},
		{"/x/" + strings.Repeat("a", 300) + ".txt", text, strings.Repeat("a", 80) + ".txt"},
		{"/x/tool.exe", zero, ""},
		{"/x/archive.zip", "PK\x03\x04\x00", ""},
		{"/x/tool.png", zero, ""},
	} {
		if got, ok := nameHere(c.file, []byte(c.start)); got != c.want || ok != (c.want != "") {
			t.Errorf("%q: got %q %v, want %q", c.file, got, ok, c.want)
		}
	}
}

func TestReceive(t *testing.T) {
	head := func(size int) string { return fmt.Sprintf("\n%s{\"size\":%d}\n", wire.Mark, size) }
	long := strings.Repeat("0123456789\n", 20_000)
	for name, c := range map[string]struct{ stream, want, code string }{
		"plain":             {head(5) + "hello", "hello", ""},
		"after a greeting":  {"Welcome\n" + strings.Repeat("x", 200_000) + head(5) + "hello", "hello", ""},
		"before a farewell": {head(5) + "hello\nlogout\n", "hello", ""},
		"long":              {head(len(long)) + long, long, ""},
		"empty":             {head(0), "", ""},
		"cut off":           {head(9) + "hello", "", "cut"},
		"no answer":         {"Welcome\n", "", "cut"},
		"too big":           {head(maxOpen+1) + "hello", "", "openbig"},
		"negative":          {head(-1) + "hello", "", "openbig"},
		"a program":         {head(4) + "MZ\x00\x01", "", "openkind"},
	} {
		dir := t.TempDir()
		file, err := receive(strings.NewReader(c.stream), "/x/a.txt", dir)
		var e *sshError
		code := ""
		if errors.As(err, &e) {
			code = e.Code
		} else if errors.Is(err, errCutOff) {
			code = "cut"
		} else if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if code != c.code {
			t.Errorf("%s: got %q, want %q", name, code, c.code)
		}
		if code == "" {
			p := filepath.Join(dir, file)
			if data, _ := os.ReadFile(p); string(data) != c.want {
				t.Errorf("%s: got %d bytes", name, len(data))
			}
			if st, err := os.Stat(p); err != nil || st.Mode().Perm()&0o222 != 0 {
				t.Errorf("%s: can be written to: %v %v", name, st, err)
			}
		}
	}
}

func TestOpensOnlyWhatItMay(t *testing.T) {
	l := &Link{}
	ask := func(target string) string {
		return l.opens(t.Context(), base64.StdEncoding.EncodeToString([]byte(target)))
	}
	if got := ask("https://example.com"); got != "off" {
		t.Error("it is off, but it said", got)
	}
	openHere.Store(true)
	defer openHere.Store(false)
	for target, want := range map[string]string{"http://localhost:1": "local", "calc.exe": "address", "": "address"} {
		if got := ask(target); got != want {
			t.Errorf("%q: got %q, want %q", target, got, want)
		}
	}
	if got := l.opens(t.Context(), "!"); got != "address" {
		t.Error("not base64:", got)
	}
}

func TestThrottle(t *testing.T) {
	var c throttle
	now := time.Now()
	for i := 0; i < 3; i++ {
		if !c.begin(now) {
			t.Fatal("refused", i)
		}
	}
	if c.begin(now) {
		t.Error("a fourth one at the same time")
	}
	for i := 0; i < 3; i++ {
		c.end()
	}
	n := 3
	for ; c.begin(now) && n < 100; n++ {
		c.end()
	}
	if n != 10 {
		t.Error("in a minute:", n)
	}
	if !c.begin(now.Add(time.Minute)) {
		t.Error("still refuses after a minute")
	}
}

func TestForgetOpened(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "LOCALAPPDATA"} {
		t.Setenv(name, home)
	}
	put := func(name string, age time.Duration) string {
		dir := filepath.Join(openedDir(), name)
		os.MkdirAll(dir, 0o700)
		os.WriteFile(filepath.Join(dir, "a.txt"), nil, 0o400)
		os.Chtimes(dir, time.Now().Add(-age), time.Now().Add(-age))
		return dir
	}
	old, fresh := put("old", 25*time.Hour), put("new", time.Hour)
	if !strings.HasPrefix(old, home) {
		t.Fatal("not in the test folder on", runtime.GOOS, old)
	}
	if forgetOpened(keepOpen); exists(old) || !exists(fresh) {
		t.Error("old:", exists(old), "new:", exists(fresh))
	}
}

func FuzzNameHere(f *testing.F) {
	f.Add("/x/a.png", samplePNG())
	f.Add("/x/con.txt", []byte("text"))
	f.Fuzz(func(t *testing.T, file string, start []byte) {
		name, ok := nameHere(file, start)
		if !ok {
			return
		}
		end := strings.ToLower(filepath.Ext(name))
		if !strings.Contains(" .txt .png .jpg .jpeg .gif .webp .pdf ", " "+end+" ") || filepath.Base(name) != name ||
			strings.ContainsAny(name, "/\\:\n\x00") || bytes.HasPrefix([]byte(name), []byte(".")) {
			t.Errorf("%q became %q", file, name)
		}
	})
}
