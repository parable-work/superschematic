package generator

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// ptRoutesAPI is the API over ptRoutesDB whose operations restore deleted
// rows and list them (#1360).
const (
	ptRoutesAPI = "fixture-pt-routes-api"
	ptRoutesDB  = "fixture-pt-routes-db"
)

// ptRoutesScenario is the cases every language's server runs, the
// TypeScript one in tsrestgen's TestPtRoutesGeneratedRestoreEndToEnd: each a
// list of requests with what each is answered.
//
//go:embed testdata/pt_routes_scenario.json
var ptRoutesScenario string

//go:embed testdata/pt_routes_go.go
var ptRoutesGoTest string

//go:embed testdata/pt_routes_rust.rs
var ptRoutesRustTest string

//go:embed testdata/pt_routes_rust_postgres.rs
var ptRoutesRustPostgres string

//go:embed testdata/pt_routes_rust_sqlite.rs
var ptRoutesRustSQLite string

// ptRoutesRan fails the test for each case of ptRoutesScenario whose line,
// "case: " and its name, out does not hold.
func ptRoutesRan(t *testing.T, out string) {
	t.Helper()
	var scenario struct{ Cases []struct{ Name string } }
	if err := json.Unmarshal([]byte(ptRoutesScenario), &scenario); err != nil {
		t.Fatal(err)
	}
	if len(scenario.Cases) == 0 {
		t.Fatal("the scenario holds no cases")
	}
	for _, c := range scenario.Cases {
		if !strings.Contains(out, "case: "+c.Name+"\n") {
			t.Errorf("the case %q did not run:\n%s", c.Name, out)
		}
	}
}

// TestPtRoutesGoRestoreEndToEnd serves ptRoutesAPI as a Go server over its
// database on Postgres, in a schema of its own. It skips without the
// database and in -short mode.
func TestPtRoutesGoRestoreEndToEnd(t *testing.T) {
	if os.Getenv(behaviorServerDatabaseEnv) == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the generated Go server's restores against Postgres")
	}
	ptRoutesRunGo(t, "postgres")
}

// TestPtRoutesGoRestoreEndToEndOnSQLite is TestPtRoutesGoRestoreEndToEnd
// over a SQLite file, which needs no database server.
func TestPtRoutesGoRestoreEndToEndOnSQLite(t *testing.T) {
	ptRoutesRunGo(t, "sqlite")
}

func ptRoutesRunGo(t *testing.T, dialect string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping the generated Go server's restores in -short mode")
	}
	apiDir := APIDir(batchOpBuild(t, ptRoutesDB, ptRoutesAPI, dialect, "GO", ""), ptRoutesAPI)
	ptRoutesWrite(t, apiDir, map[string]string{
		"pt_routes_test.go":      ptRoutesGoTest,
		"testdata/scenario.json": ptRoutesScenario,
	})
	var out []byte
	for _, args := range [][]string{{"mod", "tidy"}, {"vet", "./..."}, {"test", "-count=1", "-v", "-run", "^TestRestores$", "."}} {
		cmd := exec.Command("go", args...)
		cmd.Dir = apiDir
		cmd.Env = append(cmd.Environ(), "CGO_LDFLAGS="+archiveLDFlags(t), "PT_ROUTES_DIALECT="+dialect)
		var err error
		if out, err = cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	ptRoutesRan(t, string(out))
}

// TestPtRoutesRustRestoreEndToEnd is TestPtRoutesGoRestoreEndToEnd over the
// generated Rust server, on Postgres. It skips without cargo or the
// database, and in -short mode.
func TestPtRoutesRustRestoreEndToEnd(t *testing.T) {
	dsn := os.Getenv(behaviorServerDatabaseEnv)
	if dsn == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the generated Rust server's restores against Postgres")
	}
	ptRoutesRunRust(t, "postgres", ptRoutesRustPostgres, "PT_ROUTES_DATABASE_URL="+dsn)
}

// TestPtRoutesRustRestoreEndToEndOnSQLite is TestPtRoutesRustRestoreEndToEnd
// over a SQLite file (D116), which needs no database server.
func TestPtRoutesRustRestoreEndToEndOnSQLite(t *testing.T) {
	ptRoutesRunRust(t, "sqlite", ptRoutesRustSQLite)
}

func ptRoutesRunRust(t *testing.T, dialect, store string, env ...string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping the generated Rust server's restores in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the generated Rust server's restores")
	}
	const crate = "server/restores"
	outputRoot := batchOpBuild(t, ptRoutesDB, ptRoutesAPI, dialect, APILanguageRust, crate+"/create.sql")
	apiDir, crateDir := APIDir(outputRoot, ptRoutesAPI), filepath.Join(outputRoot, filepath.FromSlash(crate))
	lock, err := os.ReadFile(filepath.Join(testpaths.Local(t).HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("the HTTP runtime's lockfile: %v", err)
	}
	ptRoutesWrite(t, crateDir, map[string]string{
		"Cargo.toml":         fmt.Sprintf(batchOpRustManifest, naming.Default().RustAPICrate(ptRoutesAPI), filepath.ToSlash(apiDir)),
		"Cargo.lock":         string(lock),
		"src/lib.rs":         "//! The generated Rust server of " + ptRoutesAPI + ": see tests/.\n",
		"tests/restores.rs":  ptRoutesRustTest,
		"tests/store/mod.rs": store,
		"scenario.json":      ptRoutesScenario,
	})
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(outputRoot, "target")
	}
	var out []byte
	for _, args := range [][]string{
		{"clippy", "--quiet", "--manifest-path", filepath.Join(apiDir, "Cargo.toml"), "--", "-D", "warnings"},
		{"clippy", "--quiet", "--all-targets", "--", "-D", "warnings"},
		{"test", "--quiet", "--", "--nocapture"},
	} {
		cmd := exec.Command(cargo, args...)
		cmd.Dir = crateDir
		cmd.Env = append(append(os.Environ(), "CARGO_TARGET_DIR="+target), env...)
		if out, err = cmd.CombinedOutput(); err != nil {
			t.Fatalf("cargo %s in %s: %v\n%s", args[0], crateDir, err, out)
		}
	}
	ptRoutesRan(t, string(out))
}

func ptRoutesWrite(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPtRoutesToolsAndSpec: a restore's tool says it destroys nothing, bare,
// with a body and in a batch, where a delete's says it does; and the spec
// answers a restore of a row whose level the caller lacks with 403, as it
// does the other writes (#1360).
func TestPtRoutesToolsAndSpec(t *testing.T) {
	outputRoot := batchOpBuild(t, ptRoutesDB, ptRoutesAPI, "postgres", "GO", "")
	read := func(path string) string {
		t.Helper()
		content, err := os.ReadFile(filepath.Join(APIDir(outputRoot, ptRoutesAPI), path))
		if err != nil {
			t.Fatal(err)
		}
		return string(content)
	}
	tools := strings.Split(read("mcp.go"), `"name": "`)
	for name, destroys := range map[string]bool{
		"restore_folder": false, "place_folder": false, "restore_child": false, "batch_restore_folder": false,
		"delete_folder": true, "update_folder": true,
	} {
		found := false
		for _, tool := range tools {
			if strings.HasPrefix(tool, name+`"`) && strings.Contains(tool, `"destructiveHint": `) {
				found = true
				if want := fmt.Sprintf(`"destructiveHint": %t`, destroys); !strings.Contains(tool, want) {
					t.Errorf("the tool %s lacks %s", name, want)
				}
			}
		}
		if !found {
			t.Errorf("no tool %s", name)
		}
	}
	var spec struct {
		Paths map[string]map[string]struct {
			Responses map[string]struct{ Description string }
		}
	}
	if err := json.Unmarshal([]byte(read("openapi.json")), &spec); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/folders/{id}/restore", "/api/folders/{id}/place/restore", "/api/folders/{parentId}/children/{id}/restore"} {
		if refused := spec.Paths[path]["post"].Responses["403"].Description; !strings.Contains(refused, "(edit)") {
			t.Errorf("POST %s documents its 403 as %q, want the level it needs", path, refused)
		}
	}
}
