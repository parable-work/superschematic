package ormgen

import (
	_ "embed"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// mergeSQLiteFixture is fixture-merge-db's tables but LabelSlot, whose
// index makes nulls collide, which SQLite cannot hold; it lists both
// dialects (D147, D186).
const mergeSQLiteFixture = "fixture-merge-sqlite-db"

//go:embed testdata/sqlite/merge_results_test.go
var sqliteMergeResultsTest string

// mergeSQLiteORMCases are the cases merge_results_test.go runs, by name:
// mergeORMCases but LabelSlot's index, which holds nulls alike.
var mergeSQLiteORMCases = []string{
	"a merge repoints every relation that references the row and deletes it softly",
	"a row a unique index would refuse is deleted, and the rest repointed",
	"on a soft-deletable table the refused row is stamped deleted where the index holds live rows alone",
	"a unique index over an expression that reads the relation's column finds its collisions",
	"a table that deletes for good loses the row merged away, through the core",
	"a merge of a row into itself, of a row that is gone, and into a row that references it is refused and writes nothing",
	"a merge in a transaction rolls back with it",
	"a @manyToMany's join table has its pairs repointed, and one that would repeat deleted",
	"two relations of one table each find their collisions",
	"a merge that stamps a row deleted needs an acting user before it writes, and one that stamps none does not",
	"two merges of one pair at once: one folds, and the other finds its row gone",
}

// mergeSQLiteOutput generates fixture-merge-sqlite-db's ORM with its
// repositories on SQLite, its schema with the core's registry, after edit.
func mergeSQLiteOutput(t *testing.T, edit func(*ir.Schema)) (*ORMOutput, error) {
	t.Helper()
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, mergeSQLiteFixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", mergeSQLiteFixture, err)
	}
	if edit != nil {
		edit(schema)
	}
	return Generate(schema, Options{
		SchemaName:  mergeSQLiteFixture,
		ModulePath:  "example.com/schemas/orm/" + mergeSQLiteFixture,
		TypesModule: "example.com/schemas/types/go/" + mergeSQLiteFixture,
		SQLite:      true,
		Registry:    reg,
	})
}

// TestMergeableTablesHaveRepositoriesOnSQLite: every table of
// fixture-merge-sqlite-db has a repository on SQLite (D147, D186), and
// Label's and Customer's, which implement Mergeable, carry sqlutil's
// SQLite merge plan, which their MergeInto runs.
func TestMergeableTablesHaveRepositoriesOnSQLite(t *testing.T) {
	output, err := mergeSQLiteOutput(t, nil)
	if err != nil {
		t.Fatalf("generate %s: %v", mergeSQLiteFixture, err)
	}
	for _, repo := range output.Repositories {
		if repo.SQLite == nil || repo.SQLite.Refusal != "" {
			t.Errorf("%s has no repository on SQLite: %+v", repo.TypeName, repo.SQLite)
			continue
		}
		if mergeable := repo.TypeName == "Label" || repo.TypeName == "Customer"; mergeable != (repo.SQLite.Merge != nil) {
			t.Errorf("%s's merge on SQLite: %+v", repo.TypeName, repo.SQLite.Merge)
		}
	}
}

// TestSQLiteMergeRefusesVersionedCollisionDelete: a merge whose steps
// delete rows of a @versioned table, whose tombstones record their actor
// on Postgres alone, has no merge on SQLite (sqlutil.SQLiteMergePlanOf),
// so the merged table's repository there refuses every call, naming why,
// as TypeScript's and Rust's builds refuse it. A row that is stamped
// deleted instead is no such delete, and a deleted row that a unique index
// holds too (includeDeleted), which the merge removes, is one.
func TestSQLiteMergeRefusesVersionedCollisionDelete(t *testing.T) {
	versioned := func(schema *ir.Schema, name string) *ir.TypeDef {
		td := schema.Types[name]
		td.Versioned = true
		td.Fields = append(td.Fields, &ir.FieldDef{Name: "updatedBy", TypeRef: ir.TypeRef{Name: "Identity.UUID"}})
		return td
	}
	for _, tc := range []struct {
		name    string
		edit    func(*ir.Schema)
		refused bool
	}{
		{"a row its key refuses", func(schema *ir.Schema) { versioned(schema, "DocumentLabel") }, true},
		{"a row that is stamped deleted", func(schema *ir.Schema) { versioned(schema, "Subscription") }, false},
		{"a deleted row a unique index holds", func(schema *ir.Schema) { versioned(schema, "Subscription").Indexes[0].IncludeDeleted = true }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output, err := mergeSQLiteOutput(t, tc.edit)
			if err != nil {
				t.Fatalf("generate %s: %v", mergeSQLiteFixture, err)
			}
			i := slices.IndexFunc(output.Repositories, func(repo Repository) bool { return repo.TypeName == "Label" })
			if i < 0 || output.Repositories[i].SQLite == nil {
				t.Fatal("no Label repository on SQLite")
			}
			label := output.Repositories[i].SQLite
			if refused := strings.Contains(label.Refusal, "deletes rows of a @versioned table") && label.Merge == nil; refused != tc.refused {
				t.Fatalf("Label's merge on SQLite is refused: %t (%q), want %t", refused, label.Refusal, tc.refused)
			}
			if !tc.refused && (label.Refusal != "" || label.Merge == nil) {
				t.Fatalf("Label has no merge on SQLite: %q", label.Refusal)
			}
		})
	}
}

// TestMergeIntoOnSQLite holds the Go repositories' MergeInto on a SQLite
// file (D147, D186) to the cases of TestMergeIntoOnPostgres but LabelSlot's,
// as TypeScript's and Rust's repositories on SQLite are held: every
// relation that references the row merged away is repointed, stamped with
// who changed it, its fence advanced; a row a unique index would refuse
// once repointed is deleted, stamped deleted where the index holds live
// rows alone, an index over an expression among them; the row merged away
// is deleted softly, or through the core for a Customer, whose status is a
// Workflow; a merge into itself, into a row that references it and of a row
// gone is refused and writes nothing, in a caller's transaction too; and
// of two merges of one pair at once one folds and the other finds its row
// gone. It generates fixture-merge-sqlite-db's ORM with its repositories
// on SQLite and runs merge_results_test.go over a SQLite file. The module
// links the core's static archive, which scripts/rules-archive.sh stages;
// the test skips without it and in -short mode.
func TestMergeIntoOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated ORM's merges on SQLite in -short mode")
	}
	paths := testpaths.Local(t)
	archive := filepath.Join(paths.RulesGo, "lib", runtime.GOOS+"_"+runtime.GOARCH, "libsuperschematic_rules.a")
	if _, err := os.Stat(archive); err != nil {
		t.Skipf("the behaviors' core's archive is not staged at %s: run scripts/rules-archive.sh (make rules-archive)", archive)
	}
	ormDir := generateBehaviorORMModule(t, paths, mergeSQLiteFixture, func(o *Options) { o.SQLite = true })
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, mergeSQLiteFixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", mergeSQLiteFixture, err)
	}
	out := runSQLiteTestIn(t, ormDir, schema, mergeSQLiteFixture, sqliteMergeResultsTest, "TestMergeIntoOnSQLite")
	for _, name := range mergeSQLiteORMCases {
		if want := "--- PASS: TestMergeIntoOnSQLite/" + strings.ReplaceAll(name, " ", "_"); !strings.Contains(out, want) {
			t.Errorf("the generated module's test did not pass %q:\n%s", name, out)
		}
	}
}

//go:embed testdata/sqlite/merge_access_results_test.go
var sqliteMergeAccessResultsTest string

// mergeAccessSQLiteORMCases are the cases merge_access_results_test.go
// runs, by name: mergeAccessORMCases' merges, a brand's by a party and by
// a user among them, read back past the repositories.
var mergeAccessSQLiteORMCases = []string{
	"a user who may not write one of the two labels merges neither into the other, and writes nothing",
	"a party whose grant reaches one of the two labels merges neither into the other, and writes nothing",
	"a user who may write both labels merges one into the other",
	"a user who may not write a note on the label merged away merges neither, naming the notes, and writes nothing",
	"a user who may not write a board that holds the label merged away merges neither, naming the boards, and writes nothing",
	"a merge outside any operation repoints the rows no caller is held to",
	"a user who may not write a pin that was taken off the label that stays merges neither, naming the pins, and writes nothing",
	"a pin that was taken off the label that stays asks nothing of the caller when no pin meets it",
	"a party merges two labels only when its grants reach the notes on the one merged away",
	"a party whose grants reach both brands merges one into the other",
	"a user who may write both private brands merges one into the other",
}

// TestMergeIntoKeepsToTheCallerOnSQLite holds the Go repositories'
// MergeInto on a SQLite file to per-record access (D147, D156, D180, D186),
// as TestMergeIntoKeepsToTheCallerOnPostgres holds it on Postgres, merge
// for merge: under WithPrincipal a merge of a row the caller may not write,
// or into one, is ErrNotFound before any statement runs, and one that would
// repoint a note, or a board's pair, the caller may not write is
// ErrMergeOutOfReach, naming the table and no key of the row, and writes
// nothing; a merge outside any operation repoints them; and a brand, whose
// name is Aliased, merges for a party whose grants reach both and for the
// user who owns both, the name merged away an alias of the brand that
// stays. It generates fixture-merge-access-db's ORM with its repositories
// on SQLite and runs merge_access_results_test.go over a SQLite file. The
// module links the core's static archive, which scripts/rules-archive.sh
// stages; the test skips without it and in -short mode.
func TestMergeIntoKeepsToTheCallerOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated ORM's merges under per-record access on SQLite in -short mode")
	}
	paths := testpaths.Local(t)
	archive := filepath.Join(paths.RulesGo, "lib", runtime.GOOS+"_"+runtime.GOARCH, "libsuperschematic_rules.a")
	if _, err := os.Stat(archive); err != nil {
		t.Skipf("the behaviors' core's archive is not staged at %s: run scripts/rules-archive.sh (make rules-archive)", archive)
	}
	const fixture = "fixture-merge-access-db"
	ormDir := generateBehaviorORMModule(t, paths, fixture, func(o *Options) { o.SQLite = true })
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", fixture, err)
	}
	out := runSQLiteTestIn(t, ormDir, schema, fixture, sqliteMergeAccessResultsTest, "TestMergeIntoKeepsToTheCallerOnSQLite")
	for _, name := range mergeAccessSQLiteORMCases {
		if want := "--- PASS: TestMergeIntoKeepsToTheCallerOnSQLite/" + strings.ReplaceAll(name, " ", "_"); !strings.Contains(out, want) {
			t.Errorf("the generated module's test did not pass %q:\n%s", name, out)
		}
	}
}
