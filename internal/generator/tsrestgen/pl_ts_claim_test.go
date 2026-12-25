package tsrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/identitydesc"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// TestPlTsClaimInvitations runs the TypeScript identity service over the
// tables and the identity descriptors of the two share fixtures, one with
// tenants and one with none (#1360): who claims an invitation, when, and
// what the claim writes. On SQLite, on D1's batches, and on Postgres as a
// role row-level security holds.
func TestPlTsClaimInvitations(t *testing.T) {
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun is not installed")
	}
	dir := t.TempDir()
	reg := registry.New(naming.Default())
	for _, db := range []string{plTsShareDB, "fixture-share-plain-db"} {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, db), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", db, err)
		}
		descriptor, ok, err := identitydesc.Describe(schema)
		if err != nil || !ok {
			t.Fatalf("describe %s's identity tables: %v (described: %v)", db, err, ok)
		}
		descriptorJSON, err := descriptor.JSON()
		if err != nil {
			t.Fatal(err)
		}
		model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: db}, sqlmigrate.SQLite)
		if err != nil {
			t.Fatalf("build %s's SQLite model: %v", db, err)
		}
		script, err := sqlmigrate.CreateSQL(model)
		if err != nil {
			t.Fatalf("write %s's SQLite DDL: %v", db, err)
		}
		ddl, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: db})
		if err != nil {
			t.Fatalf("generate %s's DDL: %v", db, err)
		}
		ddlDir := filepath.Join(dir, "ddl", db)
		if err := sqlgen.WriteDDL(ddl, ddlDir); err != nil {
			t.Fatalf("write %s's DDL: %v", db, err)
		}
		pgtest.WriteCreateSQL(t, filepath.Join(ddlDir, "create.sql"), filepath.Join(dir, db+".postgres.sql"))
		for name, content := range map[string][]byte{db + ".json": descriptorJSON, db + ".sqlite.sql": []byte(script)} {
			if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	runtime, err := filepath.Abs("../../../runtime/http/typescript")
	if err != nil {
		t.Fatal(err)
	}
	test, err := filepath.Abs("testdata/pl_ts_claim_runtime.test.ts")
	if err != nil {
		t.Fatal(err)
	}
	run := exec.Command(bun, "test", test, "--timeout=120000")
	run.Dir = runtime
	run.Env = append(os.Environ(), "FIXTURES="+dir, "RUNTIME="+runtime, "CLAIM_DATABASE_URL="+os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL"))
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("pl_ts_claim_runtime.test.ts failed: %v\n%s", err, out)
	}
}
