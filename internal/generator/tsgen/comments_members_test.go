package tsgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// commentMembersFixture is the DB service whose Doc composes Comments
// beside a version graph (#1037): a Plan, the graph's root, its owner's
// alone unless it says otherwise, and its members Item and Stage, whose
// status is a Workflow. No fixture of the loader's has both, and each of
// those is enumerated by every generator's golden tests, so it lives with
// the layout's tests.
const commentMembersFixture = "fixture-comment-members-db"

// commentMembersDir is where it lives.
const commentMembersDir = "../behaviorlayout/testdata/services/" + commentMembersFixture

// commentMembersCases are the cases comments_members.test.ts runs: each on
// bun:sqlite, over the generated repositories on SQLite, always, and on
// Postgres when the database is set; the adapter run with no caller on
// bun:sqlite; and the graph's own facade on Postgres.
var commentMembersCases = func() []string {
	shared := []string{
		"a ref block names a graph member by its entity key, and the message's record holds the block",
		"a key that names no live member is vetoed",
		"a caller who may not read the member's root is vetoed, in the words of a key that names nothing",
		"the system actor names a member of any root",
		"an edit adds a ref block to a member, and keeps one whose member is gone",
		"a ref block to a row of a table that composes behaviors is held by its key, as before",
		"a member the layout holds as a table too is named by its row's key or by its entity key",
	}
	var out []string
	for _, dialect := range []string{"bun:sqlite", "Postgres"} {
		for _, name := range shared {
			out = append(out, name+", on "+dialect)
		}
	}
	return append(out,
		"the adapter run with no caller checks that the member is live alone, on bun:sqlite",
		"a member the graph's engine saved is named, and not one it deleted or whose change set it discarded, on Postgres",
	)
}()

// TestCommentsRefsToGraphMembersEndToEnd holds a Comments ref block that
// names a version graph's member to the generated TypeScript package
// (#1037). It loads fixture-comment-members-db, whose Doc composes Comments
// beside a graph (Plan, with an audience, and its members Item and Stage),
// through the TypeScript reader, generates its TypeScript package for both
// dialects, type-checks it, and runs testdata/orm/comments_members.test.ts
// in it with bun: on bun:sqlite, over the SQLite create.sql D27 plans, the
// generated repositories on SQLite and the adapter run directly; on
// Postgres, over the generated create.sql in a schema of its own at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, the generated repositories and
// the graph's generated facade. A ref block names a member by its entity
// key; a key that names no live member, and a member whose root the caller
// may not read, are vetoed ref_not_found in the same words. The Postgres
// cases skip without the database.
func TestCommentsRefsToGraphMembersEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated repositories' end-to-end check in -short mode")
	}
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.FromSlash(commentMembersDir), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", commentMembersFixture, err)
	}
	model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: commentMembersFixture}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("plan %s on SQLite: %v", commentMembersFixture, err)
	}
	sqliteSQL, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"create.sql":        createSQLOf(t, schema, commentMembersFixture),
		"create.sqlite.sql": sqliteSQL,
	}
	for _, name := range []string{"harness.ts", "comments_members.test.ts"} {
		source, err := ormTests.ReadFile("testdata/orm/" + name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(source)
	}
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{{
		name:     commentMembersFixture,
		schema:   schema,
		registry: reg,
		sqlite:   true,
	}})
	dir := filepath.Join(typesRoot, commentMembersFixture)
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	report := filepath.Join(dir, "comments_members.junit.xml")
	run := exec.Command(bunPath, "test", "./comments_members.test.ts", "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = dir
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("the end-to-end test failed: %v\n%s", err, out)
	}
	junit, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read bun's report: %v\n%s", err, out)
	}
	cases, err := junitTestcases(junit)
	if err != nil {
		t.Fatalf("parse bun's report: %v\n%s", err, junit)
	}
	postgres := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != ""
	if !postgres {
		delete(cases, "(unnamed)")
	}
	for _, name := range commentMembersCases {
		tc, ok := cases[name]
		onPostgres := strings.HasSuffix(name, ", on Postgres")
		switch {
		case !ok:
			t.Errorf("bun did not run %q:\n%s", name, junit)
		case tc.Failure != nil:
			t.Errorf("%q failed:\n%s", name, junit)
		case tc.Skipped != nil && (!onPostgres || postgres):
			t.Errorf("%q was skipped:\n%s", name, junit)
		}
	}
	if len(cases) != len(commentMembersCases) {
		t.Errorf("bun ran %d cases, and commentMembersCases names %d:\n%s", len(cases), len(commentMembersCases), junit)
	}
	if !postgres {
		t.Logf("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL is not set: the cases ran on bun:sqlite alone")
	}
	t.Logf("bun ran the end-to-end test:\n%s", out)
}
