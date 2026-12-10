package generator

import (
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

// tableOperationCases are the cases tableOperationsTest runs, by name: the
// end-to-end scenario the generated Go server's table operations are held
// to (D106), which the TypeScript server's are held to as well.
var tableOperationCases = []string{
	"the interface holds only the operation the project writes",
	"a team is created, read and listed a page at a time",
	"a second team of one key is a conflict",
	"members are created and listed",
	"an issue is created under its team with the table's defaults and the caller's stamp",
	"an issue is read, and a guest reads only the guest view",
	"a parent that does not exist, or is another row's, is not found",
	"a foreign key that names no row is refused at its member",
	"a list pages by cursor in each sort",
	"a list sorts by a field that may be null, its nulls last either way",
	"a list searches its search fields",
	"a list filters by a field of each kind",
	"a cursor that names no row is refused",
	"an update sets the members the body holds",
	"an update tells a member left out from a null",
	"a null for a column that may not be null is refused at its member",
	"an update of no member writes nothing",
	"a delete keeps the row, stamped, and every operation leaves it out",
	"a comment is created under its issue and deleted for good",
	"an operation under a soft-deleted parent is not found",
	"a route requires its caller and its permission",
	"a write that records its caller and has none is unauthorized",
	"a row rule keeps each caller to the rows that name them",
	"a row rule on a list of ids keeps out who is not in it",
	"a list operation adds and removes the caller, idempotently",
	"a list operation adds and removes a member with max, row rule and concurrency",
	"a merge folds one label into another and answers the label that stays",
	"a merge of a label that is not there, or into one, is not found, and one into itself is a conflict",
	"the operation the project writes reaches its implementation",
}

// TestTableOperationsGoServerServesItsTables builds fixture-tracker-db and
// fixture-tracker-api as build-all does, then writes tableOperationsTest
// into the generated API module and runs it, after go vet: the generated
// Go server's table operations (D106), mounted on handlers that read and
// write the tables of fixture-tracker-db through its ORM on the Postgres
// behaviorServerDatabaseEnv names, called over HTTP with a test
// authenticator in front of the routes, as a Go server the project writes
// mounts them: fixture-tracker-api is not public and has no user model. It
// covers every kind, the path's parents, the soft delete, the audit
// stamps, the defaults, an update's absent, null and empty body, the
// refusals (404, 409, the 400 at a member, 401, 403), a list's page, sort,
// search and filters of every kind, a row rule and its override
// permission (D108), and the one operation the project writes. The test skips without the database and in -short mode.
func TestTableOperationsGoServerServesItsTables(t *testing.T) {
	serveTrackerTables(t, nil)
}

// TestTableOperationsGoServerServesInputBodies runs the same scenario with
// every body of fixture-tracker-api's table operations an APIInput, as a
// JSON-declared schema may declare one, not a view: typegen declares each
// optional member of an input InputField[T], whose Value the handlers read,
// so an update sets a member present, leaves one absent, and clears a
// nullable column at an explicit null, as it does from a view.
func TestTableOperationsGoServerServesInputBodies(t *testing.T) {
	serveTrackerTables(t, trackerBodiesAsInputs)
}

// trackerBodiesAsInputs makes every body fixture-tracker-api's table
// operations take, each a @source class named ...Input, an APIInput.
func trackerBodiesAsInputs(api *ir.Schema) {
	for name, def := range api.Types {
		if def.Source != nil && strings.HasSuffix(name, "Input") {
			def.Role = ir.RoleAPIInput
		}
	}
}

// serveTrackerTables is TestTableOperationsGoServerServesItsTables, with
// api, when not nil, changing fixture-tracker-api's schema before the
// build.
func serveTrackerTables(t *testing.T, api func(*ir.Schema)) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping the generated Go server's table operations in -short mode")
	}
	if os.Getenv(behaviorServerDatabaseEnv) == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the generated Go server's table operations against Postgres")
	}
	paths := testpaths.Local(t)
	outputRoot := t.TempDir()
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	loadDependency := func(name string) (*ir.Schema, error) {
		return loader.LoadService(filepath.Join(tsFixtures, name))
	}
	for _, service := range []string{"fixture-tracker-db", "fixture-tracker-api"} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		if service == "fixture-tracker-api" && api != nil {
			api(schema)
		}
		if _, err := Run(schema, cfg, Options{
			OutputRoot:     outputRoot,
			Paths:          paths,
			Naming:         naming.Default(),
			Clock:          clock,
			LoadDependency: loadDependency,
		}); err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
	}

	apiDir := APIDir(outputRoot, "fixture-tracker-api")
	// The module holds tables.go, and its interface only the operation the
	// project writes.
	for file, wants := range map[string][]string{
		"tables.go":     {"func tableIssuesUpdateIssue(", "func asIssueView(row *fixturetrackerdb.Issue) types.IssueView"},
		"interfaces.go": {"SummarizeTeam(ctx context.Context, id types.IdentityUUID) (*types.TeamSummary, error)"},
	} {
		data, err := os.ReadFile(filepath.Join(apiDir, file))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range wants {
			if !strings.Contains(string(data), want) {
				t.Errorf("%s lacks %s", file, want)
			}
		}
	}
	if err := os.MkdirAll(filepath.Join(apiDir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, "fixture-tracker-db"), "create.sql"), filepath.Join(apiDir, "testdata", "create.sql"))
	if err := os.WriteFile(filepath.Join(apiDir, "table_operations_test.go"), []byte(tableOperationsTest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "table_refusals_internal_test.go"), []byte(tableRefusalsTest), 0o644); err != nil {
		t.Fatal(err)
	}

	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	var out []byte
	for _, args := range [][]string{
		{"mod", "tidy"},
		{"vet", "./..."},
		{"test", "-count=1", "-v", "./..."},
	} {
		cmd := exec.Command("go", args...)
		cmd.Dir = apiDir
		// Environ sets PWD to Dir, which keeps the module's relative
		// replace paths valid under a symlinked temp dir.
		cmd.Env = append(cmd.Environ(), env...)
		var err error
		out, err = cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s in the generated API module: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	t.Logf("generated API tests:\n%s", out)
	for _, name := range tableOperationCases {
		if want := "--- PASS: TestTableOperations/" + strings.ReplaceAll(name, " ", "_") + " "; !strings.Contains(string(out), want) {
			t.Errorf("the generated module's test did not pass %q", name)
		}
	}
	if !strings.Contains(string(out), "--- PASS: TestTableRefusals ") {
		t.Error("the generated module's TestTableRefusals did not pass")
	}
}

// tableRefusalsTest runs in the generated module of fixture-tracker-api, in
// its package: what tables.go answers a refusal of the database's with
// (D106, D42), for the refusals the tracker's own operations do not
// reach, a unique key of several columns or over an expression, a foreign
// key the detail does not name, a null a column does not take, and a
// delete a foreign key blocks.
const tableRefusalsTest = `package fixturetrackerapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	orm "example.com/schemas/orm/fixture-tracker-db"
)

func TestTableRefusals(t *testing.T) {
	// The repositories wrap the driver's error.
	failed := func(code, detail, constraint, column string) error {
		return fmt.Errorf("failed to scan result: %w", &pgconn.PgError{Code: code, Detail: detail, ConstraintName: constraint, ColumnName: column})
	}
	problem := func(err error) string {
		var app *AppError
		if errors.As(err, &app) {
			return fmt.Sprintf("%d %s %s", app.HTTPStatus(), app.ErrorCode, app.Message)
		}
		var refusal *tableRefusal
		if errors.As(err, &refusal) {
			data, _ := json.Marshal(refusal.errors)
			return "400 " + string(data)
		}
		var driver *pgconn.PgError
		if errors.As(err, &driver) {
			return "the error itself, " + driver.Code
		}
		return err.Error()
	}
	for _, tc := range []struct {
		name string
		got  error
		want string
	}{
		{"a unique key of one column", tableWriteError(failed("23505", "Key (key)=(core) already exists.", "team_key_key", ""), rowsOfTeam), "409 conflict Team with that key already exists"},
		{"a unique key of two columns", tableWriteError(failed("23505", "Key (team_id, title)=(1, x) already exists.", "", ""), rowsOfIssue), "409 conflict Issue with that teamId and title already exists"},
		{"a unique key of three columns", tableWriteError(failed("23505", "Key (team_id, \"title\", status)=(1, x, open) already exists.", "", ""), rowsOfIssue), "409 conflict Issue with that teamId, title and status already exists"},
		{"a unique key in another language", tableWriteError(failed("23505", "Schl\u00fcssel \u00bb(key)=(core)\u00ab existiert bereits.", "", ""), rowsOfTeam), "409 conflict Team with that key already exists"},
		{"a unique key over an expression", tableWriteError(failed("23505", "Key (lower(key::text))=(core) already exists.", "", ""), rowsOfTeam), "409 conflict Team conflicts with an existing row"},
		{"a unique key with no detail", tableWriteError(failed("23505", "", "", ""), rowsOfTeam), "409 conflict Team conflicts with an existing row"},
		{"a foreign key of the body's", tableWriteError(failed("23503", "Key (assignee_id)=(1) is not present in table \"member\".", "fk_issue_assignee_id", ""), rowsOfIssue, "team_id"), "400 {\"assigneeId\":[{\"validator\":\"reference\",\"message\":\"names no Member\"}]}"},
		{"a foreign key of the path's", tableWriteError(failed("23503", "Key (team_id)=(1) is not present in table \"team\".", "fk_issue_team_id", ""), rowsOfIssue, "team_id"), "404 not_found Team not found"},
		{"a foreign key the detail does not name", tableWriteError(failed("23503", "", "fk_issue_assignee_id", ""), rowsOfIssue, "team_id"), "400 {\"assigneeId\":[{\"validator\":\"reference\",\"message\":\"names no Member\"}]}"},
		{"a foreign key of no column of the table", tableWriteError(failed("23503", "Key (owner_id)=(1) is not present in table \"member\".", "fk_other_owner_id", ""), rowsOfIssue), "the error itself, 23503"},
		{"a null a column does not take", tableWriteError(failed("23502", "", "", "title"), rowsOfIssue), "400 {\"title\":[{\"validator\":\"required\",\"message\":\"required field\"}]}"},
		{"a null in a column no body sets", tableWriteError(failed("23502", "", "", "created_by"), rowsOfIssue), "the error itself, 23502"},
		{"a delete a foreign key blocks", tableDeleteError(failed("23503", "Key (id)=(1) is still referenced from table \"issue\".", "fk_issue_team_id", ""), rowsOfTeam), "409 conflict Team is still referenced"},
		{"any other refusal of a delete", tableDeleteError(failed("40001", "", "", ""), rowsOfTeam), "the error itself, 40001"},
		{"any other refusal of a write", tableWriteError(failed("23514", "", "ck_issue_title", ""), rowsOfIssue), "the error itself, 23514"},
		{"a list limit exceeded", tableWriteError(&orm.ListLimitError{Field: "watchers", Max: 5}, rowsOfIssue), "422 unprocessable_entity watchers holds at most 5 entries"},
	} {
		if got := problem(tc.got); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}
`

// tableOperationsTest runs in the generated module of fixture-tracker-api.
// It serves the generated routes over the ORM of fixture-tracker-db, on a
// schema of its own in the Postgres behaviorServerDatabaseEnv names, with
// a test authenticator in front of them, and calls them over HTTP.
const tableOperationsTest = `package fixturetrackerapi_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/http/go/paging"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"go.uber.org/zap"

	api "example.com/schemas/api/fixture-tracker-api"
	orm "example.com/schemas/orm/fixture-tracker-db"
	types "example.com/schemas/types/go/fixture-tracker-api"
	dbtypes "example.com/schemas/types/go/fixture-tracker-db"
)

// authenticate is the test's authenticator, in place of the auth an API
// with an authDb wires: Authorization: Bearer <subject>[:<permission>[,...]]
// puts that subject on the request, holding those permissions, as an
// identity middleware puts its principal and roles; no header, no caller.
func authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && token != "" {
			subject, held, _ := strings.Cut(token, ":")
			var permissions []string
			if held != "" {
				permissions = strings.Split(held, ",")
			}
			ctx := session.ContextWithPrincipalID(r.Context(), subject)
			ctx = session.ContextWithRoles(ctx, []session.Role{{Name: "test", Permissions: permissions}})
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

// teams is the project's implementation of summarizeTeam, the one
// operation no generated handler serves: the team's open issues, counted
// through the ORM.
type teams struct{ db orm.DatabaseInterface }

func (t teams) SummarizeTeam(ctx context.Context, id types.IdentityUUID) (*types.TeamSummary, error) {
	open := "open"
	_, total, err := t.db.GetIssueRepository().FindMany(ctx, &orm.IssueFilter{TeamID: &orm.UUIDFilter{Eq: &id}, Status: &orm.StringFilter{Eq: &open}}, &orm.IssueFindOptions{Fields: orm.IssueFields{Id: true}})
	if err != nil {
		return nil, err
	}
	return &types.TeamSummary{TeamId: id, OpenIssues: float64(total)}, nil
}

// tableReads are the scenario's reads of the tables beside the API: a
// column of the row whose key is id, as text, nil for null; the titles of
// a team's issues whose column is null, by id; and how many rows of a
// table hold the key id.
type tableReads struct {
	text       func(ctx context.Context, table, column, id string) (*string, error)
	nullTitles func(ctx context.Context, team, column string) ([]string, error)
	count      func(ctx context.Context, table, id string) (int, error)
}

// openSQLite, when set, opens the ORM of fixture-tracker-db on a SQLite
// file in openDatabase's place (D116): table_operations_sqlite_test.go
// sets it, in a module whose database lists the sqlite dialect first.
var openSQLite func(t *testing.T) (tableReads, orm.DatabaseInterface)

// openDatabase is the ORM of fixture-tracker-db, and its reads of the
// tables, over a schema of its own, holding the build's create.sql, which
// it drops when the test ends, or over the SQLite file openSQLite opens.
func openDatabase(t *testing.T) (tableReads, orm.DatabaseInterface, string) {
	t.Helper()
	if openSQLite != nil {
		reads, db := openSQLite(t)
		return reads, db, ""
	}
	target := os.Getenv("` + behaviorServerDatabaseEnv + `")
	if target == "" {
		t.Skip("set ` + behaviorServerDatabaseEnv + ` to run the generated Go server's table operations against Postgres")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("table_ops_go_%d", time.Now().UnixNano())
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
	reads := tableReads{
		text: func(ctx context.Context, table, column, id string) (*string, error) {
			var value *string
			err := pool.QueryRow(ctx, "SELECT "+column+"::text FROM "+table+" WHERE id = $1", id).Scan(&value)
			return value, err
		},
		nullTitles: func(ctx context.Context, team, column string) ([]string, error) {
			rows, err := pool.Query(ctx, "SELECT title FROM issue WHERE team_id = $1 AND "+column+" IS NULL ORDER BY id", team)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			var titles []string
			for rows.Next() {
				var title string
				if err := rows.Scan(&title); err != nil {
					return nil, err
				}
				titles = append(titles, title)
			}
			return titles, rows.Err()
		},
		count: func(ctx context.Context, table, id string) (int, error) {
			var rows int
			err := pool.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE id = $1", id).Scan(&rows)
			return rows, err
		},
	}
	return reads, db, schema
}

// externalServerEnv names the binary of another server of the same API,
// which the scenario then calls in the Go server's place: the generated
// Rust server's (D116), held to the cases the Go and TypeScript servers
// are. The binary reads its database from TABLE_OPERATIONS_DATABASE_URL,
// a URL whose search path is the scenario's schema, listens on a port of
// its own on the loopback interface, and prints "listening on <url>".
const externalServerEnv = "TABLE_OPERATIONS_SERVER"

// startExternalServer starts the server binary over the scenario's schema
// and returns its URL, once it prints it.
func startExternalServer(t *testing.T, binary, schema string) string {
	t.Helper()
	target, err := url.Parse(os.Getenv("` + behaviorServerDatabaseEnv + `"))
	if err != nil {
		t.Fatal(err)
	}
	query := target.Query()
	query.Set("options", "-c search_path="+schema+",public")
	// A Postgres URL's reader takes a space as %20, not as the + a form
	// writes.
	target.RawQuery = strings.ReplaceAll(query.Encode(), "+", "%20")
	server := exec.Command(binary)
	server.Env = append(os.Environ(), "TABLE_OPERATIONS_DATABASE_URL="+target.String())
	server.Stderr = os.Stderr
	stdout, err := server.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("start %s: %v", binary, err)
	}
	t.Cleanup(func() {
		_ = server.Process.Kill()
		_ = server.Wait()
	})
	lines := bufio.NewScanner(stdout)
	for lines.Scan() {
		if address, ok := strings.CutPrefix(lines.Text(), "listening on "); ok {
			return strings.TrimSpace(address)
		}
	}
	t.Fatalf("%s ended without saying where it listens", binary)
	return ""
}

// reply is a response: its status and its decoded body.
type reply struct {
	status int
	body   map[string]any
	raw    string
}

// data is a 200's data, an object.
func (r reply) data(t *testing.T) map[string]any {
	t.Helper()
	data, ok := r.body["data"].(map[string]any)
	if r.status != http.StatusOK || !ok {
		t.Fatalf("status %d, body %s, want a 200 with an object", r.status, r.raw)
	}
	return data
}

// client calls the server as one caller.
type client struct {
	t     *testing.T
	base  string
	token string
}

func (c client) do(method, path string, body any) reply {
	c.t.Helper()
	var payload io.Reader
	if body != nil {
		text, isText := body.(string)
		if !isText {
			encoded, err := json.Marshal(body)
			if err != nil {
				c.t.Fatal(err)
			}
			text = string(encoded)
		}
		payload = bytes.NewReader([]byte(text))
	}
	request, err := http.NewRequest(method, c.base+"/api"+path, payload)
	if err != nil {
		c.t.Fatal(err)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		request.Header.Set("Authorization", "Bearer "+c.token)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		c.t.Fatal(err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		c.t.Fatal(err)
	}
	out := reply{status: response.StatusCode, raw: strings.TrimSpace(string(raw))}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out.body); err != nil {
			c.t.Fatalf("%s %s: the body is not a JSON object: %s", method, path, raw)
		}
	}
	return out
}

func (c client) get(path string) reply                { return c.do(http.MethodGet, path, nil) }
func (c client) post(path string, body any) reply     { return c.do(http.MethodPost, path, body) }
func (c client) put(path string) reply                { return c.do(http.MethodPut, path, nil) }
func (c client) patch(path string, body any) reply    { return c.do(http.MethodPatch, path, body) }
func (c client) delete(path string) reply             { return c.do(http.MethodDelete, path, nil) }

// uuid is an ID's hyphenated text, whichever form the wire gave it in.
func uuid(t *testing.T, id any) string {
	t.Helper()
	text, _ := id.(string)
	parsed, err := types.ParseIdentityUUID(text)
	if err != nil {
		t.Fatalf("%v is no ID: %v", id, err)
	}
	return parsed.ToUUID().String()
}

// refused checks a refusal's status, code and detail, and logs its body.
func refused(t *testing.T, what string, got reply, status int, code, detail string) {
	t.Helper()
	t.Logf("%s: %d %s", what, got.status, got.raw)
	// A refusal of the Go route's own guard carries no code; another
	// server's guard may name the status in one.
	held, _ := got.body["code"].(string)
	if code == "" && os.Getenv(externalServerEnv) != "" {
		held = ""
	}
	if got.status != status || held != code || got.body["detail"] != detail || got.body["status"] != float64(status) {
		t.Errorf("%s: %d %s, want %d %s %q", what, got.status, got.raw, status, code, detail)
	}
}

// refusedAt checks the 400 of a body refused at one member.
func refusedAt(t *testing.T, what string, got reply, member, validator, message string) {
	t.Helper()
	t.Logf("%s: %d %s", what, got.status, got.raw)
	errors, _ := got.body["errors"].(map[string]any)
	list, _ := errors[member].([]any)
	if got.status != http.StatusBadRequest || got.body["code"] != "bad_request" || len(errors) != 1 || len(list) != 1 {
		t.Fatalf("%s: %d %s, want a 400 bad_request at %s alone", what, got.status, got.raw, member)
	}
	if entry, _ := list[0].(map[string]any); entry["validator"] != validator || entry["message"] != message {
		t.Errorf("%s: %s is refused with %v, want %s %q", what, member, list[0], validator, message)
	}
}

const (
	alice   = "11111111-1111-4111-8111-111111111111"
	bob     = "22222222-2222-4222-8222-222222222222"
	carol   = "33333333-3333-4333-8333-333333333333"
	missing = "99999999-9999-4999-8999-999999999999"
	every   = ":teams.write,members.write,issues.read,issues.write"
)

func TestTableOperations(t *testing.T) {
	ctx := context.Background()
	reads, db, schema := openDatabase(t)
	var base string
	if external := os.Getenv(externalServerEnv); external != "" && schema != "" {
		base = startExternalServer(t, external, schema)
	} else {
		router := chi.NewRouter()
		router.Use(chimiddleware.RequestID)
		router.Use(authenticate)
		if err := api.RegisterRoutes(router, api.Config{
			DB:              db,
			Logger:          zap.NewNop(),
			Implementations: api.Implementations{Teams: teams{db: db}},
		}); err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(router)
		t.Cleanup(server.Close)
		base = server.URL
	}
	as := func(token string) client { return client{t: t, base: base, token: token} }
	ada, ben, reader, nobody := as(alice+every), as(bob+every), as(bob+":issues.read"), as("")

	// column reads one column of one row, as text; "" for null.
	column := func(t *testing.T, table, name string, id any) string {
		t.Helper()
		value, err := reads.text(ctx, table, name, uuid(t, id))
		if err != nil {
			t.Fatalf("read %s.%s of %v: %v", table, name, id, err)
		}
		if value == nil {
			return ""
		}
		return *value
	}
	// walk follows next from the first page of path under query, and
	// returns the titles, or the names, of each page's items.
	walk := func(t *testing.T, c client, path string, query url.Values, member string) [][]string {
		t.Helper()
		var pages [][]string
		for {
			if len(pages) > 20 {
				t.Fatalf("more pages than rows: %v", pages)
			}
			target := path
			if encoded := query.Encode(); encoded != "" {
				target += "?" + encoded
			}
			got := c.get(target)
			data := got.data(t)
			items, ok := data["items"].([]any)
			next, hasNext := data["next"]
			if !ok || !hasNext || len(data) != 2 {
				t.Fatalf("GET %s: data is not a page, {items, next}: %s", target, got.raw)
			}
			page := []string{}
			for _, item := range items {
				page = append(page, item.(map[string]any)[member].(string))
			}
			pages = append(pages, page)
			if next == nil {
				return pages
			}
			query = maps(query)
			query.Set("cursor", next.(string))
		}
	}
	// all is walk's pages as one list.
	all := func(t *testing.T, c client, path, query, member string) []string {
		t.Helper()
		values, err := url.ParseQuery(query)
		if err != nil {
			t.Fatal(err)
		}
		if values.Get("limit") == "" {
			values.Set("limit", "5")
		}
		out := []string{}
		for _, page := range walk(t, c, path, values, member) {
			out = append(out, page...)
		}
		return out
	}

	t.Run("the interface holds only the operation the project writes", func(t *testing.T) {
		got := reflect.TypeOf(api.Implementations{})
		if got.NumField() != 1 || got.Field(0).Name != "Teams" {
			t.Errorf("Implementations = %v, want Teams alone", got)
		}
		if got := reflect.TypeOf((*api.TeamsImplementation)(nil)).Elem(); got.NumMethod() != 1 || got.Method(0).Name != "SummarizeTeam" {
			t.Errorf("TeamsImplementation = %v, want SummarizeTeam alone", got)
		}
	})

	var core, ops map[string]any
	t.Run("a team is created, read and listed a page at a time", func(t *testing.T) {
		core = ada.post("/teams", map[string]any{"key": "core", "name": "Core"}).data(t)
		if len(core) != 3 || core["key"] != "core" || core["name"] != "Core" || core["id"] == nil {
			t.Fatalf("created %v, want id, key and name", core)
		}
		ops = ada.post("/teams", map[string]any{"key": "ops", "name": "Ops"}).data(t)
		if got := ada.get("/teams/" + core["id"].(string)).data(t); !reflect.DeepEqual(got, core) {
			t.Errorf("read %v, want %v", got, core)
		}
		// The key reads as its hyphenated text too.
		if got := ada.get("/teams/" + uuid(t, core["id"])).data(t); !reflect.DeepEqual(got, core) {
			t.Errorf("read by the hyphenated key %v, want %v", got, core)
		}
		got := walk(t, ada, "/teams", url.Values{"limit": {"1"}}, "key")
		if len(got) != 2 || len(got[0]) != 1 || len(got[1]) != 1 || got[0][0] == got[1][0] {
			t.Errorf("teams, one to a page: %v", got)
		}
		refused(t, "a team no row holds", ada.get("/teams/"+missing), 404, "not_found", "Team not found")
	})

	t.Run("a second team of one key is a conflict", func(t *testing.T) {
		refused(t, "a second team of the key core", ada.post("/teams", map[string]any{"key": "core", "name": "Core again"}), 409, "conflict", "Team with that key already exists")
		if got := all(t, ada, "/teams", "", "key"); len(got) != 2 {
			t.Errorf("teams after the conflict: %v", got)
		}
	})

	var lin, max map[string]any
	t.Run("members are created and listed", func(t *testing.T) {
		lin = ada.post("/members", map[string]any{"name": "Lin"}).data(t)
		max = ada.post("/members", map[string]any{"name": "Max"}).data(t)
		if len(lin) != 2 || lin["name"] != "Lin" {
			t.Fatalf("created %v, want id and name", lin)
		}
		got := all(t, ada, "/members", "", "name")
		sort.Strings(got)
		if !reflect.DeepEqual(got, []string{"Lin", "Max"}) {
			t.Errorf("members = %v", got)
		}
	})

	coreIssues := "/teams/" + fmt.Sprint(core["id"]) + "/issues"
	issues := map[string]map[string]any{}
	create := func(t *testing.T, body map[string]any) map[string]any {
		t.Helper()
		// A list orders by createdAt, which a SQLite file holds to the
		// millisecond (D116), so each issue is created in a millisecond of
		// its own.
		time.Sleep(2 * time.Millisecond)
		issue := ada.post(coreIssues, body).data(t)
		issues[issue["title"].(string)] = issue
		return issue
	}
	t.Run("an issue is created under its team with the table's defaults and the caller's stamp", func(t *testing.T) {
		crash := create(t, map[string]any{"title": "Crash on save", "body": "100% reproducible", "priority": 3, "estimate": 2.5, "dueOn": "2026-03-01", "assigneeId": lin["id"]})
		if crash["status"] != "open" || crash["priority"] != float64(3) || crash["estimate"] != 2.5 || crash["dueOn"] != "2026-03-01" || crash["body"] != "100% reproducible" {
			t.Errorf("created %v", crash)
		}
		if uuid(t, crash["teamId"]) != uuid(t, core["id"]) || uuid(t, crash["assigneeId"]) != uuid(t, lin["id"]) || uuid(t, crash["createdBy"]) != alice {
			t.Errorf("created %v, want it under core, assigned to Lin, by alice", crash)
		}
		if crash["createdAt"] == nil || crash["updatedAt"] != nil {
			t.Errorf("created %v, want createdAt and no updatedAt", crash)
		}
		// Status and priority unsaid take the table's defaults; null is
		// unsaid too.
		typo := create(t, map[string]any{"title": "Fix typo", "priority": nil, "body": nil})
		if typo["status"] != "open" || typo["priority"] != float64(0) || typo["assigneeId"] != nil || typo["dueOn"] != nil {
			t.Errorf("created %v, want the defaults", typo)
		}
		if got := column(t, "issue", "body", typo["id"]) + column(t, "issue", "estimate", typo["id"]) + column(t, "issue", "assignee_id", typo["id"]); got != "" {
			t.Errorf("the columns the body left unsaid hold %q, want null", got)
		}
		create(t, map[string]any{"title": "Slow_query in list", "priority": 1, "dueOn": "2026-04-15", "assigneeId": max["id"]})
		create(t, map[string]any{"title": "Slowxquery at 50%", "body": "ui polish", "priority": 2, "estimate": 8})
		// Another team's issue.
		other := ada.post("/teams/"+fmt.Sprint(ops["id"])+"/issues", map[string]any{"title": "Ops only"}).data(t)
		if uuid(t, other["teamId"]) != uuid(t, ops["id"]) {
			t.Errorf("created %v, want it under ops", other)
		}
	})
	crash := issues["Crash on save"]
	crashPath := "/issues/" + fmt.Sprint(crash["id"])

	t.Run("an issue is read, and a guest reads only the guest view", func(t *testing.T) {
		if got := reader.get(crashPath).data(t); !reflect.DeepEqual(got, crash) {
			t.Errorf("read %v, want %v", got, crash)
		}
		guest := nobody.get("/public" + crashPath).data(t)
		if want := map[string]any{"id": crash["id"], "title": "Crash on save", "status": "open"}; !reflect.DeepEqual(guest, want) {
			t.Errorf("a guest read %v, want %v", guest, want)
		}
		refused(t, "an issue no row holds", reader.get("/issues/"+missing), 404, "not_found", "Issue not found")
	})

	t.Run("a parent that does not exist, or is another row's, is not found", func(t *testing.T) {
		refused(t, "an issue under a team that does not exist", ada.post("/teams/"+missing+"/issues", map[string]any{"title": "Nowhere"}), 404, "not_found", "Team not found")
		refused(t, "a comment under an issue that does not exist", ada.post("/issues/"+missing+"/comments", map[string]any{"body": "hello"}), 404, "not_found", "Issue not found")
		// Each team lists its own issues.
		if got := all(t, reader, "/teams/"+fmt.Sprint(ops["id"])+"/issues", "", "title"); !reflect.DeepEqual(got, []string{"Ops only"}) {
			t.Errorf("ops's issues = %v", got)
		}
		if got := all(t, reader, "/teams/"+missing+"/issues", "", "title"); len(got) != 0 {
			t.Errorf("the issues of a team that does not exist = %v", got)
		}
	})

	t.Run("a foreign key that names no row is refused at its member", func(t *testing.T) {
		refusedAt(t, "a create assigned to no member", ada.post(coreIssues, map[string]any{"title": "Orphan", "assigneeId": missing}), "assigneeId", "reference", "names no Member")
		refusedAt(t, "an update assigned to no member", ada.patch(crashPath, map[string]any{"assigneeId": missing}), "assigneeId", "reference", "names no Member")
		if got := all(t, reader, coreIssues, "", "title"); slices.Contains(got, "Orphan") {
			t.Errorf("the refused create left a row: %v", got)
		}
		if got := reader.get(crashPath).data(t); !reflect.DeepEqual(got, crash) {
			t.Errorf("the refused update changed the row: %v", got)
		}
	})

	// The team's issues in the order they were created.
	created := []string{"Crash on save", "Fix typo", "Slow_query in list", "Slowxquery at 50%"}
	t.Run("a list pages by cursor in each sort", func(t *testing.T) {
		reversed := slices.Clone(created)
		slices.Reverse(reversed)
		byTitle := slices.Clone(created)
		sort.Strings(byTitle)
		titleDown := slices.Clone(byTitle)
		slices.Reverse(titleDown)
		pages := func(titles []string, limit int) [][]string {
			var out [][]string
			for start := 0; start < len(titles); start += limit {
				out = append(out, titles[start:min(start+limit, len(titles))])
			}
			return out
		}
		for _, tc := range []struct {
			sort string
			want []string
		}{
			{"", reversed},
			{"-createdAt", reversed},
			{"createdAt", created},
			{"priority", []string{"Fix typo", "Slow_query in list", "Slowxquery at 50%", "Crash on save"}},
			{"-priority", []string{"Crash on save", "Slowxquery at 50%", "Slow_query in list", "Fix typo"}},
			{"title", byTitle},
			{"-title", titleDown},
		} {
			query := url.Values{}
			if tc.sort != "" {
				query.Set("sort", tc.sort)
			}
			// The default limit is 2, and the most a page holds 5.
			if got, want := walk(t, reader, coreIssues, maps(query), "title"), pages(tc.want, 2); !reflect.DeepEqual(got, want) {
				t.Errorf("sort=%s: pages = %v, want %v", tc.sort, got, want)
			}
			query.Set("limit", "3")
			if got, want := walk(t, reader, coreIssues, maps(query), "title"), pages(tc.want, 3); !reflect.DeepEqual(got, want) {
				t.Errorf("sort=%s, limit=3: pages = %v, want %v", tc.sort, got, want)
			}
		}
	})

	t.Run("a list sorts by a field that may be null, its nulls last either way", func(t *testing.T) {
		// The order a walk must read: the rows that hold a value by it,
		// then the rows that hold none by id, each in the sort's
		// direction (D112). The database says only which of two ids is
		// the lower.
		none := func(column string) []string {
			titles, err := reads.nullTitles(ctx, uuid(t, core["id"]), column)
			if err != nil {
				t.Fatal(err)
			}
			if len(titles) != 2 {
				t.Fatalf("issues with no %s = %v, want two", column, titles)
			}
			return titles
		}
		reversed := func(titles []string) []string {
			out := slices.Clone(titles)
			slices.Reverse(out)
			return out
		}
		pages := func(titles []string, limit int) [][]string {
			var out [][]string
			for start := 0; start < len(titles); start += limit {
				out = append(out, titles[start:min(start+limit, len(titles))])
			}
			return out
		}
		undated, unsized := none("due_on"), none("estimate")
		for _, tc := range []struct {
			sort string
			want []string
		}{
			{"dueOn", append([]string{"Crash on save", "Slow_query in list"}, undated...)},
			{"-dueOn", append([]string{"Slow_query in list", "Crash on save"}, reversed(undated)...)},
			{"estimate", append([]string{"Crash on save", "Slowxquery at 50%"}, unsized...)},
			{"-estimate", append([]string{"Slowxquery at 50%", "Crash on save"}, reversed(unsized)...)},
		} {
			// A page of one ends on each row in turn: on a value, on the
			// last value before the nulls, on a null and on the last row.
			for _, limit := range []int{1, 2, 3} {
				query := url.Values{"sort": {tc.sort}, "limit": {fmt.Sprint(limit)}}
				if got, want := walk(t, reader, coreIssues, query, "title"), pages(tc.want, limit); !reflect.DeepEqual(got, want) {
					t.Errorf("sort=%s, limit=%d: pages = %v, want %v", tc.sort, limit, got, want)
				}
			}
		}
		// A filter holds beside the order.
		if got, want := walk(t, reader, coreIssues, url.Values{"sort": {"-dueOn"}, "limit": {"1"}, "filter[dueOn][isNull]": {"true"}}, "title"), pages(reversed(undated), 1); !reflect.DeepEqual(got, want) {
			t.Errorf("the undated issues, latest first: pages = %v, want %v", got, want)
		}
	})

	t.Run("a list searches its search fields", func(t *testing.T) {
		for query, want := range map[string][]string{
			"q=crash":      {"Crash on save"},
			"q=POLISH":     {"Slowxquery at 50%"},
			"q=100%25":     {"Crash on save"},
			"q=slow+list":  {"Slow_query in list"},
			"q=w_q":        {"Slow_query in list"},
			"q=":           {"Slowxquery at 50%", "Slow_query in list", "Fix typo", "Crash on save"},
			"q=nothing":    {},
			"q=slow&sort=title": {"Slow_query in list", "Slowxquery at 50%"},
		} {
			if got := all(t, reader, coreIssues, query, "title"); !reflect.DeepEqual(got, want) {
				t.Errorf("%s: %v, want %v", query, got, want)
			}
		}
	})

	t.Run("a list filters by a field of each kind", func(t *testing.T) {
		at := func(title string) string { return url.QueryEscape(issues[title]["createdAt"].(string)) }
		linID, maxID := fmt.Sprint(lin["id"]), fmt.Sprint(max["id"])
		for _, tc := range []struct {
			name, query string
			want        []string
		}{
			// An enum.
			{"status", "filter[status]=open", created},
			{"status in", "filter[status][in]=started,done", nil},
			// An integer: equality, in, and a range.
			{"priority", "filter[priority]=2", []string{"Slowxquery at 50%"}},
			{"priority in", "filter[priority][in]=0,3", []string{"Crash on save", "Fix typo"}},
			{"priority range", "filter[priority][gte]=1&filter[priority][lt]=3", []string{"Slow_query in list", "Slowxquery at 50%"}},
			{"priority bounds", "filter[priority][gt]=1&filter[priority][lte]=3", []string{"Crash on save", "Slowxquery at 50%"}},
			// Text: equality, in, and contains, whose %, _ and \ match themselves.
			{"title", "filter[title]=Fix+typo", []string{"Fix typo"}},
			{"title in", "filter[title][in]=Fix+typo,Crash+on+save", []string{"Crash on save", "Fix typo"}},
			{"title contains", "filter[title][contains]=SLOW", []string{"Slow_query in list", "Slowxquery at 50%"}},
			{"title contains an underscore", "filter[title][contains]=w_q", []string{"Slow_query in list"}},
			{"title contains a percent sign", "filter[title][contains]=0%25", []string{"Slowxquery at 50%"}},
			{"title contains a percent sign alone", "filter[title][contains]=%25", []string{"Slowxquery at 50%"}},
			{"title contains a backslash", "filter[title][contains]=%5C", nil},
			// A number that may be null.
			{"estimate", "filter[estimate]=2.5", []string{"Crash on save"}},
			{"estimate range", "filter[estimate][gt]=2.5&filter[estimate][lte]=8", []string{"Slowxquery at 50%"}},
			{"estimate in", "filter[estimate][in]=2.5,8", []string{"Crash on save", "Slowxquery at 50%"}},
			{"estimate is null", "filter[estimate][isNull]=true", []string{"Fix typo", "Slow_query in list"}},
			{"estimate is not null", "filter[estimate][isNull]=false", []string{"Crash on save", "Slowxquery at 50%"}},
			// A date that may be null.
			{"dueOn", "filter[dueOn]=2026-03-01", []string{"Crash on save"}},
			{"dueOn range", "filter[dueOn][gte]=2026-03-02&filter[dueOn][lt]=2026-05-01", []string{"Slow_query in list"}},
			{"dueOn in", "filter[dueOn][in]=2026-03-01,2026-04-15", []string{"Crash on save", "Slow_query in list"}},
			{"dueOn is null", "filter[dueOn][isNull]=true", []string{"Fix typo", "Slowxquery at 50%"}},
			// A relation's key that may be null.
			{"assigneeId", "filter[assigneeId]=" + linID, []string{"Crash on save"}},
			{"assigneeId in", "filter[assigneeId][in]=" + linID + "," + maxID, []string{"Crash on save", "Slow_query in list"}},
			{"assigneeId is null", "filter[assigneeId][isNull]=true", []string{"Fix typo", "Slowxquery at 50%"}},
			{"assigneeId is not null", "filter[assigneeId][isNull]=false", []string{"Crash on save", "Slow_query in list"}},
			// Who created a row, an audit field (D110).
			{"createdBy", "filter[createdBy]=" + alice + "&filter[assigneeId]=" + linID, []string{"Crash on save"}},
			{"createdBy of another", "filter[createdBy]=" + bob + "&filter[assigneeId]=" + linID, nil},
			{"createdBy in", "filter[createdBy][in]=" + bob + "," + alice + "&filter[assigneeId]=" + linID, []string{"Crash on save"}},
			// A time.
			{"createdAt", "filter[createdAt]=" + at("Fix typo"), []string{"Fix typo"}},
			{"createdAt range", "filter[createdAt][gt]=" + at("Crash on save") + "&filter[createdAt][lte]=" + at("Slow_query in list"), []string{"Fix typo", "Slow_query in list"}},
			{"createdAt in", "filter[createdAt][in]=" + at("Crash on save") + "," + at("Slowxquery at 50%"), []string{"Crash on save", "Slowxquery at 50%"}},
			// ne and notIn keep the rows eq and in leave out (D112), a row
			// whose field is null among them.
			{"status ne", "filter[status][ne]=done", created},
			{"status ne its own", "filter[status][ne]=open", nil},
			{"status notIn", "filter[status][notIn]=started,done", created},
			{"priority ne", "filter[priority][ne]=2", []string{"Crash on save", "Fix typo", "Slow_query in list"}},
			{"priority notIn", "filter[priority][notIn]=0,3", []string{"Slow_query in list", "Slowxquery at 50%"}},
			{"title ne", "filter[title][ne]=Fix+typo", []string{"Crash on save", "Slow_query in list", "Slowxquery at 50%"}},
			{"title notIn", "filter[title][notIn]=Fix+typo,Crash+on+save", []string{"Slow_query in list", "Slowxquery at 50%"}},
			{"estimate ne keeps the nulls", "filter[estimate][ne]=2.5", []string{"Fix typo", "Slow_query in list", "Slowxquery at 50%"}},
			{"estimate notIn keeps the nulls", "filter[estimate][notIn]=2.5,8", []string{"Fix typo", "Slow_query in list"}},
			{"estimate ne, and not null", "filter[estimate][ne]=2.5&filter[estimate][isNull]=false", []string{"Slowxquery at 50%"}},
			{"dueOn ne keeps the nulls", "filter[dueOn][ne]=2026-03-01", []string{"Fix typo", "Slow_query in list", "Slowxquery at 50%"}},
			{"dueOn notIn keeps the nulls", "filter[dueOn][notIn]=2026-03-01,2026-04-15", []string{"Fix typo", "Slowxquery at 50%"}},
			{"assigneeId ne keeps the unassigned", "filter[assigneeId][ne]=" + linID, []string{"Fix typo", "Slow_query in list", "Slowxquery at 50%"}},
			{"assigneeId notIn keeps the unassigned", "filter[assigneeId][notIn]=" + linID + "," + maxID, []string{"Fix typo", "Slowxquery at 50%"}},
			{"createdBy ne", "filter[createdBy][ne]=" + bob, created},
			{"createdBy ne its own", "filter[createdBy][ne]=" + alice, nil},
			{"createdBy notIn", "filter[createdBy][notIn]=" + bob + "," + alice, nil},
			{"createdAt ne", "filter[createdAt][ne]=" + at("Fix typo"), []string{"Crash on save", "Slow_query in list", "Slowxquery at 50%"}},
			{"createdAt notIn", "filter[createdAt][notIn]=" + at("Crash on save") + "," + at("Slowxquery at 50%"), []string{"Fix typo", "Slow_query in list"}},
			{"ne beside a search", "filter[title][ne]=Slow_query+in+list&q=slow", []string{"Slowxquery at 50%"}},
			// Members hold at once, beside a search and a sort.
			{"combined", "filter[status]=open&filter[priority][gte]=1&filter[title][contains]=slow&filter[assigneeId][isNull]=true", []string{"Slowxquery at 50%"}},
			{"combined with a search", "filter[priority][lte]=2&q=slow", []string{"Slow_query in list", "Slowxquery at 50%"}},
			{"no row", "filter[priority]=2&filter[estimate][isNull]=true", nil},
		} {
			got := all(t, reader, coreIssues, tc.query+"&sort=createdAt", "title")
			if len(got) == 0 && len(tc.want) == 0 {
				continue
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("%s (%s): %v, want %v", tc.name, tc.query, got, tc.want)
			}
		}
		// A filter pages with its sort: one to a page.
		if got, want := walk(t, reader, coreIssues, url.Values{"filter[title][contains]": {"slow"}, "sort": {"-priority"}, "limit": {"1"}}, "title"), [][]string{{"Slowxquery at 50%"}, {"Slow_query in list"}}; !reflect.DeepEqual(got, want) {
			t.Errorf("a filtered page of one: %v, want %v", got, want)
		}
	})

	t.Run("a list filters by a related row's field, through its path", func(t *testing.T) {
		// Comments on two issues, one of them with two (#811).
		typoComments := "/issues/" + fmt.Sprint(issues["Fix typo"]["id"]) + "/comments"
		polishComments := "/issues/" + fmt.Sprint(issues["Slowxquery at 50%"]["id"]) + "/comments"
		for path, body := range map[string][]string{typoComments: {"seen on mac", "seen on linux"}, polishComments: {"trivial"}} {
			for _, text := range body {
				ada.post(path, map[string]any{"body": text}).data(t)
			}
		}
		for _, tc := range []struct {
			name, query string
			want        []string
		}{
			// Through a required to-one relation.
			{"team key", "filter[teamKey]=core", created},
			{"team key of another team", "filter[teamKey]=ops", nil},
			{"team key in", "filter[teamKey][in]=ops,core", created},
			{"team key ne", "filter[teamKey][ne]=core", nil},
			{"team key contains", "filter[teamKey][contains]=COR", created},
			// Through a to-one relation that may be null: ne, notIn and
			// isNull true keep the issues no assignee matches, the
			// unassigned among them.
			{"assignee name", "filter[assigneeName]=Lin", []string{"Crash on save"}},
			{"assignee name in", "filter[assigneeName][in]=Lin,Max", []string{"Crash on save", "Slow_query in list"}},
			{"assignee name contains", "filter[assigneeName][contains]=A", []string{"Slow_query in list"}},
			{"assignee name ne keeps the unassigned", "filter[assigneeName][ne]=Lin", []string{"Fix typo", "Slow_query in list", "Slowxquery at 50%"}},
			{"assignee name notIn keeps the unassigned", "filter[assigneeName][notIn]=Lin,Max", []string{"Fix typo", "Slowxquery at 50%"}},
			{"assignee name is null", "filter[assigneeName][isNull]=true", []string{"Fix typo", "Slowxquery at 50%"}},
			{"assignee name is not null", "filter[assigneeName][isNull]=false", []string{"Crash on save", "Slow_query in list"}},
			// Through a one-to-many relation: an item matches when some
			// comment does, once however many do.
			{"comment body", "filter[commentBody]=trivial", []string{"Slowxquery at 50%"}},
			{"comment body contains, of two comments", "filter[commentBody][contains]=SEEN", []string{"Fix typo"}},
			{"comment body in", "filter[commentBody][in]=trivial,seen+on+mac", []string{"Fix typo", "Slowxquery at 50%"}},
			{"comment body ne: no comment is it", "filter[commentBody][ne]=seen+on+mac", []string{"Crash on save", "Slow_query in list", "Slowxquery at 50%"}},
			{"comment body notIn", "filter[commentBody][notIn]=seen+on+mac,trivial", []string{"Crash on save", "Slow_query in list"}},
			{"comment body is null: no comment", "filter[commentBody][isNull]=true", []string{"Crash on save", "Slow_query in list"}},
			{"comment body is not null: some comment", "filter[commentBody][isNull]=false", []string{"Fix typo", "Slowxquery at 50%"}},
			// eq and contains hold on one comment together.
			{"comment body eq and contains of one comment", "filter[commentBody]=seen+on+mac&filter[commentBody][contains]=linux", nil},
			{"comment body eq and contains", "filter[commentBody]=seen+on+mac&filter[commentBody][contains]=mac", []string{"Fix typo"}},
			// Paths hold beside the item's own fields and a search.
			{"paths and fields", "filter[commentBody][contains]=seen&filter[assigneeName][isNull]=true&filter[priority]=0", []string{"Fix typo"}},
			{"a path and a search", "filter[commentBody][isNull]=false&q=slow", []string{"Slowxquery at 50%"}},
		} {
			got := all(t, reader, coreIssues, tc.query+"&sort=createdAt", "title")
			if len(got) == 0 && len(tc.want) == 0 {
				continue
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("%s (%s): %v, want %v", tc.name, tc.query, got, tc.want)
			}
		}
		// A path takes its field's operators, and no other.
		if got := reader.get(coreIssues + "?filter[teamKey][gt]=core"); got.status != 400 {
			t.Errorf("a path's operator its field does not take: %d %s, want 400", got.status, got.raw)
		}
	})

	t.Run("a list's filter takes groups of which one must hold", func(t *testing.T) {
		// After the comments above (#811): Fix typo has two, Slowxquery
		// one. One group must hold beside every member outside them
		// (#816).
		linID := fmt.Sprint(lin["id"])
		for _, tc := range []struct {
			name, query string
			want        []string
		}{
			{"assigned to Lin or to no one", "filter[or][0][assigneeId]=" + linID + "&filter[or][1][assigneeId][isNull]=true",
				[]string{"Crash on save", "Fix typo", "Slowxquery at 50%"}},
			{"a saved view: not done, and assigned to Lin or filed by alice",
				"filter[status][ne]=done&filter[or][0][assigneeId]=" + linID + "&filter[or][1][createdBy]=" + alice, created},
			{"a group of two members, both holding",
				"filter[or][0][priority][gte]=2&filter[or][0][estimate][isNull]=false&filter[or][1][title]=Fix+typo",
				[]string{"Crash on save", "Fix typo", "Slowxquery at 50%"}},
			{"groups beside a member outside them",
				"filter[priority][lte]=2&filter[or][0][assigneeId]=" + linID + "&filter[or][1][assigneeId][isNull]=true",
				[]string{"Fix typo", "Slowxquery at 50%"}},
			{"a path in a group", "filter[or][0][commentBody]=trivial&filter[or][1][assigneeName]=Max",
				[]string{"Slow_query in list", "Slowxquery at 50%"}},
			{"a path's ne beside a field in a group",
				"filter[or][0][assigneeName][ne]=Lin&filter[or][0][priority][gte]=2&filter[or][1][title]=Crash+on+save",
				[]string{"Crash on save", "Slowxquery at 50%"}},
			{"groups beside a search", "q=slow&filter[or][0][priority]=1&filter[or][1][priority]=3", []string{"Slow_query in list"}},
			{"groups out of order and with a gap", "filter[or][3][priority]=0&filter[or][1][priority]=3", []string{"Crash on save", "Fix typo"}},
			{"every group", "filter[or][0][priority]=0&filter[or][1][priority]=1&filter[or][2][priority]=2&filter[or][3][priority]=3&filter[or][4][title]=x", created},
			{"no group holds", "filter[or][0][priority]=9&filter[or][1][title]=nothing", nil},
		} {
			got := all(t, reader, coreIssues, tc.query+"&sort=createdAt", "title")
			if len(got) == 0 && len(tc.want) == 0 {
				continue
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("%s (%s): %v, want %v", tc.name, tc.query, got, tc.want)
			}
		}
		// A group past the last, a group's own group, and a group's value
		// its type refuses are each refused, the value at its group.
		for _, query := range []string{"filter[or][5][priority]=1", "filter[or][0][or][0][priority]=1", "filter[or][2][priority]=high"} {
			if got := reader.get(coreIssues + "?" + query); got.status != 400 {
				t.Errorf("%s: %d %s, want 400", query, got.status, got.raw)
			}
		}
		if got := reader.get(coreIssues + "?filter[or][2][priority]=high"); !strings.Contains(got.raw, "filter[or][2][priority]") {
			t.Errorf("a group's value its type refuses: %s, want it named at filter[or][2][priority]", got.raw)
		}
	})

	t.Run("a cursor that names no row is refused", func(t *testing.T) {
		gone, err := types.ParseIdentityUUID(missing)
		if err != nil {
			t.Fatal(err)
		}
		cursor, err := paging.EncodeCursor(orm.IssuePageKey{Id: gone})
		if err != nil {
			t.Fatal(err)
		}
		bound, err := paging.BindCursor(cursor, paging.Sort{Field: "title"})
		if err != nil {
			t.Fatal(err)
		}
		refused(t, "a cursor of a row that does not exist", reader.get(coreIssues+"?sort=title&cursor="+bound), 400, "bad_request", paging.RefusedCursorDetail)
		// A key of another operation's holds no id of this one's.
		if cursor, err = paging.EncodeCursor(map[string]string{"name": "Lin"}); err != nil {
			t.Fatal(err)
		}
		if bound, err = paging.BindCursor(cursor, paging.Sort{Field: "title"}); err != nil {
			t.Fatal(err)
		}
		refused(t, "a cursor that holds no key", reader.get(coreIssues+"?sort=title&cursor="+bound), 400, "bad_request", paging.RefusedCursorDetail)
		// An unsorted list's cursor is the key alone.
		refused(t, "a cursor that holds no key, of an unsorted list", reader.get("/teams?cursor="+cursor), 400, "bad_request", paging.RefusedCursorDetail)
	})

	t.Run("an update sets the members the body holds", func(t *testing.T) {
		got := ben.patch(crashPath, map[string]any{"title": "Crash on every save", "status": "started", "priority": 4, "estimate": 3.5, "dueOn": "2026-03-02", "assigneeId": max["id"], "body": "always"}).data(t)
		for member, want := range map[string]any{"title": "Crash on every save", "status": "started", "priority": float64(4), "estimate": 3.5, "dueOn": "2026-03-02", "body": "always", "id": crash["id"], "teamId": crash["teamId"], "createdAt": crash["createdAt"], "createdBy": crash["createdBy"]} {
			if got[member] != want {
				t.Errorf("updated %s = %v, want %v", member, got[member], want)
			}
		}
		if uuid(t, got["assigneeId"]) != uuid(t, max["id"]) || got["updatedAt"] == nil {
			t.Errorf("updated %v, want it assigned to Max and updatedAt set", got)
		}
		if by := column(t, "issue", "updated_by", crash["id"]); by != bob {
			t.Errorf("updated_by = %s, want bob, %s", by, bob)
		}
		if by := column(t, "issue", "created_by", crash["id"]); by != alice {
			t.Errorf("created_by = %s, want alice still", by)
		}
		if read := reader.get(crashPath).data(t); !reflect.DeepEqual(read, got) {
			t.Errorf("read %v after the update, want %v", read, got)
		}
		refused(t, "an update of an issue no row holds", ben.patch("/issues/"+missing, map[string]any{"title": "Nothing"}), 404, "not_found", "Issue not found")
		if got := ben.patch(crashPath, "{\"status\": \"gone\"}"); got.status != 400 {
			t.Errorf("a status the enum lacks: %d %s, want 400", got.status, got.raw)
		}
	})

	t.Run("an update tells a member left out from a null", func(t *testing.T) {
		// One member: every other column stays.
		got := ben.patch(crashPath, map[string]any{"priority": 5}).data(t)
		if got["priority"] != float64(5) || got["title"] != "Crash on every save" || got["estimate"] != 3.5 || got["dueOn"] != "2026-03-02" || got["body"] != "always" || got["assigneeId"] == nil {
			t.Errorf("after one member: %v", got)
		}
		// A null clears a column that may be null, and leaves the others.
		got = ben.patch(crashPath, "{\"body\": null, \"estimate\": null, \"dueOn\": null, \"assigneeId\": null}").data(t)
		if got["body"] != nil || got["estimate"] != nil || got["dueOn"] != nil || got["assigneeId"] != nil || got["priority"] != float64(5) || got["title"] != "Crash on every save" || got["status"] != "started" {
			t.Errorf("after the nulls: %v", got)
		}
		if held := column(t, "issue", "body", crash["id"]) + column(t, "issue", "estimate", crash["id"]) + column(t, "issue", "due_on", crash["id"]) + column(t, "issue", "assignee_id", crash["id"]); held != "" {
			t.Errorf("the cleared columns hold %q, want null", held)
		}
		// A zero is a value, not a null.
		ben.patch(crashPath, "{\"estimate\": 0, \"priority\": 0}").data(t)
		if estimate, priority := column(t, "issue", "estimate", crash["id"]), column(t, "issue", "priority", crash["id"]); estimate != "0" || priority != "0" {
			t.Errorf("estimate = %q and priority = %q, want 0 and 0", estimate, priority)
		}
	})

	t.Run("a null for a column that may not be null is refused at its member", func(t *testing.T) {
		before := column(t, "issue", "updated_at", crash["id"])
		refusedAt(t, "a null title", ben.patch(crashPath, "{\"title\": null}"), "title", "required", "required field")
		refusedAt(t, "a null status", ben.patch(crashPath, "{\"status\": null, \"body\": \"kept out\"}"), "status", "required", "required field")
		refusedAt(t, "a null priority", ben.patch(crashPath, "{\"priority\": null}"), "priority", "required", "required field")
		// An empty title is a value the title's rules refuse, not a
		// member left out.
		refusedAt(t, "an empty title", ben.patch(crashPath, "{\"title\": \"\"}"), "title", "minLength", "must be at least 1 characters")
		refusedAt(t, "an empty title in a create", ada.post(coreIssues, "{\"title\": \"\"}"), "title", "minLength", "must be at least 1 characters")
		// The row is found first: one that does not exist is not found,
		// whatever the body holds.
		refused(t, "a null title for an issue no row holds", ben.patch("/issues/"+missing, "{\"title\": null}"), 404, "not_found", "Issue not found")
		if after := column(t, "issue", "updated_at", crash["id"]); after != before || column(t, "issue", "body", crash["id"]) != "" {
			t.Errorf("a refused update wrote the row: updated_at %s, then %s", before, after)
		}
	})

	t.Run("an update of no member writes nothing", func(t *testing.T) {
		before, by := column(t, "issue", "updated_at", crash["id"]), column(t, "issue", "updated_by", crash["id"])
		want := reader.get(crashPath).data(t)
		if got := ada.patch(crashPath, "{}").data(t); !reflect.DeepEqual(got, want) {
			t.Errorf("an empty update answered %v, want the row, %v", got, want)
		}
		if after := column(t, "issue", "updated_at", crash["id"]); after != before || column(t, "issue", "updated_by", crash["id"]) != by {
			t.Errorf("an empty update wrote the row: updated_at %s, then %s", before, after)
		}
	})

	t.Run("a delete keeps the row, stamped, and every operation leaves it out", func(t *testing.T) {
		typo := issues["Fix typo"]
		path := "/issues/" + fmt.Sprint(typo["id"])
		if got := ben.delete(path).data(t); !reflect.DeepEqual(got, typo) {
			t.Errorf("the delete answered %v, want the row as it was, %v", got, typo)
		}
		if at, by := column(t, "issue", "deleted_at", typo["id"]), column(t, "issue", "deleted_by", typo["id"]); at == "" || by != bob {
			t.Errorf("deleted_at = %q, deleted_by = %q, want the row kept and stamped by bob", at, by)
		}
		refused(t, "a read of the deleted issue", reader.get(path), 404, "not_found", "Issue not found")
		refused(t, "a guest's read of the deleted issue", nobody.get("/public"+path), 404, "not_found", "Issue not found")
		refused(t, "an update of the deleted issue", ben.patch(path, map[string]any{"title": "Back"}), 404, "not_found", "Issue not found")
		refused(t, "a second delete", ben.delete(path), 404, "not_found", "Issue not found")
		if got := all(t, reader, coreIssues, "sort=createdAt", "title"); slices.Contains(got, "Fix typo") || len(got) != 3 {
			t.Errorf("the list after the delete: %v", got)
		}
		refused(t, "a delete of an issue no row holds", ben.delete("/issues/"+missing), 404, "not_found", "Issue not found")
	})

	t.Run("a comment is created under its issue and deleted for good", func(t *testing.T) {
		slow := issues["Slow_query in list"]
		comments, others := crashPath+"/comments", "/issues/"+fmt.Sprint(slow["id"])+"/comments"
		first := ada.post(comments, map[string]any{"body": "seen it too"}).data(t)
		second := ada.post(comments, map[string]any{"body": "fixed in main"}).data(t)
		if len(first) != 4 || first["body"] != "seen it too" || uuid(t, first["issueId"]) != uuid(t, crash["id"]) || first["createdAt"] == nil {
			t.Fatalf("created %v, want id, issueId, body and createdAt", first)
		}
		if got := all(t, reader, comments, "", "body"); len(got) != 2 {
			t.Errorf("the issue's comments = %v", got)
		}
		if got := all(t, reader, others, "", "body"); len(got) != 0 {
			t.Errorf("another issue's comments = %v", got)
		}
		// A comment of another issue is not found under this one.
		refused(t, "a comment deleted under another issue", ben.delete(others+"/"+fmt.Sprint(first["id"])), 404, "not_found", "Comment not found")
		if got := ben.delete(comments + "/" + fmt.Sprint(first["id"])).data(t); !reflect.DeepEqual(got, first) {
			t.Errorf("the delete answered %v, want the comment as it was, %v", got, first)
		}
		if rows, err := reads.count(ctx, "comment", uuid(t, first["id"])); err != nil || rows != 0 {
			t.Errorf("the deleted comment's rows = %d, %v, want none", rows, err)
		}
		if got := all(t, reader, comments, "", "body"); !reflect.DeepEqual(got, []string{"fixed in main"}) || second["body"] != "fixed in main" {
			t.Errorf("the comments after the delete = %v", got)
		}
		refused(t, "a second delete of the comment", ben.delete(comments+"/"+fmt.Sprint(first["id"])), 404, "not_found", "Comment not found")
	})

	t.Run("an operation under a soft-deleted parent is not found", func(t *testing.T) {
		// An issue of the other team, with a comment, then soft-deleted.
		doomed := ada.post("/teams/"+fmt.Sprint(ops["id"])+"/issues", map[string]any{"title": "Doomed"}).data(t)
		issue := "/issues/" + fmt.Sprint(doomed["id"])
		comments := issue + "/comments"
		kept := ada.post(comments, map[string]any{"body": "under a live issue"}).data(t)
		if got := all(t, reader, comments, "", "body"); !reflect.DeepEqual(got, []string{"under a live issue"}) {
			t.Errorf("the live issue's comments = %v", got)
		}
		ben.delete(issue).data(t)
		// The parent is the 404, whatever the operation's kind (#1046), as a
		// create's of a parent that does not exist is.
		refused(t, "the comments of a deleted issue", reader.get(comments), 404, "not_found", "Issue not found")
		refused(t, "a comment under a deleted issue", ada.post(comments, map[string]any{"body": "too late"}), 404, "not_found", "Issue not found")
		refused(t, "a comment deleted under a deleted issue", ben.delete(comments+"/"+fmt.Sprint(kept["id"])), 404, "not_found", "Issue not found")
		refused(t, "a note under a deleted issue", ada.post(issue+"/notes", map[string]any{"text": "too late"}), 404, "not_found", "Issue not found")
		// Nothing under it was written or removed.
		if rows, err := reads.count(ctx, "comment", uuid(t, kept["id"])); err != nil || rows != 1 {
			t.Errorf("the comment under the deleted issue: %d rows, %v, want it kept", rows, err)
		}
		// A parent whose table keeps no deleted rows is not read: a team
		// that does not exist lists no issue.
		if got := all(t, reader, "/teams/"+missing+"/issues", "", "title"); len(got) != 0 {
			t.Errorf("the issues of a team that does not exist = %v", got)
		}
	})

	t.Run("a route requires its caller and its permission", func(t *testing.T) {
		// A route that requires a caller and no permission.
		refused(t, "the teams with no caller", nobody.get("/teams"), 401, "", "Authentication required")
		refused(t, "a team with no caller", nobody.get("/teams/"+fmt.Sprint(core["id"])), 401, "", "Authentication required")
		refused(t, "the members with no caller", nobody.get("/members"), 401, "", "Authentication required")
		// A route that requires a permission.
		refused(t, "an issue with no caller", nobody.get(crashPath), 401, "", "Authentication required")
		refused(t, "a team created with no caller", nobody.post("/teams", map[string]any{"key": "none", "name": "None"}), 401, "", "Authentication required")
		refused(t, "a team created without teams.write", reader.post("/teams", map[string]any{"key": "none", "name": "None"}), 403, "", "Insufficient permissions")
		refused(t, "an issue updated without issues.write", reader.patch(crashPath, map[string]any{"title": "Mine"}), 403, "", "Insufficient permissions")
		refused(t, "an issue deleted without issues.write", reader.delete(crashPath), 403, "", "Insufficient permissions")
		refused(t, "the issues without issues.read", as(bob+":teams.write").get(coreIssues), 403, "", "Insufficient permissions")
		// A caller with no permission reads what requires none.
		if got := all(t, as(bob), "/teams", "", "key"); len(got) != 2 {
			t.Errorf("the teams, as a caller with no permission: %v", got)
		}
		if got := all(t, ada, "/teams", "", "key"); slices.Contains(got, "none") {
			t.Errorf("a refused create left a team: %v", got)
		}
	})

	t.Run("a write that records its caller and has none is unauthorized", func(t *testing.T) {
		// A principal whose ID is no user's ID stamps no one.
		service := as("billing-worker" + every)
		refused(t, "a create by a caller that is no user", service.post(coreIssues, map[string]any{"title": "By no one"}), 401, "unauthorized", "Authentication required")
		refused(t, "a delete by a caller that is no user", service.delete(crashPath), 401, "unauthorized", "Authentication required")
		// A table that records no caller is written by anyone the route admits.
		if got := service.post("/members", map[string]any{"name": "Robot"}).data(t); got["name"] != "Robot" {
			t.Errorf("a member created by a caller that is no user: %v", got)
		}
	})

	t.Run("a row rule keeps each caller to the rows that name them", func(t *testing.T) {
		// Notes are their owner's (D108): no route of theirs names a
		// permission, so the rule is all that holds a caller back.
		kim, lee, sam, admin := as(alice), as(bob), as(carol), as(carol+":notes.admin")
		notes := crashPath + "/notes"
		mine := kim.post(notes, map[string]any{"text": "Kim only"}).data(t)
		if uuid(t, mine["owner"]) != alice || uuid(t, mine["createdBy"]) != alice || mine["sharedWith"] != nil {
			t.Fatalf("a note = %v, want the caller as its owner", mine)
		}
		// The notes list by createdAt, which a SQLite file holds to the
		// millisecond (D116), so each is written in a millisecond of its
		// own.
		time.Sleep(2 * time.Millisecond)
		shared := kim.post(notes, map[string]any{"text": "Kim, for Lee", "sharedWith": bob}).data(t)
		time.Sleep(2 * time.Millisecond)
		theirs := lee.post(notes, map[string]any{"text": "Lee only"}).data(t)
		if got := column(t, "note", "owner", shared["id"]); got != alice {
			t.Errorf("the shared note's owner is %s, want %s", got, alice)
		}
		path := func(note map[string]any) string { return "/notes/" + fmt.Sprint(note["id"]) }
		texts := func(c client, query string) []string { return all(t, c, "/notes", query, "text") }
		for _, tc := range []struct {
			what  string
			got   []string
			want  []string
		}{
			{"the owner's", texts(kim, ""), []string{"Kim only", "Kim, for Lee"}},
			{"the one they are shared with", texts(lee, ""), []string{"Kim, for Lee", "Lee only"}},
			{"a caller no note names", texts(sam, ""), []string{}},
			{"beside the request's filter", texts(lee, "filter[owner]="+alice), []string{"Kim, for Lee"}},
			{"a filter that names another's rows", texts(sam, "filter[owner]="+alice), []string{}},
			{"the holder of the override permission", texts(admin, ""), []string{"Kim only", "Kim, for Lee", "Lee only"}},
			{"by a grant that covers it", texts(as(carol+":notes"), ""), []string{"Kim only", "Kim, for Lee", "Lee only"}},
			{"a caller that is no user", texts(as("billing-worker"), ""), []string{}},
		} {
			if !slices.Equal(tc.got, tc.want) {
				t.Errorf("the notes of %s: %v, want %v", tc.what, tc.got, tc.want)
			}
		}

		// A row that names another caller is the 404 of one that is not there.
		if got := lee.get(path(shared)).data(t); got["text"] != "Kim, for Lee" {
			t.Errorf("a note shared with the caller: %v", got)
		}
		if got := admin.get(path(mine)).data(t); got["text"] != "Kim only" {
			t.Errorf("a note, as the holder of the override permission: %v", got)
		}
		refused(t, "another's note", lee.get(path(mine)), 404, "not_found", "Note not found")
		refused(t, "a note, as a caller none names", sam.get(path(mine)), 404, "not_found", "Note not found")
		refused(t, "a note, as a caller that is no user", as("billing-worker").get(path(shared)), 404, "not_found", "Note not found")
		refused(t, "a note no row holds", kim.get("/notes/"+missing), 404, "not_found", "Note not found")

		// An update is the owner's alone, and names no override.
		refused(t, "a shared note updated by the one it is shared with", lee.patch(path(shared), map[string]any{"text": "Lee was here"}), 404, "not_found", "Note not found")
		refused(t, "a note updated by an admin", admin.patch(path(mine), map[string]any{"text": "Sam was here"}), 404, "not_found", "Note not found")
		if got := kim.patch(path(shared), map[string]any{"text": "Kim, still for Lee"}).data(t); got["text"] != "Kim, still for Lee" || uuid(t, got["owner"]) != alice {
			t.Errorf("a note updated by its owner: %v", got)
		}
		if got := column(t, "note", "text", shared["id"]); got != "Kim, still for Lee" {
			t.Errorf("the shared note reads %q after the refused updates", got)
		}

		// A delete is its writer's, by createdBy, or an admin's.
		refused(t, "another's note deleted", kim.delete(path(theirs)), 404, "not_found", "Note not found")
		if got := lee.delete(path(theirs)).data(t); got["text"] != "Lee only" {
			t.Errorf("a note deleted by its writer: %v", got)
		}
		if got := admin.delete(path(mine)).data(t); got["text"] != "Kim only" {
			t.Errorf("a note deleted by an admin: %v", got)
		}
		if got := texts(admin, ""); !slices.Equal(got, []string{"Kim, still for Lee"}) {
			t.Errorf("the notes left: %v", got)
		}

		// A caller with no id cannot be named in a new row, and the routes ask for a caller.
		refused(t, "a note created by a caller that is no user", as("billing-worker").post(notes, map[string]any{"text": "x"}), 403, "forbidden", "Access denied")
		refused(t, "the notes with no caller", nobody.get("/notes"), 401, "", "Authentication required")
		refused(t, "a note created with no caller", nobody.post(notes, map[string]any{"text": "x"}), 401, "", "Authentication required")
	})

	t.Run("a row rule on a list of ids keeps out who is not in it", func(t *testing.T) {
		// Issues are their watchers' (#735): the rule names watchers, a list
		// of ids, and a comment's follows its issue to the list.
		kim, lee, sam := as(alice), as(bob), as(carol)
		watching := "/teams/" + fmt.Sprint(ops["id"]) + "/watching/issues"
		kims := kim.post(watching, map[string]any{"title": "Watched by Kim"}).data(t)
		lees := lee.post(watching, map[string]any{"title": "Watched by Lee"}).data(t)
		id := func(v any) dbtypes.IdentityUUID {
			parsed, err := dbtypes.ParseIdentityUUID(uuid(t, v))
			if err != nil {
				t.Fatal(err)
			}
			return parsed
		}
		writer := orm.WithUserID(ctx, id(alice))
		// A create names the caller as the one watcher.
		for issue, want := range map[string]string{fmt.Sprint(kims["id"]): alice, fmt.Sprint(lees["id"]): bob} {
			row, err := db.GetIssueRepository().GetOne(writer, id(issue), nil)
			if err != nil || len(row.Watchers) != 1 || uuid(t, row.Watchers[0].String()) != want {
				t.Fatalf("the watchers of a watched issue = %v (%v), want the caller alone", row, err)
			}
		}
		setWatchers := func(issue map[string]any, watchers ...string) {
			ids := make([]dbtypes.IdentityUUID, len(watchers))
			for i, w := range watchers {
				ids[i] = id(w)
			}
			if _, err := db.GetIssueRepository().UpdateOne(writer, id(issue["id"]), &orm.IssueUpdate{Watchers: &ids}); err != nil {
				t.Fatalf("set the watchers: %v", err)
			}
		}
		setWatchers(kims, alice, bob)
		for _, c := range []struct {
			issue map[string]any
			body  string
		}{{kims, "On a shared issue"}, {lees, "On Lee's issue"}} {
			issue := id(c.issue["id"])
			if _, err := db.GetCommentRepository().CreateOne(writer, &dbtypes.Comment{Issue: dbtypes.Issue{Id: &issue}, Body: c.body}); err != nil {
				t.Fatalf("comment: %v", err)
			}
		}
		sorted := func(values []string) []string { slices.Sort(values); return values }
		watched := func(c client) []string { return sorted(all(t, c, "/watching/issues", "", "title")) }
		comments := func(c client) []string { return sorted(all(t, c, "/watching/comments", "", "body")) }
		for _, tc := range []struct {
			what      string
			got, want []string
		}{
			{"kim's issues", watched(kim), []string{"Watched by Kim"}},
			{"lee's issues", watched(lee), []string{"Watched by Kim", "Watched by Lee"}},
			{"a caller no list holds", watched(sam), []string{}},
			{"kim's comments", comments(kim), []string{"On a shared issue"}},
			{"lee's comments", comments(lee), []string{"On Lee's issue", "On a shared issue"}},
			{"the comments of a caller no list holds", comments(sam), []string{}},
			{"a caller that is no user", watched(as("billing-worker")), []string{}},
		} {
			if !slices.Equal(tc.got, tc.want) {
				t.Errorf("%s: %v, want %v", tc.what, tc.got, tc.want)
			}
		}
		path := func(issue map[string]any) string { return "/watching/issues/" + fmt.Sprint(issue["id"]) }
		if got := lee.get(path(kims)).data(t); got["title"] != "Watched by Kim" {
			t.Errorf("an issue the caller watches: %v", got)
		}
		refused(t, "an issue the caller does not watch", kim.get(path(lees)), 404, "not_found", "Issue not found")
		refused(t, "an issue read by a caller no list holds", sam.get(path(kims)), 404, "not_found", "Issue not found")
		refused(t, "an issue updated by a caller no list holds", sam.patch(path(lees), map[string]any{"title": "Sam was here"}), 404, "not_found", "Issue not found")
		if got := column(t, "issue", "title", lees["id"]); got != "Watched by Lee" {
			t.Errorf("the issue reads %q after the refused update", got)
		}
		if got := lee.patch(path(lees), map[string]any{"title": "Still watched by Lee"}).data(t); got["title"] != "Still watched by Lee" {
			t.Errorf("an issue updated by its watcher: %v", got)
		}
		// Once the list no longer holds Lee, Lee is out.
		setWatchers(kims, alice)
		if got := watched(lee); !slices.Equal(got, []string{"Still watched by Lee"}) {
			t.Errorf("lee's issues once removed: %v", got)
		}
		refused(t, "an issue whose list no longer holds the caller", lee.get(path(kims)), 404, "not_found", "Issue not found")
		refused(t, "a watched issue created by a caller that is no user", as("billing-worker").post(watching, map[string]any{"title": "x"}), 403, "forbidden", "Access denied")
	})

	watchersOf := func(t *testing.T, data map[string]any) []string {
		t.Helper()
		raw, ok := data["watchers"].([]any)
		if !ok {
			if data["watchers"] == nil {
				return nil
			}
			t.Fatalf("watchers = %T (%v), want list", data["watchers"], data["watchers"])
		}
		out := make([]string, len(raw))
		for i, item := range raw {
			out[i] = uuid(t, item)
		}
		return out
	}

	t.Run("a list operation adds and removes the caller, idempotently", func(t *testing.T) {
		kim, lee := as(alice), as(bob)
		tracked := ada.post("/teams/"+fmt.Sprint(ops["id"])+"/issues", map[string]any{"title": "Track watchers"}).data(t)
		watchPath := "/issues/" + fmt.Sprint(tracked["id"]) + "/watch"

		// Unauthenticated and unnamed callers are refused.
		refused(t, "watch with no caller", nobody.put(watchPath), 401, "", "Authentication required")
		refused(t, "unwatch with no caller", nobody.delete(watchPath), 401, "", "Authentication required")
		refused(t, "watch by caller with no UUID", as("billing-worker").put(watchPath), 403, "forbidden", "Access denied")
		refused(t, "unwatch by caller with no UUID", as("billing-worker").delete(watchPath), 403, "forbidden", "Access denied")
		refused(t, "watch on missing issue", kim.put("/issues/"+missing+"/watch"), 404, "not_found", "Issue not found")
		refused(t, "unwatch on missing issue", kim.delete("/issues/"+missing+"/watch"), 404, "not_found", "Issue not found")

		// Add caller to NULL watchers column.
		got := kim.put(watchPath).data(t)
		if w := watchersOf(t, got); !slices.Equal(w, []string{alice}) {
			t.Fatalf("after kim watches: watchers = %v, want [%s]", w, alice)
		}
		updatedAt1 := column(t, "issue", "updated_at", tracked["id"])
		if updatedAt1 == "" {
			t.Fatal("expected updated_at to be stamped on first watch")
		}

		// Idempotent re-add preserves updatedAt and avoids duplicates.
		time.Sleep(5 * time.Millisecond)
		got = kim.put(watchPath).data(t)
		if w := watchersOf(t, got); !slices.Equal(w, []string{alice}) {
			t.Errorf("after idempotent watch: watchers = %v, want [%s]", w, alice)
		}
		if after := column(t, "issue", "updated_at", tracked["id"]); after != updatedAt1 {
			t.Errorf("idempotent watch changed updated_at from %q to %q", updatedAt1, after)
		}

		// Second caller appends in order.
		got = lee.put(watchPath).data(t)
		if w := watchersOf(t, got); !slices.Equal(w, []string{alice, bob}) {
			t.Errorf("after lee watches: watchers = %v, want [%s %s]", w, alice, bob)
		}

		// Remove first caller.
		got = kim.delete(watchPath).data(t)
		if w := watchersOf(t, got); !slices.Equal(w, []string{bob}) {
			t.Errorf("after kim unwatches: watchers = %v, want [%s]", w, bob)
		}
		updatedAt2 := column(t, "issue", "updated_at", tracked["id"])

		// Idempotent re-remove preserves updatedAt.
		time.Sleep(5 * time.Millisecond)
		got = kim.delete(watchPath).data(t)
		if w := watchersOf(t, got); !slices.Equal(w, []string{bob}) {
			t.Errorf("after idempotent unwatch: watchers = %v, want [%s]", w, bob)
		}
		if after := column(t, "issue", "updated_at", tracked["id"]); after != updatedAt2 {
			t.Errorf("idempotent unwatch changed updated_at from %q to %q", updatedAt2, after)
		}

		// Removing the last watcher leaves an empty list.
		got = lee.delete(watchPath).data(t)
		if w := watchersOf(t, got); len(w) != 0 {
			t.Errorf("after lee unwatches: watchers = %v, want empty", w)
		}
	})

	t.Run("a list operation adds and removes a member with max, row rule and concurrency", func(t *testing.T) {
		const (
			dave  = "44444444-4444-4444-8444-444444444444"
			erin  = "55555555-5555-4555-8555-555555555555"
			frank = "66666666-6666-4666-8666-666666666666"
		)
		kim, lee, sam, writer := as(alice), as(bob), as(carol), as(carol+":issues.write")
		bounded := ada.post("/teams/"+fmt.Sprint(ops["id"])+"/issues", map[string]any{"title": "Bounded watchers"}).data(t)
		idStr := fmt.Sprint(bounded["id"])
		watchersBase := "/issues/" + idStr + "/watchers/"

		// Start with alice watching.
		kim.put("/issues/" + idStr + "/watch").data(t)

		// Row rule keeps non-watchers without overridePermission out (404).
		refused(t, "add watcher by non-watcher", sam.put(watchersBase+bob), 404, "not_found", "Issue not found")
		refused(t, "remove watcher by non-watcher", sam.delete(watchersBase+alice), 404, "not_found", "Issue not found")

		// overridePermission ("issues.write") lifts the row rule.
		got := writer.put(watchersBase + bob).data(t)
		if w := watchersOf(t, got); !slices.Equal(w, []string{alice, bob}) {
			t.Fatalf("after override add: watchers = %v, want [%s %s]", w, alice, bob)
		}

		// Existing watcher can add another member without issues.write.
		got = kim.put(watchersBase + carol).data(t)
		if w := watchersOf(t, got); !slices.Equal(w, []string{alice, bob, carol}) {
			t.Fatalf("after watcher add: watchers = %v, want [%s %s %s]", w, alice, bob, carol)
		}

		// Two concurrent adds where BOTH stay.
		start := make(chan struct{})
		var wg sync.WaitGroup
		replies := make([]reply, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			replies[0] = kim.put(watchersBase + dave)
		}()
		go func() {
			defer wg.Done()
			<-start
			replies[1] = lee.put(watchersBase + erin)
		}()
		close(start)
		wg.Wait()
		for i, r := range replies {
			if r.status != http.StatusOK {
				t.Fatalf("concurrent add %d: status %d body %s, want 200", i, r.status, r.raw)
			}
		}
		current := kim.get("/watching/issues/" + idStr).data(t)
		gotWatchers := watchersOf(t, current)
		sortedWatchers := slices.Clone(gotWatchers)
		slices.Sort(sortedWatchers)
		wantAll := []string{alice, bob, carol, dave, erin}
		if !slices.Equal(sortedWatchers, wantAll) {
			t.Fatalf("after concurrent adds: watchers = %v, want all of %v", gotWatchers, wantAll)
		}

		// Re-adding an existing member when at max (5) still succeeds as a no-op!
		updatedAtAtMax := column(t, "issue", "updated_at", bounded["id"])
		time.Sleep(5 * time.Millisecond)
		got = kim.put(watchersBase + alice).data(t)
		if w := watchersOf(t, got); len(w) != 5 {
			t.Errorf("re-add existing at max: len(watchers) = %d, want 5", len(w))
		}
		if after := column(t, "issue", "updated_at", bounded["id"]); after != updatedAtAtMax {
			t.Errorf("re-add existing at max changed updated_at from %q to %q", updatedAtAtMax, after)
		}

		// Adding a 6th distinct member is refused with HTTP 422 (max: 5).
		refused(t, "6th watcher past max 5", kim.put(watchersBase+frank), 422, "unprocessable_entity", "watchers holds at most 5 entries")
		if after := column(t, "issue", "updated_at", bounded["id"]); after != updatedAtAtMax {
			t.Errorf("refused 6th add changed updated_at from %q to %q", updatedAtAtMax, after)
		}

		// Removing one member frees a slot so the 6th member can now be added.
		got = kim.delete(watchersBase + erin).data(t)
		if w := watchersOf(t, got); len(w) != 4 || slices.Contains(w, erin) {
			t.Fatalf("after removing erin: watchers = %v", w)
		}
		got = kim.put(watchersBase + frank).data(t)
		if w := watchersOf(t, got); len(w) != 5 || !slices.Contains(w, frank) {
			t.Fatalf("after adding frank: watchers = %v, want 5 containing %s", w, frank)
		}
	})

	// A merge (D147): the label of the path's key folded into the label of
	// {into}, through the repositories' merge, answering the one that stays.
	labeler := as(alice + ":labels.write")
	t.Run("a merge folds one label into another and answers the label that stays", func(t *testing.T) {
		from := labeler.post("/labels", map[string]any{"name": "defect"}).data(t)
		into := labeler.post("/labels", map[string]any{"name": "bug"}).data(t)
		stayed := labeler.post("/labels/"+fmt.Sprint(from["id"])+"/merge/"+fmt.Sprint(into["id"]), nil).data(t)
		if uuid(t, stayed["id"]) != uuid(t, into["id"]) || stayed["name"] != "bug" || len(stayed) != 2 {
			t.Errorf("the merge answered %v, want the label bug", stayed)
		}
		refused(t, "a read of the label merged away", labeler.get("/labels/"+fmt.Sprint(from["id"])), 404, "not_found", "Label not found")
		if got := labeler.get("/labels/" + fmt.Sprint(into["id"])).data(t); got["name"] != "bug" {
			t.Errorf("the label that stays reads %v", got)
		}
		if rows, err := reads.count(ctx, "label", uuid(t, from["id"])); err != nil || rows != 0 {
			t.Errorf("the label merged away is %d rows (%v), want none", rows, err)
		}
	})

	t.Run("a merge of a label that is not there, or into one, is not found, and one into itself is a conflict", func(t *testing.T) {
		kept := labeler.post("/labels", map[string]any{"name": "triage"}).data(t)
		id := fmt.Sprint(kept["id"])
		refused(t, "a merge of a label no row holds", labeler.post("/labels/"+missing+"/merge/"+id, nil), 404, "not_found", "Label not found")
		refused(t, "a merge into a label no row holds", labeler.post("/labels/"+id+"/merge/"+missing, nil), 404, "not_found", "Label not found")
		// Each server words the conflict its own way, with one code and status.
		got := labeler.post("/labels/"+id+"/merge/"+id, nil)
		t.Logf("a merge of a label into itself: %d %s", got.status, got.raw)
		if got.status != http.StatusConflict || got.body["code"] != "conflict" || got.body["status"] != float64(http.StatusConflict) {
			t.Errorf("a merge of a label into itself: %d %s, want a 409 conflict", got.status, got.raw)
		}
		if got := labeler.get("/labels/" + id).data(t); got["name"] != "triage" {
			t.Errorf("the label merged into itself reads %v", got)
		}
		refused(t, "a merge without labels.write", ada.post("/labels/"+id+"/merge/"+id, nil), 403, "", "Insufficient permissions")
	})

	t.Run("the operation the project writes reaches its implementation", func(t *testing.T) {
		got := ada.get("/teams/" + fmt.Sprint(core["id"]) + "/summary").data(t)
		// Crash on every save is started, Fix typo deleted: two are open.
		if uuid(t, got["teamId"]) != uuid(t, core["id"]) || got["openIssues"] != float64(2) || len(got) != 2 {
			t.Errorf("the summary = %v, want two open issues", got)
		}
	})
}

// maps is a copy of query.
func maps(query url.Values) url.Values {
	out := url.Values{}
	for name, values := range query {
		out[name] = slices.Clone(values)
	}
	return out
}
`

// TestTableOperationsGoServerSealsAnEncryptedColumn builds fixture-tracker-db
// and fixture-tracker-api with Comment.body marked Encrypted<string> and
// CommentView.body marked @decrypted (D85, D106, #679). Outside -short it
// always runs `go mod tidy` and `go vet` on the generated Go API module, and
// runs the HTTP encryption round-trip against Postgres when
// SUPERSCHEMATIC_RULES_TEST_DATABASE_URL is set.
func TestTableOperationsGoServerSealsAnEncryptedColumn(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Go server's encrypted column in -short mode")
	}
	const keyType, keyField = "TrackerKeys", "TRACKER_FIELD_KEYS"
	paths := testpaths.Local(t)
	outputRoot := t.TempDir()
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	load := func(service string) (*ir.Schema, *schemaconfig.SchemaConfig) {
		t.Helper()
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		switch service {
		case "fixture-tracker-db":
			for _, f := range schema.Types["Comment"].Fields {
				if f != nil && f.Name == "body" {
					f.EncryptedAtRest, f.Secret = true, true
				}
			}
			sql, _ := cfg.Outputs["sql"].(map[string]any)
			if sql == nil {
				sql = map[string]any{"enabled": true}
				cfg.Outputs["sql"] = sql
			}
			sql["encryption"] = map[string]any{"key": keyType + "." + keyField}
		case "fixture-tracker-api":
			for _, f := range schema.Types["CommentView"].Fields {
				if f != nil && f.Name == "body" {
					f.Decrypted = true
				}
			}
			schema.Types[keyType] = &ir.TypeDef{
				Name:    keyType,
				Role:    ir.RoleEmbeddedStruct,
				EnvVars: true,
				Fields: []*ir.FieldDef{{
					Name:     keyField,
					TypeRef:  ir.TypeRef{Name: "string"},
					Required: true,
					Secret:   true,
				}},
			}
		}
		return schema, cfg
	}
	for _, service := range []string{"fixture-tracker-db", "fixture-tracker-api"} {
		schema, cfg := load(service)
		if _, err := Run(schema, cfg, Options{
			OutputRoot: outputRoot,
			Paths:      paths,
			Naming:     naming.Default(),
			Clock:      clock,
			LoadDependency: func(name string) (*ir.Schema, error) {
				s, _ := load(name)
				return s, nil
			},
			DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
				_, c := load(name)
				return c, true
			},
		}); err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
	}

	apiDir := APIDir(outputRoot, "fixture-tracker-api")
	if err := os.MkdirAll(filepath.Join(apiDir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, "fixture-tracker-db"), "create.sql"), filepath.Join(apiDir, "testdata", "create.sql"))
	if err := os.WriteFile(filepath.Join(apiDir, "encrypted_table_ops_test.go"), []byte(goEncryptedTableOpsTest), 0o644); err != nil {
		t.Fatal(err)
	}

	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	steps := [][]string{{"mod", "tidy"}, {"vet", "./..."}}
	if os.Getenv(behaviorServerDatabaseEnv) != "" {
		steps = append(steps, []string{"test", "-count=1", "-v", "-run", "TestEncryptedTableOperations", "./..."})
	}
	for _, args := range steps {
		cmd := exec.Command("go", args...)
		cmd.Dir = apiDir
		cmd.Env = append(cmd.Environ(), env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %s in encrypted Go API module: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}

const goEncryptedTableOpsTest = `package fixturetrackerapi_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/http/go/paging"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"go.uber.org/zap"

	api "example.com/schemas/api/fixture-tracker-api"
	orm "example.com/schemas/orm/fixture-tracker-db"
	types "example.com/schemas/types/go/fixture-tracker-api"
)

type encTeamsImpl struct{}

func (encTeamsImpl) SummarizeTeam(context.Context, types.IdentityUUID) (*types.TeamSummary, error) {
	return &types.TeamSummary{}, nil
}

// encIssuesImpl writes listIssues, which the Go server leaves to the
// project here: its filter's commentBody reads comments.body, which is
// sealed, and the Go repository keeps no filter on a sealed column. The
// test lists no issues.
type encIssuesImpl struct{}

func (encIssuesImpl) ListIssues(context.Context, types.IdentityUUID, *string, api.IssuesListIssuesFilter, paging.Request) (paging.Page[types.IssueView], error) {
	return paging.Page[types.IssueView]{}, errors.New("listIssues is not served in this test")
}

func TestEncryptedTableOperations(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run against Postgres")
	}
	ctx := context.Background()
	schema := fmt.Sprintf("go_enc_table_ops_%d", os.Getpid())
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec(ctx, fmt.Sprintf("DROP SCHEMA IF EXISTS %q CASCADE; CREATE SCHEMA %q", schema, schema)); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = admin.Exec(ctx, fmt.Sprintf("DROP SCHEMA IF EXISTS %q CASCADE", schema)) }()
	ddl, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// public, after the test's schema, holds the extensions create.sql
	// names (Team.key is an Identity.Slug, a CITEXT column).
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, string(ddl)); err != nil {
		t.Fatal(err)
	}

	rawKey := bytes.Repeat([]byte{0x22}, 32)
	db, err := orm.ConnectWithPool(pool, orm.WithFieldKeys(base64.StdEncoding.EncodeToString(rawKey)))
	if err != nil {
		t.Fatal(err)
	}

	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := session.ContextWithPrincipalID(req.Context(), "00000000-0000-4000-8000-0000000000a1")
			ctx = session.ContextWithRoles(ctx, []session.Role{{
				Name:        "admin",
				Permissions: []string{"teams.write", "members.write", "labels.write", "issues.read", "issues.write"},
			}})
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	if err := api.RegisterRoutes(r, api.Config{
		Logger:          zap.NewNop(),
		DB:              db,
		Implementations: api.Implementations{Teams: encTeamsImpl{}, Issues: encIssuesImpl{}},
	}); err != nil {
		t.Fatal(err)
	}

	call := func(method, path string, body any) map[string]any {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s = %d: %s", method, path, rec.Code, rec.Body.String())
		}
		var resp struct {
			Data map[string]any ` + "`json:\"data\"`" + `
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.Data
	}

	team := call("POST", "/api/teams", map[string]any{"key": "enc", "name": "Encrypted"})
	issue := call("POST", fmt.Sprintf("/api/teams/%s/issues", team["id"]), map[string]any{"title": "Secret"})
	plaintext := "top-secret go comment"
	comment := call("POST", fmt.Sprintf("/api/issues/%s/comments", issue["id"]), map[string]any{"body": plaintext})
	if comment["body"] != plaintext {
		t.Fatalf("created comment body = %v, want %q", comment["body"], plaintext)
	}
	var stored string
	if err := pool.QueryRow(ctx, "SELECT body FROM comment LIMIT 1").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stored, "v1:") || strings.Contains(stored, plaintext) {
		t.Fatalf("stored body = %q, want v1: ciphertext envelope without plaintext", stored)
	}
}
`

// TestTableOperationsGoServerWritesABehaviorTable builds fixture-workflow-db
// and fixture-workflow-view-api (a table composing Workflow with start-state
// @tableOperation create, exercising orm.WithBehaviorCaller in tables.tmpl,
// #679). Outside -short it always verifies codegen, `go mod tidy`, and `go vet`,
// and runs HTTP tests against Postgres when SUPERSCHEMATIC_RULES_TEST_DATABASE_URL
// is set.
func TestTableOperationsGoServerWritesABehaviorTable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Go server's behavior table in -short mode")
	}
	paths := testpaths.Local(t)
	outputRoot := t.TempDir()
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	loadDependency := func(name string) (*ir.Schema, error) {
		return loader.LoadService(filepath.Join(tsFixtures, name))
	}
	for _, service := range []string{"fixture-workflow-db", "fixture-workflow-view-api"} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		types, _ := cfg.Outputs["types"].(map[string]any)
		if types == nil {
			types = map[string]any{}
			cfg.Outputs["types"] = types
		}
		types["go"] = map[string]any{"enabled": true}
		if service != "fixture-workflow-db" {
			cfg.Outputs["api"] = map[string]any{"enabled": true, "language": APILanguageGo}
		}
		if _, err := Run(schema, cfg, Options{
			OutputRoot:     outputRoot,
			Paths:          paths,
			Naming:         naming.Default(),
			Clock:          clock,
			LoadDependency: loadDependency,
		}); err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
	}

	apiDir := APIDir(outputRoot, "fixture-workflow-view-api")
	tablesBytes, err := os.ReadFile(filepath.Join(apiDir, "tables.go"))
	if err != nil {
		t.Fatal(err)
	}
	tables := string(tablesBytes)
	for _, want := range []string{
		"orm.WithBehaviorCaller(callerContext(ctx), behaviorCaller(ctx))",
		"repo.Status().Transition(",
	} {
		if !strings.Contains(tables, want) {
			t.Errorf("fixture-workflow-view-api tables.go missing %q", want)
		}
	}
	if err := os.MkdirAll(filepath.Join(apiDir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, "fixture-workflow-db"), "create.sql"), filepath.Join(apiDir, "testdata", "create.sql"))
	if err := os.WriteFile(filepath.Join(apiDir, "behavior_table_ops_test.go"), []byte(goBehaviorTableOpsTest), 0o644); err != nil {
		t.Fatal(err)
	}

	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	steps := [][]string{{"mod", "tidy"}, {"vet", "./..."}}
	if os.Getenv(behaviorServerDatabaseEnv) != "" {
		steps = append(steps, []string{"test", "-count=1", "-v", "-run", "TestBehaviorTableOperations", "./..."})
	}
	for _, args := range steps {
		cmd := exec.Command("go", args...)
		cmd.Dir = apiDir
		cmd.Env = append(cmd.Environ(), env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %s in behavior Go API module: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}

const goBehaviorTableOpsTest = `package fixtureworkflowviewapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"go.uber.org/zap"

	api "example.com/schemas/api/fixture-workflow-view-api"
	orm "example.com/schemas/orm/fixture-workflow-db"
	types "example.com/schemas/types/go/fixture-workflow-view-api"
)

// orderViews implements OrderViews' one operation the generated code does
// not serve, getOrderView, which is no @tableOperation; this test calls only
// placeOrder.
type orderViews struct{}

func (orderViews) GetOrderView(context.Context, types.IdentityUUID) (*types.OrderView, error) {
	return nil, fmt.Errorf("getOrderView is not called here")
}

func TestBehaviorTableOperations(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run against Postgres")
	}
	ctx := context.Background()
	schema := fmt.Sprintf("go_beh_table_ops_%d", os.Getpid())
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec(ctx, fmt.Sprintf("DROP SCHEMA IF EXISTS %q CASCADE; CREATE SCHEMA %q", schema, schema)); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = admin.Exec(ctx, fmt.Sprintf("DROP SCHEMA IF EXISTS %q CASCADE", schema)) }()
	ddl, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, string(ddl)); err != nil {
		t.Fatal(err)
	}

	db, err := orm.ConnectWithPool(pool)
	if err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := session.ContextWithPrincipalID(req.Context(), "00000000-0000-4000-8000-0000000000a1")
			ctx = session.ContextWithRoles(ctx, []session.Role{{
				Name:        "operator",
				Permissions: []string{"orders.create", "orders.read"},
			}})
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	if err := api.RegisterRoutes(r, api.Config{
		Logger:          zap.NewNop(),
		DB:              db,
		Implementations: api.Implementations{OrderViews: orderViews{}},
	}); err != nil {
		t.Fatal(err)
	}

	// paid is a state draft, the Workflow's initial one, moves to by a
	// transition that names no permission.
	body := bytes.NewBufferString(` + "`" + `{"title":"ORD-1","status":"paid"}` + "`" + `)
	req := httptest.NewRequest("POST", "/api/orders", body)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/orders = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data map[string]any ` + "`json:\"data\"`" + `
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Data["status"] != "paid" || resp.Data["title"] != "ORD-1" {
		t.Fatalf("placed order = %v, want ORD-1 in paid", resp.Data)
	}
}
`
