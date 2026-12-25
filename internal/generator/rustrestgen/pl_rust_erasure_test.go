package rustrestgen

import (
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/erasure"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

const plRustShareDB = "fixture-share-db"

//go:embed testdata/pl_rust_erasure.rs
var plRustErasureTest string

// TestPlRustErasesInvitations runs the Rust erasure executor over
// fixture-share-db with its people an @erasureRoot (#926): the invitations a
// person accepted and those to the address they sign in with go, by the two
// ways the plan reaches the one table, with the mentions of them (#1360,
// #1348). The plan is written as a server's is, and the executor's store is
// Postgres's.
func TestPlRustErasesInvitations(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run on Postgres")
	}
	if testing.Short() {
		t.Skip("skipping the Rust erasure executor in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the Rust erasure executor")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, plRustShareDB), loader.WithRegistry(registry.New(naming.Default())))
	if err != nil {
		t.Fatal(err)
	}
	schema.Types["Person"].ErasureRoot = &ir.ErasureRootDef{Approval: "required"}
	for name, part := range map[string]string{"ErasureRequest": ir.ErasurePartRequests, "ErasureManifest": ir.ErasurePartManifests, "ErasureLease": ir.ErasurePartServingLeases} {
		schema.Types[name] = &ir.TypeDef{Name: name, Role: ir.RoleDBTable, Erasure: &ir.ErasureDef{Part: part}}
	}
	schema.Types["ErasureWork"] = &ir.TypeDef{Name: "ErasureWork", Role: ir.RoleEmbeddedStruct, Queue: &ir.QueueDef{}, Erasure: &ir.ErasureDef{Part: ir.ErasurePartWork}}
	erasure.Expand(schema)
	if err := erasure.BuildGraphs(schema); err != nil {
		t.Fatal(err)
	}
	erased, err := sqlutil.ErasureOf(schema, []*ir.ErasureOperation{{Op: ir.ErasureOpSubmit, Database: schema.Name, Root: "Person"}})
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	invitations := 0
	for _, table := range erased.Roots[0].Tables {
		fmt.Fprintf(&plan, "        TablePlan {\n%s\n        },\n", strings.Join(ErasureTableLines(table), "\n"))
		if table.Type == "Invitation" {
			invitations++
		}
	}
	if invitations != 2 {
		t.Fatalf("the plan reaches the invitations %d times, want twice", invitations)
	}
	dir := testpaths.TempDir(t)
	ddl, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: plRustShareDB})
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlgen.WriteDDL(ddl, filepath.Join(dir, "sql")); err != nil {
		t.Fatal(err)
	}
	pgtest.WriteCreateSQL(t, filepath.Join(dir, "sql", "create.sql"), filepath.Join(dir, "create.sql"))
	runtime := testpaths.Local(t).HTTPRuntimeRust
	lock, err := os.ReadFile(filepath.Join(runtime, "Cargo.lock"))
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"Cargo.toml": fmt.Sprintf(plRustErasureManifest, filepath.ToSlash(runtime)),
		"Cargo.lock": string(lock),
		"src/lib.rs": "//! The Rust erasure executor over " + plRustShareDB + ": see tests/.\n",
		"tests/plan/mod.rs": fmt.Sprintf(plRustErasurePlan,
			erased.Requests, erased.Manifests, erased.ServingLeases, plan.String()),
		"tests/erasure.rs": plRustErasureTest,
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(dir, "target")
	}
	run := exec.Command(cargo, "test", "--quiet", "--test", "erasure", "--", "--nocapture")
	run.Dir = dir
	run.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target, "ERASURE_DATABASE_URL="+dsn)
	if out, err := run.CombinedOutput(); err != nil || !strings.Contains(string(out), "1 passed") {
		t.Fatalf("the erasure executor: %v\n%s", err, out)
	}
}

const plRustErasureManifest = `[package]
name = "pl-rust-erasure"
version = "0.0.0"
edition = "2021"
publish = false

[dependencies]
superschematic-http-runtime = { path = %q, features = ["postgres"] }
tokio = { version = "1", features = ["macros", "rt-multi-thread"] }

[workspace]
`

const plRustErasurePlan = `use superschematic_http_runtime::erasure::postgres::ErasureTables;
use superschematic_http_runtime::erasure::{TableHop, TablePlan};

pub fn tables() -> ErasureTables {
    ErasureTables {
        requests: %q.to_owned(),
        manifests: %q.to_owned(),
        serving_leases: %q.to_owned(),
    }
}

pub fn plan() -> Vec<TablePlan> {
    vec![
%s    ]
}
`
