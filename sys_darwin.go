package main

import (
	"errors"
	"fmt"
	"html"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	bundleID   = "io.github.seongwoongcho.wirepaste"
	defaultKey = "alt+v"
)

func bundle() string       { return filepath.Join(homeDir(), "Applications", "wirepaste.app") }
func installedExe() string { return filepath.Join(bundle(), "Contents", "MacOS", exeName) }

// place copies the whole .app, because macOS ties permissions to it.
func place(self, exe string) error {
	from, _, ok := strings.Cut(self, ".app/Contents/MacOS/")
	if !ok {
		return errors.New("on macOS, start the .app that build.sh puts into dist")
	}
	from += ".app"
	tmp := bundle() + ".new"
	os.RemoveAll(tmp)
	defer os.RemoveAll(tmp)
	err := filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		return writeFile(tmp+strings.TrimPrefix(p, from), data, st.Mode().Perm())
	})
	if err != nil {
		return err
	}
	if err := os.RemoveAll(bundle()); err != nil {
		return err
	}
	return os.Rename(tmp, bundle())
}

// openURL hands the address over on stdin: other users of this computer can read the arguments of programs, and the
// address holds the code that opens the window.
func openURL(url string) error {
	cmd := exec.Command("osascript")
	cmd.Stdin = strings.NewReader(`open location "` + url + `"`)
	return cmd.Run()
}

// openOutside opens a web page or a file with the program the user has chosen for it.
func openOutside(target string) error {
	_, err := output(slow, "open", target)
	return err
}

func downloads() string { return filepath.Join(homeDir(), "Downloads") }

func showInFolder(file string) error {
	_, err := output(slow, "open", "-R", file)
	return err
}

// markDownloaded makes macOS ask before it runs something from this file.
func markDownloaded(file string) {
	output(quick, "xattr", "-w", "com.apple.quarantine", fmt.Sprintf("0081;%x;wirepaste;", time.Now().Unix()), file)
}

func sameUser(client, server string) bool { return true }

func agentFile() string {
	return filepath.Join(homeDir(), "Library", "LaunchAgents", bundleID+".plist")
}

func setAutostart(exe string) error {
	return writeFile(agentFile(), []byte(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>%s</string>
<key>AssociatedBundleIdentifiers</key><string>%s</string>
<key>ProgramArguments</key><array><string>%s</string><string>--login</string></array>
<key>RunAtLoad</key><true/>
</dict></plist>
`, bundleID, bundleID, html.EscapeString(exe))), 0o644)
}

func removeAutostart()   { os.Remove(agentFile()) }
func addShortcut(string) {} // the .app is the shortcut

func removeApp() {
	os.RemoveAll(bundle())
	os.Remove(appDir())
}

func alert(text string) {
	fmt.Fprintln(os.Stderr, text)
	if os.Getenv("SSH_CONNECTION") == "" && os.Getenv("CI") == "" {
		exec.Command("osascript", "-e", "on run a", "-e", "display alert (item 1 of a)", "-e", "end run", text).Run()
	}
}

func clipboardProblem() string { return "" }

func osascript(limit time.Duration, lines ...string) (string, error) {
	var args []string
	for _, l := range lines {
		args = append(args, "-e", l)
	}
	out, err := output(limit, "osascript", args...)
	return strings.TrimSpace(string(out)), err
}

// inspect asks for everything at once, because starting osascript takes longer than the question. A file copied in
// Finder also puts its icon on the clipboard, so the file counts first.
func inspect() (file string, picture bool, err error) {
	out, err := osascript(quick,
		`set kinds to ""`,
		`repeat with c in (clipboard info)`,
		`set kinds to kinds & " " & (class of (item 1 of c) as string)`,
		`try`,
		`if item 1 of c is «class furl» then return POSIX path of (the clipboard as «class furl»)`,
		`if item 1 of c is «class PNGf» then set kinds to kinds & " picture"`,
		`if item 1 of c is TIFF picture then set kinds to kinds & " picture"`,
		`end try`,
		`end repeat`,
		`return kinds`)
	if err != nil {
		return "", false, err
	}
	if strings.HasPrefix(out, "/") {
		if fileType(out) != "" {
			return out, false, nil
		}
		return "", false, nil
	}
	return "", strings.Contains(out, "picture"), nil
}

// clipboardType names the type of the image in the clipboard, or "".
func clipboardType() (string, error) {
	file, picture, err := inspect()
	if picture {
		return "image/png", err
	}
	return fileType(file), err
}

func clipboardImage() ([]byte, error) {
	file, picture, err := inspect()
	if err != nil {
		return nil, err
	}
	if file != "" {
		return readImageFile(file)
	}
	if !picture {
		return nil, nil
	}
	f, err := os.CreateTemp("", "wirepaste-*.png")
	if err != nil {
		return nil, err
	}
	f.Close()
	defer os.Remove(f.Name())
	if _, err := osascript(slow,
		`set f to open for access POSIX file "`+f.Name()+`" with write permission`,
		`write (the clipboard as «class PNGf») to f`,
		`close access f`); err != nil {
		return nil, err
	}
	return os.ReadFile(f.Name())
}
