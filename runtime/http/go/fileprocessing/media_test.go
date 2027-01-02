package fileprocessing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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
	if _, exists := b.objects[name]; opts.IfAbsent && exists {
		return bucket.PutResult{Object: bucket.Object{Name: name}}, nil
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

type fakeMediaProcessor struct{ stripped bool }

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
func (p fakeMediaProcessor) Sanitize(_ context.Context, _ providers.FileInput, _ providers.SanitizeOptions) (*providers.SanitizeResult, error) {
	clean := []byte{0xff, 0xd8, 0xff, 0xc0, 0x00, 0x0b, 0x08, 0x00, 0x10, 0x00, 0x08, 0x01, 0x01, 0x11, 0x00, 0xff, 0xd9}
	sum := sha256.Sum256(clean)
	return &providers.SanitizeResult{
		StrippedMetadata: p.stripped,
		Bytes:            clean,
		MediaType:        "image/jpeg",
		SHA256:           hex.EncodeToString(sum[:]),
		Metadata:         providers.MediaMetadata{Width: 8, Height: 16, Blurhash: "LEHV6nWB2yk8pyo0adR*.7kCMdnj"},
	}, nil
}

type fakeMediaAttachments struct {
	holder    rowrefs.AttachmentsHolder
	finished  rowrefs.FinishProcessingInput
	keys      map[string]string
	finishErr error
	refsErr   error
}

func (f *fakeMediaAttachments) Holder(table string) (rowrefs.AttachmentsHolder, bool) {
	if table == "Photo" {
		return f.holder, true
	}
	return rowrefs.AttachmentsHolder{}, false
}

func (f *fakeMediaAttachments) FinishProcessing(_ context.Context, in rowrefs.FinishProcessingInput) (rowrefs.Attachment, error) {
	if f.finishErr != nil {
		return rowrefs.Attachment{}, f.finishErr
	}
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
	if f.keys != nil {
		f.keys[in.ID] = att.ObjectKey
	}
	return att, nil
}

func (f *fakeMediaAttachments) ObjectRefs(_ context.Context, key string) (int64, error) {
	var held int64
	for _, name := range f.keys {
		if name == key {
			held++
		}
	}
	return held, f.refsErr
}

func TestProcessAttachmentSharedContent(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stripped bool
		state    string
	}{
		{"replacement", true, rowrefs.StateReady},
		{"refusal", false, rowrefs.StateFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			bkt := &memMediaBucket{objects: map[string][]byte{}}
			content := bucket.NewContent(bkt, 0)
			upload, err := content.Put(ctx, strings.NewReader("sensitive"), bucket.ContentPutOptions{})
			if err != nil {
				t.Fatal(err)
			}
			rawKey := bucket.ContentPrefix + upload.Hash
			att := &fakeMediaAttachments{
				holder: rowrefs.AttachmentsHolder{Sanitize: &rowrefs.AttachmentsSanitize{StripExif: true}},
				keys:   map[string]string{"first": rawKey, "last": rawKey},
			}
			for _, id := range []string{"first", "last"} {
				got, err := ProcessAttachment(ctx, ProcessAttachmentMessage{
					TableName: "Photo", AttachmentID: id, ObjectKey: rawKey, MediaType: "image/jpeg",
				}, ProcessAttachmentOptions{
					Attachments: att, Bucket: content.Raw(), Processors: []providers.FileProcessor{fakeMediaProcessor{stripped: tc.stripped}},
				})
				if err != nil || got.State != tc.state {
					t.Fatalf("%s: got %+v, %v", id, got, err)
				}
				if _, kept := bkt.objects[rawKey]; kept != (id == "first") {
					t.Fatalf("after %s: raw object kept = %t", id, kept)
				}
				if tc.stripped {
					clean := bkt.objects[got.ObjectKey]
					sum := sha256.Sum256(clean)
					if len(clean) == 0 || got.ObjectKey != bucket.ContentPrefix+hex.EncodeToString(sum[:]) {
						t.Fatalf("sanitized object %q was not named by content", got.ObjectKey)
					}
				}
			}
			if att.keys["first"] != att.keys["last"] || (!tc.stripped && len(bkt.objects) != 0) {
				t.Fatalf("unexpected final attachment keys %v, %d objects", att.keys, len(bkt.objects))
			}
		})
	}
}

func TestProcessAttachmentRetainsSourceOnDatabaseError(t *testing.T) {
	dbErr := errors.New("database unavailable")
	for _, stripped := range []bool{true, false} {
		for _, finishErr := range []error{nil, dbErr} {
			bkt := &memMediaBucket{objects: map[string][]byte{"raw": []byte("sensitive")}}
			att := &fakeMediaAttachments{
				holder:    rowrefs.AttachmentsHolder{Sanitize: &rowrefs.AttachmentsSanitize{StripExif: true}},
				finishErr: finishErr,
			}
			if finishErr == nil {
				att.refsErr = dbErr
			}
			_, err := ProcessAttachment(context.Background(), ProcessAttachmentMessage{
				TableName: "Photo", AttachmentID: "att-1", ObjectKey: "raw", MediaType: "image/jpeg",
			}, ProcessAttachmentOptions{
				Attachments: att, Bucket: bkt, Processors: []providers.FileProcessor{fakeMediaProcessor{stripped: stripped}},
			})
			if err != finishErr || bkt.objects["raw"] == nil {
				t.Fatalf("stripped %t, finish error %v: got %v, raw object %q", stripped, finishErr, err, bkt.objects["raw"])
			}
		}
	}
}

func TestProcessAttachmentRequiresMetadataRemoval(t *testing.T) {
	bkt := &memMediaBucket{objects: map[string][]byte{"raw": []byte("sensitive")}}
	att := &fakeMediaAttachments{holder: rowrefs.AttachmentsHolder{
		MediaColumns: true,
		Sanitize:     &rowrefs.AttachmentsSanitize{StripExif: true},
	}}
	got, err := ProcessAttachment(context.Background(), ProcessAttachmentMessage{
		TableName: "Photo", AttachmentID: "att-1", ObjectKey: "raw", MediaType: "image/webp",
	}, ProcessAttachmentOptions{
		Attachments: att, Bucket: bkt, Processors: []providers.FileProcessor{fakeMediaProcessor{}},
	})
	if err != nil || got.State != rowrefs.StateFailed || len(bkt.objects) != 0 {
		t.Fatalf("unconfirmed metadata strip: got %+v, %v, remaining objects %d", got, err, len(bkt.objects))
	}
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
		Processors:  []providers.FileProcessor{fakeMediaProcessor{}, fakeMediaProcessor{stripped: true}},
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

type failingPreview struct{ fakeMediaProcessor }

func (p failingPreview) Preview(ctx context.Context, input providers.FileInput, opts providers.PreviewOptions) (*providers.Preview, error) {
	if opts.Format == "jpeg" {
		return nil, errors.New("second preview failed")
	}
	return p.fakeMediaProcessor.Preview(ctx, input, opts)
}

func TestProcessAttachmentDiscardsOnlyItsUnreferencedOutputs(t *testing.T) {
	dbErr := errors.New("write failed")
	for _, tc := range []struct {
		name                                       string
		previewFails, preexisting, shared, unknown bool
	}{
		{name: "final write"},
		{name: "second preview", previewFails: true},
		{name: "deduplicated replacement", preexisting: true},
		{name: "another attachment references the replacement", shared: true},
		{name: "uncertain references", unknown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			bkt := &memMediaBucket{objects: map[string][]byte{}}
			raw, err := bucket.NewContent(bkt, 0).Put(ctx, strings.NewReader("original"), bucket.ContentPutOptions{})
			if err != nil {
				t.Fatal(err)
			}
			rawKey := bucket.ContentPrefix + raw.Hash
			p := fakeMediaProcessor{stripped: true}
			san, err := p.Sanitize(ctx, providers.FileInput{}, providers.SanitizeOptions{})
			if err != nil {
				t.Fatal(err)
			}
			key := bucket.ContentPrefix + san.SHA256
			if tc.preexisting {
				bkt.objects[key] = san.Bytes
			}
			att := &fakeMediaAttachments{
				holder:    rowrefs.AttachmentsHolder{Sanitize: &rowrefs.AttachmentsSanitize{StripExif: true}, Derivatives: &rowrefs.AttachmentsDerivatives{Thumbnails: []rowrefs.AttachmentThumbnail{{Name: "small", Format: "webp"}, {Name: "large", Format: "jpeg"}}}},
				keys:      map[string]string{"current": rawKey},
				finishErr: dbErr,
			}
			if tc.shared {
				att.keys["other"] = key
			}
			if tc.unknown {
				att.refsErr = errors.New("lookup failed")
			}
			var processor providers.FileProcessor = p
			if tc.previewFails {
				processor = failingPreview{p}
				att.finishErr = nil
			}
			got, err := ProcessAttachment(ctx, ProcessAttachmentMessage{TableName: "Photo", AttachmentID: "current", ObjectKey: rawKey, MediaType: "image/jpeg"}, ProcessAttachmentOptions{Bucket: bkt, Attachments: att, Processors: []providers.FileProcessor{processor}})
			if !errors.Is(err, att.finishErr) || (tc.previewFails && got.State != rowrefs.StateFailed) {
				t.Fatalf("got state %q, %v", got.State, err)
			}
			if _, held := bkt.objects[rawKey]; held == tc.previewFails {
				t.Fatalf("source held = %t", held)
			}
			if _, held := bkt.objects[key]; held != (tc.preexisting || tc.shared || tc.unknown) {
				t.Fatalf("replacement held = %t", held)
			}
			for _, thumb := range att.holder.Derivatives.Thumbnails {
				name := rowrefs.DerivativeObjectOf(key, thumb.Name, thumb.Format)
				if _, held := bkt.objects[name]; held != (tc.preexisting || tc.shared || tc.unknown) {
					t.Fatalf("%s held = %t", name, held)
				}
			}
		})
	}
}
