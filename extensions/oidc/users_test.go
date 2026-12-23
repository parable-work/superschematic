package oidc_test

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/parable-work/superschematic/extensions/oidc"
	"github.com/parable-work/superschematic/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/goldentest"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

const (
	peopleDB    = "people-db"
	peopleAPI   = "people-api"
	peopleStack = "people-stack"

	testIssuer = "https://issuer.example.com"
	testClient = "people-app"
)

// directoryFixture is the fixture of a project whose issuer's directory
// creates its users, with the same services and a table of teams.
var directoryFixture = filepath.Join("testdata", "directory")

// peopleOrder is the order a build-all builds the fixture in.
var peopleOrder = []string{peopleDB, peopleAPI, peopleStack}

// usersNaming is a project's naming with the extension's table, lines
// added to it.
func usersNaming(t *testing.T, lines string) (registry.Naming, *registry.Registry, error) {
	t.Helper()
	n, err := registry.ParseNaming([]byte(fmt.Sprintf("auth_provider = \"oidc\"\n\n[extension.oidc]\nissuer_url = %q\nclient_id = %q\n%s\n", testIssuer, testClient, lines)), "superschematic.toml")
	if err != nil {
		t.Fatal(err)
	}
	reg, err := generator.Assemble(n, oidc.Extension{})
	return n, reg, err
}

// TestUsersSetting: users is none unless the table says login or directory,
// both of which sign users in, and link_by_email needs one of them.
func TestUsersSetting(t *testing.T) {
	cases := []struct {
		name, lines string
		external    bool
		directory   bool
		link        bool
		want        string
	}{
		{name: "the default"},
		{name: "none", lines: `users = "none"`},
		{name: "login", lines: `users = "login"`, external: true},
		{name: "login that links by email", lines: "users = \"login\"\nlink_by_email = true", external: true, link: true},
		{name: "link_by_email off", lines: `link_by_email = false`},
		{name: "directory", lines: `users = "directory"`, external: true, directory: true},
		{name: "directory that links by email", lines: "users = \"directory\"\nlink_by_email = true", external: true, directory: true, link: true},
		{name: "a value it does not know", lines: `users = "scim"`, want: `users must be "none", "login" or "directory", got "scim"`},
		{name: "link_by_email without users", lines: `link_by_email = true`, want: `needs users = "login"`},
		{name: "link_by_email with none", lines: "users = \"none\"\nlink_by_email = true", want: `needs users = "login"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, reg, err := usersNaming(t, tc.lines)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("Assemble = %v, want an error containing %q", err, tc.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			selected, err := reg.SelectedAuthProvider()
			if err != nil {
				t.Fatal(err)
			}
			provider := selected.(oidc.Provider)
			if reg.ExternalUsers() != tc.external || provider.ExternalUsers() != tc.external || provider.Config.LinkByEmail != tc.link {
				t.Errorf("external users %v, link by email %v; want %v, %v", reg.ExternalUsers(), provider.Config.LinkByEmail, tc.external, tc.link)
			}
			if reg.DirectoryUsers() != tc.directory || provider.DirectoryUsers() != tc.directory {
				t.Errorf("directory users %v, want %v", reg.DirectoryUsers(), tc.directory)
			}
			upstream := &ir.Schema{Name: "db", Kind: ir.SchemaKindDB, Types: map[string]*ir.TypeDef{
				"Person": {Name: "Person", Role: ir.RoleDBTable, User: &ir.UserTrait{Login: "email"}},
			}}
			model, err := provider.Analyze(nil, upstream)
			if err != nil {
				t.Fatal(err)
			}
			if model.Identity != tc.external {
				t.Errorf("Analyze keeps the user model: %v, want %v", model.Identity, tc.external)
			}
		})
	}
}

// TestUsersGolden: the module the provider adds to an API with each
// setting. none's is what the provider wrote before users was a setting.
// Regenerate with:
//
//	go test . -run TestUsersGolden -update
func TestUsersGolden(t *testing.T) {
	for name, lines := range map[string]string{"none": "", "login": "users = \"login\"\nlink_by_email = true", "directory": `users = "directory"`} {
		t.Run(name, func(t *testing.T) {
			n, reg, err := usersNaming(t, lines)
			if err != nil {
				t.Fatal(err)
			}
			provider, err := reg.SelectedAuthProvider()
			if err != nil {
				t.Fatal(err)
			}
			ts, _, err := provider.(registry.TypeScriptAuthProvider).TypeScriptFiles(&registry.APIOutput{Naming: n})
			if err != nil {
				t.Fatal(err)
			}
			rs, _, err := provider.(registry.RustAuthProvider).RustFiles(&registry.APIOutput{Naming: n})
			if err != nil {
				t.Fatal(err)
			}
			for _, file := range append(ts, rs...) {
				goldentest.File(t, filepath.Join("testdata", "golden", name, filepath.Base(file.Path)), file.Content)
			}
		})
	}
}

// people is the loaded fixture of a project whose issuer signs users in.
type people struct {
	naming  registry.Naming
	reg     *registry.Registry
	schemas map[string]*ir.Schema
	configs map[string]*schemaconfig.SchemaConfig
}

func loadPeople(t *testing.T, lines string) people {
	t.Helper()
	return loadPeopleIn(t, "testdata", lines)
}

// loadPeopleIn is loadPeople of the fixture in dir.
func loadPeopleIn(t *testing.T, dir, lines string) people {
	t.Helper()
	n, reg, err := usersNaming(t, lines)
	if err != nil {
		t.Fatal(err)
	}
	p := people{naming: n, reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	for _, name := range peopleOrder {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(dir, name), loader.WithRegistry(reg), loader.WithNaming(n))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		p.schemas[name], p.configs[name] = schema, cfg
	}
	return p
}

// run builds one service into the repository at repoRoot.
func (p people) run(repoRoot string, paths naming.LocalPaths, name string) error {
	_, err := generator.Run(p.schemas[name], p.configs[name], registry.Options{
		OutputRoot:     filepath.Join(repoRoot, "schemas", "dist"),
		Paths:          paths,
		Naming:         p.naming,
		RepositoryRoot: repoRoot,
		Registry:       p.reg,
		LoadDependency: func(name string) (*ir.Schema, error) {
			if schema, ok := p.schemas[name]; ok {
				return schema, nil
			}
			return nil, fmt.Errorf("no fixture %s", name)
		},
		DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
			cfg, ok := p.configs[name]
			return cfg, ok
		},
		LoadDependencyConfig: func(name string) (*schemaconfig.SchemaConfig, error) {
			if cfg, ok := p.configs[name]; ok {
				return cfg, nil
			}
			return nil, fmt.Errorf("no fixture %s", name)
		},
	})
	return err
}

func (p people) build(t *testing.T, repoRoot string, paths naming.LocalPaths) {
	t.Helper()
	for _, name := range peopleOrder {
		if err := p.run(repoRoot, paths, name); err != nil {
			t.Fatalf("build %s: %v", name, err)
		}
	}
}

// TestUsersLoginLoads: with users = "login" the User table's schema has
// UserExternalIdentity, and with none it does not, whose API then takes no
// route set of the user model.
func TestUsersLoginLoads(t *testing.T) {
	p := loadPeople(t, `users = "login"`)
	if td := p.schemas[peopleDB].Types[ir.IdentityExternalIdentityTable]; td == nil || td.Origin != ir.OriginIdentity {
		t.Errorf("%s = %+v, want the user model's table", ir.IdentityExternalIdentityTable, td)
	}
	none := loadPeople(t, "")
	if none.schemas[peopleDB].Types[ir.IdentityExternalIdentityTable] != nil {
		t.Errorf("users = none added %s", ir.IdentityExternalIdentityTable)
	}
	if err := none.run(t.TempDir(), naming.LocalPaths{}, peopleAPI); err == nil {
		t.Error("an API with @userSessions built under users = none")
	}
}

// directoryFixtureDir holds what the identity stores' directory tests run
// against (runtime/http/typescript and runtime/http/rust): the identity
// descriptor and both dialects' DDL of testdata/directory's people-db.
const directoryFixtureDir = "../../runtime/http/testdata/identity/directory"

// TestDirectoryStoreFixtureIsCurrent fails when the checked-in descriptor and
// DDL of a project whose users the issuer's directory creates differ from
// what it builds. Rewrite them with:
//
//	go test . -run TestDirectoryStoreFixtureIsCurrent -update
func TestDirectoryStoreFixtureIsCurrent(t *testing.T) {
	out := t.TempDir()
	p := loadPeopleIn(t, directoryFixture, `users = "directory"`)
	if err := p.run(out, testpaths.Local(t), peopleDB); err != nil {
		t.Fatal(err)
	}
	dist := filepath.Join(out, "schemas", "dist")
	for name, built := range map[string]string{
		"people-db.json":    filepath.Join(dist, "types", "go", peopleDB, "identity", peopleDB+".json"),
		"create.sql":        filepath.Join(dist, "sql", peopleDB, "create.sql"),
		"sqlite/create.sql": filepath.Join(dist, "sql", peopleDB, "sqlite", "create.sql"),
	} {
		data, err := os.ReadFile(built)
		if err != nil {
			t.Fatal(err)
		}
		goldentest.File(t, filepath.Join(directoryFixtureDir, filepath.FromSlash(name)), data)
	}
}

// TestUsersDirectoryLoads: with users = "directory" the loader adds what the
// sync writes, the marks on teams among them, and with login none of it.
func TestUsersDirectoryLoads(t *testing.T) {
	directory := loadPeopleIn(t, directoryFixture, `users = "directory"`)
	if td := directory.schemas[peopleDB].Types[ir.IdentityDirectorySyncTable]; td == nil || td.Origin != ir.OriginIdentity {
		t.Errorf("%s = %+v, want the user model's table", ir.IdentityDirectorySyncTable, td)
	}
	login := loadPeopleIn(t, directoryFixture, `users = "login"`)
	if login.schemas[peopleDB].Types[ir.IdentityDirectorySyncTable] != nil {
		t.Errorf("users = login added %s", ir.IdentityDirectorySyncTable)
	}
}

// TestUsersLoginRefusesTheGoServer: the Go runtime verifies no OIDC token,
// so an API it would serve does not build.
func TestUsersLoginRefusesTheGoServer(t *testing.T) {
	for _, users := range []string{"login", "directory"} {
		p := loadPeople(t, fmt.Sprintf("users = %q", users))
		p.configs[peopleAPI].Outputs = map[string]any{
			"types": map[string]any{"go": map[string]any{"enabled": true}},
			"api":   map[string]any{"enabled": true},
		}
		err := p.run(t.TempDir(), testpaths.Local(t), peopleAPI)
		if err == nil || !strings.Contains(err.Error(), "TypeScript or Rust") {
			t.Errorf("the Go server's build with users = %s = %v, want it refused naming the languages that verify", users, err)
		}
	}
}

// TestTypeScriptServerSignsUsersIn: a stack's TypeScript server under
// users = "login" type-checks and serves the sign-in (signsUsersIn).
func TestTypeScriptServerSignsUsersIn(t *testing.T) {
	out, server, _ := typeScriptServer(t, func() people { return loadPeople(t, `users = "login"`) })
	signsUsersIn(t, out, server)
}

// TestTypeScriptServerSyncsTheDirectory: the same under users =
// "directory", with the SCIM routes (provisionsUsers) and syncDirectory
// over the file the server runs on.
func TestTypeScriptServerSyncsTheDirectory(t *testing.T) {
	out, server, bun := typeScriptServer(t, func() people { return loadPeopleIn(t, directoryFixture, `users = "directory"`) })
	s := provisionsUsers(t, out, server)
	// Beside main.ts, which resolves the generated packages.
	script := filepath.Join(servergen.ServerDir(out, peopleStack, peopleAPI), "sync-directory.ts")
	source := fmt.Sprintf(`import { syncDirectory } from %q;
import { openSqlite } from %q;
const listing = JSON.parse(process.argv[3]!);
console.log(JSON.stringify(await syncDirectory({ db: openSqlite(process.argv[2]!) }, async () => listing)));
`, s.naming.NpmAPIPackage(peopleAPI), s.naming.HTTPRuntimeNpmPackage+"/sqlite")
	if err := os.WriteFile(script, []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	s.syncs(t, func(listing string) *exec.Cmd { return exec.Command(bun, script, s.file, listing) })
}

// typeScriptServer builds the stack's TypeScript server, type-checks it and
// returns the output root, the command that runs it, and bun.
func typeScriptServer(t *testing.T, load func() people) (string, func() *exec.Cmd, string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping the TypeScript server in -short mode")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths := testpaths.Local(t)
	testpaths.BuildHTTPRuntime(t, bun, paths)
	repoRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	load().build(t, repoRoot, paths)
	out := filepath.Join(repoRoot, "schemas", "dist")
	install := exec.Command(bun, "install")
	install.Dir = out
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, output))
	}
	dir := servergen.ServerDir(out, peopleStack, peopleAPI)
	check := exec.Command(filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc"), "--noEmit", "-p", "tsconfig.json")
	check.Dir = dir
	if output, err := check.CombinedOutput(); err != nil {
		t.Fatalf("tsc in %s: %v\n%s", dir, err, output)
	}
	return out, func() *exec.Cmd {
		cmd := exec.Command(bun, servergen.TypeScriptMainFile)
		cmd.Dir = dir
		return cmd
	}, bun
}

// TestRustServerSignsUsersIn: the same stack with its API in Rust passes
// clippy and serves the same sign-in.
func TestRustServerSignsUsersIn(t *testing.T) {
	out, server, _ := rustServer(t, func() people { return loadPeople(t, `users = "login"`) })
	signsUsersIn(t, out, server)
}

// TestRustServerSyncsTheDirectory: the same as the TypeScript server's
// under users = "directory".
func TestRustServerSyncsTheDirectory(t *testing.T) {
	out, server, cargo := rustServer(t, func() people { return loadPeopleIn(t, directoryFixture, `users = "directory"`) })
	s := provisionsUsers(t, out, server)
	// An example of the server's crate, which depends on the API's crate and
	// the runtime.
	examples := filepath.Join(servergen.ServerDir(out, peopleStack, peopleAPI), "examples")
	if err := os.MkdirAll(examples, 0o755); err != nil {
		t.Fatal(err)
	}
	api, runtime := rustIdent(s.naming.RustAPICrate(peopleAPI)), rustIdent(s.naming.HTTPRuntimeRustCrate)
	source := fmt.Sprintf(`use %[1]s::{config, identity, Deps};
use %[2]s::{logging, orm::sqlite};

#[tokio::main]
async fn main() -> Result<(), Box<dyn std::error::Error + Send + Sync>> {
    let listing = std::env::args().nth(1).ok_or("no listing")?;
    let config = config::load_env_config()?;
    let db = sqlite::connect(&config.people_db_database)?;
    let deps = Deps { config, db, span: logging::api_span("sync-directory") };
    let result = identity::sync_directory(&deps, || async { serde_json::from_str(&listing) }).await;
    println!("{}", serde_json::to_string(&result.map_err(|err| err.to_string())?)?);
    Ok(())
}
`, api, runtime)
	if err := os.WriteFile(filepath.Join(examples, "sync-directory.rs"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	s.syncs(t, func(listing string) *exec.Cmd {
		cmd := cargo("run", "--quiet", "-p", s.naming.RustServerCrate(peopleStack, peopleAPI), "--example", "sync-directory", "--", listing)
		cmd.Env = append(cmd.Env, s.env...)
		return cmd
	})
}

func rustIdent(crate string) string { return strings.ReplaceAll(crate, "-", "_") }

// rustServer builds the stack with its API in Rust, holds it to clippy and
// returns the output root, the command that runs its server, and one that
// runs cargo over the output.
func rustServer(t *testing.T, load func() people) (string, func() *exec.Cmd, func(args ...string) *exec.Cmd) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust server")
	}
	p := load()
	p.configs[peopleAPI].Outputs = map[string]any{
		"types": map[string]any{"rust": map[string]any{"enabled": true}},
		"api":   map[string]any{"enabled": true, "language": "RUST"},
	}
	repoRoot := testpaths.TempDir(t)
	p.build(t, repoRoot, testpaths.Local(t))
	out := filepath.Join(repoRoot, "schemas", "dist")
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(t.TempDir(), "target")
	}
	run := func(args ...string) *exec.Cmd {
		cmd := exec.Command(cargo, args...)
		cmd.Dir = out
		cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
		return cmd
	}
	for _, args := range [][]string{
		{"clippy", "--workspace", "--quiet", "--", "-D", "warnings"},
		{"build", "--quiet", "-p", p.naming.RustServerCrate(peopleStack, peopleAPI)},
	} {
		if output, err := run(args...).CombinedOutput(); err != nil {
			t.Fatalf("cargo %s: %v\n%s", strings.Join(args, " "), err, output)
		}
	}
	return out, func() *exec.Cmd { return exec.Command(filepath.Join(target, "debug", peopleAPI)) }, run
}

// peopleServer is a running server of a fixture, over a SQLite file the
// build's DDL created and an issuer of the test's.
type peopleServer struct {
	naming  registry.Naming
	issuer  issuer
	sqlite3 string
	file    string
	env     []string
	base    string
}

// startPeople runs server over a new file with env.
func startPeople(t *testing.T, out string, server func() *exec.Cmd, env ...string) *peopleServer {
	t.Helper()
	sqlite3, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not available; skipping the server over a SQLite file")
	}
	n, _, err := usersNaming(t, "")
	if err != nil {
		t.Fatal(err)
	}
	s := &peopleServer{naming: n, issuer: newIssuer(t), sqlite3: sqlite3, file: filepath.Join(t.TempDir(), "people.sqlite")}
	s.sql(t, ".read "+filepath.Join(out, "sql", peopleDB, "sqlite", "create.sql"))
	s.start(t, server, env...)
	return s
}

// start runs server over the file with env until the test ends.
func (s *peopleServer) start(t *testing.T, server func() *exec.Cmd, env ...string) {
	t.Helper()
	s.env = append([]string{
		"PEOPLE_DB_DATABASE_URL=sqlite:" + s.file,
		ir.IdentityConfigField(peopleAPI) + `={"cookie": {"secure": false}}`,
		"OIDC_JWKS_URL=" + s.issuer.jwksURL,
	}, env...)
	s.base = serve(t, server(), s.env...)
}

func (s *peopleServer) sql(t *testing.T, statement string) string {
	t.Helper()
	output, err := exec.Command(s.sqlite3, "-cmd", ".timeout 5000", s.file, statement).CombinedOutput()
	if err != nil {
		t.Fatalf("sqlite3 %s: %v\n%s", statement, err, output)
	}
	return strings.TrimSpace(string(output))
}

// send makes a request with token as its bearer, holds the answer to
// status and returns its body.
func (s *peopleServer) send(t *testing.T, token, method, path, body string, status int) string {
	t.Helper()
	req, err := http.NewRequest(method, s.base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != status {
		t.Fatalf("%s %s = %d, want %d: %s", method, path, resp.StatusCode, status, answer)
	}
	return string(answer)
}

// scimSecret is the secret of the servers' SCIM routes.
const scimSecret = "scim-secret-of-at-least-32-characters"

// provisionsUsers runs a server of the directory fixture: a person's token
// is refused until SCIM adds them, whose sign-in is then the row SCIM made;
// one SCIM deactivates is refused; the SCIM secret opens the SCIM routes
// alone, which are not there without it; and a team the directory keeps is
// refused to the app's own operations, which may put it in a team of theirs.
func provisionsUsers(t *testing.T, out string, server func() *exec.Cmd) *peopleServer {
	t.Helper()
	s := startPeople(t, out, server, "OIDC_SCIM_SECRET="+scimSecret)
	send := func(token, method, path, body string, status int) string {
		t.Helper()
		return s.send(t, token, method, path, body, status)
	}
	scim := func(method, path, body string, status int) (id string) {
		t.Helper()
		answer := send(scimSecret, method, "/scim/v2"+path, body, status)
		var resource struct{ ID string }
		if answer != "" {
			if err := json.Unmarshal([]byte(answer), &resource); err != nil {
				t.Fatalf("%s %s answered %s: %v", method, path, answer, err)
			}
		}
		return resource.ID
	}
	ada := s.issuer.token(t, map[string]any{"sub": "sub-ada", "email": "other@example.com", "name": "Other", "permissions": []string{"teams.write"}})

	send(ada, http.MethodGet, "/api/auth/me", "", http.StatusForbidden)
	if n := s.sql(t, "SELECT COUNT(*) FROM person"); n != "0" {
		t.Fatalf("a refused sign-in left %s users", n)
	}
	id := scim(http.MethodPost, "/Users", `{"userName": "ada@example.com", "externalId": "sub-ada", "displayName": "Ada Lovelace"}`, http.StatusCreated)
	me := send(ada, http.MethodGet, "/api/auth/me", "", http.StatusOK)
	for _, want := range []string{id, "ada@example.com", "Ada Lovelace"} {
		if !strings.Contains(me, want) {
			t.Errorf("me = %s, want the user SCIM made, with %q", me, want)
		}
	}

	send("", http.MethodGet, "/scim/v2/Users", "", http.StatusUnauthorized)
	send(ada, http.MethodGet, "/scim/v2/Users", "", http.StatusUnauthorized)
	send(scimSecret, http.MethodGet, "/api/auth/me", "", http.StatusUnauthorized)
	send(scimSecret, http.MethodGet, "/api/teams", "", http.StatusUnauthorized)

	kept := scim(http.MethodPost, "/Groups", `{"displayName": "Engineering", "externalId": "g-1", "members": [{"value": "`+id+`"}]}`, http.StatusCreated)
	var own struct{ Data struct{ ID string } }
	if err := json.Unmarshal([]byte(send(ada, http.MethodPost, "/api/teams", `{"name": "Mine"}`, http.StatusOK)), &own); err != nil {
		t.Fatal(err)
	}
	send(ada, http.MethodPatch, "/api/teams/"+kept, `{"name": "Theirs"}`, http.StatusConflict)
	send(ada, http.MethodDelete, "/api/teams/"+kept, "", http.StatusConflict)
	send(ada, http.MethodPost, "/api/teams/"+kept+"/members", `{"member": "`+id+`"}`, http.StatusConflict)
	send(ada, http.MethodPost, "/api/teams/"+own.Data.ID+"/members", `{"member": "`+kept+`"}`, http.StatusOK)
	send(ada, http.MethodPatch, "/api/teams/"+own.Data.ID, `{"name": "Still mine"}`, http.StatusOK)
	scim(http.MethodGet, "/Groups/"+own.Data.ID, "", http.StatusNotFound)

	scim(http.MethodPatch, "/Users/"+id, `{"Operations": [{"op": "Replace", "path": "active", "value": "False"}]}`, http.StatusOK)
	send(ada, http.MethodGet, "/api/auth/me", "", http.StatusForbidden)
	scim(http.MethodPatch, "/Users/"+id, `{"Operations": [{"op": "replace", "value": {"active": true}}]}`, http.StatusOK)
	send(ada, http.MethodGet, "/api/auth/me", "", http.StatusOK)
	scim(http.MethodDelete, "/Users/"+id, "", http.StatusNoContent)
	send(ada, http.MethodGet, "/api/auth/me", "", http.StatusForbidden)
	if left := s.sql(t, "SELECT email FROM person"); left != "ada@example.com" {
		t.Errorf("the deleted user's row is %q, want it kept", left)
	}

	s.start(t, server)
	send(scimSecret, http.MethodGet, "/scim/v2/Users", "", http.StatusNotFound)
	return s
}

// syncs runs the generated syncDirectory over the file of a server
// provisionsUsers left: the person the listing names is back and signs in,
// and a listing of nobody fails and leaves them.
func (s *peopleServer) syncs(t *testing.T, command func(listing string) *exec.Cmd) {
	t.Helper()
	output, err := command(`{"users": [{"subject": "sub-ada", "login": "ada@example.com", "name": "Ada King"}], "groups": [{"externalId": "g-1", "name": "Engineering", "users": ["sub-ada"]}], "complete": true}`).CombinedOutput()
	if err != nil {
		t.Fatalf("syncDirectory: %v\n%s", err, output)
	}
	ada := s.issuer.token(t, map[string]any{"sub": "sub-ada"})
	if me := s.send(t, ada, http.MethodGet, "/api/auth/me", "", http.StatusOK); !strings.Contains(me, "Ada King") {
		t.Errorf("me = %s, want the name syncDirectory read", me)
	}
	if n := s.sql(t, "SELECT COUNT(*) FROM team_member WHERE directory_synced_at IS NOT NULL"); n != "1" {
		t.Errorf("syncDirectory left %s members of the directory's team, want 1", n)
	}
	output, err = command(`{"users": [], "groups": [], "complete": true}`).CombinedOutput()
	if err == nil || !strings.Contains(string(output), "wrote nothing") {
		t.Errorf("syncDirectory of a listing of nobody = %v, want it refused:\n%s", err, output)
	}
	s.send(t, ada, http.MethodGet, "/api/auth/me", "", http.StatusOK)
}

// signsUsersIn runs a server of the fixture over a SQLite file the build's
// DDL creates and an issuer of the test's. A caller's first token makes
// them a user, whom me answers under their own id; a later one keeps their
// login; a token with no email address makes nobody; the administration
// routes take the token's permissions; and the user an administrator
// disables is refused at their next request.
func signsUsersIn(t *testing.T, out string, server func() *exec.Cmd) {
	s := startPeople(t, out, server)
	issuer := s.issuer
	sql := func(statement string) string {
		t.Helper()
		return s.sql(t, statement)
	}
	send := func(token, method, path, body string, status int) string {
		t.Helper()
		return s.send(t, token, method, path, body, status)
	}
	ada := func(claims map[string]any) string {
		all := map[string]any{"sub": "sub-ada", "email": "ada@example.com", "name": "Ada"}
		maps.Copy(all, claims)
		return issuer.token(t, all)
	}

	send("", http.MethodGet, "/api/auth/me", "", http.StatusUnauthorized)
	send(issuer.token(t, map[string]any{"sub": "sub-none"}), http.MethodGet, "/api/auth/me", "", http.StatusForbidden)
	if n := sql("SELECT COUNT(*) FROM person"); n != "0" {
		t.Fatalf("a refused sign-in left %s users", n)
	}

	type caller struct {
		User        struct{ ID, Login, Name string }
		Permissions []string
	}
	me := func(token string) caller {
		t.Helper()
		var answer struct{ Data caller }
		if err := json.Unmarshal([]byte(send(token, http.MethodGet, "/api/auth/me", "", http.StatusOK)), &answer); err != nil {
			t.Fatal(err)
		}
		return answer.Data
	}
	first := me(ada(nil))
	id := first.User.ID
	if id == "" || id == "sub-ada" || first.User.Login != "ada@example.com" || first.User.Name != "Ada" {
		t.Errorf("me = %+v, want the user the sign-in made, under their own id", first)
	}
	if got := sql("SELECT p.email || ' ' || x.issuer || ' ' || x.subject FROM user_external_identity x JOIN person p ON p.id = x.user_id"); got != "ada@example.com "+testIssuer+" sub-ada" {
		t.Errorf("the external identity is %q", got)
	}
	if later := me(ada(map[string]any{"email": "ada@new.example.com"})); later.User.ID != id || later.User.Login != "ada@new.example.com" {
		t.Errorf("me = %+v, want the user %s with the new address", later, id)
	}
	if n := sql("SELECT COUNT(*) FROM person"); n != "1" {
		t.Errorf("a changed address left %s users, want ada alone", n)
	}
	send(ada(map[string]any{"email": "ada@new.example.com"}), http.MethodGet, "/api/greeting", "", http.StatusNotImplemented)

	users := "/api/auth/admin/users"
	send(ada(map[string]any{"email": "ada@new.example.com"}), http.MethodGet, users, "", http.StatusForbidden)
	admin := issuer.token(t, map[string]any{
		"sub": "sub-grace", "email": "grace@example.com", "name": "Grace",
		"permissions": []string{"identity.users.read", "identity.users.write", "identity.users.manage"},
	})
	if listed := send(admin, http.MethodGet, users, "", http.StatusOK); !strings.Contains(listed, id) {
		t.Errorf("the users are %s, want %s among them", listed, id)
	}
	send(admin, http.MethodPost, users+"/"+id+"/disable", "", http.StatusOK)
	send(ada(map[string]any{"email": "ada@new.example.com"}), http.MethodGet, "/api/auth/me", "", http.StatusForbidden)
	if caller := me(admin); !slices.Contains(caller.Permissions, "identity.users.read") {
		t.Errorf("me = %+v, want the permissions of the token", caller)
	}
}

// issuer signs access tokens with a key it serves.
type issuer struct {
	key     *ecdsa.PrivateKey
	jwksURL string
}

func newIssuer(t *testing.T) issuer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	coordinate := func(b interface{ FillBytes([]byte) []byte }) string {
		return base64.RawURLEncoding.EncodeToString(b.FillBytes(make([]byte, 32)))
	}
	jwks, err := json.Marshal(map[string]any{"keys": []map[string]any{{
		"kty": "EC", "crv": "P-256", "alg": "ES256", "use": "sig", "kid": "test",
		"x": coordinate(key.X), "y": coordinate(key.Y),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(jwks)
	}))
	t.Cleanup(server.Close)
	return issuer{key: key, jwksURL: server.URL + "/jwks"}
}

// token is an access token (RFC 9068) of the issuer's with claims.
func (i issuer) token(t *testing.T, claims map[string]any) string {
	t.Helper()
	now := time.Now().Unix()
	all := map[string]any{"iss": testIssuer, "aud": testClient, "iat": now, "exp": now + 600}
	maps.Copy(all, claims)
	part := func(v any) string {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(data)
	}
	signed := part(map[string]string{"alg": "ES256", "typ": "at+jwt", "kid": "test"}) + "." + part(all)
	digest := sha256.Sum256([]byte(signed))
	r, s, err := ecdsa.Sign(rand.Reader, i.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	signature := append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...)
	return signed + "." + base64.RawURLEncoding.EncodeToString(signature)
}

// output is what a server wrote, which a failure reads while it runs.
type output struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

// serve runs a server with env on a port of its own until the test ends,
// and returns its address once it answers /healthz.
func serve(t *testing.T, cmd *exec.Cmd, env ...string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	listener.Close()
	out := &output{}
	cmd.Env = append(os.Environ(), append(env, "PORT="+port)...)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("the server wrote:\n%s", out.String())
		}
	})
	base := "http://127.0.0.1:" + port
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		resp, err := http.Get(base + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return base
			}
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatalf("the server did not answer /healthz: %v\n%s", err, out.String())
		}
	}
}
