package generator

import (
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/importtest"
)

var (
	//go:embed testdata/importer_server_go.go
	importerServerGo string
	//go:embed testdata/importer_postgres_go.go
	importerPostgresGo string
	//go:embed testdata/importer_sqlite_go.go
	importerSQLiteGo string
)

// TestGoImporters runs importtest's cases against the generated Go server of
// importerAPI on Postgres.
func TestGoImporters(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run the importers against Postgres")
	}
	runGoImporters(t, "postgres", importerPostgresGo, "DATABASE_URL="+dsn)
}

// TestGoImportersOnSQLite is TestGoImporters over a SQLite file (D116).
func TestGoImportersOnSQLite(t *testing.T) {
	runGoImporters(t, "sqlite", importerSQLiteGo, "SQLITE_FILE="+filepath.Join(t.TempDir(), "importers.sqlite"))
}

// runGoImporters builds the generated API of dialect, with a server of it
// whose database opens as database does, and runs importtest's cases
// against it.
func runGoImporters(t *testing.T, dialect, database string, env ...string) {
	if testing.Short() {
		t.Skip("skipping the generated Go server's importers in -short mode")
	}
	root := t.TempDir()
	createSQL := filepath.Join(root, "create.sql")
	importerBuild(t, root, dialect, "GO", createSQL)
	apiDir := APIDir(root, importerAPI)
	dir := filepath.Join(apiDir, "importtest")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, source := range map[string]string{"main.go": importerServerGo, "database.go": database} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	server := filepath.Join(root, "importers")
	for _, args := range [][]string{{"mod", "tidy"}, {"vet", "./..."}, {"build", "-race", "-o", server, "./importtest"}} {
		cmd := exec.Command("go", args...)
		cmd.Dir = apiDir
		cmd.Env = append(cmd.Environ(), "CGO_LDFLAGS="+archiveLDFlags(t))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	run := exec.Command(server)
	run.Env = importtest.Require(append(env, "CREATE_SQL="+createSQL)...)
	importtest.Run(t, importtest.Start(t, run))
}
