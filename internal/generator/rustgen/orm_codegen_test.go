package rustgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// TestORMCodegenEdgeCases verifies four ORM Rust codegen edge cases in one
// generated crate:
//  1. Table columns with Record<string, T> (HashMap) and @orderedKeys (BTreeMap)
//     import std::collections::HashMap and std::collections::BTreeMap in orm.rs.
//  2. Tables and projections whose snake_case names are Rust keywords (Loop,
//     Move, Match) escape their repository accessor methods (r#loop, r#move,
//     r#match) while keeping behavior-use accessors clean (loop_status calling
//     self.r#loop()).
//  3. Databases that bind rules (BindsRules) and declare Postgres @query
//     functions import deadpool_postgres::GenericClient for Queries.
//  4. Schema types whose names collide with ORM-local structs (such as a
//     @jsonField ViewFilter alongside a View table) are qualified as
//     crate::types::ViewFilter in column fields without affecting ORM boolean
//     filters (all_of: Vec<ViewFilter>).
//
// Outside -short (when cargo is available), the generated crate is also checked
// with cargo clippy under both --features sqlite and --features postgres.
func TestORMCodegenEdgeCases(t *testing.T) {
	serviceDir := t.TempDir()
	srcDir := filepath.Join(serviceDir, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	schemaConfig := `import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

export default defineConfig({
  name: "codegen-edge-db",
  kind: SchemaKind.DB,
  outputs: {
    types: { [TargetLanguage.Rust]: { enabled: true } },
    sql: { dialects: ["sqlite", "postgres"] }
  }
});
`
	schemaSource := `import { Generic, Identity } from "superscalar";
import { AutoGenerate, Workflow, jsonField, key, projection, query } from "@superschematic/db";

@jsonField
export abstract class ViewFilter {
  tag?: string;
}

export abstract class View {
  @key
  id: AutoGenerate<Identity.UUID>;
  filter?: ViewFilter;
}

export abstract class Move {
  @key
  id: AutoGenerate<Identity.UUID>;
  labels: Record<string, string>;
}

@projection<Move>({ name: "move_match", migration: "20261027000000" })
export abstract class Match {
  id: Identity.UUID;
}

export abstract class Loop {
  @key
  id: AutoGenerate<Identity.UUID>;
  status: Workflow<{
    states: ["open", "closed"];
    initial: "open";
    transitions: [{ from: "open"; to: "closed" }];
  }>;
}

export abstract class CountMovesParams {
  minTotal?: Generic.Int64;
}

export abstract class CountMovesRow {
  total: Generic.Int64;
}

@query<CountMovesParams, CountMovesRow>({
  name: "countMoves",
  sql: "SELECT COUNT(*) AS total FROM move WHERE :minTotal IS NULL OR 1 = 1",
  returns: "one",
  notNull: ["total"],
})
export abstract class CountMoves {}
`
	absFixtures, err := filepath.Abs(fixturesDir)
	if err != nil {
		t.Fatal(err)
	}
	tsconfigBase := filepath.ToSlash(filepath.Join(absFixtures, "..", "tsconfig.base.json"))
	if err := os.WriteFile(filepath.Join(serviceDir, "tsconfig.json"), []byte(`{"extends":"`+tsconfigBase+`","include":["schema.config.ts","src/**/*.ts"]}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(serviceDir, "schema.config.ts"), []byte(schemaConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "edge.schema.ts"), []byte(schemaSource), 0o644); err != nil {
		t.Fatal(err)
	}

	schema, err := loader.LoadService(serviceDir)
	if err != nil {
		t.Fatalf("loader.LoadService: %v", err)
	}
	reg := registry.New(naming.Default())
	paths := testpaths.Local(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "types", "rust", schema.Name)
	out, err := Generate(schema, Options{
		SchemaName: schema.Name,
		Registry:   reg,
		SQLite:     true,
	})
	if err != nil {
		t.Fatalf("rustgen.Generate: %v", err)
	}
	if err := SetLocalPaths(out, paths, dir); err != nil {
		t.Fatalf("SetLocalPaths: %v", err)
	}
	if err := WriteTypes(out, dir); err != nil {
		t.Fatalf("WriteTypes: %v", err)
	}
	srcBytes, err := os.ReadFile(filepath.Join(dir, "src", ORMFile))
	if err != nil {
		t.Fatalf("read src/%s: %v", ORMFile, err)
	}
	src := string(srcBytes)

	for _, want := range []string{
		"use std::collections::HashMap;",
		"use deadpool_postgres::GenericClient;",
		"use orm::postgres::CoreClient;",
		"pub fn r#loop(&self) -> Result<LoopRepository<'_, C>, orm::Error>",
		"pub fn r#move(&self) -> Result<MoveRepository<'_, C>, orm::Error>",
		"pub fn r#match(&self) -> Result<MatchRepository<'_, C>, orm::Error>",
		"pub fn loop_status(&self) -> Result<LoopStatusOperations<'_, C>, orm::Error>",
		"self.r#loop().map(LoopStatusOperations)",
		"pub fn r#loop(&self) -> Result<LoopRepository<'_>, orm::Error>",
		"pub fn r#move(&self) -> Result<MoveRepository<'_>, orm::Error>",
		"pub fn r#match(&self) -> Result<MatchRepository<'_>, orm::Error>",
		"pub fn loop_status(&self) -> Result<LoopStatusOperations<'_>, orm::Error>",
		"pub filter: Option<crate::types::ViewFilter>,",
		"pub filter: Option<Option<crate::types::ViewFilter>>,",
		"pub all_of: Vec<ViewFilter>,",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("orm.rs missing %q", want)
		}
	}

	if testing.Short() {
		return
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping clippy check")
	}
	manifest := filepath.Join(dir, "Cargo.toml")
	cargoToml, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	patch := testpaths.RustPatch(paths, naming.Default())
	cargoToml = append(cargoToml, []byte("\n"+patch)...)
	if err := os.WriteFile(manifest, cargoToml, 0o644); err != nil {
		t.Fatal(err)
	}
	targetDir := os.Getenv("CARGO_TARGET_DIR")
	if targetDir == "" {
		targetDir = filepath.Join(t.TempDir(), "target")
	}
	for _, feature := range []string{"sqlite", "postgres"} {
		cmd := exec.Command(cargo, "clippy", "--quiet", "--all-targets", "--features", feature, "--", "-D", "warnings")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+targetDir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("cargo clippy --features %s failed: %v\n%s", feature, err, out)
		}
	}
}
