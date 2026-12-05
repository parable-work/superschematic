package fileprocessing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/bucket"
	"github.com/parable-work/superschematic/runtime/http/go/providers"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

type memMediaBucket struct {
	objects map[string][]byte
}

func (b *memMediaBucket) Name() string { return "mem" }
func (b *memMediaBucket) Put(_ context.Context, name string, body io.Reader, opts bucket.PutOptions) (bucket.PutResult, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		return bucket.PutResult{}, err
	}
	b.objects[name] = data
	return bucket.PutResult{Object: bucket.Object{Name: name, Size: int64(len(data)), ContentType: opts.ContentType}, Created: true}, nil
}
func (b *memMediaBucket) Head(_ context.Context, name string) (bucket.Object, bool, error) {
	v, ok := b.objects[name]
	if !ok {
		return bucket.Object{}, false, nil
	}
	return bucket.Object{Name: name, Size: int64(len(v))}, true, nil
}
func (b *memMediaBucket) Get(_ context.Context, name string) (*bucket.Reader, error) {
	v, ok := b.objects[name]
	if !ok {
		return nil, bucket.ErrNotFound
	}
	return &bucket.Reader{
		Object:     bucket.Object{Name: name, Size: int64(len(v))},
		ReadCloser: io.NopCloser(bytes.NewReader(v)),
	}, nil
}
func (b *memMediaBucket) Delete(_ context.Context, name string) error {
	delete(b.objects, name)
	return nil
}
func (b *memMediaBucket) List(context.Context, bucket.ListOptions) (bucket.Page, error) {
	return bucket.Page{}, nil
}
func (b *memMediaBucket) SignedURL(_ context.Context, name string, _ bucket.SignedURLOptions) (string, error) {
	return "https://mem.example/" + name, nil
}

type fakeMediaProcessor struct{}

func (fakeMediaProcessor) MediaTypes() []string { return []string{"image/*"} }
func (fakeMediaProcessor) ExtractText(context.Context, providers.FileInput) (*providers.ExtractedText, error) {
	return nil, nil
}
func (fakeMediaProcessor) Preview(_ context.Context, _ providers.FileInput, opts providers.PreviewOptions) (*providers.Preview, error) {
	mt := "image/webp"
	if opts.Format == "jpeg" {
		mt = "image/jpeg"
	}
	return &providers.Preview{MediaType: mt, Bytes: []byte("THUMB-" + opts.Format), Width: 8, Height: 16}, nil
}
func (fakeMediaProcessor) Sanitize(_ context.Context, _ providers.FileInput, _ providers.SanitizeOptions) (*providers.SanitizeResult, error) {
	clean := []byte{0xff, 0xd8, 0xff, 0xc0, 0x00, 0x0b, 0x08, 0x00, 0x10, 0x00, 0x08, 0x01, 0x01, 0x11, 0x00, 0xff, 0xd9}
	sum := sha256.Sum256(clean)
	return &providers.SanitizeResult{
		Bytes:     clean,
		MediaType: "image/jpeg",
		SHA256:    hex.EncodeToString(sum[:]),
		Metadata:  providers.MediaMetadata{Width: 8, Height: 16, Blurhash: "LEHV6nWB2yk8pyo0adR*.7kCMdnj"},
	}, nil
}

type fakeMediaAttachments struct {
	holder   rowrefs.AttachmentsHolder
	finished rowrefs.FinishProcessingInput
}

func (f *fakeMediaAttachments) Holder(table string) (rowrefs.AttachmentsHolder, bool) {
	if table == "Photo" {
		return f.holder, true
	}
	return rowrefs.AttachmentsHolder{}, false
}

func (f *fakeMediaAttachments) FinishProcessing(_ context.Context, in rowrefs.FinishProcessingInput) (rowrefs.Attachment, error) {
	f.finished = in
	att := rowrefs.Attachment{
		ID:          in.ID,
		Table:       in.Table,
		State:       in.State,
		Width:       in.Width,
		Height:      in.Height,
		Blurhash:    in.Blurhash,
		Sanitized:   in.Sanitized,
		Derivatives: in.Derivatives,
		UploadedAt:  time.Now().UTC(),
	}
	if in.ObjectKey != nil {
		att.ObjectKey = *in.ObjectKey
	}
	return att, nil
}

func TestProcessAttachmentSanitizesAndBuildsDerivatives(t *testing.T) {
	ctx := context.Background()
	bkt := &memMediaBucket{objects: map[string][]byte{}}
	exif := []byte("Exif\x00\x00MM\x00*\x00\x00\x00\x08GPSLatitude=37.7749")
	raw := append([]byte{0xff, 0xd8, 0xff, 0xe1, 0, byte(len(exif) + 2)}, exif...)
	raw = append(raw, 0xff, 0xc0, 0x00, 0x0b, 0x08, 0x00, 0x08, 0x00, 0x10, 0x01, 0x01, 0x11, 0x00, 0xff, 0xd9)
	rawKey := "attachments/raw-gps"
	bkt.objects[rawKey] = raw

	att := &fakeMediaAttachments{
		holder: rowrefs.AttachmentsHolder{
			MediaColumns: true,
			Sanitize:     &rowrefs.AttachmentsSanitize{StripExif: true, MaxImagePixels: rowrefs.DefaultMaxImagePixels},
			Derivatives: &rowrefs.AttachmentsDerivatives{
				Blurhash: true,
				Thumbnails: []rowrefs.AttachmentThumbnail{
					{Name: "thumb", MaxWidth: 256, MaxHeight: 256, Format: "webp"},
					{Name: "preview", MaxWidth: 1024, MaxHeight: 1024, Format: "jpeg"},
				},
			},
		},
	}

	got, err := ProcessAttachment(ctx, ProcessAttachmentMessage{
		TableName:    "Photo",
		AttachmentID: "att-1",
		ObjectKey:    rawKey,
		MediaType:    "image/jpeg",
	}, ProcessAttachmentOptions{
		Attachments: att,
		Bucket:      bkt,
		Processors:  []providers.FileProcessor{fakeMediaProcessor{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != rowrefs.StateReady || got.Sanitized == nil || !*got.Sanitized {
		t.Fatalf("got = %+v, want ready & sanitized", got)
	}
	if _, stillThere := bkt.objects[rawKey]; stillThere {
		t.Fatalf("raw unsanitized object %s was not deleted", rawKey)
	}
	cleanBytes := bkt.objects[got.ObjectKey]
	if strings.Contains(string(cleanBytes), "Exif") || strings.Contains(string(cleanBytes), "GPSLatitude") {
		t.Fatalf("sanitized bytes still contain EXIF/GPS")
	}
	if got.Derivatives["thumb"].Key != rowrefs.DerivativeObjectOf(got.ObjectKey, "thumb", "webp") {
		t.Fatalf("unexpected thumb derivative: %+v", got.Derivatives["thumb"])
	}
	if got.Derivatives["preview"].Key != rowrefs.DerivativeObjectOf(got.ObjectKey, "preview", "jpeg") {
		t.Fatalf("unexpected preview derivative: %+v", got.Derivatives["preview"])
	}
}
