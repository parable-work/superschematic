package ormgen

import (
	"os"
	"strings"
	"testing"
)

// A relation edge with no per-parent limit must page through every child
// in the requested order, including sort columns the client did not select.
func TestGeneratedRelationPages(t *testing.T) {
	if testing.Short() {
		t.Skip("requires building a generated module")
	}
	schema := loadIDOnlySchema(t)
	if err := addTestHasMany(schema, "Library", "shelves", "Shelf"); err != nil {
		t.Fatal(err)
	}
	ormDir := generateORMModuleOf(t, schema, idOnlyService, func(o *Options) { o.SQLite = true })
	out := runSQLiteTestIn(t, ormDir, schema, idOnlyService, relationPagesORMTest, "TestRelationPages")
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != "" && !strings.Contains(out, "--- PASS: TestRelationPages/postgres") {
		t.Fatalf("Postgres relation pages did not run:\n%s", out)
	}
}

var relationPagesORMTest = `package orm

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	types "example.com/schemas/types/go/id-only"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/schema/go/ormutil"
	_ "modernc.org/sqlite"
)

type pageTrace struct{ reads int }

func (p *pageTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, fmt.Sprintf(" LIMIT %d", ormutil.RelationPageSize+1)) && !strings.Contains(d.SQL, " OFFSET ") {
		p.reads++
	}
	return ctx
}
func (*pageTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestRelationPages(t *testing.T) {
	t.Run("postgres", func(t *testing.T) {` + strings.NewReplacer(
	"PREFIX", "ormgen_relation_pages",
	"pool, err := pgxpool.NewWithConfig", "trace := &pageTrace{}; cfg.ConnConfig.Tracer = trace; pool, err := pgxpool.NewWithConfig",
).Replace(pageTestSetup) + `
		checkRelationPages(t, ctx, db, false)
		if trace.reads != 6 {
			t.Fatalf("two unlimited includes ran %d bounded reads without OFFSET, want 6", trace.reads)
		}
	})
	t.Run("sqlite", func(t *testing.T) {
		raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "books.sqlite")))
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		ddl, err := os.ReadFile("testdata/sqlite.sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = raw.Exec(string(ddl)); err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		db, err := OpenSQLite(ctx, raw)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		checkRelationPages(t, ctx, db, true)
	})
}

func checkRelationPages(t *testing.T, ctx context.Context, db DatabaseInterface, sqlite bool) {
	library, err := db.GetLibraryRepository().CreateOne(ctx, &types.Library{Name: "main"})
	if err != nil {
		t.Fatal(err)
	}
	const n = 2*ormutil.RelationPageSize + 3
	shelves := make([]*types.Shelf, n)
	name := func(i int) string { return fmt.Sprintf("s%04d", i) }
	for i := range shelves {
		shelves[i] = &types.Shelf{Name: name(i), Library: types.Library{Id: library.Id}}
	}
	created, err := db.GetShelfRepository().CreateMany(ctx, shelves)
	if err != nil {
		t.Fatal(err)
	}
	ctx = WithUserID(ctx, *library.Id)
	if err := db.GetShelfRepository().DeleteOne(ctx, *created[0].Id); err != nil {
		t.Fatal(err)
	}

	include := LibraryFields{ShelvesNested: &ShelfFields{Id: true}}
	read := func() []types.Shelf {
		t.Helper()
		got, err := db.GetLibraryRepository().GetOne(ctx, *library.Id, &LibraryGetOptions{Fields: include})
		if err != nil {
			t.Fatal(err)
		}
		return got.Shelves
	}
	seen := make(map[types.IdentityUUID]bool)
	for _, row := range read() {
		if row.Id == nil || seen[*row.Id] || *row.Id == *created[0].Id {
			t.Fatalf("default order lost or repeated a key or included the deleted shelf: %+v", row)
		}
		seen[*row.Id] = true
	}
	if len(seen) != n-1 {
		t.Fatalf("read %d live shelves, want %d", len(seen), n-1)
	}

	include.ShelvesNested = &ShelfFields{Name: true}
	include.ShelvesIncludeDeleted = true
	include.ShelvesOrderBy = []ShelfOrderBy{
		{Library: &LibraryOrderBy{Field: LibraryOrderByName}},
		{Field: ShelfOrderByDeletedAt},
		{Field: ShelfOrderByName, Desc: true},
	}
	rows := read()
	if len(rows) != n {
		t.Fatalf("read %d shelves, want %d", len(rows), n)
	}
	for i, row := range rows {
		// Ascending NULLs come last on Postgres and first on SQLite.
		want := (n - i) % n
		if sqlite {
			want = n - 1 - i
		}
		if row.Id != nil || row.Name != name(want) {
			t.Fatalf("ordered shelf %d: id=%v, name=%q, want nil and %q", i, row.Id, row.Name, name(want))
		}
	}
	include.ShelvesLimit = 2
	limited := read()
	if len(limited) != 2 || limited[0].Name != rows[0].Name || limited[1].Name != rows[1].Name {
		t.Fatalf("explicit limit or order changed: %+v", limited)
	}
}
`
