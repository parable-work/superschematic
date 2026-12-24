package generator

import (
	_ "embed"
	"fmt"
	"maps"
	"os"
	"os/exec"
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

// batchOpAPI is the API over batchOpDB whose update, delete and behaviors'
// operations declare a batch (#819) and whose list declares an export
// (#820).
const (
	batchOpAPI = "fixture-batch-op-api"
	batchOpDB  = "fixture-batch-op-db"
)

//go:embed testdata/batch_op_go.go
var batchOpGoTest string

// batchOpCases are the cases testdata/batch_op_go.go and
// testdata/batch_op_rust.rs run, by name: the TypeScript server's
// (tsrestgen's batch_op_runtime.test.ts). Those after them need Postgres.
var (
	batchOpCases = []string{
		"a batch writes each row, and answers each in the order asked",
		"a row the caller may not edit rolls an aborting batch back, and is named",
		"a batch that continues writes the rows it may, and says why not the others",
		"a batch keeps the operation's permission, its by, and the parents its path names",
		"a batch of a behavior's operation runs the behaviors' core for each row",
		"each row written leaves its own event, and a row rolled back leaves none",
		"a batch refuses an id twice, none, and more than its limit",
		"two ids are one row's as the key's type compares them",
		"one Idempotency-Key covers a batch",
		"a batch is a tool where its operation is one, and an export is none",
		"batches over the same rows in opposite orders end, and none is half done",
		"an export streams the rows its caller reads, filtered and in order, and says it is whole",
		"an export refused before its first row answers the list's problem",
		"a row written behind the cursor is not sent, one written before it is, and none is sent twice",
		"an export that fails under way ends with its problem, and never looks whole",
		"an export whose caller may no longer read ends with the refusal",
	}
	batchOpPostgresCases = []string{
		"a batch the database ends to break a deadlock runs again, and is written",
		"an export reads as its client takes, and stops when the client goes",
	}
)

// batchOpBuild builds batchOpDB and batchOpAPI as build-all does, the
// database listing dialect first and the API a server in language, into a
// directory it returns, with the database's create.sql in createSQL.
func batchOpBuild(t *testing.T, dialect, language, createSQL string) string {
	t.Helper()
	return buildServed(t, batchOpDB, batchOpAPI, dialect, language, createSQL)
}

// buildServed is batchOpBuild of the fixtures database and api.
func buildServed(t *testing.T, database, api, dialect, language, createSQL string) string {
	t.Helper()
	outputRoot := testpaths.TempDir(t)
	runServed(t, outputRoot, database, api, func(db, api *schemaconfig.SchemaConfig) {
		db.Outputs["sql"] = map[string]any{"dialects": []any{dialect, map[string]string{"postgres": "sqlite", "sqlite": "postgres"}[dialect]}}
		api.Outputs["api"] = map[string]any{"enabled": true, "language": language, "mcp": true}
		api.Outputs["types"] = map[string]any{strings.ToLower(language): map[string]any{"enabled": true}}
		delete(api.Outputs, "sdk")
	})
	ddl := filepath.Join(outputRoot, createSQL)
	if createSQL == "" {
		ddl = filepath.Join(APIDir(outputRoot, api), "testdata", "create.sql")
	}
	if err := os.MkdirAll(filepath.Dir(ddl), 0o755); err != nil {
		t.Fatal(err)
	}
	if dialect != "sqlite" {
		pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, database), "create.sql"), ddl)
		return outputRoot
	}
	create, err := os.ReadFile(filepath.Join(SQLDir(outputRoot, database), SQLiteSubdir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ddl, create, 0o644); err != nil {
		t.Fatal(err)
	}
	return outputRoot
}

// batchOpRun builds batchOpDB and batchOpAPI into outputRoot as build-all
// does, with the outputs configure leaves in their configs.
func batchOpRun(t *testing.T, outputRoot string, configure func(db, api *schemaconfig.SchemaConfig), change ...func(api *ir.Schema)) {
	t.Helper()
	runServed(t, outputRoot, batchOpDB, batchOpAPI, configure, change...)
}

// runServed is batchOpRun of the fixtures database and api.
func runServed(t *testing.T, outputRoot, database, api string, configure func(db, api *schemaconfig.SchemaConfig), change ...func(api *ir.Schema)) {
	t.Helper()
	buildFixtures(t, outputRoot, []string{database, api}, func(schemas map[string]*ir.Schema, configs map[string]*schemaconfig.SchemaConfig) {
		configure(configs[database], configs[api])
		for _, change := range change {
			change(schemas[api])
		}
	})
}

// buildFixtures builds services, fixtures of the TypeScript reader each
// after those it reads, into outputRoot as build-all does, once configure
// has changed what was loaded of them.
func buildFixtures(t *testing.T, outputRoot string, services []string, configure func(schemas map[string]*ir.Schema, configs map[string]*schemaconfig.SchemaConfig)) {
	t.Helper()
	schemas := map[string]*ir.Schema{}
	configs := map[string]*schemaconfig.SchemaConfig{}
	for _, service := range services {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		held := *cfg
		held.Outputs = maps.Clone(cfg.Outputs)
		schemas[service], configs[service] = schema, &held
	}
	configure(schemas, configs)
	for _, service := range services {
		result, err := Run(schemas[service], configs[service], Options{
			OutputRoot: outputRoot,
			Paths:      testpaths.Local(t),
			Naming:     naming.Default(),
			Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			LoadDependency: func(name string) (*ir.Schema, error) {
				if schema, ok := schemas[name]; ok {
					return schema, nil
				}
				return nil, fmt.Errorf("no fixture %s", name)
			},
			DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
				cfg, ok := configs[name]
				return cfg, ok
			},
		})
		if err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
		for _, warning := range result.Warnings {
			if strings.Contains(warning, "writes no handler") {
				t.Errorf("%s: %s", service, warning)
			}
		}
	}
}

// TestGoBatchOpEndToEnd serves batchOpAPI as a Go server over its database
// on Postgres, in a schema of its own: its batches (#819) and its export
// (#820). It skips without the database and in -short mode.
func TestGoBatchOpEndToEnd(t *testing.T) {
	if os.Getenv(behaviorServerDatabaseEnv) == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the generated Go server's batches against Postgres")
	}
	runGoBatchOp(t, "postgres")
}

// TestGoBatchOpEndToEndOnSQLite is TestGoBatchOpEndToEnd over a SQLite
// file, which needs no database server.
func TestGoBatchOpEndToEndOnSQLite(t *testing.T) {
	runGoBatchOp(t, "sqlite")
}

// TestGoBatchOpExportBehindAServiceClause compiles the Go server of an
// export behind each service clause (D37), whose steps it takes again before
// each page.
func TestGoBatchOpExportBehindAServiceClause(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Go server in -short mode")
	}
	for mode, want := range map[ir.ServiceCallersMode]string{ir.ServiceCallersRequire: "serviceauth.Require(", ir.ServiceCallersAllow: "serviceauth.AllowOr("} {
		outputRoot := testpaths.TempDir(t)
		batchOpRun(t, outputRoot, func(_, api *schemaconfig.SchemaConfig) {
			api.Outputs["api"] = map[string]any{"enabled": true, "language": "GO"}
			api.Outputs["types"] = map[string]any{"go": map[string]any{"enabled": true}}
			delete(api.Outputs, "sdk")
		}, func(api *ir.Schema) {
			for _, set := range api.OperationSets {
				for _, op := range set.Operations {
					if op.ExportOperation != nil {
						op.ServiceCallers = &ir.ServiceCallers{Mode: mode, From: []string{"reports-api"}}
					}
				}
			}
		})
		apiDir := APIDir(outputRoot, batchOpAPI)
		routes, err := os.ReadFile(filepath.Join(apiDir, "routes.go"))
		if err != nil {
			t.Fatal(err)
		}
		_, recheck, found := strings.Cut(string(routes), "\nfunc recheck")
		if recheck, _, _ = strings.Cut(recheck, "\n}\n"); !found || !strings.Contains(recheck, want) {
			t.Errorf("%s: the export's recheck is %q, want it to run %s", mode, recheck, want)
		}
		for _, args := range [][]string{{"mod", "tidy"}, {"vet", "."}} {
			cmd := exec.Command("go", args...)
			cmd.Dir = apiDir
			cmd.Env = append(cmd.Environ(), "CGO_LDFLAGS="+archiveLDFlags(t))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s: go %s: %v\n%s", mode, strings.Join(args, " "), err, out)
			}
		}
	}
}

func runGoBatchOp(t *testing.T, dialect string) {
	if testing.Short() {
		t.Skip("skipping the generated Go server's batches in -short mode")
	}
	apiDir := APIDir(batchOpBuild(t, dialect, "GO", ""), batchOpAPI)
	if err := os.WriteFile(filepath.Join(apiDir, "batch_op_test.go"), []byte(batchOpGoTest), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("go", args...)
		cmd.Dir = apiDir
		cmd.Env = append(cmd.Environ(), "CGO_LDFLAGS="+archiveLDFlags(t), "BATCH_OP_DIALECT="+dialect)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	run("mod", "tidy")
	run("vet", "./...")
	out := run("test", "-count=1", "-v", "-run", "^TestBatchOp$", "./...")
	t.Logf("generated API tests:\n%s", out)
	cases := batchOpCases
	if dialect == "postgres" {
		cases = append(cases[:len(cases):len(cases)], batchOpPostgresCases...)
	}
	for _, name := range cases {
		if want := "/" + strings.ReplaceAll(name, " ", "_") + " ("; !strings.Contains(out, want) {
			t.Errorf("the generated module's test did not pass %q", name)
		}
	}
}
