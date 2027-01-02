package ormgen

import "testing"

// TestSearchTextFTS5OnSQLite generates the SQLite ORM module for fixture-db
// and verifies FTS5 trigram search end-to-end against a real SQLite database
// (modernc.org/sqlite): EXPLAIN QUERY PLAN uses the tenant_search_fts virtual
// table index for >=3-code-point terms, <3-code-point terms fall back to LIKE,
// punctuation and FTS5 operators match literally, Unicode/emoji code-point
// lengths are respected, and insert/update/delete triggers keep the index in
// sync and pass FTS5 integrity-check (D62, #642).
func TestSearchTextFTS5OnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping SQLite compile and run check in -short mode")
	}
	runSQLiteModuleTest(t, "fixture-db", searchFTSSQLiteTest, "TestSearchTextFTS5OnSQLite")
}

const searchFTSSQLiteTest = `package orm

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-db"
	sqlitert "github.com/parable-work/superschematic/runtime/schema/go/sqlite"
	_ "modernc.org/sqlite"
)

func TestSearchTextFTS5OnSQLite(t *testing.T) {
	ctx := context.Background()
	rawDB, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "search_fts.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer rawDB.Close()
	rawDB.SetMaxOpenConns(1)

	ddl, err := os.ReadFile(filepath.Join("testdata", "sqlite.sql"))
	if err != nil {
		t.Fatalf("read sqlite ddl: %v", err)
	}
	if !strings.Contains(string(ddl), "tenant_search_fts") {
		t.Fatalf("sqlite ddl lacks tenant_search_fts:\n%s", string(ddl))
	}
	if _, err := rawDB.ExecContext(ctx, string(ddl)); err != nil {
		t.Fatalf("apply ddl: %v", err)
	}

	db, err := OpenSQLite(ctx, rawDB)
	if err != nil {
		t.Fatalf("open sqlite orm: %v", err)
	}

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	seed := []struct {
		id, name, slug, email string
		seats                 float64
	}{
		{"00000000-0000-4000-8000-000000000001", "Smooth anvil", "tenant-1", "a@example.com", 10},
		{"00000000-0000-4000-8000-000000000002", "smoky Kettle", "tenant-2", "b@example.com", 20},
		{"00000000-0000-4000-8000-000000000003", "50%_off\\ \"quote\" AND OR -dash foo*bar a:b", "tenant-3", "c@example.com", 30},
		{"00000000-0000-4000-8000-000000000004", "500 off axb go", "tenant-4", "d@example.com", 40},
		{"00000000-0000-4000-8000-000000000005", "\U0001F528\U0001F528\U0001F528 \U0001F44D\U0001F3FD red", "tenant-5", "e@example.com", 50},
	}
	for _, r := range seed {
		if _, err := rawDB.ExecContext(ctx,
			"INSERT INTO tenant (id, name, slug, email, status, is_active, seat_count, metadata, created_at) VALUES (?, ?, ?, ?, 'active', 1, ?, '{}', ?)",
			r.id, r.name, r.slug, r.email, r.seats, now,
		); err != nil {
			t.Fatalf("insert %s: %v", r.slug, err)
		}
	}

	// Verify EXPLAIN QUERY PLAN proves the rewritten >=3-char query uses the
	// FTS5 trigram virtual table index (not a full table scan with LIKE).
	baseQuery := "SELECT tenant.id FROM tenant WHERE tenant.search_text LIKE ?1 ESCAPE '\\'"
	rewritten, rArgs := sqlitert.RewriteSearch(ctx, rawDB, baseQuery, []any{"%anvil%"})
	if !strings.Contains(rewritten, "tenant_search_fts") || !strings.Contains(rewritten, "MATCH ?1") {
		t.Fatalf("expected FTS5 rewrite, got sql=%q args=%v", rewritten, rArgs)
	}
	planRows, err := rawDB.QueryContext(ctx, "EXPLAIN QUERY PLAN "+rewritten, rArgs...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	var planLines []string
	for planRows.Next() {
		var id, parent, notused int
		var detail string
		if err := planRows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		planLines = append(planLines, detail)
	}
	_ = planRows.Close()
	planText := strings.Join(planLines, "\n")
	if !strings.Contains(planText, "tenant_search_fts VIRTUAL TABLE INDEX") {
		t.Fatalf("EXPLAIN QUERY PLAN did not use FTS5 virtual table index:\n%s", planText)
	}
	if !strings.Contains(planText, "SEARCH tenant USING INTEGER PRIMARY KEY") {
		t.Fatalf("EXPLAIN QUERY PLAN did not look up tenant by rowid:\n%s", planText)
	}

	// Verify <3-code-point query stays on LIKE fallback.
	shortSQL, shortArgs := sqlitert.RewriteSearch(ctx, rawDB, baseQuery, []any{"%go%"})
	if shortSQL != baseQuery || len(shortArgs) != 1 || shortArgs[0] != "%go%" {
		t.Fatalf("short query should stay on LIKE, got sql=%q args=%v", shortSQL, shortArgs)
	}

	search := func(q string) []string {
		t.Helper()
		rows, total, err := db.Tenant.FindMany(ctx, &TenantFilter{SearchText: &q}, &TenantFindOptions{
			Fields:  TenantFields{Slug: true},
			OrderBy: []TenantOrderBy{{Field: TenantOrderBySlug}},
		})
		if err != nil {
			t.Fatalf("FindMany(%q): %v", q, err)
		}
		if total != len(rows) {
			t.Fatalf("FindMany(%q): total=%d != len(rows)=%d", q, total, len(rows))
		}
		out := make([]string, len(rows))
		for i, row := range rows {
			out[i] = string(row.Slug)
		}
		return out
	}

	cases := []struct {
		query string
		want  []string
	}{
		{"anvil", []string{"tenant-1"}},
		{"ANVIL smooth", []string{"tenant-1"}},
		{"smo", []string{"tenant-1", "tenant-2"}},
		{"go", []string{"tenant-4"}},
		{"a", []string{"tenant-1", "tenant-3", "tenant-4"}},
		{"OR", []string{"tenant-3"}},
		{"AND", []string{"tenant-3"}},
		{"50%", []string{"tenant-3"}},
		{"a_b", []string{}},
		{"50%_off\\", []string{"tenant-3"}},
		{"\"quote\"", []string{"tenant-3"}},
		{"-dash", []string{"tenant-3"}},
		{"foo*bar", []string{"tenant-3"}},
		{"a:b", []string{"tenant-3"}},
		{"go 500", []string{"tenant-4"}},
		{"\U0001F528\U0001F528", []string{"tenant-5"}},
		{"\U0001F528\U0001F528\U0001F528", []string{"tenant-5"}},
		{"\U0001F44D\U0001F3FD", []string{"tenant-5"}},
		{"   ", []string{"tenant-1", "tenant-2", "tenant-3", "tenant-4", "tenant-5"}},
	}
	for _, tc := range cases {
		if got := search(tc.query); !slices.Equal(got, tc.want) {
			t.Errorf("search(%q) = %v, want %v", tc.query, got, tc.want)
		}
	}

	// Verify FindOne + trigger sync on update (search field change), update
	// (non-search field change), and delete, plus FTS5 integrity-check.
	qAnvil := "anvil"
	t1, err := db.Tenant.FindOne(ctx, &TenantFilter{SearchText: &qAnvil}, &TenantFindOptions{
		Fields: TenantFields{Id: true, Slug: true},
	})
	if err != nil {
		t.Fatalf("FindOne(anvil): %v", err)
	}
	id1 := *t1.Id
	newName := types.IdentityName("Copper Wrench")
	if _, err := db.Tenant.UpdateOne(ctx, id1, &TenantUpdate{Name: &newName}); err != nil {
		t.Fatalf("UpdateOne name: %v", err)
	}
	if got := search("anvil"); len(got) != 0 {
		t.Errorf("after rename search(anvil) = %v, want empty", got)
	}
	if got := search("wrench"); !slices.Equal(got, []string{"tenant-1"}) {
		t.Errorf("after rename search(wrench) = %v, want [tenant-1]", got)
	}

	// Update non-search field only (seatCount): FTS index must stay valid.
	seats := 99.0
	if _, err := db.Tenant.UpdateOne(ctx, id1, &TenantUpdate{SeatCount: &seats}); err != nil {
		t.Fatalf("UpdateOne seatCount: %v", err)
	}
	if got := search("wrench"); !slices.Equal(got, []string{"tenant-1"}) {
		t.Errorf("after non-search update search(wrench) = %v, want [tenant-1]", got)
	}

	// Delete row via SearchText filter (UpdateMany / DeleteMany also rewrite search).
	qKettle := "kettle"
	deleted, err := db.Tenant.DeleteMany(ctx, &TenantFilter{SearchText: &qKettle})
	if err != nil {
		t.Fatalf("DeleteMany(kettle): %v", err)
	}
	if deleted != 1 {
		t.Fatalf("DeleteMany(kettle) = %d, want 1", deleted)
	}
	if got := search("kettle"); len(got) != 0 {
		t.Errorf("after delete search(kettle) = %v, want empty", got)
	}

	if _, err := rawDB.ExecContext(ctx, "INSERT INTO \"tenant_search_fts\" (\"tenant_search_fts\") VALUES ('integrity-check')"); err != nil {
		t.Fatalf("FTS5 integrity-check failed: %v", err)
	}
}
`
