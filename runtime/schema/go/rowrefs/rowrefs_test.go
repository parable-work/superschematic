package rowrefs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

// TestKeysReadEitherFormAndWriteBase62: a UUID key is read hyphenated or
// in base62, the Go types' and the TypeScript runtime's wire form, and
// written back in base62; a text key is left as it is.
func TestKeysReadEitherFormAndWriteBase62(t *testing.T) {
	const text = "00000000-0000-4000-8000-0000000000a1"
	wire := UUIDFromDB(text)
	if wire == text || strings.Contains(wire, "-") {
		t.Fatalf("UUIDFromDB(%s) = %s", text, wire)
	}
	if got := UUIDToDB(wire); got != text {
		t.Fatalf("UUIDToDB(%s) = %s, want %s", wire, got, text)
	}
	if got := UUIDToDB(text); got != text {
		t.Fatalf("UUIDToDB of the hyphenated form = %s", got)
	}
	for _, c := range []struct{ uuid, base62 string }{
		{"00000000-0000-0000-0000-000000000000", "0"},
		{"ffffffff-ffff-ffff-ffff-ffffffffffff", "7n42DGM5Tflk9n8mt7Fhc7"},
	} {
		if got := UUIDFromDB(c.uuid); got != c.base62 {
			t.Errorf("UUIDFromDB(%s) = %s, want %s", c.uuid, got, c.base62)
		}
	}
	if key, err := dbKey(false, "sku-1"); err != nil || key != "sku-1" {
		t.Fatalf("a text key: %s, %v", key, err)
	}
	if _, err := dbKey(true, "not a uuid!"); CodeOf(err) != CodeInvalid {
		t.Fatalf("a key that is no UUID: %v", err)
	}
	if !sameSubject(text, wire) || sameSubject(text, "other") {
		t.Fatal("sameSubject")
	}
	if !strings.HasPrefix(newUUID(), "") || UUIDToDB(newUUID()) == "" {
		t.Fatal("newUUID is no UUID")
	}
}

func TestMediaTypesAndNames(t *testing.T) {
	if !mediaTypeAllowed([]string{"text/*", "application/pdf"}, "text/plain") || mediaTypeAllowed([]string{"text/*"}, "application/zip") || !mediaTypeAllowed(nil, "application/zip") {
		t.Fatal("mediaTypeAllowed")
	}
	for _, name := range []string{"", " ", "a/b", "a\\b", "a\x00b", strings.Repeat("x", 256)} {
		if CodeOf(checkName(name)) != CodeInvalid {
			t.Errorf("the name %q is not refused", name)
		}
	}
	if err := checkName("plan.txt"); err != nil {
		t.Fatal(err)
	}
}

type wakeTestHost struct {
	dialect string
	query   func(sql string, args ...any) ([]Row, error)
	exec    func(sql string, args ...any) (int64, error)
	woken   []string
}

func (h *wakeTestHost) Query(_ context.Context, sql string, args ...any) ([]Row, error) {
	return h.query(sql, args...)
}

func (h *wakeTestHost) Exec(_ context.Context, sql string, args ...any) (int64, error) {
	return h.exec(sql, args...)
}

func (h *wakeTestHost) Transaction(_ context.Context, fn func(Host) error) error {
	return fn(h)
}

func (h *wakeTestHost) RequireWrite(context.Context, string, string) error { return nil }

func (h *wakeTestHost) Visible(_ context.Context, _ string, keys []string) (map[string]bool, error) {
	out := make(map[string]bool, len(keys))
	for _, k := range keys {
		out[k] = true
	}
	return out, nil
}

func (h *wakeTestHost) ActingUser(context.Context) (string, bool) { return "user-1", true }
func (h *wakeTestHost) Caller(context.Context) (access.Principal, bool) {
	return access.Principal{}, false
}
func (h *wakeTestHost) NotFound(msg string) error { return refuse(CodeInvalid, nil, "%s", msg) }
func (h *wakeTestHost) Dialect() string           { return h.dialect }
func (h *wakeTestHost) Wake(queue string)         { h.woken = append(h.woken, queue) }

type wakeTestBucket struct{ data []byte }

func (wakeTestBucket) SignedURL(context.Context, string, string, time.Duration, string) (string, error) {
	return "", nil
}
func (b wakeTestBucket) Open(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(string(b.data))), nil
}
func (wakeTestBucket) Delete(context.Context, string) error { return nil }

func TestAttachmentsWakesSearchQueueOnMutations(t *testing.T) {
	for _, dialect := range []string{DialectPostgres, DialectSQLite} {
		t.Run(dialect, func(t *testing.T) {
			checkAttachmentWakes(t, &wakeTestHost{dialect: dialect})
		})
	}
}

func checkAttachmentWakes(t *testing.T, host *wakeTestHost) {
	const (
		fileUUID = "00000000-0000-4000-8000-000000000010"
		rowUUID  = "00000000-0000-4000-8000-000000000020"
		toUUID   = "00000000-0000-4000-8000-000000000030"
	)
	payload := []byte("hello search")
	sum := sha256.Sum256(payload)
	hashHex := hex.EncodeToString(sum[:])
	now := time.Now().UTC()
	makeRow := func(state string) Row {
		var exp any
		if state == StatePending {
			exp = now.Add(time.Hour)
		}
		return Row{
			"id": fileUUID, "row_key": rowUUID, "name": "doc.txt", "media_type": "text/plain",
			"size": int64(len(payload)), "content_hash": hashHex, "object_key": "obj-1",
			"state": state, "uploaded_at": now, "expires_at": exp, "extraction": "pending", "preview": "none",
		}
	}
	def := &AttachmentsDefinition{
		Holders: map[string]AttachmentsHolder{
			"Document": {
				Table: `"document_attachments"`, Row: `"document_id"`, UUID: true,
				MaxFileBytes: 1024, MaxFiles: 10, MaxRowBytes: 10240,
				SearchQueue: "SearchIndexWork",
			},
			"Note": {
				Table: `"note_attachments"`, Row: `"note_id"`, UUID: true,
				MaxFileBytes: 1024, MaxFiles: 10, MaxRowBytes: 10240,
				SearchQueue: "NoteSearchWork",
			},
			"Plain": {
				Table: `"plain_attachments"`, Row: `"plain_id"`, UUID: true,
				MaxFileBytes: 1024, MaxFiles: 10, MaxRowBytes: 10240,
			},
		},
	}

	att := NewAttachments(host, def, nil)
	ctx := context.Background()

	// Complete wakes the holder's SearchQueue.
	host.query = func(sql string, _ ...any) ([]Row, error) {
		if strings.HasPrefix(sql, "UPDATE") {
			return []Row{makeRow(StateReady)}, nil
		}
		return []Row{makeRow(StatePending)}, nil
	}
	host.exec = func(string, ...any) (int64, error) { return 1, nil }
	if _, err := att.Complete(ctx, FileRef{Table: "Document", ID: UUIDFromDB(fileUUID)}, wakeTestBucket{data: payload}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if !slices.Equal(host.woken, []string{"SearchIndexWork"}) {
		t.Fatalf("Complete woke %v, want [SearchIndexWork]", host.woken)
	}

	// A queued derivative wakes its own worker first, search only once ready.
	host.woken = nil
	doc := def.Holders["Document"]
	doc.Derivatives = &AttachmentsDerivatives{Queue: `"derivatives"`, QueueName: "ProcessMedia", Blurhash: true}
	def.Holders["Document"] = doc
	host.query = func(sql string, _ ...any) ([]Row, error) {
		if strings.HasPrefix(sql, "UPDATE") {
			return []Row{makeRow(StateProcessing)}, nil
		}
		return []Row{makeRow(StatePending)}, nil
	}
	ref := FileRef{Table: "Document", ID: UUIDFromDB(fileUUID)}
	if _, err := att.Complete(ctx, ref, wakeTestBucket{data: payload}); err != nil {
		t.Fatalf("Complete (queued): %v", err)
	}
	if !slices.Equal(host.woken, []string{"ProcessMedia"}) {
		t.Fatalf("Complete (queued) woke %v, want [ProcessMedia]", host.woken)
	}
	host.query = func(string, ...any) ([]Row, error) { return []Row{makeRow(StateReady)}, nil }
	if _, err := att.FinishProcessing(ctx, FinishProcessingInput{Table: ref.Table, ID: ref.ID, State: StateReady}); err != nil {
		t.Fatalf("FinishProcessing: %v", err)
	}
	if !slices.Equal(host.woken, []string{"ProcessMedia", "SearchIndexWork"}) {
		t.Fatalf("FinishProcessing woke %v, want [ProcessMedia SearchIndexWork]", host.woken)
	}
	doc.Derivatives = nil
	def.Holders["Document"] = doc

	// Detach wakes only when a row was removed.
	host.woken = nil
	host.query = func(string, ...any) ([]Row, error) { return []Row{makeRow(StateReady)}, nil }
	host.exec = func(string, ...any) (int64, error) { return 0, nil }
	if err := att.Detach(ctx, FileRef{Table: "Document", ID: UUIDFromDB(fileUUID)}); err != nil {
		t.Fatalf("Detach(0): %v", err)
	}
	if len(host.woken) != 0 {
		t.Fatalf("Detach affecting 0 rows woke %v, want none", host.woken)
	}
	host.exec = func(string, ...any) (int64, error) { return 1, nil }
	if err := att.Detach(ctx, FileRef{Table: "Document", ID: UUIDFromDB(fileUUID)}); err != nil {
		t.Fatalf("Detach(1): %v", err)
	}
	if !slices.Equal(host.woken, []string{"SearchIndexWork"}) {
		t.Fatalf("Detach woke %v, want [SearchIndexWork]", host.woken)
	}

	// File copy wakes only destination; File move wakes destination and source.
	host.query = func(sql string, _ ...any) ([]Row, error) {
		if strings.Contains(sql, "count(*)") {
			return []Row{{"files": int64(0), "bytes": int64(0)}}, nil
		}
		return []Row{makeRow(StateReady)}, nil
	}
	host.woken = nil
	if _, err := att.File(ctx, FileInput{
		FileRef: FileRef{Table: "Document", ID: UUIDFromDB(fileUUID)},
		To:      RowRef{Table: "Note", Key: UUIDFromDB(toUUID)},
		Move:    false,
	}); err != nil {
		t.Fatalf("File copy: %v", err)
	}
	if !slices.Equal(host.woken, []string{"NoteSearchWork"}) {
		t.Fatalf("File copy woke %v, want [NoteSearchWork]", host.woken)
	}
	host.woken = nil
	if _, err := att.File(ctx, FileInput{
		FileRef: FileRef{Table: "Document", ID: UUIDFromDB(fileUUID)},
		To:      RowRef{Table: "Note", Key: UUIDFromDB(toUUID)},
		Move:    true,
	}); err != nil {
		t.Fatalf("File move: %v", err)
	}
	if !slices.Equal(host.woken, []string{"NoteSearchWork", "SearchIndexWork"}) {
		t.Fatalf("File move woke %v, want [NoteSearchWork SearchIndexWork]", host.woken)
	}

	// Processed wakes only searchable holders with touched > 0.
	host.woken = nil
	host.exec = func(sql string, _ ...any) (int64, error) {
		if strings.Contains(sql, `"document_attachments"`) {
			return 2, nil
		}
		return 0, nil
	}
	text := "extracted"
	if n, err := att.Processed(ctx, ProcessedInput{
		ObjectKey:  "obj-1",
		Extraction: &ProcessedPart{State: ProcessingDone, Text: &text},
	}); err != nil || n != 2 {
		t.Fatalf("Processed = (%d, %v), want (2, nil)", n, err)
	}
	if !slices.Equal(host.woken, []string{"SearchIndexWork"}) {
		t.Fatalf("Processed woke %v, want [SearchIndexWork]", host.woken)
	}
}
