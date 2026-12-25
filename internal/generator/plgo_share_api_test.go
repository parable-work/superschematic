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

//go:embed testdata/plgo_claims.go.txt
var plGoClaimsTest string

// TestPlGoShareServer drives the generated Go server of fixture-share-api
// over HTTP (#1360, #1348), on both databases: what each caller reads with a
// link, an account, both or neither; the refusals of a link that ended; the
// operations of links, invitations and mentions; a stream and an export with
// a link; the MCP tools a link is offered; and the invitations a sign-in
// claims. The schema's two reads of one
// page become @subscribable here, on a clock of one second.
func TestPlGoShareServer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated share server in -short mode")
	}
	for _, dialect := range []string{"postgres", "sqlite"} {
		t.Run(dialect, func(t *testing.T) {
			t.Parallel()
			if dialect == "postgres" && os.Getenv(behaviorServerDatabaseEnv) == "" {
				t.Skip("set " + behaviorServerDatabaseEnv + " to run the share server against Postgres")
			}
			plGoShareServer(t, dialect)
		})
	}
}

// plGoShareServer runs the server's tests on dialect, which its databases
// list first, as a server that runs on it does.
func plGoShareServer(t *testing.T, dialect string) {
	const db, plain, api = "fixture-share-db", "fixture-share-plain-db", "fixture-share-api"
	dialects := []any{"postgres", "sqlite"}
	if dialect == "sqlite" {
		dialects = []any{"sqlite", "postgres"}
	}
	root := testpaths.TempDir(t)
	load := func(name string) (*ir.Schema, *schemaconfig.SchemaConfig) {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, name))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		cfg.Outputs["types"] = map[string]any{"go": map[string]any{"enabled": true}}
		if name != api {
			cfg.Outputs["sql"] = map[string]any{"dialects": dialects}
			return schema, cfg
		}
		cfg.Outputs["api"] = map[string]any{"enabled": true, "language": APILanguageGo, "mcp": true}
		delete(cfg.Outputs, "sdk")
		// The fixture declares no worker of the mentions' queue.
		schema.Workers = append(schema.Workers, &ir.Worker{Name: "TellMentions", Queue: "PageMentions"})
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
	for _, name := range []string{db, plain, api} {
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
	for _, name := range []string{db, plain} {
		to := filepath.Join(dir, "testdata", name)
		if err := os.MkdirAll(to, 0o755); err != nil {
			t.Fatal(err)
		}
		pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(root, name), "create.sql"), filepath.Join(to, "postgres.sql"))
		for from, file := range map[string]string{
			filepath.Join(SQLDir(root, name), SQLiteSubdir, "create.sql"):      "sqlite.sql",
			filepath.Join(root, "types", "go", name, "identity", name+".json"): "identity.json",
		} {
			data, err := os.ReadFile(from)
			if err != nil {
				t.Fatal(err)
			}
			batchOpSDKFile(t, filepath.Join(to, file), string(data))
		}
	}
	plGoErasable(t, filepath.Join(dir, "testdata", "erasure"))
	batchOpSDKFile(t, filepath.Join(dir, "plgo_erasure_test.go"), plGoErasureTest)
	batchOpSDKFile(t, filepath.Join(dir, "plgo_claims_test.go"), plGoClaimsTest)
	batchOpSDKFile(t, filepath.Join(dir, "plgo_share_test.go"), plGoShareAPITest)
	database := "Database"
	if dialect == "sqlite" {
		database = "SQLiteDatabase"
	}
	batchOpSDKFile(t, filepath.Join(dir, "plgo_open_test.go"), plGoOpenShare+"\n// database is the ORM's type the server's wiring takes.\ntype database = orm."+database+"\n")
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	batchOpSDKCommand(t, dir, env, "go", "mod", "tidy")
	batchOpSDKCommand(t, dir, env, "go", "vet", ".")
	binary := filepath.Join(t.TempDir(), "share.test")
	batchOpSDKCommand(t, dir, env, "go", "test", "-c", "-o", binary, ".")
	out := batchOpSDKCommand(t, dir, []string{"PLGO_DIALECT=" + dialect}, binary, "-test.v", "-test.run", "^Test(Share|Claim)")
	if strings.Count(out, "\n--- PASS: Test") < 23 {
		t.Errorf("the server's tests did not all run:\n%s", out)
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
	ddl, err := os.ReadFile("testdata/fixture-share-db/" + os.Getenv("PLGO_DIALECT") + ".sql")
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
	t.Cleanup(func() {
		for _, sql := range []string{"DROP SCHEMA " + schema + " CASCADE", "DROP ROLE IF EXISTS " + schema} {
			if _, err := admin.Exec(context.Background(), sql); err != nil {
				t.Error(err)
			}
		}
	})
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
	t.Cleanup(pool.Close)
	run(string(ddl))
	// The server connects as a role the row policies hold, as a deployment's
	// does; run stays past them.
	run("CREATE ROLE " + schema + " LOGIN PASSWORD 'share'")
	run("GRANT USAGE ON SCHEMA " + schema + " TO " + schema)
	run("GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA " + schema + " TO " + schema)
	run("GRANT USAGE ON ALL SEQUENCES IN SCHEMA " + schema + " TO " + schema)
	cfg = cfg.Copy()
	cfg.ConnConfig.User, cfg.ConnConfig.Password = schema, "share"
	held, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	db, err := orm.ConnectWithPool(held)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db, run
}
`
