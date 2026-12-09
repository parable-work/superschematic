package tsgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// approvalsLookupFixture is the DB service whose Change's gate reads each
// signer's permission again at each guard (recheckPermission, D200).
const approvalsLookupFixture = "fixture-approvals-identity-db"

// approvalsLookupCases are the cases of
// testdata/orm/approvals_lookup.test.ts, by their names.
var approvalsLookupCases = []string{
	"a sign-off counts while the lookup says its signer holds the permission, and stops counting once it is revoked there",
	"the recheck is not answered from what the request's caller held when it began, unless the host's lookup says so",
	"a lookup that throws, and no lookup where the identity tables hold no signer, both deny",
}

// TestApprovalsRecheckWithAPermissionsLookupOnPostgres runs an Approvals
// gate with recheckPermission through the generated TypeScript
// repositories and the behaviors' core, where the signers' permissions are
// a gateway's and the database's identity tables hold no user (#1097): the
// repositories are opened with OrmOptions.permissionsLookup, which the
// core's permissions read asks at each guard, and bound to the test's
// schema (OrmOptions.schema, #1094) over a pool whose connections name
// none. A sign-off stops counting once the lookup no longer grants its
// signer the permission, whatever the request's caller held when it began,
// and a lookup that throws denies. It loads fixture-approvals-identity-db
// with the core's registry, generates and type-checks its package, and runs
// testdata/orm/approvals_lookup.test.ts on the Postgres at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL. It skips without the database
// and in -short mode, and without bun unless
// SUPERSCHEMATIC_REQUIRE_TS_CHECKS says the gate must run.
func TestApprovalsRecheckWithAPermissionsLookupOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated repositories' Approvals recheck in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the generated repositories' Approvals recheck against Postgres")
	}
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, approvalsLookupFixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", approvalsLookupFixture, err)
	}
	files := map[string]string{"create.sql": createSQLOf(t, schema, approvalsLookupFixture)}
	for _, name := range []string{"harness.ts", "approvals_lookup.test.ts"} {
		source, err := ormTests.ReadFile("testdata/orm/" + name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(source)
	}
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{{name: approvalsLookupFixture, schema: schema, registry: reg}})
	// Written once the package type-checks: bun runs the test without a
	// check of its own, and tsc has no bun:test.
	dir := filepath.Join(typesRoot, approvalsLookupFixture)
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	report := filepath.Join(dir, "approvals_lookup.junit.xml")
	run := exec.Command(bunPath, "test", "./approvals_lookup.test.ts", "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = dir
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("the Approvals recheck failed: %v\n%s", err, out)
	}
	junit, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read bun's report: %v\n%s", err, out)
	}
	cases, err := junitTestcases(junit)
	if err != nil {
		t.Fatalf("parse bun's report: %v\n%s", err, junit)
	}
	for _, name := range approvalsLookupCases {
		tc, ok := cases[name]
		switch {
		case !ok:
			t.Errorf("bun did not run %q:\n%s", name, junit)
		case tc.Failure != nil || tc.Skipped != nil:
			t.Errorf("%q did not pass:\n%s", name, junit)
		}
	}
	if len(cases) != len(approvalsLookupCases) {
		t.Errorf("bun ran %d cases, and approvalsLookupCases names %d:\n%s", len(cases), len(approvalsLookupCases), junit)
	}
	if testing.Verbose() {
		t.Logf("approvals_lookup.test.ts:\n%s", out)
	}
}
