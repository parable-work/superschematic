package servergen_test

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	publicregistry "github.com/parable-work/superschematic/registry"
)

// The provider caller fixture (#744): relay is a provider package that
// calls the app with its key, its slot's CALLER_KEY; relay-ts-api's config
// names it in slot RELAY and declares RELAY_CALLER_KEY, and its two routes
// need messages.relay, the relay's role, and notes.read, a person's;
// relay-ts-stack serves it.
const (
	providerCallerRoot  = "testdata/provider-caller"
	providerCallerAPI   = "relay-ts-api"
	providerCallerStack = "relay-ts-stack"
)

// providerCallerImplementation is relay-ts-api's implementation: each route
// answers whom it ran as, and its authenticator knows one person, who
// holds notes.read.
const providerCallerImplementation = `import type { AuthenticatorFactory, Constructor } from '@schemas/relay-ts-api-api';

const caller = (ctx: { principal: { subject: string; permissions: readonly string[] } | null }) => ({
  subject: ctx.principal?.subject ?? '',
  permissions: [...(ctx.principal?.permissions ?? [])],
});

export const create: Constructor = () => ({
  relayed: {
    async relay(_input, ctx) {
      return caller(ctx);
    },
    async readNotes(_input, ctx) {
      return caller(ctx);
    },
  },
});

export const authenticate: AuthenticatorFactory = () => async ctx =>
  ctx.bearerToken === 'person-token' ? { subject: 'person-1', permissions: ['notes.read'] } : null;
`

// TestATypeScriptServerTakesAProvidersCallerKey (#744): the generated
// TypeScript server of relay-ts-api wraps the implementation's
// authenticator in its API package's callerAuthenticator, outermost. A
// request bearing RELAY_CALLER_KEY runs as the relay, extension:relay, with
// its role alone: it reaches the relay's route and not a person's. Any
// other token goes on to the implementation's authenticator, and a token
// neither knows is refused. The key is made here, and the server's log
// holds none of it.
func TestATypeScriptServerTakesAProvidersCallerKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping a TypeScript server in -short mode")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths := testpaths.Local(t)
	installTypeScriptRuntime(t, bun, paths)
	repoRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg, err := publicregistry.Assemble(publicregistry.DefaultNaming())
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	for _, name := range []string{providerCallerAPI, providerCallerStack} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(providerCallerRoot, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		f.schemas[name], f.configs[name] = schema, cfg
	}
	f.build(t, repoRoot, paths, providerCallerAPI, providerCallerStack)
	out := filepath.Join(repoRoot, "schemas", "dist")
	providers, err := os.ReadFile(filepath.Join(out, "api", providerCallerAPI, "providers.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(providers), "export function callerAuthenticator(config: EnvConfig, inner: Authenticator): Authenticator") {
		t.Errorf("relay-ts-api's providers.ts has no callerAuthenticator:\n%s", providers)
	}
	dir := servergen.ServerDir(out, providerCallerStack, providerCallerAPI)
	main, err := os.ReadFile(filepath.Join(dir, servergen.TypeScriptMainFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(main), ".callerAuthenticator(") {
		t.Errorf("main.ts does not wrap the implementation's authenticator in callerAuthenticator:\n%s", main)
	}
	impl := naming.Default().TypeScriptImplementationDir(repoRoot, providerCallerAPI)
	if err := os.WriteFile(filepath.Join(impl, "index.ts"), []byte(providerCallerImplementation), 0o644); err != nil {
		t.Fatal(err)
	}
	install := exec.Command(bun, "install")
	install.Dir = out
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, output))
	}
	tsc := filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc")
	for _, pkg := range []string{dir, impl} {
		cmd := exec.Command(tsc, "--noEmit", "-p", "tsconfig.json")
		cmd.Dir = pkg
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("tsc in %s: %v\n%s", pkg, err, output)
		}
	}

	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	key := "caller-" + hex.EncodeToString(raw)
	server := bunServer(t, bun, dir, "RELAY=relay", "RELAY_CALLER_KEY="+key)
	call := func(method, path, token string) (int, string, []string) {
		t.Helper()
		req, err := http.NewRequest(method, server.base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		var answer struct {
			Data struct {
				Subject     string   `json:"subject"`
				Permissions []string `json:"permissions"`
			} `json:"data"`
		}
		_ = json.Unmarshal(body, &answer)
		return resp.StatusCode, answer.Data.Subject, answer.Data.Permissions
	}
	for _, c := range []struct {
		name, method, path, token string
		status                    int
		subject                   string
		permissions               []string
	}{
		{"the relay's key on its route", http.MethodPost, "/api/relayed", key, http.StatusOK, "extension:relay", []string{"messages.relay"}},
		{"the relay's key on a person's route", http.MethodGet, "/api/notes", key, http.StatusForbidden, "", nil},
		{"a person's token on the person's route", http.MethodGet, "/api/notes", "person-token", http.StatusOK, "person-1", []string{"notes.read"}},
		{"a person's token on the relay's route", http.MethodPost, "/api/relayed", "person-token", http.StatusForbidden, "", nil},
		{"a token neither knows", http.MethodPost, "/api/relayed", "forged-key", http.StatusUnauthorized, "", nil},
		{"no token", http.MethodPost, "/api/relayed", "", http.StatusUnauthorized, "", nil},
	} {
		status, subject, permissions := call(c.method, c.path, c.token)
		if status != c.status || subject != c.subject || !slices.Equal(permissions, c.permissions) {
			t.Errorf("%s: %d as %q holding %v, want %d as %q holding %v\n%s", c.name, status, subject, permissions, c.status, c.subject, c.permissions, server.out.String())
		}
	}
	server.stop(t)
	if strings.Contains(server.out.String(), key) {
		t.Error("the server's log holds the relay's key")
	}
}

// TestATypeScriptIdentityServerTakesAProvidersCallerKey (#605, #702, #744):
// a generated TypeScript server whose API uses @userSessions and
// @userAdministration over an authDb wraps identityAuthenticator in
// callerAuthenticator via buildRouter's wrapAuthenticate option. A request
// bearing RELAY_CALLER_KEY authenticates as extension:relay on its
// capability-gated route, is refused 403 on other capability routes, and
// is refused 401 on identity routes (/api/auth/me and /api/auth/admin/users),
// while end users register and sign in normally.
func TestATypeScriptIdentityServerTakesAProvidersCallerKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping a TypeScript identity server in -short mode")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths := testpaths.Local(t)
	installTypeScriptRuntime(t, bun, paths)
	repoRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	servicesDir := filepath.Join(t.TempDir(), "services")
	const (
		apiName   = "users-relay-api"
		stackName = "users-relay-stack"
	)
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(servicesDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.CopyFS(filepath.Join(servicesDir, "users-db"), os.DirFS(filepath.Join(identityRoot, "users-db"))); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"index.ts", "package.json"} {
		data, err := os.ReadFile(filepath.Join(providerCallerRoot, "relay", name))
		if err != nil {
			t.Fatal(err)
		}
		writeFile("relay/"+name, string(data))
	}
	writeFile(apiName+"/schema.config.yaml", fmt.Sprintf(`name: %s
kind: API
authDb: users-db
providers:
  - "../relay"
outputs:
  types:
    typescript: { enabled: true }
  api: { enabled: true, language: TYPESCRIPT }
`, apiName))
	writeFile(apiName+"/src/relay.schema.yaml", fmt.Sprintf(`name: %s
kind: API
types:
  RelayConfig:
    name: RelayConfig
    role: EmbeddedStruct
    envVars: true
    providerSlots: { RELAY: channel }
    fields:
      - name: RELAY
        typeRef: { name: string }
      - name: RELAY_CALLER_KEY
        typeRef: { name: string }
        secret: true
  CallerView:
    name: CallerView
    role: APIView
    fields:
      - name: subject
        typeRef: { name: string }
        required: true
      - name: permissions
        typeRef: { name: string, isArray: true }
        required: true
operationSets:
  - name: Account
    userSessions: { register: true }
    operations: []
  - name: AccountAdmin
    userAdministration: {}
    operations: []
  - name: Relayed
    operations:
      - name: relay
        typeRef: { name: CallerView }
        required: true
        auth: true
        permissions: [messages.relay]
        httpMethod: POST
        restPath: relayed
      - name: readNotes
        typeRef: { name: CallerView }
        required: true
        auth: true
        permissions: [notes.read]
        httpMethod: GET
        restPath: notes
`, apiName))
	writeFile(stackName+"/schema.config.yaml", fmt.Sprintf("name: %s\nkind: Stack\noutputs: {}\n", stackName))
	writeFile(stackName+"/src/stack.schema.yaml", fmt.Sprintf(`kind: Stack
types:
  Relays:
    name: Relays
    role: EmbeddedStruct
    stack:
      deploy:
        - { name: %s, kind: API }
      expose:
        - service: { name: %s, kind: API }
  Local:
    name: Local
    role: EmbeddedStruct
    environment:
      target: local
`, apiName, apiName))

	reg, err := publicregistry.Assemble(publicregistry.DefaultNaming())
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	dbSchema, dbCfg, err := loader.LoadServiceWithConfig(filepath.Join(identityRoot, "users-db"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load users-db: %v", err)
	}
	dbCfg.Outputs = map[string]any{
		"types": map[string]any{"go": map[string]any{"enabled": true}, "typescript": map[string]any{"enabled": true}},
		"sql":   map[string]any{"dialects": []any{"sqlite", "postgres"}},
	}
	f.schemas["users-db"], f.configs["users-db"] = dbSchema, dbCfg
	for _, name := range []string{apiName, stackName} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(servicesDir, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		f.schemas[name], f.configs[name] = schema, cfg
	}
	f.build(t, repoRoot, paths, "users-db", apiName, stackName)

	out := filepath.Join(repoRoot, "schemas", "dist")
	dir := servergen.ServerDir(out, stackName, apiName)
	mainSrc, err := os.ReadFile(filepath.Join(dir, servergen.TypeScriptMainFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"wrapAuthenticate:", ".callerAuthenticator("} {
		if !strings.Contains(string(mainSrc), want) {
			t.Errorf("main.ts missing %q:\n%s", want, mainSrc)
		}
	}

	impl := naming.Default().TypeScriptImplementationDir(repoRoot, apiName)
	const implSrc = `import type { Constructor } from '@schemas/users-relay-api-api';

const caller = (ctx: { principal: { subject: string; permissions: readonly string[] } | null }) => ({
  subject: ctx.principal?.subject ?? '',
  permissions: [...(ctx.principal?.permissions ?? [])],
});

export const create: Constructor = () => ({
  relayed: {
    async relay(_input, ctx) {
      return caller(ctx);
    },
    async readNotes(_input, ctx) {
      return caller(ctx);
    },
  },
});
`
	if err := os.WriteFile(filepath.Join(impl, "index.ts"), []byte(implSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	install := exec.Command(bun, "install")
	install.Dir = out
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, output))
	}
	tsc := filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc")
	for _, pkg := range []string{dir, impl} {
		cmd := exec.Command(tsc, "--noEmit", "-p", "tsconfig.json")
		cmd.Dir = pkg
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("tsc in %s: %v\n%s", pkg, err, output)
		}
	}

	// Create and migrate a local SQLite database file from users-db's DDL.
	dbFile := filepath.Join(t.TempDir(), "users.sqlite")
	ddlFile := filepath.Join(generator.SQLDir(out, "users-db"), "sqlite", "create.sql")
	if _, err := os.Stat(ddlFile); err != nil {
		ddlFile = filepath.Join(generator.SQLDir(out, "users-db"), "create.sql")
	}
	initDB := exec.Command(bun, "-e",
		"import { Database } from 'bun:sqlite'; import { readFileSync } from 'node:fs'; const db = new Database(process.argv[1]); db.exec(readFileSync(process.argv[2], 'utf8')); db.close();",
		dbFile, ddlFile,
	)
	if output, err := initDB.CombinedOutput(); err != nil {
		t.Fatalf("init sqlite db: %v\n%s", err, output)
	}

	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	key := "caller-" + hex.EncodeToString(raw)
	identityCfg := ir.IdentityConfigField(apiName) + `={"cookie":{"secure":false},"password":{"argon2":{"memoryKiB":64,"iterations":1,"parallelism":1}}}`
	server := bunServer(t, bun, dir,
		"USERS_DB_DATABASE_URL=sqlite:"+dbFile,
		identityCfg,
		"RELAY=relay",
		"RELAY_CALLER_KEY="+key,
	)

	// 1. Register an end user via the public /api/auth/register route.
	server.send(t, http.MethodPost, "/api/auth/register", `{"login":"ada@example.com","name":"Ada","password":"ada password"}`, http.StatusOK, `"token"`)
	userToken := server.login(t, "ada@example.com", "ada password")

	call := func(method, path, token string) (int, string, []string, string) {
		t.Helper()
		req, err := http.NewRequest(method, server.base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		var answer struct {
			Code string `json:"code"`
			Data struct {
				Subject     string   `json:"subject"`
				Permissions []string `json:"permissions"`
			} `json:"data"`
		}
		_ = json.Unmarshal(body, &answer)
		return resp.StatusCode, answer.Data.Subject, answer.Data.Permissions, answer.Code
	}

	// 2. Caller key works on capability route, 403 on other capability route,
	// and 401 on identity routes (/api/auth/me and /api/auth/admin/users).
	if status, subject, perms, _ := call(http.MethodPost, "/api/relayed", key); status != http.StatusOK || subject != "extension:relay" || !slices.Equal(perms, []string{"messages.relay"}) {
		t.Errorf("POST /api/relayed with caller key = %d as %q holding %v", status, subject, perms)
	}
	if status, _, _, _ := call(http.MethodGet, "/api/notes", key); status != http.StatusForbidden {
		t.Errorf("GET /api/notes with caller key = %d, want 403", status)
	}
	for _, path := range []string{"/api/auth/me", "/api/auth/admin/users"} {
		if status, _, _, code := call(http.MethodGet, path, key); status != http.StatusUnauthorized || code != "unauthorized" {
			t.Errorf("GET %s with caller key = %d (%q), want 401 unauthorized", path, status, code)
		}
	}

	// 3. User session authenticates on /api/auth/me, gets 403 on admin/relay routes.
	server.authorized(t, userToken, http.MethodGet, "/api/auth/me", http.StatusOK, `"login":"ada@example.com"`)
	server.authorized(t, userToken, http.MethodGet, "/api/auth/admin/users", http.StatusForbidden, `"code":"forbidden"`)
	server.authorized(t, userToken, http.MethodPost, "/api/relayed", http.StatusForbidden, `"code":"forbidden"`)

	// 4. Forged key and missing token are 401.
	for _, token := range []string{"forged-key", ""} {
		if status, _, _, _ := call(http.MethodPost, "/api/relayed", token); status != http.StatusUnauthorized {
			t.Errorf("POST /api/relayed with token %q = %d, want 401", token, status)
		}
	}

	server.stop(t)
	if strings.Contains(server.out.String(), key) {
		t.Error("the server's log holds the relay's key")
	}
}
