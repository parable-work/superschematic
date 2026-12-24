package generator

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
)

//go:embed testdata/tenancy_teams_go.go
var tenancyTeamsGoTest string

// TestGoTenantScopedTeams holds the teams a generated Go server gives a
// caller (#735) to the request's tenant (#923), as
// TestRustTenantScopedStatementsEndToEnd holds the Rust runtime's. It
// builds the Go ORM of tenant-requests-db and runs
// testdata/tenancy_teams_go.go over it on Postgres, in a schema of its own
// at SUPERSCHEMATIC_RULES_TEST_DATABASE_URL, as a role that is no
// superuser.
func TestGoTenantScopedTeams(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Go ORM's teams under row-level security in -short mode")
	}
	dsn := os.Getenv(behaviorServerDatabaseEnv)
	if dsn == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the Go ORM's teams under row-level security")
	}
	schema, cfg, err := loader.LoadServiceWithConfig(writeTenantDB(t, tenantRequestsDB, tenantRequestsConfig, tenantRequestsSchema))
	if err != nil {
		t.Fatalf("load %s: %v", tenantRequestsDB, err)
	}
	cfg.Outputs["types"] = map[string]any{"go": map[string]any{"enabled": true}}
	outputRoot := testpaths.TempDir(t)
	if _, err := Run(schema, cfg, Options{
		OutputRoot: outputRoot,
		Paths:      testpaths.Local(t),
		Naming:     naming.Default(),
		Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	}); err != nil {
		t.Fatalf("run %s: %v", tenantRequestsDB, err)
	}
	dir := ORMDir(outputRoot, tenantRequestsDB)
	if err := os.MkdirAll(filepath.Join(dir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, tenantRequestsDB), "create.sql"), filepath.Join(dir, "testdata", "create.sql"))
	if err := os.WriteFile(filepath.Join(dir, "tenancy_teams_test.go"), []byte(tenancyTeamsGoTest), 0o644); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"CGO_LDFLAGS=" + archiveLDFlags(t),
		"TENANCY_TEST_DATABASE_URL=" + dsn,
		fmt.Sprintf("TENANCY_TEST_SCHEMA=tenancy_teams_go_%d", time.Now().UnixNano()),
	}
	for _, args := range [][]string{{"mod", "tidy"}, {"vet", "."}, {"test", "-count=1", "-run", "^TestTeamsAreTheRequestsTenants$", "."}} {
		goIn(t, dir, env, args...)
	}
}
