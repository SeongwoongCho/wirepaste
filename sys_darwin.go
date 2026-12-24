package main

import (
	_ "embed"
	"fmt"
	"html"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

//go:embed assets/Info.plist
var infoPlist string

const bundleID = "io.github.seongwoongcho.wirepaste"

func bundle() string       { return filepath.Join(homeDir(), "Applications", "wirepaste.app") }
func installedExe() string { return filepath.Join(bundle(), "Contents", "MacOS", exeName) }

// place copies the whole .app, because macOS ties permissions to it. A plain binary, as built from source, gets an
// .app around it.
func place(self, exe string) error {
	tmp := bundle() + ".new"
	os.RemoveAll(tmp)
	defer os.RemoveAll(tmp)
	if from, _, ok := strings.Cut(self, ".app/Contents/MacOS/"); ok {
		from += ".app"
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
	} else {
		data, err := os.ReadFile(self)
		if err != nil {
			return err
		}
		if err := writeFile(filepath.Join(tmp, "Contents", "MacOS", exeName), data, 0o755); err != nil {
			return err
		}
		plist := strings.Replace(infoPlist, "{{VERSION}}", version, 1)
		if err := writeFile(filepath.Join(tmp, "Contents", "Info.plist"), []byte(plist), 0o644); err != nil {
			return err
		}
		exec.Command("codesign", "--force", "--sign", "-", tmp).Run()
	}
	if err := os.RemoveAll(bundle()); err != nil {
		return err
	}
	return os.Rename(tmp, bundle())
}

// openURL goes through a private file: other users of this computer can read the arguments of programs, and the
// address holds the code that opens the window.
func openURL(url string) error {
	file := filepath.Join(appDir(), "open.html")
	if err := writeFile(file, []byte(`<meta http-equiv="refresh" content="0;url=`+html.EscapeString(url)+`">`), 0o600); err != nil {
		return err
	}
	return exec.Command("open", file).Run()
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
	os.Remove(filepath.Join(appDir(), "open.html"))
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
