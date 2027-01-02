package servergen_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/mcptools"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// The embedded fixture (D116): fixture-tracker-api built as a Rust API
// over fixture-tracker-db, whose DB service lists sqlite first, and
// tracker-embedded-stack, whose environment Desktop builds as one binary.
const (
	embeddedStackRoot  = "testdata/tables/embedded/services"
	embeddedStack      = "tracker-embedded-stack"
	embeddedGoldenRoot = "testdata/golden/tables/embedded"
)

var embeddedOrder = []string{rustTablesDB, rustTablesServer, embeddedStack}

// binaryTarget stands in for extensions/embedded, a module of its own the
// core's tests cannot link: a target named as its target is, whose server
// platform's artifact is the environment's binary and whose database
// platform keeps a SQLite file under the binary's data directory.
type binaryTarget struct{}

func (binaryTarget) Name() string { return "binary-target" }

func (binaryTarget) Register(r *registry.Registry) error {
	none := func(registry.PlatformContext) any { return nil }
	origin := func(registry.PlatformContext) any { return "http://127.0.0.1:4170" }
	file := func(service string) string {
		return "databases/" + strings.ReplaceAll(service, "-", "_") + ".sqlite"
	}
	for _, spec := range []registry.PlatformSpec{
		{
			Name: "embedded.process", Kind: ir.DeployableServer, Languages: []string{registry.APILanguageRust},
			Artifact: ir.ArtifactBinary,
			// The binary serves plain HTTP on loopback, as the extension's
			// platform says.
			IdentityConfig: `{"cookie":{"secure":false}}`,
			NameOf:         func(ctx registry.PlatformContext) any { return ctx.Deployable.Name },
			AddressOf:      origin, PublicAddressOf: origin,
			Lower: func(registry.PlatformContext) (registry.Lowered, error) {
				return registry.Lowered{}, nil
			},
		},
		{
			Name: "embedded.sqlite", Kind: ir.DeployableDatabase, Dialects: []string{registry.SQLDialectSQLite},
			NameOf:    func(ctx registry.PlatformContext) any { return ctx.Deployable.Name },
			AddressOf: none,
			Lower: func(ctx registry.PlatformContext) (registry.Lowered, error) {
				var out registry.Lowered
				for _, svc := range ctx.Deployable.Services {
					out.Resources = append(out.Resources, &ir.Resource{
						ID:         ctx.Deployable.Name + ".database." + svc.Name,
						Type:       "embedded:sqlite/database:Database",
						Properties: map[string]any{"service": svc.Name, "file": file(svc.Name)},
					})
				}
				return out, nil
			},
		},
	} {
		spec.Extension, spec.Provider = "binary-target", "embedded"
		if err := r.RegisterPlatform(spec); err != nil {
			return err
		}
	}
	if err := r.RegisterConnector(registry.ConnectorSpec{
		Name: "embedded.process-sqlite", Extension: "binary-target", Edge: ir.EdgeSQL,
		From: "embedded.process", To: "embedded.sqlite",
		Connect: func(ctx registry.ConnectorContext) (registry.Connected, error) {
			return registry.Connected{Value: ir.DatabaseConnection{URL: "sqlite:" + file(ctx.Edge.Service.Name)}}, nil
		},
	}); err != nil {
		return err
	}
	return r.RegisterTarget(registry.TargetSpec{
		Name:      "embedded",
		Extension: "binary-target",
		Platforms: map[ir.DeployableKind]string{
			ir.DeployableServer:   "embedded.process",
			ir.DeployableDatabase: "embedded.sqlite",
		},
		Values: []byte(`{"type":"object","properties":{"port":{"type":"integer"}},"additionalProperties":false}`),
		ResourceTypes: map[string]json.RawMessage{
			"embedded:sqlite/database:Database": json.RawMessage(`{"type":"object"}`),
		},
	})
}

// loadEmbeddedFixture loads the fixture with the core registry and the
// stand-in target.
func loadEmbeddedFixture(t *testing.T) fixture {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), binaryTarget{})
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	for _, name := range embeddedOrder {
		root := tsBehaviorsServicesRoot
		if name == embeddedStack {
			root = embeddedStackRoot
		}
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(root, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		f.schemas[name], f.configs[name] = schema, cfg
	}
	enabled := map[string]any{"enabled": true}
	f.configs[rustTablesDB].Outputs = map[string]any{
		"types": map[string]any{"go": enabled, "rust": enabled},
		"sql":   map[string]any{"dialects": []any{"sqlite", "postgres"}},
	}
	f.configs[rustTablesServer].Outputs = map[string]any{
		"types": map[string]any{"rust": enabled},
		"api":   map[string]any{"enabled": true, "language": "RUST"},
	}
	return f
}

// embeddedFiles are the files of the environment's crate, by their path
// under the output root.
func embeddedFiles(out string) map[string]string {
	dir := servergen.EmbeddedDir(out, embeddedStack, "Desktop")
	files := map[string]string{servergen.RustWorkspaceFile: filepath.Join(out, servergen.RustWorkspaceFile)}
	for _, file := range []string{servergen.RustManifestFile, servergen.RustMainFile, servergen.EmbeddedLibFile, servergen.EmbeddedCarriedSource} {
		files[filepath.Join(servergen.EmbeddedRoot, embeddedStack, "Desktop", filepath.FromSlash(file))] = filepath.Join(dir, filepath.FromSlash(file))
	}
	return files
}

// TestEmbeddedCrateGolden: the stack's build writes the crate of an
// environment that builds as one binary (D116), a library with a short
// main.rs over it and a member of the output root's workspace beside the
// server's crate: the library migrates the database's file with the plans
// the binary carries, opens it for the API and answers a request under
// the API's path through the API's handle; main.rs listens on loopback.
// Each file is laid out as rustfmt lays it out. Regenerate with:
//
//	go test ./internal/generator/servergen -run TestEmbeddedCrateGolden -update
func TestEmbeddedCrateGolden(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadEmbeddedFixture(t)
	paths := rustFakePaths(repoRoot)
	paths.MigrateRust = filepath.Join(repoRoot, "runtime", "migrate", "rust")
	f.build(t, repoRoot, paths, embeddedOrder...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	files := embeddedFiles(out)
	compareGoldens(t, embeddedGoldenRoot, files)

	dir := servergen.EmbeddedDir(out, embeddedStack, "Desktop")
	read := func(file string) string {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(file)))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for file, wants := range map[string][]string{
		servergen.RustManifestFile: {
			`name = "tracker-embedded-stack-desktop"`,
			`superschematic-migrate = { path = "../../../../../runtime/migrate/rust" }`,
			`schemas-fixture-tracker-api-implementation = { path = "../../../impl/fixture-tracker-api" }`,
			`"sqlite"`,
		},
		servergen.EmbeddedLibFile: {
			`pub const FIXTURE_TRACKER_API_PATH: &str = "/api/fixture-tracker-api";`,
			`pub const FIXTURE_TRACKER_DB_FILE: &str = "databases/fixture_tracker_db.sqlite";`,
			`migrate_file(
        &data,
        "fixture-tracker-db",
        FIXTURE_TRACKER_DB_FILE,
    )?;`,
			`"FIXTURE_TRACKER_DB_DATABASE_URL",`,
			`fixture_tracker_api_api::Api::new(`,
			`pub const DEFAULT_PORT: u16 = 4170;`,
		},
		servergen.RustMainFile: {`--every-interface`, `embedded::main(`, `embedded::serve(`},
		servergen.EmbeddedCarriedSource: {
			`pub(crate) const DATABASES: &[CarriedDatabase] = &[];`,
			`pub(crate) const SITE: &[SiteFile] = &[];`,
		},
	} {
		got := read(file)
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Errorf("%s lacks %s", file, want)
			}
		}
	}
	if workspace, err := os.ReadFile(filepath.Join(out, servergen.RustWorkspaceFile)); err != nil {
		t.Fatal(err)
	} else if !strings.Contains(string(workspace), `"embedded/tracker-embedded-stack/Desktop"`) {
		t.Errorf("the workspace does not hold the environment's crate:\n%s", workspace)
	}
	if rustfmt, err := exec.LookPath("rustfmt"); err == nil {
		for _, file := range []string{servergen.EmbeddedLibFile, servergen.RustMainFile} {
			source := filepath.Join(dir, filepath.FromSlash(file))
			if diff, err := exec.Command(rustfmt, "--edition", "2021", "--check", source).CombinedOutput(); err != nil {
				t.Errorf("rustfmt lays out %s otherwise: %v\n%s", source, err, diff)
			}
		}
	}

	// What `stack build` wrote stays through a build of the stack, and an
	// environment that builds a binary no longer leaves no crate.
	carried := filepath.Join(dir, filepath.FromSlash(servergen.EmbeddedCarriedSource))
	if err := os.WriteFile(carried, []byte("// stack build wrote this\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.build(t, repoRoot, paths, embeddedStack)
	if got := read(servergen.EmbeddedCarriedSource); got != "// stack build wrote this\n" {
		t.Errorf("a build of the stack rewrote what the binary carries:\n%s", got)
	}
	if err := servergen.PruneEmbedded(out, embeddedStack, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, servergen.EmbeddedRoot)); !os.IsNotExist(err) {
		t.Errorf("the crates of the environments that build no binary stay: %v", err)
	}
}

// TestEmbeddedCarriedIsWrittenWhole: what `stack build` compiles into a
// binary is each database's plans in order and its adoption, and the
// site's files with their content types and digests, each a file under
// carried/ that src/carried.rs names (D116).
func TestEmbeddedCarriedIsWrittenWhole(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, servergen.EmbeddedCarriedDir, "plans", "gone-db", "0001.json")
	if err := os.MkdirAll(filepath.Dir(stale), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := servergen.WriteEmbeddedCarried(dir, servergen.EmbeddedCarried{
		Stack: "Notes", Environment: "Desktop", Release: true,
		Databases: []servergen.EmbeddedCarriedDatabase{{
			Service:  "notes-db",
			Plans:    [][]byte{[]byte(`{"plan":1}`), []byte(`{"plan":2}`)},
			Adoption: &servergen.EmbeddedCarriedAdoption{Model: []byte(`{"model":0}`), Check: `SELECT "v" = 7 FROM pragma_user_version`},
		}},
		Site: []servergen.EmbeddedCarriedFile{
			{Path: "index.html", ContentType: servergen.SiteContentType("index.html"), Digest: "aa", Content: []byte("<html>")},
			{Path: "assets/app.js", ContentType: servergen.SiteContentType("assets/app.JS"), Digest: "bb", Content: []byte("x")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("a plan an earlier build carried stays: %v", err)
	}
	for file, want := range map[string]string{
		"carried/plans/notes-db/0001.json": `{"plan":1}`,
		"carried/plans/notes-db/0002.json": `{"plan":2}`,
		"carried/adoption/notes-db.json":   `{"model":0}`,
		"carried/site/index.html":          "<html>",
		"carried/site/assets/app.js":       "x",
	} {
		got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(file)))
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", file, got, err, want)
		}
	}
	source, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(servergen.EmbeddedCarriedSource)))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"pub(crate) const RELEASE: bool = true;",
		`include_bytes!(concat!(env!("CARGO_MANIFEST_DIR"), "/carried/plans/notes-db/0002.json")),`,
		`check: "SELECT \"v\" = 7 FROM pragma_user_version",`,
		`content_type: "text/javascript; charset=utf-8",`,
		`etag: "\"bb\"",`,
	} {
		if !strings.Contains(string(source), want) {
			t.Errorf("src/carried.rs lacks %s:\n%s", want, source)
		}
	}
	if strings.Index(string(source), "assets/app.js") > strings.Index(string(source), `path: "index.html"`) {
		t.Errorf("the site's files are not in path order:\n%s", source)
	}
}

// TestEmbeddedCrateBuilds: the crate builds in the output root's
// workspace with the implementation's scaffold and passes clippy.
// The runtime tests hold its listener to loopback (D116).
func TestEmbeddedCrateBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo clippy in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust build")
	}
	repoRoot := testpaths.TempDir(t)
	f := loadEmbeddedFixture(t)
	f.build(t, repoRoot, testpaths.Local(t), embeddedOrder...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	target := rustTargetDir(t)
	for _, args := range [][]string{
		{"clippy", "--workspace", "--all-targets", "--quiet", "--", "-D", "warnings"},
		{"test", "--quiet", "-p", "schemas-tracker-embedded-stack-desktop-embedded"},
	} {
		cmd := exec.Command(cargo, args...)
		cmd.Dir = out
		cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("cargo %s in %s: %v\n%s", strings.Join(args, " "), out, err, output)
		}
	}
}

// embeddedWorkerGoldenRoot holds the crates of binaries with a behavior
// worker in them (D116), a directory per worker.
const embeddedWorkerGoldenRoot = "testdata/golden/embedded-worker"

// embeddedInput is the crate of a binary that holds the worker's API, its
// server and the worker, over the database's SQLite file, as the stack's
// build reads it from an environment that builds as one binary.
func (w rustBehaviorWorkerOnSQLite) embeddedInput(in servergen.RustInput, out string) servergen.EmbeddedInput {
	f := w.fixture
	file := "databases/" + strings.ReplaceAll(f.db, "-", "_") + ".sqlite"
	paths := in.Paths
	paths.MigrateRust = filepath.Join(filepath.Dir(paths.HTTPRuntimeRust), "..", "migrate", "rust")
	return servergen.EmbeddedInput{
		Stack:       in.Stack,
		Environment: "Desktop",
		Dir:         servergen.EmbeddedDir(out, in.Stack, "Desktop"),
		OutputRoot:  out,
		Port:        8080,
		Servers:     []servergen.EmbeddedServerInput{{Name: f.api, APIs: in.APIs}},
		Workers: []servergen.EmbeddedWorkerInput{{
			Name: w.server, API: f.api, Class: w.name, Concurrency: 2, GraceSeconds: 5,
		}},
		Databases:      []servergen.EmbeddedDatabaseInput{{Service: f.db, File: file}},
		Bound:          []servergen.EmbeddedVariable{{Name: f.databaseKey + "_URL", Value: "sqlite:" + file, Server: f.api}},
		Naming:         in.Naming,
		RepositoryRoot: in.RepositoryRoot,
		SDKDirs:        in.SDKDirs,
		Paths:          paths,
	}
}

// TestEmbeddedCrateWithABehaviorWorker: the crate of a binary whose
// environment runs a behavior worker (D116) builds the worker's queues by
// the function the API crate's behaviors module holds, over the file the
// binary opened, and gives its host the worker: its drain, for a host with
// no async runtime, and the loop over it, which main.rs runs beside the
// server and stops within the worker's grace. TicketTimers needs no
// implementation; ProblemWakeUps, whose table's Schedules emits events,
// takes the implementation's Workers, built from Deps of their own. Each
// file is laid out as rustfmt lays it out, and the crate passes clippy
// against the API crate, the database's Rust types and the checkout's
// crates, unless in -short mode or without cargo. Regenerate with:
//
//	go test ./internal/generator/servergen -run TestEmbeddedCrateWithABehaviorWorker -update
func TestEmbeddedCrateWithABehaviorWorker(t *testing.T) {
	for _, w := range rustBehaviorWorkersOnSQLite {
		t.Run(w.name, func(t *testing.T) {
			repoRoot := testpaths.TempDir(t)
			out := filepath.Join(repoRoot, "schemas", "dist")
			paths := rustFakePaths(repoRoot)
			paths.RulesAdapterRust = filepath.Join(repoRoot, "runtime", "engine", "rust", "rules-adapter")
			paths.RulesBehaviorsRust = filepath.Join(repoRoot, "runtime", "engine", "rust", "rules-behaviors")
			crate := w.fixture.onSQLite(t, w.fixture.apiCrate(t, out, paths))
			in := w.embeddedInput(w.fixture.workerInput(t, repoRoot, out, paths, crate, w.name, w.server), out)
			c, err := servergen.PlanEmbedded(in)
			if err != nil {
				t.Fatalf("PlanEmbedded: %v", err)
			}
			if err := servergen.WriteEmbedded(c, in.Dir); err != nil {
				t.Fatal(err)
			}
			files := map[string]string{}
			for _, file := range []string{servergen.RustManifestFile, servergen.RustMainFile, servergen.EmbeddedLibFile} {
				files[filepath.FromSlash(file)] = filepath.Join(in.Dir, filepath.FromSlash(file))
			}
			compareGoldens(t, filepath.Join(embeddedWorkerGoldenRoot, w.server), files)
			read := func(file string) string {
				data, err := os.ReadFile(filepath.Join(in.Dir, filepath.FromSlash(file)))
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			lib, main := read(servergen.EmbeddedLibFile), read(servergen.RustMainFile)
			stem := strings.ReplaceAll(w.fixture.api, "-", "_")
			// The function of the API crate's behaviors module that builds
			// the worker's queues: its class in snake case.
			var snake strings.Builder
			for i, r := range w.name {
				if r >= 'A' && r <= 'Z' {
					if i > 0 {
						snake.WriteByte('_')
					}
					r += 'a' - 'A'
				}
				snake.WriteRune(r)
			}
			worker := snake.String() + "_worker"
			wants := []string{
				"pub fn workers(&self) -> &[Worker] {",
				"pub fn drain(",
				"pub async fn run(&self, shutdown: Shutdown) -> Result<(), Failure> {",
				"use superschematic_http_runtime::worker::{self, DrainOptions, Drained, SqliteWorker, Wake};",
				`Worker::new(`,
				`"` + w.server + `",`,
			}
			if w.emits {
				wants = append(wants,
					stem+"_impl::create_workers("+stem+"_worker_deps)",
					"Arc::clone(&"+stem+"_workers);",
					stem+"_api::behaviors::"+worker+"(",
				)
			} else {
				wants = append(wants, stem+"_api::behaviors::"+worker+"()?;")
			}
			for _, want := range wants {
				if !strings.Contains(lib, want) {
					t.Errorf("lib.rs does not contain %q:\n%s", want, lib)
				}
			}
			if !w.emits && strings.Contains(lib, "create_workers") {
				t.Errorf("lib.rs builds the implementation's workers, which a behavior worker of a table that emits no events has none of:\n%s", lib)
			}
			for _, want := range []string{"let shutdown = Shutdown::new();", "embedded.workers()[index].run(shutdown).await", "shutdown.cancel();"} {
				if !strings.Contains(main, want) {
					t.Errorf("main.rs does not contain %q:\n%s", want, main)
				}
			}
			if rustfmt, err := exec.LookPath("rustfmt"); err == nil {
				for _, file := range []string{servergen.EmbeddedLibFile, servergen.RustMainFile} {
					source := filepath.Join(in.Dir, filepath.FromSlash(file))
					if diff, err := exec.Command(rustfmt, "--edition", "2021", "--check", source).CombinedOutput(); err != nil {
						t.Errorf("rustfmt lays out %s otherwise: %v\n%s", source, err, diff)
					}
				}
			}

			if testing.Short() {
				return
			}
			cargo, err := exec.LookPath("cargo")
			if err != nil {
				t.Log("cargo not available; the crate is not compiled")
				return
			}
			w.checkEmbeddedCompiles(t, cargo)
		})
	}
}

// checkEmbeddedCompiles writes the binary's crate, the API crate it holds
// and the Rust types both read under a repository of their own with this
// checkout's runtimes, with the implementation's scaffold, and lints the
// crate with clippy, warnings denied.
func (w rustBehaviorWorkerOnSQLite) checkEmbeddedCompiles(t *testing.T, cargo string) {
	t.Helper()
	paths := testpaths.Local(t)
	names := naming.Default()
	repoRoot := testpaths.TempDir(t)
	out := filepath.Join(repoRoot, "schemas", "dist")
	crate := w.fixture.onSQLite(t, w.fixture.apiCrate(t, out, paths))
	w.fixture.writeCrates(t, out, paths, crate)
	// The scaffold in the implementation's directory, which the plan
	// reads, and in its mirror, which the crate builds against.
	apiDir := apiDirOf(out, crate)
	for _, dir := range []string{filepath.Join(repoRoot, "services", crate.output.SchemaName, "rust"), servergen.MirrorDir(out, crate.output.SchemaName)} {
		if _, err := rustrestgen.WriteImplementationScaffold(crate.output, dir, apiDir, paths, names); err != nil {
			t.Fatalf("write the implementation's scaffold: %v", err)
		}
	}
	in := w.embeddedInput(w.fixture.workerInput(t, repoRoot, out, paths, crate, w.name, w.server), out)
	c, err := servergen.PlanEmbedded(in)
	if err != nil {
		t.Fatalf("PlanEmbedded: %v", err)
	}
	if err := servergen.WriteEmbedded(c, in.Dir); err != nil {
		t.Fatal(err)
	}
	// The crate is a member of the output root's workspace, which a build
	// writes; here it is a workspace of its own.
	appendManifest(t, in.Dir, "\n[workspace]\n\n"+testpaths.RustPatch(paths, names))
	cargoCommand(t, cargo, in.Dir, rustTargetDir(t), "clippy", "--quiet", "--all-targets", "--", "-D", "warnings")
}

// The identity fixture as one binary (D116): users-db with the sqlite
// dialect listed first, users-api and users-admin in Rust, and
// users-embedded-stack, whose environment Desktop builds as one binary.
const (
	embeddedIdentityStack      = "users-embedded-stack"
	embeddedIdentityGoldenRoot = "testdata/golden/identity/embedded"
)

var embeddedIdentityOrder = []string{"users-db", "users-api", "users-admin", embeddedIdentityStack}

// loadEmbeddedIdentityFixture loads the fixture with the core registry and
// the stand-in target. users-api's job is left out: a binary runs none,
// and the embedded target refuses an environment with one.
func loadEmbeddedIdentityFixture(t *testing.T) fixture {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), binaryTarget{})
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	for _, name := range embeddedIdentityOrder {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(identityRoot, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		f.schemas[name], f.configs[name] = schema, cfg
	}
	f.schemas["users-api"].Jobs = nil
	enabled := map[string]any{"enabled": true}
	f.configs["users-db"].Outputs = map[string]any{
		"types": map[string]any{"go": enabled, "rust": enabled},
		"sql":   map[string]any{"dialects": []any{"sqlite", "postgres"}},
	}
	for _, api := range []string{"users-api", "users-admin"} {
		f.configs[api].Outputs = map[string]any{
			"types": map[string]any{"rust": enabled},
			"api":   map[string]any{"enabled": true, "language": "RUST"},
		}
	}
	return f
}

// TestEmbeddedCrateOverTheUserModelGolden: the crate of a binary whose
// APIs authenticate with the identity runtime (D50, D116) builds one
// identity store on a connection of its own to the database's file, by
// the API crate's `identity::store_on_file`, and each API's identity
// service over it, with the config its identity config field holds, which
// the environment binds to a cookie without Secure and the binary carries.
// Its crate takes the runtime's identity-sqlite feature. Regenerate with:
//
//	go test ./internal/generator/servergen -run TestEmbeddedCrateOverTheUserModelGolden -update
func TestEmbeddedCrateOverTheUserModelGolden(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadEmbeddedIdentityFixture(t)
	paths := rustFakePaths(repoRoot)
	paths.MigrateRust = filepath.Join(repoRoot, "runtime", "migrate", "rust")
	f.build(t, repoRoot, paths, embeddedIdentityOrder...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	dir := servergen.EmbeddedDir(out, embeddedIdentityStack, "Desktop")
	files := map[string]string{}
	for _, file := range []string{servergen.RustManifestFile, servergen.EmbeddedLibFile} {
		files[filepath.FromSlash(file)] = filepath.Join(dir, filepath.FromSlash(file))
	}
	compareGoldens(t, embeddedIdentityGoldenRoot, files)
	read := func(file string) string {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(file)))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	lib := read(servergen.EmbeddedLibFile)
	for _, want := range []string{
		"use superschematic_http_runtime::identity::Store;",
		"IdentityAuthenticator",
		"let users_db_identity_store: Arc<dyn Store> = Arc::new(\n        users_admin_api::identity::store_on_file(&users_db_pool)",
		"users_api_api::identity::service(\n        Arc::clone(&users_db_identity_store),",
		"users_admin_api::identity::service(\n        Arc::clone(&users_db_identity_store),",
		`("USERS_API_IDENTITY", "{\"cookie\":{\"secure\":false}}"),`,
		`("USERS_ADMIN_IDENTITY", "{\"cookie\":{\"secure\":false}}"),`,
	} {
		if !strings.Contains(lib, want) {
			t.Errorf("lib.rs does not contain %q:\n%s", want, lib)
		}
	}
	if manifest := read(servergen.RustManifestFile); !strings.Contains(manifest, `"identity-sqlite"`) || !strings.Contains(manifest, `"identity"`) {
		t.Errorf("the crate does not take the runtime's identity-sqlite feature:\n%s", manifest)
	}
	if rustfmt, err := exec.LookPath("rustfmt"); err == nil {
		source := filepath.Join(dir, filepath.FromSlash(servergen.EmbeddedLibFile))
		if diff, err := exec.Command(rustfmt, "--edition", "2021", "--check", source).CombinedOutput(); err != nil {
			t.Errorf("rustfmt lays out %s otherwise: %v\n%s", source, err, diff)
		}
	}
}

// TestEmbeddedBinaryServesTheUserModel: the binary of the identity fixture
// builds in the output root's workspace, passes clippy, and keeps
// users-db's user model in the runtime's identity store on the file it
// migrates as it starts, from the plan it carries (D116): an end user
// registers through users-api under its path on the binary's origin and
// signs in with a bearer token, a cookie from the site's origin (without
// Secure, guarded against cross-origin writes), and an API key; each
// authenticates the project's route, which the scaffold answers, and me;
// users-admin, under its own path, over the same store, refuses the user a
// permission they do not hold; a second user's login taken is a conflict; a
// signed-out session or revoked API key is refused; per-route @bodyLimit is
// enforced above and below the 2 MiB default; and the user, her session, and
// her API key outlive the binary, which a second start over the data
// directory authenticates again.
//
// The test needs cargo, which it skips without, and runs outside -short.
func TestEmbeddedBinaryServesTheUserModel(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust build")
	}
	paths := testpaths.Local(t)
	repoRoot := testpaths.TempDir(t)
	f := loadEmbeddedIdentityFixture(t)

	// Load a temporary copy of users-db with a table of memos whose writes
	// notify, and of users-api with apiKeys enabled, two @bodyLimit
	// operations (1 MiB and 3 MiB) and a @subscribable list of the memos,
	// without mutating shared golden fixtures.
	usersDB, usersAPI, usersAPIConfig := loadUsersAPIForEmbeddedBinaryTest(t, f.reg)
	usersAPIConfig.Outputs = f.configs["users-api"].Outputs
	f.schemas["users-db"], f.schemas["users-api"], f.configs["users-api"] = usersDB, usersAPI, usersAPIConfig

	f.build(t, repoRoot, paths, embeddedIdentityOrder...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	dir := servergen.EmbeddedDir(out, embeddedIdentityStack, "Desktop")

	// What `stack build` carries: the plan from an empty database to the
	// schema's model on SQLite, which holds the user model's tables, plus a
	// site index served on the same origin.
	outputs, err := registry.ParseOutputs(f.configs["users-db"].Outputs, f.reg)
	if err != nil {
		t.Fatal(err)
	}
	model, err := sqlmigrate.BuildModel(f.schemas["users-db"], generator.SQLOptions(f.configs["users-db"], outputs, nil, naming.Default()), sqlmigrate.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := sqlmigrate.Diff(nil, model, sqlmigrate.Options{})
	if err != nil {
		t.Fatal(err)
	}
	document, err := plan.CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if err := servergen.WriteEmbeddedCarried(dir, servergen.EmbeddedCarried{
		Stack: embeddedIdentityStack, Environment: "Desktop",
		Databases: []servergen.EmbeddedCarriedDatabase{{Service: "users-db", Plans: [][]byte{document}}},
		Site: []servergen.EmbeddedCarriedFile{{
			Path:        "index.html",
			ContentType: servergen.SiteContentType("index.html"),
			Digest:      "site-v1",
			Content:     []byte("<html>embedded</html>"),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	target := rustTargetDir(t)
	cargoCommand(t, cargo, out, target, "clippy", "--workspace", "--all-targets", "--quiet", "--", "-D", "warnings")
	crate := strings.TrimSuffix(naming.Default().RustServerCrate(embeddedIdentityStack, "Desktop"), "-server") + "-embedded"
	cargoCommand(t, cargo, out, target, "build", "--quiet", "-p", crate)
	binary := filepath.Join(target, "debug", servergen.EmbeddedBinary(embeddedIdentityStack, "Desktop"))

	// The process's environment says each API's identity config over the
	// one the binary carries: a password hash a test can afford.
	identityConfig := `{"cookie": {"secure": false}, "password": {"argon2": {"memoryKiB": 64, "iterations": 1, "parallelism": 1}}}`
	env := []string{"USERS_API_IDENTITY=" + identityConfig, "USERS_ADMIN_IDENTITY=" + identityConfig}
	data := filepath.Join(testpaths.TempDir(t), "data")
	port := freePort(t)
	origin := "http://127.0.0.1:" + port
	startBinary := func() (api, admin *started) {
		t.Helper()
		log := &syncBuilder{}
		cmd := exec.Command(binary, "--data", data)
		cmd.Env = append(os.Environ(), append(env, "PORT="+port)...)
		cmd.Stdout, cmd.Stderr = log, log
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if resp, err := http.Get(origin + "/"); err == nil {
				_ = resp.Body.Close()
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s did not serve at %s:\n%s", binary, origin, log.String())
			}
		}
		// Each API is under its own path on the binary's one origin.
		return &started{cmd: cmd, base: origin + "/api/users-api", out: log}, &started{cmd: cmd, base: origin + "/api/users-admin", out: log}
	}

	doRequest := func(method, rawURL string, body io.Reader, headers map[string]string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(method, rawURL, body)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp, string(raw)
	}

	api, admin := startBinary()

	// The carried site is served on the binary's own origin.
	siteResp, siteBody := doRequest(http.MethodGet, origin+"/", nil, nil)
	if siteResp.StatusCode != http.StatusOK || siteBody != "<html>embedded</html>" {
		t.Fatalf("GET / = %d %q, want 200 <html>embedded</html>", siteResp.StatusCode, siteBody)
	}

	// Bearer session authentication and administration permission check.
	api.expect(t, http.MethodGet, "/api/greeting", http.StatusUnauthorized)
	api.send(t, http.MethodPost, "/api/auth/register", `{"login": "ada@example.com", "name": "Ada", "password": "ada's password"}`, http.StatusOK, `"token"`)
	api.send(t, http.MethodPost, "/api/auth/register", `{"login": "ADA@example.com", "name": "Ada too", "password": "another password"}`, http.StatusConflict)
	token := api.login(t, "ada@example.com", "ada's password")
	api.authorized(t, token, http.MethodGet, "/api/greeting", http.StatusNotImplemented, "greet")
	api.authorized(t, token, http.MethodGet, "/api/auth/me", http.StatusOK, `"login":"ada@example.com"`)
	admin.authorized(t, token, http.MethodGet, "/api/auth/admin/users", http.StatusForbidden, `"code":"forbidden"`)

	// A @subscribable read over SSE (#696): the binary hears its SQLite
	// file's commits in the process, so the list's stream sends the list
	// again when a write adds a memo, and its caller is the stream's.
	stream, closeStream := openEventStream(t, api.base+"/api/memos", token)
	if event, data := stream.next(t); event != "data" || !strings.Contains(data, "[]") {
		t.Fatalf("the memos' stream opened with %s %s, want data of an empty list", event, data)
	}
	if resp, body := doRequest(http.MethodPost, api.base+"/api/memos", strings.NewReader(`{"text": "buy milk"}`), map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer " + token,
	}); resp.StatusCode != http.StatusOK || !strings.Contains(body, `"text":"buy milk"`) {
		t.Fatalf("POST /api/memos = %d %s", resp.StatusCode, body)
	}
	if event, data := stream.next(t); event != "data" || !strings.Contains(data, `"text":"buy milk"`) {
		t.Fatalf("the memos' stream sent %s %s after the write, want the list with the new memo", event, data)
	}
	closeStream()
	if resp, body := doRequest(http.MethodGet, api.base+"/api/memos", nil, map[string]string{"Accept": "text/event-stream"}); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a stream with no caller = %d %s, want 401", resp.StatusCode, body)
	}
	api.authorized(t, token, http.MethodPost, "/api/auth/logout", http.StatusOK, `"data":true`)
	api.authorized(t, token, http.MethodGet, "/api/auth/me", http.StatusUnauthorized)

	// Cookie sign-in from the site origin on plain loopback HTTP: sets an
	// HttpOnly non-Secure cookie, authenticates routes, blocks cross-site
	// mutations, and clears on same-origin logout.
	cookieLoginResp, cookieLoginBody := doRequest(
		http.MethodPost,
		api.base+"/api/auth/login",
		strings.NewReader(`{"login": "ada@example.com", "password": "ada's password", "session": "cookie"}`),
		map[string]string{
			"Content-Type":   "application/json",
			"Origin":         origin,
			"Sec-Fetch-Site": "same-origin",
		},
	)
	if cookieLoginResp.StatusCode != http.StatusOK {
		t.Fatalf("cookie login = %d, want 200: %s", cookieLoginResp.StatusCode, cookieLoginBody)
	}
	if strings.Contains(cookieLoginBody, `"token"`) {
		t.Errorf("cookie login exposed a bearer token: %s", cookieLoginBody)
	}
	cookies := cookieLoginResp.Cookies()
	if len(cookies) == 0 || cookies[0].Value == "" {
		t.Fatalf("cookie login returned no session cookie: %v", cookieLoginResp.Header.Values("Set-Cookie"))
	}
	sessionCookie := cookies[0]
	if !sessionCookie.HttpOnly || sessionCookie.Secure {
		t.Errorf("cookie flags = HttpOnly:%v Secure:%v, want HttpOnly:true Secure:false", sessionCookie.HttpOnly, sessionCookie.Secure)
	}
	cookieHeader := sessionCookie.Name + "=" + sessionCookie.Value

	meCookieResp, meCookieBody := doRequest(http.MethodGet, api.base+"/api/auth/me", nil, map[string]string{
		"Cookie": cookieHeader,
	})
	if meCookieResp.StatusCode != http.StatusOK || !strings.Contains(meCookieBody, `"login":"ada@example.com"`) {
		t.Fatalf("cookie GET /api/auth/me = %d %s", meCookieResp.StatusCode, meCookieBody)
	}
	greetCookieResp, greetCookieBody := doRequest(http.MethodGet, api.base+"/api/greeting", nil, map[string]string{
		"Cookie": cookieHeader,
	})
	if greetCookieResp.StatusCode != http.StatusNotImplemented || !strings.Contains(greetCookieBody, "greet") {
		t.Fatalf("cookie GET /api/greeting = %d %s, want 501 greet", greetCookieResp.StatusCode, greetCookieBody)
	}

	// Cross-origin cookie mutation is refused without revoking the session.
	crossResp, crossBody := doRequest(http.MethodPost, api.base+"/api/auth/logout", strings.NewReader("{}"), map[string]string{
		"Content-Type":   "application/json",
		"Cookie":         cookieHeader,
		"Origin":         "https://evil.example",
		"Sec-Fetch-Site": "cross-site",
	})
	if crossResp.StatusCode != http.StatusForbidden || !strings.Contains(crossBody, `"code":"cross_origin"`) {
		t.Fatalf("cross-origin cookie logout = %d %s, want 403 cross_origin", crossResp.StatusCode, crossBody)
	}
	stillAliveResp, _ := doRequest(http.MethodGet, api.base+"/api/auth/me", nil, map[string]string{
		"Cookie": cookieHeader,
	})
	if stillAliveResp.StatusCode != http.StatusOK {
		t.Fatalf("cookie session was revoked by cross-origin request: %d", stillAliveResp.StatusCode)
	}

	// Same-origin logout revokes the cookie session and clears the cookie.
	logoutCookieResp, logoutCookieBody := doRequest(http.MethodPost, api.base+"/api/auth/logout", strings.NewReader("{}"), map[string]string{
		"Content-Type":   "application/json",
		"Cookie":         cookieHeader,
		"Origin":         origin,
		"Sec-Fetch-Site": "same-origin",
	})
	if logoutCookieResp.StatusCode != http.StatusOK || !strings.Contains(logoutCookieBody, `"data":true`) {
		t.Fatalf("same-origin cookie logout = %d %s", logoutCookieResp.StatusCode, logoutCookieBody)
	}
	if cleared := logoutCookieResp.Cookies(); len(cleared) == 0 || cleared[0].MaxAge >= 0 {
		t.Errorf("same-origin cookie logout did not clear cookie: %v", logoutCookieResp.Header.Values("Set-Cookie"))
	}
	afterLogoutResp, _ := doRequest(http.MethodGet, api.base+"/api/auth/me", nil, map[string]string{
		"Cookie": cookieHeader,
	})
	if afterLogoutResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked cookie GET /api/auth/me = %d, want 401", afterLogoutResp.StatusCode)
	}

	// API key authentication: created from a bearer session, accepted on
	// /api/auth/me and /api/greeting, refused on session-only key routes and
	// admin routes without the permission.
	kept := api.login(t, "ada@example.com", "ada's password")
	createKeyResp, createKeyBody := doRequest(http.MethodPost, api.base+"/api/auth/keys", strings.NewReader(`{"name": "desktop-cli"}`), map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer " + kept,
	})
	if createKeyResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/auth/keys = %d %s", createKeyResp.StatusCode, createKeyBody)
	}
	var createdKey struct {
		Data struct {
			ID    string `json:"id"`
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(createKeyBody), &createdKey); err != nil {
		t.Fatalf("unmarshal created key: %v (%s)", err, createKeyBody)
	}
	apiKey, keyID := createdKey.Data.Token, createdKey.Data.ID
	if apiKey == "" || keyID == "" {
		t.Fatalf("created key missing token or id: %s", createKeyBody)
	}
	api.authorized(t, apiKey, http.MethodGet, "/api/auth/me", http.StatusOK, `"login":"ada@example.com"`)
	api.authorized(t, apiKey, http.MethodGet, "/api/greeting", http.StatusNotImplemented, "greet")
	admin.authorized(t, apiKey, http.MethodGet, "/api/auth/admin/users", http.StatusForbidden, `"code":"forbidden"`)
	apiKeyCreateResp, apiKeyCreateBody := doRequest(http.MethodPost, api.base+"/api/auth/keys", strings.NewReader(`{"name": "nested"}`), map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer " + apiKey,
	})
	if apiKeyCreateResp.StatusCode != http.StatusForbidden || !strings.Contains(apiKeyCreateBody, `"code":"forbidden"`) {
		t.Fatalf("API key calling session-only POST /api/auth/keys = %d %s, want 403 forbidden", apiKeyCreateResp.StatusCode, apiKeyCreateBody)
	}

	// Per-route @bodyLimit: 1 MiB route rejects > 1 MiB (both Content-Length
	// and streamed unknown length); 3 MiB route accepts > 2 MiB and rejects
	// > 3 MiB. A Content-Length past the limit is refused before the body is
	// read, and the server then closes the connection with the body unread,
	// so a client still writing it can meet a reset before it reads the 413
	// ("write: broken pipe"). Those requests ask Expect: 100-continue, as
	// curl does for a large body, and the client sends no body unless the
	// server asks for it, which a refusal by Content-Length never does.
	const mib = 1024 * 1024
	overOneMiB := bytes.Repeat([]byte("a"), mib+1)
	smallTooBigResp, smallTooBigBody := doRequest(http.MethodPost, api.base+"/api/small", bytes.NewReader(overOneMiB), map[string]string{
		"Content-Type": "application/json",
		"Expect":       "100-continue",
	})
	if smallTooBigResp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(smallTooBigBody, `"code":"payload_too_large"`) {
		t.Fatalf("POST /api/small (>1 MiB) = %d %s, want 413 payload_too_large", smallTooBigResp.StatusCode, smallTooBigBody)
	}
	// Hide length behind io.NopCloser so http.Client uses chunked encoding and
	// exercises the streaming to_bytes(body, limit) check.
	smallStreamResp, smallStreamBody := doRequest(http.MethodPost, api.base+"/api/small", io.NopCloser(bytes.NewReader(overOneMiB)), map[string]string{
		"Content-Type": "application/json",
	})
	if smallStreamResp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(smallStreamBody, `"code":"payload_too_large"`) {
		t.Fatalf("POST /api/small (streamed >1 MiB) = %d %s, want 413 payload_too_large", smallStreamResp.StatusCode, smallStreamBody)
	}
	api.send(t, http.MethodPost, "/api/small", "{}", http.StatusNotImplemented, "small")

	overTwoMiB := bytes.Repeat([]byte("a"), 2*mib+1)
	largeAcceptedResp, largeAcceptedBody := doRequest(http.MethodPost, api.base+"/api/large", bytes.NewReader(overTwoMiB), map[string]string{
		"Content-Type": "application/json",
	})
	if largeAcceptedResp.StatusCode != http.StatusNotImplemented || !strings.Contains(largeAcceptedBody, "large") {
		t.Fatalf("POST /api/large (2 MiB + 1 on @bodyLimit(3)) = %d %s, want 501 large", largeAcceptedResp.StatusCode, largeAcceptedBody)
	}
	overThreeMiB := bytes.Repeat([]byte("a"), 3*mib+1)
	largeTooBigResp, largeTooBigBody := doRequest(http.MethodPost, api.base+"/api/large", bytes.NewReader(overThreeMiB), map[string]string{
		"Content-Type": "application/json",
		"Expect":       "100-continue",
	})
	if largeTooBigResp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(largeTooBigBody, `"code":"payload_too_large"`) {
		t.Fatalf("POST /api/large (>3 MiB) = %d %s, want 413 payload_too_large", largeTooBigResp.StatusCode, largeTooBigBody)
	}

	api.stop(t)

	// A second start over the data directory serves what the first wrote:
	// the bearer session and the API key both outlive the binary, and
	// revoking the API key refuses it immediately.
	api, _ = startBinary()
	api.authorized(t, kept, http.MethodGet, "/api/auth/me", http.StatusOK, `"login":"ada@example.com"`)
	api.authorized(t, apiKey, http.MethodGet, "/api/auth/me", http.StatusOK, `"login":"ada@example.com"`)
	api.authorized(t, apiKey, http.MethodGet, "/api/greeting", http.StatusNotImplemented, "greet")
	api.authorized(t, token, http.MethodGet, "/api/auth/me", http.StatusUnauthorized)
	api.authorized(t, kept, http.MethodDelete, "/api/auth/keys/"+keyID, http.StatusOK, `"data":true`)
	api.authorized(t, apiKey, http.MethodGet, "/api/auth/me", http.StatusUnauthorized)
	api.stop(t)
}

// loadUsersAPIForEmbeddedBinaryTest copies users-db and users-api into a temp
// directory, adds a table of memos to users-db whose writes notify
// (@notifyChanges), enables apiKeys on Account, adds two @bodyLimit
// operations (1 MiB and 3 MiB) and the memos' table operations, the list
// @subscribable, to users-api, which lists users-db as a dependency, and
// loads both through the schema loader so route expansion and
// verification run in full without modifying shared fixtures.
func loadUsersAPIForEmbeddedBinaryTest(t *testing.T, reg *registry.Registry) (*ir.Schema, *ir.Schema, *schemaconfig.SchemaConfig) {
	t.Helper()
	tmp := t.TempDir()
	for _, svc := range []string{"users-db", "users-api"} {
		srcDir := filepath.Join(identityRoot, svc)
		dstDir := filepath.Join(tmp, svc)
		if err := filepath.Walk(srcDir, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(srcDir, path)
			if err != nil {
				return err
			}
			target := filepath.Join(dstDir, rel)
			if info.IsDir() {
				return os.MkdirAll(target, 0o755)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return os.WriteFile(target, data, 0o644)
		}); err != nil {
			t.Fatalf("copy %s: %v", svc, err)
		}
	}
	schemaPath := filepath.Join(tmp, "users-api", "src", "users.schema.yaml")
	raw, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatal(err)
	}
	updated := strings.Replace(
		string(raw),
		"userSessions: { register: true }",
		"userSessions: { register: true, apiKeys: true }",
		1,
	)
	updated = strings.Replace(
		updated,
		"        restPath: greeting\n",
		"        restPath: greeting\n"+
			"      - name: small\n"+
			"        typeRef: { name: Greeting }\n"+
			"        required: true\n"+
			"        httpMethod: POST\n"+
			"        restPath: small\n"+
			"        middleware: { bodyLimit: 1 }\n"+
			"      - name: large\n"+
			"        typeRef: { name: Greeting }\n"+
			"        required: true\n"+
			"        httpMethod: POST\n"+
			"        restPath: large\n"+
			"        middleware: { bodyLimit: 3 }\n",
		1,
	)
	updated = strings.Replace(
		updated,
		"operationSets:\n",
		`imports:
  - package: "@schemas/users-db"
    types: [Memo]
scalars:
  Identity.UUID:
    name: Identity.UUID
    languagePrimitive: string
`+"operationSets:\n",
		1,
	)
	updated = strings.Replace(updated, "types:\n", `types:
  MemoView:
    name: MemoView
    role: APIView
    source: { target: users-db.Memo }
    fields:
      - name: id
        typeRef: { name: Identity.UUID }
        required: true
      - name: text
        typeRef: { name: string }
        required: true
  MemoInput:
    name: MemoInput
    role: APIInput
    source: { target: users-db.Memo }
    fields:
      - name: text
        typeRef: { name: string }
        required: true
`, 1)
	updated = strings.Replace(updated, "# A job of the API", `  # The memos, a list a caller may subscribe to, and a new memo,
  # whose write wakes the list's streams.
  - name: Memos
    operations:
      - name: listMemos
        typeRef: { name: MemoView, isArray: true }
        required: true
        auth: true
        httpMethod: GET
        restPath: memos
        tableOperation: {}
        page: {}
        subscribable: { minIntervalMs: 0 }
      - name: createMemo
        typeRef: { name: MemoView }
        required: true
        auth: true
        httpMethod: POST
        restPath: memos
        tableOperation: {}
        arguments:
          - name: input
            typeRef: { name: MemoInput }
            required: true
# A job of the API`, 1)
	if err := os.WriteFile(schemaPath, []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
	appendFile := func(path, text string) {
		t.Helper()
		file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if _, err := file.WriteString(text); err != nil {
			t.Fatal(err)
		}
	}
	appendFile(filepath.Join(tmp, "users-api", "schema.config.yaml"), "dependencies:\n  - { name: users-db, kind: DB }\n")
	appendFile(filepath.Join(tmp, "users-db", "src", "users.schema.yaml"), `  # A memo, whose writes wake the subscriptions that read it.
  Memo:
    name: Memo
    role: DBTable
    notifyChanges: {}
    fields:
      - name: id
        typeRef: { name: Identity.UUID }
        required: true
        key: true
        autoGenerated: true
      - name: text
        typeRef: { name: string }
        required: true
`)
	db, _, err := loader.LoadServiceWithConfig(filepath.Join(tmp, "users-db"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load modified users-db: %v", err)
	}
	schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tmp, "users-api"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load modified users-api: %v", err)
	}
	schema.Jobs = nil
	return db, schema, cfg
}

// eventStream reads the events of a Server-Sent Events answer.
type eventStream struct {
	events chan [2]string
}

// openEventStream opens url as an event stream with a bearer token and
// returns its reader and the function that closes it.
func openEventStream(t *testing.T, url, token string) (*eventStream, func()) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("GET %s as an event stream = %d %s %s", url, resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}
	s := &eventStream{events: make(chan [2]string, 16)}
	go func() {
		defer close(s.events)
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 64*1024), 1024*1024)
		var event, data string
		for scanner.Scan() {
			line := scanner.Text()
			switch {
			case line == "":
				if event != "" || data != "" {
					s.events <- [2]string{event, data}
				}
				event, data = "", ""
			case strings.HasPrefix(line, "event:"):
				event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				data += strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			}
		}
	}()
	return s, func() { _ = resp.Body.Close() }
}

// next returns the stream's next event and its data, waiting at most ten
// seconds.
func (s *eventStream) next(t *testing.T) (string, string) {
	t.Helper()
	select {
	case ev, ok := <-s.events:
		if !ok {
			t.Fatal("the event stream ended")
		}
		return ev[0], ev[1]
	case <-time.After(10 * time.Second):
		t.Fatal("no event on the stream within 10s")
	}
	return "", ""
}

// TestEmbeddedCrateWithMemoryStore verifies that an embedded binary wires an
// enabled memory store with InProcessMemoryStore (no memorystore-redis
// feature), backs both RateLimits and MemoryStoreConfirmationStore with it,
// honors MCP_MAX_BODY_BYTES in body_limit, and falls back to
// DisabledMemoryStore without MemoryStoreConfirmationStore when disabled.
func TestEmbeddedCrateWithMemoryStore(t *testing.T) {
	makeInput := func(dir string, disabled []string) servergen.EmbeddedInput {
		paths := rustFakePaths(dir)
		paths.MigrateRust = filepath.Join(dir, "runtime", "migrate", "rust")
		return servergen.EmbeddedInput{
			Stack:                "shop-stack",
			Environment:          "Desktop",
			Dir:                  dir,
			OutputRoot:           dir,
			Port:                 4170,
			DisabledMemoryStores: disabled,
			Paths:                paths,
			Servers: []servergen.EmbeddedServerInput{{
				Name: "Warehouse",
				APIs: []servergen.RustAPIInput{{
					Output: &rustrestgen.APIOutput{
						SchemaName:   "rs-catalog",
						CrateName:    naming.Default().RustAPICrate("rs-catalog"),
						HasEnvConfig: true,
						MCP: &rustrestgen.MCPInfo{
							Endpoint:        &mcptools.Endpoint{Confirming: []string{"get_entry"}},
							ConfirmationKey: "MCP_CONFIRMATION_KEY",
						},
						Deps: &rustrestgen.DepsInfo{
							MemoryStores:   []rustrestgen.DepsMemoryStore{{Service: "rs-cache", Field: "rs_cache"}},
							RateLimitStore: "rs-cache",
						},
					},
					Routes: &apigen.APIOutput{SchemaName: "rs-catalog"},
					Config: &envgen.ConfigOutput{
						SchemaName: "rs-catalog",
						Fields:     []envgen.ConfigField{{Key: "MCP_CONFIRMATION_KEY", Secret: true}},
						Derived: []envgen.DerivedField{
							{Key: "RS_CACHE_MEMORY_STORE", Kind: ir.EdgeMemoryStore, Service: "rs-cache"},
						},
					},
					Implementation: servergen.RustImplementation{
						Crate: "rs-catalog-implementation",
						Lib:   "rs_catalog_implementation",
					},
				}},
			}},
		}
	}

	t.Run("enabled runs InProcessMemoryStore", func(t *testing.T) {
		dir := t.TempDir()
		c, err := servergen.PlanEmbedded(makeInput(dir, nil))
		if err != nil {
			t.Fatalf("PlanEmbedded: %v", err)
		}
		if err := servergen.WriteEmbedded(c, dir); err != nil {
			t.Fatal(err)
		}
		manifestBytes, err := os.ReadFile(filepath.Join(dir, servergen.RustManifestFile))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(manifestBytes), "memorystore-redis") {
			t.Errorf("embedded Cargo.toml should not enable memorystore-redis:\n%s", manifestBytes)
		}
		libBytes, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(servergen.EmbeddedLibFile)))
		if err != nil {
			t.Fatal(err)
		}
		lib := string(libBytes)
		for _, want := range []string{
			"use superschematic_http_runtime::mcp::{EndpointOptions, MemoryStoreConfirmationStore, MCP_MAX_BODY_BYTES, MCP_PATH};",
			"use superschematic_http_runtime::memorystore::{InProcessMemoryStore, MemoryStore};",
			`Arc::new(InProcessMemoryStore::new("rs-cache"));`,
			`rate_limits: RateLimits::with_store("rs-catalog", Arc::clone(&rs_cache_store)),`,
			`.with_confirmation_key(rs_catalog_config.mcp_confirmation_key.as_str())`,
			`.with_confirmation_store(Arc::new(MemoryStoreConfirmationStore::new(`,
			`if subpath == MCP_PATH {`,
			`return MCP_MAX_BODY_BYTES;`,
			`rs_catalog_api::operations::ALL,`,
		} {
			if !strings.Contains(lib, want) {
				t.Errorf("lib.rs missing %q:\n%s", want, lib)
			}
		}
		if strings.Contains(lib, "DisabledMemoryStore") {
			t.Errorf("lib.rs should not mention DisabledMemoryStore when store is enabled:\n%s", lib)
		}
		if rustfmt, err := exec.LookPath("rustfmt"); err == nil {
			for _, file := range []string{servergen.EmbeddedLibFile, servergen.RustMainFile} {
				source := filepath.Join(dir, filepath.FromSlash(file))
				if diff, err := exec.Command(rustfmt, "--edition", "2021", "--check", source).CombinedOutput(); err != nil {
					t.Errorf("rustfmt lays out %s otherwise: %v\n%s", source, err, diff)
				}
			}
		}
	})

	t.Run("disabled uses DisabledMemoryStore without confirmation store", func(t *testing.T) {
		dir := t.TempDir()
		c, err := servergen.PlanEmbedded(makeInput(dir, []string{"rs-cache"}))
		if err != nil {
			t.Fatalf("PlanEmbedded: %v", err)
		}
		if err := servergen.WriteEmbedded(c, dir); err != nil {
			t.Fatal(err)
		}
		libBytes, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(servergen.EmbeddedLibFile)))
		if err != nil {
			t.Fatal(err)
		}
		lib := string(libBytes)
		for _, want := range []string{
			"use superschematic_http_runtime::memorystore::{DisabledMemoryStore, MemoryStore};",
			`Arc::new(DisabledMemoryStore::new("rs-cache"));`,
			`.with_confirmation_key(rs_catalog_config.mcp_confirmation_key.as_str())`,
		} {
			if !strings.Contains(lib, want) {
				t.Errorf("lib.rs missing %q:\n%s", want, lib)
			}
		}
		for _, forbid := range []string{"InProcessMemoryStore", "MemoryStoreConfirmationStore"} {
			if strings.Contains(lib, forbid) {
				t.Errorf("lib.rs should not contain %q when store is disabled:\n%s", forbid, lib)
			}
		}
		if rustfmt, err := exec.LookPath("rustfmt"); err == nil {
			for _, file := range []string{servergen.EmbeddedLibFile, servergen.RustMainFile} {
				source := filepath.Join(dir, filepath.FromSlash(file))
				if diff, err := exec.Command(rustfmt, "--edition", "2021", "--check", source).CombinedOutput(); err != nil {
					t.Errorf("rustfmt lays out %s otherwise: %v\n%s", source, err, diff)
				}
			}
		}
	})
}
