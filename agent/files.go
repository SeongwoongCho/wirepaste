//go:build linux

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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/SeongwoongCho/wirepaste/wire"
)

// The app keeps a second connection open to "files", so that no click has to wait for a login. A line asks for something:
//
//	<id> list <folder>  the folder: a line of JSON, and more of them while more becomes known
//	<id> open <file>    the file, or only its start if it does not open directly on the user's computer
//	<id> save <file>    the file, or only its start if it is so big that it needs a connection of its own
//	<id> hover <place>  what an Alt+click there would open, see hover.go
//	<id> stop           nobody waits for this answer any more
//
// Names are in base64. Answers arrive in pieces, "<id> <length>\n" and the bytes, so that a big file does not hold up
// a folder. An empty piece ends an answer. An empty line only shows that the app is still there.
func serveFiles() error {
	app := &heard{Reader: os.Stdin}
	app.at.Store(time.Now().Unix())
	go func() {
		for range time.Tick(3 * time.Second) {
			if time.Since(time.Unix(app.at.Load(), 0)) > silence {
				fatal("the desktop app went silent")
			}
		}
	}()
	fmt.Printf("\n%s\n", mark)
	out := &pieces{to: os.Stdout}
	var running sync.Map // the functions that stop an answer, by its id
	for in := bufio.NewScanner(app); ; {
		if !in.Scan() {
			return in.Err()
		}
		f := strings.Fields(in.Text())
		if len(f) == 2 && f[1] == "stop" {
			if stop, ok := running.Load(f[0]); ok {
				stop.(context.CancelFunc)()
			}
		}
		if len(f) == 2 && f[1] == "list" {
			f = append(f, "") // the home folder
		}
		if len(f) != 3 {
			continue
		}
		name, err := base64.RawURLEncoding.DecodeString(f[2])
		if err != nil {
			return err
		}
		ctx, stop := context.WithCancel(context.Background())
		running.Store(f[0], stop)
		go func() {
			a := &answer{ctx, f[0], out}
			if f[1] == "list" {
				list(ctx, string(name), func(l listing) { a.line("", l) })
			} else if f[1] == "hover" {
				a.line("", hover(ctx, string(name)))
			} else if err := sendFile(a, string(name), f[1]); err != nil {
				a.line(mark, fileHead{Problem: err.Error()})
			}
			running.Delete(f[0])
			stop()
			out.write(f[0], nil)
		}()
	}
}

const pieceSize = 64 << 10

type pieces struct {
	mu  sync.Mutex
	to  io.Writer
	buf []byte
}

func (p *pieces) write(id string, data []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.buf = append(fmt.Appendf(p.buf[:0], "%s %d\n", id, len(data)), data...)
	_, err := p.to.Write(p.buf)
	return err
}

type answer struct {
	ctx context.Context
	id  string
	out *pieces
}

func (a *answer) Write(data []byte) (n int, err error) {
	for piece := range slices.Chunk(data, pieceSize) {
		if err := errors.Join(a.ctx.Err(), a.out.write(a.id, piece)); err != nil {
			return n, err
		}
		n += len(piece)
	}
	return n, nil
}

func (a *answer) line(before string, v any) {
	data, _ := json.Marshal(v)
	a.Write(bytes.Join([][]byte{[]byte(before), data, []byte("\n")}, nil))
}

// ---- files ----

type fileHead struct {
	Size    int64  `json:"size"`
	Part    bool   `json:"part,omitempty"` // only the start of the file follows
	Problem string `json:"problem,omitempty"`
}

// read sends a file over a connection of its own.
func read(args []string) error {
	if len(args) == 0 {
		return errors.New("a file name is missing")
	}
	name, err := base64.RawURLEncoding.DecodeString(args[0]) // no shell on the way can stumble over it
	if err != nil {
		return err
	}
	return sendFile(os.Stdout, string(name), "read")
}

// sendFile writes a line about a file, and then the file as it is. An error means that nothing was written.
func sendFile(to io.Writer, name, how string) error {
	f, err := openRegular(name)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	head := fileHead{Size: st.Size()}
	start := make([]byte, min(head.Size, wire.Start))
	n, err := io.ReadFull(f, start)
	if err != nil && n == 0 {
		return err
	}
	start = start[:n]
	head.Part = how != "read" && head.Size > wire.MaxOpen || how == "open" && wire.Kind(start) == nil
	line, _ := json.Marshal(head)
	if _, err := fmt.Fprintf(to, "\n%s%s\n%s", mark, line, start); err != nil || head.Part {
		return nil
	}
	io.CopyBuffer(to, io.LimitReader(f, head.Size-int64(n)), make([]byte, pieceSize)) // a log may grow meanwhile
	return nil
}

// ---- folders ----

const (
	maxEntries = 3000    // that are shown
	maxNames   = 200_000 // that are read to find the first ones
	lookers    = 32      // on a network drive every file takes a round trip
	firstLook  = 100 * time.Millisecond
	laterLook  = 4 * time.Second
)

type listing struct {
	Path    string  `json:"path"`
	Entries []entry `json:"entries"`
	Partial bool    `json:"partial,omitempty"` // more is on its way
	More    int     `json:"more,omitempty"`    // left out, because the folder is so big
	Cut     bool    `json:"cut,omitempty"`     // and there are even more
	Problem string  `json:"problem,omitempty"`
}

type entry struct {
	Name string `json:"name"`
	Dir  bool   `json:"dir,omitempty"`
	Size int64  `json:"size"`
	Time int64  `json:"time"` // in milliseconds
}

// list looks into a folder. Most folders are sent at once. One that takes longer, on a network drive or with very many
// files, is sent as far as it is known, again and again. A file that never answers cannot hold up the others.
func list(ctx context.Context, dir string, send func(listing)) {
	if dir == "" {
		dir = home()
	}
	res := listing{Path: filepath.Clean(dir)}
	type found struct {
		name string
		*entry
	}
	// The channels have no reader any more after a stop, hence ctx everywhere.
	names, jobs, results := make(chan string, 256), make(chan string), make(chan found, lookers)
	var problem error
	go func() {
		defer close(names)
		problem = readNames(ctx, res.Path, names)
	}()
	defer close(jobs)
	for range lookers {
		go func() {
			for name := range jobs {
				select {
				case results <- found{name, look(res.Path, name)}:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	var all, waiting []string
	known, asked, running := map[string]*entry{}, 0, 0
	report := func(shown func(string) bool) {
		res.Entries = make([]entry, 0, len(known))
		for name, e := range known {
			if e != nil && shown(name) {
				res.Entries = append(res.Entries, *e)
			}
		}
		slices.SortFunc(res.Entries, func(a, b entry) int { return strings.Compare(a.Name, b.Name) })
		send(res)
	}
	pause, sent := firstLook, -1
	timer := time.NewTimer(pause)
	defer timer.Stop()
	for unread := names; unread != nil || len(waiting) > 0 || running > 0; {
		var next string
		var free chan string
		if len(waiting) > 0 {
			next, free = waiting[0], jobs
		}
		select {
		case name, more := <-unread:
			if more {
				if all = append(all, name); asked < maxEntries {
					asked++
					waiting = append(waiting, name)
				}
				break
			}
			unread = nil
			if len(all) > maxEntries { // now it is clear which ones are the first
				slices.Sort(all)
				waiting = nil
				for _, name := range all[:maxEntries] {
					if _, ok := known[name]; !ok {
						waiting = append(waiting, name) // a few of them may be asked twice
					}
				}
			}
		case free <- next:
			waiting = waiting[1:]
			running++
		case f := <-results:
			known[f.name] = f.entry
			running--
		case <-timer.C:
			if res.Partial = true; len(known) != sent {
				sent = len(known)
				report(func(string) bool { return true })
			}
			pause = min(2*pause, laterLook)
			timer.Reset(pause)
		case <-ctx.Done():
			return
		}
	}
	last := ""
	if res.Partial = false; len(all) > maxEntries {
		last, res.More, res.Cut = all[maxEntries-1], len(all)-maxEntries, len(all) == maxNames
	}
	if problem != nil {
		res.Problem = problem.Error()
	}
	report(func(name string) bool { return last == "" || name <= last })
}

func readNames(ctx context.Context, dir string, to chan<- string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	for i := 0; i < maxNames; i++ {
		one, err := f.Readdirnames(1) // from a buffer. More at once could wait for a slow drive with names in hand
		if err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		select {
		case to <- one[0]:
		case <-ctx.Done():
			return nil
		}
	}
	return nil
}

var stat = os.Stat

// look returns nil for a file that is gone meanwhile.
func look(dir, name string) *entry {
	p := filepath.Join(dir, name)
	st, err := stat(p) // where a link leads
	if err != nil {
		if st, err = os.Lstat(p); err != nil {
			return nil
		}
	}
	return &entry{strings.ToValidUTF8(name, "\ufffd"), st.IsDir(), st.Size(), st.ModTime().UnixMilli()}
}
