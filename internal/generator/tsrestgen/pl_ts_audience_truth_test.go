package tsrestgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
)

// plTsCreateSQL writes the create script of the fixture's database db for
// dialect into tree, and answers the environment a runtime test opens it
// with. It skips on Postgres without a server.
func plTsCreateSQL(t *testing.T, fixture apiFixture, tree *generatedTree, db, dialect string) []string {
	t.Helper()
	if dialect == "sqlite" {
		model, err := sqlmigrate.BuildModel(fixture.deps[db], sqlgen.Options{SchemaName: db}, sqlmigrate.SQLite)
		if err != nil {
			t.Fatalf("build %s's SQLite model: %v", db, err)
		}
		script, err := sqlmigrate.CreateSQL(model)
		if err != nil {
			t.Fatalf("write %s's SQLite create.sql: %v", db, err)
		}
		createSQL := filepath.Join(tree.root, "create.sqlite.sql")
		if err := os.WriteFile(createSQL, []byte(script), 0o644); err != nil {
			t.Fatal(err)
		}
		return []string{"CREATE_SQL=" + createSQL, "ORM_DIALECT=sqlite", "SQLITE_FILE=" + filepath.Join(tree.root, "share.sqlite")}
	}
	ddl, err := sqlgen.Generate(fixture.deps[db], sqlgen.Options{SchemaName: db})
	if err != nil {
		t.Fatalf("generate %s's DDL: %v", db, err)
	}
	dir := filepath.Join(tree.root, "sql", db)
	if err := sqlgen.WriteDDL(ddl, dir); err != nil {
		t.Fatalf("write %s's DDL: %v", db, err)
	}
	createSQL := filepath.Join(dir, "test-create.sql")
	pgtest.WriteCreateSQL(t, filepath.Join(dir, "create.sql"), createSQL)
	return []string{"CREATE_SQL=" + createSQL, "SUPERSCHEMATIC_RULES_TEST_DATABASE_URL=" + os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")}
}

// plTsDialect skips a test of dialect where it cannot run.
func plTsDialect(t *testing.T, dialect string) {
	t.Helper()
	if dialect == "postgres" && os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run on Postgres")
	}
	if dialect == "sqlite" && testing.Short() {
		t.Skip("skipping a generated TypeScript server on SQLite in -short mode")
	}
}

// plTsRun runs file, a test of testdata, in tree under bun with env, and
// holds it to have run at least cases tests, none of them skipped.
func plTsRun(t *testing.T, tree *generatedTree, file string, cases int, env ...string) {
	t.Helper()
	testFile := tree.stage(t, file)
	report := filepath.Join(tree.root, file+".junit.xml")
	run := exec.Command(tree.bun, "test", testFile, "--timeout=300000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = tree.apiDir
	run.Env = append(append(os.Environ(), "API_DIR="+tree.apiDir), env...)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("%s failed: %v\n%s", file, err, out)
	}
	junit, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read bun's report: %v\n%s", err, out)
	}
	ran, err := junitTestcases(junit)
	if err != nil {
		t.Fatalf("parse bun's report: %v\n%s", err, junit)
	}
	for name, tc := range ran {
		if tc.Failure != nil || tc.Skipped != nil {
			t.Errorf("%q did not pass:\n%s", name, junit)
		}
	}
	if len(ran) < cases {
		t.Errorf("bun ran %d cases of %s, want at least %d:\n%s", len(ran), file, cases, junit)
	}
}

// TestPlTsAudienceTruthTable holds the repositories' reads and writes to
// what the contract says each kind of caller may do (#1360): every audience,
// level and parent, on tables with public rows, with share links, with both
// and with neither, on both dialects.
func TestPlTsAudienceTruthTable(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres"} {
		for _, public := range []bool{false, true} {
			for _, links := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/public=%v/links=%v", dialect, public, links), func(t *testing.T) {
					plTsDialect(t, dialect)
					fixture := audienceLevelsFixture(t)
					fixture.sqlite = dialect == "sqlite"
					for _, name := range []string{"Folder", "Document"} {
						audience := *fixture.deps[audienceLevelsDB].Types[name].Audience
						audience.Public = public
						if links {
							audience.Links = "ShareLink"
						}
						fixture.deps[audienceLevelsDB].Types[name].Audience = &audience
					}
					tree := materializeAPI(t, fixture)
					env := plTsCreateSQL(t, fixture, tree, audienceLevelsDB, dialect)
					flag := func(on bool) string {
						if on {
							return "1"
						}
						return "0"
					}
					plTsRun(t, tree, "pl_ts_audience_truth_runtime.test.ts", 6, append(env, "PUBLIC="+flag(public), "LINKS="+flag(links))...)
				})
			}
		}
	}
}
