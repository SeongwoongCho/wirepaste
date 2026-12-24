//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strings"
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
