package tsrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/pgtest"
)

// requestBindingCases are the cases of
// testdata/request_binding_runtime.test.ts, by their names: two
// schemas of one database served through fixture-tracker-api's generated
// router from one pool, each request bound to its schema, its
// implementations, its caller and its caller's permissions (#1094, #1097).
var requestBindingCases = []string{
	"two schemas of one database are served from one pool, interleaved, and each request reads and writes its own schema's rows",
	"the pooled connections served both schemas, and return with the search_path they had",
	"each request acts as its own caller: interleaved writes are stamped with their own subject, and a row rule keeps each caller to its own rows",
	"an externally supplied permission set passes the table operations' gates and row rules as an authenticator's principal does",
	"a missing set, an empty set and an unknown permission are refused where a permission is required, and nothing is written",
	"the implementations are the request's: the hand-written operation reads its own schema",
	"a request whose tenant, repositories or implementations did not resolve is refused, and runs on no schema",
	"a schema that is no schema's name opens no repositories",
	"a transaction the host opened is what the request writes in: rolled back, the row is gone, and committed, it is there",
	"buildRouter with options.bind runs through the binding's repositories, never its own",
}

// requestBindingBehaviorCases are the cases of
// testdata/request_binding_behaviors_runtime.test.ts, by their names:
// fixture-approvals-api's behavior operations served for two
// schemas, each request's caller the binding's (#1097).
var requestBindingBehaviorCases = []string{
	"an externally supplied permission set is the behavior caller's: a gate's permission admits a sign-off, and without it the core refuses, as for an authenticator's principal",
	"an operation the implementation writes passes the permission gate with the binding's set, and runs the binding's implementations",
	"interleaved requests of two schemas each move their own schema's task, as their own caller",
}

// runRequestBinding materializes fixture, type-checks it with check staged
// beside it, applies its database's create.sql for the test to read, and
// runs test under bun against the Postgres at
// SUPERSCHEMATIC_RULES_TEST_DATABASE_URL: every one of cases must pass.
func runRequestBinding(t *testing.T, fixture apiFixture, database, check, test string, cases []string) {
	t.Helper()
	dsn := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run the generated TypeScript request router against Postgres")
	}
	tree := materializeAPI(t, fixture)
	if check != "" {
		tree.stage(t, check)
	}
	tree.typeCheck(t)

	ddl, err := sqlgen.Generate(fixture.deps[database], sqlgen.Options{SchemaName: database})
	if err != nil {
		t.Fatalf("generate %s's DDL: %v", database, err)
	}
	ddlDir := filepath.Join(tree.root, "sql", database)
	if err := sqlgen.WriteDDL(ddl, ddlDir); err != nil {
		t.Fatalf("write %s's DDL: %v", database, err)
	}
	createSQL := filepath.Join(ddlDir, "test-create.sql")
	pgtest.WriteCreateSQL(t, filepath.Join(ddlDir, "create.sql"), createSQL)

	testFile := tree.stage(t, test)
	report := filepath.Join(tree.root, strings.TrimSuffix(test, ".test.ts")+".junit.xml")
	run := exec.Command(tree.bun, "test", testFile, "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = tree.apiDir
	run.Env = append(os.Environ(), "API_DIR="+tree.apiDir, "CREATE_SQL="+createSQL, "SUPERSCHEMATIC_RULES_TEST_DATABASE_URL="+dsn)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("%s failed: %v\n%s", test, err, out)
	}
	junit, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read bun's report: %v\n%s", err, out)
	}
	ran, err := junitTestcases(junit)
	if err != nil {
		t.Fatalf("parse bun's report: %v\n%s", err, junit)
	}
	for _, name := range cases {
		tc, ok := ran[name]
		switch {
		case !ok:
			t.Errorf("bun did not run %q:\n%s", name, junit)
		case tc.Failure != nil || tc.Skipped != nil:
			t.Errorf("%q did not pass:\n%s", name, junit)
		}
	}
	if len(ran) != len(cases) {
		t.Errorf("bun ran %d cases, and the test names %d:\n%s", len(ran), len(cases), junit)
	}
	if testing.Verbose() {
		t.Logf("%s:\n%s", test, out)
	}
}

// TestGeneratedRequestRouterServesTwoSchemasOnPostgres serves two schemas
// of one Postgres database from one process, over one shared pg Pool of
// two connections, through fixture-tracker-api's generated
// buildRequestRouter (#1094, #1097): each request's binder resolves the
// repositories opened for its schema (createOrm(pool, { schema })), its
// implementations, and its caller with an externally supplied permission
// set. It type-checks the package with
// testdata/request_binding_check.ts, which holds the binder's types, and
// runs testdata/request_binding_runtime.test.ts: interleaved requests read
// and write their own schema's rows alone, the connections return to the
// pool with the search_path they had, the permission sets pass the table
// operations' gates and row rules as an authenticator's principal does,
// and what did not resolve is refused. Every case of requestBindingCases
// must pass. It skips without the database, and without bun unless
// SUPERSCHEMATIC_REQUIRE_TS_CHECKS says the gate must run.
func TestGeneratedRequestRouterServesTwoSchemasOnPostgres(t *testing.T) {
	runRequestBinding(t, trackerFixture(t, nil), trackerDB, "request_binding_check.ts", "request_binding_runtime.test.ts", requestBindingCases)
}

// TestGeneratedRequestRouterBehaviorsOnPostgres serves
// fixture-approvals-api's behavior operations for two schemas through its
// generated buildRequestRouter (#1097): the caller a behavior's command
// runs as is the binding's, with the binding's permission set, so
// Approvals' gates and the route of an implemented operation decide as
// they do for an authenticator's principal
// (testdata/request_binding_behaviors_runtime.test.ts). Every case of
// requestBindingBehaviorCases must pass. It skips without the database,
// and without bun unless SUPERSCHEMATIC_REQUIRE_TS_CHECKS says the gate
// must run.
func TestGeneratedRequestRouterBehaviorsOnPostgres(t *testing.T) {
	runRequestBinding(t, approvalsFixture(t), approvalsDB, "", "request_binding_behaviors_runtime.test.ts", requestBindingBehaviorCases)
}
