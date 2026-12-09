package tsgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/loader"
)

// extensionSchemasFixture is the DB service whose user table keeps its
// login in a CITEXT column.
const extensionSchemasFixture = "fixture-user-model-db"

// extensionSchemasCases are the cases of
// testdata/orm/extension_schemas.test.ts, by their names.
var extensionSchemasCases = []string{
	"a CITEXT login in another case finds its user with the extensions' schema listed, and no one with the schema alone",
}

// TestExtensionSchemasOnPostgres runs fixture-user-model-db's generated
// repositories with their extensions in a schema of their own: in a
// database of the test's own, it installs citext, pg_trgm and pgcrypto in
// "extensions", applies the package's create.sql to "app", and opens the
// repositories with createOrm(pool, { schema: "app", extensionSchemas:
// ["extensions"] }). A login in another case finds its user; with "app"
// alone the CITEXT column compares as text and finds no one. It skips
// without SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, whose role must create
// databases, and in -short mode, and without bun unless
// SUPERSCHEMATIC_REQUIRE_TS_CHECKS says the gate must run.
func TestExtensionSchemasOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated repositories' extension schemas in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the generated repositories with extension schemas against Postgres")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, extensionSchemasFixture))
	if err != nil {
		t.Fatalf("load %s: %v", extensionSchemasFixture, err)
	}
	files := map[string]string{"create.sql": createSQLOf(t, schema, extensionSchemasFixture)}
	for _, name := range []string{"harness.ts", "extension_schemas.test.ts"} {
		source, err := ormTests.ReadFile("testdata/orm/" + name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(source)
	}
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{{name: extensionSchemasFixture, schema: schema}})
	// Written once the package type-checks: bun runs the test without a
	// check of its own, and tsc has no bun:test.
	dir := filepath.Join(typesRoot, extensionSchemasFixture)
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	report := filepath.Join(dir, "extension_schemas.junit.xml")
	run := exec.Command(bunPath, "test", "./extension_schemas.test.ts", "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = dir
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("extension_schemas.test.ts failed: %v\n%s", err, out)
	}
	junit, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read bun's report: %v\n%s", err, out)
	}
	cases, err := junitTestcases(junit)
	if err != nil {
		t.Fatalf("parse bun's report: %v\n%s", err, junit)
	}
	for _, name := range extensionSchemasCases {
		tc, ok := cases[name]
		switch {
		case !ok:
			t.Errorf("bun did not run %q:\n%s", name, junit)
		case tc.Failure != nil || tc.Skipped != nil:
			t.Errorf("%q did not pass:\n%s", name, junit)
		}
	}
	if len(cases) != len(extensionSchemasCases) {
		t.Errorf("bun ran %d cases, and extensionSchemasCases names %d:\n%s", len(cases), len(extensionSchemasCases), junit)
	}
	if testing.Verbose() {
		t.Logf("extension_schemas.test.ts:\n%s", out)
	}
}
