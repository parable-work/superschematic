package rowrefs

import (
	"encoding/binary"
	"testing"
)

func pngHeaderBytes(width, height uint32) []byte {
	b := make([]byte, 24)
	copy(b, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 13, 'I', 'H', 'D', 'R'})
	binary.BigEndian.PutUint32(b[16:20], width)
	binary.BigEndian.PutUint32(b[20:24], height)
	return b
}

func jpegSOFHeaderBytes(width, height uint16) []byte {
	return []byte{
		0xff, 0xd8,
		0xff, 0xe0, 0x00, 0x02,
		0xff, 0xc0, 0x00, 0x0b, 0x08,
		byte(height >> 8), byte(height),
		byte(width >> 8), byte(width),
		0x01, 0x01, 0x11, 0x00,
		0xff, 0xd9,
	}
}

func gifHeaderBytes(width, height uint16) []byte {
	b := make([]byte, 10)
	copy(b, "GIF89a")
	binary.LittleEndian.PutUint16(b[6:8], width)
	binary.LittleEndian.PutUint16(b[8:10], height)
	return b
}

func webpVP8XHeaderBytes(width, height uint32) []byte {
	b := make([]byte, 30)
	copy(b[0:4], "RIFF")
	copy(b[8:12], "WEBP")
	copy(b[12:16], "VP8X")
	w := width - 1
	h := height - 1
	b[24], b[25], b[26] = byte(w), byte(w>>8), byte(w>>16)
	b[27], b[28], b[29] = byte(h), byte(h>>8), byte(h>>16)
	return b
}

func ftypHeaderBytes(major, compat string) []byte {
	size := 16 + len(compat)
	b := make([]byte, size)
	binary.BigEndian.PutUint32(b[0:4], uint32(size))
	copy(b[4:8], "ftyp")
	copy(b[8:12], major)
	copy(b[16:], compat)
	return b
}

func TestSniffMediaType(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"jpeg", jpegSOFHeaderBytes(320, 240), "image/jpeg"},
		{"png", pngHeaderBytes(640, 480), "image/png"},
		{"gif", gifHeaderBytes(100, 50), "image/gif"},
		{"webp", webpVP8XHeaderBytes(800, 600), "image/webp"},
		{"avif", ftypHeaderBytes("avif", "mif1"), "image/avif"},
		{"mp4", ftypHeaderBytes("isom", "mp41"), "video/mp4"},
		{"mov", ftypHeaderBytes("qt  ", ""), "video/quicktime"},
		{"mp3", []byte{0x49, 0x44, 0x33, 0x03, 0x00}, "audio/mpeg"},
		{"ogg", []byte("OggS\x00\x02"), "audio/ogg"},
		{"wav", []byte("RIFF\x24\x00\x00\x00WAVEfmt "), "audio/wav"},
		{"flac", []byte("fLaC\x00\x00\x00\x22"), "audio/flac"},
		{"pdf", []byte("%PDF-1.7\n"), "application/pdf"},
		{"zip", []byte{0x50, 0x4b, 0x03, 0x04, 0x14, 0x00}, "application/zip"},
		{"text", []byte("Hello, plain UTF-8 text!\n"), "text/plain"},
		{"svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><circle r="5"/></svg>`), "image/svg+xml"},
	}
	for _, tc := range cases {
		if got := SniffMediaType(tc.data); got != tc.want {
			t.Errorf("%s: SniffMediaType = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestBlockedExecutablesAndHTMLRefused(t *testing.T) {
	blocked := map[string][]byte{
		"elf":     {0x7f, 'E', 'L', 'F', 2, 1, 1, 0},
		"pe":      {'M', 'Z', 0x90, 0x00, 0x03, 0x00},
		"macho":   {0xcf, 0xfa, 0xed, 0xfe, 0x0c, 0x00},
		"html":    []byte("<!DOCTYPE html><html><script>alert(1)</script></html>"),
		"shebang": []byte("#!/bin/sh\nrm -rf /\n"),
	}
	for name, data := range blocked {
		sniffed := SniffMediaType(data)
		if !IsBlockedMediaType(sniffed) {
			t.Errorf("%s: sniffed %q not flagged as blocked", name, sniffed)
		}
		if IsSniffedMediaTypeCompatible("image/png", sniffed, []string{"image/*"}) {
			t.Errorf("%s: spoofed image/png unexpectedly accepted", name)
		}
		if IsSniffedMediaTypeCompatible("application/pdf", sniffed, []string{"application/pdf"}) {
			t.Errorf("%s: spoofed application/pdf unexpectedly accepted", name)
		}
	}
}

func TestSVGActiveContentDetection(t *testing.T) {
	if HasSVGActiveContent([]byte(`<svg><circle cx="5" cy="5" r="4"/></svg>`)) {
		t.Error("benign SVG flagged as active")
	}
	for _, bad := range []string{
		`<svg><script>alert(1)</script></svg>`,
		`<svg onload="alert(1)"></svg>`,
		`<svg><a href="javascript:alert(1)">x</a></svg>`,
		`<svg><a href="&#x6a;avascript:alert(1)">x</a></svg>`,
		`<svg><foreignObject><body/></foreignObject></svg>`,
	} {
		if !HasSVGActiveContent([]byte(bad)) {
			t.Errorf("active SVG not detected: %s", bad)
		}
	}
}

func TestReadImageDimensionsHeaderOnly(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		w, h int
	}{
		{"png", pngHeaderBytes(640, 480), 640, 480},
		{"jpeg", jpegSOFHeaderBytes(1920, 1080), 1920, 1080},
		{"gif", gifHeaderBytes(120, 90), 120, 90},
		{"webp_vp8x", webpVP8XHeaderBytes(4096, 2160), 4096, 2160},
		{"bomb_png", pngHeaderBytes(50_000, 50_000), 50_000, 50_000},
	}
	for _, tc := range cases {
		dims, ok := ReadImageDimensions(tc.data)
		if !ok || dims.Width != tc.w || dims.Height != tc.h {
			t.Errorf("%s: ReadImageDimensions = (%+v, %v), want (%dx%d, true)", tc.name, dims, ok, tc.w, tc.h)
		}
	}
	bomb, _ := ReadImageDimensions(pngHeaderBytes(50_000, 50_000))
	if int64(bomb.Width)*int64(bomb.Height) <= DefaultMaxImagePixels {
		t.Errorf("bomb pixels %d did not exceed default cap %d", int64(bomb.Width)*int64(bomb.Height), DefaultMaxImagePixels)
	}
}
