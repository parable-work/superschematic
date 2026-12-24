// Restores and lists of deleted rows (#1360) end to end, run in the
// generated module of fixture-pt-routes-api by TestPtRoutesGoRestoreEndToEnd:
// the cases of testdata/scenario.json over the generated Go routes.
// PT_ROUTES_DIALECT is the dialect create.sql is of.
package fixtureptroutesapi_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"go.uber.org/zap"
	_ "modernc.org/sqlite"

	api "example.com/schemas/api/fixture-pt-routes-api"
	orm "example.com/schemas/orm/fixture-pt-routes-db"
)

type step struct {
	As      string            `json:"as"`
	Do      string            `json:"do"`
	Body    json.RawMessage   `json:"body"`
	Status  int               `json:"status"`
	Data    json.RawMessage   `json:"data"`
	Problem json.RawMessage   `json:"problem"`
	List    []string          `json:"list"`
	Lines   []string          `json:"lines"`
	Field   string            `json:"field"`
	Save    map[string]string `json:"save"`
	Wait    int               `json:"wait"`
}

func uuid(t *testing.T, hex string) string {
	t.Helper()
	n, err := strconv.ParseUint(hex, 16, 48)
	if err != nil {
		t.Fatal(err)
	}
	id, err := orm.ParseUserID(fmt.Sprintf("00000000-0000-4000-8000-%012x", n))
	if err != nil {
		t.Fatal(err)
	}
	return id.String()
}

// openDatabase is the ORM over create.sql: on Postgres in a schema of its
// own, on SQLite in a file.
func openDatabase(t *testing.T) orm.DatabaseInterface {
	t.Helper()
	ctx := context.Background()
	ddl, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("PT_ROUTES_DIALECT") == "sqlite" {
		raw, err := sql.Open("sqlite", orm.SQLiteDSN(filepath.Join(t.TempDir(), "restores.sqlite")))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = raw.Close() })
		if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
			t.Fatalf("the SQLite DDL: %v", err)
		}
		db, err := orm.OpenSQLite(ctx, raw)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	target := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	admin, err := pgxpool.New(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("pt_routes_go_%d", time.Now().UnixNano())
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

// callers reads a request's caller from its Authorization header, a user as
// <subject>:<permissions>.
func callers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, _ := session.BearerToken(r.Header)
		who, held, _ := strings.Cut(token, ":")
		var permissions []string
		if held != "" {
			permissions = strings.Split(held, ",")
		}
		ctx := session.ContextWithCaller(r.Context(), session.Caller{Subject: who, Kind: access.KindUser})
		ctx = session.ContextWithRoles(ctx, []session.Role{{Name: "test", Permissions: permissions}})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// holds reports where got does not hold all want says: an object's members,
// a list whole.
func holds(t *testing.T, at string, got, want any) {
	t.Helper()
	switch want := want.(type) {
	case []any:
		items, _ := got.([]any)
		if len(items) != len(want) {
			t.Errorf("%s: %v, want %v", at, got, want)
			return
		}
		for i := range want {
			holds(t, fmt.Sprintf("%s[%d]", at, i), items[i], want[i])
		}
	case map[string]any:
		members, _ := got.(map[string]any)
		for name, value := range want {
			holds(t, at+"."+name, members[name], value)
		}
	default:
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v, want %v", at, got, want)
		}
	}
}

func decoded(t *testing.T, text string) any {
	t.Helper()
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	return value
}

func TestRestores(t *testing.T) {
	raw, err := os.ReadFile("testdata/scenario.json")
	if err != nil {
		t.Fatal(err)
	}
	var scenario struct {
		Callers map[string][2]string `json:"callers"`
		Cases   []struct {
			Name  string `json:"name"`
			Steps []step `json:"steps"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &scenario); err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.Use(callers)
	if err := api.RegisterRoutes(router, api.Config{DB: openDatabase(t), Logger: zap.NewNop()}); err != nil {
		t.Fatal(err)
	}
	listening := httptest.NewServer(router)
	t.Cleanup(listening.Close)

	variable := regexp.MustCompile(`\$[A-Za-z0-9]+`)
	for _, c := range scenario.Cases {
		t.Run(c.Name, func(t *testing.T) {
			saved := map[string]string{"nowhere": uuid(t, "ff")}
			for who, caller := range scenario.Callers {
				saved[who+"Id"] = uuid(t, caller[0])
			}
			filled := func(text string) string {
				return variable.ReplaceAllStringFunc(text, func(name string) string {
					if value, held := saved[name[1:]]; held {
						return value
					}
					return name
				})
			}
			for _, s := range c.Steps {
				at := s.As + ": " + s.Do
				method, path, _ := strings.Cut(filled(s.Do), " ")
				var body io.Reader
				if s.Body != nil {
					body = bytes.NewReader([]byte(filled(string(s.Body))))
				}
				request, err := http.NewRequest(method, listening.URL+"/api/"+path, body)
				if err != nil {
					t.Fatal(err)
				}
				if s.Body != nil {
					request.Header.Set("Content-Type", "application/json")
				}
				caller := scenario.Callers[s.As]
				request.Header.Set("Authorization", "Bearer "+uuid(t, caller[0])+":"+caller[1])
				response, err := http.DefaultClient.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				answer, _ := io.ReadAll(response.Body)
				_ = response.Body.Close()
				want := s.Status
				if want == 0 {
					want = http.StatusOK
				}
				if response.StatusCode != want {
					t.Fatalf("%s: %d %s, want %d", at, response.StatusCode, answer, want)
				}
				field := s.Field
				if field == "" {
					field = "name"
				}
				names := func(rows []any) []string {
					out := []string{}
					for _, row := range rows {
						if name, held := row.(map[string]any)[field].(string); held {
							out = append(out, name)
						}
					}
					return out
				}
				if s.Lines != nil {
					var rows []any
					for _, line := range strings.Split(strings.TrimSpace(string(answer)), "\n") {
						rows = append(rows, decoded(t, line))
					}
					if got := names(rows); !reflect.DeepEqual(got, s.Lines) {
						t.Errorf("%s: %v, want %v", at, got, s.Lines)
					}
					continue
				}
				got, _ := decoded(t, string(answer)).(map[string]any)
				data, _ := got["data"].(map[string]any)
				if s.Data != nil {
					holds(t, at, got["data"], decoded(t, filled(string(s.Data))))
				}
				if s.Problem != nil {
					holds(t, at, got, decoded(t, string(s.Problem)))
				}
				if s.List != nil {
					items, _ := data["items"].([]any)
					if got := names(items); !reflect.DeepEqual(got, s.List) {
						t.Errorf("%s: %v, want %v", at, got, s.List)
					}
				}
				for name, member := range s.Save {
					value, held := data[member].(string)
					if !held {
						t.Fatalf("%s: %s holds no %s", at, answer, member)
					}
					saved[name] = value
				}
				time.Sleep(time.Duration(s.Wait) * time.Millisecond)
			}
			if !t.Failed() {
				fmt.Println("case: " + c.Name)
			}
		})
	}
}
