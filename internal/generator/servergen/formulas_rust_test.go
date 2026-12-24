package servergen_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// The Rust Formulas fixture (#1314): fixture-formulas-api built as a Rust
// API over fixture-formulas-db, and formulas-server-rust-stack, which
// serves it from its default server on the local target.
const (
	formulasRustStackRoot = "testdata/behaviors/rust/services"
	formulasRustStack     = "formulas-server-rust-stack"
	// formulasRustGoldenRoot holds the server's files as the output root
	// lays them out.
	formulasRustGoldenRoot = "testdata/golden/behaviors/rust-formulas-server"
)

// formulasRustOrder is the order a build-all builds the fixture in.
var formulasRustOrder = []string{formulasServerDB, formulasServerAPI, formulasRustStack}

// loadFormulasRustFixture loads the fixture with the core registry and
// stacktest's fake target, the database's DB service listing dialects in
// order: the server's connection follows the first.
func loadFormulasRustFixture(t *testing.T, dialects ...any) fixture {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), &stacktest.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	for _, name := range formulasRustOrder {
		root := tsBehaviorsServicesRoot
		if name == formulasRustStack {
			root = formulasRustStackRoot
		}
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(root, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		f.schemas[name], f.configs[name] = schema, cfg
	}
	formulasRustSources(t, f.schemas[formulasServerDB])
	enabled := map[string]any{"enabled": true}
	f.configs[formulasServerDB].Outputs = map[string]any{
		"types": map[string]any{"go": enabled, "rust": enabled},
		"sql":   map[string]any{"dialects": dialects},
	}
	f.configs[formulasServerAPI].Outputs = map[string]any{
		"types": map[string]any{"rust": enabled},
		"api":   map[string]any{"enabled": true, "language": "RUST"},
	}
	return f
}

// formulasRustSources takes the types out of total's source: the Rust
// evaluator runs JavaScript alone, and total is written in TypeScript for
// the server that removes them.
func formulasRustSources(t *testing.T, db *ir.Schema) {
	t.Helper()
	const typed, plain = "({ subtotal, taxRate }: { subtotal: number; taxRate?: number }): number", "({ subtotal, taxRate })"
	refs := db.Types["Line"].Behaviors
	for i, ref := range refs {
		if config := bytes.Replace(ref.Config, []byte(typed), []byte(plain), 1); !bytes.Equal(config, ref.Config) {
			refs[i].Config = config
			return
		}
	}
	t.Fatalf("Line's Formulas gives no source that starts %s", typed)
}

// formulasRustFakePaths is rustFakePaths with the crates a server of
// behaviors and of formulas' sources depends on, as this repository's
// naming file places them.
func formulasRustFakePaths(repoRoot string) naming.LocalPaths {
	paths := rustFakePaths(repoRoot)
	engine := filepath.Join(repoRoot, "runtime", "engine", "rust")
	paths.RulesAdapterRust = filepath.Join(engine, "rules-adapter")
	paths.RulesBehaviorsRust = filepath.Join(engine, "rules-behaviors")
	paths.FormulasRust = filepath.Join(engine, "formulas")
	return paths
}

// TestRustFormulasServerGolden (#1314): the Rust server of an API whose
// database gives a Formulas field its source starts the formula evaluator
// first and hands it, with who settles, to the behaviors' adapter; its
// crate depends on the two, by path. A build whose naming file places the
// evaluator nowhere is refused, and says why. Regenerate with:
//
//	go test ./internal/generator/servergen -run TestRustFormulasServerGolden -update
func TestRustFormulasServerGolden(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadFormulasRustFixture(t, "postgres")
	f.build(t, repoRoot, formulasRustFakePaths(repoRoot), formulasRustOrder...)
	dir := servergen.ServerDir(filepath.Join(repoRoot, "schemas", "dist"), formulasRustStack, formulasServerAPI)
	files := map[string]string{}
	for _, file := range []string{servergen.RustManifestFile, servergen.RustMainFile} {
		files[filepath.Join("server", formulasRustStack, formulasServerAPI, filepath.FromSlash(file))] = filepath.Join(dir, filepath.FromSlash(file))
	}
	compareGoldens(t, formulasRustGoldenRoot, files)

	source := filepath.Join(dir, filepath.FromSlash(servergen.RustMainFile))
	for file, want := range map[string]string{
		source: "    let subject = \"fixture-formulas-api/Formulas\";\n    superschematic_rules_adapter::settle_formulas_with(std::sync::Arc::new(evaluator), subject);\n",
		filepath.Join(dir, servergen.RustManifestFile): `superschematic-formulas = { path = `,
	} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), want) {
			t.Errorf("%s has no %s:\n%s", file, want, data)
		}
	}
	// With no [paths] formulas_rust the server has no evaluator to depend
	// on.
	bare := t.TempDir()
	paths := formulasRustFakePaths(bare)
	paths.FormulasRust = ""
	f = loadFormulasRustFixture(t, "postgres")
	var refused error
	for _, name := range formulasRustOrder {
		if _, refused = generator.Run(f.schemas[name], f.configs[name], f.options(bare, paths)); refused != nil {
			break
		}
	}
	if want := "schema fixture-formulas-api: its Rust server opens fixture-formulas-db, whose Line.halved gives its formula's source (#1314), which the server settles through superschematic-formulas, an unpublished crate the naming file's [paths] formulas_rust names, and it is unset; set it to a superschematic checkout's runtime/engine/rust/formulas, or name a function for the field and settle it from the implementation"; refused == nil || !strings.Contains(refused.Error(), want) {
		t.Errorf("a build with no [paths] formulas_rust = %v, want it to say %q", refused, want)
	}
}

// TestRustFormulasServerLeavesOtherServersAlone (#1314): a server whose
// database gives no formula its source starts no evaluator and does not
// depend on its crate, whatever the naming file's [paths] hold.
func TestRustFormulasServerLeavesOtherServersAlone(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadRustTablesFixture(t, "postgres")
	f.build(t, repoRoot, formulasRustFakePaths(repoRoot), rustTablesOrder...)
	dir := servergen.ServerDir(filepath.Join(repoRoot, "schemas", "dist"), rustTablesStack, rustTablesServer)
	for _, file := range []string{servergen.RustManifestFile, filepath.FromSlash(servergen.RustMainFile)} {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "ormula") {
			t.Errorf("%s of a server with no formula source names the evaluator:\n%s", file, data)
		}
	}
}

// formulasRustImplementation takes the place of the scaffold: a bearer
// token is the subject of the signed-in user it names, and the one named
// host holds lines.compute, the permission Line's Formulas config names.
// The %s is what it does with the database first.
const formulasRustImplementation = `//! The implementation of fixture-formulas-api: who calls, and no more, as
//! the router serves its table operations.

use std::sync::Arc;

use async_trait::async_trait;
use http::request::Parts;
use schemas_fixture_formulas_api_api::runtime::{self, ApiError, Authenticator, Principal};
use schemas_fixture_formulas_api_api::{Deps, Handlers};

pub async fn create(
    deps: Deps,
) -> Result<Handlers, Box<dyn std::error::Error + Send + Sync>> {
    %s
    Ok(Handlers {
        authenticator: Arc::new(Bearer),
    })
}

struct Bearer;

#[async_trait]
impl Authenticator for Bearer {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        Ok(runtime::bearer_token(&request.headers).map(|token| {
            let permissions: &[&str] = match token {
                "host" => &["lines.compute"],
                _ => &[],
            };
            Principal::new(token, permissions.iter().copied())
        }))
    }
}
`

// formulasRustServes builds the fixture on dialects with this checkout's
// runtimes and formulasRustImplementation, whose database step is opened,
// passes it through clippy, runs the server on the database environment
// names, and reads its lines over HTTP as the TypeScript server's test does
// (formulasServerSettles).
func formulasRustServes(t *testing.T, dialects []any, opened string, environment func(t *testing.T, out string) []string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust build")
	}
	paths := testpaths.Local(t)
	repoRoot := testpaths.TempDir(t)
	f := loadFormulasRustFixture(t, dialects...)
	f.build(t, repoRoot, paths, formulasRustOrder...)
	lib := filepath.Join(naming.Default().RustImplementationDir(repoRoot, formulasServerAPI), rustrestgen.ImplementationLib)
	if err := os.WriteFile(lib, []byte(strings.Replace(formulasRustImplementation, "%s", opened, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	f.build(t, repoRoot, paths, formulasRustStack)
	out := filepath.Join(repoRoot, "schemas", "dist")
	target := rustTargetDir(t)
	cargoCommand(t, cargo, out, target, "clippy", "--locked", "--workspace", "--quiet", "--", "-D", "warnings")
	// The evaluator compiles its engine at start, which an unoptimized
	// compiler does in half a minute.
	cargoCommand(t, cargo, out, target, "build", "--locked", "--workspace", "--quiet", "--config", "profile.dev.package.\"*\".opt-level=1")
	formulasServerSettles(t, start(t, filepath.Join(target, "debug", formulasServerAPI), environment(t, out)...))
}

// TestRustFormulasServerSettlesOnSQLite (#1314): the generated Rust server
// over a SQLite file settles a line's sources with its evaluator, each
// settle in the write's transaction.
func TestRustFormulasServerSettlesOnSQLite(t *testing.T) {
	const opened = `let ddl = std::fs::read_to_string(std::env::var("FORMULAS_SQLITE_DDL")?)?;
    deps.db
        .write_async(move |connection| {
            connection
                .execute_batch(&ddl)
                .map_err(|err| runtime::orm::sqlite::failure("the build's SQLite DDL", &err))
        })
        .await?;`
	formulasRustServes(t, []any{"sqlite", "postgres"}, opened, func(t *testing.T, out string) []string {
		t.Helper()
		file := filepath.Join(t.TempDir(), "formulas_db.sqlite")
		if err := os.WriteFile(file, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		return []string{
			"FIXTURE_FORMULAS_DB_DATABASE_URL=sqlite:" + file,
			"FORMULAS_SQLITE_DDL=" + filepath.Join(generator.SQLDir(out, formulasServerDB), generator.SQLiteSubdir, "create.sql"),
		}
	})
}

// TestRustFormulasServerSettlesOnPostgres (#1314): the same over Postgres.
// It runs with SUPERSCHEMATIC_IDENTITY_TEST_DATABASE_URL (or the ORM's)
// set.
func TestRustFormulasServerSettlesOnPostgres(t *testing.T) {
	postgres := os.Getenv(identityDatabaseEnv)
	if postgres == "" {
		postgres = os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	}
	if postgres == "" {
		t.Skipf("set %s to run the Formulas Rust server against Postgres", identityDatabaseEnv)
	}
	formulasRustServes(t, []any{"postgres"}, "let _ = deps;", func(t *testing.T, out string) []string {
		t.Helper()
		return []string{"FIXTURE_FORMULAS_DB_DATABASE_URL=" + libpqSearchPath(t, identitySchema(t, pgxModule(t), postgres, filepath.Join(generator.SQLDir(out, formulasServerDB), "create.sql")))}
	})
}
