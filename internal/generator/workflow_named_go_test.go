package generator

import (
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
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

//go:embed testdata/workflow_named_go.go
var workflowNamedGoTest string

// The fixtures of a Workflow that binds a table of named states (#817):
// fixture-workflow-named-api serves fixture-workflow-named-db's Issue,
// whose status names its team's TeamStates, with a create of each of the
// database's tables, a read of an issue and the status's transition.
const (
	workflowNamedDB  = "fixture-workflow-named-db"
	workflowNamedAPI = "fixture-workflow-named-api"
)

// workflowNamedServerCases are the cases testdata/workflow_named_go.go and
// testdata/workflow_named_rust.rs run, by name: what a server answers for
// a create and a transition that name a named state (#817), the cases the
// TypeScript repositories are held to for them (tsgen's
// workflowNamedCases).
var workflowNamedServerCases = []string{
	"a create that names no state starts in the initial state with no named state",
	"a create that names a named state of the initial category starts in it",
	"a create that names another team's named state is refused as named_state_foreign",
	"a create that names a named state of another category is refused as named_state_not_initial",
	"a transition that names a state moves the status to its category and sets the relation",
}

// TestWorkflowNamedGoServer builds fixture-workflow-named-db and
// fixture-workflow-named-api as build-all does, then writes
// testdata/workflow_named_go.go into the generated API module and runs it,
// after go vet: the generated Go server's createIssue, a @tableOperation
// whose body may name the named state its row starts in, and its status's
// transition, which takes a named state's key (#817), called through the
// generated Go SDK with a test authenticator in front of the routes, on a
// SQLite file with the build's SQLite DDL applied and, when
// behaviorServerDatabaseEnv is set, on Postgres in a schema of its own with
// create.sql applied. The create route hands the body's stateId to the
// ORM's create as it is, and so to the behaviors' core, whose refusals the
// server answers as 409 vetoed with the veto's code. Every case of
// workflowNamedServerCases must pass on SQLite, and on Postgres too with
// both answering alike. The module links the core's static archive, which
// scripts/rules-archive.sh stages; the test skips without it and in -short
// mode.
func TestWorkflowNamedGoServer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Go server's named states in -short mode")
	}
	paths := testpaths.Local(t)
	archive := filepath.Join(paths.RulesGo, "lib", runtime.GOOS+"_"+runtime.GOARCH, "libsuperschematic_rules.a")
	if _, err := os.Stat(archive); err != nil {
		t.Skipf("the behaviors' core's archive is not staged at %s: run scripts/rules-archive.sh (make rules-archive)", archive)
	}
	outputRoot := t.TempDir()
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	loadDependency := func(name string) (*ir.Schema, error) {
		return loader.LoadService(filepath.Join(tsFixtures, name))
	}
	for _, service := range []string{workflowNamedDB, workflowNamedAPI} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		result, err := Run(schema, cfg, Options{
			OutputRoot:     outputRoot,
			Paths:          paths,
			Naming:         naming.Default(),
			Clock:          clock,
			LoadDependency: loadDependency,
		})
		if err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
		// Every operation of the API is served: none stays a method with a
		// warning.
		for _, warning := range result.Warnings {
			t.Errorf("%s: the build warned: %s", service, warning)
		}
	}

	apiDir := APIDir(outputRoot, workflowNamedAPI)
	// The create route sets the row's named state from the body, and
	// makes no transition of its own: the core starts the row.
	tables, err := os.ReadFile(filepath.Join(apiDir, "tables.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"func tableIssuesCreateIssue(", "row.State.Id = input.StateId", "repo.CreateOne(ctx, row)"} {
		if !strings.Contains(string(tables), want) {
			t.Errorf("tables.go lacks %s", want)
		}
	}
	if strings.Contains(string(tables), "Status().Transition(") {
		t.Errorf("tables.go makes a transition, and createIssue's body names no status")
	}

	if err := os.MkdirAll(filepath.Join(apiDir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, workflowNamedDB), "create.sql"), filepath.Join(apiDir, "testdata", "create.sql"))
	sqliteDDL, err := os.ReadFile(filepath.Join(SQLDir(outputRoot, workflowNamedDB), SQLiteSubdir, "create.sql"))
	if err != nil {
		t.Fatalf("the build wrote no SQLite DDL for %s: %v", workflowNamedDB, err)
	}
	for name, content := range map[string]string{
		filepath.Join("testdata", "sqlite.sql"): string(sqliteDDL),
		"workflow_named_server_test.go":         workflowNamedGoTest,
	} {
		if err := os.WriteFile(filepath.Join(apiDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// The test reaches the Go SDK and the SQLite driver beside what the API
	// module requires, and links the archives a Go binary of the checkout
	// links.
	sdkModule := naming.Default().GoSDKModule(workflowNamedAPI)
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	dsn := os.Getenv(behaviorServerDatabaseEnv)
	if dsn != "" {
		env = append(env, "WORKFLOW_NAMED_TEST_DATABASE_URL="+dsn)
	}
	var out []byte
	for _, args := range [][]string{
		{"mod", "edit",
			"-require=" + sdkModule + "@v0.0.0-00010101000000-000000000000", "-replace=" + sdkModule + "=../../sdk/go/" + workflowNamedAPI,
			"-require=modernc.org/sqlite@" + sqliteDriverVersion},
		{"mod", "tidy"},
		{"vet", "./..."},
		{"test", "-count=1", "-v", "-run", "^TestWorkflowNamed$", "./..."},
	} {
		cmd := exec.Command("go", args...)
		cmd.Dir = apiDir
		// Environ sets PWD to Dir, which keeps the module's relative
		// replace paths valid under a symlinked temp dir.
		cmd.Env = append(cmd.Environ(), env...)
		out, err = cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s in the generated API module: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	t.Logf("generated API tests:\n%s", out)
	for _, name := range workflowNamedServerCases {
		if want := "--- PASS: TestWorkflowNamed/sqlite/" + strings.ReplaceAll(name, " ", "_") + " "; !strings.Contains(string(out), want) {
			t.Errorf("the generated module's test did not pass %q on SQLite", name)
		}
	}
	if dsn == "" {
		t.Logf("set %s to run the same cases on Postgres", behaviorServerDatabaseEnv)
		return
	}
	for _, name := range workflowNamedServerCases {
		if want := "--- PASS: TestWorkflowNamed/postgres/" + strings.ReplaceAll(name, " ", "_") + " "; !strings.Contains(string(out), want) {
			t.Errorf("the generated module's test did not pass %q on Postgres", name)
		}
	}
	if alike := regexp.MustCompile(`SQLite and Postgres answered \d+ cases alike`).FindString(string(out)); alike == "" {
		t.Errorf("the cases did not answer alike on SQLite and Postgres")
	}
}
