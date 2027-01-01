package ormgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
)

// TestFindManyWithTotalOnSQLite generates the ORM of findTotalSchema with
// its repositories on SQLite under go.orm_find_total = "with_total" and
// runs findTotalSQLiteORMTest in it against a SQLite file
// (modernc.org/sqlite). FindMany's total is the rows it returns without
// WithTotal, with or without SkipCount, and every matching row with it; a
// read with no Limit returns every row when 100 match and refuses 150 with
// ErrDefaultLimitExceeded and no rows; a Limit of 150 reads 150; WithTotal
// with no Limit returns 100 rows and the total 150; and ListVersions with
// no Limit refuses 150 versions.
func TestFindManyWithTotalOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping SQLite compile and runtime test in -short mode")
	}
	schema := loadFindTotalSchema(t)
	if err := addTestHasMany(schema, "Shelf", "books", "Book"); err != nil {
		t.Fatal(err)
	}
	ormDir := generateORMModuleOf(t, schema, findTotalService, func(o *Options) {
		o.Naming = findTotalWithTotal
		o.SQLite = true
	})
	model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: findTotalService}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("the SQLite model: %v", err)
	}
	ddl, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ormDir, "testdata", "sqlite.sql"), []byte(ddl), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ormDir, "find_total_sqlite_test.go"), []byte(findTotalSQLiteORMTest), 0o644); err != nil {
		t.Fatal(err)
	}
	require := exec.Command("go", "mod", "edit", "-require=modernc.org/sqlite@"+sqliteDriverVersion)
	require.Dir = ormDir
	if out, err := require.CombinedOutput(); err != nil {
		t.Fatalf("go mod edit: %v\n%s", err, out)
	}
	tidyGeneratedModule(t, ormDir)
	cmd := exec.Command("go", "test", "-count=1", "-v", "-run", "^TestSQLite", ".")
	cmd.Dir = ormDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go test in the generated SQLite ORM module: %v\n%s", err, out)
	}
	for _, name := range []string{
		"TestSQLiteFindManyCountsOnlyWithTotal",
		"TestSQLiteHasManyDefaultOrder",
		"TestSQLiteFindManyWithNoLimitNeverReturnsPartOfTheRows",
		"TestSQLiteListVersionsWithNoLimitNeverReturnsPartOfTheRows",
	} {
		if !strings.Contains(string(out), "--- PASS: "+name+" ") {
			t.Errorf("the generated ORM module did not pass %s:\n%s", name, out)
		}
	}
}

// findTotalSQLiteORMTest is the generated module's test.
const findTotalSQLiteORMTest = `package orm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	types "example.com/schemas/types/go/find-total"
	_ "modernc.org/sqlite"
)

// openFindTotal opens the generated ORM on a SQLite file with n books on
// one shelf.
func openFindTotal(t *testing.T, n int) (*SQLiteDatabase, context.Context) {
	t.Helper()
	ddl, err := os.ReadFile("testdata/sqlite.sql")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "books.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	db, err := OpenSQLite(ctx, raw)
	if err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	shelf, err := db.Shelf.CreateOne(ctx, &types.Shelf{Name: "main"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if _, err := db.Book.CreateOne(ctx, &types.Book{Title: fmt.Sprintf("book %d", i), Shelf: types.Shelf{Id: shelf.Id}}); err != nil {
			t.Fatal(err)
		}
	}
	return db, ctx
}

// With no explicit order, a limited relation reads the lowest keys first.
func TestSQLiteHasManyDefaultOrder(t *testing.T) {
	db, ctx := openFindTotal(t, 3)
	books, _, err := db.Book.FindMany(ctx, nil, &BookFindOptions{
		Fields: BookFields{Id: true}, OrderBy: []BookOrderBy{{Field: BookOrderById}},
	})
	if err != nil || len(books) != 3 {
		t.Fatalf("FindMany = %d books, %v", len(books), err)
	}
	shelves, total, err := db.Shelf.FindMany(ctx, nil, &ShelfFindOptions{
		Fields: ShelfFields{BooksNested: &BookFields{Id: true}, BooksLimit: 2},
		WithTotal: true,
	})
	if err != nil || total != 1 || len(shelves) != 1 {
		t.Fatalf("FindMany = %d shelves, total %d, %v", len(shelves), total, err)
	}
	got := shelves[0].Books
	if len(got) != 2 || *got[0].Id != *books[0].Id || *got[1].Id != *books[1].Id {
		t.Fatalf("books = %+v, want the first two by id", got)
	}
}

// Without WithTotal FindMany's total is the rows it returns; with it, every
// matching row, and SkipCount changes nothing.
func TestSQLiteFindManyCountsOnlyWithTotal(t *testing.T) {
	db, ctx := openFindTotal(t, 3)
	fields := BookFields{Id: true}
	for _, tc := range []struct {
		name      string
		opts      *BookFindOptions
		wantTotal int
	}{
		{"without total", &BookFindOptions{Fields: fields, Limit: 2}, 2},
		{"SkipCount alone", &BookFindOptions{Fields: fields, Limit: 2, SkipCount: true}, 2},
		{"with total", &BookFindOptions{Fields: fields, Limit: 2, WithTotal: true}, 3},
		{"with total and SkipCount", &BookFindOptions{Fields: fields, Limit: 2, WithTotal: true, SkipCount: true}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, total, err := db.Book.FindMany(ctx, nil, tc.opts)
			if err != nil {
				t.Fatalf("FindMany: %v", err)
			}
			if len(got) != 2 || total != tc.wantTotal {
				t.Fatalf("FindMany = %d rows, total %d; want 2, %d", len(got), total, tc.wantTotal)
			}
		})
	}
}

// A FindMany with no Limit returns every matching row or an error, and a
// read with WithTotal gets its first page and the total.
func TestSQLiteFindManyWithNoLimitNeverReturnsPartOfTheRows(t *testing.T) {
	fields := BookFields{Id: true}

	t.Run("every row fits", func(t *testing.T) {
		db, ctx := openFindTotal(t, DefaultFindLimit)
		got, total, err := db.Book.FindMany(ctx, nil, &BookFindOptions{Fields: fields})
		if err != nil {
			t.Fatalf("FindMany: %v", err)
		}
		if len(got) != DefaultFindLimit || total != DefaultFindLimit {
			t.Fatalf("FindMany = %d rows, total %d; want %d, %d", len(got), total, DefaultFindLimit, DefaultFindLimit)
		}
	})

	db, ctx := openFindTotal(t, DefaultFindLimit+50)

	t.Run("more rows match than the default", func(t *testing.T) {
		got, total, err := db.Book.FindMany(ctx, nil, &BookFindOptions{Fields: BookFields{Id: true, Shelf: true}})
		if !errors.Is(err, ErrDefaultLimitExceeded) || !strings.Contains(err.Error(), "Book.FindMany") {
			t.Fatalf("FindMany err = %v, want Book.FindMany's ErrDefaultLimitExceeded", err)
		}
		if got != nil || total != 0 {
			t.Fatalf("FindMany = %d rows, total %d; want none with the error", len(got), total)
		}
	})

	t.Run("an explicit limit reads past the default", func(t *testing.T) {
		got, total, err := db.Book.FindMany(ctx, nil, &BookFindOptions{Fields: fields, Limit: DefaultFindLimit + 50})
		if err != nil {
			t.Fatalf("FindMany: %v", err)
		}
		if len(got) != DefaultFindLimit+50 || total != DefaultFindLimit+50 {
			t.Fatalf("FindMany = %d rows, total %d; want %d, %d", len(got), total, DefaultFindLimit+50, DefaultFindLimit+50)
		}
	})

	t.Run("with total the first page shows the rest", func(t *testing.T) {
		got, total, err := db.Book.FindMany(ctx, nil, &BookFindOptions{Fields: fields, WithTotal: true})
		if err != nil {
			t.Fatalf("FindMany: %v", err)
		}
		if len(got) != DefaultFindLimit || total != DefaultFindLimit+50 {
			t.Fatalf("FindMany = %d rows, total %d; want %d, %d", len(got), total, DefaultFindLimit, DefaultFindLimit+50)
		}
	})
}

// historyOf gives the one book n versions: its insert and n-1 updates.
func historyOf(t *testing.T, db *SQLiteDatabase, ctx context.Context, n int) types.IdentityUUID {
	t.Helper()
	books, _, err := db.Book.FindMany(ctx, nil, &BookFindOptions{Fields: BookFields{Id: true}, Limit: 1})
	if err != nil || len(books) != 1 {
		t.Fatalf("FindMany = %d books, err %v; want 1", len(books), err)
	}
	id := *books[0].Id
	for i := 1; i < n; i++ {
		title := fmt.Sprintf("edition %d", i)
		if _, err := db.Book.UpdateOne(ctx, id, &BookUpdate{Title: &title}); err != nil {
			t.Fatalf("UpdateOne: %v", err)
		}
	}
	return id
}

// A history list read with no Limit returns every version when no more
// than DefaultFindLimit match, and refuses a longer history.
func TestSQLiteListVersionsWithNoLimitNeverReturnsPartOfTheRows(t *testing.T) {
	t.Run("every version fits", func(t *testing.T) {
		db, ctx := openFindTotal(t, 1)
		id := historyOf(t, db, ctx, DefaultFindLimit)
		got, err := db.Book.ListVersions(ctx, id, nil)
		if err != nil {
			t.Fatalf("ListVersions: %v", err)
		}
		if len(got) != DefaultFindLimit {
			t.Fatalf("ListVersions = %d versions, want %d", len(got), DefaultFindLimit)
		}
	})

	db, ctx := openFindTotal(t, 1)
	id := historyOf(t, db, ctx, DefaultFindLimit+50)

	t.Run("more versions match than the default", func(t *testing.T) {
		got, err := db.Book.ListVersions(ctx, id, nil)
		if !errors.Is(err, ErrDefaultLimitExceeded) {
			t.Fatalf("ListVersions err = %v, want ErrDefaultLimitExceeded", err)
		}
		if got != nil {
			t.Fatalf("ListVersions = %d versions, want none with the error", len(got))
		}
	})

	t.Run("an explicit limit pages the history", func(t *testing.T) {
		first, err := db.Book.ListVersions(ctx, id, &BookHistoryOptions{Limit: DefaultFindLimit})
		if err != nil {
			t.Fatalf("ListVersions: %v", err)
		}
		rest, err := db.Book.ListVersions(ctx, id, &BookHistoryOptions{Limit: DefaultFindLimit, Offset: DefaultFindLimit})
		if err != nil {
			t.Fatalf("ListVersions: %v", err)
		}
		if len(first) != DefaultFindLimit || len(rest) != 50 {
			t.Fatalf("ListVersions pages = %d and %d versions, want %d and 50", len(first), len(rest), DefaultFindLimit)
		}
	})
}
`
