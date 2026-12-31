package tsrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/treetest"
)

// TestPtServersTypeScript runs the scenario of a tree with a trash (#1360)
// over the generated TypeScript servers, on SQLite and on Postgres; the Go
// and Rust ones are the generator package's TestPtServersGo and
// TestPtServersRust. It skips Postgres without the database, and all of it
// in -short mode.
func TestPtServersTypeScript(t *testing.T) {
	ptServersEach(t, treetest.Run, map[string]ptServer{
		"sqlite":    {treetest.Servers(true), "FixturePtServersDbOrm"},
		"postgres":  {treetest.Servers(false), "FixturePtServersDbOrm"},
		"versioned": {treetest.Versioned(), "FixturePtServersVersionedDbOrm"},
	})
}

// TestPvCoreServersTypeScript runs the scenario of a history a person can
// use (#1360) over the generated TypeScript servers, as
// TestPtServersTypeScript does a tree's.
func TestPvCoreServersTypeScript(t *testing.T) {
	ptServersEach(t, treetest.RunRevisions, map[string]ptServer{
		"sqlite":   {treetest.Revisions(true), "FixturePvCoreDbOrm"},
		"postgres": {treetest.Revisions(false), "FixturePvCoreDbOrm"},
	})
}

// TestLinksServersTypeScript runs the scenario of links beyond a relation over
// the generated TypeScript servers, as TestPtServersTypeScript does a tree's.
func TestLinksServersTypeScript(t *testing.T) {
	ptServersEach(t, treetest.RunLinks, map[string]ptServer{
		"sqlite":   {treetest.Links(true), "FixtureLinksDbOrm"},
		"postgres": {treetest.Links(false), "FixtureLinksDbOrm"},
	})
}

// ptServer is an API a scenario runs over, and its database's ORM.
type ptServer struct {
	api treetest.API
	orm string
}

// ptServersEach runs a scenario over the TypeScript server of each API.
func ptServersEach(t *testing.T, run func(*testing.T, treetest.API, string, func() *exec.Cmd), servers map[string]ptServer) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping the generated servers in -short mode")
	}
	for name, c := range servers {
		t.Run(name, func(t *testing.T) {
			if !c.api.SQLite && os.Getenv(treetest.DatabaseEnv) == "" {
				t.Skip("set " + treetest.DatabaseEnv + " to run the generated servers against Postgres")
			}
			fixture := batchOpFixtureOf(t, c.api.API, c.api.DB, c.orm)
			if c.api.SQLite {
				fixture.sqlite, fixture.depsInfo.Dialect = true, SQLiteDialect
			}
			tree := materializeAPI(t, fixture)
			tree.typeCheck(t)
			// Written past the check, which has no types of Bun's.
			if err := os.WriteFile(filepath.Join(tree.apiDir, "ptservers.ts"), []byte(treetest.Source(t, c.api, "ts")), 0o644); err != nil {
				t.Fatal(err)
			}
			ddl := ""
			if c.api.SQLite {
				model, err := sqlmigrate.BuildModel(fixture.deps[c.api.DB], sqlgen.Options{SchemaName: c.api.DB}, sqlmigrate.SQLite)
				if err != nil {
					t.Fatal(err)
				}
				if ddl, err = sqlmigrate.CreateSQL(model); err != nil {
					t.Fatal(err)
				}
			} else {
				text, err := os.ReadFile(batchOpPostgresSQL(t, tree, fixture.deps[c.api.DB]))
				if err != nil {
					t.Fatal(err)
				}
				ddl = string(text)
			}
			run(t, c.api, ddl, func() *exec.Cmd {
				cmd := exec.Command(tree.bun, filepath.Join(tree.apiDir, "ptservers.ts"))
				cmd.Dir = tree.apiDir
				return cmd
			})
		})
	}
}
