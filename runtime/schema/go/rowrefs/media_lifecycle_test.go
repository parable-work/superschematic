package rowrefs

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

	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

type mediaMemBucket struct {
	objects    map[string][]byte
	signedGets []string
	deleted    []string
}

func newMediaMemBucket() *mediaMemBucket {
	return &mediaMemBucket{objects: map[string][]byte{}}
}

func (b *mediaMemBucket) Put(_ context.Context, name string, data []byte, _ string) error {
	cp := make([]byte, len(data))
	copy(cp, data)
	b.objects[name] = cp
	return nil
}

func (b *mediaMemBucket) Head(_ context.Context, name string) (int64, bool, error) {
	v, ok := b.objects[name]
	if !ok {
		return 0, false, nil
	}
	return int64(len(v)), true, nil
}

func (b *mediaMemBucket) Open(_ context.Context, name string) (io.ReadCloser, error) {
	v, ok := b.objects[name]
	if !ok {
		return nil, ErrObjectNotFound
	}
	return io.NopCloser(bytes.NewReader(v)), nil
}

func (b *mediaMemBucket) Delete(_ context.Context, name string) error {
	b.deleted = append(b.deleted, name)
	delete(b.objects, name)
	return nil
}

func (b *mediaMemBucket) SignedURL(_ context.Context, name, method string, _ time.Duration, _ string) (string, error) {
	if method == "GET" {
		b.signedGets = append(b.signedGets, name)
	}
	return "https://mem.example/" + name + "?method=" + method, nil
}

type mediaAttachHost struct {
	visible  map[string]bool
	files    map[string][]Row
	queued   []Row
	released []Row
}

func newMediaAttachHost() *mediaAttachHost {
	return &mediaAttachHost{
		visible: map[string]bool{"Photo:p1": true, "Album:a1": true},
		files:   map[string][]Row{},
	}
}

func (h *mediaAttachHost) Query(_ context.Context, sql string, args ...any) ([]Row, error) {
	switch {
	case strings.Contains(sql, "pg_advisory_xact_lock"):
		return nil, nil
	case strings.HasPrefix(sql, "SELECT count(*)::int AS files"):
		table := tableInSQL(sql, "FROM ")
		var count, total int64
		for _, r := range h.files[table] {
			if r["row_key"] == args[0] && (r["state"] == StateReady || r["state"] == StateProcessing || r["expires_at"] != nil) {
				count++
				total += r["size"].(int64)
			}
		}
		return []Row{{"files": count, "bytes": total}}, nil
	case strings.HasPrefix(sql, "INSERT INTO "):
		table := tableInSQL(sql, "INSERT INTO ")
		id := newUUID()
		now := time.Now().UTC()
		if strings.Contains(sql, "SELECT ") && strings.Contains(sql, " FROM ") {
			fromTable := tableInSQL(sql, "FROM ")
			var src Row
			for _, r := range h.files[fromTable] {
				if r["id"] == args[3] {
					src = r
					break
				}
			}
			if src == nil {
				return nil, nil
			}
			row := Row{
				"id": id, "row_key": args[0], "name": src["name"], "media_type": src["media_type"],
				"size": src["size"], "content_hash": src["content_hash"], "object_key": src["object_key"],
				"caption": src["caption"], "state": StateReady, "uploaded_by": args[1], "uploaded_at": now,
				"expires_at": nil, "filed_from": args[2], "extraction": src["extraction"], "extracted_text": src["extracted_text"],
				"preview": src["preview"], "preview_object": src["preview_object"],
			}
			if strings.Contains(sql, `"derivatives"`) {
				row["sniffed_media_type"] = src["sniffed_media_type"]
				row["width"] = src["width"]
				row["height"] = src["height"]
				row["blurhash"] = src["blurhash"]
				row["sanitized"] = src["sanitized"]
				row["derivatives"] = src["derivatives"]
			}
			h.files[table] = append(h.files[table], row)
			return []Row{row}, nil
		}
		row := Row{
			"id": id, "row_key": args[0], "name": args[1], "media_type": args[2],
			"size": args[3].(int64), "content_hash": args[4], "object_key": args[5],
			"caption": args[6], "state": StatePending, "uploaded_by": args[7], "uploaded_at": now,
			"expires_at": args[8], "filed_from": nil, "extraction": ProcessingNone,
			"extracted_text": nil, "preview": ProcessingNone, "preview_object": nil,
			"sniffed_media_type": nil, "width": nil, "height": nil, "blurhash": nil,
			"sanitized": false, "derivatives": nil,
		}
		h.files[table] = append(h.files[table], row)
		return []Row{row}, nil
	case strings.HasPrefix(sql, "SELECT id::text AS id"):
		table := tableInSQL(sql, "FROM ")
		for _, r := range h.files[table] {
			if r["id"] == args[0] {
				return []Row{r}, nil
			}
		}
		return nil, nil
	case strings.HasPrefix(sql, "UPDATE "):
		table := tableInSQL(sql, "UPDATE ")
		for _, r := range h.files[table] {
			if r["id"] != args[0] {
				continue
			}
			if strings.Contains(sql, `"state" = 'processing'`) && r["state"] == StatePending {
				r["state"] = StateProcessing
				r["expires_at"] = nil
				if len(args) > 1 {
					r["sniffed_media_type"] = args[1]
					r["width"] = args[2]
					r["height"] = args[3]
				}
				return []Row{r}, nil
			}
			if strings.Contains(sql, `"state" = 'ready'`) && r["state"] == StatePending {
				r["state"] = StateReady
				r["expires_at"] = nil
				r["extraction"] = ProcessingPending
				if len(args) >= 11 {
					r["object_key"] = args[1]
					r["media_type"] = args[2]
					r["size"] = args[3]
					r["content_hash"] = args[4]
					r["sniffed_media_type"] = args[5]
					r["width"] = args[6]
					r["height"] = args[7]
					r["blurhash"] = args[8]
					r["sanitized"] = args[9]
					r["derivatives"] = args[10]
				}
				return []Row{r}, nil
			}
			if strings.Contains(sql, `"state" = $2`) && r["state"] == StateProcessing {
				r["state"] = args[1]
				if args[1] == StateReady {
					r["extraction"] = ProcessingPending
				}
				// Parse dynamic SET clauses from FinishProcessing.
				setPart := sql[strings.Index(sql, "SET ")+4 : strings.Index(sql, " WHERE ")]
				parts := strings.Split(setPart, ", ")
				argIdx := 2
				for _, p := range parts[1:] {
					if strings.HasPrefix(p, `"extraction"`) {
						continue
					}
					col := strings.Trim(strings.SplitN(p, " = ", 2)[0], `"`)
					if argIdx < len(args) {
						r[col] = args[argIdx]
						argIdx++
					}
				}
				return []Row{r}, nil
			}
			if strings.Contains(sql, `"preview" = 'pending'`) && r["preview"] == ProcessingNone {
				r["preview"] = ProcessingPending
				return []Row{r}, nil
			}
		}
		return nil, nil
	case strings.HasPrefix(sql, "SELECT count(*)::int AS n"):
		table := tableInSQL(sql, "FROM ")
		var count int64
		for _, r := range h.files[table] {
			if strings.Contains(sql, `"state" <> 'failed'`) && r["state"] == StateFailed {
				continue
			}
			if r["object_key"] == args[0] {
				count++
			}
		}
		return []Row{{"n": count}}, nil
	default:
		return nil, errors.New("unexpected query: " + sql)
	}
}

func (h *mediaAttachHost) Exec(_ context.Context, sql string, args ...any) (int64, error) {
	switch {
	case strings.Contains(sql, "pg_advisory_xact_lock"):
		return 0, nil
	case strings.HasPrefix(sql, "INSERT INTO ") && strings.Contains(sql, `"table_name"`):
		h.queued = append(h.queued, Row{"table_name": args[0], "attachment_id": args[1], "object_key": args[2], "media_type": args[3]})
		return 1, nil
	case strings.HasPrefix(sql, "INSERT INTO "):
		h.released = append(h.released, Row{"object_key": args[0], "content_hash": args[1]})
		return 1, nil
	case strings.HasPrefix(sql, "DELETE FROM "):
		table := tableInSQL(sql, "FROM ")
		var kept []Row
		var removed int64
		for _, r := range h.files[table] {
			match := false
			if strings.Contains(sql, `"object_key" = $1`) {
				match = r["object_key"] == args[0] && r["state"] == StatePending
			} else {
				match = r["id"] == args[0]
			}
			if match {
				removed++
			} else {
				kept = append(kept, r)
			}
		}
		h.files[table] = kept
		return removed, nil
	default:
		return 0, errors.New("unexpected exec: " + sql)
	}
}

func (h *mediaAttachHost) Transaction(ctx context.Context, fn func(Host) error) error {
	return fn(h)
}

func (h *mediaAttachHost) RequireWrite(context.Context, string, string) error { return nil }

func (h *mediaAttachHost) Visible(_ context.Context, table string, keys []string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, k := range keys {
		if h.visible[table+":"+k] {
			out[k] = true
		}
	}
	return out, nil
}

func (h *mediaAttachHost) ActingUser(context.Context) (string, bool) { return "", false }
func (h *mediaAttachHost) Caller(context.Context) (access.Principal, bool) {
	return access.Principal{}, false
}
func (h *mediaAttachHost) Sees(context.Context) string   { return "all" }
func (h *mediaAttachHost) NotFound(message string) error { return errors.New(message) }

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func jpegWithGPSExifBytes() []byte {
	exif := []byte("Exif\x00\x00MM\x00*\x00\x00\x00\x08GPSLatitude=37.7749,GPSLongitude=-122.4194")
	app1Len := uint16(len(exif) + 2)
	out := []byte{0xff, 0xd8, 0xff, 0xe1, byte(app1Len >> 8), byte(app1Len)}
	out = append(out, exif...)
	out = append(out, 0xff, 0xc0, 0x00, 0x0b, 0x08, 0x00, 0x08, 0x00, 0x10, 0x01, 0x01, 0x11, 0x00, 0xff, 0xd9)
	return out
}

func TestObjectRefsCountsLiveFilesAcrossHolders(t *testing.T) {
	host := newMediaAttachHost()
	att := NewAttachments(host, &AttachmentsDefinition{Holders: map[string]AttachmentsHolder{
		"Photo": {RowTable: RowTable{Table: "photos"}},
		"Album": {RowTable: RowTable{Table: "albums"}},
	}}, nil)
	host.files["photos"] = []Row{
		{"object_key": "raw", "state": StateProcessing},
		{"object_key": "raw", "state": StateFailed},
		{"object_key": "other", "state": StateReady},
	}
	host.files["albums"] = []Row{
		{"object_key": "raw", "state": StatePending},
		{"object_key": "raw", "state": StateReady},
	}
	if held, err := att.ObjectRefs(context.Background(), "raw"); err != nil || held != 3 {
		t.Fatalf("ObjectRefs = %d, %v, want 3 live references", held, err)
	}
}

func TestMediaSecurityAndDerivativeLifecycle(t *testing.T) {
	ctx := context.Background()
	thumbs := []AttachmentThumbnail{
		{Name: "thumb", MaxWidth: 256, MaxHeight: 256, Format: "webp"},
		{Name: "preview", MaxWidth: 1024, MaxHeight: 1024, Format: "jpeg"},
	}
	def := &AttachmentsDefinition{
		Holders: map[string]AttachmentsHolder{
			"Photo": {
				Table:            `"photo_attachments"`,
				Row:              `"photo"`,
				MaxFileBytes:     10 << 20,
				MaxRowBytes:      50 << 20,
				MaxFiles:         10,
				MediaTypes:       []string{"image/*"},
				Released:         `"released"`,
				MediaColumns:     true,
				VerifyMagicBytes: true,
				Sanitize:         &AttachmentsSanitize{StripExif: true, RejectSvgScripts: true, MaxImagePixels: DefaultMaxImagePixels},
				Derivatives:      &AttachmentsDerivatives{Queue: `"media_process"`, QueueName: "MediaProcess", Blurhash: true, Thumbnails: thumbs},
			},
			"Album": {
				Table:            `"album_attachments"`,
				Row:              `"album"`,
				MaxFileBytes:     10 << 20,
				MaxRowBytes:      50 << 20,
				MaxFiles:         10,
				MediaTypes:       []string{"image/*"},
				Released:         `"released"`,
				MediaColumns:     true,
				VerifyMagicBytes: true,
				Sanitize:         &AttachmentsSanitize{StripExif: true, RejectSvgScripts: true, MaxImagePixels: DefaultMaxImagePixels},
				Derivatives:      &AttachmentsDerivatives{Queue: `"media_process"`, QueueName: "MediaProcess", Blurhash: true, Thumbnails: thumbs},
			},
		},
	}

	host := newMediaAttachHost()
	att := NewAttachments(host, def, nil)
	bkt := newMediaMemBucket()

	// 1. Spoofed HTML as image/png -> CodeMediaTypeMismatch + object deleted.
	html := []byte("<!DOCTYPE html><html><script>alert(1)</script></html>")
	b1, err := att.Begin(ctx, BeginInput{To: RowRef{Table: "Photo", Key: "p1"}, Name: "evil.png", MediaType: "image/png", Size: int64(len(html)), SHA256: sha256HexBytes(html)}, bkt, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = bkt.Put(ctx, b1.Attachment.ObjectKey, html, "image/png")
	_, err = att.Complete(ctx, FileRef{Table: "Photo", ID: b1.Attachment.ID}, bkt)
	var rfErr *Error
	if !errors.As(err, &rfErr) || rfErr.Code != CodeMediaTypeMismatch {
		t.Fatalf("spoofed HTML complete err = %v, want %s", err, CodeMediaTypeMismatch)
	}
	if _, ok := bkt.objects[b1.Attachment.ObjectKey]; ok {
		t.Fatalf("spoofed HTML object %s was not deleted", b1.Attachment.ObjectKey)
	}

	// 2. 50000x50000 PNG bomb header -> CodeImageTooLarge + object deleted.
	bomb := pngHeaderBytes(50_000, 50_000)
	b2, err := att.Begin(ctx, BeginInput{To: RowRef{Table: "Photo", Key: "p1"}, Name: "bomb.png", MediaType: "image/png", Size: int64(len(bomb)), SHA256: sha256HexBytes(bomb)}, bkt, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = bkt.Put(ctx, b2.Attachment.ObjectKey, bomb, "image/png")
	_, err = att.Complete(ctx, FileRef{Table: "Photo", ID: b2.Attachment.ID}, bkt)
	if !errors.As(err, &rfErr) || rfErr.Code != CodeImageTooLarge {
		t.Fatalf("bomb PNG complete err = %v, want %s", err, CodeImageTooLarge)
	}
	if _, ok := bkt.objects[b2.Attachment.ObjectKey]; ok {
		t.Fatalf("bomb PNG object %s was not deleted", b2.Attachment.ObjectKey)
	}

	// 3. Valid GPS EXIF JPEG with derivatives.queue -> state=processing, download -> 409 attachment_processing.
	rawJPG := jpegWithGPSExifBytes()
	b3, err := att.Begin(ctx, BeginInput{To: RowRef{Table: "Photo", Key: "p1"}, Name: "gps.jpg", MediaType: "image/jpeg", Size: int64(len(rawJPG)), SHA256: sha256HexBytes(rawJPG)}, bkt, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = bkt.Put(ctx, b3.Attachment.ObjectKey, rawJPG, "image/jpeg")
	staged, err := att.Complete(ctx, FileRef{Table: "Photo", ID: b3.Attachment.ID}, bkt)
	if err != nil {
		t.Fatal(err)
	}
	if staged.State != StateProcessing {
		t.Fatalf("staged state = %q, want %q", staged.State, StateProcessing)
	}
	if len(host.queued) != 1 || host.queued[0]["attachment_id"] != b3.Attachment.ID {
		t.Fatalf("queued jobs = %+v", host.queued)
	}
	if _, err := att.Download(ctx, FileRef{Table: "Photo", ID: b3.Attachment.ID}, bkt, 0); !errors.As(err, &rfErr) || rfErr.Code != CodeAttachmentProcessing {
		t.Fatalf("processing download err = %v, want %s", err, CodeAttachmentProcessing)
	}
	if len(bkt.signedGets) != 0 {
		t.Fatalf("processing download signed a URL: %v", bkt.signedGets)
	}

	// 4. FinishProcessing simulates worker finishing sanitization + derivatives.
	cleanKey := "attachments/" + newUUID()
	thumbKey := DerivativeObjectOf(cleanKey, "thumb", "webp")
	previewKey := DerivativeObjectOf(cleanKey, "preview", "jpeg")
	legacyPreview := PreviewObjectOf(cleanKey)
	_ = bkt.Put(ctx, cleanKey, jpegSOFHeaderBytes(8, 16), "image/jpeg")
	_ = bkt.Put(ctx, thumbKey, []byte("WEBP-THUMB"), "image/webp")
	_ = bkt.Put(ctx, previewKey, []byte("JPEG-PREVIEW"), "image/jpeg")
	_ = bkt.Put(ctx, legacyPreview, []byte("LEGACY"), "image/png")
	_ = bkt.Delete(ctx, b3.Attachment.ObjectKey)

	w, h := int64(8), int64(16)
	bh := "LEHV6nWB2yk8pyo0adR*.7kCMdnj"
	san := true
	sniff := "image/jpeg"
	ready, err := att.FinishProcessing(ctx, FinishProcessingInput{
		Table:            "Photo",
		ID:               b3.Attachment.ID,
		State:            StateReady,
		ObjectKey:        &cleanKey,
		SniffedMediaType: &sniff,
		Width:            &w,
		Height:           &h,
		Blurhash:         &bh,
		Sanitized:        &san,
		Derivatives: map[string]AttachmentDerivative{
			"thumb":   {Key: thumbKey, Width: 8, Height: 16, MediaType: "image/webp", Size: 10},
			"preview": {Key: previewKey, Width: 8, Height: 16, MediaType: "image/jpeg", Size: 12},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ready.State != StateReady || ready.Blurhash == nil || *ready.Blurhash != bh {
		t.Fatalf("ready attachment = %+v", ready)
	}

	// 5. DownloadVariant("thumb") signs the thumb derivative key.
	dl, err := att.DownloadVariant(ctx, FileRef{Table: "Photo", ID: ready.ID}, bkt, "thumb", 0)
	if err != nil {
		t.Fatal(err)
	}
	if dl.Variant != "thumb" || !strings.Contains(dl.URL, thumbKey) {
		t.Fatalf("DownloadVariant = %+v, want thumb key %s", dl, thumbKey)
	}

	// 6. File onto Album preserves width, height, blurhash, and derivatives.
	filed, err := att.File(ctx, FileInput{Table: "Photo", ID: ready.ID, To: RowRef{Table: "Album", Key: "a1"}})
	if err != nil {
		t.Fatal(err)
	}
	if filed.Width == nil || *filed.Width != 8 || filed.Blurhash == nil || *filed.Blurhash != bh || filed.Derivatives["thumb"].Key != thumbKey {
		t.Fatalf("filed attachment lost media metadata: %+v", filed)
	}

	// 7. Detach Photo + Release -> still held by Album -> keep original + derivatives.
	if err := att.Detach(ctx, FileRef{Table: "Photo", ID: ready.ID}); err != nil {
		t.Fatal(err)
	}
	if deleted, err := att.Release(ctx, cleanKey, bkt); err != nil || deleted {
		t.Fatalf("first Release = (%v, %v), want (false, nil)", deleted, err)
	}
	if _, ok := bkt.objects[thumbKey]; !ok {
		t.Fatalf("thumb derivative deleted prematurely")
	}

	// 8. Detach Album + Release -> last reference gone -> original + preview + all derivatives deleted.
	if err := att.Detach(ctx, FileRef{Table: "Album", ID: filed.ID}); err != nil {
		t.Fatal(err)
	}
	if deleted, err := att.Release(ctx, cleanKey, bkt); err != nil || !deleted {
		t.Fatalf("second Release = (%v, %v), want (true, nil)", deleted, err)
	}
	for _, k := range []string{cleanKey, legacyPreview, thumbKey, previewKey} {
		if _, ok := bkt.objects[k]; ok {
			t.Errorf("object %s still in bucket after last release", k)
		}
	}
}
