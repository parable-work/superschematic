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
	ptServersEach(t, ptServersTrees, func(t *testing.T, api treetest.API) {
		ddl, command := ptServersGo(t, api)
		treetest.Run(t, api, ddl, command)
	})
}

// TestPvCoreServersGo runs the scenario of a history a person can use
// (#1360) over the generated Go servers, as TestPtServersGo does a tree's.
func TestPvCoreServersGo(t *testing.T) {
	ptServersEach(t, pvCoreServers, func(t *testing.T, api treetest.API) {
		ddl, command := ptServersGo(t, api)
		treetest.RunRevisions(t, api, ddl, command)
	})
}

// TestLinksServersGo runs the scenario of links beyond a relation over the
// generated Go servers, as TestPtServersGo does a tree's.
func TestLinksServersGo(t *testing.T) {
	ptServersEach(t, linksServers, func(t *testing.T, api treetest.API) {
		ddl, command := ptServersGo(t, api)
		treetest.RunLinks(t, api, ddl, command)
	})
}

// ptServersGo builds api's Go server, and is its database's DDL and the
// command that starts it.
func ptServersGo(t *testing.T, api treetest.API) (string, func() *exec.Cmd) {
	t.Helper()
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
	return ddl, func() *exec.Cmd { return exec.Command(filepath.Join(apiDir, "ptservers")) }
}

// TestPtServersRust is TestPtServersGo over the generated Rust servers. It
// skips without cargo.
func TestPtServersRust(t *testing.T) {
	ptServersEach(t, ptServersTrees, func(t *testing.T, api treetest.API) {
		ddl, command := ptServersRust(t, api)
		treetest.Run(t, api, ddl, command)
	})
}

// TestPvCoreServersRust is TestPvCoreServersGo over the generated Rust
// servers. It skips without cargo.
func TestPvCoreServersRust(t *testing.T) {
	ptServersEach(t, pvCoreServers, func(t *testing.T, api treetest.API) {
		ddl, command := ptServersRust(t, api)
		treetest.RunRevisions(t, api, ddl, command)
	})
}

// TestLinksServersRust is TestLinksServersGo over the generated Rust servers.
// It skips without cargo.
func TestLinksServersRust(t *testing.T) {
	ptServersEach(t, linksServers, func(t *testing.T, api treetest.API) {
		ddl, command := ptServersRust(t, api)
		treetest.RunLinks(t, api, ddl, command)
	})
}

// ptServersRust is ptServersGo of api's Rust server.
func ptServersRust(t *testing.T, api treetest.API) (string, func() *exec.Cmd) {
	t.Helper()
	if _, err := exec.LookPath("cargo"); err != nil {
		t.Skip("cargo not found, skipping the generated Rust servers")
	}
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
	return ddl, func() *exec.Cmd { return exec.Command(binary) }
}

// ptServersBuildPostgres is buildServed for a database that lists postgres
// alone, as one with a @versioned table does.
func ptServersBuildPostgres(t *testing.T, api treetest.API, language, createSQL string) string {
	t.Helper()
	outputRoot := testpaths.TempDir(t)
	runServed(t, outputRoot, api.DB, api.API, func(_, config *schemaconfig.SchemaConfig) {
		config.Outputs["api"] = map[string]any{"enabled": true, "language": language, "mcp": true}
		config.Outputs["types"] = map[string]any{strings.ToLower(language): map[string]any{"enabled": true}}
		delete(config.Outputs, "sdk")
	})
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, api.DB), "create.sql"), filepath.Join(outputRoot, createSQL))
	return outputRoot
}

// The scenarios' APIs, by the name of the test each runs in.
var (
	ptServersTrees = map[string]treetest.API{
		"sqlite": treetest.Servers(true), "postgres": treetest.Servers(false), "versioned": treetest.Versioned(),
	}
	pvCoreServers = map[string]treetest.API{"sqlite": treetest.Revisions(true), "postgres": treetest.Revisions(false)}
	linksServers  = map[string]treetest.API{"sqlite": treetest.Links(true), "postgres": treetest.Links(false)}
)

// ptServersEach runs run for each of a scenario's APIs.
func ptServersEach(t *testing.T, apis map[string]treetest.API, run func(*testing.T, treetest.API)) {
	if testing.Short() {
		t.Skip("skipping the generated servers in -short mode")
	}
	for name, api := range apis {
		t.Run(name, func(t *testing.T) {
			if !api.SQLite && os.Getenv(treetest.DatabaseEnv) == "" {
				t.Skip("set " + treetest.DatabaseEnv + " to run the generated servers against Postgres")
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
		outputRoot = buildServed(t, api.DB, api.API, dialect, language, created)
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
