package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestParseAddress(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	os.MkdirAll(filepath.Join(home, ".ssh"), 0o700)
	key := filepath.Join(home, ".ssh", "my key.pem")
	os.WriteFile(key, nil, 0o600)
	for in, want := range map[string]Target{
		"me@server":                      {Host: "me@server"},
		"  ssh me@server ":               {Host: "me@server"},
		"gpu-box":                        {Host: "gpu-box"},
		"ssh -p 2222 me@server":          {Host: "me@server", Port: 2222},
		"ssh -p2222 me@server":           {Host: "me@server", Port: 2222},
		"me@server:2222":                 {Host: "me@server", Port: 2222},
		"ssh://me@server:2222/":          {Host: "me@server", Port: 2222},
		"me@[2001:db8::1]:2222":          {Host: "me@2001:db8::1", Port: 2222},
		"me@2001:db8::1":                 {Host: "me@2001:db8::1"},
		"ssh -l me server":               {Host: "me@server"},
		"ssh -J jump@gate,b me@server":   {Host: "me@server", Jump: "jump@gate,b"},
		"ssh -tt -A me@server tmux a":    {Host: "me@server"},
		"me@server -p 2222":              {Host: "me@server", Port: 2222},
		"me@server -A -p 22 tmux -x 3":   {Host: "me@server", Port: 22},
		"ssh -AXp 22 me@server":          {Host: "me@server", Port: 22},
		`ssh -i "my key.pem" me@server`:  {Host: "me@server", Key: key},
		`ssh -i '~/.ssh/my key.pem' x`:   {Host: "x", Key: key},
		"ssh -L 80:localhost:80 me@host": {Host: "me@host"},
		`CORP\me@server`:                 {Host: `CORP\me@server`},
	} {
		got, problem := parseAddress(in)
		if got != want || problem != "" {
			t.Errorf("%q: got %+v %q", in, got, problem)
		}
		if again, _ := parseAddress(got.address()); again != got {
			t.Errorf("%q turned into %q", in, got.address())
		}
	}
	for _, in := range []string{"", "ssh", "ssh -p", "ssh -p x host", "ssh -i missing.pem host", "ssh -o ProxyCommand=x host",
		"-oProxyCommand=x", "ssh -J '$(x)' host", "a;b", "$(reboot)", "`x`", "a|b", "me@server&", "ssh -Z host"} {
		if got, problem := parseAddress(in); problem == "" && in != "" && got.valid() {
			t.Errorf("%q was accepted: %+v", in, got)
		}
	}
}

func TestAskpass(t *testing.T) {
	ask := func(prompt, names, key string) string {
		answer, ok := askpass(prompt, func(k string) string {
			return map[string]string{"WIREPASTE_SECRET": "s3cret", "WIREPASTE_FOR": names, "WIREPASTE_KEY": key}[k]
		})
		if !ok && answer != "" {
			t.Error("refused, but answered:", prompt)
		}
		return answer
	}
	const me = "me@server"
	for _, c := range []struct {
		prompt, names string
		want          bool
	}{
		{"me@server's password: ", me, true},
		{"(me@server) Password: ", me, true},
		{"(me@server) 암호: ", me, true},
		{"me@alias's password: ", me + "\nme@alias", true},
		{"me@corp@server's password: ", "me@corp@server", true},
		{strings.Repeat("u", 30) + "@server's password: ", strings.Repeat("u", 40) + "@server", true},
		{"Password: ", me, true},
		{"Favourite colour? ", me, false},
		{"me@code-server's password: ", "me@code-server", true},
		{"(me@token-otp) Password: ", "me@token-otp", true},
		{"me@gate's password: ", me, false},
		{"(me@gate) Password: ", me, false},
		{"me@server.evil's password: ", me, false},
		{"Are you sure you want to continue connecting (yes/no/[fingerprint])? ", me, false},
		{"Verification code: ", me, false},
		{"(me@server) Verification code: ", me, false},
		{"Enter passphrase for key '/home/me/.ssh/id_ed25519': ", me, false}, // this is a password
		{"Enter new password: ", me, false},
	} {
		if got := ask(c.prompt, c.names, "") == "s3cret"; got != c.want {
			t.Errorf("%q: answered %v, want %v", c.prompt, got, c.want)
		}
	}
}

func TestAskpassWithPassphrase(t *testing.T) {
	for prompt, want := range map[string]bool{
		"Enter passphrase for key '/home/me/.ssh/id_ed25519': ": true,
		"Enter passphrase for key '/home/me/.ssh/other': ":      false,
		"me@server's password: ":                                false, // the server must not see a passphrase
		"(me@server) Password: ":                                false,
		"Password: ":                                            false,
	} {
		_, ok := askpass(prompt, func(k string) string {
			return map[string]string{"WIREPASTE_SECRET": "s3cret", "WIREPASTE_FOR": "me@server", "WIREPASTE_KEY": "/home/me/.ssh/id_ed25519"}[k]
		})
		if ok != want {
			t.Errorf("%q: answered %v, want %v", prompt, ok, want)
		}
	}
}

func TestCappedOutput(t *testing.T) {
	c := &capped{}
	if n, err := io.Copy(c, bytes.NewReader(make([]byte, 3<<20))); n != 3<<20 || err != nil || len(c.String()) != 1<<20 {
		t.Error(n, err, len(c.String()))
	}
}

func TestKnownHosts(t *testing.T) {
	const win, lin = `C:\Users\Kim Lee`, "/home/me"
	for _, c := range [][3]string{
		{`C:\Users\Kim Lee/.ssh/known_hosts C:\Users\Kim Lee/.ssh/known_hosts2`, win, "C:/Users/Kim Lee/.ssh/known_hosts"},
		{`c:\\users\\Kim Lee/.ssh/known_hosts`, win, "c:/users/Kim Lee/.ssh/known_hosts"},
		{"/home/me/.ssh/known_hosts /home/me/.ssh/known_hosts2", lin, "/home/me/.ssh/known_hosts"},
		{"~/.ssh/known_hosts ~/.ssh/known_hosts2", lin, "/home/me/.ssh/known_hosts"},
		{"", lin, "/home/me/.ssh/known_hosts"},
		{"/etc/hosts_of_mine", lin, "/etc/hosts_of_mine"},
		{"/home/me/.ssh/Trusted Hosts", lin, ""}, // one file or two?
		{"/home/me/a /home/me/b", lin, ""},
		{os.DevNull, lin, ""},
	} {
		if got := knownHosts(c[0], c[1]); got != c[2] {
			t.Errorf("%q: %q, want %q", c[0], got, c[2])
		}
	}
}

func TestClassify(t *testing.T) {
	for text, want := range map[string]sshError{
		"me@h: Permission denied (publickey).":                                                {Code: "auth"},
		"me@h: Permission denied (publickey,password).":                                       {Code: "auth", Password: true},
		"Permission denied (publickey,keyboard-interactive).":                                 {Code: "auth", Password: true},
		"Host key verification failed.":                                                       {Code: "hostkey"},
		"@ WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED! @\nHost key verification failed.": {Code: "hostchanged"},
		"ssh: Could not resolve hostname x":                                                   {Code: "network"},
	} {
		if got := classify(255, text); got.Code != want.Code || got.Password != want.Password {
			t.Errorf("%q: %+v", text, got)
		}
	}
	if e := classify(127, "sh: 1: exec: /x: not found"); !e.missing() {
		t.Error("127 has to mean a missing program")
	}
}

func TestPauseNeverHammers(t *testing.T) {
	for _, code := range []string{"network", "auth", "hostkey", "hostchanged", "foreign", "remote", "local", ""} {
		last := time.Duration(0)
		for fails := 1; fails < 100; fails++ {
			p := pause(code, fails)
			if p < 2*time.Second || p < last || p > 15*time.Minute {
				t.Fatal(code, fails, p)
			}
			last = p
		}
	}
	if pause("auth", 1) < time.Minute {
		t.Error("a refused login must not be repeated quickly")
	}
}

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"v0.2.0", "v0.1.9", true}, {"v0.10.0", "v0.9.0", true}, {"v0.1.0", "v0.1.0", false}, {"v0.1.0", "v0.2.0", false},
		{"dev", "v0.1.0", false}, {"v0.1.0", "dev", false}, {"", "v0.1.0", false}} {
		if newer(c.a, c.b) != c.want {
			t.Error(c)
		}
	}
}

func TestMarked(t *testing.T) {
	if text, ok := marked("Welcome to the lab!\nno newline@@wirepaste Linux x86_64\n"); !ok || text != "Linux x86_64" {
		t.Errorf("%q %v", text, ok)
	}
	if _, ok := marked("Welcome"); ok {
		t.Error("found something in a greeting")
	}
}

// Every script has to survive every login shell that is installed here.
func TestScriptsInEveryShell(t *testing.T) {
	keyLine := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOurKey"
	for _, shell := range []string{"sh", "dash", "bash", "zsh", "fish", "tcsh", "csh", "ksh", "busybox"} {
		path, err := exec.LookPath(shell)
		if err != nil {
			continue
		}
		t.Run(shell, func(t *testing.T) {
			home := t.TempDir()
			file := filepath.Join(home, ".ssh", "authorized_keys")
			runLine := func(line string) error {
				args := []string{"-c", line}
				if shell == "busybox" {
					args = append([]string{"sh"}, args...)
				}
				cmd := exec.Command(path, args...)
				cmd.Env = append(os.Environ(), "HOME="+home)
				return cmd.Run()
			}
			run := func(script, stdin string) error {
				args := []string{"-c", sh(script)}
				if shell == "busybox" {
					args = append([]string{"sh"}, args...)
				}
				cmd := exec.Command(path, args...)
				cmd.Env = append(os.Environ(), "HOME="+home)
				cmd.Stdin = strings.NewReader(stdin)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Logf("%s", out)
				}
				return err
			}
			read := func() string { data, _ := os.ReadFile(file); return string(data) }
			if err := run(listScript, ""); err != nil {
				t.Error("list:", err)
			}
			if err := run(addKeyScript, keyLine); err != nil {
				t.Fatal("add:", err)
			}
			if got := read(); got != "restrict "+keyLine+" wirepaste\n" {
				t.Errorf("new file: %q", got)
			}
			os.Chmod(file, 0o640)
			os.WriteFile(file, []byte("ssh-rsa OTHER1 a\nssh-rsa OTHER2 b"), 0o640) // no line break at the end
			for i := 0; i < 2; i++ {
				if err := run(addKeyScript, keyLine); err != nil {
					t.Fatal("add:", err)
				}
			}
			if got := read(); got != "ssh-rsa OTHER1 a\nssh-rsa OTHER2 b\nrestrict "+keyLine+" wirepaste\n" {
				t.Errorf("after two adds: %q", got)
			}
			os.WriteFile(file, []byte("ssh-rsa OTHER1 a\nrestrict "+keyLine+" renamed by hand\nssh-rsa OTHER2 b\n"), 0o640)
			for i := 0; i < 2; i++ {
				if err := run(dropKeyScript, keyLine); err != nil {
					t.Fatal("drop:", err)
				}
			}
			if got := read(); got != "ssh-rsa OTHER1 a\nssh-rsa OTHER2 b\n" {
				t.Errorf("after drop: %q", got)
			}
			if st, _ := os.Stat(file); st.Mode().Perm() != 0o640 && runtime.GOOS != "windows" {
				t.Error("mode changed:", st.Mode())
			}
			if left, _ := filepath.Glob(file + ".*"); len(left) != 0 {
				t.Error("left behind:", left)
			}
			// The key ended up in the comment of another one: say so, but do not delete that other key.
			glued := "ssh-rsa OTHER1 arestrict " + keyLine + " wirepaste\nrestrict " + keyLine + " wirepaste\n"
			os.WriteFile(file, []byte(glued), 0o600)
			if err := run(dropKeyScript, keyLine); err == nil || !strings.HasPrefix(read(), "ssh-rsa OTHER1 ") {
				t.Errorf("glued key: %v %q", err, read())
			}
			os.WriteFile(file, []byte("ssh-rsa OTHER1 a"), 0o600)
			if err := runLine(fmt.Sprintf(lineByHand, keyLine)); err != nil || read() != "ssh-rsa OTHER1 a\nrestrict "+keyLine+" wirepaste\n" {
				t.Errorf("line by hand: %v %q", err, read())
			}
			// Without grep nothing may change, and the script has to say that it failed.
			before := "ssh-rsa OTHER1 a\nrestrict " + keyLine + " wirepaste\n"
			os.WriteFile(file, []byte(before), 0o600)
			if err := run("grep() { return 127; }; "+dropKeyScript, keyLine); err == nil {
				t.Error("success without grep")
			}
			if read() != before {
				t.Errorf("damaged without grep: %q", read())
			}
			if err := run("mktemp() { return 1; }; "+dropKeyScript, keyLine); err == nil || read() != before {
				t.Errorf("no temporary file: %v %q", err, read())
			}
			if err := run("cp() { return 1; }; "+dropKeyScript, keyLine); err == nil || read() != before {
				t.Errorf("full disk: %v %q", err, read())
			}
		})
	}
}

func TestWindowIsPrivate(t *testing.T) {
	a := &app{addr: "127.0.0.1:1", token: "TOKEN", codes: map[string]time.Time{"old": time.Now().Add(-time.Second)}, pending: map[string]string{}}
	get := func(method, host, path, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader("{}"))
		r.Host, r.RemoteAddr = host, "127.0.0.1:2"
		r.Header.Set("X-Token", token)
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		return w
	}
	for name, w := range map[string]*httptest.ResponseRecorder{
		"other host name": get("POST", "evil.example:1", "/api/state", "TOKEN"),
		"no token":        get("POST", a.addr, "/api/state", ""),
		"wrong token":     get("POST", a.addr, "/api/state", "TOKEN2"),
		"GET":             get("GET", a.addr, "/api/state", "TOKEN"),
	} {
		if w.Code != 403 {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	for _, code := range []string{"", "wrong", "old"} {
		if strings.Contains(get("GET", a.addr, "/?code="+code, "").Body.String(), "TOKEN\"") {
			t.Errorf("code %q gave the token away", code)
		}
	}
}

func TestPasteKeys(t *testing.T) {
	for key, want := range map[string]string{ // the systems that take it
		"ctrl+v": "windows linux", "alt+v": "windows linux", "alt+7": "windows linux", "ctrl+7": "windows", "ctrl+shift+v": "windows",
		"ctrl+alt+shift+p": "windows", "f8": "windows", "shift+f12": "windows", "f13": "", "alt+f4": "", "ctrl+c": "", "ctrl+m": "",
		"shift+v": "", "v": "", "": "", "Ctrl+V": "", "shift+ctrl+v": "", "alt+√": "", "ctrl+v ": "", "ctrl+v\n": "", "ctrl+f8": "windows",
	} {
		for _, system := range []string{"windows", "linux"} {
			if got := okPasteKey(key, system); got != strings.Contains(want, system) {
				t.Errorf("%q on %s: %v", key, system, got)
			}
		}
	}
}

func TestUpdateRefuses(t *testing.T) {
	defer func(v, r string) { version, releases = v, r }(version, releases)
	version = "v0.1.0"
	answer := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, answer) }))
	defer server.Close()
	releases = server.URL
	asset := `{"name":"` + downloadName() + `","browser_download_url":"` + server.URL + `"`
	for want, a := range map[string]string{
		"newest version":  `{"tag_name":"v0.1.0","assets":[` + asset + `}]}`,
		"not a version":   `{"tag_name":"nightly"}`,
		"has no":          `{"tag_name":"v0.2.0","assets":[]}`,
		"damaged":         `{"tag_name":"v0.2.0","assets":[` + asset + `,"digest":"sha256:00"}]}`,
		"is damaged":      `{"tag_name":"v0.2.0","assets":[` + asset + `}]}`, // GitHub gave no digest
		"invalid charact": `<html>`,
	} {
		answer = a
		if _, err := newest(context.Background()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	z.Create("../../outside")
	z.Close()
	if _, err := unpack("x.zip", b.Bytes(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "strange name") {
		t.Error(err)
	}
	if _, err := unpack("x.zip", []byte("PK"), t.TempDir()); err == nil {
		t.Error("unpacked nothing")
	}
}

// ---- pictures ----

func dib(w, h int32, depth uint16, compression, used uint32, rest ...byte) []byte {
	var b bytes.Buffer
	for _, v := range []any{uint32(40), w, h, uint16(1), depth, compression, uint32(0), int32(0), int32(0), used, uint32(0)} {
		binary.Write(&b, binary.LittleEndian, v)
	}
	return append(b.Bytes(), rest...)
}

func TestDecodeDIB(t *testing.T) {
	red, blue := color.RGBA{255, 0, 0, 255}, color.RGBA{0, 0, 255, 255}
	for name, c := range map[string]struct {
		data []byte
		want []color.RGBA // left to right, top to bottom
	}{
		"32 bit, bottom row first": {dib(1, 2, 32, 0, 0, 255, 0, 0, 0, 0, 0, 255, 0), []color.RGBA{red, blue}},
		"32 bit, top row first":    {dib(1, -2, 32, 0, 0, 255, 0, 0, 0, 0, 0, 255, 0), []color.RGBA{blue, red}},
		"24 bit with padding":      {dib(1, 2, 24, 0, 0, 255, 0, 0, 0, 0, 0, 255, 0), []color.RGBA{red, blue}},
		"32 bit with masks":        {dib(2, 1, 32, 3, 0, 255, 0, 0, 0, 0, 255, 0, 0, 0, 0, 255, 0, 255, 0, 0, 0, 0, 0, 255, 0), []color.RGBA{red, blue}},
		"16 bit":                   {dib(2, 1, 16, 0, 0, 0, 0x7c, 0x1f, 0), []color.RGBA{red, blue}},
		"8 bit palette":            {dib(2, 1, 8, 0, 2, 0, 0, 255, 0, 255, 0, 0, 0, 0, 1, 0, 0), []color.RGBA{red, blue}},
		"1 bit palette":            {dib(2, 1, 1, 0, 0, 0, 0, 255, 0, 255, 0, 0, 0, 0x40, 0, 0, 0), []color.RGBA{red, blue}},
	} {
		img, err := decodeDIB(c.data)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		b := img.Bounds()
		for i, want := range c.want {
			if got := img.At(i%b.Dx(), i/b.Dx()); got != want {
				t.Errorf("%s: pixel %d is %v, want %v", name, i, got, want)
			}
		}
	}
	for name, data := range map[string][]byte{
		"empty": nil, "cut": dib(9, 9, 32, 0, 0), "no depth": dib(60000, 60000, 0, 0, 0, make([]byte, 64)...),
		"huge": dib(65536, 65536, 1, 0, 0, make([]byte, 64)...), "negative": dib(-1, 1, 32, 0, 0, 1, 2, 3, 4), "png inside": dib(1, 1, 0, 5, 0, 1, 2, 3, 4),
	} {
		if _, err := decodeDIB(data); err == nil {
			t.Error(name, "was accepted")
		}
	}
}

func FuzzDecodeDIB(f *testing.F) {
	f.Add(dib(2, 1, 8, 0, 2, 0, 0, 255, 0, 255, 0, 0, 0, 0, 1, 0, 0))
	f.Add(dib(2, 1, 32, 3, 0, make([]byte, 20)...))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) >= 12 { // keep the pictures small, for speed
			data[6], data[7], data[10], data[11] = 0, 0, 0, 0
		}
		decodeDIB(data)
	})
}

func TestBigPhotosShrink(t *testing.T) {
	big := image.NewGray(image.Rect(0, 0, 9000, 10))
	data, err := encodePNG(big)
	if err != nil {
		t.Fatal(err)
	}
	size, _ := png.DecodeConfig(bytes.NewReader(data))
	if size.Width != 2250 || size.Height != 2 {
		t.Error(size.Width, size.Height)
	}
	one := image.NewRGBA(image.Rect(0, 0, 4002, 2))
	for i := range one.Pix {
		one.Pix[i] = 200
	}
	if got := halve(one).At(5, 0); got != (color.RGBA{200, 200, 200, 200}) {
		t.Error("colour changed:", got)
	}
}

func TestImagesStayAsTheyAre(t *testing.T) {
	var jpg, gifs bytes.Buffer
	img, _ := png.Decode(bytes.NewReader(samplePNG()))
	jpeg.Encode(&jpg, img, nil)
	gif.Encode(&gifs, img, nil)
	for mime, data := range map[string][]byte{"image/png": samplePNG(), "image/jpeg": jpg.Bytes(), "image/gif": gifs.Bytes()} {
		got, err := readable(data)
		if err != nil || !bytes.Equal(got, data) || imageType(got) != mime {
			t.Error(mime, "was changed", err)
		}
	}
	if _, err := readable([]byte("MZ, a program called photo.png")); err == nil {
		t.Error("sent a file that is no image")
	}
}

func samplePNG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 37, 23))
	for i := range img.Pix {
		img.Pix[i] = byte(i * 31)
		if i%4 == 3 {
			img.Pix[i] = 255
		}
	}
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}

// Both languages have to say the same things.
func TestWindowLanguages(t *testing.T) {
	keys := func(name string) string {
		_, text, _ := strings.Cut(page, "const "+name+" = {\n")
		text, _, _ = strings.Cut(text, "\n};")
		var list []string
		for _, m := range regexp.MustCompile(`(?m)(?:^\s+|", |, |\{ )([a-zA-Z]+): (?:["{\x60(]|[a-z]+ =>)`).FindAllStringSubmatch(text, -1) {
			list = append(list, m[1])
		}
		return strings.Join(list, " ")
	}
	if en, ko := keys("en"), keys("ko"); en != ko || strings.Count(en, " ") < 60 {
		t.Errorf("different texts:\n%s\n%s", en, ko)
	}
}

func TestPhotoForCodex(t *testing.T) {
	photo := image.NewRGBA(image.Rect(0, 0, 32, 16)) // red at the left, blue at the right
	for y := 0; y < 16; y++ {
		for x := 0; x < 32; x++ {
			photo.Set(x, y, color.RGBA{uint8(255 * (1 - x/16)), 0, uint8(255 * (x / 16)), 255})
		}
	}
	var b bytes.Buffer
	jpeg.Encode(&b, photo, nil)
	exif := func(order string, orientation byte) []byte {
		tiff := []byte("II*\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00" + string(orientation) + "\x00\x00\x00\x00\x00\x00\x00")
		if order == "MM" {
			tiff = []byte("MM\x00*\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00" + string(orientation) + "\x00\x00\x00\x00\x00\x00")
		}
		part := append([]byte("Exif\x00\x00"), tiff...)
		return append(append([]byte{0xff, 0xd8, 0xff, 0xe1, 0, byte(len(part) + 2)}, part...), b.Bytes()[2:]...)
	}
	red := func(c color.Color) bool { r, _, b, _ := c.RGBA(); return r > b }
	for _, c := range []struct {
		data        []byte
		w, h        int
		left, upper bool // where the red half has to be
	}{
		{b.Bytes(), 32, 16, true, false}, {exif("II", 1), 32, 16, true, false}, {exif("II", 3), 32, 16, false, false},
		{exif("MM", 6), 16, 32, false, true}, {exif("II", 8), 16, 32, false, false},
	} {
		data, err := asPNG(c.data)
		if err != nil {
			t.Fatal(err)
		}
		img, _ := png.Decode(bytes.NewReader(data))
		if s := img.Bounds().Size(); s != image.Pt(c.w, c.h) {
			t.Errorf("size %v, want %d x %d", s, c.w, c.h)
		} else if c.w > c.h && red(img.At(2, 8)) != c.left || c.w < c.h && red(img.At(8, 2)) != c.upper {
			t.Errorf("%d x %d: the picture is turned the wrong way", c.w, c.h)
		}
	}
	if data, err := asPNG(samplePNG()); err != nil || !bytes.Equal(data, samplePNG()) {
		t.Error("a PNG has to stay as it is")
	}
}

func FuzzOrientation(f *testing.F) {
	f.Add([]byte("\xff\xd8\xff\xe1\x00\x22Exif\x00\x00II*\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00\x06\x00\x00\x00"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if o := orientation(data); o < 1 || o > 8 {
			t.Error(o)
		}
	})
}

func TestLanguage(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "LOCALAPPDATA"} {
		t.Setenv(name, home)
	}
	a := &app{addr: "127.0.0.1:1", token: "T0KEN-0F-THE-TEST", gone: true} // gone: nothing is saved
	get := func(path string) string {
		r := httptest.NewRequest("GET", "http://127.0.0.1:1"+path, nil)
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		return w.Body.String()
	}
	for _, language := range []string{"ko", "en", ""} {
		if err := a.change(settings{Language: language}); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/", "/files"} {
			text := get(path)
			if !strings.Contains(text, `const chosen = "`+language+`"`) || !strings.Contains(text, "--cable:") || strings.Contains(text, "{{") || strings.Contains(text, a.token) {
				t.Errorf("%s in %q: %.300s", path, language, text)
			}
		}
	}
	if err := a.change(settings{Language: `";alert(1)//`}); err == nil || a.settings.Language != "" {
		t.Error("took a language that does not exist")
	}
	if err := a.change(settings{OpenClick: "ctrl"}); err != nil || openClick() != "ctrl" {
		t.Error("Ctrl+click:", err, openClick())
	}
	if err := a.change(settings{OpenClick: "shift"}); err == nil || openClick() != "ctrl" { // terminals select text with it
		t.Error("took a click that does not work")
	}
	a.change(settings{})
}
