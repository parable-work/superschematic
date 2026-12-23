package tsrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
)

// moderationAPI is the API over moderationDB whose posts, keyed by a UUID,
// and topics, keyed by a text, callers report and moderators act on (#931).
const (
	moderationAPI = "fixture-moderation-api"
	moderationDB  = "fixture-moderation-db"
)

// moderationCases are the cases moderation_runtime.test.ts runs, by name.
var moderationCases = []string{
	"a post is reported by the id its route carries",
	"the queue lists a reported post as it is declared",
	"a ban by the post's id holds its author",
	"a removal by the post's id masks it to its readers",
	"a decision resolves the reports it names, by the ids the queue carries",
	"a decision resolves a report that holds the post's id hyphenated",
	"a timeout says when it ends, and an escalation names its message",
	"a topic keyed by a text is reported, listed and removed by it",
	"the queue is read a page at a time",
}

// TestGeneratedModerationEndToEnd type-checks moderationAPI's generated
// server, and serves it under bun over the generated repositories on
// Postgres: the routes @moderationOperations adds (#931). It skips without
// the database.
func TestGeneratedModerationEndToEnd(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run the generated TypeScript server's moderation against Postgres")
	}
	fixture := batchOpFixtureOf(t, moderationAPI, moderationDB, "FixtureModerationDbOrm")
	tree := materializeAPI(t, fixture)
	tree.typeCheck(t)
	createSQL := batchOpPostgresSQL(t, tree, fixture.deps[moderationDB])
	runModeration(t, tree, "CREATE_SQL="+createSQL, "SUPERSCHEMATIC_RULES_TEST_DATABASE_URL="+dsn)
}

// TestGeneratedModerationEndToEndOnSQLite is TestGeneratedModerationEndToEnd
// over the repositories on SQLite, which needs no database server.
func TestGeneratedModerationEndToEndOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated TypeScript server's moderation on SQLite in -short mode")
	}
	fixture := batchOpFixtureOf(t, moderationAPI, moderationDB, "FixtureModerationDbOrm")
	fixture.sqlite = true
	tree := materializeAPI(t, fixture)
	tree.typeCheck(t)
	model, err := sqlmigrate.BuildModel(fixture.deps[moderationDB], sqlgen.Options{SchemaName: moderationDB}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("build %s's SQLite model: %v", moderationDB, err)
	}
	script, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatalf("write %s's SQLite create.sql: %v", moderationDB, err)
	}
	createSQL := filepath.Join(tree.root, "create.sqlite.sql")
	if err := os.WriteFile(createSQL, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	runModeration(t, tree, "CREATE_SQL="+createSQL, "ORM_DIALECT=sqlite", "SQLITE_FILE="+filepath.Join(tree.root, "moderation.sqlite"))
}

// runModeration runs moderation_runtime.test.ts in tree with env: each of
// moderationCases must pass.
func runModeration(t *testing.T, tree *generatedTree, env ...string) {
	t.Helper()
	testFile := tree.stage(t, "moderation_runtime.test.ts")
	report := filepath.Join(tree.root, "moderation.junit.xml")
	run := exec.Command(tree.bun, "test", testFile, "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = tree.apiDir
	run.Env = append(append(os.Environ(), "API_DIR="+tree.apiDir), env...)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("moderation_runtime.test.ts failed: %v\n%s", err, out)
	}
	junit, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read bun's report: %v\n%s", err, out)
	}
	cases, err := junitTestcases(junit)
	if err != nil {
		t.Fatalf("parse bun's report: %v\n%s", err, junit)
	}
	for _, name := range moderationCases {
		if tc, ok := cases[name]; !ok || tc.Failure != nil || tc.Skipped != nil {
			t.Errorf("%q did not pass:\n%s", name, junit)
		}
	}
	if len(cases) != len(moderationCases) {
		t.Errorf("bun ran %d cases, and moderationCases names %d:\n%s", len(cases), len(moderationCases), junit)
	}
}
