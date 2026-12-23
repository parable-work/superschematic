package tsrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/richtypetest"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// richTypeFixture is fixture-rich-type-api over its database on dialect,
// and the database's create.sql.
func richTypeFixture(t *testing.T, dialect string) (apiFixture, string) {
	t.Helper()
	reg := registry.New(naming.Default())
	db, err := loader.LoadService(filepath.Join(fixturesDir, richtypetest.DB), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", richtypetest.DB, err)
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, richtypetest.API), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", richtypetest.API, err)
	}
	deps := map[string]*ir.Schema{richtypetest.DB: db}
	endpoints, err := apigen.Generate(schema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     richtypetest.API,
		Dependencies:   deps,
		Clock:          fixedClock,
		ToolInvocation: reg.ToolInvocationPolicy(),
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	dialectOf := sqlmigrate.Postgres
	if dialect == "sqlite" {
		dialectOf = sqlmigrate.SQLite
	}
	model, err := sqlmigrate.BuildModel(db, sqlgen.Options{SchemaName: richtypetest.DB}, dialectOf)
	if err != nil {
		t.Fatal(err)
	}
	script, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	createSQL := filepath.Join(t.TempDir(), "create.sql")
	if err := os.WriteFile(createSQL, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	return apiFixture{
		name: richtypetest.API, schema: schema, deps: deps, endpoints: endpoints, registry: reg, sqlite: dialect == "sqlite",
		depsInfo: DepsInfo{
			Database:             richtypetest.DB,
			Dialect:              dialect,
			ORM:                  "FixtureRichTypeDbOrm",
			DatabaseTypesPackage: "@schemas/fixture-rich-type-db-types",
		},
	}, createSQL
}

// TestRichTypeTypeScriptServer runs richtypetest.Scenario against the
// generated TypeScript server of fixture-rich-type-api on each dialect,
// and the repository's own refusal of a document its field may not hold
// (#1348).
func TestRichTypeTypeScriptServer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated TypeScript server's documents in -short mode")
	}
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			dsn := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
			if dialect == "postgres" && dsn == "" {
				t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run the generated TypeScript server's documents against Postgres")
			}
			fixture, createSQL := richTypeFixture(t, dialect)
			tree := materializeAPI(t, fixture)
			tree.stage(t, "rich_type_writes.ts")
			tree.typeCheck(t)
			server := tree.stage(t, "rich_type_server.ts")
			var env []string
			if dialect == "sqlite" {
				env = richtypetest.SQLite(t, createSQL)
			} else {
				env = richtypetest.Postgres(t, dsn, "rich_type_typescript", createSQL)
			}
			run := exec.Command(tree.bun, server)
			run.Dir = tree.apiDir
			run.Env = append(os.Environ(), env...)
			richtypetest.Scenario(t, richtypetest.Start(t, run))
		})
	}
}
