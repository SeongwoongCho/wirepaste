package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SeongwoongCho/wirepaste/wire"
)

// Link keeps one target connected and answers its questions about the clipboard.
type Link struct {
	id     string // names this connection on the server: <computer>-<target>
	save   func()
	cancel context.CancelFunc
	done   chan struct{}
	again  chan struct{} // the user does not want to wait for the next try

	ctx     context.Context              // ends with stop
	opening sync.WaitGroup               // links and files on their way to this computer
	show    func(dir, name string) error // opens the window with the files of the server
	channel channel                      // for folders and files
	ahead   atomic.Pointer[view]         // a folder whose window is just opening

	saving          sync.Mutex // one file at a time
	saved, saveSize atomic.Int64

	mu       sync.Mutex
	target   Target
	state    string // connecting, connected, error
	err      *sshError
	warnings []string
	peers    int // other computers connected to the same account
	sent     int
	last     time.Time
	opened   int
	unopened *unopened // the last link or file, if it did not open
	since    time.Time // when the user came to this computer: login, wake-up or "Use this computer"
}

func startLink(computer string, t Target, warnings []string, save func(), show func(id, dir, name string) error) *Link {
	ctx, cancel := context.WithCancel(context.Background())
	l := &Link{id: computer + "-" + t.ID, save: save, cancel: cancel, done: make(chan struct{}), again: make(chan struct{}, 1),
		show: func(dir, name string) error { return show(t.ID, dir, name) }, ctx: ctx, target: t, state: "connecting", warnings: warnings, since: time.Now().Round(0)}
	go l.loop(ctx)
	return l
}

// stop returns when nothing of this link runs any more, so that a cleanup cannot meet a half-finished repair.
func (l *Link) stop() {
	l.cancel()
	<-l.done
}

func (l *Link) get() Target {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.target
}

func (l *Link) connected() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state == "connected"
}

func (l *Link) set(state string, err *sshError) {
	l.mu.Lock()
	changed := l.state != state
	l.state, l.err = state, err
	if state != "connected" {
		l.peers = 0
	}
	name := l.target.name()
	l.mu.Unlock()
	if changed && err != nil {
		log.Println(name, state, err)
	} else if changed {
		log.Println(name, state)
	}
	if changed {
		desktopChanged()
	}
}

// reconnect does not wait for the next try, and makes a working connection anew.
func (l *Link) reconnect() {
	select {
	case l.again <- struct{}{}:
	default:
	}
}

func (l *Link) arrived() {
	l.mu.Lock()
	l.since = time.Now().Round(0)
	l.mu.Unlock()
}

func (l *Link) loop(ctx context.Context) {
	defer close(l.done)
	defer l.channel.close()
	defer l.opening.Wait()
	for fails := 0; ; {
		begin, repaired := time.Now(), false
		connected, err := l.connect(ctx)
		if !connected && err.missing() && l.get().Container == "" {
			// Somebody deleted it on the server. Only the user may put it back. A container is different: it is
			// empty every time it is created again.
			err = &sshError{Code: "deleted"}
		}
		if ctx.Err() == nil && !connected && (err.missing() || err.Code == "old") {
			if e := l.repair(ctx); e != nil {
				err = e
			} else {
				err, repaired = &sshError{Code: "network"}, true // installed again; connect to it
			}
		}
		if ctx.Err() != nil {
			return
		}
		if err.Code == "anew" {
			fails = 0
			l.set("connecting", nil)
			continue
		}
		if connected && time.Since(begin) > time.Minute {
			fails = 0
		}
		if fails++; connected || repaired {
			l.set("connecting", err)
		} else {
			l.set("error", err)
		}
		waiting, stop := context.WithCancel(ctx)
		select {
		case <-ctx.Done():
			stop()
			return
		case <-l.again:
			fails = 0
			l.set("connecting", nil)
		case <-time.After(pause(err.Code, fails)):
		case <-newKeys(waiting, err.Code):
			fails = 0
		}
		stop()
	}
}

// pause gets longer with every failure. Logins that were refused will be refused again, and repeating them quickly
// gets an address banned, so those wait much longer.
func pause(code string, fails int) time.Duration {
	n := min(fails-1, 10)
	switch code {
	case "network":
		return min(2*time.Second<<n, 30*time.Second)
	case "auth", "hostkey", "hostchanged", "foreign", "system", "deleted":
		return min(time.Minute<<(2*n), 15*time.Minute)
	}
	return min(2*time.Second<<n, 5*time.Minute)
}

// newKeys reports when the user has loaded a key into their ssh agent after a login was refused.
func newKeys(ctx context.Context, code string) <-chan struct{} {
	loaded := make(chan struct{})
	if code != "auth" {
		return loaded
	}
	go func() {
		before := agentKeys(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			if now := agentKeys(ctx); now != before && now != "" {
				close(loaded)
				return
			}
		}
	}()
	return loaded
}

func agentKeys(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sshTool("ssh-add"), "-l")
	noWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return "" // no agent, or no keys in it
	}
	return string(out)
}

// repair installs the program on the server again: a container was recreated, or this app is newer.
func (l *Link) repair(ctx context.Context) *sshError {
	t := l.get()
	var how []string
	if t.Opens {
		how = append(how, "noopen="+l.id)
	}
	warnings, err := t.install(ctx, how...)
	if err != nil {
		var e *sshError
		if !errors.As(err, &e) {
			e = &sshError{Code: "local", Detail: err.Error()}
		}
		return e
	}
	l.mu.Lock()
	l.target, l.warnings = t, warnings
	l.mu.Unlock()
	l.save()
	return nil
}

const (
	heartbeat = 5 * time.Second
	patience  = 45 * time.Second // from starting ssh to the first word of the server
)

// connect holds one connection. The error is never nil.
func (l *Link) connect(ctx context.Context) (connected bool, _ *sshError) {
	t, whole := l.get(), ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if t.Agent == "" {
		return false, &sshError{Code: "old"}
	}
	// Round(0) here and below: only the clock on the wall also counts while the computer sleeps.
	l.mu.Lock()
	age := max(0, int(time.Now().Round(0).Sub(l.since).Seconds()))
	l.mu.Unlock()
	cmd := t.command(ctx, nil, t.agent("run", l.id, strconv.Itoa(age), "click="+t.Click), "ServerAliveInterval=5", "ServerAliveCountMax=3")
	stderr := &capped{}
	cmd.Stderr = stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return false, &sshError{Code: "local", Detail: err.Error()}
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return false, &sshError{Code: "local", Detail: err.Error()}
	}
	if err := cmd.Start(); err != nil {
		return false, explain(ctx, err, "")
	}
	tooSlow := time.AfterFunc(patience, cancel)
	defer tooSlow.Stop()

	var anew atomic.Bool // this connection ends on purpose, to make a new one
	var write sync.Mutex
	send := func(text string) error {
		write.Lock()
		defer write.Unlock()
		_, err := io.WriteString(in, text+"\n")
		return err
	}
	go func() {
		for {
			before := time.Now().Round(0)
			select {
			case <-ctx.Done():
				return
			case <-l.again: // "Use this computer"
				l.arrived()
				anew.Store(true)
				cancel()
				return
			case <-time.After(heartbeat):
			}
			if time.Now().Round(0).Sub(before) > 4*heartbeat { // the computer has slept
				l.arrived()
				anew.Store(true)
				cancel()
				return
			}
			if send("") != nil { // waits while a big image is on its way
				cancel()
				return
			}
		}
	}()

	var outcome *sshError
	lines := bufio.NewScanner(out)
	for outcome == nil && lines.Scan() {
		verb, value, _ := strings.Cut(strings.TrimSpace(lines.Text()), " ")
		n, _ := strconv.Atoi(value)
		switch {
		case verb == "READY" && !connected:
			tooSlow.Stop()
			if n < wire.AgentVersion || t.Bound != serverKey() || t.Opens != openHere.Load() || t.Opens && t.Click != openClick() { // the settings have changed
				outcome = &sshError{Code: "old"}
				break
			}
			connected = true
			l.set("connected", nil)
			l.channel.warm(l)
			defer l.channel.retire()
		case !connected: // a greeting from the shell's startup files
		case verb == "PEERS":
			l.mu.Lock()
			l.peers = n
			l.mu.Unlock()
		case verb == "TYPES":
			mime, err := clipboardType()
			if err != nil {
				log.Println("clipboard:", err)
			}
			if err != nil || mime == "" {
				mime = "none"
			}
			send(value + " " + mime)
		case verb == "OPEN":
			id, target, _ := strings.Cut(value, " ")
			send(id + " " + l.opens(whole, target)) // a file may still be on its way when this connection ends
		case verb == "GET", verb == "PNG":
			image, err := clipboardImage()
			if err == nil && len(image) > 0 && verb == "PNG" {
				image, err = asPNG(image)
			}
			if err != nil {
				log.Println("clipboard:", err)
			}
			if err != nil || len(image) == 0 {
				send(value + " none")
			} else if send(value+" "+base64.StdEncoding.EncodeToString(image)) == nil {
				l.mu.Lock()
				l.sent++
				l.last = time.Now()
				l.mu.Unlock()
				log.Printf("sent an image of %d bytes to %s", len(image), t.name())
			}
		}
	}
	if err := lines.Err(); outcome == nil && err != nil {
		outcome = &sshError{Code: "remote", Detail: err.Error()}
	}
	if outcome != nil {
		cancel()
	}
	in.Close()
	defer time.AfterFunc(2*heartbeat, cancel).Stop() // the server may close one end and keep the other
	err = cmd.Wait()
	switch {
	case anew.Load():
		return connected, &sshError{Code: "anew"}
	case outcome != nil:
		return connected, outcome
	case err == nil:
		return connected, &sshError{Code: "network", Detail: "the server closed the connection"}
	}
	return connected, explain(ctx, err, stderr.String())
}

// check looks at the server the way a terminal does and fetches the clipboard once.
func (l *Link) check(ctx context.Context) (string, error) {
	t := l.get()
	out, err := t.run(ctx, t.agent("check", l.id), call{})
	if err != nil {
		return "", err
	}
	text, ok := marked(out)
	if !ok {
		return "", &sshError{Code: "remote", Detail: fmt.Sprintf("unexpected answer: %s", bytes.TrimSpace([]byte(out)))}
	}
	return text, nil
}
