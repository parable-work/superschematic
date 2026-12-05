package crosstable

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

type ctTenantKey struct{}
type ctBypassKey struct{}

func withCTTenant(ctx context.Context, tenantID string) context.Context {
	return context.WithValue(ctx, ctTenantKey{}, tenantID)
}

func withCTBypass(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctBypassKey{}, true)
}

type ctStmt struct {
	sql  string
	args []any
}

type ctTenantHost struct {
	dialect string
	defs    *Definitions
	stmts   []ctStmt
	queryFn func(sql string, args ...any) ([]Row, error)
}

func (h *ctTenantHost) Dialect() string {
	if h.dialect == "" {
		return DialectPostgres
	}
	return h.dialect
}

func (h *ctTenantHost) Query(_ context.Context, sql string, args ...any) ([]Row, error) {
	h.stmts = append(h.stmts, ctStmt{sql: sql, args: append([]any(nil), args...)})
	if h.queryFn != nil {
		return h.queryFn(sql, args...)
	}
	return nil, nil
}

func (h *ctTenantHost) Exec(_ context.Context, sql string, args ...any) (int64, error) {
	h.stmts = append(h.stmts, ctStmt{sql: sql, args: append([]any(nil), args...)})
	return 1, nil
}

func (h *ctTenantHost) Transaction(_ context.Context, fn func(Host) error) error { return fn(h) }
func (h *ctTenantHost) As(ctx context.Context, _ access.Principal) context.Context {
	return ctx
}
func (h *ctTenantHost) System(ctx context.Context) context.Context { return ctx }
func (h *ctTenantHost) Conditions(context.Context, string, *[]any, int) []string {
	return nil
}
func (h *ctTenantHost) Definitions() *Definitions { return h.defs }
func (h *ctTenantHost) Grants() Grants            { return nil }
func (h *ctTenantHost) TenantID(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(ctTenantKey{}).(string)
	return v, ok && v != ""
}
func (h *ctTenantHost) IsSystemBypass(ctx context.Context) bool {
	v, _ := ctx.Value(ctBypassKey{}).(bool)
	return v
}

func TestSearchTablesAndIndex_TenantScopedPostgres(t *testing.T) {
	defs := &Definitions{
		Searchable: map[string]Searchable{
			"Note": {
				Index:        "search_index",
				Document:     "si.document",
				Table:        "note",
				Key:          "id",
				KeyType:      "text",
				Title:        "title",
				Body:         []string{"body"},
				TenantScoped: true,
			},
		},
	}

	h := &ctTenantHost{defs: defs}
	caller := Caller{Principal: access.Principal{Subject: "00000000-0000-4000-8000-0000000000a1"}}

	// Fail closed without tenant context and without system bypass.
	if _, err := SearchTables(context.Background(), h, caller, SearchRequest{Q: "walnut"}, SearchOptions{}); !errors.Is(err, ErrMissingTenant) {
		t.Fatalf("SearchTables without tenant: got %v, want ErrMissingTenant", err)
	}
	if _, err := IndexSearch(context.Background(), h, SearchIndexing{SourceTable: "Note", SourceKey: "n1"}, SearchOptions{}); !errors.Is(err, ErrMissingTenant) {
		t.Fatalf("IndexSearch without tenant: got %v, want ErrMissingTenant", err)
	}
	if _, err := ReindexSearch(context.Background(), h, ReindexOptions{}); !errors.Is(err, ErrMissingTenant) {
		t.Fatalf("ReindexSearch without tenant: got %v, want ErrMissingTenant", err)
	}

	ctxAlpha := withCTTenant(context.Background(), "tenant-alpha")

	// SearchTables includes si."tenant_id" = $N filter.
	h.stmts = nil
	if _, err := SearchTables(ctxAlpha, h, caller, SearchRequest{Q: "walnut"}, SearchOptions{}); err != nil {
		t.Fatalf("SearchTables with tenant: %v", err)
	}
	if len(h.stmts) != 1 || !strings.Contains(h.stmts[0].sql, `si."tenant_id" = $`) {
		t.Fatalf("SearchTables SQL missing tenant_id filter: %+v", h.stmts)
	}

	// IndexSearch stamps "tenant_id" and uses ON CONFLICT ("tenant_id", source_table, source_key).
	h.stmts = nil
	h.queryFn = func(sql string, _ ...any) ([]Row, error) {
		switch {
		case strings.HasPrefix(sql, "SELECT given.key AS given"):
			return []Row{{"given": "n1", "key": "n1", "title": "Walnut", "b0": "Body"}}, nil
		case strings.HasPrefix(sql, "INSERT INTO search_index"):
			return []Row{{"source_key": "n1", "embedding_model": nil}}, nil
		default:
			return nil, nil
		}
	}
	got, err := IndexSearch(ctxAlpha, h, SearchIndexing{SourceTable: "Note", SourceKey: "n1"}, SearchOptions{})
	if err != nil || got != IndexedRow {
		t.Fatalf("IndexSearch with tenant: got %q, %v", got, err)
	}
	sawUpsert := false
	for _, st := range h.stmts {
		if strings.Contains(st.sql, `INSERT INTO search_index AS i ("tenant_id", source_table, source_key,`) &&
			strings.Contains(st.sql, `ON CONFLICT ("tenant_id", source_table, source_key) DO UPDATE`) &&
			strings.Contains(st.sql, `AND s."tenant_id" = $9`) {
			sawUpsert = true
		}
	}
	if !sawUpsert {
		t.Fatalf("expected tenant-scoped search_index upsert; stmts=%+v", h.stmts)
	}

	// IndexSearch on deleted row filters DELETE by "tenant_id".
	h.stmts = nil
	h.queryFn = func(string, ...any) ([]Row, error) { return nil, nil }
	got, err = IndexSearch(ctxAlpha, h, SearchIndexing{SourceTable: "Note", SourceKey: "gone"}, SearchOptions{})
	if err != nil || got != IndexedRemoved {
		t.Fatalf("IndexSearch deleted: got %q, %v", got, err)
	}
	sawDelete := false
	for _, st := range h.stmts {
		if strings.Contains(st.sql, `DELETE FROM search_index WHERE "tenant_id" = $1 AND source_table = $2`) {
			sawDelete = true
		}
	}
	if !sawDelete {
		t.Fatalf("expected tenant-scoped DELETE; stmts=%+v", h.stmts)
	}

	// Explicit system bypass permits unscoped SearchTables read.
	h.stmts = nil
	if _, err := SearchTables(withCTBypass(context.Background()), h, caller, SearchRequest{Q: "walnut"}, SearchOptions{}); err != nil {
		t.Fatalf("SearchTables with bypass: %v", err)
	}
	if len(h.stmts) != 1 || strings.Contains(h.stmts[0].sql, `"tenant_id"`) {
		t.Fatalf("SearchTables with bypass should omit tenant filter: %+v", h.stmts)
	}
}

func TestSearchTablesAndIndex_TenantScopedSQLite(t *testing.T) {
	defs := &Definitions{
		Searchable: map[string]Searchable{
			"Note": {
				Index:        `"search_index"`,
				FTS:          `"search_index_fts"`,
				Table:        `"note"`,
				Key:          `"id"`,
				KeyType:      "text",
				Title:        `"title"`,
				TenantScoped: true,
			},
		},
	}

	h := &ctTenantHost{dialect: DialectSQLite, defs: defs}
	caller := Caller{Principal: access.Principal{Subject: "00000000-0000-4000-8000-0000000000a1"}}

	if _, err := SearchTables(context.Background(), h, caller, SearchRequest{Q: "walnut"}, SearchOptions{}); !errors.Is(err, ErrMissingTenant) {
		t.Fatalf("SQLite SearchTables without tenant: got %v, want ErrMissingTenant", err)
	}

	ctxAlpha := withCTTenant(context.Background(), "tenant-alpha")
	h.stmts = nil
	if _, err := SearchTables(ctxAlpha, h, caller, SearchRequest{Q: "walnut"}, SearchOptions{}); err != nil {
		t.Fatalf("SQLite SearchTables with tenant: %v", err)
	}
	if len(h.stmts) != 1 || !strings.Contains(h.stmts[0].sql, `si."tenant_id" = ?`) {
		t.Fatalf("SQLite SearchTables missing tenant_id filter: %+v", h.stmts)
	}

	h.stmts = nil
	h.queryFn = func(sql string, _ ...any) ([]Row, error) {
		if strings.HasPrefix(sql, "SELECT") {
			return []Row{{"title": "Walnut", "key": "n1", "_tenant_id": "tenant-alpha"}}, nil
		}
		return nil, nil
	}
	got, err := IndexSearch(ctxAlpha, h, SearchIndexing{SourceTable: "Note", SourceKey: "n1"}, SearchOptions{})
	if err != nil || got != IndexedRow {
		t.Fatalf("SQLite IndexSearch: got %q, %v", got, err)
	}
	sawInsert := false
	for _, st := range h.stmts {
		if strings.Contains(st.sql, `INSERT INTO "search_index" ("tenant_id", source_table, source_key,`) &&
			strings.Contains(st.sql, `ON CONFLICT ("tenant_id", source_table, source_key) DO UPDATE`) {
			sawInsert = true
		}
	}
	if !sawInsert {
		t.Fatalf("expected SQLite tenant-scoped upsert; stmts=%+v", h.stmts)
	}
}

func TestSearchEnvironment_TenantScoped(t *testing.T) {
	sourceDefs := &Definitions{
		Searchable: map[string]Searchable{
			"Note": {
				Index:        "search_index",
				Document:     "si.document",
				Table:        "note",
				Key:          "id",
				KeyType:      "text",
				Title:        "title",
				TenantScoped: true,
			},
		},
	}
	envDefs := &Definitions{
		Environment: &EnvironmentSearch{
			Index:        "environment_search_index",
			Document:     "si.document",
			TenantScoped: true,
		},
	}

	envHost := &ctTenantHost{defs: envDefs}
	srcHost := &ctTenantHost{defs: sourceDefs}
	caller := Caller{Principal: access.Principal{Subject: "00000000-0000-4000-8000-0000000000a1"}}

	idx := EnvironmentIndex{Host: envHost}
	sources := map[string]Host{"notes": srcHost}

	// Fail closed without tenant context.
	if _, err := SearchEnvironment(context.Background(), idx, sources, caller, EnvironmentSearchRequest{Q: "walnut"}, EnvironmentSearchOptions{}); !errors.Is(err, ErrMissingTenant) {
		t.Fatalf("SearchEnvironment without tenant: got %v, want ErrMissingTenant", err)
	}

	ctxAlpha := withCTTenant(context.Background(), "tenant-alpha")
	envHost.stmts = nil
	if _, err := SearchEnvironment(ctxAlpha, idx, sources, caller, EnvironmentSearchRequest{Q: "walnut"}, EnvironmentSearchOptions{}); err != nil {
		t.Fatalf("SearchEnvironment with tenant: %v", err)
	}
	if len(envHost.stmts) != 1 || !strings.Contains(envHost.stmts[0].sql, `si."tenant_id" = $`) {
		t.Fatalf("SearchEnvironment missing tenant_id filter: %+v", envHost.stmts)
	}

	// IndexEnvironmentSearch copies with "tenant_id" and ON CONFLICT ("tenant_id", database, ...).
	srcHost.stmts = nil
	envHost.stmts = nil
	srcHost.queryFn = func(sql string, _ ...any) ([]Row, error) {
		switch {
		case strings.HasPrefix(sql, "SELECT given.key AS given"):
			return []Row{{"given": "n1", "key": "n1", "title": "Walnut"}}, nil
		case strings.HasPrefix(sql, "INSERT INTO search_index"):
			return []Row{{"source_key": "n1", "embedding_model": nil}}, nil
		case strings.Contains(sql, "nextval"):
			return []Row{{"version": int64(7), "_tenant_id": "tenant-alpha", "title": "Walnut", "agents": "followRole", "present": true}}, nil
		default:
			return nil, nil
		}
	}
	if _, err := IndexEnvironmentSearch(ctxAlpha, srcHost, EnvironmentCopy{Database: "notes", Index: idx}, SearchIndexing{SourceTable: "Note", SourceKey: "n1"}, SearchOptions{}); err != nil {
		t.Fatalf("IndexEnvironmentSearch: %v", err)
	}
	sawEnvUpsert := false
	for _, st := range envHost.stmts {
		if strings.Contains(st.sql, `INSERT INTO environment_search_index AS e ("tenant_id", database, source_table, source_key, object,`) &&
			strings.Contains(st.sql, `ON CONFLICT ("tenant_id", database, source_table, source_key, object) DO UPDATE`) {
			sawEnvUpsert = true
		}
	}
	if !sawEnvUpsert {
		t.Fatalf("expected tenant-scoped environment upsert; stmts=%+v", envHost.stmts)
	}
}
