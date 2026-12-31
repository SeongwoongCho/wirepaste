package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/SeongwoongCho/wirepaste/wire"
)

// Links and files that the user clicks on the server open here, if the user has turned that on. The server is not
// trusted with it: any program there can ask. So this side decides what is opened, and as what. A web page goes to the
// browser. A file is fetched, and its content decides how it is called here: a script arrives as a .txt and is shown,
// not run.

var openHere atomic.Bool // the setting

const (
	maxOpen   = 100 << 20
	fetchTime = 10 * time.Minute
	keepOpen  = 24 * time.Hour // how long the copies stay on this computer
)

func openedDir() string { return filepath.Join(appDir(), "opened") }

// opens answers a request from the server at once and does the work afterwards.
func (l *Link) opens(ctx context.Context, encoded string) (answer string) {
	data, err := base64.StdEncoding.DecodeString(encoded)
	target := string(data)
	switch {
	case !openHere.Load():
		return "off"
	case err != nil:
		return "address"
	}
	name, file := path.Base(target), strings.HasPrefix(target, "/")
	if !file {
		var refused string
		if target, name, refused = webAddress(target); refused != "" {
			return refused
		}
	}
	if !clicks.begin(time.Now()) {
		return "often"
	}
	l.opening.Add(1)
	go func() {
		defer l.opening.Done()
		defer clicks.end()
		var err error
		if file {
			err = l.openFile(ctx, target)
		} else {
			err = openOutside(target)
		}
		if ctx.Err() == nil {
			l.hasOpened(name, err)
		}
	}()
	return "ok"
}

// unopened is shown in the window until something else has been opened.
type unopened struct {
	*sshError
	Name string `json:"name"`
}

func (l *Link) hasOpened(name string, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err == nil {
		l.opened++
		l.unopened = nil
		log.Printf("opened %q for %s", name, l.target.name())
		return
	}
	var e *sshError
	if !errors.As(err, &e) {
		e = &sshError{Code: "local", Detail: err.Error()}
	}
	l.unopened = &unopened{e, name}
	log.Printf("did not open %q for %s: %v", name, l.target.name(), e)
}

// throttle keeps a program on the server from filling this computer with windows.
type throttle struct {
	mu      sync.Mutex
	recent  []time.Time
	running int
}

var clicks throttle

func (c *throttle) begin(now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.recent = slices.DeleteFunc(c.recent, func(t time.Time) bool { return now.Sub(t) >= time.Minute })
	if len(c.recent) >= 10 || c.running >= 3 {
		return false
	}
	c.recent = append(c.recent, now)
	c.running++
	return true
}

func (c *throttle) end() {
	c.mu.Lock()
	c.running--
	c.mu.Unlock()
}

// ---- web pages ----

var (
	okWebHost   = regexp.MustCompile(`^[a-z0-9_]([a-z0-9_.-]*[a-z0-9_])?$`)
	numericHost = regexp.MustCompile(`(^|\.)([0-9]+|0x[0-9a-f]*)$`) // browsers read 127.1 and 0x7f000001 as addresses
)

// webAddress returns an address that is safe to hand over to the system, and its host. Only plain web pages pass. An
// address of the server itself would show something else here, or reach a program that listens on this computer.
func webAddress(s string) (address, host, refused string) {
	u, err := url.Parse(s)
	if err != nil || len(s) > 8<<10 || u.User != nil || u.Scheme != "http" && u.Scheme != "https" {
		return "", "", "address"
	}
	host = strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	// A login that ends at the server itself cannot end here. Programs offer another way when no browser opens.
	back, err := url.Parse(u.Query().Get("redirect_uri"))
	switch {
	case itself(host), err == nil && itself(strings.ToLower(back.Hostname())):
		return "", "", "local"
	case net.ParseIP(host) == nil && (!okWebHost.MatchString(host) || numericHost.MatchString(host)):
		return "", "", "address"
	}
	var clean strings.Builder
	clean.WriteString(u.Scheme) // in small letters
	for _, b := range []byte(s[len(u.Scheme):]) {
		if b > ' ' && b < 0x7f && !strings.ContainsRune("\"<>\\^`{|}", rune(b)) {
			clean.WriteByte(b)
		} else {
			fmt.Fprintf(&clean, "%%%02X", b)
		}
	}
	return clean.String(), host, ""
}

func itself(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || strings.HasSuffix(host, ".localhost") || ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}

// ---- files ----

func (l *Link) openFile(ctx context.Context, file string) error {
	forgetOpened(keepOpen)
	dir := filepath.Join(openedDir(), random(4))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTime)
	defer cancel()
	name, err := l.get().fetch(ctx, file, dir)
	if err == nil {
		err = openOutside(filepath.Join(dir, name))
	}
	if err != nil {
		os.RemoveAll(dir)
	}
	return err
}

// forgetOpened deletes the copies that are older than this.
func forgetOpened(age time.Duration) {
	entries, _ := os.ReadDir(openedDir())
	for _, e := range entries {
		if st, err := e.Info(); err == nil && time.Since(st.ModTime()) > age {
			os.RemoveAll(filepath.Join(openedDir(), e.Name()))
		}
	}
}

// fetch copies a file from the server into dir and returns its name there.
func (t Target) fetch(ctx context.Context, file, dir string) (name string, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := t.command(ctx, nil, t.agent("read", base64.RawURLEncoding.EncodeToString([]byte(file))))
	stderr := &capped{}
	cmd.Stderr = stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", explain(ctx, err, "")
	}
	name, err = receive(out, file, dir)
	if err != nil && !errors.Is(err, errCutOff) { // the rest is of no use
		cancel()
		cmd.Wait()
		return "", err
	}
	if ended := cmd.Wait(); ended != nil && err != nil {
		return "", explain(ctx, ended, stderr.String())
	} else if err != nil {
		return "", &sshError{Code: "remote", Detail: err.Error()}
	}
	return name, nil
}

var errCutOff = errors.New("the file did not arrive completely")

// receive reads what "read" in agent/open.go sends.
func receive(from io.Reader, file, dir string) (name string, err error) {
	in := bufio.NewReaderSize(from, 64<<10)
	var head struct{ Size int64 }
	for found := false; !found; { // after the greeting of the shell
		line, err := in.ReadSlice('\n')
		if err != nil && err != bufio.ErrBufferFull {
			return "", errCutOff
		}
		text, ok := bytes.CutPrefix(line, []byte(wire.Mark))
		found = ok && json.Unmarshal(text, &head) == nil
	}
	if head.Size < 0 || head.Size > maxOpen {
		return "", &sshError{Code: "openbig"}
	}
	start, _ := in.Peek(int(min(head.Size, 8000)))
	name, ok := nameHere(file, start)
	if !ok {
		return "", &sshError{Code: "openkind"}
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	n, err := io.Copy(f, io.LimitReader(in, head.Size))
	if err = errors.Join(err, f.Close()); err != nil {
		return "", err
	}
	if n < head.Size {
		return "", errCutOff
	}
	return name, os.Chmod(f.Name(), 0o400) // what somebody writes into the copy would not reach the server
}

// openable is what opens as what it is, by content. Anything else without a zero byte is shown as text.
var openable = map[string][]string{
	"image/png": {".png"}, "image/jpeg": {".jpg", ".jpeg"}, "image/gif": {".gif"}, "image/webp": {".webp"},
	"application/pdf": {".pdf"},
}

// nameHere makes a name for the copy. The system goes by the end of it, so that always fits the content.
func nameHere(file string, start []byte) (name string, ok bool) {
	ends := openable[http.DetectContentType(start)]
	if ends == nil {
		if bytes.IndexByte(start, 0) >= 0 {
			return "", false
		}
		ends = []string{".txt"}
	}
	name = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) || r == unicode.ReplacementChar || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_' // also the characters that turn the direction of writing around
		}
		return r
	}, path.Base(file))
	end := path.Ext(name)
	if name = strings.TrimSuffix(name, end); !slices.Contains(ends, strings.ToLower(end)) {
		name, end = name+end, ends[0]
	}
	if long := []rune(name); len(long) > 80 {
		name = string(long[:80])
	}
	if first, _, _ := strings.Cut(name, "."); deviceName.MatchString(first) {
		name = "_" + name
	}
	return name + end, true
}

var deviceName = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9¹²³]|lpt[0-9¹²³]|conin\$|conout\$)?\s*$`) // on Windows
