// wirepaste lets Claude Code and Codex on a server paste images from this computer, over ssh.
//
// Start it once: it copies itself into the user's profile and opens a small window in the browser. While at
// least one server is set up, it also starts at login. See agent/main.go for the part on the server.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

var version = "dev" // set by build.sh

const usage = `wirepaste %s: paste images into Claude Code and Codex over SSH

  wirepaste            open the window
  wirepaste --version  print the version

Everything else is in the window.
`

func main() {
	if os.Getenv("WIREPASTE_ASKPASS") == "1" { // started by the ssh in Target.login
		question := strings.Join(os.Args[1:], " ")
		answer, ok := askpass(question, os.Getenv)
		if !ok { // the window shows what ssh and its helpers write here
			fmt.Fprintf(os.Stderr, "wirepaste did not answer this question: %s\n", question)
			os.Exit(1)
		}
		fmt.Println(answer)
		time.Sleep(300 * time.Millisecond) // ssh for Windows sometimes misses the answer of a program that is gone already
		return
	}
	var err error
	switch strings.Join(os.Args[1:], " ") {
	case "":
		err = open()
	case "--serve": // started by open
		err = serve(false)
	case "--login": // started by the system
		err = serve(true)
	case "--version":
		fmt.Println(version)
	default:
		fmt.Printf(usage, version)
	}
	if err != nil {
		if logOut != nil {
			log.Println(err)
		}
		alert("wirepaste: " + err.Error())
		os.Exit(1)
	}
}

// open shows the window, and installs and starts the app first where needed.
func open() error {
	if _, err := os.UserHomeDir(); err != nil {
		return err
	}
	if runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return errors.New("this is the app for your own computer, and there is no desktop here. Start it there, not on the server")
	}
	if err := os.MkdirAll(appDir(), 0o700); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	exe := installedExe()
	if !samePath(self, exe) && !newer(installedVersion(), version) {
		if err := install(self, exe); err != nil {
			return err
		}
	}
	passFocus()
	window, err := askRunning("window")
	if err != nil {
		cmd := exec.Command(exe, "--serve")
		detach(cmd)
		if err := cmd.Start(); err != nil {
			return err
		}
		for i := 0; ; i++ {
			time.Sleep(100 * time.Millisecond)
			if window, err = askRunning("window"); err == nil {
				break
			}
			if i == 150 {
				return fmt.Errorf("the app did not start; see %s", logFile())
			}
		}
	}
	if window.Shown {
		return nil
	}
	fmt.Println("The window is open in your browser. If it is not, open this address within a minute:")
	fmt.Println(window.URL)
	return openURL(window.URL)
}

func samePath(a, b string) bool {
	x, err1 := os.Stat(a)
	y, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(x, y)
}

// install copies this program to its permanent place. A running older one is stopped first.
func install(self, exe string) error {
	data, err := os.ReadFile(self)
	if err != nil {
		return err
	}
	if old, err := os.ReadFile(exe); err == nil && bytes.Equal(old, data) {
		return nil
	}
	if _, err := askRunning("quit"); err == nil { // it still answers for a moment, and must not open the window now
		for i := 0; i < 100; i++ {
			if _, err := askRunning("window"); err != nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	for i := 0; ; i++ { // Windows refuses until the old one has ended
		if err = place(self, exe); err == nil {
			break
		}
		if i == 40 {
			return err
		}
		time.Sleep(250 * time.Millisecond)
	}
	addShortcut(exe)
	return os.WriteFile(versionFile(), []byte(version), 0o600)
}

// writeFile replaces p in one step, even while others read it.
func writeFile(p string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), "."+filepath.Base(p)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	err = errors.Join(err, tmp.Close(), os.Chmod(tmp.Name(), mode))
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}

func versionFile() string { return filepath.Join(appDir(), "version") }
func logFile() string     { return filepath.Join(appDir(), "wirepaste.log") }

func installedVersion() string {
	if !exists(installedExe()) {
		return ""
	}
	data, _ := os.ReadFile(versionFile())
	return string(data)
}

// newer compares versions like v1.2.3. Anything else, such as "dev", is never newer and never older.
func newer(a, b string) bool {
	x, y := numbers(a), numbers(b)
	if x == nil || y == nil {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return false
}

func numbers(v string) []int {
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(v), "v"), ".")
	if len(parts) != 3 {
		return nil
	}
	var n []int
	for _, p := range parts {
		i, err := strconv.Atoi(p)
		if err != nil {
			return nil
		}
		n = append(n, i)
	}
	return n
}

func openLog() {
	flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	if st, err := os.Stat(logFile()); err == nil && st.Size() > 1<<20 {
		flags |= os.O_TRUNC
	}
	if f, err := os.OpenFile(logFile(), flags, 0o600); err == nil {
		log.SetOutput(f)
		logOut = f
	}
}

var logOut *os.File

// closeLog lets Windows delete the file.
func closeLog() {
	log.SetOutput(io.Discard)
	logOut.Close()
}
