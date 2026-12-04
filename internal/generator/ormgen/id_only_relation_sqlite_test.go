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

// idOnlySQLiteORMCases are the cases idOnlySQLiteORMTest runs, by name.
var idOnlySQLiteORMCases = []string{
	"TestSQLiteIDOnlyRelationReadsNoRow/FindMany",
	"TestSQLiteIDOnlyRelationReadsNoRow/GetOne",
	"TestSQLiteIDOnlyRelationReadsNoRow/another_field_reads_the_shelf",
	"TestSQLiteIDOnlyRelationReadsNoRow/a_deleted_shelf_keeps_its_id_either_way",
}

// TestIDOnlyRelationOnSQLite generates the ORM of idOnlySchema with its
// repositories on SQLite and runs idOnlySQLiteORMTest in it against a SQLite
// file (modernc.org/sqlite) whose driver records the statements it runs. A
// to-one relation selected by its id alone reads no row of the target in
// FindMany and GetOne: the nested value is the id the row's foreign key
// holds, a null foreign key gives none, and a soft-deleted target keeps its
// id as it did when the read left it out. A selection of another field
// reads the target.
func TestIDOnlyRelationOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping SQLite compile and runtime test in -short mode")
	}
	schema := loadIDOnlySchema(t)
	ormDir := generateORMModuleOf(t, schema, idOnlyService, func(o *Options) { o.SQLite = true })
	model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: idOnlyService}, sqlmigrate.SQLite)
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
	if err := os.WriteFile(filepath.Join(ormDir, "id_only_sqlite_test.go"), []byte(idOnlySQLiteORMTest), 0o644); err != nil {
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
	for _, name := range idOnlySQLiteORMCases {
		if !strings.Contains(string(out), "--- PASS: "+name+" ") {
			t.Errorf("the generated ORM module did not pass %s:\n%s", name, out)
		}
	}
}

// idOnlySQLiteORMTest is the generated module's test.
const idOnlySQLiteORMTest = `package orm

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sync"
	"testing"
	"time"

	types "example.com/schemas/types/go/id-only"
	_ "modernc.org/sqlite"
)

// statements records the statements a connection runs.
type statements struct {
	mu   sync.Mutex
	sent []string
}

func (s *statements) add(query string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, query)
}

func (s *statements) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = nil
}

var fromTable = regexp.MustCompile(` + "`" + `(?i)\bFROM\s+"?(\w+)"?` + "`" + `)

// reads says whether a statement run since the last reset reads table.
func (s *statements) reads(table string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, query := range s.sent {
		for _, m := range fromTable.FindAllStringSubmatch(query, -1) {
			if m[1] == table {
				return true
			}
		}
	}
	return false
}

// sqliteConn is what the SQLite driver's connections do.
type sqliteConn interface {
	driver.Conn
	driver.QueryerContext
	driver.ExecerContext
	driver.ConnPrepareContext
	driver.ConnBeginTx
}

// recordingDriver is the SQLite driver, recording each statement its
// connections run.
type recordingDriver struct {
	driver.Driver
	log *statements
}

func (d recordingDriver) Open(name string) (driver.Conn, error) {
	c, err := d.Driver.Open(name)
	if err != nil {
		return nil, err
	}
	return recordingConn{c.(sqliteConn), d.log}, nil
}

type recordingConn struct {
	sqliteConn
	log *statements
}

func (c recordingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.log.add(query)
	return c.sqliteConn.QueryContext(ctx, query, args)
}

func (c recordingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	c.log.add(query)
	return c.sqliteConn.PrepareContext(ctx, query)
}

var (
	recorded     = &statements{}
	registerOnce sync.Once
)

// openIDOnly opens the generated ORM on a SQLite file: a library, shelves
// a and b and gone, gone soft-deleted, and books one (shelf a, previously
// b), two (shelf a) and three (shelf gone).
func openIDOnly(t *testing.T) (*SQLiteDatabase, context.Context, map[string]types.IdentityUUID) {
	t.Helper()
	registerOnce.Do(func() {
		base, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			panic(err)
		}
		sql.Register("recording-sqlite", recordingDriver{base.Driver(), recorded})
		_ = base.Close()
	})
	ddl, err := os.ReadFile("testdata/sqlite.sql")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	raw, err := sql.Open("recording-sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "books.sqlite")))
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
	lib, err := db.Library.CreateOne(ctx, &types.Library{Name: "main"})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]types.IdentityUUID{}
	for _, name := range []string{"a", "b", "gone"} {
		shelf, err := db.Shelf.CreateOne(ctx, &types.Shelf{Name: name, Library: types.Library{Id: lib.Id}})
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = *shelf.Id
	}
	if _, err := raw.ExecContext(ctx, "UPDATE shelf SET deleted_at = ? WHERE name = 'gone'", time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	a, b, gone := ids["a"], ids["b"], ids["gone"]
	for _, book := range []*types.Book{
		{Title: "one", Shelf: types.Shelf{Id: &a}, PreviousShelf: &types.Shelf{Id: &b}},
		{Title: "two", Shelf: types.Shelf{Id: &a}},
		{Title: "three", Shelf: types.Shelf{Id: &gone}},
	} {
		created, err := db.Book.CreateOne(ctx, book)
		if err != nil {
			t.Fatal(err)
		}
		ids[book.Title] = *created.Id
	}
	var live int
	if err := raw.QueryRowContext(ctx, "SELECT count(*) FROM shelf WHERE deleted_at IS NULL").Scan(&live); err != nil || live != 2 {
		t.Fatalf("live shelves = %d, err %v; want a and b", live, err)
	}
	recorded.reset()
	return db, ctx, ids
}

// idAlone says whether shelf holds id and no other field, as a read of its
// id alone gives it.
func idAlone(shelf types.Shelf, id types.IdentityUUID) bool {
	return shelf.Id != nil && *shelf.Id == id && shelf.Name == "" && shelf.Library.Id == nil && shelf.DeletedAt == nil && shelf.DeletedBy == nil
}

func TestSQLiteIDOnlyRelationReadsNoRow(t *testing.T) {
	db, ctx, ids := openIDOnly(t)
	idOnly := BookFields{
		Id:                  true,
		Title:               true,
		ShelfNested:         ShelfFields{Id: true},
		PreviousShelfNested: ShelfFields{Id: true},
	}
	shelfOf := map[string]string{"one": "a", "two": "a", "three": "gone"}
	check := func(t *testing.T, book *types.Book) {
		t.Helper()
		if !idAlone(book.Shelf, ids[shelfOf[book.Title]]) {
			t.Errorf("book %s's shelf = %+v, want shelf %s's id alone", book.Title, book.Shelf, shelfOf[book.Title])
		}
		if book.Title == "one" {
			if book.PreviousShelf == nil || !idAlone(*book.PreviousShelf, ids["b"]) {
				t.Errorf("book one's previous shelf = %+v, want shelf b's id alone", book.PreviousShelf)
			}
		} else if book.PreviousShelf != nil {
			t.Errorf("book %s's previous shelf = %+v, want none for its null foreign key", book.Title, *book.PreviousShelf)
		}
	}

	t.Run("FindMany", func(t *testing.T) {
		recorded.reset()
		books, _, err := db.Book.FindMany(ctx, nil, &BookFindOptions{Fields: idOnly, Limit: 10, SkipCount: true})
		if err != nil {
			t.Fatalf("FindMany: %v", err)
		}
		if len(books) != 3 {
			t.Fatalf("FindMany = %d books, want 3", len(books))
		}
		for _, book := range books {
			check(t, book)
		}
		if recorded.reads("shelf") {
			t.Errorf("FindMany read the shelf table: %q", recorded.sent)
		}
	})

	t.Run("GetOne", func(t *testing.T) {
		for _, title := range []string{"one", "two", "three"} {
			recorded.reset()
			book, err := db.Book.GetOne(ctx, ids[title], &BookGetOptions{Fields: idOnly})
			if err != nil {
				t.Fatalf("GetOne: %v", err)
			}
			check(t, book)
			if recorded.reads("shelf") {
				t.Errorf("GetOne read the shelf table: %q", recorded.sent)
			}
		}
	})

	t.Run("another field reads the shelf", func(t *testing.T) {
		recorded.reset()
		fields := idOnly
		fields.ShelfNested = ShelfFields{Id: true, Name: true}
		book, err := db.Book.GetOne(ctx, ids["one"], &BookGetOptions{Fields: fields})
		if err != nil {
			t.Fatalf("GetOne: %v", err)
		}
		if book.Shelf.Name != "a" {
			t.Errorf("book one's shelf = %+v, want shelf a by name", book.Shelf)
		}
		if !recorded.reads("shelf") {
			t.Errorf("GetOne did not read the shelf table: %q", recorded.sent)
		}
	})

	t.Run("a deleted shelf keeps its id either way", func(t *testing.T) {
		read, err := db.Book.GetOne(ctx, ids["three"], &BookGetOptions{Fields: BookFields{Id: true, Title: true, ShelfNested: ShelfFields{Id: true, Name: true}}})
		if err != nil {
			t.Fatalf("GetOne: %v", err)
		}
		if !idAlone(read.Shelf, ids["gone"]) {
			t.Errorf("book three's shelf read by name = %+v, want shelf gone's id alone", read.Shelf)
		}
		alone, err := db.Book.GetOne(ctx, ids["three"], &BookGetOptions{Fields: BookFields{Id: true, ShelfNested: ShelfFields{Id: true}}})
		if err != nil {
			t.Fatalf("GetOne: %v", err)
		}
		if !reflect.DeepEqual(alone.Shelf, read.Shelf) {
			t.Errorf("book three's id-only shelf = %+v, want %+v as the read gives it", alone.Shelf, read.Shelf)
		}
	})
}
`
