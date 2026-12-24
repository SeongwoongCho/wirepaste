//go:build linux

package main

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Codex does not run wl-paste. It reads the clipboard itself, from the Wayland desktop that WAYLAND_DISPLAY names.
// This file is as much of a Wayland desktop as that takes: a clipboard with one image in it, and no screen.
// See codex.go for how Codex learns about it, and https://wayland.app/protocols/ext-data-control-v1 for the messages.

var runtimeDir = fmt.Sprintf("/run/user/%d", os.Getuid())

// waylandPaths names the sockets. The second one is always there, but servers that share a home folder also share it,
// and only one of them can serve it. So Codex is sent to the first one where the system has such a folder.
func waylandPaths() []string {
	shared := filepath.Join(cacheDir(), "wayland")
	if st, err := os.Stat(runtimeDir); err == nil && st.Sys().(*syscall.Stat_t).Uid == uint32(os.Getuid()) && writable(runtimeDir) {
		return []string{filepath.Join(runtimeDir, "wirepaste"), shared}
	}
	return []string{shared}
}

// wayland is one of these sockets. The connections of a server take turns in serving it.
type wayland struct {
	path string
	l    net.Listener
	file os.FileInfo
}

// keep serves the socket if no other connection does. A new connection takes over, so that a crashed one or another
// server with the same home folder is never in the way for long.
func (w *wayland) keep(takeOver bool) {
	now, err := os.Lstat(w.path)
	if w.l != nil {
		if err == nil && os.SameFile(w.file, now) {
			os.Chtimes(w.path, time.Now(), time.Now())
			return
		}
		w.l.Close()
		w.l = nil
	}
	if err == nil && (now.Mode()&os.ModeSocket == 0 || !takeOver && time.Since(now.ModTime()) < time.Minute) {
		return
	}
	l, err := listen(w.path, time.Now())
	if err != nil {
		return
	}
	if w.file, err = os.Lstat(w.path); err != nil {
		l.Close()
		return
	}
	w.l = l
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func(c *net.UnixConn) { serveWayland(c, peer(c)) }(c.(*net.UnixConn))
		}
	}()
}

func (w *wayland) stop() {
	if now, err := os.Lstat(w.path); w.l != nil && err == nil && os.SameFile(w.file, now) {
		os.Remove(w.path)
	}
}

// peer finds the environment that the program at the other end was started with.
func peer(c *net.UnixConn) (s session) {
	raw, err := c.SyscallConn()
	if err != nil {
		return nil
	}
	raw.Control(func(fd uintptr) {
		if who, err := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED); err == nil {
			data, _ := os.ReadFile(fmt.Sprintf("/proc/%d/environ", who.Pid))
			s = strings.Split(string(data), "\x00")
		}
	})
	return s
}

type client struct {
	*net.UnixConn
	who   session
	kinds map[uint32]string // what the ids stand for
	fds   []int             // received, not used yet
	link  string            // the connection that has offered its image
}

func serveWayland(conn *net.UnixConn, who session) {
	c := &client{conn, who, map[uint32]string{1: "display"}, nil, ""}
	defer func() {
		c.Close()
		for _, fd := range c.fds {
			syscall.Close(fd)
		}
	}()
	// Whoever sits in front of the server, or came with "ssh -X", has a clipboard already. When this one hangs up,
	// Codex goes on to the X desktop, which Wayland desktops have as well.
	if (c.who.get("DISPLAY") != "" || c.who.wayland()) && (c.who.from() == "" || !c.hasImage()) {
		return
	}
	c.SetDeadline(time.Now().Add(time.Minute)) // Codex connects anew for every question
	var data []byte
	buf, oob := make([]byte, 4096), make([]byte, 256)
	for {
		n, oobn, _, _, err := c.ReadMsgUnix(buf, oob)
		if err != nil || n == 0 {
			return
		}
		if messages, err := syscall.ParseSocketControlMessage(oob[:oobn]); err == nil {
			for _, m := range messages {
				fds, _ := syscall.ParseUnixRights(&m)
				c.fds = append(c.fds, fds...)
			}
		}
		if len(c.fds) > 9 { // one is normal
			return
		}
		data = append(data, buf[:n]...)
		for len(data) >= 8 { // the object, then the size and the kind of the request, then its arguments
			what := binary.NativeEndian.Uint32(data[4:])
			size := int(what >> 16)
			if size < 8 {
				return
			}
			if len(data) < size {
				break
			}
			if !c.handle(binary.NativeEndian.Uint32(data), what&0xffff, data[8:size]) {
				return
			}
			data = data[size:]
		}
	}
}

func (c *client) hasImage() bool {
	payload, link, err := query("TYPES", links("", c.who))
	c.link = link
	return err == nil && strings.HasPrefix(payload, "image/")
}

// send writes one event. Its arguments are numbers and strings.
func (c *client) send(object, event uint32, args ...any) {
	m := make([]byte, 8)
	for _, arg := range args {
		switch arg := arg.(type) {
		case uint32:
			m = binary.NativeEndian.AppendUint32(m, arg)
		case string:
			m = binary.NativeEndian.AppendUint32(m, uint32(len(arg)+1))
			m = append(append(m, arg...), make([]byte, 4-len(arg)%4)...)
		}
	}
	binary.NativeEndian.PutUint32(m, object)
	binary.NativeEndian.PutUint32(m[4:], uint32(len(m))<<16|event)
	c.Write(m)
}

// handle answers one request. It returns false to hang up.
func (c *client) handle(object, request uint32, args []byte) bool {
	arg := func(at int) uint32 {
		if at < 0 || len(args) < at+4 {
			return 0
		}
		return binary.NativeEndian.Uint32(args[at:])
	}
	const offer = 0xff000000 // the first id that is the server's to give
	switch kind := c.kinds[object]; {
	case kind == "display" && request == 0: // sync
		c.send(arg(0), 0, uint32(0)) // done
		c.send(object, 1, arg(0))    // delete_id
	case kind == "display" && request == 1: // get_registry
		c.kinds[arg(0)] = "registry"
		c.send(arg(0), 0, uint32(1), "wl_seat", uint32(2))
		c.send(arg(0), 0, uint32(2), "ext_data_control_manager_v1", uint32(1))
		c.send(arg(0), 0, uint32(3), "zwlr_data_control_manager_v1", uint32(1)) // the same under its old name
	case kind == "registry" && request == 0: // bind
		id := arg(len(args) - 4)
		if c.kinds[id] = "manager"; arg(0) == 1 {
			c.kinds[id] = "seat"
			c.send(id, 0, uint32(0)) // no keyboard, no mouse
			c.send(id, 1, "wirepaste")
		}
	case kind == "manager" && request == 1: // get_data_device
		device := arg(0)
		c.kinds[device] = "device"
		if !c.hasImage() {
			c.send(device, 1, uint32(0)) // selection: empty
			break
		}
		c.kinds[offer] = "offer"
		c.send(device, 0, uint32(offer)) // data_offer
		c.send(offer, 0, "image/png")
		c.send(device, 1, uint32(offer)) // selection
	case kind == "offer" && request == 0: // receive
		if len(c.fds) == 0 {
			return false
		}
		go pour(c.fds[0], c.link) // Codex starts to read only after more answers from here
		c.fds = c.fds[1:]
	case kind == "manager" && request == 2, kind == "device" && request == 1: // destroy
		delete(c.kinds, object)
		c.send(1, 1, object) // delete_id
	case kind == "offer" && request == 1: // destroy
		delete(c.kinds, object)
	default: // Codex wants to copy a text. It also sends that to the terminal, see sshLine.
		return false
	}
	return true
}

// pour writes the image into the pipe that Codex reads from.
func pour(fd int, link string) {
	syscall.SetNonblock(fd, true) // for the time limit
	pipe := os.NewFile(uintptr(fd), "pipe")
	defer pipe.Close()
	payload, _, err := query("PNG", []string{link})
	if err != nil || payload == "none" {
		return
	}
	pipe.SetWriteDeadline(time.Now().Add(10 * time.Second))
	io.Copy(pipe, base64.NewDecoder(base64.StdEncoding, strings.NewReader(payload)))
}
