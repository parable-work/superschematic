package rustgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// TestProjectionRepositoryOnlyReads verifies that keyed projections emit
// read-only repositories (no Create/Update structs, only read methods) in both
// Postgres and SQLite modules, while pooled projections are refused on SQLite.
func TestProjectionRepositoryOnlyReads(t *testing.T) {
	finances, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-finances-db"))
	if err != nil {
		t.Fatalf("load fixture-finances-db: %v", err)
	}
	output, err := Generate(finances, Options{
		SchemaName: "fixture-finances-db",
		SQLite:     true,
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatalf("generate fixture-finances-db: %v", err)
	}
	if output.ORM == nil {
		t.Fatal("fixture-finances-db produced no ORM")
	}

	var proj *ORMTable
	for i := range output.ORM.Tables {
		if output.ORM.Tables[i].Type == "TransactionListRow" {
			proj = &output.ORM.Tables[i]
			break
		}
	}
	if proj == nil {
		t.Fatal("ORM.Tables does not include projection TransactionListRow")
	}
	if !proj.ReadOnly || !proj.Projection || proj.Relation != "transaction_list" {
		t.Fatalf("TransactionListRow = %+v, want ReadOnly=true, Projection=true, Relation=transaction_list", proj)
	}
	if len(proj.Create) != 0 || len(proj.Update) != 0 {
		t.Errorf("TransactionListRow has %d create and %d update members, want 0", len(proj.Create), len(proj.Update))
	}
	if len(proj.Row) == 0 || len(proj.Filter) == 0 {
		t.Errorf("TransactionListRow has %d row and %d filter members, want non-empty", len(proj.Row), len(proj.Filter))
	}
	for _, refused := range output.ORM.SQLiteRefused {
		if refused.Type == "TransactionListRow" {
			t.Errorf("plain projection TransactionListRow was unexpectedly refused on SQLite: %s", refused.Reason)
		}
	}

	dir := t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatalf("WriteTypes: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "src", ORMFile))
	if err != nil {
		t.Fatal(err)
	}
	orm := string(data)
	for _, dialect := range []string{"postgres", "sqlite"} {
		mod := ormModule(t, orm, dialect)
		got := publicMethods(t, mod, `impl(?:<[^\n]*>)? TransactionListRowRepository<[^\n]*> `, "    ")
		if !slices.Equal(got, repositoryReads) {
			t.Errorf("%s TransactionListRowRepository methods = %v, want %v", dialect, got, repositoryReads)
		}
		if !strings.Contains(mod, "pub fn transaction_list_row(&self) -> Result<TransactionListRowRepository<'_") {
			t.Errorf("%s module lacks transaction_list_row accessor", dialect)
		}
	}

	// Pooled projection (app.preferences) emits a read-only Postgres repository
	// and is refused on SQLite because SQLite has no schema pool.
	pooled, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-projection"))
	if err != nil {
		t.Fatalf("load fixture-projection: %v", err)
	}
	pooledOut, err := Generate(pooled, Options{
		SchemaName: "fixture-projection",
		SQLite:     true,
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatalf("generate fixture-projection: %v", err)
	}
	var appPref *ORMTable
	for i := range pooledOut.ORM.Tables {
		if pooledOut.ORM.Tables[i].Type == "AppPreference" {
			appPref = &pooledOut.ORM.Tables[i]
			break
		}
	}
	if appPref == nil || !appPref.ReadOnly || !appPref.Projection || appPref.Relation != "app.preferences" {
		t.Fatalf("AppPreference = %+v, want read-only projection app.preferences", appPref)
	}
	foundRefusal := false
	for _, refused := range pooledOut.ORM.SQLiteRefused {
		if refused.Type == "AppPreference" && strings.Contains(refused.Reason, "schema app") {
			foundRefusal = true
		}
	}
	if !foundRefusal {
		t.Errorf("expected SQLite refusal for pooled projection AppPreference, got %+v", pooledOut.ORM.SQLiteRefused)
	}

	// Materialized projection emits refresh(&self, concurrently: bool) on
	// Postgres and is refused on SQLite (#664).
	matSchema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-finances-db"))
	if err != nil {
		t.Fatalf("load fixture-finances-db: %v", err)
	}
	matSchema.Types["TransactionListRow"].Projection.Materialized = true
	matOut, err := Generate(matSchema, Options{
		SchemaName: "fixture-finances-db",
		SQLite:     true,
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatalf("generate materialized fixture-finances-db: %v", err)
	}
	matDir := t.TempDir()
	if err := WriteTypes(matOut, matDir); err != nil {
		t.Fatalf("WriteTypes: %v", err)
	}
	matData, err := os.ReadFile(filepath.Join(matDir, "src", ORMFile))
	if err != nil {
		t.Fatal(err)
	}
	matPgMod := ormModule(t, string(matData), "postgres")
	if !strings.Contains(matPgMod, "pub async fn refresh(&self, concurrently: bool) -> Result<(), orm::Error>") {
		t.Errorf("postgres materialized projection repository lacks refresh method")
	}
	matRefused := false
	for _, refused := range matOut.ORM.SQLiteRefused {
		if refused.Type == "TransactionListRow" && strings.Contains(refused.Reason, "materialized") {
			matRefused = true
		}
	}
	if !matRefused {
		t.Errorf("expected SQLite refusal for materialized projection, got %+v", matOut.ORM.SQLiteRefused)
	}
}

// TestProjectionRepositoryCompiles verifies fixture-finances-db's Rust types
// crate (including its read-only TransactionListRow projection repository)
// passes cargo clippy under both postgres and sqlite features with -D warnings.
func TestProjectionRepositoryCompiles(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping projection repository cargo clippy in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found")
	}
	paths := testpaths.Local(t)
	finances, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-finances-db"))
	if err != nil {
		t.Fatalf("load fixture-finances-db: %v", err)
	}
	output, err := Generate(finances, Options{
		SchemaName: "fixture-finances-db",
		SQLite:     true,
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	root := testpaths.TempDir(t)
	typesDir := filepath.Join(root, "types", "rust", "fixture-finances-db")
	if err := SetLocalPaths(output, paths, typesDir); err != nil {
		t.Fatal(err)
	}
	if err := WriteTypes(output, typesDir); err != nil {
		t.Fatal(err)
	}
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(root, "target")
	}
	clippy := exec.Command(cargo, "clippy", "--quiet", "--features", "postgres,sqlite", "--", "-D", "warnings")
	clippy.Dir = typesDir
	clippy.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
	if out, err := clippy.CombinedOutput(); err != nil {
		t.Fatalf("cargo clippy of %s: %v\n%s", typesDir, err, out)
	}
}
