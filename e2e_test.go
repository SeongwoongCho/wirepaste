//go:build linux

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// The end-to-end test runs the real app, the real program on the server and OpenSSH on both sides. Only the
// clipboard is a stand-in: an xclip that reads a file. Everything stays in temporary folders:
//
//	./build.sh && WIREPASTE_E2E=1 go test -run E2E -v .
type lab struct {
	t      *testing.T
	dir    string
	server string // home folder on the server
	exe    string
	port   int
	sshd   *exec.Cmd
}

type computer struct {
	*lab
	name, home string
	in         instance
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func (l *lab) write(p, text string, mode os.FileMode) string {
	os.MkdirAll(filepath.Dir(p), 0o700)
	if err := os.WriteFile(p, []byte(text), mode); err != nil {
		l.t.Fatal(err)
	}
	return p
}

func newLab(t *testing.T) *lab {
	if os.Getenv("WIREPASTE_E2E") == "" {
		t.Skip("set WIREPASTE_E2E=1 to run")
	}
	l := &lab{t: t, dir: must(os.MkdirTemp("", "e2e"))}
	t.Cleanup(func() { os.RemoveAll(l.dir) })
	l.server = filepath.Join(l.dir, "server")
	l.exe = filepath.Join(l.dir, "download", "wirepaste")
	if out, err := exec.Command("go", "build", "-o", l.exe, ".").CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	for _, d := range []string{"server/.ssh", "sshd", "tmux"} {
		os.MkdirAll(filepath.Join(l.dir, d), 0o700)
	}
	hostKey := filepath.Join(l.dir, "sshd", "key")
	must(exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", hostKey).Output())
	probe := must(net.Listen("tcp", "127.0.0.1:0"))
	l.port = probe.Addr().(*net.TCPAddr).Port
	probe.Close()
	l.write(filepath.Join(l.dir, "sshd", "config"), fmt.Sprintf(`Port %d
ListenAddress 127.0.0.1
HostKey %s
PidFile none
AuthorizedKeysFile %s/.ssh/authorized_keys
StrictModes no
UsePAM no
PermitRootLogin yes
PasswordAuthentication no
KbdInteractiveAuthentication no
AllowAgentForwarding yes
SetEnv HOME=%s SHELL=/bin/bash TMUX_TMPDIR=%s/tmux
`, l.port, hostKey, l.server, l.server, l.dir), 0o600)
	l.write(filepath.Join(l.server, ".profile"), "PATH=\"$HOME/.local/bin:$PATH\"\necho Welcome to the lab server\n", 0o600)
	l.startSSHD()
	t.Cleanup(func() {
		l.sshd.Process.Kill()
		l.sshd.Wait()
		if data, _ := os.ReadFile(filepath.Join(l.dir, "sshd", "log")); t.Failed() {
			t.Logf("sshd:\n%s", data)
		}
	})
	return l
}

func (l *lab) startSSHD() {
	l.sshd = exec.Command("/usr/sbin/sshd", "-D", "-e", "-f", filepath.Join(l.dir, "sshd", "config"))
	l.sshd.Stderr = must(os.OpenFile(filepath.Join(l.dir, "sshd", "log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600))
	if err := l.sshd.Start(); err != nil {
		l.t.Fatal(err)
	}
	l.until("sshd listens", func() bool {
		c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", l.port))
		if err == nil {
			c.Close()
		}
		return err == nil
	})
}

func (l *lab) until(what string, ok func() bool) {
	l.t.Helper()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); {
		if ok() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	l.t.Fatalf("never happened: %s", what)
}

// newComputer makes a home folder with a key, an ssh config and a clipboard. bind is the address it connects from.
func (l *lab) newComputer(name, bind, passphrase string) *computer {
	c := &computer{lab: l, name: name, home: filepath.Join(l.dir, name)}
	key := filepath.Join(c.home, ".ssh", "id_ed25519")
	os.MkdirAll(filepath.Dir(key), 0o700)
	must(exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", passphrase, "-f", key).Output())
	pub := must(os.ReadFile(key + ".pub"))
	keys := filepath.Join(l.server, ".ssh", "authorized_keys")
	old, _ := os.ReadFile(keys)
	l.write(keys, string(old)+string(pub), 0o600)
	l.write(filepath.Join(c.home, ".ssh", "config"), fmt.Sprintf(`Host lab
  HostName 127.0.0.1
  Port %d
  User %s
Host *
  IdentityFile %s
  UserKnownHostsFile %s/.ssh/known_hosts
  GlobalKnownHostsFile none
  BindAddress %s
  ForwardAgent yes
  PermitLocalCommand yes
  LocalCommand touch %s/localcommand
`, l.port, must(user.Current()).Username, key, c.home, bind, c.home), 0o600)
	// OpenSSH takes the home folder from the system and not from $HOME, hence -F.
	real := must(exec.LookPath("ssh"))
	l.write(filepath.Join(c.home, "bin", "ssh"), "#!/bin/sh\nexec "+real+" -F "+c.home+"/.ssh/config \"$@\"\n", 0o755)
	l.write(filepath.Join(c.home, "bin", "xclip"), fmt.Sprintf(`#!/bin/sh
[ -f %[1]s/clipboard.png ] || exit 1
case "$*" in *TARGETS*) echo TARGETS; echo image/png;; *image/png*) cat %[1]s/clipboard.png;; *) exit 1;; esac
`, c.home), 0o755)
	l.write(filepath.Join(c.home, "bin", "xdg-open"), "#!/bin/sh\n", 0o755)
	l.t.Cleanup(func() { c.api("quit", nil) })
	return c
}

func (c *computer) env() []string {
	return []string{"HOME=" + c.home, "PATH=" + c.home + "/bin:" + os.Getenv("PATH"), "DISPLAY=:77", "SSH_AUTH_SOCK=/nonexistent"}
}

func (c *computer) start(args ...string) string {
	cmd := exec.Command(c.exe, args...)
	cmd.Env = c.env()
	out, err := cmd.CombinedOutput()
	if err != nil {
		c.t.Fatalf("%s: %v %s", c.name, err, out)
	}
	c.load()
	return string(out)
}

func (c *computer) load() {
	data, _ := os.ReadFile(filepath.Join(c.home, ".config", "wirepaste", "instance.json"))
	json.Unmarshal(data, &c.in)
}

func (c *computer) api(action string, body object) (map[string]any, *sshError) {
	data, _ := json.Marshal(body)
	req := must(http.NewRequest("POST", "http://"+c.in.Addr+"/api/"+action, bytes.NewReader(data)))
	req.Header.Set("X-Token", c.in.Token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, &sshError{Code: "gone", Detail: err.Error()}
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		e := &sshError{}
		json.NewDecoder(res.Body).Decode(e)
		return nil, e
	}
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	return out, nil
}

func (c *computer) ok(action string, body object) map[string]any {
	c.t.Helper()
	out, err := c.api(action, body)
	if err != nil {
		c.t.Fatalf("%s: %s: %+v", c.name, action, err)
	}
	return out
}

func (c *computer) link() map[string]any {
	out, err := c.api("state", nil)
	if err != nil {
		return map[string]any{}
	}
	if list := out["targets"].([]any); len(list) > 0 {
		return list[0].(map[string]any)
	}
	return map[string]any{}
}

func (c *computer) connect() {
	c.t.Helper()
	_, e := c.api("probe", object{"address": "ssh lab"})
	if e != nil && e.Code == "hostkey" {
		_, e = c.api("probe", object{"address": "ssh lab", "trust": e.Fingerprint})
	}
	if e != nil {
		c.t.Fatalf("%s: probe: %+v", c.name, e)
	}
	r := c.ok("probe", object{"address": "ssh lab"})
	c.ok("add", object{"target": r["target"]})
	c.connected()
}

func (c *computer) connected() {
	c.t.Helper()
	c.until(c.name+" is connected", func() bool { return c.link()["state"] == "connected" })
}

func (c *computer) copy(width int) []byte {
	var b bytes.Buffer
	png.Encode(&b, image.NewGray(image.Rect(0, 0, width, 10)))
	c.write(filepath.Join(c.home, "clipboard.png"), b.String(), 0o600)
	return b.Bytes()
}

// paste does what Claude Code does, in a session that came from the given address.
func (l *lab) paste(from string) ([]byte, string) {
	run := func(args ...string) (string, string, error) {
		cmd := exec.Command("sh", append([]string{"-c", `exec wl-paste "$@"`, "sh"}, args...)...)
		cmd.Env = []string{"HOME=" + l.server, "PATH=" + l.server + "/.local/bin:/usr/bin:/bin", "SSH_CONNECTION=" + from + " 5 127.0.0.1 22"}
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		return out.String(), errb.String(), err
	}
	if out, errs, err := run("--list-types"); err != nil || out != "image/png\n" {
		return nil, out + errs
	}
	out, errs, _ := run("--type", "image/png")
	return []byte(out), errs
}

func (l *lab) wants(what, from string, image []byte) {
	l.t.Helper()
	if got, why := l.paste(from); !bytes.Equal(got, image) {
		l.t.Fatalf("%s: got %d bytes, want %d; %s", what, len(got), len(image), why)
	}
}

func listing(dir string) string {
	var list []string
	filepath.Walk(dir, func(p string, st os.FileInfo, err error) error {
		if err == nil && !st.IsDir() {
			list = append(list, strings.TrimPrefix(p, dir))
		}
		return nil
	})
	sort.Strings(list)
	return strings.Join(list, "\n")
}

func TestE2E(t *testing.T) {
	l := newLab(t)
	os.MkdirAll(filepath.Join(l.server, ".local", "bin"), 0o755)
	laptop, desktop := l.newComputer("laptop", "127.0.0.2", ""), l.newComputer("desktop", "127.0.0.3", "")
	keys := string(must(os.ReadFile(filepath.Join(l.server, ".ssh", "authorized_keys"))))
	before, atHome := listing(l.server), listing(laptop.home)

	// ---- first start and setup
	out := laptop.start()
	url := regexp.MustCompile(`http://\S+`).FindString(out)
	if page := must(http.Get(url)); !strings.Contains(readAll(page), laptop.in.Token) {
		t.Error("the window did not get its token")
	}
	if page := must(http.Get(url)); strings.Contains(readAll(page), laptop.in.Token) {
		t.Error("the code worked twice")
	}
	autostart := filepath.Join(laptop.home, ".config", "autostart", "wirepaste.desktop")
	if exists(autostart) {
		t.Error("starts at login before any server is set up")
	}
	_, e := laptop.api("probe", object{"address": "ssh lab"})
	fingerprint := strings.Fields(string(must(exec.Command("ssh-keygen", "-lf", filepath.Join(l.dir, "sshd", "key.pub")).Output())))[1]
	if e == nil || e.Code != "hostkey" || e.Fingerprint != "ssh-ed25519 "+fingerprint {
		t.Fatalf("unknown server: %+v, want %s", e, fingerprint)
	}
	if exists(filepath.Join(laptop.home, ".ssh", "known_hosts")) {
		t.Error("trusted without asking")
	}
	if _, e := laptop.api("probe", object{"address": "ssh lab", "trust": "ssh-ed25519 SHA256:other"}); e == nil || e.Code != "input" {
		t.Error("accepted a fingerprint that was never shown:", e)
	}
	laptop.connect()
	if !exists(autostart) {
		t.Error("does not start at login")
	}
	if exists(filepath.Join(laptop.home, "localcommand")) {
		t.Error("LocalCommand of the user's config was run")
	}
	if env := l.agentEnv(); strings.Contains(env, "SSH_AUTH_SOCK") {
		t.Error("the user's ssh agent was forwarded")
	}

	// ---- paste
	l.wants("empty clipboard", "127.0.0.2", nil)
	small := laptop.copy(20)
	l.wants("paste", "127.0.0.2", small)
	big := make([]byte, 0, 6<<20)
	big = append(big, small...)
	for i := 0; len(big) < 6<<20; i++ {
		big = append(big, byte(i*i>>3), byte(i*7), byte(i>>5))
	}
	l.write(filepath.Join(laptop.home, "clipboard.png"), string(big), 0o600)
	l.wants("6 MB", "127.0.0.2", big)
	pids := l.agents()
	sockets := must(os.Open(filepath.Join(l.server, ".cache", "wirepaste")))
	for _, name := range must(sockets.Readdirnames(-1)) {
		if name == "wayland" {
			continue
		}
		c := must(net.Dial("unix", fmt.Sprintf("/proc/self/fd/%d/%s", sockets.Fd(), name))) // asks and dies before the answer
		c.Write([]byte("GET"))
		c.Close()
	}
	l.wants("after a program died", "127.0.0.2", big)
	if now := l.agents(); fmt.Sprint(now) != fmt.Sprint(pids) {
		t.Error("the connection did not survive it:", pids, now)
	}
	r := laptop.ok("check", object{"id": laptop.link()["id"]})
	if r["ours"] != true || r["state"] != "image" || r["size"] != float64(len(big)) {
		t.Error("check:", r)
	}

	// ---- two computers, one account
	desktop.start()
	desktop.connect()
	hers, his := laptop.copy(30), desktop.copy(40)
	l.wants("laptop's own image", "127.0.0.2", hers)
	l.wants("desktop's own image", "127.0.0.3", his)
	l.wants("unknown origin: the one the user came to last", "10.0.0.9", his)
	l.until("both know of each other", func() bool { return laptop.link()["peers"] == 1.0 && desktop.link()["peers"] == 1.0 })
	l.dropConnections("127.0.0.2") // the laptop reconnects by itself, but nobody has come to it
	time.Sleep(time.Second)
	l.until("the laptop is back", func() bool { got, _ := l.paste("127.0.0.2"); return bytes.Equal(got, hers) })
	l.wants("a reconnect does not take over", "10.0.0.9", his)
	laptop.ok("retry", object{"id": laptop.link()["id"]})
	for i := 0; i < 20; i++ {
		if e := laptop.link()["error"]; e != nil {
			t.Fatal("taking over looks like an error:", e)
		}
		time.Sleep(50 * time.Millisecond)
	}
	l.until("the laptop is the latest one", func() bool { got, _ := l.paste("10.0.0.9"); return bytes.Equal(got, hers) })
	if left := desktop.ok("remove", object{"id": desktop.link()["id"]})["left"].([]any); len(left) != 0 {
		t.Error("left:", left)
	}
	l.wants("after the desktop has left", "127.0.0.2", hers)
	l.until("alone again", func() bool { return laptop.link()["peers"] == 0.0 })

	// ---- trouble
	program := filepath.Join(l.server, ".local", "bin", "wl-paste")
	os.Remove(program)
	l.until("noticed that it was deleted", func() bool {
		e, _ := laptop.link()["error"].(map[string]any)
		return e["code"] == "deleted"
	})
	time.Sleep(3 * time.Second)
	if exists(program) {
		t.Error("put back what somebody deleted on the server")
	}
	laptop.ok("add", object{"target": laptop.link()["target"]})
	l.until("installed again", func() bool { got, _ := l.paste("127.0.0.2"); return bytes.Equal(got, hers) })
	l.sshd.Process.Kill()
	l.sshd.Wait()
	l.dropConnections("")
	l.until("noticed that the server is gone", func() bool { return laptop.link()["state"] != "connected" })
	l.startSSHD()
	l.until("back again", func() bool { got, _ := l.paste("127.0.0.2"); return bytes.Equal(got, hers) })
	old := laptop.in
	if laptop.start(); laptop.in != old {
		t.Error("a second start replaced the running app")
	}
	login := exec.Command(filepath.Join(laptop.home, ".local", "bin", "wirepaste"), "--login")
	login.Env = laptop.env()
	login.Start()
	t.Cleanup(func() { login.Process.Kill(); login.Wait() })
	l.until("a new login took over", func() bool { laptop.load(); return laptop.in != old && laptop.link()["state"] == "connected" })
	l.wants("after a new login", "127.0.0.2", hers)

	// ---- gone without a trace
	if left := laptop.ok("uninstall", nil)["left"].([]any); len(left) != 0 {
		t.Error("left:", left)
	}
	if got := listing(l.server); got != before {
		t.Errorf("on the server:\n%s\nbefore:\n%s", got, before)
	}
	if got := string(must(os.ReadFile(filepath.Join(l.server, ".ssh", "authorized_keys")))); got != keys {
		t.Error("authorized_keys changed")
	}
	want := strings.Replace(atHome, "/.ssh/id_ed25519.pub", "/.ssh/id_ed25519.pub\n/.ssh/known_hosts", 1)
	os.Remove(filepath.Join(laptop.home, "clipboard.png"))
	if got := listing(laptop.home); got != want {
		t.Errorf("on the laptop:\n%s\nwant:\n%s", got, want)
	}
}

// click runs a program on the server the way Claude Code does, in a session that came from the given address.
func (l *lab) click(from string, args ...string) (string, error) {
	cmd := exec.Command("sh", append([]string{"-c", `exec "$@"`, "sh"}, args...)...)
	cmd.Env = []string{"HOME=" + l.server, "PATH=" + l.server + "/.local/bin:/usr/bin:/bin"}
	if from != "" {
		cmd.Env = append(cmd.Env, "SSH_CONNECTION="+from+" 5 127.0.0.1 22")
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (l *lab) clickFile(from, file string) (string, error) {
	return l.click(from, "dbus-send", "--session", "--print-reply", "--dest=org.freedesktop.FileManager1", "--type=method_call",
		"/org/freedesktop/FileManager1", "org.freedesktop.FileManager1.ShowItems", "array:string:file://"+file, "string:")
}

// watchOpened makes the computer write down what it is asked to open.
func (c *computer) watchOpened() {
	c.write(filepath.Join(c.home, "bin", "xdg-open"), "#!/bin/sh\necho \"$1\" >> "+c.home+"/opened\n", 0o755)
}

// opened returns what the computer was asked to open last.
func (c *computer) opened() string {
	data, _ := os.ReadFile(filepath.Join(c.home, "opened"))
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	return lines[len(lines)-1]
}

func TestE2EOpen(t *testing.T) {
	l := newLab(t)
	os.MkdirAll(filepath.Join(l.server, ".local", "bin"), 0o755)
	const mine = "{\n  \"tui\": \"fullscreen\",\n  \"env\": {\n    \"A\": \"1\"\n  }\n}\n"
	settings := l.write(filepath.Join(l.server, ".claude", "settings.json"), mine, 0o600)
	pc, other := l.newComputer("pc", "127.0.0.2", ""), l.newComputer("other", "127.0.0.3", "")
	before := listing(l.server)
	link := filepath.Join(l.server, ".local", "bin", "wirepaste-open")
	pc.start()
	pc.watchOpened()
	pc.connect()
	if exists(link) {
		t.Fatal("set up before the user has turned it on")
	}
	turn := func(on bool) {
		t.Helper()
		pc.ok("settings", object{"settings": object{"open": on}})
		l.until(fmt.Sprint("turned to ", on), func() bool {
			target, _ := pc.link()["target"].(map[string]any)
			return (target["opens"] == true) == on && pc.link()["state"] == "connected"
		})
	}
	turn(true)
	if data, _ := os.ReadFile(settings); !strings.Contains(string(data), `"BROWSER": "`+link+`"`) {
		t.Errorf("settings.json: %s", data)
	}
	if w := pc.link()["warnings"]; w != nil && len(w.([]any)) != 0 {
		t.Error("warnings:", w)
	}

	// ---- links
	const page = "https://example.com/a?b=1&c='$HOME'"
	if out, err := l.click("127.0.0.2", "wirepaste-open", page); err != nil {
		t.Fatal(out, err)
	}
	l.until("the page is open", func() bool { return pc.opened() == page })
	if out, err := l.click("127.0.0.2", "wirepaste-open", "http://localhost:3000"); err == nil || !strings.Contains(out, "server itself") {
		t.Error("localhost:", out, err)
	}

	// ---- files
	picture := append(pc.copy(300), bytes.Repeat([]byte("a picture "), 500_000)...)
	for name, c := range map[string]struct{ text, want string }{
		"plot 'a' $b.png": {string(picture), "plot 'a' $b.png"},
		"run.sh":          {"#!/bin/sh\necho hi\n", "run.sh.txt"},
	} {
		file := l.write(filepath.Join(l.server, "work", name), c.text, 0o600)
		if out, err := l.clickFile("127.0.0.2", file); err != nil {
			t.Fatal(out, err)
		}
		l.until(name+" is open", func() bool { return filepath.Base(pc.opened()) == c.want })
		if got, _ := os.ReadFile(pc.opened()); string(got) != c.text {
			t.Errorf("%s: got %d bytes, want %d", name, len(got), len(c.text))
		}
	}
	l.until("counted", func() bool { return pc.link()["opened"] == 3.0 })
	zip := l.write(filepath.Join(l.server, "work", "a.zip"), "PK\x03\x04\x00\x00", 0o600)
	l.clickFile("127.0.0.2", zip)
	l.until("the window with the files is open", func() bool { return strings.Contains(pc.opened(), "/files?code=") })
	address := must(url.Parse(pc.opened()))
	at := must(url.ParseQuery(address.Fragment))
	if at.Get("dir") != filepath.Dir(zip) || at.Get("name") != "a.zip" || at.Get("id") != pc.link()["id"] {
		t.Error("the window points at", at)
	}
	if text := readAll(must(http.Get(pc.opened()))); !strings.Contains(text, pc.in.Token) || !strings.Contains(text, `id="rows"`) {
		t.Error("the window got no token, or is another one")
	}
	saved := filepath.Join(pc.home, "Downloads", "a.zip")
	if exists(filepath.Dir(saved)) {
		t.Error("saved something without being asked to")
	}
	in := func(path string) object { return object{"id": at.Get("id"), "path": path} }
	names := func(path string) string {
		r := pc.folder(in(path))
		text := fmt.Sprint(r["path"], r["problem"])
		for _, e := range r["entries"].([]any) {
			text += " " + e.(map[string]any)["name"].(string)
		}
		return text
	}
	if got, want := names(filepath.Dir(zip)), l.server+"/work<nil> a.zip plot 'a' $b.png run.sh"; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if got := names(""); !strings.HasPrefix(got, l.server+"<nil> ") || !strings.Contains(got, " work") {
		t.Error("the home folder:", got)
	}
	if got := names("/nothing"); !strings.Contains(got, "no such file") {
		t.Error("a folder that is not there:", got)
	}
	logins, begin := l.logins(), time.Now()
	for i := 0; i < 20; i++ {
		names("/")
	}
	folders := time.Since(begin)
	begin = time.Now()
	for i := 0; i < 20; i++ {
		pc.ok("open", in(l.server+"/work/run.sh"))
	}
	t.Logf("a folder takes %v, a file %v", folders/20, time.Since(begin)/20)
	if n := l.logins() - logins; n != 0 {
		t.Error(n, "new logins for folders and files")
	}
	l.killFiles()
	if got := names("/"); !strings.Contains(got, " etc") {
		t.Error("after the connection broke:", got)
	}
	if _, e := pc.api("open", in(zip)); e == nil || e.Code != "openkind" {
		t.Error("opened an archive:", e)
	}
	for _, want := range []string{"a.zip", "a (2).zip"} {
		if r := pc.ok("save", in(zip)); r["name"] != want {
			t.Error("saved as", r["name"])
		}
	}
	if got, _ := os.ReadFile(saved); string(got) != "PK\x03\x04\x00\x00" || listing(filepath.Dir(saved)) != "/a (2).zip\n/a.zip" {
		t.Errorf("a.zip: got %q in %s", got, listing(filepath.Dir(saved)))
	}
	if _, e := pc.api("save", in("/dev/zero")); e == nil {
		t.Error("saved a device")
	}
	huge := l.write(filepath.Join(l.server, "work", "huge.txt"), "", 0o600)
	os.Truncate(huge, 101<<20)
	l.clickFile("127.0.0.2", huge)
	l.until("the window with the files is open again", func() bool { return strings.Contains(pc.opened(), "name=huge.txt") })
	if r := pc.ok("save", in(huge)); r["name"] != "huge.txt" {
		t.Error(r)
	}
	if p := pc.ok("progress", in(huge)); p["done"] != float64(101<<20) || p["size"] != p["done"] {
		t.Error("progress:", p)
	}
	os.Remove(huge)
	if out, err := l.click("127.0.0.2", "wirepaste-open", l.server+"/work"); err != nil {
		t.Fatal(out, err)
	}
	l.until("the window shows a folder", func() bool { return strings.Contains(pc.opened(), "work%2F&id="+at.Get("id")+"&name=&server=lab") })
	l.clickFile("127.0.0.2", l.server+"/work/nothing")
	big := l.write(filepath.Join(l.server, "work", "big.txt"), strings.Repeat("0123456789abcde\n", 1<<20), 0o600)
	l.clickFile("127.0.0.2", big)
	small := pc.copy(20)
	l.wants("a paste while a big file is on its way", "127.0.0.2", small)
	l.until("the big file is open", func() bool { return filepath.Base(pc.opened()) == "big.txt" })
	if pc.link()["unopened"] != nil {
		t.Error("still complains")
	}

	// ---- a second computer, where it is off
	other.start()
	other.watchOpened()
	other.connect()
	last := pc.opened()
	if out, err := l.click("127.0.0.3", "wirepaste-open", "https://example.com/other"); err == nil || !strings.Contains(out, "turned off") {
		t.Error("it is off there:", out, err)
	}
	pc.ok("settings", object{"settings": object{}})
	if out, err := l.click("127.0.0.2", "wirepaste-open", "https://example.com/late"); err == nil {
		t.Error("turned off, and still opens:", out)
	}
	if n := len(l.running("files")); n > 1 {
		t.Error(n, "connections for files")
	}
	if _, e := pc.api("list", in("/")); e == nil || e.Code != "openoff" {
		t.Error("turned off, and still lists folders:", e)
	}
	time.Sleep(time.Second)
	if pc.opened() != last || other.opened() != "" {
		t.Error("opened:", pc.opened(), other.opened())
	}
	turn(false)
	l.until("the connection for files is gone", func() bool { return len(l.running("files")) == 0 })
	if !exists(link) {
		t.Error("taken away while another computer is connected")
	}
	other.ok("remove", object{"id": other.link()["id"]})

	// ---- nothing stays
	turn(true)
	turn(false)
	if exists(link) {
		t.Error("still there after it was turned off")
	}
	if data, _ := os.ReadFile(settings); string(data) != mine {
		t.Errorf("settings.json is not what it was: %s", data)
	}
	turn(true)
	if left := pc.ok("uninstall", nil)["left"].([]any); len(left) != 0 {
		t.Error("left:", left)
	}
	os.RemoveAll(filepath.Join(l.server, "work"))
	if data, _ := os.ReadFile(settings); string(data) != mine || listing(l.server) != before {
		t.Errorf("on the server:\n%s\nbefore:\n%s\nsettings.json: %s", listing(l.server), before, data)
	}
	if exists(filepath.Join(pc.home, ".config", "wirepaste")) {
		t.Error("left on the computer:", listing(filepath.Join(pc.home, ".config", "wirepaste")))
	}
}

// A stand-in for docker shows whether requests and files get through "docker exec", where nothing tells that the user
// came over ssh.
func TestE2EOpenInContainer(t *testing.T) {
	l := newLab(t)
	l.write(filepath.Join(l.server, ".local", "bin", "docker"), `#!/bin/sh
case "$1" in
ps) echo "box|image";;
exec) shift; [ "$1" = -i ] && shift; [ "$1" = box ] || exit 1; shift; exec env -u SSH_CONNECTION -u SSH_CLIENT "$@";;
esac
`, 0o755)
	for _, file := range []string{".bashrc", ".zshenv"} {
		l.write(filepath.Join(l.server, file), "PATH=\"$HOME/.local/bin:$PATH\"\n", 0o600)
	}
	pc := l.newComputer("pc", "127.0.0.2", "")
	pc.start()
	pc.watchOpened()
	pc.ok("settings", object{"settings": object{"open": true}})
	_, e := pc.api("probe", object{"address": "lab"})
	r := pc.ok("probe", object{"address": "lab", "trust": e.Fingerprint})
	target := r["target"].(map[string]any)
	target["container"], target["engine"] = "box", "docker"
	pc.ok("add", object{"target": target})
	pc.connected()
	file := l.write(filepath.Join(l.server, "it's a \"note\"\n한.md"), "hello", 0o600)
	if out, err := l.click("", "wirepaste-open", file); err != nil {
		t.Fatal(out, err)
	}
	l.until("the file is open", func() bool { return filepath.Base(pc.opened()) == "it's a _note__한.md.txt" })
	if got, _ := os.ReadFile(pc.opened()); string(got) != "hello" {
		t.Errorf("got %q", got)
	}
}

func readAll(r *http.Response) string {
	defer r.Body.Close()
	var b bytes.Buffer
	b.ReadFrom(r.Body)
	return b.String()
}

// running finds our processes on the server.
func (l *lab) running(command string) (pids []string) {
	dirs, _ := filepath.Glob("/proc/[0-9]*")
	for _, d := range dirs {
		if line, _ := os.ReadFile(filepath.Join(d, "cmdline")); strings.HasPrefix(string(line), l.server+"/.local/bin/wl-paste\x00--wirepaste\x00"+command+"\x00") {
			pids = append(pids, filepath.Base(d))
		}
	}
	return pids
}

func (l *lab) agents() []string { return l.running("run") }

// killFiles breaks the connection that brings folders and files.
func (l *lab) killFiles() {
	for _, pid := range l.running("files") {
		exec.Command("kill", pid).Run()
	}
}

func (l *lab) logins() int {
	data, _ := os.ReadFile(filepath.Join(l.dir, "sshd", "log"))
	return strings.Count(string(data), "Accepted publickey")
}

// folder returns what the window shows in the end.
func (c *computer) folder(where object) (last map[string]any) {
	c.t.Helper()
	data, _ := json.Marshal(where)
	req := must(http.NewRequest("POST", "http://"+c.in.Addr+"/api/list", bytes.NewReader(data)))
	req.Header.Set("X-Token", c.in.Token)
	res := must(http.DefaultClient.Do(req))
	defer res.Body.Close()
	for lines := json.NewDecoder(res.Body); lines.More(); {
		last = nil
		if err := lines.Decode(&last); err != nil || res.StatusCode != 200 {
			c.t.Fatal("list:", last, err)
		}
	}
	return last
}

func (l *lab) agentEnv() (env string) {
	for _, pid := range l.agents() {
		data, _ := os.ReadFile("/proc/" + pid + "/environ")
		env += string(data)
	}
	return env
}

// dropConnections ends the connections that come from an address, or all of them.
func (l *lab) dropConnections(from string) {
	for _, pid := range l.agents() {
		env, _ := os.ReadFile("/proc/" + pid + "/environ")
		if strings.Contains(string(env), "SSH_CONNECTION="+from) {
			exec.Command("kill", pid).Run()
		}
	}
}

func TestE2EPassphrase(t *testing.T) { lockedKeyAndForeignTool(t, false) }
func TestE2EOwnLine(t *testing.T)    { lockedKeyAndForeignTool(t, true) }

func TestE2ETwoClicks(t *testing.T) {
	l := newLab(t)
	for i := 0; i < 5; i++ {
		pc := l.newComputer(fmt.Sprint("pc", i), "127.0.0.2", "")
		var starts []*exec.Cmd
		for j := 0; j < 3; j++ {
			cmd := exec.Command(pc.exe)
			cmd.Env = pc.env()
			cmd.Start()
			starts = append(starts, cmd)
		}
		for _, cmd := range starts {
			if err := cmd.Wait(); err != nil {
				t.Errorf("round %d: %v", i, err)
			}
		}
		pc.load()
		if _, err := pc.api("state", nil); err != nil {
			t.Errorf("round %d: nothing is running: %v", i, err)
		}
	}
}

func TestE2EUpdate(t *testing.T) {
	l := newLab(t)
	pc := l.newComputer("pc", "127.0.0.2", "")
	for _, v := range []string{"v0.1.0", "v0.2.0", "v0.1.5"} {
		if out, err := exec.Command("go", "build", "-ldflags", "-X main.version="+v, "-o", l.exe, ".").CombinedOutput(); err != nil {
			t.Fatalf("%s", out)
		}
		pc.start()
		time.Sleep(time.Second) // the older one may still be on its way out
		want := v
		if v == "v0.1.5" { // an old download must not replace a newer app
			want = "v0.2.0"
		}
		if got := pc.ok("state", nil)["version"]; got != want {
			t.Errorf("after starting %s: %v is running, want %s", v, got, want)
		}
	}
}

// The button in the window: the app fetches a newer release, and that one takes its place.
func TestE2EUpdateButton(t *testing.T) {
	l := newLab(t)
	pc := l.newComputer("pc", "127.0.0.2", "")
	var files, releases *httptest.Server
	build := func(version string) []byte {
		if out, err := exec.Command("go", "build", "-ldflags", "-X main.version="+version+" -X main.releases="+releases.URL, "-o", l.exe, ".").CombinedOutput(); err != nil {
			t.Fatalf("%s", out)
		}
		return must(os.ReadFile(l.exe))
	}
	var pack bytes.Buffer
	digest := "sha256:0000"
	files = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(pack.Bytes()) }))
	releases = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(object{"tag_name": "v0.2.0", "assets": []object{
			{"name": "SHA256SUMS", "browser_download_url": files.URL}, {"name": downloadName(), "browser_download_url": files.URL, "digest": digest}}})
	}))
	t.Cleanup(files.Close)
	t.Cleanup(releases.Close)
	program := build("v0.2.0")
	z := gzip.NewWriter(&pack)
	a := tar.NewWriter(z)
	a.WriteHeader(&tar.Header{Name: "wirepaste", Mode: 0o755, Size: int64(len(program)), Typeflag: tar.TypeReg})
	a.Write(program)
	a.Close()
	z.Close()
	build("v0.1.0")
	pc.start()
	pc.connect()
	if r := pc.ok("latest", nil); r["version"] != "v0.2.0" || r["newer"] != true {
		t.Error(r)
	}
	if _, e := pc.api("update", nil); e == nil || !strings.Contains(e.Detail, "damaged") {
		t.Error("took a damaged download:", e)
	}
	digest = fmt.Sprintf("sha256:%x", sha256.Sum256(pack.Bytes()))
	pc.ok("update", nil)
	l.until("the new version runs and is connected", func() bool {
		pc.load()
		state, _ := pc.api("state", nil)
		return state["version"] == "v0.2.0" && pc.link()["state"] == "connected"
	})
	if r := pc.ok("latest", nil); r["newer"] != false {
		t.Error("still offers it:", r)
	}
	if left := pc.ok("uninstall", nil)["left"].([]any); len(left) != 0 {
		t.Error("left:", left)
	}
	if got := listing(pc.home); strings.Contains(got, "wirepaste") {
		t.Errorf("left behind:\n%s", got)
	}
}

// Another paste key goes to the servers that are connected, and the one before does not stay there.
func TestE2EPasteKey(t *testing.T) {
	l := newLab(t)
	os.MkdirAll(filepath.Join(l.server, ".claude"), 0o755)
	bindings := filepath.Join(l.server, ".claude", "keybindings.json")
	const mine = `{"bindings":[{"context":"Chat","bindings":{"ctrl+e":"chat:externalEditor"}}]}`
	l.write(bindings, mine, 0o600)
	pc := l.newComputer("pc", "127.0.0.2", "")
	pc.start()
	pc.connect()
	image := pc.copy(20)
	file := func() string { data, _ := os.ReadFile(bindings); return string(data) }
	if file() != mine {
		t.Error("Ctrl+V needs no change:", file())
	}
	for _, key := range []string{"ctrl+c", "ctrl+shift+v", "f8", "v", "ctrl+v; rm", "Alt+V"} {
		if _, e := pc.api("settings", object{"settings": object{"pasteKey": key}}); e == nil || e.Code != "key" {
			t.Errorf("accepted %q", key)
		}
	}
	for _, key := range []string{"alt+p", "ctrl+g"} {
		pc.ok("settings", object{"settings": object{"pasteKey": key}})
		l.until("Claude Code knows "+key, func() bool { return strings.Contains(file(), `"`+key+`": "chat:imagePaste"`) })
		pc.connected()
		l.wants("after a change to "+key, "127.0.0.2", image)
	}
	if strings.Contains(file(), "alt+p") {
		t.Error("the key before is still there:", file())
	}
	if got := pc.ok("state", nil)["key"]; got != "ctrl+g" {
		t.Error("the window says", got)
	}
	if left := pc.ok("uninstall", nil)["left"].([]any); len(left) != 0 {
		t.Error("left:", left)
	}
	if file() != mine {
		t.Error("not as it was before:", file())
	}
}

// Two windows add the same server at the same moment, while an image is on its way.
func TestE2ETwoWindows(t *testing.T) {
	l := newLab(t)
	os.MkdirAll(filepath.Join(l.server, ".local", "bin"), 0o755)
	pc := l.newComputer("pc", "127.0.0.2", "")
	pc.start()
	pc.connect()
	pc.copy(20)
	target := pc.link()["target"]
	done := make(chan bool)
	for i := 0; i < 4; i++ {
		go func() { pc.api("add", object{"target": target}); done <- true }()
		go func() { l.paste("127.0.0.2"); done <- true }()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	if n := len(pc.ok("state", nil)["targets"].([]any)); n != 1 {
		t.Error("connections:", n)
	}
	pc.ok("remove", object{"id": pc.link()["id"]})
	time.Sleep(time.Second)
	if got, _ := l.paste("127.0.0.2"); got != nil || len(l.agents()) != 0 {
		t.Errorf("still sends images after the only connection was removed: %d bytes, %v", len(got), l.agents())
	}
}

func lockedKeyAndForeignTool(t *testing.T, byHand bool) {
	l := newLab(t)
	theirs := l.write(filepath.Join(l.server, ".local", "bin", "wl-paste"), "#!/bin/sh\necho another tool\n", 0o755)
	pc := l.newComputer("pc", "127.0.0.2", "open sesame")
	before := listing(l.server)
	keys := string(must(os.ReadFile(filepath.Join(l.server, ".ssh", "authorized_keys"))))
	pc.start()
	_, e := pc.api("probe", object{"address": "lab"})
	_, e = pc.api("probe", object{"address": "lab", "trust": e.Fingerprint})
	if e == nil || e.Code != "auth" || !strings.HasSuffix(e.LockedKey, "/pc/.ssh/id_ed25519") || e.Password {
		t.Fatalf("locked key: %+v", e)
	}
	if _, e := pc.api("login", object{"address": "lab", "secret": "wrong", "unlock": true}); e == nil || e.Code != "auth" {
		t.Errorf("wrong passphrase: %+v", e)
	}
	if byHand {
		run := exec.Command("sh", "-c", e.Line)
		run.Env = []string{"HOME=" + l.server, "PATH=/usr/bin:/bin"}
		must(run.CombinedOutput())
	} else {
		pc.ok("login", object{"address": "lab", "secret": "open sesame", "unlock": true})
	}
	r := pc.ok("probe", object{"address": "lab"})
	if _, e = pc.api("add", object{"target": r["target"]}); e == nil || e.Code != "foreign" || e.Detail != theirs {
		t.Fatalf("another tool: %+v", e)
	}
	if data, _ := os.ReadFile(theirs); !strings.Contains(string(data), "another tool") {
		t.Error("replaced it without asking")
	}
	pc.ok("add", object{"target": r["target"], "replace": true})
	pc.connected()
	l.wants("paste", "127.0.0.2", pc.copy(25))
	if log, _ := os.ReadFile(filepath.Join(pc.home, ".config", "wirepaste", "wirepaste.log")); strings.Contains(string(log), "sesame") {
		t.Error("the passphrase is in the log")
	}
	if left := pc.ok("uninstall", nil)["left"].([]any); len(left) != 0 {
		t.Error("left:", left)
	}
	if data, _ := os.ReadFile(theirs); !strings.Contains(string(data), "another tool") {
		t.Error("the other tool was not put back")
	}
	if got := listing(l.server); got != before {
		t.Errorf("on the server:\n%s\nbefore:\n%s", got, before)
	}
	if got := string(must(os.ReadFile(filepath.Join(l.server, ".ssh", "authorized_keys")))); strings.TrimSpace(got) != strings.TrimSpace(keys) {
		t.Errorf("authorized_keys: %q, before %q", got, keys)
	}
	if exists(filepath.Join(pc.home, ".config", "wirepaste")) {
		t.Error("the app's own key is still there")
	}
}

func TestE2EContainer(t *testing.T) {
	l := newLab(t)
	if out, err := exec.Command("docker", "version").CombinedOutput(); err != nil {
		t.Skipf("no docker here: %s", out)
	}
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %s", args, out)
		}
		return string(out)
	}
	const name = "wirepaste-e2e"
	fresh := func() {
		exec.Command("docker", "rm", "-f", name).Run()
		docker("run", "-d", "--name", name, "ubuntu:24.04", "sleep", "infinity")
	}
	fresh()
	defer exec.Command("docker", "rm", "-f", name).Run()
	pc := l.newComputer("pc", "127.0.0.2", "")
	pc.start()
	_, e := pc.api("probe", object{"address": "lab"})
	r := pc.ok("probe", object{"address": "lab", "trust": e.Fingerprint})
	if !strings.Contains(fmt.Sprint(r["containers"]), name) {
		t.Fatal("not listed:", r)
	}
	target := r["target"].(map[string]any)
	target["container"], target["engine"] = name, r["engine"]
	pc.ok("add", object{"target": target})
	pc.connected()
	want := pc.copy(50)
	paste := func() []byte { // what a program started with "docker exec" finds
		out, _ := exec.Command("docker", "exec", name, "sh", "-c", "exec wl-paste --type image/png").Output()
		return out
	}
	if got := paste(); !bytes.Equal(got, want) {
		t.Fatalf("got %d bytes, want %d", len(got), len(want))
	}
	fresh() // a new container with the same name is empty
	l.until("the new container works too", func() bool { return bytes.Equal(paste(), want) })
	if left := pc.ok("uninstall", nil)["left"].([]any); len(left) != 0 {
		t.Error("left:", left)
	}
	if out := docker("exec", name, "sh", "-c", "command -v wl-paste; ls -A ~/.cache 2>/dev/null; true"); out != "" {
		t.Error("left in the container:", out)
	}
}

// TestE2EPassword needs a real account: WIREPASTE_E2E_LOGIN=user@127.0.0.1 WIREPASTE_E2E_PASSWORD=...
func TestE2EPassword(t *testing.T) {
	login, password := os.Getenv("WIREPASTE_E2E_LOGIN"), os.Getenv("WIREPASTE_E2E_PASSWORD")
	l := newLab(t)
	if login == "" {
		t.Skip("no account to log in to")
	}
	pc := l.newComputer("pc", "127.0.0.2", "")
	pc.start()
	_, e := pc.api("probe", object{"address": login})
	_, e = pc.api("probe", object{"address": login, "trust": e.Fingerprint})
	if e == nil || e.Code != "auth" || !e.Password || e.LockedKey != "" {
		t.Fatalf("%+v", e)
	}
	if _, e := pc.api("login", object{"address": login, "secret": "wrong"}); e == nil || e.Code != "auth" {
		t.Errorf("wrong password: %+v", e)
	}
	pc.ok("login", object{"address": login, "secret": password})
	r := pc.ok("probe", object{"address": login})
	pc.ok("add", object{"target": r["target"]})
	pc.connected()
	picture := pc.copy(60)
	if r := pc.ok("check", object{"id": pc.link()["id"]}); r["state"] != "image" || r["size"] != float64(len(picture)) {
		t.Error("check:", r)
	}
	if left := pc.ok("uninstall", nil)["left"].([]any); len(left) != 0 {
		t.Error("left:", left)
	}
	if _, e := pc.api("state", nil); e == nil {
		time.Sleep(time.Second)
	}
	pc.start()
	if _, e := pc.api("probe", object{"address": login}); e == nil || e.Code != "auth" {
		t.Errorf("the key still works after uninstalling: %+v", e)
	}
}

// TestE2EClaude pastes into the real Claude Code. It needs no account. CI runs it every week with the latest
// version, because a change there is what can break this app overnight.
// terminal runs a command on the server in a terminal window of the given computer.
type terminal struct {
	pc   *computer
	name string
}

func (c *computer) terminal(command string) *terminal {
	w := &terminal{c, "wirepaste-e2e-" + random(4)}
	c.t.Cleanup(func() {
		if c.t.Failed() {
			c.t.Log(w.screen())
		}
		w.tmux("kill-server")
	})
	w.tmux("new-session", "-d", "-x", "120", "-y", "40", "ssh -t -o StrictHostKeyChecking=accept-new lab '. ~/.profile; "+command+"'")
	return w
}

func (w *terminal) tmux(args ...string) string {
	cmd := exec.Command("tmux", append([]string{"-L", w.name, "-f", "/dev/null"}, args...)...)
	cmd.Env = append(w.pc.env(), "TERM=xterm-256color", "LANG=C.UTF-8", "TMUX_TMPDIR="+w.pc.dir)
	out, _ := cmd.CombinedOutput()
	return string(out)
}

func (w *terminal) keys(keys ...string)     { w.tmux(append([]string{"send-keys"}, keys...)...) }
func (w *terminal) screen() string          { return w.tmux("capture-pane", "-p") }
func (w *terminal) shows(texts string) bool { return strings.Contains(w.screen(), texts) }

// project makes a folder on the server and a link to a program that is installed on this machine.
func (l *lab) project(program string) string {
	p, err := exec.LookPath(program)
	if err != nil {
		l.t.Skip("no " + program + " here")
	}
	os.MkdirAll(filepath.Join(l.server, ".local", "bin"), 0o755)
	os.Symlink(p, filepath.Join(l.server, ".local", "bin", program))
	os.MkdirAll(filepath.Join(l.server, "project"), 0o755)
	return filepath.Join(l.server, "project")
}

func TestE2EClaude(t *testing.T) {
	l := newLab(t)
	project := l.project("claude")
	l.write(filepath.Join(l.server, ".claude.json"), `{"hasCompletedOnboarding":true,"theme":"dark","customApiKeyResponses":{"approved":["not-a-real-key"]},`+
		`"projects":{"`+project+`":{"hasTrustDialogAccepted":true}}}`, 0o600)
	pc := l.newComputer("pc", "127.0.0.2", "")
	pc.start()
	w := pc.terminal("cd " + project + "; claude --version; ANTHROPIC_API_KEY=not-a-real-key DISABLE_AUTOUPDATER=1 claude; sleep 60")
	l.until("Claude Code is ready", func() bool {
		if w.shows("Make auto mode") {
			w.keys("Escape")
		}
		return w.shows("shortcuts") || w.shows("/effort")
	})
	w.keys("C-v")
	time.Sleep(2 * time.Second)
	if w.shows("[Image #1]") {
		t.Fatal("it finds an image without this app; the test proves nothing")
	}
	pc.connect()
	pc.copy(70)
	w.keys("C-v")
	l.until("the image is attached", func() bool { return w.shows("[Image #1]") })
	pc.ok("settings", object{"settings": object{"pasteKey": "alt+v"}})
	l.until("Alt+V works in the same session", func() bool {
		w.keys("M-v")
		time.Sleep(time.Second)
		return w.shows("[Image #2]")
	})
}

// What Claude Code runs after a click is not documented, so CI tries it every week with the latest version.
func TestE2EClaudeClick(t *testing.T)           { claudeClick(t, false, "") }
func TestE2EClaudeClickInTmux(t *testing.T)     { claudeClick(t, true, "") }
func TestE2EClaudeCtrlClickInTmux(t *testing.T) { claudeClick(t, true, "ctrl") }

func claudeClick(t *testing.T, tmux bool, choice string) {
	l := newLab(t)
	project := l.project("claude")
	note := l.write(filepath.Join(project, "note.md"), "hello\n", 0o600)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != "POST" || !strings.HasSuffix(r.URL.Path, "/messages") {
			http.NotFound(w, r)
			return
		}
		block, delta, stop := object{"type": "text", "text": ""}, object{"type": "text_delta", "text": "ALL DONE https://example.com/page?a=1&b=2"}, "end_turn"
		if bytes.Contains(body, []byte(`"name":"Read"`)) && !bytes.Contains(body, []byte(`"tool_result"`)) {
			input, _ := json.Marshal(object{"file_path": note})
			block, delta, stop = object{"type": "tool_use", "id": "toolu_1", "name": "Read", "input": object{}}, object{"type": "input_json_delta", "partial_json": string(input)}, "tool_use"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range []object{
			{"type": "message_start", "message": object{"id": "m", "type": "message", "role": "assistant", "model": "claude", "content": []any{}, "usage": object{"input_tokens": 1, "output_tokens": 1}}},
			{"type": "content_block_start", "index": 0, "content_block": block},
			{"type": "content_block_delta", "index": 0, "delta": delta},
			{"type": "content_block_stop", "index": 0},
			{"type": "message_delta", "delta": object{"stop_reason": stop}, "usage": object{"output_tokens": 1}},
			{"type": "message_stop"},
		} {
			data, _ := json.Marshal(e)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e["type"], data)
		}
	}))
	t.Cleanup(model.Close)
	l.write(filepath.Join(l.server, ".claude.json"), `{"hasCompletedOnboarding":true,"theme":"dark","customApiKeyResponses":{"approved":["not-a-real-key"]},`+
		`"projects":{"`+project+`":{"hasTrustDialogAccepted":true}}}`, 0o600)
	l.write(filepath.Join(l.server, ".claude", "settings.json"), `{"tui":"fullscreen"}`, 0o600)
	pc := l.newComputer("pc", "127.0.0.2", "")
	pc.start()
	pc.watchOpened()
	command := l.write(filepath.Join(l.dir, "claude.sh"), "cd "+project+"; export FORCE_HYPERLINK=1 ANTHROPIC_BASE_URL="+model.URL+" ANTHROPIC_API_KEY=not-a-real-key DISABLE_AUTOUPDATER=1; claude 'read the note'; sleep 60", 0o600)
	start := "sh " + command
	if tmux {
		conf := l.write(filepath.Join(l.dir, "tmux.conf"), "set -g mouse on\nset -as terminal-features ',*:hyperlinks'\n", 0o600)
		start = "tmux -u -f " + conf + " new-session \"sh " + command + "\""
		t.Cleanup(func() {
			cmd := exec.Command("tmux", "kill-server")
			cmd.Env = append(os.Environ(), "TMUX_TMPDIR="+l.dir+"/tmux")
			cmd.Run()
		})
	}
	w := pc.terminal(start)
	l.until("Claude Code has answered", func() bool { return w.shows("ALL DONE https") })
	click := func(button int, texts ...string) { // the last line with all of these, at the last one
		lines := strings.Split(w.screen(), "\n")
		for y := len(lines) - 1; y >= 0; y-- {
			at := strings.Index(lines[y], texts[len(texts)-1])
			if strings.Contains(lines[y], texts[0]) && at >= 0 && !strings.Contains(lines[y], "❯") {
				x := len([]rune(lines[y][:at])) + 3
				w.keys("-l", fmt.Sprintf("\x1b[<%d;%d;%dM", button, x, y+1))
				time.Sleep(100 * time.Millisecond)
				w.keys("-l", fmt.Sprintf("\x1b[<%d;%d;%dm", button, x, y+1))
				return
			}
		}
	}
	const plain, alt, ctrl = 0, 8, 16
	open := ctrl
	if tmux && choice == "" {
		open = alt
	} else if !tmux {
		click(open, "ALL DONE", "example.com")
		l.until("it opens no browser without this app", func() bool { return w.shows("open your browser") })
	}
	bound := func() (keys string) { // to us, without another program on the screen
		cmd := exec.Command("tmux", "list-keys", "-T", "root")
		cmd.Env = append(os.Environ(), "TMUX_TMPDIR="+l.dir+"/tmux")
		out, _ := cmd.Output()
		for _, line := range strings.Split(string(out), "\n") {
			if f := strings.Fields(line); strings.Contains(line, "@wirepaste-link") || len(f) > 4 && f[3] == "C-MouseDown1Pane" && f[4] == "swap-pane" {
				keys += f[3] + " " + f[4] + ","
			}
		}
		return keys
	}
	before := ""
	if tmux {
		before = bound() // tmux 3.4 does nothing with Ctrl+click, newer ones swap panes
	}
	pc.connect()
	pc.ok("settings", object{"settings": object{"open": true, "openClick": choice}})
	l.until("it is set up", func() bool {
		return exists(filepath.Join(l.server, ".local", "bin", "wirepaste-open")) && pc.link()["state"] == "connected"
	})
	tries := 0
	try := func(want string, texts ...string) func() bool { // Claude Code notices the new setting after a moment
		return func() bool {
			if tries++; tries%3 == 1 {
				click(open, texts...)
			}
			time.Sleep(time.Second)
			return strings.HasSuffix(pc.opened(), want)
		}
	}
	l.until("the page opens in the same session", try("https://example.com/page?a=1&b=2", "ALL DONE", "example.com"))
	click(plain, "Read 1 file", "Read 1")
	l.until("the file is on the screen", func() bool { return w.shows("Read(") })
	tries = 0
	l.until("the file opens", try("/note.md.txt", "Read(", "note.md"))
	if got, _ := os.ReadFile(pc.opened()); string(got) != "hello\n" {
		t.Errorf("got %q", got)
	}
	if !tmux {
		return
	}
	other := map[string]string{"": "ctrl", "ctrl": ""}[choice]
	want := map[string]string{"": "M-MouseDown1Pane set-option," + before, "ctrl": "C-MouseDown1Pane set-option,"}
	if got := bound(); got != want[choice] {
		t.Errorf("tmux has %q, want %q", got, want[choice])
	}
	pc.ok("settings", object{"settings": object{"open": true, "openClick": other}})
	l.until("tmux knows the other click", func() bool { return bound() == want[other] })
	pc.ok("settings", object{"settings": object{"open": false, "openClick": other}})
	l.until("tmux is as before", func() bool { return bound() == before })
}

func TestE2ECodex(t *testing.T) {
	l := newLab(t)
	project := l.project("codex")
	var mu sync.Mutex
	var asked []string // what the model was sent
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		asked = append(asked, string(body))
		mu.Unlock()
		item := `{"type":"message","role":"assistant","id":"m","content":[{"type":"output_text","text":"all done"}]}`
		if !bytes.Contains(body, []byte("function_call_output")) {
			item = `{"type":"function_call","call_id":"c","name":"exec_command","arguments":"{\"cmd\":\"echo display=$WAYLAND_DISPLAY.\"}"}`
			if !bytes.Contains(body, []byte(`"exec_command"`)) {
				item = `{"type":"function_call","call_id":"c","name":"shell_command","arguments":"{\"command\":\"echo display=$WAYLAND_DISPLAY.\"}"}`
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range []string{`"response.created","response":{"id":"r"}`, `"response.output_item.done","item":` + item,
			`"response.completed","response":{"id":"r","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`} {
			kind, _, _ := strings.Cut(e[1:], `"`)
			fmt.Fprintf(w, "event: %s\ndata: {\"type\":%s}\n\n", kind, e)
		}
	}))
	t.Cleanup(model.Close)
	settings := filepath.Join(l.server, ".codex", "config.toml")
	before := `model = "test"
model_provider = "test"
approval_policy = "never"
sandbox_mode = "danger-full-access"
check_for_update_on_startup = false

[model_providers.test]
name = "test"
base_url = "` + model.URL + `/v1"
wire_api = "responses"

[projects."` + project + `"]
trust_level = "trusted"
`
	l.write(settings, before, 0o600)
	pc := l.newComputer("pc", "127.0.0.2", "")
	pc.start()
	pc.copy(70)
	w := pc.terminal("cd " + project + "; codex; sleep 60")
	press := func(want string) func() bool { // the first keys can come too early
		return func() bool {
			w.keys("C-v")
			time.Sleep(time.Second)
			return w.shows(want)
		}
	}
	l.until("Codex finds no clipboard without this app", press("Failed to paste image"))
	pc.connect()
	if warnings := fmt.Sprint(pc.link()["warnings"]); warnings != "[codexnew]" {
		t.Error("warnings:", warnings)
	}
	w.tmux("kill-server") // Codex reads its settings when it starts
	w = pc.terminal("cd " + project + "; codex; sleep 60")
	l.until("the image is attached", press("[Image #1]"))
	w.keys("what is this")
	time.Sleep(300 * time.Millisecond)
	w.keys("Enter")
	l.until("the model has answered", func() bool { return w.shows("all done") })
	w.tmux("set", "-s", "set-clipboard", "on") // the terminal takes what Codex copies
	w.keys("/copy")
	l.until("copying still works in Codex", func() bool {
		time.Sleep(300 * time.Millisecond)
		w.keys("Enter") // the command, then "Copy whole response"
		return strings.TrimSpace(w.tmux("show-buffer")) == "all done"
	})
	mu.Lock()
	all := strings.Join(asked, "\n")
	mu.Unlock()
	_, sent, _ := strings.Cut(all, "data:image/png;base64,")
	sent, _, _ = strings.Cut(sent, `"`)
	if size, err := png.DecodeConfig(base64.NewDecoder(base64.StdEncoding, strings.NewReader(sent))); err != nil || size.Width != 70 {
		t.Error("the model got another image:", size.Width, err)
	}
	if strings.Contains(all, "display=/") || !strings.Contains(all, "display=.") {
		t.Error("a command that Codex ran sees a display:", regexp.MustCompile(`display=[^"]*`).FindAllString(all, -1))
	}
	pc.ok("remove", object{"id": pc.link()["id"]})
	if after, _ := os.ReadFile(settings); !strings.HasPrefix(string(after), before) || strings.Contains(string(after), "wirepaste") {
		t.Errorf("config.toml is not what it was:\n%s", after) // Codex itself may have added something at the end
	}
	if _, err := os.Stat(filepath.Join(l.server, ".codex", ".env")); err == nil {
		t.Error(".env was left behind")
	}
}
