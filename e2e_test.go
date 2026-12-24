//go:build linux

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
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
	for _, d := range []string{"server/.ssh", "sshd"} {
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
SetEnv HOME=%s SHELL=/bin/bash
`, l.port, hostKey, l.server, l.server), 0o600)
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
	for i := 0; i < 300; i++ {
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

func files(dir string) string {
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
	before, atHome := files(l.server), files(laptop.home)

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
	if got := files(l.server); got != before {
		t.Errorf("on the server:\n%s\nbefore:\n%s", got, before)
	}
	if got := string(must(os.ReadFile(filepath.Join(l.server, ".ssh", "authorized_keys")))); got != keys {
		t.Error("authorized_keys changed")
	}
	want := strings.Replace(atHome, "/.ssh/id_ed25519.pub", "/.ssh/id_ed25519.pub\n/.ssh/known_hosts", 1)
	os.Remove(filepath.Join(laptop.home, "clipboard.png"))
	if got := files(laptop.home); got != want {
		t.Errorf("on the laptop:\n%s\nwant:\n%s", got, want)
	}
}

func readAll(r *http.Response) string {
	defer r.Body.Close()
	var b bytes.Buffer
	b.ReadFrom(r.Body)
	return b.String()
}

// agents finds our processes on the server.
func (l *lab) agents() (pids []string) {
	dirs, _ := filepath.Glob("/proc/[0-9]*")
	for _, d := range dirs {
		if line, _ := os.ReadFile(filepath.Join(d, "cmdline")); strings.HasPrefix(string(line), l.server+"/.local/bin/wl-paste\x00--wirepaste\x00run") {
			pids = append(pids, filepath.Base(d))
		}
	}
	return pids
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
	before := files(l.server)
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
	if got := files(l.server); got != before {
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
func TestE2EClaude(t *testing.T) {
	l := newLab(t)
	claude, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("no claude here")
	}
	os.MkdirAll(filepath.Join(l.server, ".local", "bin"), 0o755)
	os.Symlink(claude, filepath.Join(l.server, ".local", "bin", "claude"))
	project := filepath.Join(l.server, "project")
	os.MkdirAll(project, 0o755)
	l.write(filepath.Join(l.server, ".claude.json"), `{"hasCompletedOnboarding":true,"theme":"dark","customApiKeyResponses":{"approved":["not-a-real-key"]},`+
		`"projects":{"`+project+`":{"hasTrustDialogAccepted":true}}}`, 0o600)
	pc := l.newComputer("pc", "127.0.0.2", "")
	pc.start()
	tmux := func(args ...string) string {
		cmd := exec.Command("tmux", append([]string{"-L", "wirepaste-e2e", "-f", "/dev/null"}, args...)...)
		cmd.Env = append(pc.env(), "TERM=xterm-256color", "LANG=C.UTF-8", "TMUX_TMPDIR="+l.dir)
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	screen := func() string { return tmux("capture-pane", "-p") }
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(screen())
		}
		tmux("kill-server")
	})
	tmux("new-session", "-d", "-x", "120", "-y", "40", "ssh -t -o StrictHostKeyChecking=accept-new lab '. ~/.profile; cd "+project+
		"; claude --version; ANTHROPIC_API_KEY=not-a-real-key DISABLE_AUTOUPDATER=1 claude; sleep 60'")
	l.until("Claude Code is ready", func() bool {
		s := screen()
		if strings.Contains(s, "Make auto mode") {
			tmux("send-keys", "Escape")
		}
		return strings.Contains(s, "shortcuts") || strings.Contains(s, "/effort")
	})
	tmux("send-keys", "C-v")
	time.Sleep(2 * time.Second)
	if strings.Contains(screen(), "[Image #1]") {
		t.Fatal("it finds an image without this app; the test proves nothing")
	}
	pc.connect()
	pc.copy(70)
	tmux("send-keys", "C-v")
	l.until("the image is attached", func() bool { return strings.Contains(screen(), "[Image #1]") })
}
