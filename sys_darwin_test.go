package main

import (
	"bytes"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func script(t *testing.T, lines ...string) {
	t.Helper()
	if out, err := osascript(30*time.Second, lines...); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

// This uses the real clipboard, so it only runs where nobody works: in CI.
func TestRealClipboard(t *testing.T) {
	if os.Getenv("CI") == "" {
		t.Skip("changes the clipboard of this computer")
	}
	dir := t.TempDir()
	file, tiff, want := filepath.Join(dir, "그림 1.png"), filepath.Join(dir, "a.tiff"), samplePNG()
	os.WriteFile(file, want, 0o600)
	if out, err := exec.Command("sips", "-s", "format", "tiff", file, "--out", tiff).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	copies := map[string]string{
		"png":  `set the clipboard to (read (POSIX file "` + file + `") as «class PNGf»)`,
		"tiff": `set the clipboard to (read (POSIX file "` + tiff + `") as TIFF picture)`,
		"file": `set the clipboard to (POSIX file "` + file + `")`,
	}
	// What was in the clipboard before must not matter.
	for _, name := range strings.Fields("file png tiff file tiff png file file png png tiff tiff file") {
		for i := 0; ; i++ { // on macOS 26 osascript sometimes leaves the clipboard empty
			script(t, copies[name])
			if info, _ := osascript(30*time.Second, "clipboard info"); info != "" {
				break
			} else if i == 5 {
				t.Fatal("cannot fill the clipboard")
			}
		}
		begin := time.Now()
		mime, err := clipboardType()
		t.Logf("%s: asked for the types in %v", name, time.Since(begin))
		if mime != "image/png" || err != nil {
			info, _ := osascript(30*time.Second, "clipboard info")
			path, e := osascript(30*time.Second, "POSIX path of (the clipboard as «class furl»)")
			t.Errorf("%s: %q %v; the clipboard holds %s; path %q %v", name, mime, err, info, path, e)
		}
		got, err := clipboardImage()
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		a, err := png.DecodeConfig(bytes.NewReader(got))
		b, _ := png.DecodeConfig(bytes.NewReader(want))
		if err != nil || a.Width != b.Width || a.Height != b.Height {
			t.Errorf("%s: %dx%d, want %dx%d (%v)", name, a.Width, a.Height, b.Width, b.Height, err)
		}
	}
	script(t, `set the clipboard to "only text"`)
	if mime, err := clipboardType(); mime != "" || err != nil {
		t.Errorf("text: %q %v", mime, err)
	}
}
