package ormgen

import (
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/loader/access"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/registry"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
)

//go:embed testdata/sqlite/audience_queue_results_test.go
var sqliteAudienceQueueTest string

// TestAudienceQueueOnSQLite holds the generated Go ORM on SQLite to an
// audience resolved through a queue (D156, #734), the cases of
// TestAudienceQueueOnPostgres: a folder's change of audience enqueues it
// once through its cascade trigger and leaves its pages as they were, and
// a page read right after SQLiteDatabase.ResolveAudience drains the queue
// shows the folder's new audience. audience_resolve.go holds the SQLite
// statement; outside -short mode the generated module runs
// audience_queue_results_test.go over a SQLite file, which needs no
// database server.
func TestAudienceQueueOnSQLite(t *testing.T) {
	const fixture = "fixture-audience-queue-db"
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", fixture, err)
	}
	if testing.Short() {
		t.Skip("skipping the generated ORM's audience queue on SQLite in -short mode")
	}
	ormDir := generateORMModuleAt(t, filepath.Join(fixturesDir, fixture), fixture, func(o *Options) { o.SQLite = true })
	resolve, err := os.ReadFile(filepath.Join(ormDir, "audience_resolve.go"))
	if err != nil {
		t.Fatalf("the generated ORM has no audience_resolve.go: %v", err)
	}
	for _, want := range []string{
		"func (db *SQLiteDatabase) ResolveAudience(ctx context.Context, childTable, parentKey string) (int64, error) {",
		`WHERE folder_id = ?1 AND audience = 'inherit' AND (?2 IS NULL OR id > ?2) ORDER BY 1 LIMIT ?3`,
	} {
		if !strings.Contains(string(resolve), want) {
			t.Errorf("audience_resolve.go lacks %s:\n%s", want, resolve)
		}
	}
	out := runSQLiteTestIn(t, ormDir, schema, fixture, sqliteAudienceQueueTest, "TestAudienceQueueOnSQLite")
	for _, name := range audienceQueueORMCases {
		if want := "--- PASS: TestAudienceQueueOnSQLite/" + strings.ReplaceAll(name, " ", "_"); !strings.Contains(out, want) {
			t.Errorf("the generated module's test did not pass %q:\n%s", name, out)
		}
	}
}

// TestTheSearchIndexFollowsAQueuedAudience: the search index's copy of a
// row's audience follows the row's resolving (D155, #734). It takes
// fixture-search-db, whose documents inherit their folder's audience and
// are @searchable, with the documents' @audience naming
// fixture-audience-queue-db's AudienceResolving, writes its DDL and the
// documents' resolve statement in each dialect into a module of the
// test's own and runs searchFollowsAudienceTest there over a SQLite file
// (modernc.org/sqlite), and on the Postgres at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL when it is set: a folder made
// private leaves its documents' index rows as they were, as their rows,
// until the statement resolves the folder's documents, as the worker
// does, when both follow it.
func TestTheSearchIndexFollowsAQueuedAudience(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the search index of a queued audience in -short mode")
	}
	const fixture = "fixture-search-db"
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", fixture, err)
	}
	queued, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-audience-queue-db"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load fixture-audience-queue-db: %v", err)
	}
	schema.Types["AudienceResolving"] = queued.Types["AudienceResolving"]
	schema.Types["Document"].Audience.Queue = "AudienceResolving"
	access.Expand(schema)
	model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: fixture}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("the SQLite model of %s: %v", fixture, err)
	}
	ddl, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	tables, err := sqlutil.TablesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	var resolve, sqliteResolve string
	for _, table := range tables {
		if table.Type == "Document" && table.Audience != nil {
			resolve, sqliteResolve = table.Audience.Resolve, table.Audience.SQLiteResolve
		}
	}
	if resolve == "" || sqliteResolve == "" {
		t.Fatal("Document, whose @audience names a queue, has no Resolve or SQLiteResolve")
	}
	postgres, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: fixture})
	if err != nil {
		t.Fatalf("the Postgres DDL of %s: %v", fixture, err)
	}
	dir := t.TempDir()
	if err := sqlgen.WriteDDL(postgres, filepath.Join(dir, "postgres")); err != nil {
		t.Fatal(err)
	}
	createSQL := filepath.Join(dir, "postgres", "create.sql")
	pgtest.WriteCreateSQL(t, createSQL, createSQL)
	for name, text := range map[string]string{
		"go.mod":                "module example.com/searchfollows\n\ngo 1.24\n\nrequire (\n\tgithub.com/jackc/pgx/v5 " + pgxVersion + "\n\tmodernc.org/sqlite " + sqliteDriverVersion + "\n)\n",
		"sqlite.sql":            ddl,
		"resolve.sql":           sqliteResolve,
		"postgres/resolve.sql":  resolve,
		"search_follow_test.go": searchFollowsAudienceTest,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tidyGeneratedModule(t, dir)
	cmd := exec.Command("go", "test", "-count=1", "-v", "-run", "^TestSearchFollowsAudience$", ".")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- PASS: TestSearchFollowsAudience/sqlite ") {
		t.Fatalf("the search index does not follow the queued audience: %v\n%s", err, out)
	}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != "" && !strings.Contains(string(out), "--- PASS: TestSearchFollowsAudience/postgres ") {
		t.Fatalf("the search index does not follow the queued audience on Postgres:\n%s", out)
	}
}

// pgxVersion is the pgx the test module's Postgres run reads through.
const pgxVersion = "v5.11.0"

// searchFollowsAudienceTest is the test module's test: on SQLite, and on
// Postgres in a schema of its own when SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL
// is set.
const searchFollowsAudienceTest = `package searchfollows

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

const (
	folder = "00000000-0000-4000-8000-0000000000f1"
	alice  = "00000000-0000-4000-8000-00000000a11c"
)

// dialect is how the test reads and writes one database.
type dialect struct {
	db      *sql.DB
	resolve string
	// p is the nth parameter; text is a resolved audience as text, NULL
	// as everyone; private is alice's alone.
	p       func(n int) string
	text    func(column string) string
	private string
}

func TestSearchFollowsAudience(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "search.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		follows(t, "sqlite.sql", dialect{
			db: db, resolve: "resolve.sql",
			p:       func(n int) string { return fmt.Sprintf("?%d", n) },
			text:    func(c string) string { return "COALESCE(" + c + ", 'everyone')" },
			private: "[\"" + alice + "\"]",
		})
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
		if dsn == "" {
			t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run on Postgres")
		}
		admin, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer admin.Close()
		schema := fmt.Sprintf("search_follows_%d", time.Now().UnixNano())
		if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
			t.Fatal(err)
		}
		defer admin.Exec("DROP SCHEMA " + schema + " CASCADE")
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		q.Set("search_path", schema+",public")
		u.RawQuery = q.Encode()
		db, err := sql.Open("pgx", u.String())
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		follows(t, "postgres/create.sql", dialect{
			db: db, resolve: "postgres/resolve.sql",
			p:       func(n int) string { return fmt.Sprintf("$%d", n) },
			text:    func(c string) string { return "COALESCE(" + c + "::text, 'everyone')" },
			private: "{" + alice + "}",
		})
	})
}

// follows holds the documents' index rows to their rows' audience: a
// folder made private leaves both as they were until the worker's
// statement resolves the folder's documents, when both follow it.
func follows(t *testing.T, ddlFile string, d dialect) {
	ctx := context.Background()
	ddl, err := os.ReadFile(ddlFile)
	if err != nil {
		t.Fatal(err)
	}
	resolve, err := os.ReadFile(d.resolve)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.ExecContext(ctx, string(ddl)); err != nil {
		t.Fatalf("the DDL: %v", err)
	}
	exec := func(text string, args ...any) {
		t.Helper()
		if _, err := d.db.ExecContext(ctx, text, args...); err != nil {
			t.Fatalf("%s: %v", text, err)
		}
	}
	// audiences are the documents' resolved audiences and their index
	// rows', in key order.
	audiences := func() (rows, index []string) {
		t.Helper()
		for query, into := range map[string]*[]string{
			"SELECT " + d.text("effective_audience") + " FROM document ORDER BY id":                                        &rows,
			"SELECT " + d.text("audience") + " FROM search_index WHERE source_table = 'Document' ORDER BY source_key": &index,
		} {
			found, err := d.db.QueryContext(ctx, query)
			if err != nil {
				t.Fatal(err)
			}
			for found.Next() {
				var a string
				if err := found.Scan(&a); err != nil {
					t.Fatal(err)
				}
				*into = append(*into, a)
			}
			found.Close()
		}
		return rows, index
	}
	exec("INSERT INTO folder (id, name, owner) VALUES ("+d.p(1)+", 'a folder', "+d.p(2)+")", folder, alice)
	exec("INSERT INTO document (id, folder_id, title, created_by) VALUES ('00000000-0000-4000-8000-0000000000d1', "+d.p(1)+", 'one', "+d.p(2)+"), ('00000000-0000-4000-8000-0000000000d2', "+d.p(1)+", 'two', "+d.p(2)+")", folder, alice)
	// The index rows the search queue's worker writes, each with its row's audience.
	exec("INSERT INTO search_index (source_table, source_key, title, audience, agents) SELECT 'Document', CAST(id AS TEXT), title, effective_audience, effective_agents FROM document")
	exec("UPDATE folder SET audience = 'private' WHERE id = "+d.p(1), folder)
	var queued int
	if err := d.db.QueryRowContext(ctx, "SELECT count(*) FROM audience_resolving_queue WHERE child_table = 'Document' AND parent_key = "+d.p(1), folder).Scan(&queued); err != nil || queued != 1 {
		t.Fatalf("the folder's change enqueued %d messages (%v), want one", queued, err)
	}
	rows, index := audiences()
	if len(rows) != 2 || len(index) != 2 {
		t.Fatalf("the documents are %v and their index rows %v", rows, index)
	}
	for i := range rows {
		if rows[i] != "everyone" || index[i] != "everyone" {
			t.Fatalf("before the worker runs the documents are %v and their index rows %v, want everyone's", rows, index)
		}
	}
	// What the worker runs for the folder's message: one batch.
	var n int64
	var last *string
	if err := d.db.QueryRowContext(ctx, string(resolve), folder, nil, 500).Scan(&n, &last); err != nil || n != 2 || last == nil {
		t.Fatalf("the resolve answered %d, %v (%v); want the folder's 2 documents", n, last, err)
	}
	rows, index = audiences()
	for i := range rows {
		if rows[i] != d.private || index[i] != d.private {
			t.Fatalf("once the worker has run the documents are %v and their index rows %v, want %s", rows, index, d.private)
		}
	}
}
`
