// pack compresses the program for the server, makes the icon and the version of the Windows app, and turns the plain
// binaries into the downloads: a tar.gz per Linux architecture and one universal .app for macOS. The same input always gives the same bytes, on every system, so
// anybody can check a release.
//
//	pack agent <binary> <gz file>
//	pack resources <version> <object file>
//	pack downloads <version> <dist> <folder with linux-amd64, linux-arm64, mac-amd64, mac-arm64>
package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"log"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	if os.Args[1] == "agent" {
		var b bytes.Buffer
		z, err := gzip.NewWriterLevel(&b, gzip.BestCompression)
		check(err)
		_, err = z.Write(read(os.Args[2]))
		check(err)
		check(z.Close())
		check(os.WriteFile(os.Args[3], b.Bytes(), 0o644))
		return
	}
	if os.Args[1] == "resources" {
		check(os.WriteFile(os.Args[3], resources(os.Args[2]), 0o644))
		return
	}
	version, dist, from := os.Args[2], os.Args[3], os.Args[4]
	for _, arch := range []string{"amd64", "arm64"} {
		var b bytes.Buffer
		z := gzip.NewWriter(&b)
		t := tar.NewWriter(z)
		data := read(filepath.Join(from, "linux-"+arch))
		check(t.WriteHeader(&tar.Header{Name: "wirepaste", Mode: 0o755, Size: int64(len(data)), Format: tar.FormatUSTAR}))
		_, err := t.Write(data)
		check(err)
		check(t.Close())
		check(z.Close())
		check(os.WriteFile(filepath.Join(dist, "wirepaste-linux-"+arch+".tar.gz"), b.Bytes(), 0o644))
	}

	var b bytes.Buffer
	z := zip.NewWriter(&b)
	add := func(name string, mode os.FileMode, data []byte) {
		h := &zip.FileHeader{Name: "wirepaste.app/Contents/" + name, Method: zip.Deflate}
		h.SetMode(mode)
		w, err := z.CreateHeader(h)
		check(err)
		_, err = w.Write(data)
		check(err)
	}
	plist := string(read("assets/Info.plist"))
	add("Info.plist", 0o644, []byte(strings.Replace(plist, "{{VERSION}}", strings.TrimPrefix(version, "v"), 1)))
	add("MacOS/wirepaste", 0o755, universal(read(filepath.Join(from, "mac-amd64")), read(filepath.Join(from, "mac-arm64"))))
	check(z.Close())
	check(os.WriteFile(filepath.Join(dist, "wirepaste-mac.zip"), b.Bytes(), 0o644))
}

// universal does what Apple's lipo does: a small table of contents in front of one program per processor.
func universal(programs ...[]byte) []byte {
	const align = 14 // 2^14, the page size of Apple silicon
	out := make([]byte, 1<<align)
	head := []uint32{0xcafebabe, uint32(len(programs))}
	for _, p := range programs {
		out = append(out, make([]byte, -len(out)&(1<<align-1))...)
		cpu, subtype := binary.LittleEndian.Uint32(p[4:]), binary.LittleEndian.Uint32(p[8:])
		head = append(head, cpu, subtype, uint32(len(out)), uint32(len(p)), align)
		out = append(out, p...)
	}
	for i, v := range head {
		binary.BigEndian.PutUint32(out[i*4:], v)
	}
	return out
}

func read(p string) []byte {
	data, err := os.ReadFile(p)
	check(err)
	return data
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
