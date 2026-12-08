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
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

//go:embed testdata/row_version_sqlite.rs
var rowVersionSQLiteTest string

// TestRowVersionViewRustServerOnSQLite (#1054) builds fixture-optimistic-db
// with the sqlite dialect listed first and fixture-optimistic-api, whose
// views of the @optimistic Shelf list _version, as a Rust server over it,
// and runs the generated router over a file the build's SQLite DDL
// creates: the view of a create, a read, an update and a list carries the
// row's version, which an update bumps.
//
// The test needs cargo, which it skips without, and runs outside -short.
func TestRowVersionViewRustServerOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Rust server's row version on SQLite in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the generated Rust server's row version on SQLite")
	}
	const (
		database = "fixture-optimistic-db"
		api      = "fixture-optimistic-api"
	)
	paths := testpaths.Local(t)
	outputRoot := testpaths.TempDir(t)
	configure := func(service string, cfg *schemaconfig.SchemaConfig) {
		types, _ := cfg.Outputs["types"].(map[string]any)
		if types == nil {
			types = map[string]any{}
			cfg.Outputs["types"] = types
		}
		types["rust"] = map[string]any{"enabled": true}
		switch service {
		case database:
			sql, _ := cfg.Outputs["sql"].(map[string]any)
			if sql == nil {
				sql = map[string]any{}
				cfg.Outputs["sql"] = sql
			}
			sql["dialects"] = []any{"sqlite", "postgres"}
		case api:
			cfg.Outputs["api"] = map[string]any{"enabled": true, "language": APILanguageRust}
			delete(cfg.Outputs, "sdk")
		}
	}
	for _, service := range []string{database, api} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		configure(service, cfg)
		if _, err := Run(schema, cfg, Options{
			OutputRoot: outputRoot,
			Paths:      paths,
			Naming:     naming.Default(),
			Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			LoadDependency: func(name string) (*ir.Schema, error) {
				return loader.LoadService(filepath.Join(tsFixtures, name))
			},
			DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
				_, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, name))
				if err != nil {
					return nil, false
				}
				configure(name, cfg)
				return cfg, true
			},
		}); err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
	}

	apiDir := APIDir(outputRoot, api)
	ddl := filepath.Join(SQLDir(outputRoot, database), SQLiteSubdir, "create.sql")
	create, err := os.ReadFile(ddl)
	if err != nil {
		t.Fatalf("the build wrote no SQLite DDL for %s: %v", database, err)
	}
	crateDir := filepath.Join(outputRoot, "server", "optimistic-sqlite")
	for _, dir := range []string{"src", "tests"} {
		if err := os.MkdirAll(filepath.Join(crateDir, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("the HTTP runtime's lockfile: %v", err)
	}
	manifest := strings.Replace(
		fmt.Sprintf(tableOperationsSQLiteManifest, naming.Default().RustAPICrate(api), filepath.ToSlash(apiDir)),
		`name = "tracker-sqlite"`, `name = "optimistic-sqlite"`, 1)
	for name, content := range map[string]string{
		"Cargo.toml":       manifest,
		"Cargo.lock":       string(lock),
		"create.sql":       string(create),
		"src/lib.rs":       "//! The generated Rust server of fixture-optimistic-api on SQLite: see tests/.\n",
		"tests/version.rs": rowVersionSQLiteTest,
	} {
		if err := os.WriteFile(filepath.Join(crateDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(outputRoot, "target")
	}
	for _, args := range [][]string{
		{"clippy", "--quiet", "--manifest-path", filepath.Join(apiDir, "Cargo.toml"), "--", "-D", "warnings"},
		{"test", "--quiet"},
	} {
		cmd := exec.Command(cargo, args...)
		cmd.Dir = crateDir
		cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("cargo %s in %s: %v\n%s", args[0], crateDir, err, out)
		}
		t.Logf("cargo %s:\n%s", args[0], out)
	}
}
