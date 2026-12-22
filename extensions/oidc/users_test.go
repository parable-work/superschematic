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

// TestUsersSetting: users is none unless the table says login, directory is
// refused as not built yet, and link_by_email needs login.
func TestUsersSetting(t *testing.T) {
	cases := []struct {
		name, lines string
		external    bool
		link        bool
		want        string
	}{
		{name: "the default"},
		{name: "none", lines: `users = "none"`},
		{name: "login", lines: `users = "login"`, external: true},
		{name: "login that links by email", lines: "users = \"login\"\nlink_by_email = true", external: true, link: true},
		{name: "link_by_email off", lines: `link_by_email = false`},
		{name: "directory", lines: `users = "directory"`, want: "needs the directory sync, which is not built yet"},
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
	for name, lines := range map[string]string{"none": "", "login": "users = \"login\"\nlink_by_email = true"} {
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
	n, reg, err := usersNaming(t, lines)
	if err != nil {
		t.Fatal(err)
	}
	p := people{naming: n, reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	for _, name := range peopleOrder {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join("testdata", name), loader.WithRegistry(reg), loader.WithNaming(n))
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

// TestUsersLoginRefusesTheGoServer: the Go runtime verifies no OIDC token,
// so an API it would serve does not build.
func TestUsersLoginRefusesTheGoServer(t *testing.T) {
	p := loadPeople(t, `users = "login"`)
	p.configs[peopleAPI].Outputs = map[string]any{
		"types": map[string]any{"go": map[string]any{"enabled": true}},
		"api":   map[string]any{"enabled": true},
	}
	err := p.run(t.TempDir(), testpaths.Local(t), peopleAPI)
	if err == nil || !strings.Contains(err.Error(), "TypeScript or Rust") {
		t.Errorf("the Go server's build = %v, want it refused naming the languages that verify", err)
	}
}

// TestTypeScriptServerSignsUsersIn: a stack's TypeScript server under
// users = "login" type-checks and serves the sign-in (signsUsersIn).
func TestTypeScriptServerSignsUsersIn(t *testing.T) {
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
	p := loadPeople(t, `users = "login"`)
	p.build(t, repoRoot, paths)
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
	signsUsersIn(t, out, func() *exec.Cmd {
		cmd := exec.Command(bun, servergen.TypeScriptMainFile)
		cmd.Dir = dir
		return cmd
	})
}

// TestRustServerSignsUsersIn: the same stack with its API in Rust passes
// clippy and serves the same sign-in.
func TestRustServerSignsUsersIn(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust server")
	}
	p := loadPeople(t, `users = "login"`)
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
	for _, args := range [][]string{
		{"clippy", "--workspace", "--quiet", "--", "-D", "warnings"},
		{"build", "--quiet", "-p", p.naming.RustServerCrate(peopleStack, peopleAPI)},
	} {
		cmd := exec.Command(cargo, args...)
		cmd.Dir = out
		cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("cargo %s: %v\n%s", strings.Join(args, " "), err, output)
		}
	}
	signsUsersIn(t, out, func() *exec.Cmd { return exec.Command(filepath.Join(target, "debug", peopleAPI)) })
}

// signsUsersIn runs a server of the fixture over a SQLite file the build's
// DDL creates and an issuer of the test's. A caller's first token makes
// them a user, whom me answers under their own id; a later one keeps their
// login; a token with no email address makes nobody; the administration
// routes take the token's permissions; and the user an administrator
// disables is refused at their next request.
func signsUsersIn(t *testing.T, out string, server func() *exec.Cmd) {
	sqlite3, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not available; skipping the server over a SQLite file")
	}
	file := filepath.Join(t.TempDir(), "people.sqlite")
	sql := func(statement string) string {
		t.Helper()
		output, err := exec.Command(sqlite3, "-cmd", ".timeout 5000", file, statement).CombinedOutput()
		if err != nil {
			t.Fatalf("sqlite3 %s: %v\n%s", statement, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	sql(".read " + filepath.Join(out, "sql", peopleDB, "sqlite", "create.sql"))

	issuer := newIssuer(t)
	base := serve(t, server(),
		"PEOPLE_DB_DATABASE_URL=sqlite:"+file,
		ir.IdentityConfigField(peopleAPI)+`={"cookie": {"secure": false}}`,
		"OIDC_JWKS_URL="+issuer.jwksURL,
	)
	send := func(token, method, path, body string, status int) string {
		t.Helper()
		req, err := http.NewRequest(method, base+path, strings.NewReader(body))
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
