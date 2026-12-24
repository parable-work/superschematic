package servergen_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// moderationFixture is a stack that serves an API with
// @moderationOperations (#931) from its default server on the local target,
// in the language a test builds it in.
type moderationFixture struct{ database, api, stack string }

var (
	// moderatedForum is fixture-moderation-api, whose implementation signs
	// its callers in: they report posts and topics, and moderators act on
	// them.
	moderatedForum = moderationFixture{"fixture-moderation-db", "fixture-moderation-api", "moderation-stack"}
	// moderatedGuild is fixture-guild-api, whose callers are the users of its
	// database's user model (D50), and whose notices hold their author as a
	// relation.
	moderatedGuild = moderationFixture{"fixture-guild-db", "fixture-guild-api", "guild-stack"}
)

// moderationPeer is the author the forum's implementation says moderates.
const moderationPeer = "0190a1b2-0000-7000-8000-0000000000d1"

const moderationStackRoot = "testdata/moderation/services"

// order is the order a build-all builds the fixture in.
func (m moderationFixture) order() []string { return []string{m.database, m.api, m.stack} }

// load loads the fixture with the core registry and stacktest's fake target, the API generated in language, as outputs.api names it, and its
// database's DB service listing dialects in order.
func (m moderationFixture) load(t *testing.T, language string, dialects ...any) fixture {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), &stacktest.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	for _, name := range m.order() {
		root := tsBehaviorsServicesRoot
		if name == m.stack {
			root = moderationStackRoot
		}
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(root, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		f.schemas[name], f.configs[name] = schema, cfg
	}
	enabled := map[string]any{"enabled": true}
	types := map[string]any{"go": enabled}
	switch language {
	case "TYPESCRIPT":
		types["typescript"] = enabled
	case "RUST":
		types["rust"] = enabled
	}
	f.configs[m.database].Outputs = map[string]any{
		"types": types,
		"sql":   map[string]any{"dialects": dialects},
	}
	f.configs[m.api].Outputs = map[string]any{
		"types": types,
		"api":   map[string]any{"enabled": true, "language": language},
	}
	// A public Go API's implementation brings its own end-user
	// authentication; the other languages' always do.
	f.configs[m.api].Public = true
	return f
}

// moderationImplementation replaces, in the scaffolded implementation file,
// the parts of its authentication by the test's, which reads a caller from
// its bearer token: its subject and the permissions it holds, each after a
// tilde. Each old must be in the scaffold.
func moderationImplementation(t *testing.T, file string, edits ...string) {
	t.Helper()
	scaffold, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	text := string(scaffold)
	for i := 0; i < len(edits); i += 2 {
		if !strings.Contains(text, edits[i]) {
			t.Fatalf("the scaffold %s has no %q:\n%s", file, edits[i], text)
		}
		text = strings.Replace(text, edits[i], edits[i+1], 1)
	}
	if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// goServer builds the fixture's Go server under repoRoot and
// returns its binary and its directory.
func (m moderationFixture) goServer(t *testing.T, repoRoot string, dialects ...any) (binary, dir string) {
	t.Helper()
	f := m.load(t, "GO", dialects...)
	f.build(t, repoRoot, testpaths.Local(t), m.order()...)
	if m == moderatedForum {
		moderationImplementation(t, filepath.Join(naming.Default().GoImplementationDir(repoRoot, m.api), "implementation.go"),
			"\t\"net/http\"\n", "\t\"net/http\"\n\t\"strings\"\n",
			"\ttypes \"example.com/schemas/types/go/fixture-moderation-api\"\n",
			"\ttypes \"example.com/schemas/types/go/fixture-moderation-api\"\n\t\"github.com/parable-work/superschematic/runtime/http/go/session\"\n\t\"github.com/parable-work/superschematic/runtime/schema/go/access\"\n",
			"return api.Implementations{}, nil", `return api.Implementations{Moderation: api.ModerationOptions{
		PermissionsOf: func(_ context.Context, principalID, _ string) ([]string, error) {
			if principalID == "`+moderationPeer+`" {
				return []string{"moderation.act"}, nil
			}
			return nil, nil
		},
	}}, nil`,
			"\t\t\tapi.RespondError(w, r, http.StatusUnauthorized, \"Authentication required\")\n", `			token, sent := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !sent {
				api.RespondError(w, r, http.StatusUnauthorized, "Authentication required")
				return
			}
			held := strings.Split(token, "~")
			ctx := session.ContextWithCaller(r.Context(), session.Caller{Subject: held[0], Kind: access.KindUser})
			ctx = session.ContextWithRoles(ctx, []session.Role{{Name: "test", Permissions: held[1:]}})
			next.ServeHTTP(w, r.WithContext(ctx))
`)
	}
	dir = servergen.ServerDir(filepath.Join(repoRoot, "schemas", "dist"), m.stack, m.api)
	goCommand(t, dir, "mod", "tidy")
	goCommand(t, dir, "vet", ".")
	binary = filepath.Join(t.TempDir(), "moderation-server")
	goCommand(t, dir, "build", "-o", binary, ".")
	return binary, dir
}

// typeScriptServer builds the fixture's TypeScript server under
// repoRoot, type-checks it and its implementation, and returns its
// directory.
func (m moderationFixture) typeScriptServer(t *testing.T, bun, repoRoot string, dialects ...any) string {
	t.Helper()
	paths := testpaths.Local(t)
	installTypeScriptRuntime(t, bun, paths)
	testpaths.BuildRulesPackage(t, bun, paths)
	f := m.load(t, "TYPESCRIPT", dialects...)
	f.build(t, repoRoot, paths, m.order()...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	install := exec.Command(bun, "install")
	install.Dir = out
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, output))
	}
	impl := naming.Default().TypeScriptImplementationDir(repoRoot, m.api)
	if m == moderatedForum {
		moderationImplementation(t, filepath.Join(impl, tsrestgen.ImplementationFile),
			"= () => async () => null;", `= () => async ctx => {
  if (ctx.bearerToken === undefined) return null;
  const [subject = '', ...permissions] = ctx.bearerToken.split('~');
  return { subject, permissions };
};

export const moderationOptions = () => ({
  permissionsOf: async (principalId: string) => (principalId === '`+moderationPeer+`' ? ['moderation.act'] : []),
});`)
	}
	dir := servergen.ServerDir(out, m.stack, m.api)
	tsc := filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc")
	for _, checked := range []string{impl, dir} {
		cmd := exec.Command(tsc, "--noEmit", "-p", "tsconfig.json")
		cmd.Dir = checked
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("tsc in %s: %v\n%s", checked, err, output)
		}
	}
	return dir
}

// sqlite creates the SQLite file of the fixture's database under repoRoot,
// and returns the variable that names it to the server, and what runs a
// statement on it.
func (m moderationFixture) sqlite(t *testing.T, bun, repoRoot string) (env string, sql func(string) string) {
	t.Helper()
	ddl, err := os.ReadFile(filepath.Join(generator.SQLDir(filepath.Join(repoRoot, "schemas", "dist"), m.database), generator.SQLiteSubdir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "moderated.sqlite")
	sql = liteSQL(t, bun, file)
	sql(string(ddl))
	return m.databaseEnv() + "=sqlite:" + filepath.ToSlash(file), sql
}

// databaseEnv is the variable that names the fixture's database to its
// server.
func (m moderationFixture) databaseEnv() string {
	return strings.ToUpper(strings.ReplaceAll(m.database, "-", "_")) + "_DATABASE_URL"
}

// moderationPostgres is the Postgres the tests may create a schema in, or a
// skip.
func moderationPostgres(t *testing.T) string {
	t.Helper()
	for _, name := range []string{identityDatabaseEnv, "SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL"} {
		if url := os.Getenv(name); url != "" {
			return url
		}
	}
	t.Skipf("set %s to run a server against Postgres", identityDatabaseEnv)
	return ""
}

// moderationBun is the bun that runs the TypeScript server, and creates the
// SQLite files.
func moderationBun(t *testing.T) string {
	t.Helper()
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	return bun
}

// moderates checks what the server s serves, whose SQLite file sql runs a
// statement on.
func (m moderationFixture) moderates(t *testing.T, s *started, sql func(string) string) {
	t.Helper()
	if m == moderatedForum {
		forumModerates(t, s)
		return
	}
	guildModerates(t, s, sql)
}

// TestGoServerModerates builds the Go server of an API with
// @moderationOperations (#931) and moderates over HTTP, on a SQLite file and
// on Postgres.
func TestGoServerModerates(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	for name, m := range map[string]moderationFixture{"sqlite": moderatedForum, "user model": moderatedGuild} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repoRoot := testpaths.TempDir(t)
			binary, _ := m.goServer(t, repoRoot, "sqlite", "postgres")
			database, sql := m.sqlite(t, moderationBun(t), repoRoot)
			m.moderates(t, start(t, binary, database, m.identityEnv()), sql)
		})
	}
	t.Run("postgres", func(t *testing.T) {
		postgres := moderationPostgres(t)
		t.Parallel()
		m, repoRoot := moderatedForum, testpaths.TempDir(t)
		binary, dir := m.goServer(t, repoRoot, "postgres")
		createSQL := filepath.Join(generator.SQLDir(filepath.Join(repoRoot, "schemas", "dist"), m.database), "create.sql")
		forumModerates(t, start(t, binary, m.databaseEnv()+"="+identitySchema(t, dir, postgres, createSQL)))
	})
}

// TestTypeScriptServerModerates is TestGoServerModerates for the TypeScript
// server, which Bun runs.
func TestTypeScriptServerModerates(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	for name, m := range map[string]moderationFixture{"sqlite": moderatedForum, "user model": moderatedGuild} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bun, repoRoot := moderationBun(t), testpaths.TempDir(t)
			dir := m.typeScriptServer(t, bun, repoRoot, "sqlite", "postgres")
			database, sql := m.sqlite(t, bun, repoRoot)
			m.moderates(t, bunServer(t, bun, dir, database, m.identityEnv()), sql)
		})
	}
	t.Run("postgres", func(t *testing.T) {
		postgres := moderationPostgres(t)
		t.Parallel()
		m, bun, repoRoot := moderatedForum, moderationBun(t), testpaths.TempDir(t)
		dir := m.typeScriptServer(t, bun, repoRoot, "postgres")
		createSQL := filepath.Join(generator.SQLDir(filepath.Join(repoRoot, "schemas", "dist"), m.database), "create.sql")
		forumModerates(t, bunServer(t, bun, dir, m.databaseEnv()+"="+identitySchemaTS(t, bun, dir, postgres, createSQL)))
	})
}

// TestRustServerModerates is TestGoServerModerates for the Rust server.
func TestRustServerModerates(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust build")
	}
	for name, m := range map[string]moderationFixture{"sqlite": moderatedForum, "user model": moderatedGuild} {
		t.Run(name, func(t *testing.T) {
			repoRoot := testpaths.TempDir(t)
			binary := m.rustServer(t, cargo, repoRoot, "sqlite", "postgres")
			database, sql := m.sqlite(t, moderationBun(t), repoRoot)
			m.moderates(t, start(t, binary, database, m.identityEnv()), sql)
		})
	}
	t.Run("postgres", func(t *testing.T) {
		postgres := moderationPostgres(t)
		m, repoRoot := moderatedForum, testpaths.TempDir(t)
		binary := m.rustServer(t, cargo, repoRoot, "postgres")
		createSQL := filepath.Join(generator.SQLDir(filepath.Join(repoRoot, "schemas", "dist"), m.database), "create.sql")
		database := identitySchemaTS(t, moderationBun(t), testpaths.Local(t).HTTPRuntimeTypeScript, postgres, createSQL)
		// tokio-postgres reads a + in the URL as it is, not as a space.
		forumModerates(t, start(t, binary, m.databaseEnv()+"="+strings.ReplaceAll(database, "+", "%20")))
	})
}

// rustServer builds the fixture's Rust server under repoRoot, over the first
// of dialects, and returns its binary.
func (m moderationFixture) rustServer(t *testing.T, cargo, repoRoot string, dialects ...any) string {
	t.Helper()
	paths := testpaths.Local(t)
	options := "runtime::moderation::sqlite::SqliteServiceOptions"
	if dialects[0] == "postgres" {
		options = "runtime::moderation::postgres::PostgresServiceOptions"
	}
	f := m.load(t, "RUST", dialects...)
	f.build(t, repoRoot, paths, m.order()...)
	if m == moderatedForum {
		moderationImplementation(t, filepath.Join(naming.Default().RustImplementationDir(repoRoot, m.api), rustrestgen.ImplementationLib),
			"use superschematic_http_runtime::{ApiError, Authenticator, Principal};", "use superschematic_http_runtime::{bearer_token, ApiError, Authenticator, Principal};",
			"async fn authenticate(&self, _request: &Parts)", "async fn authenticate(&self, request: &Parts)",
			"        Ok(None)\n", `        Ok(bearer_token(&request.headers).map(|token| {
            let mut held = token.split('~');
            Principal::new(held.next().unwrap_or_default(), held)
        }))
`,
			"impl Wire for FixtureModerationApiWiring {}", `impl Wire for FixtureModerationApiWiring {
    fn moderation(
        &self,
        mut options: `+options+`,
    ) -> Result<`+options+`, BoxError> {
        options.permissions_of = Some(Arc::new(|principal, _| {
            let peer = principal == "`+moderationPeer+`";
            Box::pin(async move { Ok(peer.then(|| "moderation.act".to_owned()).into_iter().collect()) })
        }));
        Ok(options)
    }
}`)
		// The entrypoint builds a mirror of the implementation.
		f.build(t, repoRoot, paths, m.stack)
	}
	out, target := filepath.Join(repoRoot, "schemas", "dist"), rustTargetDir(t)
	cargoCommand(t, cargo, out, target, "clippy", "--locked", "--workspace", "--quiet", "--", "-D", "warnings")
	cargoCommand(t, cargo, out, target, "build", "--locked", "--workspace", "--quiet")
	return filepath.Join(target, "debug", m.api)
}

// identityEnv is the variable of the fixture's identity config, whose
// password hashing is cheap; an API without a user model reads none.
func (m moderationFixture) identityEnv() string {
	return strings.ToUpper(strings.ReplaceAll(m.api, "-", "_")) + `_IDENTITY={"cookie": {"secure": false}, "password": {"argon2": {"memoryKiB": 64, "iterations": 1, "parallelism": 1}}}`
}

// TestStackRefusesGoModerationOfATenantsTable: a stack whose Go server would
// serve @moderationOperations (#931) over a tenant's table is refused as it
// is generated, naming what to do: the Go runtime's service keeps to no
// tenant.
func TestStackRefusesGoModerationOfATenantsTable(t *testing.T) {
	m, repoRoot := moderatedForum, testpaths.TempDir(t)
	f, paths := m.load(t, "GO", "postgres"), testpaths.Local(t)
	f.build(t, repoRoot, paths, m.database, m.api)
	f.schemas[m.database].Types["Post"].TenantScoped = true
	_, err := generator.Run(f.schemas[m.stack], f.configs[m.stack], f.options(repoRoot, paths))
	for _, want := range []string{"stack moderation-stack: server fixture-moderation-api", "its table Post is a tenant's: the Go runtime's moderation service keeps to no tenant; serve the API in TypeScript or Rust"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("build %s = %v, want it refused saying %q", m.stack, err, want)
		}
	}
}

// moderationCall calls a route of s as a caller's token, and returns its
// status, its code and its data.
func moderationCall(t *testing.T, s *started, as, method, path, body string) (status int, code string, data map[string]any) {
	t.Helper()
	status, answer := wiredCall(t, s, method, path, "", "", as, body)
	var out struct {
		Code string         `json:"code"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(answer), &out); err != nil {
		t.Fatalf("%s %s = %d %s: %v\n%s", method, path, status, answer, err, s.out.String())
	}
	if status >= http.StatusInternalServerError {
		t.Fatalf("%s %s = %d %s\n%s", method, path, status, answer, s.out.String())
	}
	if status == http.StatusBadRequest {
		t.Fatalf("%s %s = %d %s", method, path, status, answer)
	}
	return status, out.Code, out.Data
}

// moderationExpect calls a route as moderationCall does, and checks its
// status and code.
func moderationExpect(t *testing.T, s *started, as, method, path, body string, wantStatus int, wantCode string) map[string]any {
	t.Helper()
	status, code, data := moderationCall(t, s, as, method, path, body)
	if status != wantStatus || code != wantCode {
		t.Fatalf("%s %s = %d %q %v, want %d %q\n%s", method, path, status, code, data, wantStatus, wantCode, s.out.String())
	}
	return data
}

// forumModerates reports, lists and bans over the routes of s, the server
// of moderatedForum, whose tokens name a caller and its permissions.
func forumModerates(t *testing.T, s *started) {
	t.Helper()
	author := base62UUID(t, "0190a1b2-0000-7000-8000-0000000000a1")
	reader := base62UUID(t, "0190a1b2-0000-7000-8000-0000000000b1")
	moderator := base62UUID(t, "0190a1b2-0000-7000-8000-0000000000c1") + "~moderation.act~moderation.escalate"
	expect := func(as, method, path, body string, wantStatus int, wantCode string) map[string]any {
		t.Helper()
		return moderationExpect(t, s, as, method, path, body, wantStatus, wantCode)
	}
	post, _ := expect(author, http.MethodPost, "/api/posts", `{"body":"buy now"}`, http.StatusOK, "")["id"].(string)
	if post == "" {
		t.Fatal("the post has no id")
	}

	if receipt := expect(reader, http.MethodPost, "/api/post/"+post+"/report", `{"reason":"spam"}`, http.StatusOK, ""); receipt["status"] != "open" || receipt["reportId"] == "" {
		t.Errorf("the receipt is %v", receipt)
	}
	expect(reader, http.MethodPost, "/api/post/"+post+"/report", `{"reason":"spam"}`, http.StatusConflict, "duplicate_report")
	if status, _, _ := moderationCall(t, s, reader, http.MethodPost, "/api/post/"+reader+"/report", `{"reason":"spam"}`); status != http.StatusNotFound {
		t.Errorf("a report of no post = %d, want 404", status)
	}
	expect(author, http.MethodPost, "/api/topics", `{"slug":"news","about":"what is new"}`, http.StatusOK, "")
	expect(reader, http.MethodPost, "/api/topic/news/report", `{"reason":"spam"}`, http.StatusOK, "")

	if status, _, _ := moderationCall(t, s, reader, http.MethodGet, "/api/moderation/queue", ""); status != http.StatusForbidden {
		t.Errorf("a reader's queue = %d, want 403", status)
	}
	items, _ := expect(moderator, http.MethodGet, "/api/moderation/queue", "", http.StatusOK, "")["items"].([]any)
	queued := map[any]any{}
	for _, item := range items {
		item, _ := item.(map[string]any)
		queued[item["targetId"]] = item["targetType"]
	}
	if len(items) != 2 || queued[post] != "Post" || queued["news"] != "Topic" {
		t.Errorf("the queue is %v, want the post %s and the topic news", items, post)
	}

	// An escalation goes in the queue, which has no repository to name its
	// table.
	if acted := expect(moderator, http.MethodPost, "/api/moderation/act", `{"targetType":"Topic","targetId":"news","action":"escalate","sanitizedReason":"rules"}`, http.StatusOK, ""); acted["escalationId"] == nil {
		t.Errorf("the escalation is %v", acted)
	}

	expect(author, http.MethodGet, "/api/posts/"+post, "", http.StatusOK, "")
	if acted := expect(moderator, http.MethodPost, "/api/moderation/act", fmt.Sprintf(`{"targetType":"Post","targetId":%q,"action":"ban","sanitizedReason":"rules"}`, post), http.StatusOK, ""); acted["restrictionId"] == nil {
		t.Errorf("the ban is %v", acted)
	}
	expect(author, http.MethodGet, "/api/posts/"+post, "", http.StatusForbidden, "account_banned")
	expect(reader, http.MethodGet, "/api/posts/"+post, "", http.StatusOK, "")

	// The implementation says who else moderates, whom no moderator may ban.
	peers, _ := expect(base62UUID(t, moderationPeer), http.MethodPost, "/api/posts", `{"body":"be kind"}`, http.StatusOK, "")["id"].(string)
	expect(moderator, http.MethodPost, "/api/moderation/act", fmt.Sprintf(`{"targetType":"Post","targetId":%q,"action":"ban","sanitizedReason":"rules"}`, peers), http.StatusForbidden, "cannot_restrict_peer_or_owner")
}

// guildModerates reports, lists and bans over the routes of s, the server
// of moderatedGuild, whose callers sign in to its database's user model:
// a member's roles there make them a moderator, and one no other may ban.
func guildModerates(t *testing.T, s *started, sql func(string) string) {
	t.Helper()
	join := func(name string) (id, token string) {
		t.Helper()
		s.send(t, http.MethodPost, "/api/auth/register", fmt.Sprintf(`{"login": "%s@example.com", "name": %q, "password": "a password of %s"}`, name, name, name), http.StatusOK, `"token"`)
		token = s.login(t, name+"@example.com", "a password of "+name)
		me, _ := moderationExpect(t, s, token, http.MethodGet, "/api/auth/me", "", http.StatusOK, "")["user"].(map[string]any)
		id, _ = me["id"].(string)
		if id == "" {
			t.Fatalf("%s has no id", name)
		}
		return id, token
	}
	author, authorToken := join("author")
	peer, peerToken := join("peer")
	_, moderator := join("moderator")
	sql(`INSERT INTO guild_role (id, name, permissions) VALUES ('0190a1b2-0000-7000-8000-0000000000e1', 'moderator', '["moderation.act"]')`)
	sql(`INSERT INTO user_role_grant (id, user_id, role_id, granted_at) SELECT id, id, '0190a1b2-0000-7000-8000-0000000000e1', '2026-01-01T00:00:00.000Z' FROM member WHERE email IN ('peer@example.com', 'moderator@example.com')`)

	notice := func(of string) string {
		t.Helper()
		id, _ := moderationExpect(t, s, moderator, http.MethodPost, "/api/notices", fmt.Sprintf(`{"authorId":%q,"body":"buy now"}`, of), http.StatusOK, "")["id"].(string)
		if id == "" {
			t.Fatal("the notice has no id")
		}
		moderationExpect(t, s, moderator, http.MethodPost, "/api/notice/"+id+"/report", `{"reason":"spam"}`, http.StatusOK, "")
		return id
	}
	ban := func(id string) string {
		return fmt.Sprintf(`{"targetType":"Notice","targetId":%q,"action":"ban","sanitizedReason":"rules"}`, id)
	}
	authors, peers := notice(author), notice(peer)
	// A report reads a row as its caller, and an act as the system.
	letter, _ := moderationExpect(t, s, authorToken, http.MethodPost, "/api/letters", `{"body":"to me"}`, http.StatusOK, "")["id"].(string)
	if status, _, _ := moderationCall(t, s, moderator, http.MethodPost, "/api/letter/"+letter+"/report", `{"reason":"spam"}`); status != http.StatusNotFound {
		t.Errorf("a report of a letter its caller may not see = %d, want 404", status)
	}
	moderationExpect(t, s, moderator, http.MethodPost, "/api/moderation/act", fmt.Sprintf(`{"targetType":"Letter","targetId":%q,"action":"remove","sanitizedReason":"rules"}`, letter), http.StatusOK, "")
	if items, _ := moderationExpect(t, s, moderator, http.MethodGet, "/api/moderation/queue", "", http.StatusOK, "")["items"].([]any); len(items) != 2 {
		t.Errorf("the queue is %v, want both notices", items)
	}
	// A report keeps the author its notice's relation names.
	if kept := sql(`SELECT target_author_id FROM notice_report WHERE target_author_id IN (SELECT id FROM member)`); strings.Count(kept, "target_author_id") != 2 {
		t.Errorf("the reports name the authors %s, want both notices'", kept)
	}
	if status, _, _ := moderationCall(t, s, authorToken, http.MethodPost, "/api/moderation/act", ban(peers)); status != http.StatusForbidden {
		t.Errorf("an author's ban = %d, want 403", status)
	}
	moderationExpect(t, s, moderator, http.MethodPost, "/api/moderation/act", ban(peers), http.StatusForbidden, "cannot_restrict_peer_or_owner")
	moderationExpect(t, s, authorToken, http.MethodGet, "/api/notices/"+authors, "", http.StatusOK, "")
	moderationExpect(t, s, moderator, http.MethodPost, "/api/moderation/act", ban(authors), http.StatusOK, "")
	moderationExpect(t, s, authorToken, http.MethodGet, "/api/notices/"+authors, "", http.StatusForbidden, "account_banned")
	moderationExpect(t, s, peerToken, http.MethodGet, "/api/notices/"+authors, "", http.StatusOK, "")
}
