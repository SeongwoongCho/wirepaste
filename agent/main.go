//go:build linux

// This is the program the desktop app puts on the server, as ~/.local/bin/wl-paste.
//
// Claude Code on Linux runs wl-paste to read an image from the clipboard. This one asks the desktop
// app for it, over the ssh connection that the app keeps open:
//
//	Claude Code -> wl-paste -> unix socket -> "wl-paste --wirepaste run" -> ssh -> desktop app
//
// Codex talks to a Wayland desktop instead, and "run" plays that part too. See wayland.go. For links and files that the
// user clicks, see open.go.
//
// The app itself runs it as "wl-paste --wirepaste <command>":
//
//	run        holds one connection; stdin and stdout are the ssh link
//	install    copies itself into a folder of the user's PATH
//	files      sends folders and files that the user has clicked, over a second connection, see files.go
//	read       sends one big file
//	check      looks for wl-paste the way a terminal does and fetches the clipboard once
//	uninstall  removes what install created
//
// Lines on the link, agent to app: "READY <version>", "PEERS <n>", "TYPES <id>", "GET <id>",
// "PNG <id>", "OPEN <id> <base64>" with a web address or the full path of a file, or of a folder with a slash at the end. App to agent: "<id> <MIME type>|none"
// for TYPES, "<id> <base64>|none" for the image as it is (GET) or as a PNG, "<id> ok" or the reason why not for OPEN,
// and an empty line every few seconds to show that it is still there.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/SeongwoongCho/wirepaste/wire"
)

const (
	flag = wire.Flag
	mark = wire.Mark

	// Claude Code 2.1.358 gives up after 3 s (types) and 30 s (image).
	typesTimeout = 2200 * time.Millisecond
	imageTimeout = 28 * time.Second
	silence      = 20 * time.Second // the app writes every 5 s
)

func main() {
	switch filepath.Base(os.Args[0]) {
	case opener:
		openCommand(os.Args[1:])
		return
	case dbusSend:
		dbusSendCommand(os.Args[1:])
		return
	}
	if len(os.Args) < 3 || os.Args[1] != flag {
		wlPaste(os.Args[1:])
		return
	}
	var err error
	switch args := os.Args[3:]; os.Args[2] {
	case "run":
		err = run(connection(args), age(args), option(args, "click"))
	case "install":
		err = install(args)
	case "files":
		err = serveFiles()
	case "read":
		err = read(args)
	case "check":
		err = check(connection(args))
	case "env": // started by shellEnv through the user's shell
		path := filepath.SplitList(os.Getenv("PATH"))
		for i, dir := range path {
			path[i] = filepath.Clean(dir) // people write ~/.local/bin/ too
		}
		report(environment{path, os.Getenv("CLAUDE_CONFIG_DIR"), os.Getenv("CODEX_HOME")})
	case "version":
		report(wire.AgentVersion)
	case "uninstall":
		err = uninstall(connection(args), args)
	default:
		err = fmt.Errorf("unknown command %q", os.Args[2])
	}
	if err != nil {
		fatal(err)
	}
}

// connection is the id the app gave this connection.
func connection(args []string) string {
	if len(args) > 0 && okID.MatchString(args[0]) {
		return args[0]
	}
	fatal("a connection id is missing")
	return ""
}

// age says how long ago the user came to that computer. A connection that was only interrupted keeps its place.
func age(args []string) time.Duration {
	if len(args) < 2 {
		return 0
	}
	seconds, _ := strconv.Atoi(args[1])
	return time.Duration(max(0, min(seconds, 1<<30))) * time.Second
}

var (
	okID   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{8}$`)
	okLink = regexp.MustCompile(`^([0-9a-f]{8}-){3}[0-9a-f]{8}$`)

	okTarget = regexp.MustCompile(`^[A-Za-z0-9+/]+=*$`)
)

func fatal(v any) {
	fmt.Fprintln(os.Stderr, "wirepaste:", v)
	os.Exit(1)
}

func report(v any) {
	data, _ := json.Marshal(v)
	fmt.Printf("\n%s%s\n", mark, data)
}

func has(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func home() string {
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	if u, err := user.Current(); err == nil {
		return u.HomeDir
	}
	return "/"
}

// ---- sockets ----
//
// Every connection has a socket of its own, <host>-<client>-<id>: several computers can be connected to one
// account, and a home folder can be shared by several servers. The id comes from the app, <computer>-<target>.

func cacheDir() string { return filepath.Join(home(), ".cache", "wirepaste") }

func short(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}

func hostTag() string {
	h, _ := os.Hostname()
	return short(h) + "-"
}

// session is the environment of the program that wants to paste.
type session []string

func (s session) get(key string) string {
	for _, v := range s {
		if v, ok := strings.CutPrefix(v, key+"="); ok {
			return v
		}
	}
	return ""
}

// from is SSH_CONNECTION, or "" if this session did not come over ssh.
func (s session) from() string {
	if s.get("TMUX") != "" { // tmux keeps the environment of its first login, but knows who attached last
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		// From our own PATH: whoever asks may be locked in a sandbox, and must not choose what runs out here.
		cmd := exec.CommandContext(ctx, "tmux", "show-environment", "SSH_CONNECTION")
		cmd.Env = []string{"TMUX=" + s.get("TMUX"), "TMUX_PANE=" + s.get("TMUX_PANE")}
		out, _ := cmd.Output()
		if v, ok := strings.CutPrefix(string(out), "SSH_CONNECTION="); ok {
			return v
		}
	}
	return s.get("SSH_CONNECTION")
}

// wayland tells whether there is a real desktop.
func (s session) wayland() bool {
	name := s.get("WAYLAND_DISPLAY")
	return name != "" && !has(waylandPaths(), name)
}

// clientTag stands for the computer that a session came from.
func (s session) clientTag() string {
	ip, _, _ := strings.Cut(s.from(), " ")
	return short(ip) + "-"
}

// sockAddr keeps the path below the 108 bytes a socket address can hold, however long the home folder is.
func sockAddr(sock string) (addr string, done func()) {
	if d, err := os.Open(filepath.Dir(sock)); err == nil {
		if p := fmt.Sprintf("/proc/self/fd/%d", d.Fd()); exists(p) {
			return p + "/" + filepath.Base(sock), func() { d.Close() }
		}
		d.Close()
	}
	return sock, func() {}
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func dial(name string) (net.Conn, error) {
	addr, done := sockAddr(filepath.Join(cacheDir(), name))
	defer done()
	return net.Dial("unix", addr)
}

// links names the sockets of a host, the best one first: the computer that the session came from, then the one that
// the user came to last. Without a host it names those of all servers that share this home folder.
func links(host string, s session) []string {
	client := s.clientTag()
	entries, _ := os.ReadDir(cacheDir())
	type link struct {
		name string
		mine bool
		at   time.Time
	}
	var list []link
	for _, e := range entries {
		name := e.Name()
		if st, err := e.Info(); okLink.MatchString(name) && strings.HasPrefix(name, host) && err == nil && st.Mode()&os.ModeSocket != 0 {
			list = append(list, link{name, name[9:18] == client, st.ModTime()})
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].mine != list[j].mine {
			return list[i].mine
		}
		return list[i].at.After(list[j].at)
	})
	var names []string
	for _, l := range list {
		names = append(names, l.name)
	}
	return names
}

// others counts the live connections whose id does not start with mine.
func others(mine string) (n int) {
	for _, name := range links(hostTag(), nil) {
		if strings.HasPrefix(name[2*len(hostTag()):], mine) {
			continue
		}
		if c, err := dial(name); err == nil {
			c.Close()
			n++
		}
	}
	return n
}

// ---- run ----

type desktop struct {
	lines  chan []byte // closed when the ssh link is gone
	stop   chan os.Signal
	nextID int
}

// heard remembers when the app last sent something. A big image can take longer than the silence allowed.
type heard struct {
	io.Reader
	at atomic.Int64
}

func (h *heard) Read(p []byte) (int, error) {
	n, err := h.Reader.Read(p)
	h.at.Store(time.Now().Unix())
	return n, err
}

// run holds the connection of the app. click is the choice of its user, see click.go.
func run(id string, age time.Duration, click string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cacheDir(), 0o700); err != nil {
		return err
	}
	os.Chmod(cacheDir(), 0o700)
	removeDead()
	name := hostTag() + session(os.Environ()).clientTag() + id
	since := time.Now().Add(-age)
	sock := filepath.Join(cacheDir(), name)
	l, err := listen(sock, since)
	if err != nil {
		return err
	}
	mine, err := os.Lstat(sock)
	if err != nil {
		return err
	}
	stillMine := func() bool {
		now, err := os.Lstat(sock)
		return err == nil && os.SameFile(mine, now)
	}
	defer func() {
		if stillMine() {
			os.Remove(sock)
		}
	}()

	app := &heard{Reader: os.Stdin}
	app.at.Store(time.Now().Unix())
	d := &desktop{lines: make(chan []byte), stop: make(chan os.Signal, 1)}
	signal.Notify(d.stop, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT)
	signal.Ignore(syscall.SIGPIPE) // a program that stops reading in the middle of an image
	go func() {
		defer close(d.lines)
		r := bufio.NewReaderSize(app, 1<<16)
		for {
			line, err := r.ReadBytes('\n')
			if err != nil {
				return
			}
			if line = bytes.TrimSpace(line); len(line) > 0 {
				d.lines <- line
			}
		}
	}()
	conns := make(chan net.Conn)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			conns <- c
		}
	}()

	var codex []*wayland
	for _, p := range waylandPaths() {
		w := &wayland{path: p}
		w.keep(true)
		defer w.stop()
		codex = append(codex, w)
	}

	fmt.Printf("\nREADY %d\n", wire.AgentVersion) // the line break ends an unfinished greeting of the shell
	peers, ticks := 0, 0
	tick := time.NewTicker(3 * time.Second)
	for {
		select {
		case _, ok := <-d.lines: // a late answer, or the end
			if !ok {
				return nil
			}
		case <-d.stop:
			return nil
		case <-tick.C:
			if time.Since(time.Unix(app.at.Load(), 0)) > silence {
				return errors.New("the desktop app went silent")
			}
			if !stillMine() || !exists(self) {
				return errors.New("this connection was replaced or its files were removed")
			}
			os.Chtimes(sock, time.Now(), since) // the first time says "alive" to servers that share this home folder
			for _, w := range codex {
				w.keep(false)
			}
			if ticks++; ticks%5 == 1 && opensHere(self) { // a tmux that has been started since
				bindClick(self, click)
			}
			if n := others(id[:8]); n != peers {
				peers = n
				fmt.Printf("PEERS %d\n", n)
			}
		case c := <-conns:
			alive := d.serve(c)
			c.Close()
			if !alive {
				return nil
			}
		}
	}
}

// listen takes over from an older connection with the same id, which may not have noticed yet that it is dead.
func listen(sock string, since time.Time) (net.Listener, error) {
	from := filepath.Join(filepath.Dir(sock), fmt.Sprintf(".wirepaste-%d", os.Getpid()))
	addr, done := sockAddr(from)
	defer done()
	os.Remove(from)
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: addr, Net: "unix"})
	if err != nil {
		return nil, err
	}
	l.SetUnlinkOnClose(false)
	os.Chmod(from, 0o600)
	os.Chtimes(from, time.Now(), since)
	if err := os.Rename(from, sock); err != nil {
		os.Remove(from)
		return nil, err
	}
	return l, nil
}

// removeDead deletes the sockets that a crash or a power cut left behind.
func removeDead() {
	for _, name := range links(hostTag(), nil) {
		if c, err := dial(name); err == nil {
			c.Close()
		} else if errors.Is(err, syscall.ECONNREFUSED) {
			os.Remove(filepath.Join(cacheDir(), name))
		}
	}
}

func (d *desktop) serve(c net.Conn) (alive bool) {
	c.SetDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 16<<10)
	n, err := c.Read(buf)
	for err == nil && bytes.HasPrefix(buf[:n], []byte("OPEN ")) && buf[n-1] != '\n' && n < len(buf) {
		var more int
		more, err = c.Read(buf[n:])
		n += more
	}
	verb, target, _ := strings.Cut(strings.TrimSuffix(string(buf[:n]), "\n"), " ")
	limit := imageTimeout
	switch verb {
	case "TYPES":
		limit = typesTimeout
	case "OPEN":
		if limit = typesTimeout; !okTarget.MatchString(target) {
			return true
		}
		target = " " + target
	case "GET", "PNG":
	default:
		return true
	}
	expired := time.After(limit)
	c.SetDeadline(time.Now().Add(limit + time.Second))
	d.nextID++
	fmt.Printf("%s %d%s\n", verb, d.nextID, target)
	want := []byte(fmt.Sprintf("%d ", d.nextID))
	for {
		select {
		case line, ok := <-d.lines:
			if !ok {
				return false
			}
			if payload, found := bytes.CutPrefix(line, want); found {
				c.Write(payload)
				return true
			}
		case <-d.stop:
			return false
		case <-expired:
			io.WriteString(c, "late")
			return true
		}
	}
}

// ---- wl-paste ----

func wlPaste(args []string) {
	verb := ""
	for i, a := range args {
		switch {
		case a == "-l" || a == "--list-types":
			verb = "TYPES"
		case strings.HasPrefix(a, "--type=image/"),
			(a == "-t" || a == "--type") && i+1 < len(args) && strings.HasPrefix(args[i+1], "image/"):
			verb = "GET"
		}
	}
	// This server may be a desktop itself. Whoever sits in front of it wants its own clipboard.
	s := session(os.Environ())
	if s.wayland() && (verb == "" || s.from() == "") {
		execReal(program, args, s)
	}
	if verb == "" {
		fatal("only --list-types and --type image/... are supported")
	}
	payload, _, err := query(verb, links(hostTag(), s))
	switch {
	case err != nil:
		fatal(err)
	case payload == "none":
		fatal("no image in the clipboard")
	case verb == "TYPES":
		if !strings.HasPrefix(payload, "image/") {
			fatal("the desktop app sent an answer from another version")
		}
		fmt.Println(payload)
	default:
		data, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			fatal("the desktop app sent an answer from another version")
		}
		os.Stdout.Write(data)
	}
}

// query asks the first of these connections that is there. It never moves on to another one after that: a paste must
// not return a picture from somewhere else because the right computer was slow.
func query(verb string, names []string) (payload, link string, _ error) {
	for _, name := range names {
		c, err := dial(name)
		if err != nil {
			continue
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(imageTimeout + time.Second))
		io.WriteString(c, verb)
		answer, _ := io.ReadAll(c)
		if len(answer) == 0 || string(answer) == "late" {
			return "", name, errors.New("the desktop app did not answer in time")
		}
		return string(answer), name, nil
	}
	return "", "", errors.New("the desktop app is not connected")
}

// execReal goes on as the program whose name we have taken. It returns only if there is none.
func execReal(name string, args []string, env session) {
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if p := filepath.Join(dir, name); exists(p) && !ours(p) {
			syscall.Exec(p, append([]string{name}, args...), env)
		}
	}
}

// ours reports whether p is a copy of this program.
func ours(p string) bool {
	data, err := os.ReadFile(p)
	return err == nil && bytes.Contains(data, []byte(mark))
}

// ---- check ----

func check(id string) error {
	var res struct {
		Path  string `json:"path"` // the wl-paste that a new terminal finds
		Ours  bool   `json:"ours"`
		State string `json:"state"` // image, none or an error
		Size  int    `json:"size,omitempty"`
	}
	env := shellEnv(true)
	if dir := find("wl-paste", env.Path); dir != "" {
		res.Path = filepath.Join(dir, "wl-paste")
		res.Ours = ours(res.Path)
	} else if claudeDir(env.Path) == "" && hasCodex(env) {
		res.Ours = true // Codex does not need it
	}
	mine := slices.DeleteFunc(links(hostTag(), nil), func(name string) bool { return !strings.HasSuffix(name, id) })
	payload, _, err := query("GET", mine)
	data, _ := base64.StdEncoding.DecodeString(payload)
	switch {
	case err != nil:
		res.State = err.Error()
	case payload == "none" || len(data) == 0:
		res.State = "none"
	default:
		res.State, res.Size = "image", len(data)
	}
	report(res)
	return nil
}

// ---- uninstall ----

// elsewhere counts the live connections on other servers that share this home folder, except those of one computer.
// Their sockets cannot be reached from here, so the access time has to do.
func elsewhere(except string) (n int) {
	entries, _ := os.ReadDir(cacheDir())
	for _, e := range entries {
		p := filepath.Join(cacheDir(), e.Name())
		id := e.Name()[min(len(e.Name()), 2*len(hostTag())):]
		if !okID.MatchString(id) || strings.HasPrefix(e.Name(), hostTag()) || except != "" && strings.HasPrefix(id, except) {
			continue
		}
		if used, err := accessed(p); err == nil && time.Since(used) < 2*time.Minute {
			n++
		}
	}
	return n
}

func uninstall(id string, args []string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	var res struct {
		Kept bool `json:"kept"` // another connection still needs the file
		Mine bool `json:"mine"` // and one of them comes from the same computer, by another address
	}
	all := others(id) + elsewhere("")
	res.Kept, res.Mine = all > 0, all > others(id[:8])+elsewhere(id[:8])
	if !res.Kept {
		env := shellEnv(true) // needs self
		forgetCodex(env)
		unbind(keybindings(env), args)
		forgetOpen(filepath.Dir(self), env)
		if err := os.Remove(self); err != nil {
			return err
		}
		if exists(self + backup) {
			os.Rename(self+backup, self)
		}
		entries, _ := os.ReadDir(cacheDir())
		for _, e := range entries { // nobody listens on any of them any more
			if e.Type()&os.ModeSocket != 0 {
				os.Remove(filepath.Join(cacheDir(), e.Name()))
			}
		}
		os.Remove(cacheDir())
		if st, err := os.Lstat(waylandPaths()[0]); err == nil && st.Mode()&os.ModeSocket != 0 {
			os.Remove(waylandPaths()[0])
		}
	}
	report(res)
	return nil
}
