package generator

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// audienceLevelsGoCases are the cases audienceLevelsGoTest runs, by name:
// the ones TestGeneratedAudienceLevelsEndToEnd holds the TypeScript server
// to (#1324), then the ORM's own.
var audienceLevelsGoCases = []string{
	"a reader reads the row and its conversation, and is refused each write with the level it lacks",
	"a commenter comments, resolves a thread and proposes a change, and may not change the row",
	"an editor changes and deletes the row, and may not change whom it is shared with",
	"its owner shares the row, and so does an editor who holds the permission to",
	"a row its caller does not read is not there, whatever the call",
	"a row everyone sees gives everyone the level it names, and the later ones to those it lists",
	"a row that inherits holds its parent's levels, and follows them through every folder between",
	"a create under a row, and a move there, needs its caller to be able to write that row",
	"a proposal asks for what its fields would ask of an update",
	"an agent run holds the level of whom it acts for, and reads alone where the row says so",
	"a reader reads the row's references and files, and an editor changes them",
	"a table with read and edit alone asks edit for a comment, and keeps its owner to its owner",
	"a row whose later level is not resolved stays with those who read it",
	"the repositories hold a create and an update of many rows to the rows they go under",
	"a context outside any operation, and the system actor, write every row",
}

// TestGoAudienceLevelsEndToEnd serves fixture-audience-levels-api as a Go
// server over fixture-audience-levels-db on the Postgres
// behaviorServerDatabaseEnv names, in a schema of its own, and holds it to
// the levels its tables' @audience lists (#1324). It skips without the
// database and in -short mode.
func TestGoAudienceLevelsEndToEnd(t *testing.T) {
	if os.Getenv(behaviorServerDatabaseEnv) == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the generated Go server's audience levels against Postgres")
	}
	runGoAudienceLevels(t, "postgres")
}

// TestGoAudienceLevelsEndToEndOnSQLite is TestGoAudienceLevelsEndToEnd over
// a SQLite file, fixture-audience-levels-db listing sqlite first. It needs
// no database server; it skips in -short mode.
func TestGoAudienceLevelsEndToEndOnSQLite(t *testing.T) {
	runGoAudienceLevels(t, "sqlite")
}

// runGoAudienceLevels builds the two fixtures as build-all does, the
// database listing dialect first and the API as a Go server, writes
// audienceLevelsGoTest into the generated API module and
// audienceLevelsPredicateGoTest into the ORM's, and runs both after go vet.
func runGoAudienceLevels(t *testing.T, dialect string) {
	if testing.Short() {
		t.Skip("skipping the generated Go server's audience levels in -short mode")
	}
	const database, api = "fixture-audience-levels-db", "fixture-audience-levels-api"
	outputRoot := t.TempDir()
	schemas := map[string]*ir.Schema{}
	configs := map[string]*schemaconfig.SchemaConfig{}
	for _, service := range []string{database, api} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		held := *cfg
		held.Outputs = maps.Clone(cfg.Outputs)
		schemas[service], configs[service] = schema, &held
	}
	configs[database].Outputs["sql"] = map[string]any{"dialects": []any{dialect, map[string]string{"postgres": "sqlite", "sqlite": "postgres"}[dialect]}}
	configs[api].Outputs["types"] = map[string]any{"go": map[string]any{"enabled": true}}
	for _, service := range []string{database, api} {
		result, err := Run(schemas[service], configs[service], Options{
			OutputRoot: outputRoot,
			Paths:      testpaths.Local(t),
			Naming:     naming.Default(),
			Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			LoadDependency: func(name string) (*ir.Schema, error) {
				if schema, ok := schemas[name]; ok {
					return schema, nil
				}
				return nil, fmt.Errorf("no fixture %s", name)
			},
			DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
				cfg, ok := configs[name]
				return cfg, ok
			},
			LoadDependencyConfig: func(name string) (*schemaconfig.SchemaConfig, error) {
				if cfg, ok := configs[name]; ok {
					return cfg, nil
				}
				return nil, fmt.Errorf("no fixture %s", name)
			},
		})
		if err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
		for _, warning := range result.Warnings {
			if strings.Contains(warning, "writes no handler") {
				t.Errorf("%s: %s", service, warning)
			}
		}
	}

	apiDir, ormDir := APIDir(outputRoot, api), ORMDir(outputRoot, database)
	if err := os.MkdirAll(filepath.Join(apiDir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	ddl, open := filepath.Join(apiDir, "testdata", "create.sql"), audienceLevelsGoOnPostgres
	if dialect == "sqlite" {
		open = audienceLevelsGoOnSQLite
		create, err := os.ReadFile(filepath.Join(SQLDir(outputRoot, database), SQLiteSubdir, "create.sql"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ddl, create, 0o644); err != nil {
			t.Fatal(err)
		}
	} else {
		pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, database), "create.sql"), ddl)
	}
	for path, content := range map[string]string{
		filepath.Join(apiDir, "levels_test.go"):           audienceLevelsGoTest,
		filepath.Join(apiDir, "levels_open_test.go"):      open,
		filepath.Join(ormDir, "levels_predicate_test.go"): audienceLevelsPredicateGoTest,
	} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), "CGO_LDFLAGS="+archiveLDFlags(t))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s in %s: %v\n%s", strings.Join(args, " "), filepath.Base(dir), err, out)
		}
		return string(out)
	}
	run(ormDir, "mod", "tidy")
	run(ormDir, "vet", ".")
	if out := run(ormDir, "test", "-count=1", "-v", "-run", "^TestLevelPredicate$", "."); !strings.Contains(out, "--- PASS: TestLevelPredicate ") {
		t.Errorf("the generated ORM's level predicate did not pass:\n%s", out)
	}
	run(apiDir, "mod", "tidy")
	run(apiDir, "vet", "./...")
	out := run(apiDir, "test", "-count=1", "-v", "-run", "^TestLevels$", "./...")
	t.Logf("generated API tests:\n%s", out)
	for _, name := range audienceLevelsGoCases {
		if want := "--- PASS: TestLevels/" + strings.ReplaceAll(name, " ", "_") + " "; !strings.Contains(out, want) {
			t.Errorf("the generated module's test did not pass %q", name)
		}
	}
}

// audienceLevelsPredicateGoTest runs in the generated ORM of
// fixture-audience-levels-db: the condition each dialect writes for a level
// of a table's @audience. One after read asks read too, comparing the same
// placeholders.
const audienceLevelsPredicateGoTest = `package orm

import (
	"context"
	"testing"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

func TestLevelPredicate(t *testing.T) {
	const reader = "00000000-0000-4000-8000-0000000000a1"
	user := access.Principal{Subject: reader, Kind: access.KindUser}
	run := access.Principal{Subject: "00000000-0000-4000-8000-0000000000b1", Kind: access.KindAgent, ActingFor: &access.ActingFor{Kind: access.KindUser, Subject: reader}}
	for _, c := range []struct {
		name             string
		caller           access.Principal
		table, need      string
		postgres, sqlite string
		args             int
	}{
		{"read", user, "Folder", accessRead,
			"(folder.effective_audience IS NULL OR folder.effective_audience && ARRAY[$1]::uuid[])",
			"(folder.effective_audience IS NULL OR EXISTS (SELECT 1 FROM json_each(folder.effective_audience) WHERE json_each.value IN (?1)))", 1},
		{"a level after read", user, "Folder", accessComment,
			"(folder.effective_audience IS NULL OR folder.effective_audience && ARRAY[$1]::uuid[]) AND (folder.effective_comment IS NULL OR folder.effective_comment && ARRAY[$1]::uuid[])",
			"(folder.effective_audience IS NULL OR EXISTS (SELECT 1 FROM json_each(folder.effective_audience) WHERE json_each.value IN (?1))) AND (folder.effective_comment IS NULL OR EXISTS (SELECT 1 FROM json_each(folder.effective_comment) WHERE json_each.value IN (?1)))", 1},
		{"a level the table does not list", user, "Sheet", accessComment,
			"(sheet.effective_audience IS NULL OR sheet.effective_audience && ARRAY[$1]::uuid[]) AND (sheet.effective_edit IS NULL OR sheet.effective_edit && ARRAY[$1]::uuid[])",
			"(sheet.effective_audience IS NULL OR EXISTS (SELECT 1 FROM json_each(sheet.effective_audience) WHERE json_each.value IN (?1))) AND (sheet.effective_edit IS NULL OR EXISTS (SELECT 1 FROM json_each(sheet.effective_edit) WHERE json_each.value IN (?1)))", 1},
		{"no caller", access.Principal{}, "Folder", accessEdit,
			"folder.effective_audience IS NULL AND folder.effective_edit IS NULL",
			"folder.effective_audience IS NULL AND folder.effective_edit IS NULL", 0},
		{"an agent run", run, "Folder", accessEdit,
			"(folder.effective_audience IS NULL OR folder.effective_audience && ARRAY[$1, $2]::uuid[]) AND (folder.effective_edit IS NULL OR folder.effective_edit && ARRAY[$1, $2]::uuid[]) AND folder.effective_agents = 'followRole'",
			"(folder.effective_audience IS NULL OR EXISTS (SELECT 1 FROM json_each(folder.effective_audience) WHERE json_each.value IN (?1, ?2))) AND (folder.effective_edit IS NULL OR EXISTS (SELECT 1 FROM json_each(folder.effective_edit) WHERE json_each.value IN (?1, ?2))) AND folder.effective_agents = 'followRole'", 2},
	} {
		ctx := WithPrincipal(context.Background(), c.caller)
		var args []any
		n := 0
		if got := accessConditionsAt(ctx, c.table, &args, &n, c.need); len(got) != 1 || got[0] != c.postgres || len(args) != c.args || n != c.args {
			t.Errorf("%s on Postgres: %q, args %v, want %q", c.name, got, args, c.postgres)
		}
		args = nil
		if got := sqliteAccessConditionsAt(ctx, c.table, &args, c.need); len(got) != 1 || got[0] != c.sqlite || len(args) != c.args {
			t.Errorf("%s on SQLite: %q, args %v, want %q", c.name, got, args, c.sqlite)
		}
	}
}
`

// audienceLevelsGoOnPostgres and audienceLevelsGoOnSQLite open the ORM of
// fixture-audience-levels-db holding the build's create.sql, on a Postgres
// schema of its own or a SQLite file, with a way to leave the later levels
// of the folder named unresolved, as a migration that adds them does: past
// the triggers that resolve a row's levels when it is written.
const audienceLevelsGoOnPostgres = `package fixtureaudiencelevelsapi_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	orm "example.com/schemas/orm/fixture-audience-levels-db"
)

func openDatabase(t *testing.T) (orm.DatabaseInterface, func(folder string)) {
	t.Helper()
	ctx := context.Background()
	target := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	admin, err := pgxpool.New(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("levels_go_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	cfg, err := pgxpool.ParseConfig(target)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ddl, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(ddl)); err != nil {
		pool.Close()
		t.Fatalf("apply create.sql: %v", err)
	}
	db, err := orm.ConnectWithPool(pool)
	if err != nil {
		pool.Close()
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db, func(folder string) {
		t.Helper()
		if _, err := pool.Exec(ctx, "ALTER TABLE folder DISABLE TRIGGER USER"); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, "UPDATE folder SET effective_comment = NULL, effective_edit = NULL WHERE name = $1", folder); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, "ALTER TABLE folder ENABLE TRIGGER USER"); err != nil {
			t.Fatal(err)
		}
	}
}
`

const audienceLevelsGoOnSQLite = `package fixtureaudiencelevelsapi_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	orm "example.com/schemas/orm/fixture-audience-levels-db"
)

func openDatabase(t *testing.T) (orm.DatabaseInterface, func(folder string)) {
	t.Helper()
	ctx := context.Background()
	raw, err := sql.Open("sqlite", orm.SQLiteDSN(filepath.Join(t.TempDir(), "levels.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	ddl, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
		t.Fatalf("the SQLite DDL: %v", err)
	}
	db, err := orm.OpenSQLite(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	return db, func(folder string) {
		t.Helper()
		rows, err := raw.QueryContext(ctx, "SELECT name, sql FROM sqlite_master WHERE type = 'trigger' AND tbl_name = 'folder'")
		if err != nil {
			t.Fatal(err)
		}
		triggers := map[string]string{}
		for rows.Next() {
			var name, create string
			if err := rows.Scan(&name, &create); err != nil {
				t.Fatal(err)
			}
			triggers[name] = create
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		for name := range triggers {
			if _, err := raw.ExecContext(ctx, "DROP TRIGGER "+name); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := raw.ExecContext(ctx, "UPDATE folder SET effective_comment = NULL, effective_edit = NULL WHERE name = ?1", folder); err != nil {
			t.Fatal(err)
		}
		for _, create := range triggers {
			if _, err := raw.ExecContext(ctx, create); err != nil {
				t.Fatal(err)
			}
		}
	}
}
`

// audienceLevelsGoTest runs in the generated module of
// fixture-audience-levels-api: audience_levels_runtime.test.ts's cases over
// the generated routes, then the ORM's own. A request names its caller in
// its Authorization header: <subject>:<permissions> is a user holding those
// permissions, and agent=<subject>/<for>:<permissions> an agent run acting
// for the user <for>.
const audienceLevelsGoTest = `package fixtureaudiencelevelsapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	rules "github.com/parable-work/superschematic/runtime/rules/go"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"go.uber.org/zap"

	api "example.com/schemas/api/fixture-audience-levels-api"
	orm "example.com/schemas/orm/fixture-audience-levels-db"
	dbtypes "example.com/schemas/types/go/fixture-audience-levels-db"
)

type object = map[string]any

func uuid(last string) dbtypes.IdentityUUID {
	id, err := orm.ParseUserID("00000000-0000-4000-8000-0000000000" + last)
	if err != nil {
		panic(err)
	}
	return id
}

var (
	ownerID, readerID, commenterID, editorID, strangerID = uuid("a1"), uuid("a2"), uuid("a3"), uuid("a4"), uuid("a5")
	owner, reader, commenter, editor, stranger           = ownerID.String(), readerID.String(), commenterID.String(), editorID.String(), strangerID.String()
	runID                                                = uuid("b1").String()
	// nowhere is a key no row holds.
	nowhere = uuid("ff").String()
)

func callers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := session.BearerToken(r.Header)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		who, held, _ := strings.Cut(token, ":")
		var permissions []string
		if held != "" {
			permissions = strings.Split(held, ",")
		}
		caller := session.Caller{Subject: who, Kind: access.KindUser}
		if rest, isAgent := strings.CutPrefix(who, "agent="); isAgent {
			subject, forWhom, _ := strings.Cut(rest, "/")
			caller = session.Caller{Subject: subject, Kind: access.KindAgent, ActingFor: &access.ActingFor{Kind: access.KindUser, Subject: forWhom}}
		}
		ctx := session.ContextWithCaller(r.Context(), caller)
		ctx = session.ContextWithRoles(ctx, []session.Role{{Name: "test", Permissions: permissions}})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

type answer struct {
	status int
	body   object
}

type server struct{ base string }

// call is a request as the caller the credential names.
func (s server) call(t *testing.T, method, path, as string, body any) answer {
	t.Helper()
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		payload = bytes.NewReader(encoded)
	}
	request, err := http.NewRequest(method, s.base+"/api/"+path, payload)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("Authorization", "Bearer "+as)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	out := answer{status: response.StatusCode}
	raw, _ := io.ReadAll(response.Body)
	if err := json.Unmarshal(raw, &out.body); err != nil {
		t.Fatalf("%s %s: %d %s", method, path, out.status, raw)
	}
	return out
}

// ok is the data of a call that succeeds.
func (s server) ok(t *testing.T, method, path, as string, body any) object {
	t.Helper()
	got := s.call(t, method, path, as, body)
	data, _ := got.body["data"].(map[string]any)
	if got.status != http.StatusOK {
		t.Fatalf("%s %s as %s: %d %v, want a 200", method, path, as, got.status, got.body)
	}
	return data
}

// lacks asserts a call is refused to a caller who reads the row and lacks
// needs on it.
func (s server) lacks(t *testing.T, needs, method, path, as string, body any) {
	t.Helper()
	got := s.call(t, method, path, as, body)
	details, _ := got.body["details"].(map[string]any)
	if got.status != http.StatusForbidden || got.body["code"] != "forbidden" || details["needs"] != needs {
		t.Errorf("%s %s as %s: %d %v, want 403 forbidden that needs %s", method, path, as, got.status, got.body, needs)
	}
}

// absent asserts a call is answered as one on a row that is not there.
func (s server) absent(t *testing.T, method, path, as string, body any) {
	t.Helper()
	got := s.call(t, method, path, as, body)
	if got.status != http.StatusNotFound || got.body["code"] != "not_found" || got.body["details"] != nil {
		t.Errorf("%s %s as %s: %d %v, want 404 not_found", method, path, as, got.status, got.body)
	}
}

// said is all an answer says but its request's id.
func said(a answer) string {
	body := object{}
	for key, value := range a.body {
		if key != "requestId" && key != "instance" {
			body[key] = value
		}
	}
	out, _ := json.Marshal([]any{a.status, body})
	return string(out)
}

// act is an operation of a behavior of a document.
func act(document object, operation string) string {
	return "document/" + document["id"].(string) + "/" + operation
}

func is(t *testing.T, what string, got, want any) {
	t.Helper()
	if got != want {
		t.Errorf("%s: %v, want %v", what, got, want)
	}
}

// needs is what err, a write's of the ORM, says its caller lacks.
func needs(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		return "nothing"
	}
	var refused *orm.AccessRefusedError
	if !errors.As(err, &refused) || !errors.Is(err, orm.ErrAccessRefused) || errors.Is(err, orm.ErrNotFound) {
		return err.Error()
	}
	return refused.Needs
}

// empty is the SHA-256 of no bytes, which every file here holds.
const empty = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// files is a bucket that holds an empty object of every name.
type files struct{}

func (files) SignedURL(_ context.Context, name, _ string, _ time.Duration, _ string) (string, error) {
	return "https://files.example.com/" + name, nil
}

func (files) Open(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(nil)), nil
}

func (files) Delete(context.Context, string) error { return nil }

func p[T any](value T) *T { return &value }

func ids(list ...dbtypes.IdentityUUID) *[]dbtypes.IdentityUUID { return &list }

func TestLevels(t *testing.T) {
	db, unresolve := openDatabase(t)
	router := chi.NewRouter()
	router.Use(callers)
	if err := api.RegisterRoutes(router, api.Config{DB: db, Attachments: files{}, Logger: zap.NewNop()}); err != nil {
		t.Fatal(err)
	}
	listening := httptest.NewServer(router)
	t.Cleanup(listening.Close)
	s := server{base: listening.URL}
	system := orm.AsSystem(context.Background())
	as := func(subject string) context.Context {
		return orm.WithPrincipal(context.Background(), access.Principal{Subject: subject, Kind: access.KindUser})
	}
	key := func(row object) dbtypes.IdentityUUID {
		t.Helper()
		id, err := orm.ParseUserID(row["id"].(string))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	documents, folders, sheets := db.GetDocumentRepository(), db.GetFolderRepository(), db.GetSheetRepository()
	setDocument := func(t *testing.T, row object, update *orm.DocumentUpdate) {
		t.Helper()
		if _, err := documents.UpdateOne(system, key(row), update); err != nil {
			t.Fatal(err)
		}
	}

	// The folder every case shares, whose documents inherit what it holds.
	folder := s.ok(t, "POST", "folders", owner, object{"name": "Shared", "audience": "named", "audienceNamed": []string{reader}, "audienceComment": []string{commenter}, "audienceEdit": []string{editor}})
	folderID := folder["id"].(string)
	newDocument := func(t *testing.T, title string) object {
		t.Helper()
		return s.ok(t, "POST", "documents", owner, object{"folderId": folderID, "title": title})
	}
	at := func(document object) string { return "documents/" + document["id"].(string) }
	in := func(folder object) string { return "folders/" + folder["id"].(string) }

	t.Run("a reader reads the row and its conversation, and is refused each write with the level it lacks", func(t *testing.T) {
		document := newDocument(t, "Read")
		is(t, "the title", s.ok(t, "GET", at(document), reader, nil)["title"], "Read")
		s.ok(t, "POST", act(document, "comments/post"), owner, object{"body": "Hello"})
		messages, _ := s.ok(t, "POST", act(document, "comments/list-messages"), reader, object{})["items"].([]any)
		is(t, "the messages", len(messages), 1)
		// Its own state on the row, which asks no more than reading it.
		s.ok(t, "POST", act(document, "comments/mark-read"), reader, object{"upTo": 1})
		s.lacks(t, "comment", "POST", act(document, "comments/post"), reader, object{"body": "Mine"})
		s.lacks(t, "comment", "POST", act(document, "revisions/propose"), reader, object{"patch": object{"title": "Mine"}})
		s.lacks(t, "edit", "PATCH", at(document), reader, object{"title": "Mine"})
		s.lacks(t, "edit", "DELETE", at(document), reader, nil)
		is(t, "the title after", s.ok(t, "GET", at(document), reader, nil)["title"], "Read")
	})

	t.Run("a commenter comments, resolves a thread and proposes a change, and may not change the row", func(t *testing.T) {
		document := newDocument(t, "Comment")
		s.ok(t, "POST", act(document, "comments/post"), owner, object{"body": "Thread"})
		s.ok(t, "POST", act(document, "comments/post"), commenter, object{"body": "A thought"})
		s.ok(t, "POST", act(document, "comments/resolve"), commenter, object{"thread": 2})
		// Comments' own rule stands beside the level: another's thread is
		// resolved by a holder of its resolvePermission.
		is(t, "another's thread", s.call(t, "POST", act(document, "comments/resolve"), commenter, object{"thread": 1}).status, 409)
		s.ok(t, "POST", act(document, "comments/resolve"), commenter+":library.resolve", object{"thread": 1})
		s.lacks(t, "comment", "POST", act(document, "comments/reopen"), reader+":library.resolve", object{"thread": 1})
		s.ok(t, "POST", act(document, "revisions/propose"), commenter, object{"patch": object{"title": "Better"}})
		is(t, "the title", s.ok(t, "GET", at(document), commenter, nil)["title"], "Comment")
		s.lacks(t, "edit", "PATCH", at(document), commenter, object{"title": "Mine"})
		s.lacks(t, "edit", "DELETE", at(document), commenter, nil)
		// operationLevels raises pin, whose declaration asks for comment.
		s.lacks(t, "edit", "POST", act(document, "comments/pin"), commenter, object{"message": 1})
		s.ok(t, "POST", act(document, "comments/pin"), editor, object{"message": 1})
	})

	t.Run("an editor changes and deletes the row, and may not change whom it is shared with", func(t *testing.T) {
		document := newDocument(t, "Edit")
		is(t, "the title", s.ok(t, "PATCH", at(document), editor, object{"title": "Edited"})["title"], "Edited")
		s.ok(t, "DELETE", at(document), editor, nil)
		s.absent(t, "GET", at(document), owner, nil)
		s.lacks(t, "share", "PATCH", in(folder), editor, object{"audience": "everyone"})
		s.lacks(t, "share", "PATCH", in(folder), editor, object{"audienceEdit": []string{editor, stranger}})
		s.lacks(t, "share", "PATCH", in(folder), editor, object{"audienceEveryone": "edit"})
		// A value the row holds already is no change, so an editor may write
		// back the row it read.
		same := s.ok(t, "PATCH", in(folder), editor, object{"name": "Shared by name", "audience": "named", "audienceEveryone": "read", "audienceEdit": []string{editor}})
		is(t, "the name", same["name"], "Shared by name")
		// A delta may change the list whatever it holds.
		_, err := folders.UpdateOne(as(editor), key(folder), &orm.FolderUpdate{AudienceEditAdd: []dbtypes.IdentityUUID{editorID}})
		is(t, "a delta", needs(t, err), "share")
	})

	t.Run("its owner shares the row, and so does an editor who holds the permission to", func(t *testing.T) {
		own := s.ok(t, "POST", "folders", owner, object{"name": "Own", "audience": "named", "audienceEdit": []string{editor}})
		s.absent(t, "PATCH", in(own), reader, object{"name": "Mine"})
		s.ok(t, "PATCH", in(own), owner, object{"audienceNamed": []string{reader}})
		s.lacks(t, "edit", "PATCH", in(own), reader, object{"name": "Mine"})
		s.ok(t, "PATCH", in(own), editor+":library.share", object{"audienceNamed": []string{reader}, "audienceComment": []string{commenter}})
		s.lacks(t, "edit", "PATCH", in(own), commenter, object{"name": "Mine"})
		// The permission changes nothing of what a caller may do with the row.
		s.lacks(t, "edit", "PATCH", in(own), commenter+":library.share", object{"audienceEdit": []string{commenter}})
	})

	t.Run("a row its caller does not read is not there, whatever the call", func(t *testing.T) {
		document := newDocument(t, "Hidden")
		items, _ := s.ok(t, "GET", "documents?limit=100", stranger, nil)["items"].([]any)
		for _, item := range items {
			if item.(map[string]any)["title"] == "Hidden" {
				t.Error("a stranger lists the row")
			}
		}
		id := document["id"].(string)
		for _, c := range []struct {
			method, path string
			body         any
		}{
			{"GET", at(document), nil},
			{"PATCH", at(document), object{"title": "Mine"}},
			{"DELETE", at(document), nil},
			{"POST", act(document, "comments/post"), object{"body": "Mine"}},
			{"POST", act(document, "comments/list-messages"), object{}},
			{"POST", act(document, "revisions/propose"), object{"patch": object{"title": "Mine"}}},
		} {
			kept := s.call(t, c.method, c.path, stranger, c.body)
			missing := s.call(t, c.method, strings.ReplaceAll(c.path, id, nowhere), stranger, c.body)
			is(t, c.method+" "+c.path, kept.status, 404)
			is(t, c.method+" "+c.path, strings.ReplaceAll(said(kept), id, nowhere), said(missing))
		}
	})

	t.Run("a row everyone sees gives everyone the level it names, and the later ones to those it lists", func(t *testing.T) {
		open := s.ok(t, "POST", "documents", owner, object{"title": "Open", "audience": "everyone"})
		s.ok(t, "GET", at(open), stranger, nil)
		s.lacks(t, "comment", "POST", act(open, "comments/post"), stranger, object{"body": "Hi"})
		setDocument(t, open, &orm.DocumentUpdate{AudienceEveryone: p("comment")})
		s.ok(t, "POST", act(open, "comments/post"), stranger, object{"body": "Hi"})
		s.lacks(t, "edit", "PATCH", at(open), stranger, object{"title": "Mine"})
		setDocument(t, open, &orm.DocumentUpdate{AudienceEdit: ids(editorID)})
		s.ok(t, "PATCH", at(open), editor, object{"title": "Open to editors"})
		setDocument(t, open, &orm.DocumentUpdate{AudienceEveryone: p("edit")})
		s.ok(t, "PATCH", at(open), stranger, object{"title": "Open to all"})
	})

	t.Run("a row that inherits holds its parent's levels, and follows them through every folder between", func(t *testing.T) {
		outer := s.ok(t, "POST", "folders", owner, object{"name": "Outer", "audience": "named", "audienceNamed": []string{reader}})
		inner := s.ok(t, "POST", "folders", owner, object{"name": "Inner", "parentId": outer["id"], "audience": "inherit"})
		document := s.ok(t, "POST", "documents", owner, object{"folderId": inner["id"], "title": "Deep"})
		s.lacks(t, "edit", "PATCH", at(document), reader, object{"title": "Mine"})
		// Only a later level changes: who reads the row stays as it was.
		s.ok(t, "PATCH", in(outer), owner, object{"audienceComment": []string{reader}})
		s.ok(t, "POST", act(document, "comments/post"), reader, object{"body": "Now I may"})
		s.ok(t, "PATCH", in(outer), owner, object{"audienceComment": []string{}, "audienceEdit": []string{reader}})
		s.ok(t, "PATCH", at(document), reader, object{"title": "Deeper"})
		s.ok(t, "PATCH", in(outer), owner, object{"audienceEdit": []string{}})
		s.lacks(t, "edit", "PATCH", at(document), reader, object{"title": "Mine"})
		s.ok(t, "PATCH", in(outer), owner, object{"audienceNamed": []string{}})
		s.absent(t, "GET", at(document), reader, nil)
	})

	t.Run("a create under a row, and a move there, needs its caller to be able to write that row", func(t *testing.T) {
		under := in(folder) + "/documents"
		is(t, "by the body", s.ok(t, "POST", "documents", editor, object{"folderId": folderID, "title": "By an editor"})["folderId"], folderID)
		is(t, "by the path", s.ok(t, "POST", under, editor, object{"title": "By an editor, by the path"})["folderId"], folderID)
		for _, as := range []string{reader, commenter} {
			s.lacks(t, "edit", "POST", "documents", as, object{"folderId": folderID, "title": "Mine"})
			s.lacks(t, "edit", "POST", under, as, object{"title": "Mine"})
		}
		// A folder its caller does not see is answered as one that is not
		// there, in the words of the reference the body or the path makes.
		for _, c := range []struct {
			path   string
			body   func(id string) object
			status int
		}{
			{"documents", func(id string) object { return object{"folderId": id, "title": "Mine"} }, 400},
			{under, func(string) object { return object{"title": "Mine"} }, 404},
			{"folders", func(id string) object { return object{"parentId": id, "name": "Mine"} }, 400},
		} {
			kept := s.call(t, "POST", c.path, stranger, c.body(folderID))
			missing := s.call(t, "POST", strings.ReplaceAll(c.path, folderID, nowhere), stranger, c.body(nowhere))
			is(t, "POST "+c.path, kept.status, c.status)
			is(t, "POST "+c.path, strings.ReplaceAll(said(kept), folderID, nowhere), said(missing))
			if !strings.Contains(said(kept), "names no Folder") && !strings.Contains(said(kept), "Folder not found") {
				t.Errorf("POST %s: %s", c.path, said(kept))
			}
		}
		mine := s.ok(t, "POST", "documents", reader, object{"title": "A reader's own", "audience": "private"})
		s.lacks(t, "edit", "PATCH", at(mine), reader, object{"folderId": folderID})
		hidden := s.ok(t, "POST", "folders", stranger, object{"name": "A stranger's"})["id"].(string)
		kept := s.call(t, "PATCH", at(mine), reader, object{"folderId": hidden})
		is(t, "a move to a hidden folder", kept.status, 400)
		is(t, "a move to a hidden folder", said(kept), said(s.call(t, "PATCH", at(mine), reader, object{"folderId": nowhere})))
		theirs := s.ok(t, "POST", "documents", editor, object{"title": "An editor's own", "audience": "private"})
		is(t, "a move", s.ok(t, "PATCH", at(theirs), editor, object{"folderId": folderID})["folderId"], folderID)
		if left, err := countOf(documents, system, &orm.DocumentFilter{Title: &orm.StringFilter{Eq: p("Mine")}}); err != nil || left != 0 {
			t.Errorf("the refused rows kept: %d, %v", left, err)
		}
	})

	t.Run("a proposal asks for what its fields would ask of an update", func(t *testing.T) {
		document := newDocument(t, "Proposed")
		propose := act(document, "revisions/propose")
		s.lacks(t, "share", "POST", propose, commenter, object{"patch": object{"audience": "everyone"}})
		s.lacks(t, "share", "POST", propose, commenter, object{"patch": object{"audienceEdit": []string{commenter}}})
		elsewhere := s.ok(t, "POST", "folders", owner, object{"name": "Elsewhere", "audience": "named", "audienceNamed": []string{commenter}})
		s.lacks(t, "edit", "POST", propose, commenter, object{"patch": object{"folderId": elsewhere["id"]}})
		hidden := s.ok(t, "POST", "folders", stranger, object{"name": "A stranger's"})["id"].(string)
		kept := s.call(t, "POST", propose, commenter, object{"patch": object{"folderId": hidden}})
		is(t, "a hidden folder", kept.status, 404)
		is(t, "a hidden folder", said(kept), said(s.call(t, "POST", propose, commenter, object{"patch": object{"folderId": nowhere}})))
		// What the row holds already is no change.
		s.ok(t, "POST", propose, commenter, object{"patch": object{"title": "Better", "folderId": folderID, "audience": "inherit"}})
		s.ok(t, "POST", propose, owner, object{"patch": object{"audience": "private"}})
	})

	t.Run("an agent run holds the level of whom it acts for, and reads alone where the row says so", func(t *testing.T) {
		document := newDocument(t, "For agents")
		forCommenter, forEditor := "agent="+runID+"/"+commenter, "agent="+runID+"/"+editor
		s.ok(t, "POST", act(document, "comments/post"), forCommenter, object{"body": "On behalf"})
		s.lacks(t, "edit", "PATCH", at(document), forCommenter, object{"title": "Mine"})
		s.ok(t, "PATCH", at(document), forEditor, object{"title": "By an agent"})
		setDocument(t, document, &orm.DocumentUpdate{AgentAccess: p("readOnly")})
		s.ok(t, "GET", at(document), forEditor, nil)
		s.lacks(t, "edit", "PATCH", at(document), forEditor, object{"title": "Again"})
		s.lacks(t, "comment", "POST", act(document, "comments/post"), forEditor, object{"body": "Again"})
	})

	t.Run("a reader reads the row's references and files, and an editor changes them", func(t *testing.T) {
		document, other := newDocument(t, "With files"), newDocument(t, "Referred to")
		own := s.ok(t, "POST", "documents", reader, object{"title": "Its own", "audience": "private"})
		row := func(document object) string { return "document/" + document["id"].(string) }
		to := func(document object) object { return object{"table": "Document", "key": document["id"]} }
		begin := object{"name": "notes.txt", "mediaType": "text/plain", "size": 0, "sha256": empty}
		upload := func(document object, as string) string {
			t.Helper()
			return s.ok(t, "POST", row(document)+"/files", as, begin)["attachment"].(object)["id"].(string)
		}
		listed := func(path, as string) []any {
			t.Helper()
			got := s.call(t, "GET", path, as, nil)
			list, _ := got.body["data"].([]any)
			if got.status != http.StatusOK || len(list) != 1 {
				t.Errorf("GET %s as %s: %d %v, want one", path, as, got.status, got.body)
			}
			return list
		}
		file := upload(document, editor)
		held := row(document) + "/files/" + file
		s.ok(t, "POST", held+"/complete", editor, nil)
		pending := row(document) + "/files/" + upload(document, editor)
		s.ok(t, "POST", row(document)+"/references", editor, object{"to": to(other)})
		writes := []struct {
			method, path string
			body         any
		}{
			{"POST", row(document) + "/references", object{"to": to(other), "role": "about"}},
			{"POST", row(document) + "/references/remove", object{"to": to(other)}},
			{"POST", row(document) + "/files", begin},
			{"POST", pending + "/complete", nil},
			{"PATCH", held + "/caption", object{"caption": "Mine"}},
			{"POST", held + "/file", object{"to": to(own)}},
			{"POST", held + "/file", object{"to": to(own), "move": true}},
			{"DELETE", held, nil},
		}
		for _, as := range []string{reader, commenter} {
			listed(row(document)+"/references", as)
			listed(row(document)+"/files", as)
			s.ok(t, "GET", held, as, nil)
			for _, write := range writes {
				s.lacks(t, "edit", write.method, write.path, as, write.body)
			}
		}
		for _, write := range writes {
			s.absent(t, write.method, write.path, stranger, write.body)
		}
		// A row its caller may write points at one it reads, and files
		// nothing onto it.
		s.ok(t, "POST", row(own)+"/references", reader, object{"to": to(document)})
		mine := row(own) + "/files/" + upload(own, reader)
		s.ok(t, "POST", mine+"/complete", reader, nil)
		s.lacks(t, "edit", "POST", mine+"/file", reader, object{"to": to(document)})
		// An agent run writes no more than the row lets one.
		setDocument(t, document, &orm.DocumentUpdate{AgentAccess: p("readOnly")})
		s.lacks(t, "edit", "PATCH", held+"/caption", "agent="+runID+"/"+editor, object{"caption": "Mine"})
		listed(row(document)+"/references", editor)
		if list := listed(row(document)+"/files", editor); len(list) == 1 {
			if caption := list[0].(object)["caption"]; caption != nil && caption != "" {
				t.Errorf("the file's caption is %v, want none", caption)
			}
		}
		is(t, "an editor's caption", s.ok(t, "PATCH", held+"/caption", editor, object{"caption": "Theirs"})["caption"], "Theirs")
		s.ok(t, "POST", pending+"/complete", editor, nil)
		s.ok(t, "POST", held+"/file", editor, object{"to": to(other)})
		s.ok(t, "POST", row(document)+"/references/remove", editor, object{"to": to(other)})
		if got := s.call(t, "DELETE", held, editor, nil); got.status != http.StatusOK {
			t.Errorf("an editor's removal: %d %v", got.status, got.body)
		}
	})

	t.Run("a table with read and edit alone asks edit for a comment, and keeps its owner to its owner", func(t *testing.T) {
		sheet, err := sheets.CreateOne(as(owner), &orm.SheetCreate{Owner: ownerID, Title: "Sheet", Audience: "named", AudienceNamed: *ids(readerID), AudienceEdit: *ids(editorID)})
		if err != nil {
			t.Fatal(err)
		}
		id := *sheet.Id
		_, err = sheets.Comments().Post(as(reader), id, orm.SheetCommentsPostParams{Body: "Hi"})
		is(t, "a reader's comment", needs(t, err), "edit")
		_, err = sheets.Comments().Post(orm.WithBehaviorCaller(as(editor), rules.Caller{Subject: editor}), id, orm.SheetCommentsPostParams{Body: "Hi"})
		is(t, "an editor's comment", needs(t, err), "nothing")
		_, err = sheets.UpdateOne(as(editor), id, &orm.SheetUpdate{Owner: p(editorID)})
		is(t, "an editor's change of the owner", needs(t, err), "share")
		_, err = sheets.UpdateMany(as(editor), &orm.SheetFilter{Title: &orm.StringFilter{Eq: p("Sheet")}}, &orm.SheetUpdate{Audience: p("everyone")})
		is(t, "an update of many", needs(t, err), "share")
		_, err = sheets.UpdateOne(as(owner), id, &orm.SheetUpdate{Owner: p(editorID), AudienceNamed: ids(readerID, ownerID)})
		is(t, "the owner's change", needs(t, err), "nothing")
	})

	t.Run("a row whose later level is not resolved stays with those who read it", func(t *testing.T) {
		row := s.ok(t, "POST", "folders", owner, object{"name": "Unresolved", "audience": "named", "audienceNamed": []string{reader}})
		unresolve("Unresolved")
		held, err := folders.GetOne(system, key(row), nil)
		if err != nil || held.EffectiveEdit != nil || len(held.EffectiveAudience) == 0 {
			t.Fatalf("the row: %+v, %v", held, err)
		}
		s.absent(t, "PATCH", in(row), stranger, object{"name": "Mine"})
		_, err = folders.UpdateOne(as(stranger), key(row), &orm.FolderUpdate{Name: p("Mine")})
		is(t, "a stranger's update", errors.Is(err, orm.ErrNotFound), true)
		is(t, "a reader's update", s.ok(t, "PATCH", in(row), reader, object{"name": "Resolved"})["name"], "Resolved")
	})

	t.Run("the repositories hold a create and an update of many rows to the rows they go under", func(t *testing.T) {
		in := &dbtypes.Folder{Id: p(key(folder))}
		own := func(title string) *orm.DocumentCreate { return &orm.DocumentCreate{Title: title, Audience: "private"} }
		under := func(title string) *orm.DocumentCreate { return &orm.DocumentCreate{Title: title, Folder: in} }
		var missing *orm.ParentNotFoundError
		_, err := documents.CreateMany(as(reader), []*orm.DocumentCreate{own("Batch"), under("Batch")})
		is(t, "a create of many documents", needs(t, err), "edit")
		_, err = documents.CreateMany(as(stranger), []*orm.DocumentCreate{own("Batch"), under("Batch")})
		is(t, "a create of many under a hidden folder", errors.As(err, &missing) && missing.Member == "folderId" && errors.Is(err, orm.ErrNotFound), true)
		if left, err := countOf(documents, system, &orm.DocumentFilter{Title: &orm.StringFilter{Eq: p("Batch")}}); err != nil || left != 0 {
			t.Errorf("the refused rows kept: %d, %v", left, err)
		}
		both := func() []*dbtypes.Folder {
			return []*dbtypes.Folder{
				{Name: "Batch", Audience: "private", AudienceEveryone: "read", AgentAccess: "followRole"},
				{Name: "Batch", Audience: "private", AudienceEveryone: "read", AgentAccess: "followRole", Parent: in},
			}
		}
		_, err = folders.CreateMany(as(reader), both())
		is(t, "a create of many folders", needs(t, err), "edit")
		made, err := folders.CreateMany(as(editor), both())
		if err != nil || len(made) != 2 {
			t.Errorf("an editor's create of many: %v, %v", made, err)
		}
		batch := &orm.FolderFilter{Name: &orm.StringFilter{Eq: p("Batch")}}
		_, err = folders.UpdateMany(as(reader), batch, &orm.FolderUpdate{ParentID: p(key(folder))})
		is(t, "a move of many", needs(t, err), "edit")
		_, err = folders.UpdateMany(as(stranger), batch, &orm.FolderUpdate{ParentID: p(key(folder))})
		is(t, "a move of many to a hidden folder", errors.As(err, &missing), true)
		_, err = folders.UpdateMany(as(editor), batch, &orm.FolderUpdate{ParentID: p(key(folder))})
		is(t, "an editor's move of many", needs(t, err), "nothing")
		_, err = folders.UpdateMany(as(editor), batch, &orm.FolderUpdate{Audience: p("inherit")})
		is(t, "a change of whom many are shared with", needs(t, err), "share")
		holds := orm.WithPermissions(as(editor), func(permission string) bool { return permission == "library.share" })
		_, err = folders.UpdateMany(holds, batch, &orm.FolderUpdate{Audience: p("inherit")})
		is(t, "a holder's change of whom many are shared with", needs(t, err), "nothing")
		// An operation's caller is a new one: it holds nothing the last held.
		_, err = folders.UpdateMany(orm.WithPrincipal(holds, access.Principal{Subject: editor, Kind: access.KindUser}), batch, &orm.FolderUpdate{Audience: p("inherit")})
		is(t, "another operation", needs(t, err), "share")
	})

	t.Run("a context outside any operation, and the system actor, write every row", func(t *testing.T) {
		for _, ctx := range []context.Context{orm.WithUserID(context.Background(), strangerID), orm.WithUserID(system, strangerID)} {
			made, err := documents.CreateOne(ctx, &orm.DocumentCreate{Title: "By no caller", Folder: &dbtypes.Folder{Id: p(key(folder))}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := documents.UpdateOne(ctx, *made.Id, &orm.DocumentUpdate{Title: p("Changed"), Audience: p("private"), AudienceEdit: ids(editorID)}); err != nil {
				t.Error(err)
			}
			if _, err := folders.UpdateOne(ctx, key(folder), &orm.FolderUpdate{AudienceEdit: ids(editorID)}); err != nil {
				t.Error(err)
			}
		}
		if !slices.Contains(folderNames(t, folders, system), "Shared by name") {
			t.Error("the system actor reads every folder")
		}
	})
}

func countOf(documents orm.DocumentRepositoryInterface, ctx context.Context, filter *orm.DocumentFilter) (int, error) {
	rows, _, err := documents.FindMany(ctx, filter, &orm.DocumentFindOptions{Fields: orm.DocumentFields{}.All(), Limit: 100})
	return len(rows), err
}

func folderNames(t *testing.T, folders orm.FolderRepositoryInterface, ctx context.Context) []string {
	t.Helper()
	rows, _, err := folders.FindMany(ctx, nil, &orm.FolderFindOptions{Fields: orm.FolderFields{}.All(), Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, row := range rows {
		out = append(out, row.Name)
	}
	return out
}
`
