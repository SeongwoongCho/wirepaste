//go:build !windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

const (
	pasteKey = "Ctrl+V"
	exeName  = "wirepaste"
)

func appDir() string {
	d, _ := os.UserConfigDir()
	return filepath.Join(d, "wirepaste")
}

// A session of its own: without a terminal ssh cannot ask questions there.
func noWindow(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
func detach(cmd *exec.Cmd)   { noWindow(cmd) }

func sshTool(name string) string { return name }

// lock makes sure that only one copy of the app runs. The system releases it when the process ends.
func lock(file string) bool {
	f, err := os.OpenFile(file, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		f.Close()
		return false
	}
	held = f
	return true
}

var held *os.File // keeps the lock open
