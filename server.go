package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed ui.html
var page string

//go:embed look.css
var look string // of both pages

type config struct {
	Computer string   `json:"computer"` // a random name for this computer, see Link.id
	Targets  []Target `json:"targets"`
	KeyHosts []Target `json:"keyHosts,omitempty"` // servers that hold this app's own key, or may hold it
	Settings settings `json:"settings"`
}

type app struct {
	addr  string
	token string

	looked atomic.Int64 // when a page has last asked for the state

	work sync.Mutex // held while something changes on a server, so that Uninstall finds everything

	mu       sync.Mutex
	gone     bool // uninstalled: nothing may be written any more
	computer string
	links    []*Link
	keyHosts []Target
	settings settings
	codes    map[string]time.Time // one-time codes that let a browser window in
	pending  map[string]string    // fingerprints on display, and the known_hosts lines they stand for
	problem  string               // the settings could not be saved
}

type instance struct{ Addr, Token string }

func instanceFile() string { return filepath.Join(appDir(), "instance.json") }
func configFile() string   { return filepath.Join(appDir(), "config.json") }

func random(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// opened is the answer to "window".
type opened struct {
	URL   string `json:"url"`   // for a browser
	Shown bool   `json:"shown"` // the app has a window of its own, and it is open now
}

// askRunning talks to the copy of this program that is already running, if any.
func askRunning(action string) (out opened, err error) {
	data, err := os.ReadFile(instanceFile())
	if err != nil {
		return out, err
	}
	var in instance
	if err := json.Unmarshal(data, &in); err != nil {
		return out, err
	}
	req, err := http.NewRequest("POST", "http://"+in.Addr+"/api/"+action, strings.NewReader("{}"))
	if err != nil {
		return out, err
	}
	req.Header.Set("X-Token", in.Token)
	client := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil}}
	res, err := client.Do(req)
	if err != nil {
		return out, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&out) != nil {
		return out, errors.New(res.Status)
	}
	// After a crash another program may listen at the old address.
	if action == "window" && !strings.HasPrefix(out.URL, "http://"+in.Addr+"/?code=") {
		return out, errors.New("something else answered")
	}
	return out, nil
}

// serve runs the app. With replace it takes over from a copy that is still running, for example in a desktop
// session that has ended.
func serve(replace bool) error {
	if err := os.MkdirAll(appDir(), 0o700); err != nil {
		return err
	}
	for i := 0; !lock(filepath.Join(appDir(), "lock")); i++ {
		if !replace || i == 40 {
			return nil // it is running already
		}
		if i == 0 {
			askRunning("quit")
		}
		time.Sleep(250 * time.Millisecond)
	}
	openLog()
	log.Println("wirepaste", version)
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	a := &app{addr: l.Addr().String(), token: random(16), codes: map[string]time.Time{}, pending: map[string]string{}}
	var c config
	if data, err := os.ReadFile(configFile()); err == nil {
		if err := json.Unmarshal(data, &c); err != nil {
			log.Println("config:", err)
			os.Rename(configFile(), configFile()+".damaged")
			c = config{} // not the half that could be read
		}
	}
	if a.computer = c.Computer; len(a.computer) != 8 {
		a.computer = random(4)
	}
	if !slices.Contains(languages, c.Settings.Language) {
		c.Settings.Language = ""
	}
	if !slices.Contains(openClicks, c.Settings.OpenClick) {
		c.Settings.OpenClick = ""
	}
	a.keyHosts, a.settings = c.KeyHosts, c.Settings
	chosenKey.Store(c.Settings.PasteKey)
	openHere.Store(c.Settings.Open)
	chosenClick.Store(c.Settings.OpenClick)
	startDesktop(a)
	a.mu.Lock() // nothing is saved before the list is complete
	for _, t := range c.Targets {
		if t.valid() && len(t.ID) == 8 {
			a.links = append(a.links, startLink(a.computer, t, nil, a.save, a.showFiles))
		}
	}
	a.mu.Unlock()
	time.AfterFunc(30*time.Second, func() { // what brought this version here is not needed any more
		a.work.Lock()
		defer a.work.Unlock()
		os.RemoveAll(updateDir())
		forgetOpened(keepOpen)
	})
	data, _ := json.Marshal(instance{a.addr, a.token})
	if err := writeFile(instanceFile(), data, 0o600); err != nil {
		return err
	}
	return (&http.Server{Handler: a, ReadHeaderTimeout: 5 * time.Second}).Serve(l)
}

func (a *app) windowURL() string {
	code := random(16)
	a.mu.Lock()
	a.codes[code] = time.Now().Add(time.Minute)
	a.mu.Unlock()
	return "http://" + a.addr + "/?code=" + code
}

// redeem turns a one-time code into the token that every call needs.
func (a *app) redeem(code string, r *http.Request) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	expires, ok := a.codes[code]
	if !ok || !sameUser(r.RemoteAddr, a.addr) { // another user cannot use up the code either
		return ""
	}
	delete(a.codes, code)
	if time.Now().After(expires) {
		return ""
	}
	return a.token
}

// save writes the settings and starts the app at login only while there is something to connect to.
func (a *app) save() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.gone {
		return
	}
	c := config{Computer: a.computer, Targets: []Target{}, KeyHosts: a.keyHosts, Settings: a.settings}
	for _, l := range a.links {
		c.Targets = append(c.Targets, l.get())
	}
	data, _ := json.MarshalIndent(c, "", "  ")
	err := writeFile(configFile(), data, 0o600)
	if len(c.Targets) > 0 {
		err = errors.Join(err, setAutostart(installedExe()))
	} else {
		removeAutostart()
	}
	if a.problem = ""; err != nil {
		log.Println("save:", err)
		a.problem = err.Error()
	}
}

func (a *app) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Host != a.addr { // DNS rebinding
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	html := map[string]string{"/": page, "/files": filesPage}[r.URL.Path]
	if html != "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; img-src data:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		a.mu.Lock()
		language := a.settings.Language
		a.mu.Unlock()
		strings.NewReplacer("{{LOOK}}", look, "{{LANGUAGE}}", language, "{{TOKEN}}", a.redeem(r.URL.Query().Get("code"), r)).WriteString(w, html)
		return
	}
	action, ok := strings.CutPrefix(r.URL.Path, "/api/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method != "POST" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Token")), []byte(a.token)) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var req request
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if action == "list" {
		a.list(w, r, req)
		return
	}
	res, err := a.do(action, req)
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(asError(action, err))
		return
	}
	json.NewEncoder(w).Encode(res)
}

func asError(action string, err error) *sshError {
	var e *sshError
	if !errors.As(err, &e) {
		e = &sshError{Code: "local", Detail: err.Error()}
	}
	log.Println(action, e)
	return e
}

type request struct {
	Address string `json:"address"` // probe, login: what the user typed
	Trust   string `json:"trust"`   // probe: the fingerprint the user approved
	Target  Target `json:"target"`  // add: what probe returned
	Secret  string `json:"secret"`  // login: password, or the passphrase of the user's key
	Unlock  bool   `json:"unlock"`  // login: Secret is the passphrase
	Replace bool   `json:"replace"` // add: move another tool's wl-paste aside
	Refused bool   `json:"refused"` // add: probe found that docker does not talk to this user
	Codex   bool   `json:"codex"`   // add: set up Codex although the server has a desktop of its own
	ID      string `json:"id"`      // check, retry, remove, files
	Path    string `json:"path"`    // files: on the server

	Settings settings `json:"settings"` // settings
}

type object = map[string]any

func (a *app) do(action string, req request) (any, error) {
	ctx := context.Background()
	t := req.Target
	var update []byte
	if action == "update" { // this can take a while, and must not keep anything else waiting
		var err error
		if update, err = newest(ctx); err != nil {
			return nil, err
		}
	}
	switch action {
	case "login", "add", "remove", "uninstall", "update":
		a.work.Lock()
		defer a.work.Unlock()
		a.mu.Lock()
		gone := a.gone
		a.mu.Unlock()
		if gone {
			return nil, &sshError{Code: "gone"}
		}
	}
	switch action {
	case "state":
		if a.looked.Swap(time.Now().UnixNano()) == 0 {
			log.Println("the page is open")
		}
		return a.state(), nil
	case "window":
		url := a.windowURL()
		return opened{url, showWindow(url)}, nil
	case "settings":
		return object{}, a.change(req.Settings)
	case "latest":
		r, err := latest(ctx)
		return object{"version": r.Version, "newer": newer(r.Version, version), "comparable": numbers(version) != nil}, err
	case "update":
		return object{}, startUpdate(update)
	case "probe":
		t, problem := parseAddress(req.Address)
		if problem != "" {
			return nil, &sshError{Code: "input", Detail: problem}
		}
		return a.probe(ctx, t, req.Trust)
	case "login":
		t, problem := parseAddress(req.Address)
		if problem != "" {
			return nil, &sshError{Code: "input", Detail: problem}
		}
		return object{}, t.login(ctx, req.Secret, req.Unlock, func() { a.rememberKey(t) })
	case "add":
		if !t.valid() {
			return nil, &sshError{Code: "input", Detail: t.Host}
		}
		return object{}, a.add(ctx, t, req.Replace, req.Refused, req.Codex)
	case "check":
		if l := a.link(req.ID); l != nil {
			text, err := l.check(ctx)
			return json.RawMessage(text), err
		}
	case "retry":
		if l := a.link(req.ID); l != nil {
			l.reconnect()
		}
		return object{}, nil
	case "remove":
		return object{"left": a.remove(ctx, req.ID)}, nil
	case "browse", "open", "save", "progress":
		return a.files(action, req)
	case "quit":
		go a.quit()
		return object{}, nil
	case "uninstall":
		left := a.uninstall(ctx)
		return object{"left": left}, nil
	}
	return nil, &sshError{Code: "input", Detail: action}
}

// change takes over what the user has set. Servers that have to learn something new are connected again.
func (a *app) change(s settings) error {
	if s.PasteKey != "" && !okPasteKey(s.PasteKey, runtime.GOOS) {
		return &sshError{Code: "key", Detail: s.PasteKey}
	}
	if !slices.Contains(languages, s.Language) || !slices.Contains(openClicks, s.OpenClick) {
		return &sshError{Code: "input", Detail: s.Language + " " + s.OpenClick}
	}
	key, open, click := serverKey(), openHere.Load(), openClick()
	a.mu.Lock()
	a.settings = s
	chosenKey.Store(s.PasteKey)
	openHere.Store(s.Open)
	chosenClick.Store(s.OpenClick)
	links := append([]*Link{}, a.links...)
	a.mu.Unlock()
	a.save()
	desktopChanged()
	for _, l := range links {
		if serverKey() != key || s.Open != open || s.Open && s.OpenClick != click {
			l.reconnect()
		}
	}
	return nil
}

func (a *app) connected() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.ContainsFunc(a.links, (*Link).connected)
}

func (a *app) link(id string) *Link {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, l := range a.links {
		if l.get().ID == id {
			return l
		}
	}
	return nil
}

func (a *app) state() object {
	a.mu.Lock()
	links, problem, s := append([]*Link{}, a.links...), a.problem, a.settings
	a.mu.Unlock()
	targets := []object{}
	for _, l := range links {
		l.mu.Lock()
		o := object{"id": l.target.ID, "server": Target{Host: l.target.Host, Port: l.target.Port}.name(),
			"container": l.target.Container, "state": l.state, "sent": l.sent, "opened": l.opened, "peers": l.peers, "warnings": l.warnings, "target": l.target, "address": l.target.address()}
		if l.err != nil {
			o["error"] = l.err
		}
		if l.unopened != nil {
			o["unopened"] = l.unopened
		}
		if !l.last.IsZero() {
			o["last"] = l.last.UnixMilli()
		}
		l.mu.Unlock()
		targets = append(targets, o)
	}
	return object{"targets": targets, "hosts": sshHosts(), "key": pasteKey(), "settings": s, "os": runtime.GOOS,
		"version": version, "missing": clipboardProblem(), "problem": problem}
}

func (a *app) probe(ctx context.Context, t Target, approved string) (any, error) {
	if approved != "" {
		a.mu.Lock()
		line := a.pending[t.endpoint()+approved]
		delete(a.pending, t.endpoint()+approved)
		a.mu.Unlock()
		if line == "" {
			return nil, &sshError{Code: "input", Detail: approved}
		}
		if err := t.trust(line); err != nil {
			return nil, err
		}
	}
	engine, list, err := t.probe(ctx, a.mayHaveKey(t))
	var e *sshError
	if errors.As(err, &e) {
		switch e.Code {
		case "hostkey":
			fingerprint, line := t.hostKey(ctx)
			if fingerprint == approved { // approved, and still refused: this is about another host
				fingerprint = ""
			}
			e.Fingerprint = fingerprint
			a.mu.Lock()
			a.pending[t.endpoint()+fingerprint] = line
			a.mu.Unlock()
		case "auth":
			v := t.effective()
			if e.Jump = proxied(v); e.Jump {
				e.Password = false
			} else {
				e.LockedKey = t.lockedKey(v)
			}
			if key, err := makeOwnKey(); err == nil {
				a.rememberKey(t) // the user may run the line and never come back here
				e.Line = fmt.Sprintf(lineByHand, key)
			}
		}
		return nil, e
	}
	if t.OwnKey {
		a.rememberKey(t)
	}
	return object{"target": t, "engine": engine, "containers": list, "refused": engine == "refused"}, nil
}

func (a *app) mayHaveKey(t Target) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, k := range a.keyHosts {
		if k.sameServer(t) {
			return true
		}
	}
	return false
}

func (a *app) rememberKey(t Target) {
	a.mu.Lock()
	known := false
	for _, k := range a.keyHosts {
		known = known || k.sameServer(t)
	}
	if !known {
		a.keyHosts = append(a.keyHosts, Target{Host: t.Host, Port: t.Port, Jump: t.Jump, Key: t.Key, OwnKey: true})
	}
	a.mu.Unlock()
	a.save()
}

func (a *app) add(ctx context.Context, t Target, replace, refused, codex bool) error {
	var how []string
	if replace {
		how = append(how, "replace")
	}
	if codex {
		how = append(how, "codex")
	}
	warnings, err := t.install(ctx, how...)
	if err != nil {
		return err
	}
	if refused {
		warnings = append(warnings, "docker")
	}
	a.mu.Lock()
	var old []*Link
	kept := a.links[:0:0]
	for _, l := range a.links {
		if l.get().samePlace(t) {
			old = append(old, l)
			continue
		}
		kept = append(kept, l)
	}
	a.links = kept
	a.mu.Unlock()
	for _, l := range old {
		l.stop()
	}
	t.ID = random(4)
	l := startLink(a.computer, t, warnings, a.save, a.showFiles)
	a.mu.Lock()
	a.links = append(a.links, l)
	a.mu.Unlock()
	a.save()
	return nil
}

// leftover tells the user what to delete by hand on a server that could not be reached.
type leftover struct {
	Server string `json:"server"`
	File   string `json:"file,omitempty"`
	Key    string `json:"key,omitempty"` // the end of the app's public key
	target Target
}

// remove disconnects a target and cleans up on the server.
func (a *app) remove(ctx context.Context, id string) (left []leftover) {
	left = []leftover{}
	gone := a.link(id)
	if gone == nil {
		return left
	}
	gone.stop()
	t := gone.get()
	a.mu.Lock()
	kept, lastHere := a.links[:0:0], true
	for _, l := range a.links {
		if l != gone {
			kept = append(kept, l)
			lastHere = lastHere && !l.get().sameServer(t)
		}
	}
	a.links = kept
	a.mu.Unlock()
	a.save()
	what := leftover{Server: t.name(), target: t}
	if t.Agent != "" {
		mine, err := t.uninstall(ctx, gone.id)
		if err != nil {
			log.Println("uninstall", t.name(), err)
			what.File = t.Agent
		}
		lastHere = lastHere && !mine
	}
	if lastHere && !a.dropKey(ctx, t) {
		what.Key = keyEnd()
	}
	if what.File != "" || what.Key != "" {
		left = append(left, what)
	}
	return left
}

func keyEnd() string {
	key, _ := publicKey()
	return key[max(0, len(key)-12):]
}

// dropKey removes the app's key from the server if it was ever put there. A key that the server refuses is as good as
// removed.
func (a *app) dropKey(ctx context.Context, t Target) (clean bool) {
	a.mu.Lock()
	hosts := append([]Target{}, a.keyHosts...)
	a.mu.Unlock()
	clean = true
	for _, k := range hosts {
		if !k.sameServer(t) {
			continue
		}
		var e *sshError
		if err := k.dropKey(ctx); errors.As(err, &e) && e.Code == "auth" {
			log.Println("key", k.name(), "was not accepted any more")
		} else if err != nil {
			log.Println("key", k.name(), err)
			clean = false
			continue
		}
		a.mu.Lock()
		kept := a.keyHosts[:0:0]
		for _, x := range a.keyHosts {
			if !x.sameServer(t) {
				kept = append(kept, x)
			}
		}
		a.keyHosts = kept
		a.mu.Unlock()
		a.save()
	}
	return clean
}

func (a *app) quit() {
	time.Sleep(300 * time.Millisecond) // let the answer out
	a.work.Lock()                      // an installation that has begun comes to its end
	a.mu.Lock()
	links := append([]*Link{}, a.links...)
	a.mu.Unlock()
	for _, l := range links {
		l.cancel()
	}
	for _, l := range links {
		<-l.done
	}
	closeDesktop()
	os.Remove(instanceFile())
	os.Exit(0)
}

func (a *app) uninstall(ctx context.Context) []leftover {
	a.mu.Lock()
	links := append([]*Link{}, a.links...)
	a.mu.Unlock()
	left := []leftover{}
	for _, l := range links {
		left = append(left, a.remove(ctx, l.get().ID)...)
	}
	a.mu.Lock()
	hosts := append([]Target{}, a.keyHosts...)
	a.mu.Unlock()
	for _, t := range hosts { // servers whose setup was never finished, and one more try for the others
		end, listed := "", false
		if !a.dropKey(ctx, t) {
			end = keyEnd()
		}
		for i := range left {
			if left[i].Key != "" && left[i].target.sameServer(t) {
				left[i].Key, listed = end, true
			}
		}
		if end != "" && !listed {
			left = append(left, leftover{Server: t.name(), Key: end})
		}
	}
	left = slices.DeleteFunc(left, func(x leftover) bool { return x.File == "" && x.Key == "" })
	a.mu.Lock()
	a.gone = true
	a.mu.Unlock()
	os.Remove(ownKey())
	os.Remove(ownKey() + ".pub")
	removeAutostart()
	closeLog()
	for _, f := range []string{configFile(), configFile() + ".damaged", versionFile(), instanceFile(), logFile(), filepath.Join(appDir(), "lock")} {
		os.Remove(f)
	}
	os.RemoveAll(updateDir())
	os.RemoveAll(openedDir())
	removeApp()
	go func() {
		time.Sleep(500 * time.Millisecond)
		leave(len(left) > 0)
		os.Exit(0)
	}()
	return left
}
