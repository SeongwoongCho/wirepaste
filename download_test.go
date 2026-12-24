//go:build windows || darwin

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestDownload starts the file that people download, the way they do. It installs the app for the current user and
// removes it again, so it only runs in CI: WIREPASTE_DOWNLOAD=<file> WIREPASTE_VERSION=<version> go test -run Download .
func TestDownload(t *testing.T) {
	file := os.Getenv("WIREPASTE_DOWNLOAD")
	if file == "" {
		t.Skip("no file to start")
	}
	if out, err := exec.Command(file).CombinedOutput(); err != nil {
		data, _ := os.ReadFile(logFile())
		t.Fatalf("%v: %s\n%s", err, out, data)
	}
	if !exists(installedExe()) {
		t.Error("it did not install itself at", installedExe())
	}
	call := func(action string) (map[string]any, error) {
		var in instance
		data, _ := os.ReadFile(instanceFile())
		json.Unmarshal(data, &in)
		req, _ := http.NewRequest("POST", "http://"+in.Addr+"/api/"+action, strings.NewReader("{}"))
		req.Header.Set("X-Token", in.Token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		out := map[string]any{}
		return out, json.NewDecoder(res.Body).Decode(&out)
	}
	state, err := call("state")
	if err != nil {
		t.Fatal(err)
	}
	if state["version"] != os.Getenv("WIREPASTE_VERSION") || state["problem"] != "" {
		t.Error(state)
	}
	if out, err := call("uninstall"); err != nil || len(out["left"].([]any)) != 0 {
		t.Error(out, err)
	}
	for i := 0; exists(installedExe()) || exists(appDir()); i++ {
		if i == 30 {
			t.Fatal("still there:", installedExe(), exists(installedExe()), appDir(), exists(appDir()))
		}
		time.Sleep(500 * time.Millisecond)
	}
}
