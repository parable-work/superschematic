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
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
)

//go:embed testdata/tenancy_rowfeatures_rust.rs
var tenancyRowFeaturesRustTest string

// tenancyRowFeaturesRustCases are the cases
// testdata/tenancy_rowfeatures_rust.rs runs.
var tenancyRowFeaturesRustCases = []string{
	"references as a transaction's first statement answer the rows of the tenant alone",
	"a file read by its id as a transaction's first statement is the tenant's alone",
	"an index write reads the row row-level security holds, and a reindex every tenant's",
	"search as a transaction's first statement answers the rows of the tenant alone",
}

// tenancyRowFeaturesConfig and tenancyRowFeaturesSchema are a database
// each of whose tables is a Workspace's, with a Project that is searched by
// its title and references Task, which holds files.
const tenancyRowFeaturesConfig = `{
  "name": "tenant-rows-db",
  "kind": "DB",
  "tenancy": { "table": "Workspace", "defaultScoped": true },
  "outputs": {
    "sql": { "dialects": ["postgres"] },
    "types": { "go": { "enabled": true }, "rust": { "enabled": true } }
  }
}`

const tenancyRowFeaturesSchema = `{
  "name": "tenant-rows-db",
  "kind": "DB",
  "scalars": {
    "Identity.UUID": { "name": "Identity.UUID", "languagePrimitive": "string" }
  },
  "types": {
    "Workspace": {
      "name": "Workspace",
      "role": "DBTable",
      "tenant": {},
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "name", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "Project": {
      "name": "Project",
      "role": "DBTable",
      "rowReferences": { "tables": ["Task"] },
      "searchable": { "title": "title", "queue": "SearchReindexJob" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "title", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "Task": {
      "name": "Task",
      "role": "DBTable",
      "attachments": { "released": "AttachmentReleased" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "title", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "SearchReindexJob": { "name": "SearchReindexJob", "role": "EmbeddedStruct", "queue": {} },
    "AttachmentReleased": { "name": "AttachmentReleased", "role": "EmbeddedStruct", "queue": {} }
  }
}`

// TestRustTenantScopedRowFeaturesEndToEnd holds what the Rust runtime reads
// across tables by statements of its own, references(), attachments() and
// search_tables, to the tenant under row-level security, as tsgen's
// TestTenantScopedRowFeaturesEndToEnd holds the TypeScript runtime's: each,
// as the first statement of its transaction, reads the tenant's rows, as a
// repository's read does, and none of another's. It builds
// tenant-rows-db's Rust types and runs testdata/tenancy_rowfeatures_rust.rs
// on Postgres, in a schema of its own at
// SUPERSCHEMATIC_RULES_TEST_DATABASE_URL, as a role that is no superuser.
//
// The test needs cargo, which it skips without, the database, and runs
// outside -short.
func TestRustTenantScopedRowFeaturesEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Rust repositories' references and search under row-level security in -short mode")
	}
	dsn := os.Getenv(behaviorServerDatabaseEnv)
	if dsn == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the Rust repositories' references and search under row-level security")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the Rust repositories' references and search under row-level security")
	}
	const db = "tenant-rows-db"
	paths := testpaths.Local(t)
	outputRoot := testpaths.TempDir(t)
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	serviceDir := filepath.Join(t.TempDir(), db)
	write(filepath.Join(serviceDir, "schema.config.json"), tenancyRowFeaturesConfig)
	write(filepath.Join(serviceDir, "src", "models.schema.json"), tenancyRowFeaturesSchema)
	schema, cfg, err := loader.LoadServiceWithConfig(serviceDir)
	if err != nil {
		t.Fatalf("load %s: %v", db, err)
	}
	if _, err := Run(schema, cfg, Options{
		OutputRoot:       outputRoot,
		Paths:            paths,
		Naming:           naming.Default(),
		Clock:            codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		DependencyConfig: func(string) (*schemaconfig.SchemaConfig, bool) { return nil, false },
	}); err != nil {
		t.Fatalf("run %s: %v", db, err)
	}

	typesDir := TypesDir(outputRoot, "rust", db)
	crateDir := filepath.Join(outputRoot, "tenancy-rowfeatures-rust")
	lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("the HTTP runtime's lockfile: %v", err)
	}
	for name, content := range map[string]string{
		"Cargo.toml":                   fmt.Sprintf(tenancyRowFeaturesRustManifest, naming.Default().RustTypesCrate(db), filepath.ToSlash(typesDir), filepath.ToSlash(paths.HTTPRuntimeRust)),
		"Cargo.lock":                   string(lock),
		"src/lib.rs":                   "//! tenant-rows-db's Rust repositories: see tests/.\n",
		"tests/tenancy_rowfeatures.rs": tenancyRowFeaturesRustTest,
	} {
		write(filepath.Join(crateDir, name), content)
	}
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, db), "create.sql"), filepath.Join(crateDir, "create.sql"))
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(outputRoot, "target")
	}
	cmd := exec.Command(cargo, "test", "--quiet", "--", "--nocapture")
	cmd.Dir = crateDir
	cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target, "TENANCY_TEST_DATABASE_URL="+dsn)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cargo test in %s: %v\n%s", crateDir, err, out)
	}
	for _, name := range tenancyRowFeaturesRustCases {
		if !strings.Contains(string(out), "case: "+name+"\n") {
			t.Errorf("the case %q did not run:\n%s", name, out)
		}
	}
}

// tenancyRowFeaturesRustManifest is the test crate's Cargo.toml, given the
// types crate's name and directory and the HTTP runtime's directory.
const tenancyRowFeaturesRustManifest = `# tenant-rows-db's Rust repositories, references and search under
# row-level security (D154, D155, #923).
[package]
name = "tenancy-rowfeatures-rust"
version = "0.0.0"
edition = "2021"
publish = false

[dev-dependencies]
async-trait = "0.1.89"
serde_json = "1.0.149"
tokio = { version = "1.52.2", features = ["macros", "rt-multi-thread", "time"] }
types = { package = %q, path = %q, features = ["postgres"] }
runtime = { package = "superschematic-http-runtime", path = %q, features = ["postgres"] }

# Its own workspace, so no manifest above the test's directory claims it.
[workspace]
`
