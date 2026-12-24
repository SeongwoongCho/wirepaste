package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// ownKey is the key that this app makes for itself when the user logs in with a password or a passphrase.
// It lives in the app's own folder, so it can never be mistaken for a key of the user.
func ownKey() string { return filepath.Join(appDir(), "wirepaste_ed25519") }

// effective is what ssh makes of the target after reading the user's config (ssh -G).
func (t Target) effective() map[string][]string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sshTool("ssh"), append([]string{"-G"}, t.sshArgs("")...)...)
	noWindow(cmd)
	out, _ := cmd.Output()
	v := map[string][]string{}
	for _, line := range strings.Split(string(out), "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		v[key] = append(v[key], value)
	}
	return v
}

func first(list []string) string {
	if len(list) == 0 {
		return ""
	}
	return list[0]
}

// proxied means that another program or server stands between ssh and the target. It would ask through the same
// askpass, and it would count every refused question as a failed login. So nobody types a secret there.
func proxied(effective map[string][]string) bool {
	return first(effective["proxyjump"]) != "" || first(effective["proxycommand"]) != ""
}

func expandHome(p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		return filepath.Join(homeDir(), rest)
	}
	return p
}

// ---- host keys ----

// hostKey learns the key of a server that ssh does not know yet, without offering any login to it.
func (t Target) hostKey(ctx context.Context) (fingerprint, lines string) {
	dir, err := os.MkdirTemp(appDir(), "known-")
	if err != nil {
		return "", ""
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "known_hosts")
	t.run(ctx, "true", call{limit: 30 * time.Second, opts: []string{
		`UserKnownHostsFile="` + filepath.ToSlash(file) + `"`, "StrictHostKeyChecking=accept-new", "UpdateHostKeys=no",
		"PubkeyAuthentication=no", "PasswordAuthentication=no", "KbdInteractiveAuthentication=no",
		"GSSAPIAuthentication=no", "HostbasedAuthentication=no"}})
	data, _ := os.ReadFile(file)
	for _, line := range strings.Split(string(data), "\n") {
		if f := strings.Fields(line); len(f) >= 3 { // name, type, key
			if key, err := base64.StdEncoding.DecodeString(f[2]); err == nil {
				sum := sha256.Sum256(key)
				return f[1] + " SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:]), strings.TrimSpace(line)
			}
		}
	}
	return "", ""
}

// trust writes exactly the key that the user has seen and approved.
func (t Target) trust(line string) error {
	file := knownHosts(first(t.effective()["userknownhostsfile"]), homeDir())
	if !filepath.IsAbs(file) {
		return &sshError{Code: "hostkey"} // the window sends the user to a terminal
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	old, _ := os.ReadFile(file)
	if len(old) > 0 && old[len(old)-1] != '\n' {
		line = "\n" + line
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(line + "\n")
	if e := f.Close(); err == nil {
		err = e
	}
	return err
}

// knownHosts takes the file to write to from the list that ssh -G prints. ssh separates the names with spaces and does
// not quote them, although a home folder like C:\Users\Kim Lee has a space of its own. So it only knows the usual two
// files and a single one without spaces, and returns "" for everything else.
func knownHosts(list, home string) string {
	slashes := func(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, `\`, "/"), "//", "/") }
	home = slashes(home)
	list = strings.ReplaceAll(slashes(list), "~/", home+"/")
	usual := home + "/.ssh/known_hosts"
	if list == "" || strings.EqualFold(list, usual+" "+usual+"2") {
		return usual
	}
	rest := list
	if len(list) > len(home) && strings.EqualFold(list[:len(home)], home) {
		rest = list[len(home):]
	}
	if strings.Contains(rest, " ") || rest == os.DevNull {
		return ""
	}
	return list
}

// ---- password or passphrase, once ----

// lockedKey finds a key that ssh would use here if it knew the passphrase.
func (t Target) lockedKey(effective map[string][]string) string {
	for _, p := range effective["identityfile"] {
		p = expandHome(p)
		if !exists(p) {
			continue
		}
		cmd := exec.Command(sshTool("ssh-keygen"), "-y", "-P", "", "-f", p)
		noWindow(cmd)
		if out, err := cmd.CombinedOutput(); err != nil && strings.Contains(string(out), "passphrase") {
			return p
		}
	}
	return ""
}

const (
	addKeyScript = `umask 077; k=$(cat); d="${HOME:?}/.ssh"; f="$d/authorized_keys"; [ -n "$k" ] || exit 1; mkdir -p "$d" && touch "$f" || exit 1; ` +
		`grep -qF "$k" "$f" && exit 0; { [ -z "$(tail -c 1 "$f")" ] || echo; echo "restrict $k wirepaste"; } >> "$f"; grep -qF "$k" "$f"`

	// Works on a copy, so that a full disk or a missing tool can never damage the file that lets people log in. It only
	// takes out lines that start with our key, and reports a failure if the key is still somewhere after that.
	dropKeyScript = `umask 077; k=$(cat); f=$(readlink -f "${HOME:?}/.ssh/authorized_keys"); [ -n "$k" ] && [ -f "$f" ] || exit 1; ` +
		`grep -qF "$k" "$f"; case $? in 0) ;; 1) exit 0 ;; *) exit 1 ;; esac; s=$(cksum < "$f"); ` +
		`n=$(mktemp "$f.XXXXXX") && cp -p "$f" "$n" || exit 1; grep -v "^restrict $k" "$f" > "$n"; ` +
		`if [ $? -le 1 ] && [ "$s" = "$(cksum < "$f")" ]; then mv -f "$n" "$f"; else rm -f "$n"; exit 1; fi; ! grep -qF "$k" "$f"`

	// For people who would rather not type a password into the window. It starts with a line break, because the last
	// line of the file may not have one.
	lineByHand = `mkdir -p -m 700 ~/.ssh && printf '\n%%s\n' 'restrict %s wirepaste' >> ~/.ssh/authorized_keys && chmod 600 ~/.ssh/authorized_keys`
)

// publicKey returns the type and the key, without the comment that people may edit on the server.
func publicKey() (string, error) {
	data, err := os.ReadFile(ownKey() + ".pub")
	if err != nil {
		return "", err
	}
	f := strings.Fields(string(data))
	if len(f) < 2 {
		return "", fmt.Errorf("%s.pub is damaged", ownKey())
	}
	return f[0] + " " + f[1], nil
}

func makeOwnKey() (public string, err error) {
	if !exists(ownKey()) {
		if err := os.MkdirAll(appDir(), 0o700); err != nil {
			return "", err
		}
		cmd := exec.Command(sshTool("ssh-keygen"), "-q", "-t", "ed25519", "-N", "", "-C", "wirepaste", "-f", ownKey())
		noWindow(cmd)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", &sshError{Code: "local", Detail: "ssh-keygen: " + err.Error() + " " + string(out)}
		}
	}
	return publicKey()
}

// login uses the password, or the passphrase of the user's key, once to register a key made for this app. ssh asks for
// it through SSH_ASKPASS, which is this same program (see askpass). It is never stored.
// Once registered has been called, the server may hold the key, whatever happens next.
func (t *Target) login(ctx context.Context, secret string, passphrase bool, registered func()) error {
	key, err := makeOwnKey()
	if err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	v := t.effective()
	if first(v["hostname"]) == "" { // without it no question from ssh can be judged
		return &sshError{Code: "local", Detail: "ssh -G gave no answer"}
	}
	if proxied(v) {
		return &sshError{Code: "input", Detail: t.Host}
	}
	names := []string{first(v["user"]) + "@" + first(v["hostname"])}
	if alias := first(v["hostkeyalias"]); alias != "" {
		names = append(names, first(v["user"])+"@"+alias)
	}
	// The path is relative, because ssh for Windows cannot start a program below a folder whose name has letters like é or 한.
	env := []string{"SSH_ASKPASS=." + string(filepath.Separator) + filepath.Base(self), "SSH_ASKPASS_REQUIRE=force", "WIREPASTE_ASKPASS=1", "WIREPASTE_SECRET=" + secret,
		"WIREPASTE_FOR=" + strings.Join(names, "\n")}
	if os.Getenv("DISPLAY") == "" {
		env = append(env, "DISPLAY=:0") // ssh before 8.4 only uses askpass with a DISPLAY
	}
	// One or the other: the server must never see a passphrase.
	opts := []string{"BatchMode=no", "NumberOfPasswordPrompts=1", "PubkeyAuthentication=no", "PreferredAuthentications=password,keyboard-interactive"}
	if passphrase {
		locked := t.lockedKey(v)
		if locked == "" {
			return &sshError{Code: "auth"}
		}
		env = append(env, "WIREPASTE_KEY="+locked)
		opts = []string{"BatchMode=no", "NumberOfPasswordPrompts=1", "PasswordAuthentication=no", "KbdInteractiveAuthentication=no", "PreferredAuthentications=publickey"}
	}
	plain := *t
	plain.OwnKey = false
	_, err = plain.run(ctx, sh(addKeyScript), call{env: env, dir: filepath.Dir(self), stdin: strings.NewReader(key), opts: opts})
	var e *sshError
	if errors.As(err, &e) && (e.Code == "auth" || e.Code == "hostkey" || e.Code == "hostchanged") {
		return err // never got in
	}
	registered()
	if err != nil {
		return err
	}
	own := *t
	own.OwnKey = true
	if _, err := own.run(ctx, "true", call{}); err != nil {
		return err
	}
	t.OwnKey = true
	return nil
}

// askpass decides whether a question from ssh gets the secret. A passphrase only answers for its own key, and that
// stays on this computer. A password only goes to the server that the user is looking at.
func askpass(prompt string, env func(string) string) (answer string, ok bool) {
	secret := env("WIREPASTE_SECRET")
	p := strings.ToLower(strings.TrimSpace(prompt))
	if key := env("WIREPASTE_KEY"); key != "" {
		return answerIf(strings.HasPrefix(p, "enter passphrase for ") && strings.Contains(p, strings.ToLower(filepath.Base(key))+"'"), secret)
	}
	for _, name := range strings.Split(strings.ToLower(env("WIREPASTE_FOR")), "\n") {
		at := strings.LastIndex(name, "@")
		if at < 0 {
			continue
		}
		user, host := name[:at], name[at+1:]
		if strings.HasPrefix(p, name+"'s password:") ||
			strings.HasPrefix(p, fmt.Sprintf("%.30s@%.128s's password:", user, host)) { // ssh before 9.0 cuts long names
			return secret, true
		}
		if question, ok := strings.CutPrefix(p, "("+name+") "); ok {
			return answerIf(!wantsMore(question), secret)
		}
	}
	// Older versions of ssh pass on "Password: " without saying who asks. There is no other server in between.
	return answerIf(strings.HasPrefix(p, "password") && !wantsMore(p), secret)
}

// wantsMore recognises questions that a password does not answer.
func wantsMore(question string) bool {
	for _, word := range []string{"yes/no", "passphrase", "code", "token", "otp", "one-time", "new password"} {
		if strings.Contains(question, word) {
			return true
		}
	}
	return false
}

func answerIf(ok bool, secret string) (string, bool) {
	if !ok {
		return "", false
	}
	return secret, true
}

// dropKey removes this app's key from the server.
func (t Target) dropKey(ctx context.Context) error {
	key, err := publicKey()
	if err != nil {
		return err
	}
	_, err = t.run(ctx, sh(dropKeyScript), call{stdin: strings.NewReader(key), limit: 40 * time.Second})
	return err
}
