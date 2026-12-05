package rowrefs

import (
	"bytes"
	"encoding/binary"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Zero-dependency magic-byte media sniffer and header-only image dimension
// reader (#933, D154), matching runtime/http/typescript/src/media-sniff.ts
// and runtime/http/rust/src/orm/rowfeatures/media_sniff.rs.

// ImageDimensions holds pixel dimensions parsed strictly from image headers
// without decoding pixels.
type ImageDimensions struct {
	Width  int
	Height int
}

// DefaultMaxImagePixels is the 25 MP decompression-bomb cap (#933).
const DefaultMaxImagePixels int64 = 25_000_000

// SniffHeaderBytes is the leading byte window captured for magic-byte
// verification and header-only image dimension inspection.
const SniffHeaderBytes = 65_536

var blockedActiveOrExec = map[string]bool{
	"application/x-elf":                             true,
	"application/vnd.microsoft.portable-executable": true,
	"application/x-mach-binary":                     true,
	"application/x-executable":                      true,
	"text/html":                                     true,
	"text/javascript":                               true,
	"application/javascript":                        true,
}

func isPlainUTF8Text(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	end := len(data)
	if end >= 1024 {
		for k := 1; k <= 3 && end-k >= 0; k++ {
			b := data[end-k]
			if b&0xc0 != 0x80 {
				if b&0x80 != 0 {
					end -= k
				}
				break
			}
		}
	}
	slice := data[:end]
	for _, b := range slice {
		if b == 0 {
			return false
		}
		if b < 0x20 && b != '\t' && b != '\n' && b != '\v' && b != '\f' && b != '\r' && b != 0x1b {
			return false
		}
	}
	return utf8.Valid(slice)
}

func sniffISOBMFF(data []byte) string {
	if len(data) < 12 || string(data[4:8]) != "ftyp" {
		return ""
	}
	boxSize := int(binary.BigEndian.Uint32(data[0:4]))
	limit := min(len(data), 64)
	if boxSize >= 12 && boxSize < len(data) {
		limit = boxSize
	} else if boxSize >= 12 {
		limit = len(data)
	}
	brands := []string{string(data[8:12])}
	for off := 16; off+4 <= limit; off += 4 {
		brands = append(brands, string(data[off:off+4]))
	}
	for _, b := range brands {
		if b == "avif" || b == "avis" {
			return "image/avif"
		}
	}
	for _, b := range brands {
		if b == "heic" || b == "heix" || b == "hevc" || b == "mif1" || b == "msf1" {
			return "image/heic"
		}
	}
	switch brands[0] {
	case "qt  ":
		return "video/quicktime"
	case "M4A ":
		return "audio/mp4"
	}
	return "video/mp4"
}

func sniffZip(data []byte) string {
	sample := data[:min(len(data), 4096)]
	switch {
	case bytes.Contains(sample, []byte("word/")):
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case bytes.Contains(sample, []byte("xl/")):
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case bytes.Contains(sample, []byte("ppt/")):
		return "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	default:
		return "application/zip"
	}
}

func sniffMarkup(data []byte) string {
	start := 0
	if len(data) >= 3 && data[0] == 0xef && data[1] == 0xbb && data[2] == 0xbf {
		start = 3
	}
	for start < len(data) && (data[start] == ' ' || data[start] == '\t' || data[start] == '\n' || data[start] == '\r') {
		start++
	}
	if start >= len(data) || data[start] != '<' {
		return ""
	}
	head := strings.ToLower(string(data[start:min(len(data), start+2048)]))
	for _, p := range []string{
		"<!doctype html", "<html", "<head", "<body", "<script",
		"<iframe", "<object", "<embed", "<style", "<title",
		"<meta", "<link", "<div", "<form", "<a ", "<img ",
	} {
		if strings.HasPrefix(head, p) {
			return "text/html"
		}
	}
	if strings.HasPrefix(head, "<svg") {
		return "image/svg+xml"
	}
	if strings.HasPrefix(head, "<?xml") {
		if strings.Contains(head, "<svg") {
			return "image/svg+xml"
		}
		if strings.Contains(head, "<!doctype html") || strings.Contains(head, "<html") || strings.Contains(head, "<script") {
			return "text/html"
		}
		return "application/xml"
	}
	return ""
}

// SniffMediaType detects a file's media type from its leading bytes without
// external dependencies (#933). Explicitly detects executables and HTML/SVG
// markup so spoofed uploads cannot pass as images or documents.
func SniffMediaType(data []byte) string {
	if len(data) == 0 {
		return "application/octet-stream"
	}
	// 1. Executables and scripts.
	if bytes.HasPrefix(data, []byte{0x7f, 'E', 'L', 'F'}) {
		return "application/x-elf"
	}
	if bytes.HasPrefix(data, []byte{0xfe, 0xed, 0xfa, 0xce}) ||
		bytes.HasPrefix(data, []byte{0xce, 0xfa, 0xed, 0xfe}) ||
		bytes.HasPrefix(data, []byte{0xfe, 0xed, 0xfa, 0xcf}) ||
		bytes.HasPrefix(data, []byte{0xcf, 0xfa, 0xed, 0xfe}) ||
		bytes.HasPrefix(data, []byte{0xbe, 0xba, 0xfe, 0xca}) {
		return "application/x-mach-binary"
	}
	if bytes.HasPrefix(data, []byte{0xca, 0xfe, 0xba, 0xbe}) && len(data) >= 8 && binary.BigEndian.Uint32(data[4:8]) < 32 {
		return "application/x-mach-binary"
	}
	if bytes.HasPrefix(data, []byte{'M', 'Z'}) && len(data) >= 4 {
		if len(data) >= 64 {
			peOff := int(binary.LittleEndian.Uint32(data[60:64]))
			if peOff >= 0 && peOff+4 <= len(data) && string(data[peOff:peOff+4]) == "PE\x00\x00" {
				return "application/vnd.microsoft.portable-executable"
			}
		}
		if !isPlainUTF8Text(data) {
			return "application/vnd.microsoft.portable-executable"
		}
	}
	if bytes.HasPrefix(data, []byte{'#', '!'}) {
		return "application/x-executable"
	}

	// 2. Images.
	if bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}) {
		return "image/png"
	}
	if bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}) {
		return "image/jpeg"
	}
	if bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")) {
		return "image/gif"
	}
	if len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	if bytes.HasPrefix(data, []byte{0x49, 0x49, 0x2a, 0x00}) || bytes.HasPrefix(data, []byte{0x4d, 0x4d, 0x00, 0x2a}) {
		return "image/tiff"
	}
	if bytes.HasPrefix(data, []byte{0x00, 0x00, 0x01, 0x00}) {
		return "image/x-icon"
	}
	if len(data) >= 18 && data[0] == 'B' && data[1] == 'M' {
		dib := binary.LittleEndian.Uint32(data[14:18])
		switch dib {
		case 12, 40, 52, 56, 108, 124:
			return "image/bmp"
		}
	}
	if len(data) >= 3 && data[0] == 'P' && (data[1] == '2' || data[1] == '5') && (data[2] == '\n' || data[2] == '\r' || data[2] == ' ' || data[2] == '\t') {
		return "image/x-portable-graymap"
	}

	// 3. ISO-BMFF containers.
	if iso := sniffISOBMFF(data); iso != "" {
		return iso
	}

	// 4. Audio and video containers.
	if len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WAVE" {
		return "audio/wav"
	}
	if bytes.HasPrefix(data, []byte("OggS")) {
		return "audio/ogg"
	}
	if bytes.HasPrefix(data, []byte("fLaC")) {
		return "audio/flac"
	}
	if bytes.HasPrefix(data, []byte("ID3")) || (len(data) >= 2 && data[0] == 0xff && (data[1] == 0xfb || data[1] == 0xf3 || data[1] == 0xf2 || data[1] == 0xfa || data[1] == 0xe3 || data[1] == 0xe2)) {
		return "audio/mpeg"
	}
	if bytes.HasPrefix(data, []byte{0x1a, 0x45, 0xdf, 0xa3}) {
		sample := strings.ToLower(string(data[:min(len(data), 4096)]))
		if strings.Contains(sample, "webm") {
			return "video/webm"
		}
		return "video/x-matroska"
	}

	// 5. Documents and archives.
	if bytes.HasPrefix(data, []byte("%PDF-")) {
		return "application/pdf"
	}
	if bytes.HasPrefix(data, []byte{'P', 'K', 0x03, 0x04}) || bytes.HasPrefix(data, []byte{'P', 'K', 0x05, 0x06}) || bytes.HasPrefix(data, []byte{'P', 'K', 0x07, 0x08}) {
		return sniffZip(data)
	}
	if bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
		return "application/gzip"
	}

	// 6. Markup.
	if markup := sniffMarkup(data); markup != "" {
		return markup
	}

	// 7. Plain UTF-8 text.
	if isPlainUTF8Text(data) {
		return "text/plain"
	}
	return "application/octet-stream"
}

var (
	hexEntityRe   = regexp.MustCompile(`(?i)&#x([0-9a-f]+);?`)
	decEntityRe   = regexp.MustCompile(`&#([0-9]+);?`)
	svgScriptRe   = regexp.MustCompile(`<script[\s/>]`)
	svgEventRe    = regexp.MustCompile(`\son[a-z]+\s*=`)
	svgProtoRe    = regexp.MustCompile(`javascript\s*:|vbscript\s*:|data\s*:\s*text/html`)
	svgActiveElRe = regexp.MustCompile(`<(foreignobject|iframe|embed|object)[\s/>]`)
)

func decodeNumericEntities(s string) string {
	s = hexEntityRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := hexEntityRe.FindStringSubmatch(m)
		if len(sub) < 2 {
			return ""
		}
		v, err := strconv.ParseInt(sub[1], 16, 32)
		if err != nil || v <= 0 || v > utf8.MaxRune {
			return ""
		}
		return string(rune(v))
	})
	return decEntityRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := decEntityRe.FindStringSubmatch(m)
		if len(sub) < 2 {
			return ""
		}
		v, err := strconv.ParseInt(sub[1], 10, 32)
		if err != nil || v <= 0 || v > utf8.MaxRune {
			return ""
		}
		return string(rune(v))
	})
}

// HasSVGActiveContent reports whether an SVG payload contains scripts,
// event handlers, or active content (#933).
func HasSVGActiveContent(data []byte) bool {
	normalized := strings.ToLower(decodeNumericEntities(string(data)))
	if svgScriptRe.MatchString(normalized) || svgEventRe.MatchString(normalized) || svgActiveElRe.MatchString(normalized) {
		return true
	}
	var compact strings.Builder
	compact.Grow(len(normalized))
	for _, r := range normalized {
		if r >= 0x20 || r == ' ' {
			compact.WriteRune(r)
		}
	}
	return svgProtoRe.MatchString(compact.String())
}

// IsBlockedMediaType reports whether mediaType is an executable or active
// HTML/JS signature.
func IsBlockedMediaType(mediaType string) bool {
	return blockedActiveOrExec[strings.ToLower(mediaType)]
}

// IsSniffedMediaTypeCompatible checks whether sniffed bytes match both the
// declared media type and the table's allowed media types (#933).
func IsSniffedMediaTypeCompatible(declared, sniffed string, allowed []string) bool {
	decl := strings.ToLower(declared)
	sn := strings.ToLower(sniffed)

	if blockedActiveOrExec[sn] {
		if decl != sn {
			return false
		}
		for _, entry := range allowed {
			if strings.ToLower(entry) == sn {
				return true
			}
		}
		return false
	}

	if decl == sn {
		return true
	}
	if sn == "text/plain" {
		switch decl {
		case "text/markdown", "text/csv", "text/calendar", "application/json", "application/xml":
			return true
		}
		if strings.HasPrefix(decl, "text/") && decl != "text/html" && decl != "text/javascript" {
			return true
		}
	}
	if sn == "application/xml" && (decl == "text/xml" || decl == "application/xml") {
		return true
	}
	if sn == "application/zip" && (strings.HasPrefix(decl, "application/vnd.openxmlformats-officedocument.") || strings.HasPrefix(decl, "application/vnd.oasis.opendocument.") || decl == "application/epub+zip") {
		return true
	}
	if (sn == "video/mp4" || sn == "video/quicktime" || sn == "audio/mp4") && (decl == "video/mp4" || decl == "video/quicktime" || decl == "audio/mp4") {
		return true
	}
	if sn == "audio/ogg" && (decl == "video/ogg" || decl == "application/ogg") {
		return true
	}
	if sn == "audio/wav" && (decl == "audio/x-wav" || decl == "audio/wave") {
		return true
	}
	if sn == "image/jpeg" && decl == "image/jpg" {
		return true
	}
	if sn == "video/webm" && decl == "audio/webm" {
		return true
	}
	return false
}

// ReadImageDimensions parses pixel dimensions strictly from image header
// bytes without decoding pixels (#933). Covers PNG, JPEG, GIF, WebP, and BMP.
func ReadImageDimensions(data []byte) (ImageDimensions, bool) {
	// PNG IHDR.
	if len(data) >= 24 && bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}) && string(data[12:16]) == "IHDR" {
		w := int(binary.BigEndian.Uint32(data[16:20]))
		h := int(binary.BigEndian.Uint32(data[20:24]))
		if w > 0 && h > 0 {
			return ImageDimensions{Width: w, Height: h}, true
		}
		return ImageDimensions{}, false
	}

	// GIF.
	if len(data) >= 10 && (bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a"))) {
		w := int(binary.LittleEndian.Uint16(data[6:8]))
		h := int(binary.LittleEndian.Uint16(data[8:10]))
		if w > 0 && h > 0 {
			return ImageDimensions{Width: w, Height: h}, true
		}
		return ImageDimensions{}, false
	}

	// WebP.
	if len(data) >= 30 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		switch string(data[12:16]) {
		case "VP8 ":
			if data[23] == 0x9d && data[24] == 0x01 && data[25] == 0x2a {
				w := int(binary.LittleEndian.Uint16(data[26:28]) & 0x3fff)
				h := int(binary.LittleEndian.Uint16(data[28:30]) & 0x3fff)
				if w > 0 && h > 0 {
					return ImageDimensions{Width: w, Height: h}, true
				}
			}
		case "VP8L":
			if data[20] == 0x2f {
				bits := binary.LittleEndian.Uint32(data[21:25])
				w := int(bits&0x3fff) + 1
				h := int((bits>>14)&0x3fff) + 1
				if w > 0 && h > 0 {
					return ImageDimensions{Width: w, Height: h}, true
				}
			}
		case "VP8X":
			w := int(uint32(data[24])|uint32(data[25])<<8|uint32(data[26])<<16) + 1
			h := int(uint32(data[27])|uint32(data[28])<<8|uint32(data[29])<<16) + 1
			if w > 0 && h > 0 {
				return ImageDimensions{Width: w, Height: h}, true
			}
		}
		return ImageDimensions{}, false
	}

	// BMP.
	if len(data) >= 26 && data[0] == 'B' && data[1] == 'M' {
		dib := binary.LittleEndian.Uint32(data[14:18])
		if dib >= 40 {
			w := int(int32(binary.LittleEndian.Uint32(data[18:22])))
			h := int(int32(binary.LittleEndian.Uint32(data[22:26])))
			if w < 0 {
				w = -w
			}
			if h < 0 {
				h = -h
			}
			if w > 0 && h > 0 {
				return ImageDimensions{Width: w, Height: h}, true
			}
		} else if dib == 12 {
			w := int(binary.LittleEndian.Uint16(data[18:20]))
			h := int(binary.LittleEndian.Uint16(data[20:22]))
			if w > 0 && h > 0 {
				return ImageDimensions{Width: w, Height: h}, true
			}
		}
		return ImageDimensions{}, false
	}

	// JPEG SOF0..SOF15.
	if len(data) >= 4 && data[0] == 0xff && data[1] == 0xd8 {
		i := 2
		for i+1 < len(data) {
			if data[i] != 0xff {
				i++
				continue
			}
			for i < len(data) && data[i] == 0xff {
				i++
			}
			if i >= len(data) {
				break
			}
			marker := data[i]
			i++
			if marker == 0xd9 || marker == 0xda {
				break
			}
			if marker == 0x01 || (marker >= 0xd0 && marker <= 0xd8) {
				continue
			}
			if i+2 > len(data) {
				break
			}
			segLen := int(binary.BigEndian.Uint16(data[i : i+2]))
			if segLen < 2 {
				break
			}
			isSOF := (marker >= 0xc0 && marker <= 0xc3) ||
				(marker >= 0xc5 && marker <= 0xc7) ||
				(marker >= 0xc9 && marker <= 0xcb) ||
				(marker >= 0xcd && marker <= 0xcf)
			if isSOF {
				if i+7 > len(data) {
					break
				}
				h := int(binary.BigEndian.Uint16(data[i+3 : i+5]))
				w := int(binary.BigEndian.Uint16(data[i+5 : i+7]))
				if w > 0 && h > 0 {
					return ImageDimensions{Width: w, Height: h}, true
				}
				return ImageDimensions{}, false
			}
			i += segLen
		}
	}

	return ImageDimensions{}, false
}
