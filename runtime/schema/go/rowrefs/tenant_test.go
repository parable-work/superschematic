package rowrefs

import (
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

type ctxTenantKey struct{}
type ctxBypassKey struct{}

func withTestTenant(ctx context.Context, tenantID string) context.Context {
	return context.WithValue(ctx, ctxTenantKey{}, tenantID)
}

func withTestBypass(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxBypassKey{}, true)
}

type recordedStmt struct {
	sql  string
	args []any
}

type tenantRecordingHost struct {
	dialect string
	stmts   []recordedStmt
	queryFn func(sql string, args ...any) ([]Row, error)
}

func (h *tenantRecordingHost) Dialect() string {
	if h.dialect == "" {
		return DialectPostgres
	}
	return h.dialect
}

func (h *tenantRecordingHost) Query(_ context.Context, sql string, args ...any) ([]Row, error) {
	h.stmts = append(h.stmts, recordedStmt{sql: sql, args: append([]any(nil), args...)})
	if h.queryFn != nil {
		return h.queryFn(sql, args...)
	}
	return nil, nil
}

func (h *tenantRecordingHost) Exec(_ context.Context, sql string, args ...any) (int64, error) {
	h.stmts = append(h.stmts, recordedStmt{sql: sql, args: append([]any(nil), args...)})
	return 1, nil
}

func (h *tenantRecordingHost) Transaction(_ context.Context, fn func(Host) error) error {
	return fn(h)
}

func (h *tenantRecordingHost) RequireWrite(context.Context, string, string) error { return nil }

func (h *tenantRecordingHost) Visible(_ context.Context, _ string, keys []string) (map[string]bool, error) {
	out := make(map[string]bool, len(keys))
	for _, k := range keys {
		out[k] = true
	}
	return out, nil
}

func (h *tenantRecordingHost) ActingUser(context.Context) (string, bool) { return "", false }
func (h *tenantRecordingHost) Caller(context.Context) (access.Principal, bool) {
	return access.Principal{}, false
}
func (h *tenantRecordingHost) NotFound(msg string) error { return refuse(CodeInvalid, nil, "%s", msg) }
func (h *tenantRecordingHost) TenantID(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(ctxTenantKey{}).(string)
	return v, ok && v != ""
}
func (h *tenantRecordingHost) IsSystemBypass(ctx context.Context) bool {
	v, _ := ctx.Value(ctxBypassKey{}).(bool)
	return v
}

type simpleBucket struct{ data []byte }

func (simpleBucket) SignedURL(context.Context, string, string, time.Duration, string) (string, error) {
	return "https://signed.example/upload", nil
}
func (b simpleBucket) Open(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(string(b.data))), nil
}
func (simpleBucket) Delete(context.Context, string) error { return nil }

func TestReferences_TenantScoping(t *testing.T) {
	const (
		refUUID  = "00000000-0000-4000-8000-000000000001"
		fromUUID = "00000000-0000-4000-8000-000000000010"
		toUUID   = "00000000-0000-4000-8000-000000000020"
		tenantA  = "tenant-alpha"
	)

	def := &ReferencesDefinition{
		Holders: map[string]ReferencesHolder{
			"Ticket": {
				RowTable:  RowTable{Table: `"ticket_references"`, Row: `"ticket_id"`, UUID: true, TenantScoped: true},
				MaxPerRow: 10,
			},
		},
		Targets: map[string]ReferenceTarget{
			"Note": {Table: `"note"`, Key: `"id"`, UUID: true, TenantScoped: true},
		},
	}

	host := &tenantRecordingHost{}
	refs := NewReferences(host, def)
	from := RowRef{Table: "Ticket", Key: UUIDFromDB(fromUUID)}
	to := RowRef{Table: "Note", Key: UUIDFromDB(toUUID)}

	// Fail closed when no tenant context and no system bypass.
	_, err := refs.Add(context.Background(), AddInput{From: from, To: to, Role: "related"})
	if !errors.Is(err, ErrMissingTenant) {
		t.Fatalf("Add without tenant: got %v, want ErrMissingTenant", err)
	}
	_, err = refs.Of(context.Background(), from)
	if !errors.Is(err, ErrMissingTenant) {
		t.Fatalf("Of without tenant: got %v, want ErrMissingTenant", err)
	}
	_, err = refs.Remove(context.Background(), RemoveInput{From: from, To: to})
	if !errors.Is(err, ErrMissingTenant) {
		t.Fatalf("Remove without tenant: got %v, want ErrMissingTenant", err)
	}
	_, err = refs.ReferencedBy(context.Background(), to, ReferencedByOptions{})
	if !errors.Is(err, ErrMissingTenant) {
		t.Fatalf("ReferencedBy without tenant: got %v, want ErrMissingTenant", err)
	}

	// With tenant context: Add stamps "tenant_id" on INSERT and filters reads.
	host.stmts = nil
	host.queryFn = func(sql string, _ ...any) ([]Row, error) {
		switch {
		case strings.Contains(sql, "pg_advisory_xact_lock"):
			return nil, nil
		case strings.Contains(sql, `FROM "note"`):
			return []Row{{"key": toUUID}}, nil
		case strings.Contains(sql, `count(*)`):
			return []Row{{"n": int64(0)}}, nil
		case strings.HasPrefix(sql, "INSERT INTO"):
			return []Row{{"id": refUUID, "target_table": "Note", "target_key": toUUID, "role": "related", "added_at": time.Now().UTC()}}, nil
		default:
			return nil, nil
		}
	}

	ctxA := withTestTenant(context.Background(), tenantA)
	created, err := refs.Add(ctxA, AddInput{From: from, To: to, Role: "related"})
	if err != nil {
		t.Fatalf("Add with tenant: %v", err)
	}
	if created.Role != "related" {
		t.Fatalf("created role = %q, want related", created.Role)
	}

	sawTenantInsert := false
	sawTenantFilter := false
	for _, st := range host.stmts {
		if strings.HasPrefix(st.sql, `INSERT INTO "ticket_references" ("tenant_id",`) && len(st.args) > 0 && st.args[0] == tenantA {
			sawTenantInsert = true
		}
		if strings.Contains(st.sql, `FROM "ticket_references"`) && strings.Contains(st.sql, `"tenant_id" = `) {
			sawTenantFilter = true
		}
	}
	if !sawTenantInsert {
		t.Fatalf("expected INSERT stamping tenant_id; stmts=%+v", host.stmts)
	}
	if !sawTenantFilter {
		t.Fatalf("expected SELECT filtering tenant_id; stmts=%+v", host.stmts)
	}

	// Remove filters by "tenant_id".
	host.stmts = nil
	if _, err := refs.Remove(ctxA, RemoveInput{From: from, To: to}); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if len(host.stmts) != 1 || !strings.Contains(host.stmts[0].sql, `AND "tenant_id" = $4`) {
		t.Fatalf("Remove SQL = %+v, want tenant_id filter", host.stmts)
	}

	// Of filters by "tenant_id".
	host.stmts = nil
	host.queryFn = func(string, ...any) ([]Row, error) { return nil, nil }
	if _, err := refs.Of(ctxA, from); err != nil {
		t.Fatalf("Of: %v", err)
	}
	if len(host.stmts) != 1 || !strings.Contains(host.stmts[0].sql, `AND "tenant_id" = $2`) {
		t.Fatalf("Of SQL = %+v, want tenant_id filter", host.stmts)
	}

	// System bypass allows unscoped Of read.
	host.stmts = nil
	if _, err := refs.Of(withTestBypass(context.Background()), from); err != nil {
		t.Fatalf("Of with bypass: %v", err)
	}
	if len(host.stmts) != 1 || strings.Contains(host.stmts[0].sql, `"tenant_id"`) {
		t.Fatalf("Of with bypass should omit tenant_id filter: %+v", host.stmts)
	}
}

func TestAttachments_TenantScopingAndSQLiteHostUnwrap(t *testing.T) {
	const (
		fileUUID = "00000000-0000-4000-8000-000000000010"
		rowUUID  = "00000000-0000-4000-8000-000000000020"
		toUUID   = "00000000-0000-4000-8000-000000000030"
		tenantA  = "tenant-alpha"
	)
	payload := []byte("hello tenant")
	sum := sha256.Sum256(payload)
	hashHex := hex.EncodeToString(sum[:])
	now := time.Now().UTC()
	readyRow := Row{
		"id": fileUUID, "row_key": rowUUID, "name": "file.txt", "media_type": "text/plain",
		"size": int64(len(payload)), "content_hash": hashHex, "object_key": "attachments/obj-1",
		"state": StateReady, "uploaded_at": now, "extraction": "done", "preview": "none",
	}

	attDef := &AttachmentsDefinition{
		Holders: map[string]AttachmentsHolder{
			"Ticket": {
				RowTable:             RowTable{Table: `"ticket_attachments"`, Row: `"ticket_id"`, UUID: true, TenantScoped: true},
				MaxFileBytes:         1024,
				MaxRowBytes:          4096,
				MaxFiles:             10,
				Released:             `"attachment_released"`,
				ReleasedTenantScoped: true,
			},
		},
	}
	refDef := &ReferencesDefinition{
		Holders: map[string]ReferencesHolder{
			"Ticket": {
				RowTable:  RowTable{Table: `"ticket_references"`, Row: `"ticket_id"`, UUID: true, TenantScoped: true},
				MaxPerRow: 10,
			},
		},
		Targets: map[string]ReferenceTarget{
			"Ticket": {Table: `"ticket"`, Key: `"id"`, UUID: true, TenantScoped: true},
		},
	}

	// Test through SQLite DialectHost to verify sqliteHost unwraps TenantHost properly!
	host := &tenantRecordingHost{dialect: DialectSQLite}
	att := NewAttachments(host, attDef, refDef)

	// Fail closed without tenant context.
	_, err := att.Begin(context.Background(), BeginInput{
		To: RowRef{Table: "Ticket", Key: UUIDFromDB(rowUUID)}, Name: "file.txt", MediaType: "text/plain", Size: int64(len(payload)), SHA256: hashHex,
	}, simpleBucket{data: payload}, 60)
	if !errors.Is(err, ErrMissingTenant) {
		t.Fatalf("Begin without tenant: got %v, want ErrMissingTenant", err)
	}

	ctxA := withTestTenant(context.Background(), tenantA)
	host.stmts = nil
	host.queryFn = func(sql string, _ ...any) ([]Row, error) {
		if strings.Contains(sql, "count(*)") {
			return []Row{{"files": int64(0), "bytes": int64(0)}}, nil
		}
		return []Row{readyRow}, nil
	}

	if _, err := att.Begin(ctxA, BeginInput{
		To: RowRef{Table: "Ticket", Key: UUIDFromDB(rowUUID)}, Name: "file.txt", MediaType: "text/plain", Size: int64(len(payload)), SHA256: hashHex,
	}, simpleBucket{data: payload}, 60); err != nil {
		t.Fatalf("Begin with tenant on SQLite host: %v", err)
	}

	sawInsertAtt := false
	sawInsertRel := false
	for _, st := range host.stmts {
		if strings.HasPrefix(st.sql, `INSERT INTO "ticket_attachments" ("tenant_id",`) && st.args[0] == tenantA {
			sawInsertAtt = true
		}
		if strings.HasPrefix(st.sql, `INSERT INTO "attachment_released" ("tenant_id",`) && st.args[0] == tenantA {
			sawInsertRel = true
		}
	}
	if !sawInsertAtt || !sawInsertRel {
		t.Fatalf("Begin missing tenant_id stamp: att=%v rel=%v stmts=%+v", sawInsertAtt, sawInsertRel, host.stmts)
	}

	// File stamps tenant_id on target attachment and uses ON CONFLICT ("tenant_id", ...) on backlink reference.
	host.stmts = nil
	host.queryFn = func(sql string, _ ...any) ([]Row, error) {
		switch {
		case strings.Contains(sql, "count(*)"):
			return []Row{{"files": int64(0), "bytes": int64(0)}}, nil
		case strings.Contains(sql, `FROM "ticket" WHERE`):
			return []Row{{"key": toUUID}}, nil
		default:
			return []Row{readyRow}, nil
		}
	}
	if _, err := att.File(ctxA, FileInput{
		FileRef: FileRef{Table: "Ticket", ID: UUIDFromDB(fileUUID)},
		To:      RowRef{Table: "Ticket", Key: UUIDFromDB(toUUID)},
		Move:    true,
	}); err != nil {
		t.Fatalf("File with tenant: %v", err)
	}

	sawRefConflict := false
	sawMoveDelete := false
	for _, st := range host.stmts {
		if strings.Contains(st.sql, `ON CONFLICT ("tenant_id", "ticket_id", "target_table", "target_key", "role") DO NOTHING`) {
			sawRefConflict = true
		}
		if strings.HasPrefix(st.sql, `DELETE FROM "ticket_attachments"`) && strings.Contains(st.sql, `AND "tenant_id" = ?2`) {
			sawMoveDelete = true
		}
	}
	if !sawRefConflict {
		t.Fatalf("expected ON CONFLICT with tenant_id on backlink reference; stmts=%+v", host.stmts)
	}
	if !sawMoveDelete {
		t.Fatalf("expected DELETE with tenant_id filter on Move; stmts=%+v", host.stmts)
	}

	// Pending fails closed without tenant, works with tenant, and works unscoped under system bypass.
	if _, err := att.Pending(context.Background(), KindExtraction, 10); !errors.Is(err, ErrMissingTenant) {
		t.Fatalf("Pending without tenant: got %v, want ErrMissingTenant", err)
	}
	host.stmts = nil
	host.queryFn = func(string, ...any) ([]Row, error) { return nil, nil }
	if _, err := att.Pending(ctxA, KindExtraction, 10); err != nil {
		t.Fatalf("Pending with tenant: %v", err)
	}
	if len(host.stmts) != 1 || !strings.Contains(host.stmts[0].sql, `AND "tenant_id" = ?1`) {
		t.Fatalf("Pending with tenant SQL = %+v", host.stmts)
	}
	host.stmts = nil
	if _, err := att.Pending(withTestBypass(context.Background()), KindExtraction, 10); err != nil {
		t.Fatalf("Pending with bypass: %v", err)
	}
	// Under the bypass every tenant's files are read, each named with its
	// tenant, and none is filtered out (#1080).
	if len(host.stmts) != 1 || strings.Contains(host.stmts[0].sql, `"tenant_id" =`) || !strings.Contains(host.stmts[0].sql, `CAST("tenant_id" AS TEXT) AS "tenant"`) || !strings.Contains(host.stmts[0].sql, `GROUP BY "object_key", "tenant"`) {
		t.Fatalf("Pending with bypass should read every tenant, naming each: %+v", host.stmts)
	}
	host.stmts = nil
	host.queryFn = func(string, ...any) ([]Row, error) {
		return []Row{{"object_key": "k", "media_type": "text/plain", "content_hash": "h", "tenant": "tenant-b"}}, nil
	}
	pending, err := att.Pending(withTestBypass(context.Background()), KindExtraction, 10)
	if err != nil || len(pending) != 1 || pending[0].TenantID != "tenant-b" {
		t.Fatalf("Pending with bypass = %+v, %v; want the file's tenant", pending, err)
	}
}
