package generator

import (
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
)

//go:embed testdata/search_environment_rust.rs
var searchEnvironmentRustTest string

// searchEnvironmentRustCases are the cases testdata/search_environment_rust.rs
// runs: environment-wide search parity (#740) matching TypeScript's and Go's.
var searchEnvironmentRustCases = []string{
	"one search ranks the rows of both databases, and two principals each get exactly their rows, with right totals",
	"a party's grant in one database reaches its rows there alone, and once revoked they stop showing after that database's worker drains",
	"a delete, a soft delete and an audience change leave the index once the worker drains, and a late write never overwrites a newer one",
	"the parity file's searches answer the same titles over the environment's index as over a database's (#740)",
}

func generateRustEnvironmentSearchFixtures(t *testing.T, outputRoot string, paths naming.LocalPaths) {
	t.Helper()
	for _, db := range []string{searchEnvSourceFixture, searchEnvIndexFixture} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, db))
		if err != nil {
			t.Fatalf("load %s: %v", db, err)
		}
		types, _ := cfg.Outputs["types"].(map[string]any)
		if types == nil {
			types = map[string]any{}
			cfg.Outputs["types"] = types
		}
		types["rust"] = map[string]any{"enabled": true}
		types["go"] = map[string]any{"enabled": true}
		if _, err := Run(schema, cfg, Options{
			OutputRoot:       outputRoot,
			Paths:            paths,
			Naming:           naming.Default(),
			Clock:            codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			DependencyConfig: func(string) (*schemaconfig.SchemaConfig, bool) { return nil, false },
		}); err != nil {
			t.Fatalf("run %s: %v", db, err)
		}
	}
}

// TestRustEnvironmentSearchGenerates verifies under -short that both
// fixture-search-env-db and fixture-search-index-db generate Rust types crates
// with environmentSearch on the index DB alone (#740).
func TestRustEnvironmentSearchGenerates(t *testing.T) {
	paths := testpaths.Local(t)
	outputRoot := t.TempDir()
	generateRustEnvironmentSearchFixtures(t, outputRoot, paths)

	srcORM, err := os.ReadFile(filepath.Join(TypesDir(outputRoot, "rust", searchEnvSourceFixture), "src", "orm.rs"))
	if err != nil {
		t.Fatalf("read source orm.rs: %v", err)
	}
	if strings.Contains(string(srcORM), "environmentSearch") {
		t.Errorf("source orm.rs should not contain environmentSearch")
	}

	idxORM, err := os.ReadFile(filepath.Join(TypesDir(outputRoot, "rust", searchEnvIndexFixture), "src", "orm.rs"))
	if err != nil {
		t.Fatalf("read index orm.rs: %v", err)
	}
	for _, want := range []string{"environmentSearch", "environment_search_index", "search_unaccent"} {
		if !strings.Contains(string(idxORM), want) {
			t.Errorf("index orm.rs missing %q", want)
		}
	}
}

// TestRustEnvironmentSearchEndToEnd builds fixture-search-env-db and
// fixture-search-index-db Rust types crates (#740), applies their create.sql in
// three schemas (east, west, search) on Postgres, and runs
// testdata/search_environment_rust.rs including every parity case from
// runtime/http/testdata/search_tables_parity.json.
func TestRustEnvironmentSearchEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Rust environment search end to end in -short mode")
	}
	dsn := environmentSearchTestDSN()
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL (or " + behaviorServerDatabaseEnv + ") to run Rust environment search against Postgres")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping Rust environment search end to end")
	}
	paths := testpaths.Local(t)
	outputRoot := testpaths.TempDir(t)
	generateRustEnvironmentSearchFixtures(t, outputRoot, paths)

	sourceTypesDir := TypesDir(outputRoot, "rust", searchEnvSourceFixture)
	indexTypesDir := TypesDir(outputRoot, "rust", searchEnvIndexFixture)
	crateDir := filepath.Join(outputRoot, "search-environment-rust")
	for _, dir := range []string{"src", "tests"} {
		if err := os.MkdirAll(filepath.Join(crateDir, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, searchEnvSourceFixture), "create.sql"), filepath.Join(crateDir, "create_source.sql"))
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, searchEnvIndexFixture), "create.sql"), filepath.Join(crateDir, "create_index.sql"))
	lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("read HTTP runtime Cargo.lock: %v", err)
	}
	n := naming.Default()
	manifest := fmt.Sprintf(
		searchEnvironmentRustManifest,
		n.RustTypesCrate(searchEnvSourceFixture), filepath.ToSlash(sourceTypesDir),
		n.RustTypesCrate(searchEnvIndexFixture), filepath.ToSlash(indexTypesDir),
		filepath.ToSlash(paths.HTTPRuntimeRust),
	)
	for name, content := range map[string]string{
		"Cargo.toml":                  manifest,
		"Cargo.lock":                  string(lock),
		"src/lib.rs":                  "//! environment search Rust E2E test crate: see tests/.\n",
		"tests/search_environment.rs": searchEnvironmentRustTest,
		"search_tables_parity.json":   searchParityJSON(t),
	} {
		if err := os.WriteFile(filepath.Join(crateDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(outputRoot, "target")
	}
	var out []byte
	for _, args := range [][]string{
		{"clippy", "--quiet", "--all-targets", "--", "-D", "warnings"},
		{"test", "--quiet", "--", "--nocapture"},
	} {
		cmd := exec.Command(cargo, args...)
		cmd.Dir = crateDir
		cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target, "SEARCH_TEST_DATABASE_URL="+dsn)
		out, err = cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("cargo %s in %s: %v\n%s", args[0], crateDir, err, out)
		}
	}
	t.Logf("tests/search_environment.rs:\n%s", out)
	for _, name := range searchEnvironmentRustCases {
		if !strings.Contains(string(out), "case: "+name+"\n") {
			t.Errorf("the case %q did not run:\n%s", name, out)
		}
	}
}

const searchEnvironmentRustManifest = `# Environment-wide search Rust E2E test crate (#740).
[package]
name = "search-environment-rust"
version = "0.0.0"
edition = "2021"
publish = false

[dev-dependencies]
async-trait = "0.1.89"
axum = "0.8.9"
http = "1"
http-body-util = "0.1.3"
serde_json = "1.0.149"
tokio = { version = "1.52.2", features = ["macros", "rt-multi-thread", "time"] }
tower = { version = "0.5", features = ["util"] }
source_types = { package = %q, path = %q, features = ["postgres"] }
index_types = { package = %q, path = %q, features = ["postgres"] }
runtime = { package = "superschematic-http-runtime", path = %q, features = ["postgres"] }

[workspace]
`
