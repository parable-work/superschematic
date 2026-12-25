package generator

import (
	_ "embed"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

//go:embed testdata/plgo_share_api.go.txt
var plGoShareAPITest string

// TestPlGoShareServer drives the generated Go server of fixture-share-api
// over HTTP (#1360, #1348), on both databases: what each caller reads with a
// link, an account, both or neither; the refusals of a link that ended; the
// operations of links, invitations and mentions; a stream and an export with
// a link; and the MCP tools a link is offered. The schema's two reads of one
// page become @subscribable here, on a clock of one second.
func TestPlGoShareServer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated share server in -short mode")
	}
	const db, api = "fixture-share-db", "fixture-share-api"
	root := testpaths.TempDir(t)
	load := func(name string) (*ir.Schema, *schemaconfig.SchemaConfig) {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, name))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		cfg.Outputs["types"] = map[string]any{"go": map[string]any{"enabled": true}}
		if name == db {
			cfg.Outputs["sql"] = map[string]any{"dialects": []any{"postgres", "sqlite"}}
			return schema, cfg
		}
		cfg.Outputs["api"] = map[string]any{"enabled": true, "language": APILanguageGo, "mcp": true}
		delete(cfg.Outputs, "sdk")
		second := 1
		for _, set := range schema.OperationSets {
			for _, op := range set.Operations {
				if op.Name == "getPage" || op.Name == "sitePage" {
					op.Subscribable = &ir.SubscribableConfig{Watches: []string{"Page"}, RerunIntervalSeconds: &second}
				}
			}
		}
		return schema, cfg
	}
	for _, name := range []string{db, api} {
		schema, cfg := load(name)
		if _, err := Run(schema, cfg, Options{
			OutputRoot:       root,
			Paths:            testpaths.Local(t),
			Naming:           naming.Default(),
			Clock:            codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			LoadDependency:   func(name string) (*ir.Schema, error) { schema, _ := load(name); return schema, nil },
			DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) { _, cfg := load(name); return cfg, true },
		}); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(root, "api", api)
	if err := os.MkdirAll(filepath.Join(dir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(root, db), "create.sql"), filepath.Join(dir, "testdata", "postgres.sql"))
	lite, err := os.ReadFile(filepath.Join(SQLDir(root, db), SQLiteSubdir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	batchOpSDKFile(t, filepath.Join(dir, "testdata", "sqlite.sql"), string(lite))
	batchOpSDKFile(t, filepath.Join(dir, "plgo_share_test.go"), plGoShareAPITest)
	batchOpSDKFile(t, filepath.Join(dir, "plgo_open_test.go"), plGoOpenShare)
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	batchOpSDKCommand(t, dir, env, "go", "mod", "tidy")
	batchOpSDKCommand(t, dir, env, "go", "vet", ".")
	binary := filepath.Join(t.TempDir(), "share.test")
	batchOpSDKCommand(t, dir, env, "go", "test", "-c", "-o", binary, ".")
	for _, dialect := range []string{"postgres", "sqlite"} {
		t.Run(dialect, func(t *testing.T) {
			t.Parallel()
			if dialect == "postgres" && os.Getenv(behaviorServerDatabaseEnv) == "" {
				t.Skip("set " + behaviorServerDatabaseEnv + " to run the share server against Postgres")
			}
			out := batchOpSDKCommand(t, dir, []string{"PLGO_DIALECT=" + dialect}, binary, "-test.v", "-test.run", "^TestShare")
			if strings.Count(out, "--- PASS: TestShare") < 8 {
				t.Errorf("the server's tests did not all run:\n%s", out)
			}
		})
	}
}

const plGoOpenShare = `package fixtureshareapi

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	orm "example.com/schemas/orm/fixture-share-db"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "modernc.org/sqlite"
)

func openShare(t *testing.T) (orm.DatabaseInterface, func(sql string)) {
	t.Helper()
	ctx := context.Background()
	ddl, err := os.ReadFile("testdata/" + os.Getenv("PLGO_DIALECT") + ".sql")
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("PLGO_DIALECT") == "sqlite" {
		raw, err := sql.Open("sqlite", orm.SQLiteDSN(filepath.Join(t.TempDir(), "share.sqlite")))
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
		db, err := orm.OpenSQLite(ctx, raw)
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
	schema := fmt.Sprintf("plgo_share_%d", time.Now().UnixNano())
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
	db, err := orm.ConnectWithPool(pool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db, run
}
`
