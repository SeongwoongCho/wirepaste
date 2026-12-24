package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"math/bits"
	"os"
	"path/filepath"
	"strings"
)

var pngMagic = []byte("\x89PNG\r\n\x1a\n")

// fileType goes by the name, because the answer has to be quick.
func fileType(p string) string {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	}
	return ""
}

// Limits, so that a damaged or hostile clipboard cannot use up the memory.
const (
	maxFile   = 50 << 20
	maxPixels = 100_000_000
	maxSide   = 4000 // photos are halved until they fit; Claude looks at far fewer pixels anyway
)

var errTooBig = errors.New("the image is too big")

func readImageFile(p string) ([]byte, error) {
	if st, err := os.Stat(p); err != nil {
		return nil, err
	} else if !st.Mode().IsRegular() {
		return nil, errors.New("not a file: " + p)
	} else if st.Size() > maxFile {
		return nil, errTooBig
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	return readable(data)
}

// imageType recognises the formats that Claude Code takes as they are. A photo stays a small JPEG that way.
func imageType(data []byte) string {
	for magic, mime := range map[string]string{string(pngMagic): "image/png", "\xff\xd8\xff": "image/jpeg", "GIF8": "image/gif"} {
		if bytes.HasPrefix(data, []byte(magic)) {
			return mime
		}
	}
	return ""
}

// readable returns the picture unchanged if Claude Code can read it, or else as PNG.
func readable(data []byte) ([]byte, error) {
	if len(data) > maxFile {
		return nil, errTooBig
	}
	if imageType(data) != "" {
		return data, nil
	}
	return asPNG(data)
}

// asPNG is for Codex, which takes nothing else from the clipboard.
func asPNG(data []byte) ([]byte, error) {
	if imageType(data) == "image/png" {
		return data, nil
	}
	size, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if size.Width*size.Height > maxPixels {
		return nil, errTooBig
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	return encodePNG(upright(shrink(img), orientation(data)))
}

// orientation reads which way up a phone or camera held a JPEG: 1 to 8, as in the Exif standard.
func orientation(jpeg []byte) int {
	for at := 2; at+4 <= len(jpeg) && jpeg[at] == 0xff && jpeg[at+1] != 0xda; { // up to the picture itself
		size := int(binary.BigEndian.Uint16(jpeg[at+2:]))
		part := jpeg[at+4 : max(at+4, min(at+2+size, len(jpeg)))]
		at += 2 + size
		tiff, ok := bytes.CutPrefix(part, []byte("Exif\x00\x00"))
		if !ok || len(tiff) < 10 {
			continue
		}
		var order binary.ByteOrder = binary.BigEndian
		if tiff[0] == 'I' {
			order = binary.LittleEndian
		}
		first := int(order.Uint32(tiff[4:]))
		if first < 8 || first+2 > len(tiff) {
			return 1
		}
		entries := tiff[first+2:]
		for n := int(order.Uint16(tiff[first:])); n > 0 && len(entries) >= 12; n-- {
			if v := int(order.Uint16(entries[8:])); order.Uint16(entries) == 0x112 && v >= 1 && v <= 8 {
				return v
			}
			entries = entries[12:]
		}
		return 1
	}
	return 1
}

func upright(img image.Image, orientation int) image.Image {
	if orientation == 1 {
		return img
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	turned := image.NewRGBA(image.Rect(0, 0, w, h))
	if orientation >= 5 {
		turned = image.NewRGBA(image.Rect(0, 0, h, w))
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			to := [...]image.Point{2: {w - 1 - x, y}, 3: {w - 1 - x, h - 1 - y}, 4: {x, h - 1 - y},
				5: {y, x}, 6: {h - 1 - y, x}, 7: {h - 1 - y, w - 1 - x}, 8: {y, w - 1 - x}}[orientation]
			turned.Set(to.X, to.Y, img.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	return turned
}

func halve(img image.Image) image.Image {
	b := img.Bounds()
	small := image.NewRGBA(image.Rect(0, 0, b.Dx()/2, b.Dy()/2))
	for y := 0; y < b.Dy()/2; y++ {
		for x := 0; x < b.Dx()/2; x++ {
			var sum [4]uint32
			for i := 0; i < 4; i++ {
				r, g, b, a := img.At(b.Min.X+2*x+i%2, b.Min.Y+2*y+i/2).RGBA()
				sum[0], sum[1], sum[2], sum[3] = sum[0]+r, sum[1]+g, sum[2]+b, sum[3]+a
			}
			small.SetRGBA(x, y, color.RGBA{uint8(sum[0] >> 10), uint8(sum[1] >> 10), uint8(sum[2] >> 10), uint8(sum[3] >> 10)})
		}
	}
	return small
}

func shrink(img image.Image) image.Image {
	for b := img.Bounds(); max(b.Dx(), b.Dy()) > maxSide && min(b.Dx(), b.Dy()) > 1; b = img.Bounds() {
		img = halve(img)
	}
	return img
}

func encodePNG(img image.Image) ([]byte, error) {
	img = shrink(img)
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	err := enc.Encode(&buf, img)
	return buf.Bytes(), err
}

// decodeDIB reads the bitmap format of the Windows clipboard (CF_DIB).
func decodeDIB(d []byte) (image.Image, error) {
	bad := errors.New("unsupported bitmap in the clipboard")
	if len(d) < 40 {
		return nil, bad
	}
	u32 := func(off int) uint32 { return binary.LittleEndian.Uint32(d[off:]) }
	header := int(u32(0))
	w, h := int(int32(u32(4))), int(int32(u32(8)))
	depth := int(binary.LittleEndian.Uint16(d[14:]))
	compression, used := u32(16), int(u32(32))
	topDown := h < 0
	if topDown {
		h = -h
	}
	switch depth {
	case 1, 4, 8, 16, 24, 32:
	default:
		return nil, bad
	}
	if header < 40 || header > 1024 || w <= 0 || h <= 0 || w > 1<<16 || h > 1<<16 || w*h > maxPixels {
		return nil, bad
	}
	off := header
	red, green, blue := uint32(0xff0000), uint32(0xff00), uint32(0xff)
	if depth == 16 {
		red, green, blue = 0x7c00, 0x3e0, 0x1f
	}
	const rgb, bitfields = 0, 3
	switch {
	case compression == bitfields && (depth == 16 || depth == 32):
		if len(d) < 52 {
			return nil, bad
		}
		red, green, blue = u32(40), u32(44), u32(48)
		if header == 40 {
			off += 12
		}
	case compression != rgb:
		return nil, bad
	}
	var palette []color.RGBA
	if depth <= 8 {
		if used == 0 {
			used = 1 << depth
		}
	} else if used > 256 {
		return nil, bad
	}
	if used < 0 || used > 256 || len(d) < off+used*4 {
		return nil, bad
	}
	for i := 0; i < used; i++ {
		c := d[off+i*4:]
		palette = append(palette, color.RGBA{c[2], c[1], c[0], 255})
	}
	off += used * 4
	stride := (w*depth + 31) / 32 * 4
	if len(d) < off+stride*h {
		return nil, bad
	}
	channel := func(v, mask uint32) uint8 {
		if mask == 0 {
			return 0
		}
		shift := bits.TrailingZeros32(mask)
		return uint8(uint64(v&mask>>shift) * 255 / uint64(mask>>shift))
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		src := h - 1 - y
		if topDown {
			src = y
		}
		row := d[off+src*stride:]
		for x := 0; x < w; x++ {
			c := color.RGBA{A: 255} // the fourth byte is not reliable as alpha here
			switch depth {
			case 32, 16:
				v := uint32(0)
				if depth == 32 {
					v = binary.LittleEndian.Uint32(row[x*4:])
				} else {
					v = uint32(binary.LittleEndian.Uint16(row[x*2:]))
				}
				c.R, c.G, c.B = channel(v, red), channel(v, green), channel(v, blue)
			case 24:
				c.B, c.G, c.R = row[x*3], row[x*3+1], row[x*3+2]
			case 8, 4, 1:
				per := 8 / depth
				i := int(row[x/per]>>(8-depth*(x%per+1))) & (1<<depth - 1)
				if i < len(palette) {
					c = palette[i]
				}
			}
			img.SetRGBA(x, y, c)
		}
	}
	return img, nil
}
