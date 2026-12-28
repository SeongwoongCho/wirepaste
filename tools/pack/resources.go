package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"strings"
	"unicode/utf16"
)

// What Windows shows of a program comes from its resources: the icon, the name and the version. The linker of Go takes
// them from an object file next to the source.

type resource struct {
	kind, id int
	data     []byte
}

const (
	kindIcon, kindIconGroup, kindVersion, kindManifest = 3, 14, 16, 24

	english = 0x409
)

// The app knows about screens with different scales, and runs with the rights of the user.
const manifest = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
<compatibility xmlns="urn:schemas-microsoft-com:compatibility.v1"><application><supportedOS Id="{8e0f7a12-bfb3-4fe8-b9a5-48fd50a15a9a}"/></application></compatibility>
<application xmlns="urn:schemas-microsoft-com:asm.v3"><windowsSettings>
<dpiAware xmlns="http://schemas.microsoft.com/SMI/2005/WindowsSettings">true/pm</dpiAware>
<dpiAwareness xmlns="http://schemas.microsoft.com/SMI/2016/WindowsSettings">PerMonitorV2</dpiAwareness>
</windowsSettings></application>
<trustInfo xmlns="urn:schemas-microsoft-com:asm.v3"><security><requestedPrivileges><requestedExecutionLevel level="asInvoker" uiAccess="false"/></requestedPrivileges></security></trustInfo>
</assembly>
`

func resources(version string) []byte {
	var list []resource
	group := pack16(0, 1, uint16(len(iconSizes)))
	for i, size := range iconSizes {
		data := icon(size)
		list = append(list, resource{kindIcon, i + 1, data})
		group = append(group, byte(size), byte(size), 0, 0) // 256 is written as 0
		group = append(group, pack16(1, 32)...)
		group = binary.LittleEndian.AppendUint32(group, uint32(len(data)))
		group = append(group, pack16(uint16(i+1))...)
	}
	return object(append(list, resource{kindIconGroup, 1, group}, resource{kindVersion, 1, versionInfo(version)},
		resource{kindManifest, 1, []byte(manifest)}))
}

func pack16(values ...uint16) (b []byte) {
	for _, v := range values {
		b = binary.LittleEndian.AppendUint16(b, v)
	}
	return b
}

func pack32(values ...uint32) (b []byte) {
	for _, v := range values {
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	return b
}

func align(b []byte, n int) []byte { return append(b, make([]byte, (n-len(b)%n)%n)...) }

// object writes a COFF file with one section. The list has to be in order: by kind, then by id.
func object(list []resource) []byte {
	const directory, entry, leaf, sub = 16, 8, 16, 1 << 31
	var kinds [][]resource
	for i, r := range list {
		if i == 0 || list[i-1].kind != r.kind {
			kinds = append(kinds, nil)
		}
		kinds[len(kinds)-1] = append(kinds[len(kinds)-1], r)
	}
	// Three levels of folders, for the kind, the id and the language, then where the data is, then the data.
	names := directory + entry*len(kinds)
	languages := names + directory*len(kinds) + entry*len(list)
	leaves := languages + (directory+entry)*len(list)
	folder := func(entries int) []byte { return append(make([]byte, 12), pack16(0, uint16(entries))...) }
	top, middle, bottom, where := folder(len(kinds)), []byte{}, []byte{}, []byte{}
	data := make([]byte, 0)
	var moves []uint32 // places that hold an address
	n := 0
	for _, kind := range kinds {
		top = append(top, pack32(uint32(kind[0].kind), uint32(names+len(middle))|sub)...)
		middle = append(middle, folder(len(kind))...)
		for _, r := range kind {
			middle = append(middle, pack32(uint32(r.id), uint32(languages+len(bottom))|sub)...)
			bottom = append(append(bottom, folder(1)...), pack32(english, uint32(leaves+leaf*n))...)
			moves = append(moves, uint32(leaves+leaf*n))
			where = append(where, pack32(uint32(leaves+leaf*len(list)+len(data)), uint32(len(r.data)), 0, 0)...)
			data = align(append(data, r.data...), 8)
			n++
		}
	}
	section := bytes.Join([][]byte{top, middle, bottom, where, data}, nil)

	const headers = 20 + 40
	symbols := headers + len(section) + 10*len(moves)
	out := pack16(0x8664, 1)
	out = append(out, pack32(0, uint32(symbols), 1)...)
	out = append(out, pack16(0, 0)...)
	out = append(out, ".rsrc\x00\x00\x00"...)
	out = append(out, pack32(0, 0, uint32(len(section)), headers, uint32(headers+len(section)), 0)...)
	out = append(out, pack16(uint16(len(moves)), 0)...)
	out = append(out, pack32(0x40000040)...) // initialized data, readable
	out = append(out, section...)
	for _, at := range moves {
		out = append(append(out, pack32(at, 0)...), pack16(3)...) // relative to the start of the program
	}
	out = append(append(out, ".rsrc\x00\x00\x00"...), pack32(0)...)
	out = append(append(out, pack16(1, 0)...), 3, 0)
	return append(out, pack32(4)...) // no long names
}

// versionInfo is what the properties of the file and the Task Manager show.
func versionInfo(version string) []byte {
	var n [4]uint16
	fmt.Sscanf(version, "v%d.%d.%d", &n[0], &n[1], &n[2])
	text := func(s string) []byte { return pack16(append(utf16.Encode([]rune(s)), 0)...) }
	node := func(key string, words int, isText uint16, value []byte, children ...[]byte) []byte {
		b := align(append(pack16(0, uint16(words), isText), text(key)...), 4)
		b = append(b, value...)
		for _, c := range children {
			b = append(align(b, 4), c...)
		}
		binary.LittleEndian.PutUint16(b, uint16(len(b)))
		return b
	}
	str := func(key, value string) []byte { return node(key, len(utf16.Encode([]rune(value)))+1, 1, text(value)) }
	high, low := uint32(n[0])<<16|uint32(n[1]), uint32(n[2])<<16|uint32(n[3])
	fixed := pack32(0xFEEF04BD, 0x10000, high, low, high, low, 0x3F, 0, 0x40004, 1, 0, 0, 0)
	return node("VS_VERSION_INFO", len(fixed), 0, fixed,
		node("StringFileInfo", 0, 1, nil, node("040904b0", 0, 1, nil,
			str("FileDescription", "wirepaste"), str("FileVersion", strings.TrimPrefix(version, "v")),
			str("LegalCopyright", "MIT License"), str("ProductName", "wirepaste"),
			str("ProductVersion", strings.TrimPrefix(version, "v")))),
		node("VarFileInfo", 0, 1, nil, node("Translation", 4, 0, pack16(english, 0x4B0))))
}

// ---- the icon

var iconSizes = []int{16, 20, 24, 32, 40, 48, 64, 256}

// icon draws the cable of the window: the same curve as in ui.html, a little larger. It only uses whole numbers, so
// that every computer draws the same.
func icon(size int) []byte {
	const (
		unit  = 1 << 10 // of the 32 x 32 grid that the points are on
		steps = 64
		fine  = 8 // samples per pixel, in each direction
		half  = 11 * unit / 4
	)
	points := [4][2]int{{5, 8}, {5, 28}, {27, 28}, {27, 8}}
	var curve [steps + 1][2]int
	for i := range curve {
		a, b := steps-i, i
		for axis := range 2 {
			p := func(n int) int { return points[n][axis] * unit }
			curve[i][axis] = (a*a*a*p(0) + 3*a*a*b*p(1) + 3*a*b*b*p(2) + b*b*b*p(3)) / (steps * steps * steps)
		}
	}
	covered := func(x, y int) bool {
		for i := 1; i < len(curve); i++ {
			ax, ay := curve[i-1][0], curve[i-1][1]
			dx, dy := curve[i][0]-ax, curve[i][1]-ay
			along, length := (x-ax)*dx+(y-ay)*dy, dx*dx+dy*dy
			along = max(0, min(along, length))
			ex, ey := x-ax-dx*along/length, y-ay-dy*along/length
			if ex*ex+ey*ey <= half*half {
				return true
			}
		}
		return false
	}
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	for y := range size {
		for x := range size {
			hits := 0
			for s := range fine * fine {
				if covered((2*(x*fine+s%fine)+1)*32*unit/(2*fine*size), (2*(y*fine+s/fine)+1)*32*unit/(2*fine*size)) {
					hits++
				}
			}
			if hits > 0 {
				img.SetNRGBA(x, y, color.NRGBA{0xd9, 0x48, 0x1f, uint8(hits * 255 / (fine * fine))})
			}
		}
	}
	if size == 256 {
		var b bytes.Buffer
		check(png.Encode(&b, img))
		return b.Bytes()
	}
	// The older form: a bitmap from the bottom up, and a mask that nothing reads any more.
	b := pack32(40, uint32(size), uint32(2*size))
	b = append(b, pack16(1, 32)...)
	b = append(b, make([]byte, 24)...)
	for y := size - 1; y >= 0; y-- {
		for x := range size {
			c := img.NRGBAAt(x, y)
			b = append(b, c.B, c.G, c.R, c.A)
		}
	}
	return append(b, make([]byte, (size+31)/32*4*size)...)
}
