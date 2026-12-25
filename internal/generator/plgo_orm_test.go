package generator

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// plGoORMTest runs test, whose source is source, in the generated Go ORM of
// service over a database of each dialect, which openMentions opens.
func plGoORMTest(t *testing.T, service, test, source string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping a generated ORM's test in -short mode")
	}
	schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Outputs["sql"] = map[string]any{"dialects": []any{"postgres", "sqlite"}}
	cfg.Outputs["types"] = map[string]any{"go": map[string]any{"enabled": true}}
	root := t.TempDir()
	if _, err := Run(schema, cfg, Options{
		OutputRoot: root,
		Paths:      testpaths.Local(t),
		Naming:     naming.Default(),
		Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		LoadDependency: func(name string) (*ir.Schema, error) {
			return nil, fmt.Errorf("no fixture %s", name)
		},
	}); err != nil {
		t.Fatal(err)
	}
	dir := ORMDir(root, service)
	if err := os.MkdirAll(filepath.Join(dir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(root, service), "create.sql"), filepath.Join(dir, "testdata", "postgres.sql"))
	create, err := os.ReadFile(filepath.Join(SQLDir(root, service), SQLiteSubdir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"testdata/sqlite.sql":    string(create),
		"plgo_open_test.go":      plGoOpenMentions,
		"plgo_generated_test.go": source,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(t *testing.T, env string, args ...string) string {
		t.Helper()
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), "CGO_LDFLAGS="+archiveLDFlags(t), env)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	run(t, "", "mod", "tidy")
	run(t, "", "vet", ".")
	for _, dialect := range []string{"postgres", "sqlite"} {
		t.Run(dialect, func(t *testing.T) {
			if dialect == "postgres" && os.Getenv(behaviorServerDatabaseEnv) == "" {
				t.Skip("set " + behaviorServerDatabaseEnv + " to run the test against Postgres")
			}
			out := run(t, "PLGO_DIALECT="+dialect, "test", "-count=1", "-v", "-run", "^"+test+"$", ".")
			if !strings.Contains(out, "--- PASS: "+test+" ") {
				t.Errorf("the generated module's test did not run:\n%s", out)
			}
		})
	}
}

const plGoOpenMentions = `package orm

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	_ "modernc.org/sqlite"
)

// openedSchema is the schema of the last database openMentions opened on
// Postgres.
var openedSchema string

func openMentions(t *testing.T) (DatabaseInterface, func(sql string)) {
	t.Helper()
	ctx := context.Background()
	ddl, err := os.ReadFile("testdata/" + os.Getenv("PLGO_DIALECT") + ".sql")
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("PLGO_DIALECT") == "sqlite" {
		raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "mentions.sqlite")))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = raw.Close() })
		run := func(sql string) {
			t.Helper()
			if _, err := raw.ExecContext(ctx, sql); err != nil {
				t.Fatalf("%v: %.300s", err, sql)
			}
		}
		run(string(ddl))
		db, err := OpenSQLite(ctx, raw)
		if err != nil {
			t.Fatal(err)
		}
		return db, run
	}
	target := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	admin, err := pgxpool.New(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("plgo_mentions_%d", time.Now().UnixNano())
	openedSchema = schema
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	cfg, err := pgxpool.ParseConfig(target)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	run := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%v: %.300s", err, sql)
		}
	}
	run(string(ddl))
	db, err := ConnectWithPool(pool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db, run
}
`
