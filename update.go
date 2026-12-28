package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// The app asks for a newer version only when the user presses the button.
var releases = "https://api.github.com/repos/SeongwoongCho/wirepaste/releases/latest"

type release struct {
	Version string `json:"tag_name"`
	Assets  []struct {
		Name   string `json:"name"`
		URL    string `json:"browser_download_url"`
		Digest string `json:"digest"` // sha256:<hex>, calculated by GitHub
	} `json:"assets"`
}

func updateDir() string { return filepath.Join(appDir(), "update") }

func download(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, res.Status)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = fmt.Errorf("%s: too big", url)
	}
	return data, err
}

func latest(ctx context.Context) (r release, err error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	data, err := download(ctx, releases, 1<<20)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return r, err
	}
	if numbers(r.Version) == nil {
		return r, fmt.Errorf("%q is not a version", r.Version)
	}
	return r, nil
}

func downloadName() string {
	switch runtime.GOOS {
	case "windows":
		return "wirepaste.exe"
	case "darwin":
		return "wirepaste-mac.zip"
	}
	return "wirepaste-linux-" + runtime.GOARCH + ".tar.gz"
}

// newest downloads the newest version.
func newest(ctx context.Context) ([]byte, error) {
	r, err := latest(ctx)
	if err != nil {
		return nil, err
	}
	if !newer(r.Version, version) {
		return nil, errors.New("this is the newest version: " + version)
	}
	for _, a := range r.Assets {
		if a.Name != downloadName() {
			continue
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		data, err := download(ctx, a.URL, 200<<20)
		if err != nil {
			return nil, err
		}
		if sum := sha256.Sum256(data); a.Digest != "sha256:"+hex.EncodeToString(sum[:]) {
			return nil, errors.New("the download is damaged: " + a.Name)
		}
		return data, nil
	}
	return nil, errors.New(r.Version + " has no " + downloadName())
}

// startUpdate starts a download. That one does the rest, as if the user had opened it: it stops this one, takes its
// place and shows the window.
func startUpdate(data []byte) error {
	os.RemoveAll(updateDir())
	exe, err := unpack(downloadName(), data, updateDir())
	if err != nil {
		return err
	}
	cmd := exec.Command(exe)
	cmd.Dir = homeDir()
	detach(cmd)
	return cmd.Start()
}

// unpack writes the files of a download into dir and returns the program among them.
func unpack(name string, data []byte, dir string) (exe string, err error) {
	write := func(name string, r io.Reader) error {
		if !filepath.IsLocal(name) {
			return errors.New("a file in the download has a strange name: " + name)
		}
		data, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		p := filepath.Join(dir, filepath.FromSlash(name))
		if filepath.Base(p) == exeName {
			exe = p
		}
		return writeFile(p, data, 0o755)
	}
	switch {
	case strings.HasSuffix(name, ".tar.gz"):
		z, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return "", err
		}
		for t := tar.NewReader(z); ; {
			h, err := t.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return "", err
			}
			if h.Typeflag == tar.TypeReg {
				if err := write(h.Name, t); err != nil {
					return "", err
				}
			}
		}
	case strings.HasSuffix(name, ".zip"):
		z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return "", err
		}
		for _, f := range z.File {
			if !f.Mode().IsRegular() {
				continue
			}
			r, err := f.Open()
			if err != nil {
				return "", err
			}
			err = write(f.Name, r)
			r.Close()
			if err != nil {
				return "", err
			}
		}
	default:
		if err := write(name, bytes.NewReader(data)); err != nil {
			return "", err
		}
	}
	if exe == "" {
		return "", errors.New("there is no program in " + name)
	}
	return exe, nil
}
