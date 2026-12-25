package generator

import (
	_ "embed"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// audienceWiringTenantsTest is the test crate's test, the API crate's
// generated worker over the rows of tenants.
//
//go:embed testdata/audience_wiring_tenants_rust.rs
var audienceWiringTenantsTest string

// TestRustAPIWiresTheAudienceQueueInTenants runs the generated worker of
// TestRustAPIWiresTheAudienceQueue over fixture-audience-queue-db with each
// of its tables a tenant's (#1360, #734), as a role row-level security
// holds, which the database's own role is not. A message names no tenant,
// so a worker that says nothing to the policies resolves no row, and a
// folder made private leaves its pages open. It needs cargo and the
// database, and runs outside -short.
func TestRustAPIWiresTheAudienceQueueInTenants(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Rust API's audience queue in tenants in -short mode")
	}
	dsn := os.Getenv(behaviorServerDatabaseEnv)
	if dsn == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the Rust API's audience queue in tenants")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the Rust API's audience queue in tenants")
	}
	const db, api = "fixture-audience-queue-db", "fixture-audience-queue-api"
	outputRoot := testpaths.TempDir(t)
	buildFixtures(t, outputRoot, []string{db, api}, func(schemas map[string]*ir.Schema, configs map[string]*schemaconfig.SchemaConfig) {
		scopeToWorkspaces(schemas[db])
		configs[db].Outputs["sql"] = map[string]any{"dialects": []any{"postgres"}}
		maps.Copy(configs[api].Outputs, map[string]any{
			"api":   map[string]any{"enabled": true, "language": APILanguageRust},
			"types": map[string]any{"rust": map[string]any{"enabled": true}},
		})
	})
	crateDir, apiDir := filepath.Join(outputRoot, "audience-wiring-tenants"), APIDir(outputRoot, api)
	writeAudienceWiringCrate(t, crateDir, fmt.Sprintf(audienceWiringManifest, naming.Default().RustAPICrate(api), filepath.ToSlash(apiDir)), audienceWiringTenantsTest)
	ddl := filepath.Join(crateDir, "create.sql")
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, db), "create.sql"), ddl)
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(outputRoot, "target")
	}
	cmd := exec.Command(cargo, "test", "--quiet", "--", "--nocapture")
	cmd.Dir = crateDir
	cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target, "AUDIENCE_TEST_DATABASE_URL="+dsn, "AUDIENCE_CREATE_SQL="+ddl,
		// The API's config names its database, which the wiring's pool is.
		"FIXTURE_AUDIENCE_QUEUE_DB_DATABASE_URL="+dsn)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cargo test of the generated audience worker in tenants: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "the generated audience worker ran in tenants") {
		t.Fatalf("the generated audience worker did not run in tenants:\n%s", out)
	}
}
