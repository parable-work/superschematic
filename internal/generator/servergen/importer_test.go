package servergen_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// The importer fixture (#820): roster-api, whose players a file imports,
// over roster-db, which holds the user model and the tables of the imports,
// and roster-stack, which deploys the API's server and the worker of its
// imports.
const (
	importerRoot = "testdata/importer"
	// importerTenantsRoot is the fixture with every table a club's.
	importerTenantsRoot = "testdata/importer-tenants"
	importerStack       = "roster-stack"
	importerServer      = "roster-api"
	importerWorker      = "roster-api-run-imports"
)

var importerOrder = []string{"roster-files", "roster-db", "roster-api", importerStack}

// loadImporterFixture loads the importer fixture of root with roster-api
// written in language, over a database that lists dialect first.
func loadImporterFixture(t *testing.T, root, language, dialect string) fixture {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming())
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	for _, name := range importerOrder {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(root, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		f.schemas[name], f.configs[name] = schema, cfg
	}
	enabled := map[string]any{"enabled": true}
	f.configs["roster-api"].Outputs = map[string]any{
		"types": map[string]any{strings.ToLower(language): enabled},
		"api":   map[string]any{"enabled": true, "language": language},
	}
	f.configs["roster-db"].Outputs["sql"] = map[string]any{"dialects": []any{dialect, map[string]string{"postgres": "sqlite", "sqlite": "postgres"}[dialect]}}
	return f
}

// TestImporterWorkerGolden: the worker of an @imports("work") queue builds
// the API's importers over its Deps, as the server does for the start and
// cancel routes, and settles the lines of each message with them: no worker
// of the implementation's runs. Regenerate with:
//
//	go test ./internal/generator/servergen -run TestImporterWorkerGolden -update
func TestImporterWorkerGolden(t *testing.T) {
	for _, language := range []struct {
		name, main string
		paths      func(string) naming.LocalPaths
	}{
		{"GO", servergen.MainFile, fakePaths},
		{"TYPESCRIPT", servergen.TypeScriptMainFile, fakePaths},
		{"RUST", servergen.RustMainFile, rustFakePaths},
	} {
		for _, dialect := range []string{"postgres", "sqlite"} {
			t.Run(language.name+"_"+dialect, func(t *testing.T) {
				repoRoot := t.TempDir()
				loadImporterFixture(t, importerRoot, language.name, dialect).build(t, repoRoot, language.paths(repoRoot), importerOrder...)
				files := map[string]string{}
				for _, deployable := range []string{importerServer, importerWorker} {
					files[filepath.Join(dialect, deployable, filepath.FromSlash(language.main))] = filepath.Join(servergen.ServerDir(filepath.Join(repoRoot, "schemas", "dist"), importerStack, deployable), filepath.FromSlash(language.main))
				}
				compareGoldens(t, filepath.Join("testdata/golden/importer", strings.ToLower(language.name)), files)
			})
		}
	}
}

// TestImporterDeployableRefusals: an import keeps its file, its row and its
// queue's message in one interactive transaction, and each of its lines in
// another, which Cloudflare Workers does not run yet; and the embedded
// binary runs no worker of the imports' queue. Neither builds a server or a
// worker of an API with importers.
func TestImporterDeployableRefusals(t *testing.T) {
	typescript := func(server string, worker *servergen.WorkerInput) error {
		_, err := servergen.PlanTypeScript(servergen.TypeScriptInput{
			Stack: importerStack, Server: server, Dir: t.TempDir(), Workers: true, Worker: worker,
			APIs: []servergen.TypeScriptAPIInput{{
				Output: &tsrestgen.APIOutput{
					SchemaName: "roster-api", PackageName: "@schemas/roster-api-api", HasEnvConfig: true,
					Deps:      tsrestgen.DepsInfo{Database: "roster-db", Dialect: "sqlite", DatabaseTypesPackage: "@schemas/roster-db-types", ORM: "RosterDbOrm"},
					Workers:   []tsrestgen.WorkerInfo{{Name: "RunImports", Queue: "RosterImportWork", Concurrency: 1, Runtime: tsrestgen.WorkerImports}},
					Importers: &tsrestgen.ImportersInfo{},
				},
				Routes: &apigen.APIOutput{SchemaName: "roster-api"},
				Config: &envgen.ConfigOutput{SchemaName: "roster-api", Derived: []envgen.DerivedField{
					{Key: "ROSTER_DB_DATABASE", Kind: ir.EdgeSQL, Service: "roster-db"},
				}},
				Implementation: servergen.TypeScriptImplementation{Package: "@schemas/roster-api-implementation"},
			}},
		})
		return err
	}
	embedded := func() error {
		dir := t.TempDir()
		paths := rustFakePaths(dir)
		paths.MigrateRust = filepath.Join(dir, "runtime", "migrate", "rust")
		_, err := servergen.PlanEmbedded(servergen.EmbeddedInput{
			Stack: importerStack, Environment: "Desktop", Dir: dir, OutputRoot: dir, Port: 4170, Paths: paths,
			Servers: []servergen.EmbeddedServerInput{{Name: importerServer, APIs: []servergen.RustAPIInput{{
				Output: &rustrestgen.APIOutput{
					SchemaName: "roster-api", CrateName: naming.Default().RustAPICrate("roster-api"), HasEnvConfig: true,
					Deps: &rustrestgen.DepsInfo{}, Importers: &rustrestgen.ImportersInfo{},
				},
				Routes:         &apigen.APIOutput{SchemaName: "roster-api"},
				Config:         &envgen.ConfigOutput{SchemaName: "roster-api"},
				Implementation: servergen.RustImplementation{Crate: "roster-api-implementation", Lib: "roster_api_implementation"},
			}}}},
		})
		return err
	}
	for _, test := range []struct {
		name string
		err  error
		want string
	}{
		{"a server on Workers", typescript(importerServer, nil), "server roster-api serves roster-api, whose @importer classes (#820) keep a file and its import in one interactive transaction, which a server on Cloudflare Workers does not run yet"},
		{"a worker on Workers", typescript(importerWorker, &servergen.WorkerInput{Name: "RunImports"}), `worker roster-api-run-imports of roster-api claims RosterImportWork, the @imports("work") queue, whose lines each run in an interactive transaction, which a Workers drain does not settle yet`},
		{"the embedded binary", embedded(), "roster-api declares @importer classes (#820), whose files and queue the binary does not run yet"},
	} {
		if test.err == nil || !strings.Contains(test.err.Error(), test.want) {
			t.Errorf("%s is planned with %v, want %s", test.name, test.err, test.want)
		}
	}
}

// importerLanguages are the languages the fixture's deployables are built
// in. build compiles them under repoRoot, and returns the command that runs
// one.
var importerLanguages = []struct {
	name  string
	build func(t *testing.T, paths naming.LocalPaths, repoRoot, out string) func(deployable string) *exec.Cmd
}{
	{"GO", buildGoImporter},
	{"TYPESCRIPT", buildTypeScriptImporter},
	{"RUST", buildRustImporter},
}

// importerEnv is the environment of both deployables, beside their
// database's: a directory as the bucket, and an identity configuration.
func importerEnv(t *testing.T, databaseURL string) []string {
	t.Helper()
	return []string{
		"ROSTER_DB_DATABASE_URL=" + databaseURL,
		"ROSTER_FILES_BUCKET_URL=file://" + filepath.ToSlash(testpaths.TempDir(t)),
		`ROSTER_API_IDENTITY={"trustedOrigins": ["https://app.example.com"], "cookie": {"secure": false}, "password": {"argon2": {"memoryKiB": 64, "iterations": 1, "parallelism": 1}}}`,
	}
}

// TestImporterServerAndWorker runs the two deployables of roster-stack, in
// each language, over one SQLite file and one directory as the bucket: a
// signed-in user starts an import at the server and the worker, a process
// of its own, settles its lines through the identity store's word on who
// they are; and an import whose user is banned or disabled before the worker
// takes it ends with no row. The implementations are the scaffolds as written.
func TestImporterServerAndWorker(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the importer's deployables in -short mode")
	}
	for _, language := range importerLanguages {
		t.Run(strings.ToLower(language.name), func(t *testing.T) {
			sqlite3, err := exec.LookPath("sqlite3")
			if err != nil {
				t.Skip("sqlite3 not available; skipping the importer over a SQLite file")
			}
			paths, repoRoot := testpaths.Local(t), testpaths.TempDir(t)
			loadImporterFixture(t, importerRoot, language.name, "sqlite").build(t, repoRoot, paths, importerOrder...)
			out := filepath.Join(repoRoot, "schemas", "dist")
			command := language.build(t, paths, repoRoot, out)

			file := filepath.Join(testpaths.TempDir(t), "roster.sqlite")
			sql := func(statement string) string {
				t.Helper()
				output, err := exec.Command(sqlite3, "-cmd", ".timeout 5000", file, statement).CombinedOutput()
				if err != nil {
					t.Fatalf("sqlite3 %s: %v\n%s", statement, err, output)
				}
				return strings.TrimSpace(string(output))
			}
			sql(".read " + filepath.Join(generator.SQLDir(out, "roster-db"), generator.SQLiteSubdir, "create.sql"))
			env := importerEnv(t, "sqlite:"+file)
			server := importerUser{started: startCommand(t, command(importerServer), env...)}.signIn(t)

			first := server.start(t, "number,name\n7,Ann\n9,\n11,Bob\n")
			if state := sql("SELECT state FROM roster_import"); state != "queued" {
				t.Errorf("the import is %s before its worker runs, want queued", state)
			}
			worker := startWorker(t, command(importerWorker), env...)
			run := server.wait(t, first, worker)
			if run.State != "done" || run.LineCount != 3 || run.Created != 2 || run.Refused != 1 {
				t.Errorf("the import ended as %+v, want 2 rows and a refused line\n%s", run, worker.out.String())
			}
			if players := sql("SELECT group_concat(number || ' ' || name, ', ') FROM (SELECT * FROM player ORDER BY name)"); players != "7 Ann, 11 Bob" {
				t.Errorf("the file holds the players %q", players)
			}
			server.authorized(t, server.token, http.MethodGet, "/api/player-imports/"+first+"/lines?filter[outcome]=refused", http.StatusOK, `"line":3`, `"status":400`, `"validator":"required"`)
			worker.stopWorker(t)

			server.start(t, "number,name\n7,Changed\n")
			sql("INSERT INTO account_restriction (id, principal_id, kind, sanitized_reason, issued_by) SELECT '00000000-0000-4000-8000-0000000000c3', id, 'ban', 'a rule', 'a moderator' FROM account")
			worker = startWorker(t, command(importerWorker), env...)
			if ended := waitFailed(sql); ended != "failed person_restricted" {
				t.Errorf("a banned user's import ended as %q, want failed person_restricted\n%s", ended, worker.out.String())
			}
			worker.stopWorker(t)
			sql("DELETE FROM roster_import WHERE state = 'failed'; DELETE FROM account_restriction")

			server.start(t, "number,name\n7,Changed\n13,Eve\n")
			sql("UPDATE user_credential SET disabled_at = '2026-01-02T03:04:05.000Z'")
			worker = startWorker(t, command(importerWorker), env...)
			if ended := waitFailed(sql); ended != "failed person_disabled" {
				t.Errorf("a disabled user's import ended as %q, want failed person_disabled\n%s", ended, worker.out.String())
			}
			if players := sql("SELECT count(*) FROM player WHERE name IN ('Changed', 'Eve')"); players != "0" {
				t.Errorf("a disabled user's import wrote %s rows", players)
			}
			worker.stopWorker(t)
			server.stop(t)
		})
	}
}

// TestImporterServerAndWorkerInTenants runs roster-stack over Postgres with
// every table a club's (#923), as a role row-level security holds, in each
// language. The same file imported at two clubs' hosts makes each club its
// own players; one club's import is not there at the other's host; and the
// import of a user the club bans, or takes out of it, before the worker
// runs ends with no row, whatever another club says of them.
func TestImporterServerAndWorkerInTenants(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the importer's deployables in -short mode")
	}
	dsn := os.Getenv(identityDatabaseEnv)
	if dsn == "" {
		t.Skipf("set %s to run the importer over a tenant-scoped Postgres", identityDatabaseEnv)
	}
	const (
		north, northHost = "00000000-0000-4000-8000-0000000000a1", "north.example.test"
		south, southHost = "00000000-0000-4000-8000-0000000000b2", "south.example.test"
	)
	for _, language := range importerLanguages {
		t.Run(strings.ToLower(language.name), func(t *testing.T) {
			paths, repoRoot := testpaths.Local(t), testpaths.TempDir(t)
			loadImporterFixture(t, importerTenantsRoot, language.name, "postgres").build(t, repoRoot, paths, importerOrder...)
			out := filepath.Join(repoRoot, "schemas", "dist")
			command := language.build(t, paths, repoRoot, out)
			ddl := filepath.Join(t.TempDir(), "create.sql")
			pgtest.WriteCreateSQL(t, filepath.Join(generator.SQLDir(out, "roster-db"), "create.sql"), ddl)
			databaseURL, sql := importerTenantDatabase(t, dsn, ddl)
			for _, club := range [][2]string{{north, northHost}, {south, southHost}} {
				sql("INSERT INTO club (id, hostname) VALUES ('" + club[0] + "', '" + club[1] + "')")
			}
			env := importerEnv(t, databaseURL)
			process := startCommand(t, command(importerServer), env...)
			ada := importerUser{started: process, host: northHost}.signIn(t)
			sql("INSERT INTO club_member (tenant_id, user_id) SELECT club.id, account.id FROM club, account")
			atSouth := importerUser{started: process, host: southHost, token: ada.token}

			const file = "number,name\n7,Ann\n11,Bob\n"
			first, second := ada.start(t, file), atSouth.start(t, file)
			worker := startWorker(t, command(importerWorker), env...)
			for club, run := range map[string]importRun{north: ada.wait(t, first, worker), south: atSouth.wait(t, second, worker)} {
				if run.State != "done" || run.Created != 2 {
					t.Errorf("the import of club %s ended as %+v, want 2 new rows\n%s", club, run, worker.out.String())
				}
				if players := sql("SELECT string_agg(name, ', ' ORDER BY name) FROM player WHERE tenant_id = '" + club + "'"); players != "Ann, Bob" {
					t.Errorf("club %s holds the players %q", club, players)
				}
			}
			for _, path := range []string{"/" + first, "/" + first + "/lines", "/" + first + "/cancel"} {
				method := http.MethodGet
				if strings.HasSuffix(path, "cancel") {
					method = http.MethodPost
				}
				if status, body := atSouth.send(t, method, "/api/player-imports"+path, nil, ""); status != http.StatusNotFound && !(status == http.StatusOK && strings.Contains(body, `"items":[]`)) {
					t.Errorf("%s %s of another club's import = %d %s", method, path, status, body)
				}
			}
			worker.stopWorker(t)

			first = ada.start(t, "number,name\n7,Anne\n")
			atSouth.start(t, "number,name\n7,Changed\n")
			// The ban starts a minute ago: the database's clock may be ahead of
			// the server's, which judges whether it has started.
			sql("INSERT INTO account_restriction (id, tenant_id, principal_id, kind, sanitized_reason, issued_by, starts_at) SELECT gen_random_uuid(), '" + south + "', account.id::text, 'ban', 'a rule', 'a moderator', now() - interval '1 minute' FROM account")
			for _, at := range []struct {
				user   importerUser
				status int
			}{{ada, http.StatusOK}, {atSouth, http.StatusForbidden}} {
				if status, body := at.user.send(t, http.MethodGet, "/api/player-imports", nil, ""); status != at.status {
					t.Errorf("a request at %s of a user only the southern club bans = %d %s, want %d", at.user.host, status, body, at.status)
				}
			}
			worker = startWorker(t, command(importerWorker), env...)
			if run := ada.wait(t, first, worker); run.State != "done" || run.Updated != 1 {
				t.Errorf("the import of a user another club bans ended as %+v, want 1 changed row\n%s", run, worker.out.String())
			}
			if ended := waitFailed(sql); ended != "failed person_restricted" {
				t.Errorf("the import of a user the club bans ended as %q, want failed person_restricted\n%s", ended, worker.out.String())
			}
			worker.stopWorker(t)
			sql("DELETE FROM roster_import WHERE state = 'failed'")

			ada.start(t, "number,name\n7,Changed\n13,Eve\n")
			sql("DELETE FROM club_member WHERE tenant_id = '" + north + "'")
			worker = startWorker(t, command(importerWorker), env...)
			if ended := waitFailed(sql); ended != "failed person_not_member" {
				t.Errorf("the import of a user taken out of the club ended as %q, want failed person_not_member\n%s", ended, worker.out.String())
			}
			if players := sql("SELECT count(*)::text FROM player WHERE name IN ('Changed', 'Eve')"); players != "0" {
				t.Errorf("the import of a user taken out of the club wrote %s rows", players)
			}
			worker.stopWorker(t)
			process.stop(t)
		})
	}
}

// importerSQL is a program that runs one statement at the URL and the search
// path it is given, and writes the first column of the first row it answers.
const importerSQL = `package main

import (
	"context"
	"fmt"
	"os"

	"github.com/jackc/pgx/v5"
)

func main() {
	config, err := pgx.ParseConfig(os.Args[1])
	if err == nil {
		config.RuntimeParams["search_path"] = os.Args[2]
		err = run(config, os.Args[3])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(config *pgx.ConnConfig, statement string) error {
	conn, err := pgx.ConnectConfig(context.Background(), config)
	if err != nil {
		return err
	}
	results, err := conn.PgConn().Exec(context.Background(), statement).ReadAll()
	if err == nil && len(results) > 0 && len(results[0].Rows) > 0 {
		fmt.Print(string(results[0].Rows[0][0]))
	}
	return err
}
`

// importerTenantDatabase creates the tables of ddl in a schema of their own
// at dsn, and a role row-level security holds. It returns the URL that
// connects as the role, and what runs a statement past row-level security.
func importerTenantDatabase(t *testing.T, dsn, ddl string) (string, func(string) string) {
	t.Helper()
	dir := t.TempDir()
	program, binary := filepath.Join(dir, "main.go"), filepath.Join(dir, "sql")
	if err := os.WriteFile(program, []byte(importerSQL), 0o644); err != nil {
		t.Fatal(err)
	}
	// The HTTP runtime's module has the driver.
	goCommand(t, testpaths.Local(t).HTTPRuntimeGo, "build", "-o", binary, program)
	schema := fmt.Sprintf("importer_tenants_%d", time.Now().UnixNano())
	role := schema + "_app"
	// A password, which a server off loopback asks of a role.
	const password = "importer_tenants_pw"
	sql := func(statement string) string {
		t.Helper()
		output, err := exec.Command(binary, dsn, schema+",public", statement).CombinedOutput()
		if err != nil {
			t.Fatalf("%.300s: %v\n%s", statement, err, output)
		}
		return string(output)
	}
	t.Cleanup(func() {
		sql("DROP SCHEMA IF EXISTS " + schema + " CASCADE")
		sql("DROP OWNED BY " + role + "; DROP ROLE " + role)
	})
	sql("CREATE ROLE " + role + " LOGIN PASSWORD '" + password + "' NOSUPERUSER NOBYPASSRLS")
	sql("CREATE SCHEMA " + schema)
	create, err := os.ReadFile(ddl)
	if err != nil {
		t.Fatal(err)
	}
	sql(string(create))
	for _, statement := range []string{
		"GRANT USAGE ON SCHEMA public, " + schema + " TO " + role,
		"GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA " + schema + " TO " + role,
		"GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA " + schema + " TO " + role,
		"GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA " + schema + " TO " + role,
		"ALTER ROLE " + role + " SET search_path TO " + schema + ", public",
	} {
		sql(statement)
	}
	as, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	as.User = url.UserPassword(role, password)
	return as.String(), sql
}

// waitFailed waits for an import that ends without being done, and returns
// its state and its problem's code.
func waitFailed(sql func(string) string) string {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if ended := sql("SELECT state || ' ' || problem_code FROM roster_import WHERE state NOT IN ('queued', 'running', 'done')"); ended != "" {
			return ended
		}
		time.Sleep(100 * time.Millisecond)
	}
	return ""
}

// importRun is what an import's read answers.
type importRun struct {
	ID, State                            string
	LineCount, Created, Updated, Refused float64
}

// importerUser is a signed-in user of a running server, at host when a host
// names their tenant.
type importerUser struct {
	*started
	host, token string
}

// signIn registers ada, which signs her in.
func (u importerUser) signIn(t *testing.T) importerUser {
	t.Helper()
	status, body := u.send(t, http.MethodPost, "/api/auth/register", strings.NewReader(`{"login": "ada@example.com", "name": "Ada", "password": "ada's password"}`), "application/json")
	var answer struct{ Data struct{ Token string } }
	if err := json.Unmarshal([]byte(body), &answer); err != nil || status != http.StatusOK || answer.Data.Token == "" {
		t.Fatalf("register = %d %s\n%s", status, body, u.out.String())
	}
	u.token = answer.Data.Token
	return u
}

// send sends one request as u, and returns the answer.
func (u importerUser) send(t *testing.T, method, path string, body io.Reader, contentType string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, u.base+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = u.host
	if u.token != "" {
		req.Header.Set("Authorization", "Bearer "+u.token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(answer)
}

// run is send of a request whose answer is an import.
func (u importerUser) run(t *testing.T, method, path string, body io.Reader, contentType string) importRun {
	t.Helper()
	status, text := u.send(t, method, path, body, contentType)
	var answer struct{ Data importRun }
	if err := json.Unmarshal([]byte(text), &answer); err != nil || status != http.StatusOK || answer.Data.ID == "" {
		t.Fatalf("%s %s = %d %s\n%s", method, path, status, text, u.out.String())
	}
	return answer.Data
}

// start uploads a file of players, and returns the import's id.
func (u importerUser) start(t *testing.T, content string) string {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("data", "{}"); err != nil {
		t.Fatal(err)
	}
	part, err := form.CreateFormFile("file", "players.csv")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, content); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	return u.run(t, http.MethodPost, "/api/player-imports", &body, form.FormDataContentType()).ID
}

// wait reads an import until it ends.
func (u importerUser) wait(t *testing.T, id string, worker *started) importRun {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		run := u.run(t, http.MethodGet, "/api/player-imports/"+id, nil, "")
		if run.State != "queued" && run.State != "running" {
			return run
		}
		if time.Now().After(deadline) {
			t.Fatalf("the import is still %s:\n%s", run.State, worker.out.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// startCommand is start of a server's command.
func startCommand(t *testing.T, cmd *exec.Cmd, env ...string) *started {
	t.Helper()
	port := freePort(t)
	s := startWorker(t, cmd, append(env, "PORT="+port)...)
	s.base = "http://127.0.0.1:" + port
	deadline := time.Now().Add(30 * time.Second)
	for {
		if resp, err := http.Get(s.base + "/healthz"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return s
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not answer /healthz:\n%s", cmd, s.out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// startWorker starts a command that serves no port.
func startWorker(t *testing.T, cmd *exec.Cmd, env ...string) *started {
	t.Helper()
	out := &syncBuilder{}
	s := &started{cmd: cmd, out: out}
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Signal(syscall.SIGKILL); _ = cmd.Wait() })
	return s
}

// stopWorker sends SIGTERM and checks the worker exits 0.
func (s *started) stopWorker(t *testing.T) {
	t.Helper()
	if err := s.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil || !strings.Contains(s.out.String(), `"msg":"worker started"`) {
			t.Errorf("the worker exited with %v after SIGTERM:\n%s", err, s.out.String())
		}
	case <-time.After(15 * time.Second):
		t.Errorf("the worker did not stop within 15s of SIGTERM:\n%s", s.out.String())
	}
}

func buildGoImporter(t *testing.T, _ naming.LocalPaths, _, out string) func(string) *exec.Cmd {
	binaries := t.TempDir()
	for _, deployable := range []string{importerServer, importerWorker} {
		dir := servergen.ServerDir(out, importerStack, deployable)
		goCommand(t, dir, "mod", "tidy")
		goCommand(t, dir, "vet", ".")
		goCommand(t, dir, "build", "-o", filepath.Join(binaries, deployable), ".")
	}
	return func(deployable string) *exec.Cmd { return exec.Command(filepath.Join(binaries, deployable)) }
}

func buildRustImporter(t *testing.T, _ naming.LocalPaths, _, out string) func(string) *exec.Cmd {
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust build")
	}
	target := rustTargetDir(t)
	// The file bucket is a feature of each entrypoint.
	cargoCommand(t, cargo, out, target, "clippy", "--workspace", "--features", "bucket-local", "--quiet", "--", "-D", "warnings")
	cargoCommand(t, cargo, out, target, "build", "--workspace", "--features", "bucket-local", "--quiet")
	return func(deployable string) *exec.Cmd { return exec.Command(filepath.Join(target, "debug", deployable)) }
}

func buildTypeScriptImporter(t *testing.T, paths naming.LocalPaths, repoRoot, out string) func(string) *exec.Cmd {
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, "bun not available")
	}
	installTypeScriptRuntime(t, bun, paths)
	install := exec.Command(bun, "install")
	install.Dir = out
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, "bun install failed at the output root (likely offline): "+string(output))
	}
	dirs := []string{naming.Default().TypeScriptImplementationDir(repoRoot, "roster-api")}
	for _, deployable := range []string{importerServer, importerWorker} {
		dirs = append(dirs, servergen.ServerDir(out, importerStack, deployable))
	}
	for _, dir := range dirs {
		check := exec.Command(filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc"), "--noEmit", "-p", "tsconfig.json")
		check.Dir = dir
		if output, err := check.CombinedOutput(); err != nil {
			t.Fatalf("tsc in %s: %v\n%s", dir, err, output)
		}
	}
	return func(deployable string) *exec.Cmd {
		cmd := exec.Command(bun, servergen.TypeScriptMainFile)
		cmd.Dir = servergen.ServerDir(out, importerStack, deployable)
		return cmd
	}
}
