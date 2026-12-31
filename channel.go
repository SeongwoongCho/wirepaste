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
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/SeongwoongCho/wirepaste/wire"
)

// A login takes a good part of a second, and in a container even longer. So a second connection to the server is opened
// ahead of time and brings all folders and files, several at once. It is not the one that pastes: a big file would keep
// a paste waiting. For what goes over it, see agent/files.go.
type channel struct {
	mu     sync.Mutex
	conn   *conn // nil without a connection
	closed bool
}

type conn struct {
	in     io.WriteCloser
	cancel context.CancelFunc
	over   chan struct{} // closed at the end

	write sync.Mutex

	mu      sync.Mutex
	answers map[string]*io.PipeWriter // that are on their way, by the id of the request
	lastID  int
	retired bool
	err     *sshError // how it has ended
}

// get returns the connection. It does not wait until that is up: ssh keeps the first requests until then.
func (ch *channel) get(l *Link) (c *conn, fresh bool, err error) {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ch.closed {
		return nil, true, &sshError{Code: "nolink"}
	}
	if ch.conn != nil {
		return ch.conn, false, nil
	}
	c, err = ch.start(l)
	if err == nil {
		ch.conn = c
	}
	return c, true, err
}

// warm opens the connection before somebody needs it.
func (ch *channel) warm(l *Link) {
	if openHere.Load() && l.connected() {
		ch.get(l)
	}
}

// retire lets go of the connection, which may be as dead as the one that pastes. What is on its way may still arrive.
func (ch *channel) retire() {
	ch.mu.Lock()
	c := ch.conn
	ch.conn = nil
	ch.mu.Unlock()
	if c != nil {
		c.mu.Lock()
		c.retired = true
		c.mu.Unlock()
		c.closeIdle()
	}
}

// close returns when nothing runs any more.
func (ch *channel) close() {
	ch.mu.Lock()
	ch.closed = true
	c := ch.conn
	ch.mu.Unlock()
	if c != nil {
		c.cancel()
		<-c.over
	}
}

func (ch *channel) start(l *Link) (*conn, error) {
	t := l.get()
	ctx, cancel := context.WithCancel(l.ctx)
	cmd := t.command(ctx, nil, t.agent("files"), "ServerAliveInterval=5", "ServerAliveCountMax=3")
	stderr := &capped{}
	cmd.Stderr = stderr
	in, err := cmd.StdinPipe()
	var out io.ReadCloser
	if err == nil {
		out, err = cmd.StdoutPipe()
	}
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		cancel()
		return nil, explain(l.ctx, err, "")
	}
	c := &conn{in: in, cancel: cancel, over: make(chan struct{}), answers: map[string]*io.PipeWriter{}}
	begin := time.Now()
	go func() {
		tooSlow := time.AfterFunc(patience, cancel)
		broken := c.receive(out, func() { tooSlow.Stop() })
		tooSlow.Stop()
		if broken != nil {
			cancel()
		}
		in.Close()
		defer time.AfterFunc(2*time.Second, cancel).Stop()
		e := ended(ctx, cmd, stderr)
		if broken != nil {
			e = &sshError{Code: "remote", Detail: broken.Error()}
		}
		ch.mu.Lock()
		lost := ch.conn == c
		if lost {
			ch.conn = nil
		}
		ch.mu.Unlock()
		c.end(e)
		cancel()
		if lost && time.Since(begin) > time.Minute { // not one that fails again and again
			time.AfterFunc(heartbeat, func() { ch.warm(l) })
		}
	}()
	go func() { // the server ends the connection when it hears nothing
		for {
			select {
			case <-c.over:
				return
			case <-time.After(heartbeat):
				c.send("")
			}
		}
	}()
	return c, nil
}

func ended(ctx context.Context, cmd *exec.Cmd, stderr *capped) *sshError {
	if err := cmd.Wait(); err != nil {
		return explain(ctx, err, stderr.String())
	}
	return &sshError{Code: "network", Detail: "the server closed the connection"}
}

func (c *conn) send(line string) {
	c.write.Lock()
	defer c.write.Unlock()
	io.WriteString(c.in, line+"\n") // if this fails, the other direction ends too
}

// receive hands the pieces to those who wait for them, until the connection ends. An error means that the server does
// not keep to the rules.
func (c *conn) receive(from io.Reader, begun func()) error {
	in := bufio.NewReaderSize(from, 128<<10)
	for { // after the greeting of the shell
		line, err := in.ReadSlice('\n')
		if err != nil && err != bufio.ErrBufferFull {
			return nil
		}
		if bytes.HasPrefix(line, []byte(wire.Mark)) {
			break
		}
	}
	begun()
	buf := make([]byte, 64<<10)
	for {
		line, err := in.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			return errors.New("unexpected answer")
		} else if err != nil {
			return nil
		}
		id, length, _ := bytes.Cut(bytes.TrimSpace(line), []byte(" "))
		n, err := strconv.Atoi(string(length))
		if err != nil || n < 0 || n > 1<<20 {
			return fmt.Errorf("unexpected answer: %.80q", line)
		}
		c.mu.Lock()
		to := c.answers[string(id)]
		if n == 0 {
			delete(c.answers, string(id))
		}
		c.mu.Unlock()
		if n == 0 {
			if to != nil {
				to.Close()
			}
			continue
		}
		if _, err := io.CopyBuffer(orNobody{to}, io.LimitReader(in, int64(n)), buf); err != nil {
			return nil
		}
	}
}

// orNobody takes everything, also when nobody reads it any more.
type orNobody struct{ to *io.PipeWriter }

func (o orNobody) Write(p []byte) (int, error) {
	if o.to != nil {
		o.to.Write(p)
	}
	return len(p), nil
}

func (c *conn) end(e *sshError) {
	c.mu.Lock()
	c.err = e
	answers := c.answers
	c.answers = nil
	c.mu.Unlock()
	close(c.over)
	for _, to := range answers {
		to.CloseWithError(e)
	}
}

// closeIdle ends a retired connection as soon as nothing is on its way.
func (c *conn) closeIdle() {
	c.mu.Lock()
	idle := c.retired && c.err == nil && len(c.answers) == 0
	c.mu.Unlock()
	if idle {
		c.in.Close()
		time.AfterFunc(2*time.Second, c.cancel)
	}
}

// ask hands the answer of the server to use. A connection may have died while nobody looked. So if there is no answer
// at all, it asks once more over a new one.
func (l *Link) ask(ctx context.Context, verb, path string, use func(io.Reader) error) error {
	for {
		c, fresh, err := l.channel.get(l)
		if err != nil {
			return err
		}
		if answered, err := c.ask(ctx, verb, path, use); answered || err == nil || fresh || ctx.Err() != nil {
			return err
		}
	}
}

func (c *conn) ask(ctx context.Context, verb, path string, use func(io.Reader) error) (answered bool, err error) {
	from, to := io.Pipe()
	c.mu.Lock()
	if c.err != nil {
		defer c.mu.Unlock()
		return false, c.err
	}
	c.lastID++
	id := strconv.Itoa(c.lastID)
	c.answers[id] = to
	c.mu.Unlock()
	defer c.closeIdle()
	defer func() {
		from.Close()
		c.mu.Lock()
		unfinished := c.answers[id] != nil
		delete(c.answers, id)
		c.mu.Unlock()
		if unfinished {
			c.send(id + " stop")
		}
	}()
	defer context.AfterFunc(ctx, func() { to.CloseWithError(explain(ctx, ctx.Err(), "")) })()
	c.send(id + " " + verb + " " + base64.RawURLEncoding.EncodeToString([]byte(path)))
	r := &watched{from: from}
	if err = use(r); err != nil && r.err != nil {
		err = r.err // tells more than that something is missing
	}
	return r.any, err
}

type watched struct {
	from io.Reader
	any  bool
	err  error
}

func (w *watched) Read(p []byte) (n int, err error) {
	n, err = w.from.Read(p)
	w.any = w.any || n > 0
	if err != nil && err != io.EOF {
		w.err = err
	}
	return n, err
}

// ---- folders ----

// view is a folder that is arriving. Each line of the server holds everything that is known so far.
type view struct {
	dir   string
	begun time.Time
	stop  context.CancelFunc

	mu      sync.Mutex
	last    []byte
	done    bool
	err     error
	changed chan struct{} // closed with every change
}

func (l *Link) look(dir string) *view {
	ctx, cancel := context.WithCancel(l.ctx)
	v := &view{dir: dir, begun: time.Now(), stop: cancel, changed: make(chan struct{})}
	go func() {
		defer cancel()
		err := l.ask(ctx, "list", dir, func(from io.Reader) error {
			lines := bufio.NewScanner(from)
			lines.Buffer(nil, 8<<20)
			for lines.Scan() {
				if !json.Valid(lines.Bytes()) {
					return &sshError{Code: "remote", Detail: "unexpected answer"}
				}
				v.set(bytes.Clone(lines.Bytes()), false, nil)
			}
			return lines.Err()
		})
		v.set(nil, true, err)
	}()
	return v
}

func (v *view) set(last []byte, done bool, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if last != nil {
		v.last = last
	}
	v.done, v.err = done, err
	close(v.changed)
	v.changed = make(chan struct{})
}

func (v *view) now() (last []byte, done bool, err error, changed chan struct{}) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.last, v.done, v.err, v.changed
}

// lookAhead asks for a folder while the window for it still opens.
func (l *Link) lookAhead(dir string) {
	v := l.look(dir)
	if old := l.ahead.Swap(v); old != nil {
		old.stop()
	}
	time.AfterFunc(10*time.Second, func() {
		if l.ahead.CompareAndSwap(v, nil) {
			v.stop()
		}
	})
}

func (l *Link) lookNow(dir string) *view {
	if v := l.ahead.Load(); v != nil && v.dir == dir && l.ahead.CompareAndSwap(v, nil) {
		return v
	}
	return l.look(dir)
}
