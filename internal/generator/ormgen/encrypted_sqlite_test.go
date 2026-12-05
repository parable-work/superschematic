package ormgen

import (
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

//go:embed testdata/sqlite/vault_results_test.go
var sqliteVaultResultsTest string

//go:embed testdata/sqlite/typed_vault_results_test.go
var sqliteTypedVaultResultsTest string

// TestEncryptedFieldsOnSQLite holds the Go repositories of fixture-vault-db
// on SQLite to its Encrypted<T> fields as on Postgres (D85, D180): each
// table has a repository there, and outside -short mode the generated
// module runs vault_results_test.go over a SQLite file: creates, reads, an
// update, a null, UpdateMany's refusal, upserts of one and many rows that
// reseal under the row they find, a rotation and its Reencrypt, and the
// refusals of no key and a wrong one; with the Postgres at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, the same script on Postgres
// answers alike.
func TestEncryptedFieldsOnSQLite(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, encryptedFixture))
	if err != nil {
		t.Fatalf("load %s: %v", encryptedFixture, err)
	}
	requireSQLiteRepositories(t, schema, encryptedFixture)
	if testing.Short() {
		return
	}
	ormDir := generateORMModuleAt(t, filepath.Join(fixturesDir, encryptedFixture), encryptedFixture, func(o *Options) { o.SQLite = true })
	requireAlike(t, runSQLiteTestIn(t, ormDir, schema, encryptedFixture, sqliteVaultResultsTest, "TestVaultOnSQLiteAndPostgres"))
}

// TestTypedEncryptedAndBlindIndexOnSQLite holds the Go repositories of
// typed-vault-db on SQLite to its typed Encrypted<T> fields' v2 envelopes
// and its @blindIndex lookups as on Postgres (#661, D180): outside -short
// mode typed_vault_results_test.go round-trips each typed value, looks rows
// up by eq, in and isNull, through a relation, and across a rotation before
// and after Reencrypt resealed the tokens, and refuses a lookup without the
// keys; with the Postgres at SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, the
// same script on Postgres answers alike.
func TestTypedEncryptedAndBlindIndexOnSQLite(t *testing.T) {
	const fixture = "typed-vault-db"
	schema := typedVaultSchema(t)
	requireSQLiteRepositories(t, schema, fixture)
	if testing.Short() {
		return
	}
	ormDir := generateORMModuleOf(t, schema, fixture, func(o *Options) { o.SQLite = true })
	requireAlike(t, runSQLiteTestIn(t, ormDir, schema, fixture, sqliteTypedVaultResultsTest, "TestTypedVaultOnSQLiteAndPostgres"))
}

// TestTenantScopedEncryptedRepositoriesOnSQLite: a @tenantScoped table
// with @blindIndex Encrypted<T> fields has a repository on SQLite, whose
// Reencrypt reads the stale rows of the caller's tenant alone, and the
// module builds and vets (D85, #923).
func TestTenantScopedEncryptedRepositoriesOnSQLite(t *testing.T) {
	schema := loadTenancyORMTestSchema(t)
	document := schema.Types["Document"]
	document.Fields = append(document.Fields,
		&ir.FieldDef{Name: "secret", TypeRef: ir.TypeRef{Name: "string"}, EncryptedAtRest: true, BlindIndex: true},
		&ir.FieldDef{Name: "score", TypeRef: ir.TypeRef{Name: "number"}, Required: true, EncryptedAtRest: true},
	)
	requireSQLiteRepositories(t, schema, "tenant-orm-db")
	if testing.Short() {
		return
	}
	ormDir := generateORMModuleOf(t, schema, "tenant-orm-db", func(o *Options) { o.SQLite = true })
	source, err := os.ReadFile(filepath.Join(ormDir, "sqlite_document.go"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `) AND "tenant_id" = ?3 ORDER BY`; !strings.Contains(string(source), want) {
		t.Errorf("sqlite_document.go's Reencrypt does not keep to the tenant (%q)", want)
	}
	tidyGeneratedModule(t, ormDir)
	for _, args := range [][]string{{"build", "./..."}, {"vet", "./..."}} {
		cmd := exec.Command("go", args...)
		cmd.Dir = ormDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}

// requireSQLiteRepositories fails unless every table of schema has a
// repository on SQLite.
func requireSQLiteRepositories(t *testing.T, schema *ir.Schema, fixture string) {
	t.Helper()
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	output, err := Generate(schema, Options{SchemaName: fixture, ModulePath: "example.com/schemas/orm/" + fixture, TypesModule: "example.com/schemas/types/go/" + fixture, Clock: clock, SQLite: true})
	if err != nil {
		t.Fatalf("the ORM of %s on SQLite: %v", fixture, err)
	}
	for _, repo := range output.Repositories {
		if refusal := refusalOf(repo); refusal != "" {
			t.Errorf("%s on SQLite is refused: %s", repo.TypeName, refusal)
		}
	}
}

// requireAlike fails when the Postgres at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL is set and the script's output
// does not say SQLite and Postgres answered alike.
func requireAlike(t *testing.T, out string) {
	t.Helper()
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Log(regexp.MustCompile(`SQLite answered \d+ calls`).FindString(out))
		return
	}
	alike := regexp.MustCompile(`SQLite and Postgres answered \d+ calls alike`).FindString(out)
	if alike == "" {
		t.Fatalf("the comparison with Postgres did not run:\n%s", out)
	}
	t.Log(alike)
}
