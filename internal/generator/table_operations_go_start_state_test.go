package generator

import (
	"encoding/json"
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

var goStartStateCases = []string{
	"omitting or passing the initial start state skips the transition",
	"passing a reachable start state transitions atomically in the same tx",
	"passing a disallowed start state returns 409 and rolls back the create",
	"passing an unknown start state returns a client error and rolls back the create",
	"an unauthenticated request is refused before creating a row",
}

// TestTableOperationsGoStartState builds fixture-workflow-db and
// fixture-workflow-view-api as a Go server, once with the sqlite dialect listed
// first and once on Postgres (D109, D116), and calls POST /api/orders
// (OrderViews.placeOrder, a @tableOperation create with ir.TableOperation.Starts)
// over HTTP against the generated handlers and ORM repositories.
//
// The test runs outside -short; the Postgres subtest skips when
// SUPERSCHEMATIC_RULES_TEST_DATABASE_URL is unset, while the SQLite subtest
// needs no external database.
func TestTableOperationsGoStartState(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Go server's start-state table operations in -short mode")
	}
	paths := testpaths.Local(t)
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			if dialect == "postgres" && os.Getenv(behaviorServerDatabaseEnv) == "" {
				t.Skip("set " + behaviorServerDatabaseEnv + " to run the generated Go server's start-state test against Postgres")
			}
			runStartStateGoServer(t, paths, dialect, nil, goStartStateTest, goStartStateCases)
		})
	}
}

// TestTableOperationsGoStartStateForbiddenPermission verifies on SQLite that
// when a Workflow transition from the initial state requires a permission, a
// caller lacking it gets 403 forbidden and the row creation is rolled back
// completely (0 rows inserted), while omitting or passing the initial state
// skips the transition and a caller holding the permission succeeds at version 2.
func TestTableOperationsGoStartStateForbiddenPermission(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Go server's permission-gated start-state test in -short mode")
	}
	paths := testpaths.Local(t)
	mutateDB := func(t *testing.T, schema *ir.Schema) {
		t.Helper()
		order := schema.Types["Order"]
		if order == nil {
			t.Fatal("fixture-workflow-db has no Order table")
		}
		updated := false
		for i := range order.Behaviors {
			if order.Behaviors[i].Field != "status" || order.Behaviors[i].Name != ir.WorkflowBehavior {
				continue
			}
			order.Behaviors[i].Config = json.RawMessage(`{"initial":"draft","states":["draft","paid","shipped"],"transitions":[{"from":"draft","permission":"orders.pay","to":"paid"},{"from":"paid","permission":"orders.ship","to":"shipped"}]}`)
			updated = true
		}
		if !updated {
			t.Fatal("Order has no status Workflow behavior")
		}
	}
	cases := []string{
		"a caller without the transition permission gets 403 and 0 rows inserted",
		"omitting or passing the initial state needs no transition permission",
		"a caller holding the transition permission transitions atomically",
	}
	runStartStateGoServer(t, paths, "sqlite", mutateDB, goStartStateForbiddenTest, cases)
}

func runStartStateGoServer(t *testing.T, paths naming.LocalPaths, dialect string, mutateDB func(*testing.T, *ir.Schema), testSource string, expectedCases []string, goNaming ...naming.GoConfig) {
	t.Helper()
	names := naming.Default()
	for _, config := range goNaming {
		names.Go = config
	}
	const dbName, apiName = "fixture-workflow-db", "fixture-workflow-view-api"
	outputRoot := t.TempDir()
	configure := func(service string, cfg *schemaconfig.SchemaConfig) {
		types, _ := cfg.Outputs["types"].(map[string]any)
		if types == nil {
			types = map[string]any{}
			cfg.Outputs["types"] = types
		}
		types["go"] = map[string]any{"enabled": true}
		switch service {
		case dbName:
			sqlCfg, _ := cfg.Outputs["sql"].(map[string]any)
			if sqlCfg == nil {
				sqlCfg = map[string]any{"enabled": true}
				cfg.Outputs["sql"] = sqlCfg
			}
			if dialect == "sqlite" {
				sqlCfg["dialects"] = []any{"sqlite", "postgres"}
			}
		case apiName:
			cfg.Outputs["api"] = map[string]any{"enabled": true, "language": APILanguageGo}
		}
	}
	loadDB := func() (*ir.Schema, *schemaconfig.SchemaConfig, error) {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, dbName))
		if err != nil {
			return nil, nil, err
		}
		if mutateDB != nil {
			mutateDB(t, schema)
		}
		return schema, cfg, nil
	}

	for _, service := range []string{dbName, apiName} {
		var (
			schema *ir.Schema
			cfg    *schemaconfig.SchemaConfig
			err    error
		)
		if service == dbName {
			schema, cfg, err = loadDB()
		} else {
			schema, cfg, err = loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
		}
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		configure(service, cfg)
		result, err := Run(schema, cfg, Options{
			OutputRoot: outputRoot,
			Paths:      paths,
			Naming:     names,
			Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			LoadDependency: func(name string) (*ir.Schema, error) {
				if name == dbName {
					dep, _, err := loadDB()
					return dep, err
				}
				return loader.LoadService(filepath.Join(tsFixtures, name))
			},
			DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
				_, depCfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, name))
				if err != nil {
					return nil, false
				}
				configure(name, depCfg)
				return depCfg, true
			},
		})
		if err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
		for _, warning := range result.Warnings {
			t.Errorf("%s: the build warned: %s", service, warning)
		}
	}

	apiDir := APIDir(outputRoot, apiName)
	for file, wants := range map[string][]string{
		"tables.go":     {"func tableOrderViewsPlaceOrder(", "repo.Status().Transition(", "repo.GetOne("},
		"interfaces.go": {"GetOrderView(ctx context.Context, id types.IdentityUUID) (*types.OrderView, error)"},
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
	files := map[string]string{
		"start_state_e2e_test.go": testSource,
	}
	var goCmds [][]string
	if dialect == "sqlite" {
		create, err := os.ReadFile(filepath.Join(SQLDir(outputRoot, dbName), SQLiteSubdir, "create.sql"))
		if err != nil {
			t.Fatalf("read SQLite DDL for %s: %v", dbName, err)
		}
		files[filepath.Join("testdata", "sqlite.sql")] = string(create)
		files["start_state_sqlite_test.go"] = goStartStateOnSQLite
		goCmds = [][]string{
			{"mod", "edit", "-require=modernc.org/sqlite@" + sqliteDriverVersion},
			{"mod", "tidy"},
			{"vet", "./..."},
			{"test", "-count=1", "-v", "-run", "^TestStartState$", "./..."},
		}
	} else {
		pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, dbName), "create.sql"), filepath.Join(apiDir, "testdata", "create.sql"))
		goCmds = [][]string{
			{"mod", "tidy"},
			{"vet", "./..."},
			{"test", "-count=1", "-v", "-run", "^TestStartState$", "./..."},
		}
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(apiDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	var out []byte
	for _, args := range goCmds {
		cmd := exec.Command("go", args...)
		cmd.Dir = apiDir
		cmd.Env = append(cmd.Environ(), env...)
		var err error
		out, err = cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s in generated %s module (%s): %v\n%s", strings.Join(args, " "), apiName, dialect, err, out)
		}
	}
	t.Logf("generated %s start-state tests (%s):\n%s", apiName, dialect, out)
	for _, name := range expectedCases {
		if want := "--- PASS: TestStartState/" + strings.ReplaceAll(name, " ", "_") + " "; !strings.Contains(string(out), want) {
			t.Errorf("the generated module's test (%s) did not pass %q", dialect, name)
		}
	}
}

const goStartStateOnSQLite = `package fixtureworkflowviewapi_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	orm "example.com/schemas/orm/fixture-workflow-db"
)

func init() {
	openSQLite = func(t *testing.T) orm.DatabaseInterface {
		t.Helper()
		ctx := context.Background()
		ddl, err := os.ReadFile("testdata/sqlite.sql")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := sql.Open("sqlite", orm.SQLiteDSN(filepath.Join(t.TempDir(), "orders.sqlite")))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
			t.Fatalf("apply SQLite DDL: %v", err)
		}
		db, err := orm.OpenSQLite(ctx, raw)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)
		return db
	}
}
`

func goStartStateSource(extraImports, body string) string {
	return `package fixtureworkflowviewapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
` + extraImports + `
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"go.uber.org/zap"

	api "example.com/schemas/api/fixture-workflow-view-api"
	orm "example.com/schemas/orm/fixture-workflow-db"
	types "example.com/schemas/types/go/fixture-workflow-view-api"
	dbtypes "example.com/schemas/types/go/fixture-workflow-db"
)
` + goStartStateHelpers + body
}

const goStartStateHelpers = `

var openSQLite func(t *testing.T) orm.DatabaseInterface

func openDatabase(t *testing.T) orm.DatabaseInterface {
	t.Helper()
	if openSQLite != nil {
		return openSQLite(t)
	}
	target := os.Getenv("` + behaviorServerDatabaseEnv + `")
	if target == "" {
		t.Skip("set ` + behaviorServerDatabaseEnv + ` to run the generated Go server's start-state test against Postgres")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("start_state_go_%d", time.Now().UnixNano())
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
	return db
}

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

type orderViewsImpl struct{ db orm.DatabaseInterface }

func (o orderViewsImpl) GetOrderView(ctx context.Context, id types.IdentityUUID) (*types.OrderView, error) {
	row, err := o.db.GetOrderRepository().GetOne(ctx, id, nil)
	if err != nil {
		return nil, err
	}
	view := &types.OrderView{
		Title:           row.Title,
		Status:          string(row.Status),
		StatusEnteredAt: row.StatusEnteredAt,
	}
	if row.Id != nil {
		view.Id = *row.Id
	}
	return view, nil
}

type reply struct {
	status int
	body   map[string]any
	raw    string
}

func startServer(t *testing.T, db orm.DatabaseInterface) string {
	t.Helper()
	router := chi.NewRouter()
	router.Use(authenticate)
	if err := api.RegisterRoutes(router, api.Config{
		DB:              db,
		Logger:          zap.NewNop(),
		Implementations: api.Implementations{OrderViews: orderViewsImpl{db: db}},
	}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return server.URL
}

func call(t *testing.T, base, method, path string, body any, token string) reply {
	t.Helper()
	var payload io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		payload = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, base+"/api"+path, payload)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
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
	out := reply{status: resp.StatusCode, raw: strings.TrimSpace(string(raw))}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out.body); err != nil {
			t.Fatalf("%s %s: non-JSON response: %s", method, path, raw)
		}
	}
	return out
}

func titled(t *testing.T, db orm.DatabaseInterface, title string) []*dbtypes.Order {
	t.Helper()
	rows, _, err := db.GetOrderRepository().FindMany(context.Background(), &orm.OrderFilter{Title: &orm.StringFilter{Eq: &title}}, &orm.OrderFindOptions{Fields: orm.OrderFields{}.All()})
	if err != nil {
		t.Fatalf("find orders titled %q: %v", title, err)
	}
	return rows
}
`

var goStartStateTest = goStartStateSource(`	"reflect"
	"sort"
	rules "github.com/parable-work/superschematic/runtime/rules/go"
`, `
func TestStartState(t *testing.T) {
	db := openDatabase(t)
	base := startServer(t, db)
	const sam = "sam"

	t.Run("omitting or passing the initial start state skips the transition", func(t *testing.T) {
		if got := reflect.TypeOf((*api.OrderViewsImplementation)(nil)).Elem(); got.NumMethod() != 1 || got.Method(0).Name != "GetOrderView" {
			t.Fatalf("OrderViewsImplementation = %v, want GetOrderView alone", got)
		}
		for _, body := range []map[string]any{
			{"title": "Plain"},
			{"title": "Plain", "status": nil},
			{"title": "Plain", "status": "draft"},
		} {
			got := call(t, base, http.MethodPost, "/orders", body, sam)
			if got.status != http.StatusOK {
				t.Fatalf("POST /orders %v: status %d body %s", body, got.status, got.raw)
			}
			data, _ := got.body["data"].(map[string]any)
			if data["id"] == nil || data["title"] != "Plain" || data["status"] != "draft" {
				t.Fatalf("POST /orders %v: data = %v", body, data)
			}
		}
		rows := titled(t, db, "Plain")
		if len(rows) != 3 {
			t.Fatalf("Plain rows = %d, want 3", len(rows))
		}
		for i, row := range rows {
			if row.Status != "draft" || row.Version != 1 {
				t.Errorf("Plain[%d]: status=%q version=%d, want draft and 1", i, row.Status, row.Version)
			}
		}
	})

	t.Run("passing a reachable start state transitions atomically in the same tx", func(t *testing.T) {
		got := call(t, base, http.MethodPost, "/orders", map[string]any{"title": "Prepaid", "status": "paid"}, sam)
		if got.status != http.StatusOK {
			t.Fatalf("POST /orders Prepaid: status %d body %s", got.status, got.raw)
		}
		data, _ := got.body["data"].(map[string]any)
		if data["title"] != "Prepaid" || data["status"] != "paid" || data["statusEnteredAt"] == nil {
			t.Fatalf("POST /orders Prepaid: data = %v", data)
		}
		var keys []string
		for k := range data {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if want := []string{"id", "status", "statusEnteredAt", "title"}; !reflect.DeepEqual(keys, want) {
			t.Errorf("response keys = %v, want %v", keys, want)
		}

		rows := titled(t, db, "Prepaid")
		if len(rows) != 1 {
			t.Fatalf("Prepaid rows = %d, want 1", len(rows))
		}
		if rows[0].Status != "paid" || rows[0].Version != 2 {
			t.Fatalf("Prepaid row: status=%q version=%d, want paid and 2", rows[0].Status, rows[0].Version)
		}

		id, _ := data["id"].(string)
		read := call(t, base, http.MethodGet, "/orders/"+id, nil, sam)
		if read.status != http.StatusOK {
			t.Fatalf("GET /orders/%s: status %d body %s", id, read.status, read.raw)
		}
		if readData, _ := read.body["data"].(map[string]any); readData["status"] != "paid" {
			t.Errorf("GET /orders/%s: status = %v, want paid", id, readData["status"])
		}

		// The transitioned order moves on from paid to shipped as any paid order does.
		shipCtx := orm.WithBehaviorCaller(context.Background(), rules.Caller{Subject: "kim", Permissions: []string{"orders.ship"}})
		shipped, err := db.GetOrderRepository().Status().Transition(shipCtx, *rows[0].Id, orm.OrderStatusTransitionParams{To: orm.OrderStatusStateShipped})
		if err != nil {
			t.Fatalf("ship order: %v", err)
		}
		if shipped.To != orm.OrderStatusStateShipped {
			t.Errorf("shipped.To = %q, want shipped", shipped.To)
		}
	})

	t.Run("passing a disallowed start state returns 409 and rolls back the create", func(t *testing.T) {
		got := call(t, base, http.MethodPost, "/orders", map[string]any{"title": "Too far", "status": "shipped"}, sam)
		if got.status != http.StatusConflict {
			t.Fatalf("POST /orders Too far: status %d body %s, want 409", got.status, got.raw)
		}
		if got.body["code"] != "vetoed" {
			t.Errorf("code = %v, want vetoed (body %s)", got.body["code"], got.raw)
		}
		detail, _ := got.body["detail"].(string)
		if !strings.Contains(detail, "no transition leads from draft to shipped; from draft it can move to paid") {
			t.Errorf("detail = %q (body %s)", detail, got.raw)
		}
		details, _ := got.body["details"].(map[string]any)
		if details["vetoCode"] != "transition_not_allowed" {
			t.Errorf("details.vetoCode = %v, want transition_not_allowed (body %s)", details["vetoCode"], got.raw)
		}
		if rows := titled(t, db, "Too far"); len(rows) != 0 {
			t.Fatalf("rolled back create left %d rows: %+v", len(rows), rows)
		}
	})

	t.Run("passing an unknown start state returns a client error and rolls back the create", func(t *testing.T) {
		got := call(t, base, http.MethodPost, "/orders", map[string]any{"title": "Nowhere", "status": "lost"}, sam)
		if got.status < 400 || got.status >= 500 {
			t.Fatalf("POST /orders Nowhere: status %d body %s, want 4xx", got.status, got.raw)
		}
		if !strings.Contains(got.raw, "lost") {
			t.Errorf("response body %s does not mention lost", got.raw)
		}
		if rows := titled(t, db, "Nowhere"); len(rows) != 0 {
			t.Fatalf("rolled back create left %d rows: %+v", len(rows), rows)
		}
	})

	t.Run("an unauthenticated request is refused before creating a row", func(t *testing.T) {
		got := call(t, base, http.MethodPost, "/orders", map[string]any{"title": "Anonymous", "status": "paid"}, "")
		if got.status != http.StatusUnauthorized {
			t.Fatalf("POST /orders Anonymous: status %d body %s, want 401", got.status, got.raw)
		}
		if rows := titled(t, db, "Anonymous"); len(rows) != 0 {
			t.Fatalf("refused create left %d rows: %+v", len(rows), rows)
		}
	})
}
`)

var goStartStateForbiddenTest = goStartStateSource("", `
func TestStartState(t *testing.T) {
	db := openDatabase(t)
	base := startServer(t, db)
	const (
		sam     = "sam"
		cashier = "sam:orders.pay"
	)

	t.Run("a caller without the transition permission gets 403 and 0 rows inserted", func(t *testing.T) {
		got := call(t, base, http.MethodPost, "/orders", map[string]any{"title": "Unpaid", "status": "paid"}, sam)
		if got.status != http.StatusForbidden {
			t.Fatalf("POST /orders Unpaid: status %d body %s, want 403", got.status, got.raw)
		}
		if rows := titled(t, db, "Unpaid"); len(rows) != 0 {
			t.Fatalf("forbidden create left %d rows: %+v", len(rows), rows)
		}
	})

	t.Run("omitting or passing the initial state needs no transition permission", func(t *testing.T) {
		for _, body := range []map[string]any{
			{"title": "Draft"},
			{"title": "Draft", "status": "draft"},
		} {
			got := call(t, base, http.MethodPost, "/orders", body, sam)
			if got.status != http.StatusOK {
				t.Fatalf("POST /orders %v: status %d body %s", body, got.status, got.raw)
			}
		}
		rows := titled(t, db, "Draft")
		if len(rows) != 2 {
			t.Fatalf("Draft rows = %d, want 2", len(rows))
		}
		for i, row := range rows {
			if row.Status != "draft" || row.Version != 1 {
				t.Errorf("Draft[%d]: status=%q version=%d, want draft and 1", i, row.Status, row.Version)
			}
		}
	})

	t.Run("a caller holding the transition permission transitions atomically", func(t *testing.T) {
		got := call(t, base, http.MethodPost, "/orders", map[string]any{"title": "Authorized", "status": "paid"}, cashier)
		if got.status != http.StatusOK {
			t.Fatalf("POST /orders Authorized: status %d body %s", got.status, got.raw)
		}
		if data, _ := got.body["data"].(map[string]any); data["status"] != "paid" {
			t.Fatalf("POST /orders Authorized: data = %v", data)
		}
		rows := titled(t, db, "Authorized")
		if len(rows) != 1 || rows[0].Status != "paid" || rows[0].Version != 2 {
			t.Fatalf("Authorized rows = %+v, want 1 paid row at version 2", rows)
		}
	})
}
`)
