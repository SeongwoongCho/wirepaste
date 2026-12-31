package main

import (
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
)

// settings are what the user can change in the window.
type settings struct {
	Language      string `json:"language,omitempty"`      // en or ko; empty is that of this system
	PasteKey      string `json:"pasteKey,omitempty"`      // such as "alt+v"; empty is the default of this system
	Open          bool   `json:"open,omitempty"`          // links and files that are clicked on a server open here
	OpenClick     string `json:"openClick,omitempty"`     // in tmux: "ctrl" is Ctrl+click, empty is Alt+click
	NoTray        bool   `json:"noTray,omitempty"`        // Windows: no icon next to the clock
	HideMinimized bool   `json:"hideMinimized,omitempty"` // Windows: a minimized window leaves the taskbar
}

// On Windows the app itself takes the paste key, so nearly every key will do. Elsewhere it has to come through the
// terminal, and terminals pass on little more than Ctrl or Alt with a letter.
var (
	okTaken  = regexp.MustCompile(`^((ctrl\+)?(alt\+)?(shift\+)?f([1-9]|1[0-2])|(ctrl\+(alt\+)?|alt\+)(shift\+)?[a-z0-9])$`)
	okPassed = regexp.MustCompile(`^(ctrl\+[a-z]|alt\+[a-z0-9])$`)
)

// Without these no terminal can be used: interrupt, end of input, backspace, tab, line break, enter, suspend. The last
// one closes windows.
const neverPaste = " ctrl+c ctrl+d ctrl+h ctrl+i ctrl+j ctrl+m ctrl+z alt+f4 "

func okPasteKey(key, system string) bool {
	ok := okPassed
	if system == "windows" {
		ok = okTaken
	}
	return ok.MatchString(key) && !strings.Contains(neverPaste, " "+key+" ")
}

var (
	languages  = []string{"", "en", "ko"}
	openClicks = []string{"", "ctrl"}
)

var chosenClick atomic.Value // the click in the settings

func openClick() string { click, _ := chosenClick.Load().(string); return click }

var chosenKey atomic.Value // the paste key in the settings

func pasteKey() string {
	if key, _ := chosenKey.Load().(string); okPasteKey(key, runtime.GOOS) {
		return key
	}
	return defaultKey
}

// altV is what Claude Code learns for computers with Windows: the terminal there keeps Ctrl+V for itself, so the app
// presses this one instead. Codex knows it anyway.
const altV = "alt+v"

// serverKey is the key that Claude Code on the servers has to learn. It knows Ctrl+V.
func serverKey() string {
	switch key := pasteKey(); {
	case runtime.GOOS == "windows":
		return altV
	case key != "ctrl+v":
		return key
	}
	return ""
}

// bindOptions tells the program on the server what to change in Claude Code's key bindings. before is the key that
// this computer had there until now. Alt+V stays, because other computers may use it too.
func bindOptions(before string) (how []string) {
	key := serverKey()
	if before != key && before != altV && okPasteKey(before, "") {
		how = append(how, "drop="+before)
	}
	if key != "" {
		how = append(how, "key="+key)
	}
	if key == altV && runtime.GOOS == "darwin" {
		how = append(how, "option")
	}
	return how
}
