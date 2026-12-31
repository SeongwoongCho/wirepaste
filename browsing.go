package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// This is the window with the files of a server. A click on the server can open it, but only the user can save something
// from it.

//go:embed files.html
var filesPage string

// showFiles opens the window in a folder. name is the file to point at, if any.
func (a *app) showFiles(id, dir, name string) error {
	where := url.Values{"id": {id}, "dir": {dir}, "name": {name}}
	if l := a.link(id); l != nil {
		where.Set("server", l.get().name())
		l.lookAhead(dir)
	}
	return openURL(strings.Replace(a.windowURL(), "/?", "/files?", 1) + "#" + where.Encode())
}

// files answers what the window asks for.
func (a *app) files(action string, req request) (any, error) {
	l, err := a.browsed(req)
	if err != nil {
		return nil, err
	}
	switch action {
	case "browse":
		return object{}, a.showFiles(req.ID, "", "")
	case "open":
		return object{}, l.openFile(l.ctx, req.Path)
	case "save":
		name, err := l.saveFile(l.ctx, req.Path)
		return object{"name": name}, err
	}
	done, size := l.saved.Load(), l.saveSize.Load()
	return object{"done": done, "size": size}, nil
}

func (a *app) browsed(req request) (*Link, error) {
	l := a.link(req.ID)
	switch {
	case l == nil:
		return nil, &sshError{Code: "nolink"}
	case !openHere.Load():
		return nil, &sshError{Code: "openoff"}
	case len(req.Path) > 8<<10:
		return nil, &sshError{Code: "input"}
	}
	return l, nil
}

// list sends a folder to the window, line by line as it arrives. A line with a code is an error.
func (a *app) list(w http.ResponseWriter, r *http.Request, req request) {
	w.Header().Set("Content-Type", "application/x-ndjson")
	out := http.NewResponseController(w)
	fail := func(err error) { json.NewEncoder(w).Encode(asError("list", err)) }
	l, err := a.browsed(req)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		fail(err)
		return
	}
	v := l.lookNow(req.Path)
	defer v.stop()
	for sent := []byte(nil); ; {
		last, done, err, changed := v.now()
		if last != nil && (sent == nil || &last[0] != &sent[0]) {
			sent = last
			w.Write(last)
			io.WriteString(w, "\n")
			out.Flush()
		}
		if done {
			if err != nil && sent == nil {
				w.WriteHeader(http.StatusBadGateway)
			}
			if err != nil {
				fail(err)
			}
			return
		}
		select {
		case <-changed:
		case <-r.Context().Done():
			return
		}
	}
}

// saveFile copies a file into the user's folder for downloads and shows it there. It keeps its name.
func (l *Link) saveFile(ctx context.Context, file string) (name string, err error) {
	if !l.saving.TryLock() {
		return "", &sshError{Code: "busy"}
	}
	defer l.saving.Unlock()
	l.saved.Store(0)
	l.saveSize.Store(0)
	folder := downloads()
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(folder, ".wirepaste-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	err = l.ask(ctx, "save", file, func(from io.Reader) (err error) {
		name, err = receive(from, file, dir, l)
		return err
	})
	if big := (*tooBig)(nil); errors.As(err, &big) {
		name, err = l.get().fetchAlone(ctx, file, dir, l, big.shrinks)
	}
	if err != nil {
		return "", err
	}
	from := filepath.Join(dir, name)
	to := freeName(filepath.Join(folder, name))
	if err := os.Chmod(from, 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(from, to); err != nil {
		return "", err
	}
	markDownloaded(to)
	log.Printf("saved %q from %s", filepath.Base(to), l.get().name())
	showInFolder(to) // it is there, even if the folder does not open
	return filepath.Base(to), nil
}

// ---- names for saved files ----

// followed are files that Windows acts on when somebody only looks into the folder.
var followed = " .lnk .url .scf .library-ms .searchconnector-ms .search-ms "

// nameSaved keeps the name of a file that the user has chosen by it.
func nameSaved(file string) string {
	name := cleanName(path.Base(file))
	if end := strings.ToLower(path.Ext(name)); strings.EqualFold(name, "desktop.ini") || end != "" && strings.Contains(followed, " "+end+" ") {
		name += ".download"
	}
	return name
}

func freeName(p string) string {
	end := filepath.Ext(p)
	if two := strings.ToLower(p); strings.HasSuffix(two, ".tar"+strings.ToLower(end)) {
		end = p[len(p)-len(end)-4:]
	}
	free := p
	for i := 2; exists(free); i++ {
		free = strings.TrimSuffix(p, end) + fmt.Sprintf(" (%d)", i) + end
	}
	return free
}

// progress counts what has arrived of a file that is saved.
type progress struct{ n *atomic.Int64 }

func (p progress) Write(b []byte) (int, error) {
	p.n.Add(int64(len(b)))
	return len(b), nil
}
