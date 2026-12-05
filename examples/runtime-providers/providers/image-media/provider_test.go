package imagemedia

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
)

// makeExifJpeg encodes an asymmetric image (red top-left, blue bottom-right)
// and injects an APP1 Exif segment carrying GPS coordinates and Orientation=6
// (90 degrees clockwise).
func makeExifJpeg(t *testing.T, w, h int, orientation uint16) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if y < h/2 && x < w/2 {
				img.SetRGBA(x, y, color.RGBA{R: 250, G: 10, B: 10, A: 255}) // red top-left
			} else {
				img.SetRGBA(x, y, color.RGBA{R: 10, G: 20, B: 245, A: 255}) // blue elsewhere
			}
		}
	}
	var raw bytes.Buffer
	if err := jpeg.Encode(&raw, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	base := raw.Bytes()

	// Build minimal APP1 Exif (little-endian TIFF) with Orientation + GPS marker text.
	var tiff bytes.Buffer
	tiff.WriteString("Exif\x00\x00")
	tiff.Write([]byte{'I', 'I', 0x2a, 0x00})                // little-endian TIFF header
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(8)) // IFD0 offset
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(2)) // 2 entries
	// Entry 1: Orientation (0x0112), SHORT (3), count 1, value orientation
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0x0112))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(3))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(1))
	_ = binary.Write(&tiff, binary.LittleEndian, orientation)
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0))
	// Entry 2: GPSInfo IFD pointer (0x8825) + secret GPS string in trailing payload
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0x8825))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(4))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(1))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(38))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(0)) // next IFD
	tiff.WriteString("GPS_LAT=37.7749_LON=-122.4194")

	app1 := make([]byte, 4+tiff.Len())
	app1[0] = 0xff
	app1[1] = 0xe1
	binary.BigEndian.PutUint16(app1[2:4], uint16(2+tiff.Len()))
	copy(app1[4:], tiff.Bytes())

	out := make([]byte, 0, len(base)+len(app1))
	out = append(out, base[:2]...)
	out = append(out, app1...)
	out = append(out, base[2:]...)
	return out
}

func TestSanitizeStripsExifAndBakesOrientation(t *testing.T) {
	ctx := context.Background()
	proc := &Processor{}
	// Landscape 16x8 with Orientation=6 (90 deg CW -> portrait 8x16, red moves to top-right).
	jpegBytes := makeExifJpeg(t, 16, 8, 6)
	if !bytes.Contains(jpegBytes, []byte("Exif\x00\x00")) || !bytes.Contains(jpegBytes, []byte("GPS_LAT")) {
		t.Fatal("test fixture missing EXIF/GPS bytes")
	}
	if got := ReadJPEGExifOrientation(jpegBytes); got != 6 {
		t.Fatalf("ReadJPEGExifOrientation = %d, want 6", got)
	}

	res, err := proc.Sanitize(ctx, providers.FileInput{MediaType: "image/jpeg", Bytes: jpegBytes}, providers.SanitizeOptions{StripExif: true})
	if err != nil {
		t.Fatalf("Sanitize: %v", err)
	}
	if !res.StrippedMetadata {
		t.Fatal("StrippedMetadata = false, want true")
	}
	// Zero EXIF/GPS bytes remain.
	if bytes.Contains(res.Bytes, []byte("Exif\x00\x00")) || bytes.Contains(res.Bytes, []byte("GPS_LAT")) || bytes.Contains(res.Bytes, []byte{0xff, 0xe1}) {
		t.Fatal("sanitized JPEG still contains EXIF/APP1/GPS bytes")
	}
	// Dimensions swapped to 8x16 with orientation baked into pixels.
	if res.Metadata.Width != 8 || res.Metadata.Height != 16 {
		t.Fatalf("dimensions = %dx%d, want 8x16", res.Metadata.Width, res.Metadata.Height)
	}
	if res.Metadata.Blurhash == "" {
		t.Fatal("expected non-empty BlurHash")
	}
	decoded, err := jpeg.Decode(bytes.NewReader(res.Bytes))
	if err != nil {
		t.Fatalf("decode sanitized jpeg: %v", err)
	}
	// Original red top-left (x=1, y=1) rotated 90 CW lands at (dx=h-1-y=6, dy=x=1) -> top-right is red!
	r, _, b, _ := decoded.At(6, 1).RGBA()
	if r>>8 < 180 || b>>8 > 80 {
		t.Fatalf("top-right pixel after 90 CW rotation = (r=%d, b=%d), want red", r>>8, b>>8)
	}
}

func TestInspectAndPreviewAndBombProtection(t *testing.T) {
	ctx := context.Background()
	proc := &Processor{}
	jpegBytes := makeExifJpeg(t, 64, 32, 1)

	meta, err := proc.Inspect(ctx, providers.FileInput{MediaType: "image/jpeg", Bytes: jpegBytes}, providers.InspectOptions{Blurhash: true})
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if meta.Width != 64 || meta.Height != 32 || meta.Blurhash == "" {
		t.Fatalf("Inspect = %+v", meta)
	}

	thumb, err := proc.Preview(ctx, providers.FileInput{MediaType: "image/jpeg", Bytes: jpegBytes}, providers.PreviewOptions{MaxWidth: 16, MaxHeight: 16, Format: "jpeg"})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if thumb.Width != 16 || thumb.Height != 8 || thumb.MediaType != "image/jpeg" {
		t.Fatalf("Preview = %dx%d %s, want 16x8 image/jpeg", thumb.Width, thumb.Height, thumb.MediaType)
	}

	// Crafted 50000x50000 PNG IHDR decompression bomb rejected before decode.
	bomb := make([]byte, 33)
	copy(bomb, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
	binary.BigEndian.PutUint32(bomb[8:12], 13)
	copy(bomb[12:16], "IHDR")
	binary.BigEndian.PutUint32(bomb[16:20], 50000)
	binary.BigEndian.PutUint32(bomb[20:24], 50000)
	if _, err := proc.Sanitize(ctx, providers.FileInput{MediaType: "image/png", Bytes: bomb}, providers.SanitizeOptions{StripExif: true}); err == nil {
		t.Fatal("expected decompression bomb header to be rejected")
	}
}
