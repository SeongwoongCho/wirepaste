package main

import (
	"bytes"
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"
)

func powershell(t *testing.T, script string) string {
	t.Helper()
	out, err := exec.Command("powershell", "-NoProfile", "-STA", "-Command", script).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// These tests use the real clipboard, registry and Start menu, so they only run where nobody works: in CI.
func onlyInCI(t *testing.T) {
	if os.Getenv("CI") == "" {
		t.Skip("changes the clipboard of this computer")
	}
}

func TestRealClipboard(t *testing.T) {
	onlyInCI(t)
	file := filepath.Join(t.TempDir(), "그림 1.png")
	want := samplePNG()
	os.WriteFile(file, want, 0o600)
	load := "Add-Type -AssemblyName System.Windows.Forms, System.Drawing; "
	for name, script := range map[string]string{
		"bitmap": load + "[Windows.Forms.Clipboard]::SetImage([Drawing.Image]::FromFile('" + file + "'))",
		"file":   "Set-Clipboard -Path '" + file + "'",
		"png":    load + "$d = New-Object Windows.Forms.DataObject; $d.SetData('PNG', $false, [IO.MemoryStream][IO.File]::ReadAllBytes('" + file + "')); [Windows.Forms.Clipboard]::SetDataObject($d, $true)",
	} {
		powershell(t, script)
		if mime, err := clipboardType(); mime != "image/png" || err != nil {
			t.Errorf("%s: %q %v", name, mime, err)
		}
		got, err := clipboardImage()
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		samePixels(t, name, got, want)
	}
	powershell(t, "Set-Clipboard -Value 'only text'")
	if mime, err := clipboardType(); mime != "" || err != nil {
		t.Errorf("text: %q %v", mime, err)
	}
	if got, err := clipboardImage(); got != nil || err != nil {
		t.Errorf("text: %d bytes, %v", len(got), err)
	}
}

func samePixels(t *testing.T, name string, got, want []byte) {
	t.Helper()
	a, err := png.Decode(bytes.NewReader(got))
	if err != nil {
		t.Errorf("%s: %v", name, err)
		return
	}
	b, _ := png.Decode(bytes.NewReader(want))
	for y := 0; y < b.Bounds().Dy(); y++ {
		for x := 0; x < b.Bounds().Dx(); x++ {
			r1, g1, b1, _ := a.At(x, y).RGBA()
			r2, g2, b2, _ := b.At(x, y).RGBA()
			if r1>>8 != r2>>8 || g1>>8 != g2>>8 || b1>>8 != b2>>8 {
				t.Fatalf("%s: pixel %d,%d differs", name, x, y)
			}
		}
	}
}

func TestPressAltV(t *testing.T) {
	for _, c := range []struct {
		ctrl, alt, shift bool
		want             string
	}{
		{true, false, false, "[-17 18 86 -86 -18 17]"},
		{true, false, true, "[-17 -16 18 86 -86 -18 17 16]"},
		{true, true, false, "[-17 86 -86 17]"}, // Alt stays down: letting go of it alone would open a menu
		{false, true, false, "[86 -86]"},
		{false, false, false, "[18 86 -86 -18]"},
	} {
		if got := fmt.Sprint(pressAltV(c.ctrl, c.alt, c.shift)); got != c.want {
			t.Errorf("%+v: %s", c, got)
		}
	}
	for key, want := range map[string][2]uintptr{"ctrl+v": {'V', 2}, "ctrl+alt+shift+7": {'7', 7}, "f9": {0x78, 0}, "shift+f12": {0x7B, 4}, "alt+f": {'F', 1}} {
		if code, modifiers := virtualKey(key); code != want[0] || modifiers != want[1] {
			t.Errorf("%s: %x %x", key, code, modifiers)
		}
	}
	if size := unsafe.Sizeof(keyEvent{}); size != 40 {
		t.Error("INPUT has 40 bytes, not", size)
	}
	if size := unsafe.Sizeof(notifyIconData{}); size != 976 {
		t.Error("NOTIFYICONDATAW has 976 bytes, not", size)
	}
}

func TestAutostartAndShortcut(t *testing.T) {
	onlyInCI(t)
	exe := `C:\Users\Kim 철수\wirepaste.exe`
	if err := setAutostart(exe); err != nil {
		t.Fatal(err)
	}
	read := `(Get-ItemProperty 'HKCU:\` + runKey + `').wirepaste`
	if got := powershell(t, "[Console]::OutputEncoding = [Text.Encoding]::UTF8; "+read); got != `"`+exe+`" --login` {
		t.Errorf("start at login: %q", got)
	}
	removeAutostart()
	if got := powershell(t, read); got != "" {
		t.Errorf("still starts at login: %q", got)
	}
	self := filepath.Join(os.Getenv("SystemRoot"), "notepad.exe")
	addShortcut(self)
	defer os.Remove(startMenuLink())
	if got := powershell(t, "(New-Object -ComObject WScript.Shell).CreateShortcut('"+startMenuLink()+"').TargetPath"); !strings.EqualFold(got, self) {
		t.Errorf("the shortcut opens %q, want %q", got, self)
	}
}

// The test is also the program that Windows starts in it, see TestOpenOutside.
func init() {
	if len(os.Args) == 4 && os.Args[1] == "--opened" {
		os.WriteFile(os.Args[2], []byte(os.Args[3]), 0o600)
		os.Exit(0)
	}
}

func TestOpenOutside(t *testing.T) {
	onlyInCI(t)
	const class = `HKCU\Software\Classes\wirepaste-test`
	out := filepath.Join(t.TempDir(), "opened")
	self, _ := os.Executable()
	defer exec.Command("reg", "delete", class, "/f").Run()
	for _, args := range [][]string{
		{"add", class, "/v", "URL Protocol", "/d", "", "/f"},
		{"add", class + `\shell\open\command`, "/ve", "/d", `"` + self + `" --opened "` + out + `" "%1"`, "/f"},
	} {
		if text, err := exec.Command("reg", args...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, text)
		}
	}
	t.Setenv("DB_PASSWORD", "secret")
	for _, address := range []string{"wirepaste-test://x/?a=%OS%", "wirepaste-test://x/%db_password%20"} {
		if err := openOutside(address); err == nil {
			t.Error("the server learns what a variable holds:", address)
		}
	}
	const address = "wirepaste-test://x/%20%ED%95%9C?a=1&b=100%"
	if err := openOutside(address); err != nil {
		t.Fatal(err)
	}
	var got []byte
	for i := 0; i < 100 && len(got) == 0; i++ {
		time.Sleep(100 * time.Millisecond)
		got, _ = os.ReadFile(out)
	}
	if string(got) != address {
		t.Errorf("got %q, want %q", got, address)
	}
	if err := openOutside(filepath.Join(t.TempDir(), "nothing.txt")); err == nil {
		t.Error("opened a file that is not there")
	}
}
