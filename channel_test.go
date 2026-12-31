package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SeongwoongCho/wirepaste/wire"
)

// newTestConn connects to a server that is played by the test: it reads lines and writes pieces.
func newTestConn(t *testing.T) (c *conn, lines *bufio.Scanner, out *io.PipeWriter, broken chan error) {
	fromApp, in := io.Pipe()
	toApp, out := io.Pipe()
	c = &conn{in: in, cancel: func() {}, over: make(chan struct{}), answers: map[string]*io.PipeWriter{}}
	broken = make(chan error, 1)
	go func() {
		err := c.receive(toApp, func() {})
		c.end(&sshError{Code: "network"})
		broken <- err
	}()
	t.Cleanup(func() { out.Close(); fromApp.Close() })
	return c, bufio.NewScanner(fromApp), out, broken
}

func piece(id, text string) string { return fmt.Sprintf("%s %d\n%s", id, len(text), text) }

func TestAnswersMix(t *testing.T) {
	c, lines, out, _ := newTestConn(t)
	big := strings.Repeat("0123456789\n", 30_000)
	got := make(chan string, 2)
	ask := func(verb string) {
		go func() {
			_, err := c.ask(context.Background(), verb, "/x", func(r io.Reader) error {
				data, err := io.ReadAll(r)
				got <- verb + string(data)
				return err
			})
			if err != nil {
				t.Error(err)
			}
		}()
		if lines.Scan(); !strings.HasSuffix(lines.Text(), " "+verb+" L3g") {
			t.Errorf("asked %q", lines.Text())
		}
	}
	ask("open")
	ask("list")
	io.WriteString(out, "Welcome\n1 5\n\n"+wire.Mark+"\n"+piece("1", big[:9])+piece("7", "for nobody")+piece("2", "folder")+piece("7", "")+piece("2", ""))
	if s := <-got; s != "listfolder" { // while the file is still on its way
		t.Errorf("%.80q", s)
	}
	io.WriteString(out, piece("1", big[9:])+piece("1", ""))
	if s := <-got; s != "open"+big {
		t.Errorf("%d bytes", len(s))
	}
}

func TestAnswerStops(t *testing.T) {
	c, lines, out, broken := newTestConn(t)
	stopped := make(chan string, 1)
	go func() { // as a server, it answers only what it has been asked
		lines.Scan()
		go io.WriteString(out, "\n"+wire.Mark+"\n"+piece("1", "one")+piece("1", strings.Repeat("x", 500_000)))
		lines.Scan()
		stopped <- lines.Text()
		lines.Scan()
		io.WriteString(out, piece("2", "two"))
	}()
	enough := errors.New("enough")
	answered, err := c.ask(context.Background(), "open", "", func(r io.Reader) error {
		io.ReadFull(r, make([]byte, 3))
		return enough
	})
	if s := <-stopped; s != "1 stop" || !answered || err != enough {
		t.Error(s, answered, err)
	}
	// The rest of it does not get in the way of the next one, and that one learns how the connection has ended.
	answered, err = c.ask(context.Background(), "open", "", func(r io.Reader) error {
		io.ReadFull(r, make([]byte, 3))
		out.Close()
		if _, err := io.ReadAll(r); err != nil {
			return errCutOff
		}
		return nil
	})
	var e *sshError
	if !answered || !errors.As(err, &e) || e.Code != "network" {
		t.Error(answered, err)
	}
	if err := <-broken; err != nil {
		t.Error(err)
	}
	if answered, err := c.ask(context.Background(), "open", "", nil); answered || err == nil {
		t.Error("asked over a dead connection:", err)
	}
}

func TestAnswerTimesOut(t *testing.T) {
	c, lines, _, _ := newTestConn(t)
	go func() {
		for lines.Scan() {
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	var e *sshError
	if _, err := c.ask(ctx, "open", "", func(r io.Reader) error { _, err := io.ReadAll(r); return err }); !errors.As(err, &e) || e.Code != "network" {
		t.Error(err)
	}
}

func TestBadPieces(t *testing.T) {
	for _, bad := range []string{"1\n", "1 x\n", "1 -1\n", "1 99999999\n", strings.Repeat("x", 200_000)} {
		c := &conn{answers: map[string]*io.PipeWriter{}}
		if err := c.receive(strings.NewReader(wire.Mark+"\n"+bad), func() {}); err == nil {
			t.Errorf("took %.20q", bad)
		}
	}
}

// Kind has to see what browsers see.
func TestKind(t *testing.T) {
	types := map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp", "application/pdf": ".pdf"}
	starts := []string{"\x89PNG\r\n\x1a\n\x00", "\xff\xd8\xff\xe0\x00", "GIF87a\x00", "GIF89a\x00", "RIFF\x01\x02\x03\x00WEBPVP8 \x00", "RIFF\x01\x02\x03\x00WAVEfmt \x00", "%PDF-1.7\x00", "PK\x03\x04\x00", "MZ\x00", "\x00", "text\x00"}
	for _, s := range starts {
		for n := range len(s) + 1 {
			start := []byte(s[:n])
			want := types[http.DetectContentType(start)]
			if want == "" && !bytes.Contains(start, []byte{0}) {
				want = ".txt"
			}
			if got := wire.Kind(start); want == "" && got != nil || want != "" && !slices.Contains(got, want) {
				t.Errorf("%q: got %v, want %q", start, got, want)
			}
		}
	}
}
