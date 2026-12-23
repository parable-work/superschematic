package generator

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/internal/treetest"
)

// TestPtServersGo runs the scenario of a tree with a trash (#1360) over the
// generated Go servers, on SQLite and on Postgres; the TypeScript ones are
// tsrestgen's TestPtServersTypeScript. It skips Postgres without the
// database, and all of it in -short mode.
func TestPtServersGo(t *testing.T) {
	ptServersEach(t, func(t *testing.T, api treetest.API) {
		outputRoot, ddl := ptServersBuild(t, api, "GO")
		apiDir := APIDir(outputRoot, api.API)
		ptRoutesWrite(t, apiDir, map[string]string{"cmd/ptservers/main.go": treetest.Source(t, api, "go")})
		steps := [][]string{{"mod", "tidy"}, {"build", "-o", "ptservers", "./cmd/ptservers"}}
		if api.SQLite {
			steps = append([][]string{{"mod", "edit", "-require=modernc.org/sqlite@" + sqliteDriverVersion}}, steps...)
		}
		for _, args := range steps {
			ptServersCommand(t, apiDir, []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}, "go", args...)
		}
		treetest.Run(t, api, ddl, func() *exec.Cmd { return exec.Command(filepath.Join(apiDir, "ptservers")) })
	})
}

// TestPtServersRust is TestPtServersGo over the generated Rust servers. It
// skips without cargo.
func TestPtServersRust(t *testing.T) {
	if _, err := exec.LookPath("cargo"); err != nil {
		t.Skip("cargo not found, skipping the generated Rust servers")
	}
	ptServersEach(t, func(t *testing.T, api treetest.API) {
		outputRoot, ddl := ptServersBuild(t, api, APILanguageRust)
		lock, err := os.ReadFile(filepath.Join(testpaths.Local(t).HTTPRuntimeRust, "Cargo.lock"))
		if err != nil {
			t.Fatalf("the HTTP runtime's lockfile: %v", err)
		}
		crateDir := filepath.Join(outputRoot, "server", "ptservers")
		ptRoutesWrite(t, crateDir, map[string]string{
			"Cargo.toml":  fmt.Sprintf(ptServersRustManifest, naming.Default().RustAPICrate(api.API), filepath.ToSlash(APIDir(outputRoot, api.API))),
			"Cargo.lock":  string(lock),
			"src/main.rs": treetest.Source(t, api, "rs"),
		})
		target := os.Getenv("CARGO_TARGET_DIR")
		if target == "" {
			target = filepath.Join(outputRoot, "target")
		}
		ptServersCommand(t, crateDir, []string{"CARGO_TARGET_DIR=" + target}, "cargo", "build", "--quiet")
		// A target directory the caller names is shared: the next build
		// writes the same name.
		binary := filepath.Join(crateDir, "server")
		ptServersCommand(t, crateDir, nil, "cp", filepath.Join(target, "debug", "ptservers"), binary)
		treetest.Run(t, api, ddl, func() *exec.Cmd { return exec.Command(binary) })
	})
}

// ptServersBuildPostgres is batchOpBuild for a database that lists postgres
// alone, as one with a @versioned table does.
func ptServersBuildPostgres(t *testing.T, api treetest.API, language, createSQL string) string {
	t.Helper()
	outputRoot := testpaths.TempDir(t)
	batchOpRun(t, api.DB, api.API, outputRoot, func(_, config *schemaconfig.SchemaConfig) {
		config.Outputs["api"] = map[string]any{"enabled": true, "language": language, "mcp": true}
		config.Outputs["types"] = map[string]any{strings.ToLower(language): map[string]any{"enabled": true}}
		delete(config.Outputs, "sdk")
	})
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, api.DB), "create.sql"), filepath.Join(outputRoot, createSQL))
	return outputRoot
}

// ptServersEach runs run for each of the scenario's APIs.
func ptServersEach(t *testing.T, run func(*testing.T, treetest.API)) {
	if testing.Short() {
		t.Skip("skipping the generated servers of a tree in -short mode")
	}
	for name, api := range map[string]treetest.API{
		"sqlite": treetest.Servers(true), "postgres": treetest.Servers(false), "versioned": treetest.Versioned(),
	} {
		t.Run(name, func(t *testing.T) {
			if !api.SQLite && os.Getenv(treetest.DatabaseEnv) == "" {
				t.Skip("set " + treetest.DatabaseEnv + " to run the generated servers of a tree against Postgres")
			}
			run(t, api)
		})
	}
}

// ptServersBuild builds api in language over its database, and is the
// output root and the database's DDL.
func ptServersBuild(t *testing.T, api treetest.API, language string) (outputRoot, ddl string) {
	t.Helper()
	dialect := "postgres"
	if api.SQLite {
		dialect = "sqlite"
	}
	const created = "ptservers.sql"
	if api.API == treetest.Versioned().API {
		outputRoot = ptServersBuildPostgres(t, api, language, created)
	} else {
		outputRoot = batchOpBuild(t, api.DB, api.API, dialect, language, created)
	}
	text, err := os.ReadFile(filepath.Join(outputRoot, created))
	if err != nil {
		t.Fatal(err)
	}
	return outputRoot, string(text)
}

func ptServersCommand(t *testing.T, dir string, env []string, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
}

// ptServersRustManifest is the server crate's Cargo.toml, given the API
// crate's name and its directory.
const ptServersRustManifest = `[package]
name = "ptservers"
version = "0.0.0"
edition = "2021"
publish = false

[dependencies]
async-trait = "0.1.89"
axum = "0.8.9"
http = "1"
serde_json = "1.0.149"
tokio = { version = "1.52.2", features = ["macros", "net", "rt-multi-thread", "sync", "time"] }
tower = { version = "0.5", features = ["util"] }
tracing-subscriber = "0.3"
api = { package = %q, path = %q }

[workspace]
`
