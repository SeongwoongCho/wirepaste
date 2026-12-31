package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/SeongwoongCho/wirepaste/wire"
)

//go:embed agents/*.gz
var agents embed.FS

// Target is one place where the user works: a server, or a container on it.
type Target struct {
	ID        string `json:"id"`
	Host      string `json:"host"` // user@host or a name from the ssh config
	Port      int    `json:"port,omitempty"`
	Key       string `json:"key,omitempty"`    // ssh -i
	Jump      string `json:"jump,omitempty"`   // ssh -J
	OwnKey    bool   `json:"ownKey,omitempty"` // log in with the key this app registered
	Engine    string `json:"engine,omitempty"`
	Container string `json:"container,omitempty"`
	User      string `json:"user,omitempty"`  // inside the container
	Agent     string `json:"agent,omitempty"` // path of our wl-paste
	Bound     string `json:"bound,omitempty"` // the paste key that Claude Code has learned there, see serverKey
	Opens     bool   `json:"opens,omitempty"` // links and files that are clicked there open here
	Click     string `json:"click,omitempty"` // with this click, see settings.OpenClick
}

var (
	// Neither ssh nor a ProxyCommand that uses %h may see anything a shell would act on.
	okHost      = regexp.MustCompile("^[^\\s\\x00-\\x1f\"'`$&|;<>(){}*?!#,-][^\\s\\x00-\\x1f\"'`$&|;<>(){}*?!#,]*$")
	okContainer = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	okUser      = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.:-]*$`)
	okEngine    = map[string]bool{"docker": true, "podman": true, "sudo -n docker": true}
)

func (t Target) valid() bool {
	for _, j := range strings.Split(t.Jump, ",") {
		if t.Jump != "" && !okHost.MatchString(j) {
			return false
		}
	}
	return okHost.MatchString(t.Host) && t.Port >= 0 && t.Port < 65536 &&
		(t.Container == "" || okContainer.MatchString(t.Container) && okEngine[t.Engine]) &&
		(t.User == "" || okUser.MatchString(t.User))
}

func (t Target) name() string {
	s := t.Host
	if t.Port != 0 {
		s += ":" + strconv.Itoa(t.Port)
	}
	if t.Container != "" {
		s += " / " + t.Container
	}
	return s
}

// endpoint tells apart what a host key was approved for.
func (t Target) endpoint() string { return t.Host + " " + strconv.Itoa(t.Port) + " " + t.Jump + " " }

func (t Target) sameServer(o Target) bool {
	return t.Host == o.Host && t.Port == o.Port && t.Jump == o.Jump
}

func (t Target) samePlace(o Target) bool {
	return t.sameServer(o) && t.Container == o.Container && t.User == o.User
}

// sshError carries a code that the window turns into advice.
type sshError struct {
	Code   string `json:"code"` // see advice() in ui.html
	Detail string `json:"detail,omitempty"`
	Exit   int    `json:"-"`

	Fingerprint string `json:"fingerprint,omitempty"` // hostkey: what the server showed
	Password    bool   `json:"password,omitempty"`    // auth: the server takes passwords
	LockedKey   string `json:"lockedKey,omitempty"`   // auth: a key of the user that needs its passphrase
	Jump        bool   `json:"jump,omitempty"`        // auth: there is another server on the way
	Line        string `json:"line,omitempty"`        // auth: what lets this app in when it is run on the server
}

func (e *sshError) Error() string { return strings.TrimSpace(e.Code + " " + e.Detail) }

func classify(exit int, stderr string) *sshError {
	has := func(s string) bool { return strings.Contains(stderr, s) }
	e := &sshError{Code: "remote", Detail: stderr, Exit: exit}
	if exit == 255 { // from ssh itself, not from the command on the server
		switch {
		case has("REMOTE HOST IDENTIFICATION HAS CHANGED"):
			e.Code = "hostchanged"
		case has("Host key verification failed"):
			e.Code = "hostkey"
		case has("Permission denied"), has("Too many authentication failures"):
			e.Code = "auth"
			e.Password = has("password") || has("keyboard-interactive") || has("Too many authentication failures")
		default:
			e.Code = "network"
			if stderr == "" || has("kex_exchange_identification") { // what OpenSSH 9.8 and newer do to an address they shut out
				e.Detail = strings.TrimSpace(stderr + "\nThe server closed the connection at once. Some do that for a minute after failed logins.")
			}
		}
	}
	return e
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// sh wraps a script so that it does not depend on the login shell of the server. Scripts must not contain line
// breaks: csh does not allow them between quotes.
func sh(script string) string { return "sh -c " + quote(script) }

const morePath = `PATH="$PATH:/usr/local/bin:/snap/bin"; `

// remote builds the command line that runs args there.
func (t Target) remote(args ...string) string {
	cmd := ""
	if t.Container != "" {
		cmd = t.Engine + " exec -i "
		if t.User != "" {
			cmd += "-u " + quote(t.User) + " "
		}
		cmd += quote(t.Container) + " "
	}
	for i, a := range args {
		if i > 0 {
			cmd += " "
		}
		cmd += quote(a)
	}
	return sh(morePath + "exec " + cmd)
}

// agent builds the command line that runs our wl-paste on the server.
func (t Target) agent(args ...string) string {
	return t.remote(append([]string{t.Agent, wire.Flag}, args...)...)
}

// marked finds what our own command printed among greetings from the shell's startup files.
func marked(out string) (string, bool) {
	i := strings.LastIndex(out, wire.Mark)
	if i < 0 {
		return "", false
	}
	return strings.TrimSpace(out[i+len(wire.Mark):]), true
}

func homeDir() string { h, _ := os.UserHomeDir(); return h }
func sshDir() string  { return filepath.Join(homeDir(), ".ssh") }

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func (t Target) sshArgs(remote string, opts ...string) []string {
	args := []string{"-T"}
	// ssh keeps the first value it sees, so opts win. The rest keeps things from the user's own ssh config out of
	// this second, permanent connection: forwardings, their ssh agent, commands that run on every login.
	for _, o := range append(opts, "BatchMode=yes", "ConnectTimeout=15", "LogLevel=ERROR", "Compression=yes",
		"ClearAllForwardings=yes", "ForwardAgent=no", "ForwardX11=no", "PermitLocalCommand=no",
		"RemoteCommand=none", "ControlPath=none") {
		args = append(args, "-o", o)
	}
	if t.Port != 0 {
		args = append(args, "-p", strconv.Itoa(t.Port))
	}
	if t.Jump != "" {
		args = append(args, "-J", t.Jump)
	}
	switch {
	case t.OwnKey:
		args = append(args, "-o", "IdentitiesOnly=yes", "-i", ownKey())
	case t.Key != "":
		args = append(args, "-i", t.Key)
	}
	args = append(args, t.Host)
	if remote != "" {
		args = append(args, remote)
	}
	return args
}

// command prepares ssh. Without env it can never ask the user for anything, not even through a jump host.
func (t Target) command(ctx context.Context, env []string, remote string, opts ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, sshTool("ssh"), t.sshArgs(remote, opts...)...)
	noWindow(cmd)
	cmd.WaitDelay = 2 * time.Second
	if env == nil {
		env = []string{"SSH_ASKPASS_REQUIRE=never"}
	}
	cmd.Env = append(os.Environ(), env...)
	return cmd
}

type call struct {
	dir   string
	env   []string
	stdin io.Reader
	limit time.Duration
	opts  []string
}

func (t Target) run(ctx context.Context, remote string, c call) (string, error) {
	if c.limit == 0 {
		c.limit = time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, c.limit)
	defer cancel()
	cmd := t.command(ctx, c.env, remote, c.opts...)
	cmd.Dir, cmd.Stdin = c.dir, c.stdin
	out, errb := &capped{}, &capped{}
	cmd.Stdout, cmd.Stderr = out, errb
	if err := cmd.Run(); err != nil {
		return out.String(), explain(ctx, err, errb.String())
	}
	return out.String(), nil
}

// capped keeps the first megabyte. A server must not be able to fill the memory of this computer.
type capped struct{ data []byte }

func (c *capped) Write(p []byte) (int, error) {
	if room := 1<<20 - len(c.data); room > 0 {
		c.data = append(c.data, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func (c *capped) String() string { return string(c.data) }

func explain(ctx context.Context, err error, stderr string) *sshError {
	stderr = strings.TrimSpace(stderr)
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return &sshError{Code: "network", Detail: "timed out"}
	case errors.As(err, &exit):
		return classify(exit.ExitCode(), stderr)
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, os.ErrNotExist):
		return &sshError{Code: "nossh", Detail: err.Error()}
	}
	return &sshError{Code: "remote", Detail: err.Error()}
}

type container struct {
	Name  string `json:"name"`
	Image string `json:"image"`
}

// sudo is only tried where docker is there but refuses this user. podman is only asked where it has been used
// before, because its first run fills the home folder.
const listScript = morePath + `t=; command -v timeout >/dev/null 2>&1 && t="timeout 8"; e=; o=; ` +
	`for c in docker podman; do [ $c = podman ] && [ ! -d "$HOME/.local/share/containers" ] && [ ! -d /run/libpod ] && continue; [ -n "$o" ] || { o=$($t $c ps --format "{{.Names}}|{{.Image}}" 2>/dev/null) && e=$c; }; done; ` +
	`if [ -z "$o" ] && $t docker ps 2>&1 | grep -qi "permission denied"; then e="sudo -n docker"; o=$($t $e ps --format "{{.Names}}|{{.Image}}" 2>/dev/null) || e=refused; fi; ` +
	`echo; echo "` + wire.Mark + `$e"; echo "$o"`

// probe logs in and lists the running containers. With own it tries this app's key first, and then the user's.
// Nothing else is tried: servers with OpenSSH 9.8 or newer shut out an address for a while after a few refused logins.
func (t *Target) probe(ctx context.Context, own bool) (engine string, list []container, err error) {
	list = []container{}
	t.OwnKey = own && exists(ownKey())
	out, err := t.run(ctx, sh(listScript), call{})
	var e *sshError
	if t.OwnKey && errors.As(err, &e) && e.Code == "auth" {
		t.OwnKey = false
		out, err = t.run(ctx, sh(listScript), call{})
	}
	if err != nil {
		return "", list, err
	}
	body, _ := marked(out)
	engine, lines, _ := strings.Cut(body, "\n")
	for _, l := range strings.Split(lines, "\n") {
		if name, image, ok := strings.Cut(strings.TrimSpace(l), "|"); ok && okContainer.MatchString(name) {
			list = append(list, container{name, image})
		}
	}
	return strings.TrimSpace(engine), list, nil
}

// The size check keeps a connection that breaks half-way from starting half a program.
const uploadScript = `umask 077; d="${HOME:?}/.cache/wirepaste"; n="$d/upload.$$"; mkdir -p "$d" && cat > "$n" && ` +
	`[ "$(wc -c < "$n")" -eq %d ] && chmod 700 "$n" && "$n" ` + wire.Flag + ` install %s; s=$?; rm -f "$n"; exit $s`

// install puts our wl-paste next to Claude Code and records where it is. how is for install in agent/install.go.
func (t *Target) install(ctx context.Context, how ...string) (warnings []string, err error) {
	out, err := t.run(ctx, t.remote("sh", "-c", `echo; echo "`+wire.Mark+`$(uname -sm)"`), call{})
	if err != nil {
		return nil, err
	}
	system, _ := marked(out)
	arch := map[string]string{"Linux x86_64": "amd64", "Linux aarch64": "arm64"}[system]
	if arch == "" {
		return nil, &sshError{Code: "system", Detail: system}
	}
	f, err := agents.Open("agents/" + arch + ".gz")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	bin, err := io.ReadAll(z)
	if err != nil {
		return nil, err
	}
	key, opens, click := serverKey(), openHere.Load(), openClick()
	how = append(how, bindOptions(t.Bound)...)
	if opens {
		how = append(how, "open", "click="+click)
	}
	if t.Container != "" {
		how = append(how, "container")
	}
	script := fmt.Sprintf(uploadScript, len(bin), strings.Join(how, " "))
	out, err = t.run(ctx, t.remote("sh", "-c", script), call{stdin: bytes.NewReader(bin), limit: 3 * time.Minute})
	if err != nil {
		return nil, err
	}
	var res struct {
		Agent, Foreign string
		Warnings       []string
	}
	text, _ := marked(out)
	switch {
	case json.Unmarshal([]byte(text), &res) != nil:
		return nil, &sshError{Code: "remote", Detail: "unexpected answer: " + out}
	case res.Foreign != "":
		return nil, &sshError{Code: "foreign", Detail: res.Foreign}
	}
	t.Agent, t.Bound, t.Opens, t.Click = res.Agent, key, opens, click
	return res.Warnings, nil
}

// uninstall removes our wl-paste from the server, unless another computer still uses it. mine means that this
// computer is connected to the same account by another address too.
func (t Target) uninstall(ctx context.Context, id string) (mine bool, err error) {
	args := []string{"uninstall", id}
	if t.Bound != altV && okPasteKey(t.Bound, "") {
		args = append(args, "drop="+t.Bound)
	}
	out, err := t.run(ctx, t.agent(args...), call{limit: 30 * time.Second})
	var e *sshError
	if errors.As(err, &e) && (e.Exit == 127 || t.Container != "" && e.missing()) {
		return false, nil // gone already
	}
	if err != nil {
		return false, err
	}
	var res struct{ Mine bool }
	if text, _ := marked(out); json.Unmarshal([]byte(text), &res) != nil {
		return false, &sshError{Code: "remote", Detail: "unexpected answer: " + out}
	}
	return res.Mine, nil
}

// missing means that the shell on the server did not find our program, e.g. because a container was recreated.
func (e *sshError) missing() bool { return e.Code == "remote" && (e.Exit == 126 || e.Exit == 127) }
