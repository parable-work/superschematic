package servergen_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

const (
	plTsWrittenDB    = "fixture-pl-ts-written-db"
	plTsWrittenAPI   = "fixture-pl-ts-written-api"
	plTsWrittenStack = "pl-ts-written-stack"
)

// TestPlTsStackServesShareLinks builds a stack's TypeScript server and
// workers over a database with share links and mentions, type-checks them,
// and runs them on Postgres: the server's entrypoint resolves the Share-Link
// header around the project's own authenticator (#1360), and the workers'
// tell the person a page mentions (#1348).
func TestPlTsStackServesShareLinks(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	postgres, bun, repoRoot := moderationPostgres(t), moderationBun(t), testpaths.TempDir(t)
	paths := testpaths.Local(t)
	installTypeScriptRuntime(t, bun, paths)
	reg, err := generator.Assemble(registry.DefaultNaming(), &stacktest.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	for name, root := range map[string]string{plTsWrittenDB: tsBehaviorsServicesRoot, plTsWrittenAPI: tsBehaviorsServicesRoot, plTsWrittenStack: "testdata/pl-ts-written/services"} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(root, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		f.schemas[name], f.configs[name] = schema, cfg
	}
	enabled := map[string]any{"enabled": true}
	f.configs[plTsWrittenDB].Outputs = map[string]any{
		"types": map[string]any{"go": enabled, "typescript": enabled},
		"sql":   map[string]any{"dialects": []any{"postgres"}},
	}
	f.configs[plTsWrittenAPI].Outputs = map[string]any{
		"types": map[string]any{"typescript": enabled},
		"api":   map[string]any{"enabled": true, "language": "TYPESCRIPT"},
	}
	f.build(t, repoRoot, paths, plTsWrittenDB, plTsWrittenAPI, plTsWrittenStack)
	out := filepath.Join(repoRoot, "schemas", "dist")
	install := exec.Command(bun, "install")
	install.Dir = out
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, output))
	}
	impl := naming.Default().TypeScriptImplementationDir(repoRoot, plTsWrittenAPI)
	moderationImplementation(t, filepath.Join(impl, tsrestgen.ImplementationFile),
		"= () => async () => null;", "= () => async ctx => (ctx.bearerToken === undefined ? null : { subject: ctx.bearerToken, permissions: [] });")
	server := servergen.ServerDir(out, plTsWrittenStack, plTsWrittenAPI)
	mentions, notices := servergen.ServerDir(out, plTsWrittenStack, plTsWrittenAPI+"-tell-mentioned"), servergen.ServerDir(out, plTsWrittenStack, plTsWrittenAPI+"-send-notices")
	tsc := filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc")
	for _, dir := range []string{impl, server, mentions, notices} {
		cmd := exec.Command(tsc, "--noEmit", "-p", "tsconfig.json")
		cmd.Dir = dir
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("tsc in %s: %v\n%s", dir, err, output)
		}
	}

	create := filepath.Join(generator.SQLDir(out, plTsWrittenDB), "create.sql")
	database := identitySchemaTS(t, bun, paths.HTTPRuntimeTypeScript, postgres, create)
	sql := postgresSQL(t, bun, paths.HTTPRuntimeTypeScript, database)
	const owner, reader, stranger = "0190a1b2-0000-7000-8000-0000000000a1", "0190a1b2-0000-7000-8000-0000000000a2", "0190a1b2-0000-7000-8000-0000000000a3"
	sql(fmt.Sprintf(`INSERT INTO person (id, email, name) VALUES ('%s', 'a@example.com', 'A'), ('%s', 'b@example.com', 'B'), ('%s', 'c@example.com', 'C');
INSERT INTO notice_route (name, event_kind, recipients) VALUES ('Mentions', 'page.mentioned', '[{"payload":"subjects"}]')`, owner, reader, stranger))
	env := strings.ToUpper(strings.ReplaceAll(plTsWrittenDB, "-", "_")) + "_DATABASE_URL=" + database
	t.Setenv("CHANNEL", "ts-tasks-channel")

	s := bunServer(t, bun, server, env)
	// call answers a request's status, its problem's code and its data.
	call := func(as, link, method, path, body string) (int, string, map[string]any) {
		t.Helper()
		req, err := http.NewRequest(method, s.base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for name, value := range map[string]string{"Authorization": as, "Share-Link": link} {
			if value != "" {
				req.Header.Set(name, value)
			}
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		text, _ := io.ReadAll(resp.Body)
		var answer struct {
			Code string         `json:"code"`
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(text, &answer); err != nil {
			t.Fatalf("%s %s = %d %s\n%s", method, path, resp.StatusCode, text, s.out.String())
		}
		return resp.StatusCode, answer.Code, answer.Data
	}
	expect := func(as, link, method, path, body string, status int, code string) map[string]any {
		t.Helper()
		got, problem, data := call(as, link, method, path, body)
		if got != status || problem != code {
			t.Fatalf("%s %s = %d %q %v, want %d %q\n%s", method, path, got, problem, data, status, code, s.out.String())
		}
		return data
	}
	as := func(id string) string { return "Bearer " + base62UUID(t, id) }

	page := expect(as(owner), "", http.MethodPost, "/api/pages", fmt.Sprintf(`{"title":"Shared","audience":"named","audienceNamed":[%q]}`, base62UUID(t, reader)), http.StatusOK, "")["id"].(string)
	made := expect(as(owner), "", http.MethodPost, "/api/page/"+page+"/links", `{"level":"read"}`, http.StatusOK, "")
	token, _ := made["token"].(string)
	link, _ := made["link"].(map[string]any)
	expect("", "", http.MethodGet, "/api/pages/"+page, "", http.StatusUnauthorized, "unauthorized")
	expect(as(stranger), "", http.MethodGet, "/api/pages/"+page, "", http.StatusNotFound, "not_found")
	if got := expect("", token, http.MethodGet, "/api/pages/"+page, "", http.StatusOK, ""); got["title"] != "Shared" {
		t.Errorf("the link opens %v", got)
	}
	expect(as(stranger), token, http.MethodGet, "/api/pages/"+page, "", http.StatusOK, "")
	expect("", token, http.MethodPost, "/api/pages", `{"title":"Mine","audience":null,"audienceNamed":null}`, http.StatusUnauthorized, "unauthorized")

	mention := func(id string) string {
		return fmt.Sprintf(`{"type":"mention","attrs":{"table":"Person","key":%q}}`, base62UUID(t, id))
	}
	edited := expect(as(owner), "", http.MethodPost, "/api/page/"+page+"/collaborative/edit-document",
		fmt.Sprintf(`{"field":"body","edits":[{"insert":{"type":"paragraph","content":[%s,%s]},"at":"end"}]}`, mention(reader), mention(stranger)), http.StatusOK, "")
	if unread, _ := json.Marshal(edited["mentionsUnread"]); string(unread) != fmt.Sprintf("[%q]", base62UUID(t, stranger)) {
		t.Errorf("the edit answers the unread mentions %s", unread)
	}
	told := `SELECT recipient FROM notice`
	for _, worker := range []struct {
		dir, done, want string
	}{
		{mentions, `SELECT count(*)::int AS n FROM notice_work_queue`, `[{"n":1}]`},
		{notices, told, fmt.Sprintf(`[{"recipient":%q}]`, reader)},
	} {
		plTsRunWorker(t, bun, worker.dir, env, func() bool { return sql(worker.done) == worker.want })
	}
	if got := sql(told); got != fmt.Sprintf(`[{"recipient":%q}]`, reader) {
		t.Errorf("the page told %s", got)
	}

	expect(as(owner), "", http.MethodPost, "/api/page/"+page+"/links/"+link["id"].(string)+"/revoke", "", http.StatusOK, "")
	expect("", token, http.MethodGet, "/api/pages/"+page, "", http.StatusForbidden, "link_ended")
	expect(as(owner), token, http.MethodGet, "/api/pages/"+page, "", http.StatusForbidden, "link_ended")
	if strings.Contains(s.out.String(), token) {
		t.Error("the server logged the token")
	}
}

// plTsRunWorker runs the worker in dir until done.
func plTsRunWorker(t *testing.T, bun, dir, env string, done func() bool) {
	t.Helper()
	out := &syncBuilder{}
	cmd := exec.Command(bun, servergen.TypeScriptMainFile)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env, "PORT="+freePort(t))
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	for deadline := time.Now().Add(30 * time.Second); !done(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the worker in %s did not finish:\n%s", dir, out.String())
		}
	}
}
