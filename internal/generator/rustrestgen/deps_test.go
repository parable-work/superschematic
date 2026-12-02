package rustrestgen

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
)

// TestSetDepsRefusesAClash: a callee whose client, or a bucket whose
// field (D54), would take the name of another Deps field is refused.
func TestSetDepsRefusesAClash(t *testing.T) {
	output := generateRustAPI(t, userRoutesAPI, false, "", nil)
	if err := output.SetDeps(DepsInfo{Calls: []DepsCall{{Service: "db", Field: DepsField("db")}}}); err == nil ||
		!strings.Contains(err.Error(), "calls db, whose client would be Deps.db, the field of Deps.db") {
		t.Errorf("a callee named db: %v", err)
	}
	if err := output.SetDeps(DepsInfo{Calls: []DepsCall{{Service: "shop-api", Field: "shop_api"}, {Service: "shop_api", Field: "shop_api"}}}); err == nil ||
		!strings.Contains(err.Error(), "the field of shop-api") {
		t.Errorf("two callees with one field: %v", err)
	}
	if err := output.SetDeps(DepsInfo{Buckets: []DepsBucket{{Service: "span", Field: DepsField("span")}}}); err == nil ||
		!strings.Contains(err.Error(), "lists bucket span, which would be Deps.span, the field of Deps.span") {
		t.Errorf("a bucket named span: %v", err)
	}
	if err := output.SetDeps(DepsInfo{Calls: []DepsCall{{Service: "shop-media", Field: "shop_media"}}, Buckets: []DepsBucket{{Service: "shop_media", Field: "shop_media"}}}); err == nil ||
		!strings.Contains(err.Error(), "the field of shop-media") {
		t.Errorf("a callee and a bucket with one field: %v", err)
	}
	if err := output.SetDeps(DepsInfo{Buckets: []DepsBucket{{Service: "shop-media", Field: "shop_media"}}}); err != nil {
		t.Errorf("a bucket of its own field: %v", err)
	}
	if uses := strings.Join(output.DepsUses(), "\n"); !strings.Contains(uses, "bucket::Bucket") {
		t.Errorf("deps.rs with a bucket names no Bucket:\n%s", uses)
	}
	// A memory store whose field is a bucket's, and one of its own (D75).
	if err := output.SetDeps(DepsInfo{Buckets: []DepsBucket{{Service: "shop-cache", Field: "shop_cache"}}, MemoryStores: []DepsMemoryStore{{Service: "shop_cache", Field: "shop_cache"}}}); err == nil ||
		!strings.Contains(err.Error(), "lists memory store shop_cache, which would be Deps.shop_cache, the field of shop-cache") {
		t.Errorf("a bucket and a memory store with one field: %v", err)
	}
	if err := output.SetDeps(DepsInfo{MemoryStores: []DepsMemoryStore{{Service: "shop-cache", Field: DepsField("shop-cache")}}}); err != nil {
		t.Errorf("a memory store of its own field: %v", err)
	}
	if uses := strings.Join(output.DepsUses(), "\n"); !strings.Contains(uses, "memorystore::MemoryStore") {
		t.Errorf("deps.rs with a memory store names no MemoryStore:\n%s", uses)
	}
}

// TestRuntimeFeatures: the crate turns on identity for the user model,
// postgres for a database, identity-postgres for both, and http-client for
// a callee (D57); a crate without Deps keeps the features it had.
func TestRuntimeFeatures(t *testing.T) {
	output := generateRustAPI(t, userRoutesAPI, false, "", nil)
	if got := output.RuntimeFeatures(); !slices.Equal(got, []string{"identity"}) {
		t.Errorf("without Deps: %v", got)
	}
	if err := output.SetDeps(DepsInfo{Database: "fixture-user-model-db", Calls: []DepsCall{{Service: "shop-api", Field: "shop_api"}}}); err != nil {
		t.Fatal(err)
	}
	if got := output.RuntimeFeatures(); !slices.Equal(got, []string{"identity", "postgres", "identity-postgres", "http-client"}) {
		t.Errorf("with a database and a callee: %v", got)
	}
	plain := generateMultiwordAPIRust(t)
	if err := plain.SetDeps(DepsInfo{Database: "shop-db"}); err != nil {
		t.Fatal(err)
	}
	if got := plain.RuntimeFeatures(); !slices.Equal(got, []string{"postgres"}) {
		t.Errorf("a database without the user model: %v", got)
	}
}

// TestWriteAPIWritesDepsWithItsDeps: the crate has src/deps.rs, which
// lib.rs declares, when the output has its Deps, and a crate written again
// without them keeps no stale module.
func TestWriteAPIWritesDepsWithItsDeps(t *testing.T) {
	output := generateMultiwordAPIRust(t)
	if err := SetReplacePaths(output, naming.LocalPaths{HTTPRuntimeRust: "/repo/runtime/http/rust"}, "/repo/schemas/dist/api/fixture-multiword-api"); err != nil {
		t.Fatal(err)
	}
	if err := output.SetDeps(DepsInfo{}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := WriteAPI(output, dir); err != nil {
		t.Fatal(err)
	}
	deps, err := os.ReadFile(filepath.Join(dir, "src", "deps.rs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"pub struct Deps {", "pub span: tracing::Span,", "pub pool_search: Arc<dyn PoolSearchImplementation>,", "pub fn new(handlers: Handlers) -> Self {"} {
		if !strings.Contains(string(deps), want) {
			t.Errorf("src/deps.rs does not contain %q:\n%s", want, deps)
		}
	}
	lib, err := os.ReadFile(filepath.Join(dir, "src", "lib.rs"))
	if err != nil || !strings.Contains(string(lib), "pub mod deps;") || !strings.Contains(string(lib), "pub use deps::{Deps, Handlers};") {
		t.Errorf("lib.rs does not declare deps: %s, %v", lib, err)
	}

	output.Deps = nil
	if err := WriteAPI(output, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "src", "deps.rs")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a crate written again without Deps keeps src/deps.rs: %v", err)
	}
}

// TestImplementationScaffoldNeedsItsDeps: the scaffold's create returns
// the Handlers deps.rs declares, so an output without Deps is refused.
func TestImplementationScaffoldNeedsItsDeps(t *testing.T) {
	output := generateMultiwordAPIRust(t)
	if _, err := WriteImplementationScaffold(output, t.TempDir(), t.TempDir(), naming.LocalPaths{HTTPRuntimeRust: "/repo/runtime/http/rust"}, naming.Default()); err == nil || !strings.Contains(err.Error(), "needs its Deps") {
		t.Errorf("a scaffold without Deps: %v", err)
	}
}

// TestDeclaresFunc: an implementation declares create_jobs when its
// src/lib.rs declares a public function of that name, async or not, or
// re-exports one under it, by path, from a list or through a glob, which
// may hold it (D65); a private function, one in a comment, another name
// and one re-exported under another name do not count, and nor does a
// crate without src/lib.rs.
func TestDeclaresFunc(t *testing.T) {
	for _, tc := range []struct {
		lib  string
		want bool
	}{
		{"pub async fn create_jobs(deps: Deps) -> Result<Arc<dyn Jobs>, BoxError> {\n", true},
		{"  pub fn create_jobs(deps: Deps) -> impl Future {\n", true},
		{"pub use jobs::create_jobs;\n", true},
		{"pub use jobs::{build as create_jobs, Stock};\n", true},
		{"pub use jobs::{\n    self,\n    create_jobs,\n};\n", true},
		{"pub use jobs::*;\n", true},
		{"async fn create_jobs(deps: Deps) {}\n", false},
		{"// pub async fn create_jobs(deps: Deps)\n/// pub async fn create_jobs\n", false},
		{"pub async fn create_jobs_later(deps: Deps) {}\n", false},
		{"pub use jobs::create_jobs as build;\n", false},
		{"", false},
	} {
		dir := t.TempDir()
		if tc.lib != "" {
			if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, ImplementationLib), []byte(tc.lib), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		got, err := DeclaresFunc(dir, JobsFunc)
		if err != nil || got != tc.want {
			t.Errorf("DeclaresFunc over %q = %v, %v; want %v", tc.lib, got, err, tc.want)
		}
	}
}

// TestAppDependenciesMatchScaffold: AppDependencies returns the exact
// [dependencies] entries WriteAppScaffold writes into Cargo.toml (the API
// crate by relative path and tokio) and refuses an unknown app or an output
// without Deps (D78, D100).
func TestAppDependenciesMatchScaffold(t *testing.T) {
	output := generateMultiwordAPIRust(t)
	output.Apps = []AppInfo{{Name: "Backoffice", Parts: "BackofficeParts"}}
	if _, err := AppDependencies(output, "Backoffice", t.TempDir(), t.TempDir(), naming.Default()); err == nil {
		t.Fatalf("expected error when output has no Deps")
	}
	if err := output.SetDeps(DepsInfo{}); err != nil {
		t.Fatal(err)
	}
	if _, err := AppDependencies(output, "Unknown", t.TempDir(), t.TempDir(), naming.Default()); err == nil {
		t.Fatalf("expected error for unknown app")
	}
	if _, err := AppDependencies(nil, "Backoffice", t.TempDir(), t.TempDir(), naming.Default()); err == nil {
		t.Fatalf("expected error for nil output")
	}

	root := t.TempDir()
	appDir := filepath.Join(root, "apps", "backoffice")
	apiDir := filepath.Join(root, "schemas", "dist", "api", output.SchemaName)
	deps, err := AppDependencies(output, "Backoffice", appDir, apiDir, naming.Default())
	if err != nil {
		t.Fatal(err)
	}
	want := []CargoDependency{
		{Crate: output.CrateName, Value: `{ path = "../../schemas/dist/api/` + output.SchemaName + `" }`},
		{Crate: "tokio", Value: `{ version = "1.52.2", features = ["io-util", "net", "rt"] }`},
	}
	if !slices.Equal(deps, want) {
		t.Fatalf("AppDependencies = %+v, want %+v", deps, want)
	}
	written, err := WriteAppScaffold(output, "Backoffice", appDir, apiDir, naming.Default())
	if err != nil || !written {
		t.Fatalf("WriteAppScaffold = %v, %v", written, err)
	}
	missing, err := MissingCargoDependencies(appDir, deps)
	if err != nil || len(missing) != 0 {
		t.Fatalf("MissingCargoDependencies on fresh scaffold = %+v, %v", missing, err)
	}
}
