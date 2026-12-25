package generator

import (
	_ "embed"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/pgtest"
	ir "github.com/parable-work/superschematic/ir"
)

//go:embed testdata/plgo_members_import.go.txt
var plGoMembersImportTest string

// TestPlGoMembersUpsertAndImport holds the writes that make or change a row
// by a key of its own to what every other write is held to: none names the
// members' id (#1360). An upsert is refused whole, and a line of an import as
// the route's create would refuse it, on both databases.
func TestPlGoMembersUpsertAndImport(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated importer in -short mode")
	}
	const files, db, api = "fixture-pl-go-import-files", "fixture-pl-go-import-db", "fixture-pl-go-import-api"
	for dialect, dialects := range map[string][]any{"postgres": {"postgres", "sqlite"}, "sqlite": {"sqlite", "postgres"}} {
		t.Run(dialect, func(t *testing.T) {
			dsn := os.Getenv(behaviorServerDatabaseEnv)
			if dialect == "postgres" && dsn == "" {
				t.Skip("set " + behaviorServerDatabaseEnv + " to run the import against Postgres")
			}
			root := t.TempDir()
			buildFixtures(t, root, []string{files, db, api}, func(_ map[string]*ir.Schema, configs map[string]*schemaconfig.SchemaConfig) {
				configs[db].Outputs["sql"] = map[string]any{"dialects": dialects}
				configs[api].Outputs["api"] = map[string]any{"enabled": true, "language": APILanguageGo}
			})
			dir := APIDir(root, api)
			create, open := filepath.Join(root, "create.sql"), importerSQLiteGo
			if dialect == "postgres" {
				open = importerPostgresGo
				pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(root, db), "create.sql"), create)
			} else {
				create = filepath.Join(SQLDir(root, db), SQLiteSubdir, "create.sql")
			}
			open = strings.NewReplacer("package main", "package plgomembers", importerDB, db, "importer_go_", "plgo_members_").Replace(open)
			to := filepath.Join(dir, "plgomembers")
			if err := os.Mkdir(to, 0o755); err != nil {
				t.Fatal(err)
			}
			batchOpSDKFile(t, filepath.Join(to, "open.go"), open)
			batchOpSDKFile(t, filepath.Join(to, "members_test.go"), plGoMembersImportTest)
			env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
			batchOpSDKCommand(t, dir, env, "go", "mod", "tidy")
			batchOpSDKCommand(t, dir, env, "go", "vet", "./plgomembers")
			env = append(env, "CREATE_SQL="+create, "DATABASE_URL="+dsn, "SQLITE_FILE="+filepath.Join(t.TempDir(), "members.sqlite"))
			if out := batchOpSDKCommand(t, dir, env, "go", "test", "-v", "-count=1", "./plgomembers"); !strings.Contains(out, "--- PASS: TestMembersUpsertAndImport") {
				t.Errorf("the test did not run:\n%s", out)
			}
		})
	}
}
