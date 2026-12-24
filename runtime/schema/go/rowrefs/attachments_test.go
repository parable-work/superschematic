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

type fakeAttachHost struct {
	visible  map[string]bool
	files    map[string][]Row // table -> rows
	released []Row
	locks    []string
}

func newFakeAttachHost() *fakeAttachHost {
	return &fakeAttachHost{
		visible: map[string]bool{"Ticket:t1": true, "Note:n1": true},
		files:   map[string][]Row{},
	}
}

func (h *fakeAttachHost) Query(_ context.Context, sql string, args ...any) ([]Row, error) {
	switch {
	case strings.Contains(sql, "pg_advisory_xact_lock"):
		h.locks = append(h.locks, args[0].(string))
		return nil, nil
	case strings.HasPrefix(sql, "SELECT count(*)::int AS files"):
		table := tableInSQL(sql, "FROM ")
		var count, total int64
		for _, r := range h.files[table] {
			if r["row_key"] == args[0] && (r["state"] == "ready" || r["expires_at"] != nil) {
				count++
				total += r["size"].(int64)
			}
		}
		return []Row{{"files": count, "bytes": total}}, nil
	case strings.HasPrefix(sql, "INSERT INTO "):
		table := tableInSQL(sql, "INSERT INTO ")
		id := newUUID()
		now := time.Now().UTC()
		isReady := strings.Contains(sql, "'ready'")
		row := Row{
			"id":             id,
			"row_key":        args[0],
			"name":           args[1],
			"media_type":     args[2],
			"size":           args[3].(int64),
			"content_hash":   args[4],
			"object_key":     args[5],
			"caption":        args[6],
			"state":          StatePending,
			"uploaded_by":    args[7],
			"uploaded_at":    now,
			"expires_at":     nil,
			"filed_from":     nil,
			"extraction":     ProcessingNone,
			"extracted_text": nil,
			"preview":        ProcessingNone,
			"preview_object": nil,
		}
		if isReady {
			row["state"] = StateReady
			row["extraction"] = ProcessingPending
		} else {
			row["expires_at"] = args[8]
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
			if r["id"] == args[0] {
				if strings.Contains(sql, `"state" = 'ready'`) && r["state"] == StatePending {
					r["state"] = StateReady
					r["expires_at"] = nil
					r["extraction"] = ProcessingPending
					return []Row{r}, nil
				}
				if strings.Contains(sql, `"preview" = 'pending'`) && r["preview"] == ProcessingNone {
					r["preview"] = ProcessingPending
					return []Row{r}, nil
				}
			}
		}
		return nil, nil
	case strings.HasPrefix(sql, "SELECT count(*)::int AS n"):
		table := tableInSQL(sql, "FROM ")
		var count int64
		for _, r := range h.files[table] {
			if r["object_key"] == args[0] {
				count++
			}
		}
		return []Row{{"n": count}}, nil
	default:
		return nil, errors.New("unexpected query: " + sql)
	}
}

func (h *fakeAttachHost) Exec(_ context.Context, sql string, args ...any) (int64, error) {
	switch {
	case strings.Contains(sql, "pg_advisory_xact_lock"):
		h.locks = append(h.locks, args[0].(string))
		return 0, nil
	case strings.HasPrefix(sql, "INSERT INTO ") && strings.Contains(sql, "'expired'"):
		h.released = append(h.released, Row{"object_key": args[0], "content_hash": args[1], "reason": "expired"})
		return 1, nil
	case strings.HasPrefix(sql, "DELETE FROM "):
		table := tableInSQL(sql, "DELETE FROM ")
		rows := h.files[table]
		kept := rows[:0]
		var removed int64
		for _, r := range rows {
			if strings.Contains(sql, "WHERE id = $1") && r["id"] == args[0] {
				removed++
				continue
			}
			if strings.Contains(sql, `"object_key" = $1 AND "state" = 'pending'`) && r["object_key"] == args[0] && r["state"] == StatePending {
				if exp, ok := r["expires_at"].(time.Time); ok && !exp.After(time.Now()) {
					removed++
					continue
				}
			}
			kept = append(kept, r)
		}
		h.files[table] = kept
		return removed, nil
	default:
		return 0, errors.New("unexpected exec: " + sql)
	}
}

func tableInSQL(sql, prefix string) string {
	_, rest, ok := strings.Cut(sql, prefix)
	if !ok {
		return ""
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func (h *fakeAttachHost) RequireWrite(context.Context, string, string) error { return nil }

func (h *fakeAttachHost) Visible(_ context.Context, typeName string, keys []string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, k := range keys {
		if h.visible[typeName+":"+k] {
			out[k] = true
		}
	}
	return out, nil
}

func (h *fakeAttachHost) Transaction(_ context.Context, fn func(Host) error) error { return fn(h) }
func (h *fakeAttachHost) ActingUser(context.Context) (string, bool)                { return "", false }
func (h *fakeAttachHost) Caller(context.Context) (access.Principal, bool) {
	return access.Principal{}, false
}
func (h *fakeAttachHost) NotFound(message string) error { return errors.New("not found: " + message) }

type fakeContentBucket struct {
	objects    map[string][]byte
	signedPuts []string
	signedGets []string
	deletes    []string
}

func newFakeContentBucket() *fakeContentBucket {
	return &fakeContentBucket{objects: map[string][]byte{}}
}

func (b *fakeContentBucket) ContentObjectName(hash string) (string, error) {
	return "sha256/" + hash, nil
}

func (b *fakeContentBucket) Has(_ context.Context, hash string) (bool, error) {
	_, ok := b.objects["sha256/"+hash]
	return ok, nil
}

func (b *fakeContentBucket) Head(_ context.Context, name string) (int64, bool, error) {
	data, ok := b.objects[name]
	if !ok {
		return 0, false, nil
	}
	return int64(len(data)), true, nil
}

func (b *fakeContentBucket) SignedURL(_ context.Context, name, method string, _ time.Duration, _ string) (string, error) {
	if method == "PUT" {
		b.signedPuts = append(b.signedPuts, name)
	} else {
		b.signedGets = append(b.signedGets, name)
	}
	return "https://bucket.example/" + name + "?method=" + method, nil
}

func (b *fakeContentBucket) Open(_ context.Context, name string) (io.ReadCloser, error) {
	data, ok := b.objects[name]
	if !ok {
		return nil, ErrObjectNotFound
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (b *fakeContentBucket) Delete(_ context.Context, name string) error {
	b.deletes = append(b.deletes, name)
	if _, ok := b.objects[name]; !ok {
		return ErrObjectNotFound
	}
	delete(b.objects, name)
	return nil
}

func TestContentAddressedAttachments(t *testing.T) {
	host := newFakeAttachHost()
	def := &AttachmentsDefinition{
		Holders: map[string]AttachmentsHolder{
			"Ticket": {
				RowTable:     RowTable{Table: `"ticket_attachments"`, Row: `"ticket"`},
				MaxFileBytes: 1 << 20,
				MaxRowBytes:  10 << 20,
				MaxFiles:     10,
				Released:     `"released"`,
			},
			"Note": {
				RowTable:     RowTable{Table: `"note_attachments"`, Row: `"note"`},
				MaxFileBytes: 1 << 20,
				MaxRowBytes:  10 << 20,
				MaxFiles:     10,
				Released:     `"released"`,
			},
		},
	}
	att := NewAttachments(host, def, nil)
	cb := newFakeContentBucket()
	ctx := context.Background()

	payload := []byte("content-addressed payload")
	sum := sha256.Sum256(payload)
	hash := hex.EncodeToString(sum[:])
	wantKey := "sha256/" + hash

	// First begin: object absent -> pending + signed PUT to sha256/<hex>.
	first, err := att.Begin(ctx, BeginInput{
		To:        RowRef{Table: "Ticket", Key: "t1"},
		Name:      "first.txt",
		MediaType: "text/plain",
		Size:      int64(len(payload)),
		SHA256:    hash,
	}, cb, 0)
	if err != nil {
		t.Fatalf("first begin: %v", err)
	}
	if first.Attachment.ObjectKey != wantKey || first.Attachment.State != StatePending || first.Upload == nil {
		t.Fatalf("first begun = %+v", first)
	}
	if len(cb.signedPuts) != 1 || cb.signedPuts[0] != wantKey {
		t.Fatalf("signedPuts = %v, want [%s]", cb.signedPuts, wantKey)
	}

	cb.objects[wantKey] = payload
	completed, err := att.Complete(ctx, FileRef{Table: "Ticket", ID: first.Attachment.ID}, cb)
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if completed.State != StateReady || completed.ObjectKey != wantKey {
		t.Fatalf("completed = %+v", completed)
	}

	// Second begin of identical bytes on another table: bucket holds hash + matching size -> ready directly, no upload URL.
	caption := "reused"
	second, err := att.Begin(ctx, BeginInput{
		To:        RowRef{Table: "Note", Key: "n1"},
		Name:      "second.txt",
		MediaType: "text/plain",
		Size:      int64(len(payload)),
		SHA256:    hash,
		Caption:   &caption,
	}, cb, 0)
	if err != nil {
		t.Fatalf("second begin: %v", err)
	}
	if second.Attachment.State != StateReady || second.Attachment.ObjectKey != wantKey || second.Upload != nil {
		t.Fatalf("second begun = %+v", second)
	}
	if second.Attachment.Extraction != ProcessingPending || second.Attachment.ExpiresAt != nil {
		t.Fatalf("second ready metadata = %+v", second.Attachment)
	}
	if len(cb.signedPuts) != 1 {
		t.Fatalf("dedup hit signed an extra upload: %v", cb.signedPuts)
	}
	if len(host.released) != 1 {
		t.Fatalf("expected no expired release row for immediate ready insert, got %d", len(host.released))
	}

	// Size mismatch does NOT skip upload signing.
	badSize, err := att.Begin(ctx, BeginInput{
		To:        RowRef{Table: "Ticket", Key: "t1"},
		Name:      "bad-size.txt",
		MediaType: "text/plain",
		Size:      int64(len(payload)) + 4,
		SHA256:    hash,
	}, cb, 0)
	if err != nil {
		t.Fatalf("bad size begin: %v", err)
	}
	if badSize.Attachment.State != StatePending || badSize.Upload == nil {
		t.Fatalf("size mismatch should stay pending with upload, got %+v", badSize)
	}
	if _, err := att.Complete(ctx, FileRef{Table: "Ticket", ID: badSize.Attachment.ID}, cb); CodeOf(err) != CodeMismatch {
		t.Fatalf("expected mismatch on bad size complete, got %v", err)
	}

	// Download signs GET on sha256/<hex>.
	dl, err := att.Download(ctx, FileRef{Table: "Note", ID: second.Attachment.ID}, cb, 0)
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	if !strings.Contains(dl.URL, wantKey) {
		t.Fatalf("download url = %q, want %s", dl.URL, wantKey)
	}

	// Release refcounts across both tables before deleting.
	cb.objects[PreviewObjectOf(wantKey)] = []byte("thumb")
	if err := att.Detach(ctx, FileRef{Table: "Ticket", ID: first.Attachment.ID}); err != nil {
		t.Fatalf("detach first: %v", err)
	}
	deleted, err := att.Release(ctx, wantKey, cb)
	if err != nil || deleted {
		t.Fatalf("release with remaining row = (%v, %v), want (false, nil)", deleted, err)
	}
	if _, ok := cb.objects[wantKey]; !ok {
		t.Fatal("object deleted while still referenced")
	}

	if err := att.Detach(ctx, FileRef{Table: "Note", ID: second.Attachment.ID}); err != nil {
		t.Fatalf("detach second: %v", err)
	}
	deleted, err = att.Release(ctx, wantKey, cb)
	if err != nil || !deleted {
		t.Fatalf("release after last detach = (%v, %v), want (true, nil)", deleted, err)
	}
	if _, ok := cb.objects[wantKey]; ok {
		t.Fatal("object not deleted after last reference detached")
	}
	if _, ok := cb.objects[PreviewObjectOf(wantKey)]; ok {
		t.Fatal("preview object not deleted after last reference detached")
	}
}
