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
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestGoAccessRevealOnSQLite is TestGoAccessEndToEnd's reveal over a
// SQLite file (D180, #611): fixture-access-go-db listing sqlite first and
// fixture-access-go-api build as build-all builds them, and
// goAccessSQLiteTest, written into the generated API module, serves its
// routes over the ORM's SQLiteDatabase, opened on a file the build's
// SQLite DDL made, with the database's field keys. A caller without the
// reveal's permission reads Contract's sealed terms masked, one with it
// reads them opened, and the reveal writes one access-log row
// (RecordAccess) naming the caller, the operation and the field. It needs
// no database server; it skips in -short mode.
func TestGoAccessRevealOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Go server's reveal on SQLite in -short mode")
	}
	const database, api = "fixture-access-go-db", "fixture-access-go-api"
	outputRoot := t.TempDir()
	schemas := map[string]*ir.Schema{}
	configs := map[string]*schemaconfig.SchemaConfig{}
	for _, service := range []string{database, api} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		schemas[service], configs[service] = schema, cfg
	}
	// The database lists sqlite first, its field keys as they are, less
	// its projection, which SQLite does not hold and the API does not read.
	delete(schemas[database].Types, "DocumentTitle")
	db := *configs[database]
	db.Outputs = maps.Clone(db.Outputs)
	sql := map[string]any{}
	if held, ok := db.Outputs["sql"].(map[string]any); ok {
		sql = maps.Clone(held)
	}
	sql["dialects"] = []any{"sqlite", "postgres"}
	db.Outputs["sql"] = sql
	configs[database] = &db
	for _, service := range []string{database, api} {
		if _, err := Run(schemas[service], configs[service], Options{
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
		}); err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
	}

	apiDir := APIDir(outputRoot, api)
	if err := os.MkdirAll(filepath.Join(apiDir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	ddl, err := os.ReadFile(filepath.Join(SQLDir(outputRoot, database), SQLiteSubdir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "testdata", "sqlite.sql"), ddl, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "reveal_sqlite_test.go"), []byte(goAccessSQLiteTest), 0o644); err != nil {
		t.Fatal(err)
	}
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	var out []byte
	for _, args := range [][]string{
		{"mod", "tidy"},
		{"vet", "./..."},
		{"test", "-count=1", "-v", "-run", "^TestRevealOnSQLite$", "./..."},
	} {
		cmd := exec.Command("go", args...)
		cmd.Dir = apiDir
		cmd.Env = append(cmd.Environ(), env...)
		out, err = cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s in the generated API module: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	t.Logf("generated API tests:\n%s", out)
	if !strings.Contains(string(out), "--- PASS: TestRevealOnSQLite ") {
		t.Errorf("the generated module's reveal on SQLite did not pass:\n%s", out)
	}
}

// goAccessSQLiteTest runs in the generated module of fixture-access-go-api
// over a SQLite file of fixture-access-go-db: goAccessTest's reveal, its
// callers named as there.
const goAccessSQLiteTest = `package fixtureaccessgoapi_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"go.uber.org/zap"
	_ "modernc.org/sqlite"

	api "example.com/schemas/api/fixture-access-go-api"
	orm "example.com/schemas/orm/fixture-access-go-db"
	dbtypes "example.com/schemas/types/go/fixture-access-go-db"
)

const (
	ownerID = "00000000-0000-4000-8000-0000000000a1"
	adminID = "00000000-0000-4000-8000-0000000000a5"
)

// sqliteCallers is the test's authenticator: the caller the Authorization
// header names as <subject>:<permissions>, holding its permissions.
func sqliteCallers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := session.BearerToken(r.Header)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		who, held, _ := strings.Cut(token, ":")
		ctx := session.ContextWithCaller(r.Context(), session.Caller{Subject: who, Kind: access.KindUser})
		ctx = session.ContextWithRoles(ctx, []session.Role{{Name: "test", Permissions: strings.Split(held, ",")}})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// terms is what a GET of the contract at path answers of its terms, as
// caller.
func terms(t *testing.T, base, path, caller string) any {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, base+"/api"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+caller)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	var body struct {
		Data map[string]any ` + "`json:\"data\"`" + `
	}
	if response.StatusCode != http.StatusOK || json.Unmarshal(raw, &body) != nil {
		t.Fatalf("GET %s as %s: %d %s", path, caller, response.StatusCode, raw)
	}
	return body.Data["terms"]
}

func TestRevealOnSQLite(t *testing.T) {
	ctx := context.Background()
	raw, err := sql.Open("sqlite", orm.SQLiteDSN(filepath.Join(t.TempDir(), "access.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	ddl, err := os.ReadFile("testdata/sqlite.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
		t.Fatalf("the SQLite DDL: %v", err)
	}
	key := "BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc="
	db, err := orm.OpenSQLite(ctx, raw, orm.WithFieldKeys(key))
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.Use(session.GrantAuthenticator(db, sqliteCallers, nil))
	if err := api.RegisterRoutes(router, api.Config{DB: db, Logger: zap.NewNop()}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	system := orm.AsSystem(ctx)
	contract, err := db.GetContractRepository().CreateOne(system, &dbtypes.Contract{Name: "A", Status: "open", Terms: "Pay on the first"})
	if err != nil {
		t.Fatal(err)
	}
	var sealed string
	if err := raw.QueryRowContext(ctx, ` + "`SELECT terms FROM contract WHERE id = ?1`" + `, contract.Id.ToUUID().String()).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sealed, "Pay on the first") {
		t.Errorf("the file holds the terms in the clear: %s", sealed)
	}
	reveals := func() []*dbtypes.AccessEntry {
		t.Helper()
		rows, _, err := db.GetAccessEntryRepository().FindMany(system, nil, &orm.AccessEntryFindOptions{Fields: orm.AccessEntryFields{}.All(), Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		var out []*dbtypes.AccessEntry
		for _, row := range rows {
			if row.Kind == access.LogReveal {
				out = append(out, row)
			}
		}
		return out
	}

	path := "/contracts/" + contract.Id.String()
	if masked := terms(t, server.URL, path, ownerID+":contracts.read"); masked != "[secret]" {
		t.Errorf("a read without the permission: %v", masked)
	}
	if got := len(reveals()); got != 0 {
		t.Errorf("the reveals before: %d, want 0", got)
	}
	if opened := terms(t, server.URL, path, adminID+":contracts.read,contracts.reveal"); opened != "Pay on the first" {
		t.Errorf("a read with the permission: %v", opened)
	}
	after := reveals()
	if len(after) != 1 {
		t.Fatalf("the reveals after: %d, want 1", len(after))
	}
	r := after[0]
	if r.Principal != adminID || r.PrincipalKind != "user" || r.Operation != "getContract" || r.TargetType != "Contract" || r.TargetId != contract.Id.String() || r.Field != "terms" {
		t.Errorf("the reveal: %+v", r)
	}
}
`
