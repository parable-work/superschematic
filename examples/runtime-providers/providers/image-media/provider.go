// Package imagemedia is the reference image FileProcessor in Go (#933, D159):
// pre-decode decompression-bomb checks, EXIF Orientation parsing and pixel
// auto-orientation, full EXIF/GPS/XMP stripping by clean re-encoding,
// standard BlurHash generation, and bounded resized thumbnails using only the
// Go standard library.
package imagemedia

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"math"
	"strconv"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

var supported = []string{"image/jpeg", "image/png", "image/gif"}

// Definition is the provider definition a Go server links.
func Definition() providers.Definition {
	return providers.MustDefine(providers.Definition{
		Name:       "image-media",
		Implements: providers.Files,
		Config: map[string]providers.SettingSpec{
			"MAX_IMAGE_PIXELS": {Optional: true, Description: "Maximum pixel count (width * height) allowed before decode; 25000000 when unset."},
		},
		Create: func(_ context.Context, settings providers.Settings, _ providers.Context) (any, error) {
			maxPixels := rowrefs.DefaultMaxImagePixels
			if text, ok, err := settings.OptionalText("MAX_IMAGE_PIXELS"); err != nil {
				return nil, err
			} else if ok {
				n, err := strconv.ParseInt(text, 10, 64)
				if err != nil || n <= 0 {
					return nil, fmt.Errorf("image-media: MAX_IMAGE_PIXELS must be a positive integer, got %q", text)
				}
				maxPixels = n
			}
			return &Processor{MaxImagePixels: maxPixels}, nil
		},
	})
}

// Processor implements FileProcessor, MediaSanitizer, and MediaInspector.
type Processor struct {
	MaxImagePixels int64
}

func (p *Processor) maxPixels(override int64) int64 {
	if override > 0 {
		return override
	}
	if p.MaxImagePixels > 0 {
		return p.MaxImagePixels
	}
	return rowrefs.DefaultMaxImagePixels
}

func (p *Processor) MediaTypes() []string { return append([]string(nil), supported...) }

func (p *Processor) ExtractText(context.Context, providers.FileInput) (*providers.ExtractedText, error) {
	return nil, nil
}

// ReadJPEGExifOrientation parses TIFF EXIF Orientation (tag 0x0112, 1..8) from
// a JPEG APP1 Exif segment; returns 1 if absent.
func ReadJPEGExifOrientation(data []byte) int {
	if len(data) < 4 || data[0] != 0xff || data[1] != 0xd8 {
		return 1
	}
	i := 2
	for i+3 < len(data) {
		if data[i] != 0xff {
			break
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
		if segLen < 2 || i+segLen > len(data) {
			break
		}
		if marker == 0xe1 && segLen >= 16 {
			payload := data[i+2 : i+segLen]
			if bytes.HasPrefix(payload, []byte("Exif\x00\x00")) {
				tiff := payload[6:]
				if len(tiff) >= 8 {
					var bo binary.ByteOrder
					if tiff[0] == 'I' && tiff[1] == 'I' {
						bo = binary.LittleEndian
					} else if tiff[0] == 'M' && tiff[1] == 'M' {
						bo = binary.BigEndian
					}
					if bo != nil {
						ifd0 := int(bo.Uint32(tiff[4:8]))
						if ifd0 >= 0 && ifd0+2 <= len(tiff) {
							count := int(bo.Uint16(tiff[ifd0 : ifd0+2]))
							for e := 0; e < count; e++ {
								entry := ifd0 + 2 + e*12
								if entry+12 > len(tiff) {
									break
								}
								if bo.Uint16(tiff[entry:entry+2]) == 0x0112 {
									val := int(bo.Uint16(tiff[entry+8 : entry+10]))
									if val >= 1 && val <= 8 {
										return val
									}
								}
							}
						}
					}
				}
			}
		}
		i += segLen
	}
	return 1
}

// ApplyExifOrientation returns a new RGBA image with EXIF orientation (1..8) baked in.
func ApplyExifOrientation(src image.Image, orientation int) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	swap := orientation >= 5 && orientation <= 8
	dstW, dstH := w, h
	if swap {
		dstW, dstH = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			dx, dy := x, y
			switch orientation {
			case 2:
				dx, dy = w-1-x, y
			case 3:
				dx, dy = w-1-x, h-1-y
			case 4:
				dx, dy = x, h-1-y
			case 5:
				dx, dy = y, x
			case 6:
				dx, dy = h-1-y, x
			case 7:
				dx, dy = h-1-y, w-1-x
			case 8:
				dx, dy = y, w-1-x
			}
			dst.Set(dx, dy, src.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	return dst
}

func resizeRGBA(src image.Image, maxW, maxH int) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= maxW && h <= maxH {
		return ApplyExifOrientation(src, 1)
	}
	scale := math.Min(float64(maxW)/float64(w), float64(maxH)/float64(h))
	dstW := max(1, int(math.Round(float64(w)*scale)))
	dstH := max(1, int(math.Round(float64(h)*scale)))
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	for dy := 0; dy < dstH; dy++ {
		sy0 := (dy * h) / dstH
		sy1 := max(sy0+1, ((dy+1)*h)/dstH)
		for dx := 0; dx < dstW; dx++ {
			sx0 := (dx * w) / dstW
			sx1 := max(sx0+1, ((dx+1)*w)/dstW)
			var r, g, bl, a, count uint64
			for sy := sy0; sy < sy1 && sy < h; sy++ {
				for sx := sx0; sx < sx1 && sx < w; sx++ {
					cr, cg, cb, ca := src.At(b.Min.X+sx, b.Min.Y+sy).RGBA()
					r += uint64(cr >> 8)
					g += uint64(cg >> 8)
					bl += uint64(cb >> 8)
					a += uint64(ca >> 8)
					count++
				}
			}
			dst.SetRGBA(dx, dy, color.RGBA{
				R: uint8(r / count),
				G: uint8(g / count),
				B: uint8(bl / count),
				A: uint8(a / count),
			})
		}
	}
	return dst
}

const base83Alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz#$%*+,-.:;=?@[]^_{|}~"

func encodeBase83(value, length int) string {
	out := make([]byte, length)
	for i := length - 1; i >= 0; i-- {
		out[i] = base83Alphabet[value%83]
		value /= 83
	}
	return string(out)
}

func srgbToLinear(v uint8) float64 {
	f := float64(v) / 255.0
	if f <= 0.04045 {
		return f / 12.92
	}
	return math.Pow((f+0.055)/1.055, 2.4)
}

func linearToSrgb(v float64) int {
	c := math.Max(0, math.Min(1, v))
	if c <= 0.0031308 {
		return int(c*12.92*255.0 + 0.5)
	}
	return int((1.055*math.Pow(c, 1.0/2.4)-0.055)*255.0 + 0.5)
}

func signPow(v, exp float64) float64 {
	p := math.Pow(math.Abs(v), exp)
	if v < 0 {
		return -p
	}
	return p
}

// EncodeBlurhash computes a standard 4x3 component BlurHash string for img.
func EncodeBlurhash(img image.Image) string {
	small := resizeRGBA(img, 32, 32)
	const cx, cy = 4, 3
	b := small.Bounds()
	w, h := b.Dx(), b.Dy()
	type rgb struct{ r, g, b float64 }
	factors := make([]rgb, 0, cx*cy)
	for j := 0; j < cy; j++ {
		for i := 0; i < cx; i++ {
			norm := 2.0
			if i == 0 && j == 0 {
				norm = 1.0
			}
			var r, g, bl float64
			for y := 0; y < h; y++ {
				cosY := math.Cos(math.Pi * float64(j*y) / float64(h))
				for x := 0; x < w; x++ {
					basis := norm * math.Cos(math.Pi*float64(i*x)/float64(w)) * cosY
					c := small.RGBAAt(x, y)
					r += basis * srgbToLinear(c.R)
					g += basis * srgbToLinear(c.G)
					bl += basis * srgbToLinear(c.B)
				}
			}
			scale := 1.0 / float64(w*h)
			factors = append(factors, rgb{r * scale, g * scale, bl * scale})
		}
	}
	dc := factors[0]
	ac := factors[1:]
	var out bytes.Buffer
	out.WriteString(encodeBase83((cx-1)+(cy-1)*9, 1))
	maxVal := 1.0
	if len(ac) > 0 {
		actualMax := 0.0
		for _, f := range ac {
			actualMax = math.Max(actualMax, math.Max(math.Abs(f.r), math.Max(math.Abs(f.g), math.Abs(f.b))))
		}
		quantMax := max(0, min(82, int(math.Floor(actualMax*166.0-0.5))))
		maxVal = float64(quantMax+1) / 166.0
		out.WriteString(encodeBase83(quantMax, 1))
	} else {
		out.WriteString(encodeBase83(0, 1))
	}
	dcVal := (linearToSrgb(dc.r) << 16) + (linearToSrgb(dc.g) << 8) + linearToSrgb(dc.b)
	out.WriteString(encodeBase83(dcVal, 4))
	for _, f := range ac {
		qr := max(0, min(18, int(math.Floor(signPow(f.r/maxVal, 0.5)*9.0+9.5))))
		qg := max(0, min(18, int(math.Floor(signPow(f.g/maxVal, 0.5)*9.0+9.5))))
		qb := max(0, min(18, int(math.Floor(signPow(f.b/maxVal, 0.5)*9.0+9.5))))
		out.WriteString(encodeBase83(qr*19*19+qg*19+qb, 2))
	}
	return out.String()
}

// Sanitize verifies pre-decode pixel limits, bakes EXIF orientation into
// pixels, and re-encodes cleanly with zero EXIF/GPS metadata bytes (#933).
func (p *Processor) Sanitize(_ context.Context, file providers.FileInput, opts providers.SanitizeOptions) (*providers.SanitizeResult, error) {
	if !providers.ReadsMediaType(supported, file.MediaType) {
		return nil, nil
	}
	sniffed := rowrefs.SniffMediaType(file.Bytes)
	maxPixels := p.maxPixels(opts.MaxImagePixels)
	if dims, ok := rowrefs.ReadImageDimensions(file.Bytes); ok {
		if int64(dims.Width)*int64(dims.Height) > maxPixels {
			return nil, fmt.Errorf("image-media: dimensions %dx%d exceed maxImagePixels %d", dims.Width, dims.Height, maxPixels)
		}
	}
	decoded, _, err := image.Decode(bytes.NewReader(file.Bytes))
	if err != nil {
		return nil, fmt.Errorf("image-media: decode %s: %w", sniffed, err)
	}
	orientation := 1
	if sniffed == "image/jpeg" {
		orientation = ReadJPEGExifOrientation(file.Bytes)
	}
	oriented := ApplyExifOrientation(decoded, orientation)
	var out bytes.Buffer
	outType := sniffed
	switch sniffed {
	case "image/jpeg":
		if err := jpeg.Encode(&out, oriented, &jpeg.Options{Quality: 90}); err != nil {
			return nil, err
		}
	default:
		outType = "image/png"
		if err := png.Encode(&out, oriented); err != nil {
			return nil, err
		}
	}
	raw := out.Bytes()
	sum := sha256.Sum256(raw)
	return &providers.SanitizeResult{
		Bytes:     raw,
		MediaType: outType,
		SHA256:    hex.EncodeToString(sum[:]),
		Metadata: providers.MediaMetadata{
			SniffedMediaType: outType,
			Width:            oriented.Bounds().Dx(),
			Height:           oriented.Bounds().Dy(),
			Blurhash:         EncodeBlurhash(oriented),
		},
		StrippedMetadata: true,
	}, nil
}

// Inspect reads dimensions and optional BlurHash without mutating bytes (#933).
func (p *Processor) Inspect(_ context.Context, file providers.FileInput, opts providers.InspectOptions) (*providers.MediaMetadata, error) {
	if !providers.ReadsMediaType(supported, file.MediaType) {
		return nil, nil
	}
	sniffed := rowrefs.SniffMediaType(file.Bytes)
	dims, hasDims := rowrefs.ReadImageDimensions(file.Bytes)
	if hasDims && int64(dims.Width)*int64(dims.Height) > p.maxPixels(0) {
		return nil, fmt.Errorf("image-media: dimensions %dx%d exceed maxImagePixels %d", dims.Width, dims.Height, p.maxPixels(0))
	}
	meta := &providers.MediaMetadata{SniffedMediaType: sniffed}
	if hasDims {
		meta.Width = dims.Width
		meta.Height = dims.Height
	}
	if opts.Blurhash {
		decoded, _, err := image.Decode(bytes.NewReader(file.Bytes))
		if err != nil {
			return nil, err
		}
		meta.Width = decoded.Bounds().Dx()
		meta.Height = decoded.Bounds().Dy()
		meta.Blurhash = EncodeBlurhash(decoded)
	}
	return meta, nil
}

// Preview generates a bounded aspect-preserving thumbnail (#933).
func (p *Processor) Preview(_ context.Context, file providers.FileInput, opts providers.PreviewOptions) (*providers.Preview, error) {
	if !providers.ReadsMediaType(supported, file.MediaType) {
		return nil, nil
	}
	if dims, ok := rowrefs.ReadImageDimensions(file.Bytes); ok {
		if int64(dims.Width)*int64(dims.Height) > p.maxPixels(0) {
			return nil, fmt.Errorf("image-media: dimensions %dx%d exceed maxImagePixels %d", dims.Width, dims.Height, p.maxPixels(0))
		}
	}
	decoded, _, err := image.Decode(bytes.NewReader(file.Bytes))
	if err != nil {
		return nil, err
	}
	maxW := opts.MaxWidth
	if maxW <= 0 {
		maxW = 320
	}
	maxH := opts.MaxHeight
	if maxH <= 0 {
		maxH = 320
	}
	thumb := resizeRGBA(decoded, maxW, maxH)
	var out bytes.Buffer
	mediaType := "image/png"
	if opts.Format == "jpeg" {
		mediaType = "image/jpeg"
		if err := jpeg.Encode(&out, thumb, &jpeg.Options{Quality: 85}); err != nil {
			return nil, err
		}
	} else {
		if err := png.Encode(&out, thumb); err != nil {
			return nil, err
		}
	}
	return &providers.Preview{
		MediaType: mediaType,
		Bytes:     out.Bytes(),
		Width:     thumb.Bounds().Dx(),
		Height:    thumb.Bounds().Dy(),
	}, nil
}
