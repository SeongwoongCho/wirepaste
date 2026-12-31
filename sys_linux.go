package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const defaultKey = "ctrl+v"

func installedExe() string { return filepath.Join(homeDir(), ".local", "bin", exeName) }

func place(self, exe string) error {
	data, err := os.ReadFile(self)
	if err != nil {
		return err
	}
	return writeFile(exe, data, 0o755)
}

func openURL(url string) error {
	cmd := exec.Command("xdg-open", url)
	detach(cmd)
	cmd.Start() // the address is on the terminal too
	return nil
}

// openOutside opens a web page or a file with the program the user has chosen for it. A browser that starts first may
// keep xdg-open waiting, so after a while no news is good news.
func openOutside(target string) error {
	cmd := exec.Command("xdg-open", target)
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	select {
	case err := <-ended:
		return err
	case <-time.After(5 * time.Second):
		return nil
	}
}

func downloads() string {
	if out, err := output(quick, "xdg-user-dir", "DOWNLOAD"); err == nil {
		if dir := strings.TrimSpace(string(out)); filepath.IsAbs(dir) && dir != homeDir() {
			return dir
		}
	}
	return filepath.Join(homeDir(), "Downloads")
}

func showInFolder(file string) error { return openOutside(filepath.Dir(file)) }
func markDownloaded(string)          {}

// sameUser reads from the kernel which user opened a connection to the window.
func sameUser(client, server string) bool {
	data, err := os.ReadFile("/proc/net/tcp")
	if err != nil {
		return true
	}
	mapped, _ := os.ReadFile("/proc/net/tcp6") // has the same address behind a longer prefix
	from, to := procAddr(client), procAddr(server)
	for _, line := range strings.Split(string(data)+string(mapped), "\n") {
		if f := strings.Fields(line); len(f) > 7 && strings.HasSuffix(f[1], from) && strings.HasSuffix(f[2], to) {
			return f[7] == fmt.Sprint(os.Getuid())
		}
	}
	return false
}

// procAddr writes 127.0.0.1:port the way /proc/net/tcp does.
func procAddr(addr string) string {
	var a, b, c, d byte
	var port uint16
	fmt.Sscanf(addr, "%d.%d.%d.%d:%d", &a, &b, &c, &d, &port)
	return fmt.Sprintf("%02X%02X%02X%02X:%04X", d, c, b, a, port)
}

func autostartFile() string {
	d, _ := os.UserConfigDir()
	return filepath.Join(d, "autostart", "wirepaste.desktop")
}

func menuFile() string {
	return filepath.Join(homeDir(), ".local", "share", "applications", "wirepaste.desktop")
}

func desktopEntry(exe, option string) []byte {
	return []byte("[Desktop Entry]\nType=Application\nName=wirepaste\nComment=Paste images into Claude Code and Codex over SSH\nIcon=edit-paste\nExec=\"" + exe + "\"" + option + "\n")
}

func setAutostart(exe string) error {
	return writeFile(autostartFile(), desktopEntry(exe, " --login"), 0o644)
}

func removeAutostart()       { os.Remove(autostartFile()) }
func addShortcut(exe string) { writeFile(menuFile(), desktopEntry(exe, ""), 0o644) }

func removeApp() {
	os.Remove(menuFile())
	os.Remove(installedExe())
	os.Remove(appDir())
}

func alert(text string) { fmt.Fprintln(os.Stderr, text) }

func wayland() bool { return os.Getenv("WAYLAND_DISPLAY") != "" }

// clipboardProblem names the package the user has to install, if any.
func clipboardProblem() string {
	if wayland() {
		if _, err := exec.LookPath("wl-paste"); err != nil {
			return "wl-clipboard"
		}
	} else if _, err := exec.LookPath("xclip"); err != nil {
		return "xclip"
	}
	return ""
}

func paste(limit time.Duration, mime string) ([]byte, error) {
	switch {
	case !wayland():
		return output(limit, "xclip", "-selection", "clipboard", "-o", "-t", mime)
	case mime == "TARGETS":
		return output(limit, "wl-paste", "--list-types")
	}
	return output(limit, "wl-paste", "--no-newline", "--type", mime)
}

// find returns the best image type offered, or the image file copied in a file manager.
func find() (mime, file string, err error) {
	if p := clipboardProblem(); p != "" {
		return "", "", errors.New(p + " is not installed")
	}
	out, err := paste(quick, "TARGETS")
	if errors.Is(err, errTooSlow) {
		return "", "", err
	} else if err != nil {
		return "", "", nil // both tools exit with an error on an empty clipboard
	}
	types := map[string]bool{}
	for _, t := range strings.Fields(string(out)) {
		types[t] = true
	}
	for _, m := range []string{"image/png", "image/jpeg", "image/gif"} {
		if types[m] {
			return m, "", nil
		}
	}
	if types["text/uri-list"] {
		list, _ := paste(quick, "text/uri-list")
		if uris := strings.Fields(string(list)); len(uris) == 1 {
			u, err := url.Parse(uris[0])
			if err == nil && u.Scheme == "file" && (u.Host == "" || u.Host == "localhost") && fileType(u.Path) != "" {
				return "", u.Path, nil
			}
		}
	}
	return "", "", nil
}

// clipboardType names the type of the image in the clipboard, or "".
func clipboardType() (string, error) {
	mime, file, err := find()
	if file != "" {
		mime = fileType(file)
	}
	return mime, err
}

func clipboardImage() ([]byte, error) {
	mime, file, err := find()
	switch {
	case err != nil:
		return nil, err
	case file != "":
		return readImageFile(file)
	case mime == "":
		return nil, nil
	}
	data, err := paste(slow, mime)
	if err != nil {
		return nil, err
	}
	return readable(data)
}
