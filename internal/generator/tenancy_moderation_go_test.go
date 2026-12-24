package generator

import (
	_ "embed"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
)

//go:embed testdata/tenancy_moderation_go.go
var tenancyModerationGoTest string

//go:embed testdata/tenancy_caller_teams_go.go
var tenancyCallerTeamsGoTest string

// TestGoTenantScopedModerationEndToEnd holds the Go moderation service, and
// the restrictions the generated servers read through the ORM while they
// authenticate a request (#931), to the request's tenant (#923), and a
// caller's teams (#735) with them, over tenant-requests-db: its Go ORM runs
// testdata/tenancy_moderation_go.go and testdata/tenancy_caller_teams_go.go on
// SQLite, and on the Postgres behaviorServerDatabaseEnv names as a role that
// bypasses row-level security and as one the generated policies hold. It
// skips without the database and in -short mode.
func TestGoTenantScopedModerationEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Go moderation of a tenant's rows in -short mode")
	}
	dsn := os.Getenv(behaviorServerDatabaseEnv)
	if dsn == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the Go moderation of a tenant's rows against Postgres")
	}
	outputRoot := testpaths.TempDir(t)
	schema, cfg, err := loader.LoadServiceWithConfig(writeTenantDB(t, tenantRequestsDB, tenantRequestsConfig, tenantRequestsSchema))
	if err != nil {
		t.Fatalf("load %s: %v", tenantRequestsDB, err)
	}
	cfg.Outputs["types"] = map[string]any{"go": map[string]any{"enabled": true}}
	cfg.Outputs["sql"] = map[string]any{"dialects": []any{"postgres", "sqlite"}}
	if _, err := Run(schema, cfg, Options{
		OutputRoot:       outputRoot,
		Paths:            testpaths.Local(t),
		Naming:           naming.Default(),
		Clock:            codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		DependencyConfig: func(string) (*schemaconfig.SchemaConfig, bool) { return nil, false },
	}); err != nil {
		t.Fatalf("run %s: %v", tenantRequestsDB, err)
	}
	ormDir, sqlDir := ORMDir(outputRoot, tenantRequestsDB), SQLDir(outputRoot, tenantRequestsDB)
	if err := os.MkdirAll(filepath.Join(ormDir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	pgtest.WriteCreateSQL(t, filepath.Join(sqlDir, "create.sql"), filepath.Join(ormDir, "testdata", "create.sql"))
	sqlite, err := os.ReadFile(filepath.Join(sqlDir, SQLiteSubdir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		filepath.Join("testdata", "sqlite.sql"): string(sqlite),
		"tenancy_moderation_test.go":            tenancyModerationGoTest,
		"tenancy_caller_teams_test.go":          tenancyCallerTeamsGoTest,
	} {
		if err := os.WriteFile(filepath.Join(ormDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := []string{
		"CGO_LDFLAGS=" + archiveLDFlags(t),
		"TENANCY_TEST_DATABASE_URL=" + dsn,
		"TENANCY_TEST_SCHEMA=tenancy_moderation_go_" + securityRandomHex(t),
	}
	for _, args := range [][]string{{"mod", "tidy"}, {"vet", "./..."}, {"test", "-count=1", "-run", "^TestTenant(Moderation|Teams)$", "./..."}} {
		goIn(t, ormDir, env, args...)
	}
}
