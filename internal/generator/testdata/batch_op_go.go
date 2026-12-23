// Batches (#819) and exports (#820) end to end, run in the generated module
// of fixture-batch-op-api by TestGoBatchOpEndToEnd: the cases of
// batch_op_runtime.test.ts, over the generated Go routes. BATCH_OP_DIALECT is
// the dialect create.sql is of.
package fixturebatchopapi_test

import (
	"bufio"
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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	googleuuid "github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/parable-work/superschematic/runtime/http/go/idempotency"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"go.uber.org/zap"
	_ "modernc.org/sqlite"

	api "example.com/schemas/api/fixture-batch-op-api"
	orm "example.com/schemas/orm/fixture-batch-op-db"
)

type object = map[string]any

func uuid(n int) string {
	id, err := orm.ParseUserID(fmt.Sprintf("00000000-0000-4000-8000-%012x", n))
	if err != nil {
		panic(err)
	}
	return id.String()
}

var (
	ownerID, guestID = uuid(0xa1), uuid(0xa2)
	owner            = ownerID + ":tasks.read,tasks.write"
	guest            = guestID + ":tasks.read,tasks.write"
	// nowhere is a key no row holds.
	nowhere = uuid(0xff)

	// What a task everyone edits, one everyone reads and only its owner
	// edits, and one only its owner reads are shared with.
	shared   = object{"audience": "everyone", "audienceEveryone": "edit"}
	readOnly = object{"audience": "everyone", "audienceEveryone": "read"}
	unshared = object{"audience": "named", "audienceNamed": []string{}}
)

// openDatabase is the ORM and a handle beside it over create.sql: on
// Postgres in a schema of its own, on SQLite in a file.
func openDatabase(t *testing.T) (orm.DatabaseInterface, *sql.DB, idempotency.Dialect) {
	t.Helper()
	ctx := context.Background()
	ddl, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("BATCH_OP_DIALECT") == "sqlite" {
		raw, err := sql.Open("sqlite", orm.SQLiteDSN(filepath.Join(t.TempDir(), "batch.sqlite")))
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
		return db, raw, idempotency.SQLite
	}
	target := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	admin, err := pgxpool.New(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("batch_op_go_%d", time.Now().UnixNano())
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
	raw := stdlib.OpenDB(*cfg.ConnConfig)
	t.Cleanup(func() { _ = raw.Close() })
	return db, raw, idempotency.Postgres
}

// changed are the permissions a subject holds now, whatever its token names,
// and nil once the subject is signed out.
var changed sync.Map

// callers reads a request's caller from its Authorization header, a user as
// <subject>:<permissions>.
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
		if now, ok := changed.Load(who); ok {
			if permissions = now.([]string); permissions == nil {
				next.ServeHTTP(w, r)
				return
			}
		}
		ctx := session.ContextWithCaller(r.Context(), session.Caller{Subject: who, Kind: access.KindUser})
		ctx = session.ContextWithRoles(ctx, []session.Role{{Name: "test", Permissions: permissions}})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

type server struct{ base string }

type answer struct {
	status int
	body   object
	header http.Header
}

func (s server) send(t *testing.T, ctx context.Context, method, path, as string, body any, key string) *http.Response {
	t.Helper()
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		payload = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, s.base+"/api/"+path, payload)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	request.Header.Set("Authorization", "Bearer "+as)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func (s server) keyed(t *testing.T, method, path, as string, body any, key string) answer {
	t.Helper()
	response := s.send(t, context.Background(), method, path, as, body, key)
	defer response.Body.Close()
	out := answer{status: response.StatusCode, header: response.Header}
	raw, _ := io.ReadAll(response.Body)
	if err := json.Unmarshal(raw, &out.body); err != nil {
		t.Fatalf("%s %s: %d %s", method, path, out.status, raw)
	}
	return out
}

func (s server) call(t *testing.T, method, path, as string, body any) answer {
	t.Helper()
	return s.keyed(t, method, path, as, body, "")
}

// ok is the data of a call that succeeds.
func (s server) ok(t *testing.T, method, path, as string, body any) object {
	t.Helper()
	got := s.call(t, method, path, as, body)
	data, _ := got.body["data"].(map[string]any)
	if got.status != http.StatusOK {
		t.Fatalf("%s %s: %d %v, want a 200", method, path, got.status, got.body)
	}
	return data
}

func (s server) board(t *testing.T) string {
	t.Helper()
	return id(s.ok(t, "POST", "boards", owner, object{"name": "Board"}))
}

// task is a task of board, shared as sharing says, or with its owner alone.
func (s server) task(t *testing.T, board, title string, sharing object) string {
	t.Helper()
	body := object{"title": title}
	for name, value := range sharing {
		body[name] = value
	}
	return id(s.ok(t, "POST", "boards/"+board+"/tasks", owner, body))
}

func (s server) field(t *testing.T, name string, tasks ...string) []any {
	t.Helper()
	var values []any
	for _, task := range tasks {
		values = append(values, s.ok(t, "GET", "tasks/"+task, owner, nil)[name])
	}
	return values
}

func id(row object) string { return row["id"].(string) }

// said is what a problem says of the row, without its request.
func said(problem object) object {
	out := object{}
	for name, value := range problem {
		if name != "type" && name != "requestId" && name != "instance" {
			out[name] = value
		}
	}
	return out
}

func equal(t *testing.T, what string, got, want any) {
	t.Helper()
	g, _ := json.Marshal(got)
	w, _ := json.Marshal(want)
	var a, b any
	_ = json.Unmarshal(g, &a)
	_ = json.Unmarshal(w, &b)
	if !reflect.DeepEqual(a, b) {
		t.Errorf("%s:\n got %s\nwant %s", what, g, w)
	}
}

func resultsOf(data object) []object {
	var out []object
	for _, row := range data["results"].([]any) {
		out = append(out, row.(object))
	}
	return out
}

func oks(data object) []bool {
	var out []bool
	for _, row := range resultsOf(data) {
		out = append(out, row["ok"].(bool))
	}
	return out
}

func batchOf(a answer) any {
	details, _ := a.body["details"].(object)
	return details["batch"]
}

// lines are an export's.
func lines(t *testing.T, body io.Reader) []object {
	t.Helper()
	var out []object
	scanner := bufio.NewScanner(body)
	scanner.Buffer(nil, 1<<22)
	for scanner.Scan() {
		var line object
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			t.Fatalf("a line of the export: %v: %s", err, scanner.Text())
		}
		out = append(out, line)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func titles(rows []object) []string {
	var out []string
	for _, row := range rows {
		out = append(out, row["title"].(string))
	}
	return out
}

const batchUpdate = "tasks/batch-update-task"

func TestBatchOp(t *testing.T) {
	db, raw, dialect := openDatabase(t)
	// serve is a server whose callers the API's own AuthMiddleware reads, or,
	// with none, a middleware in front of its routes.
	serve := func(auth func(http.Handler) http.Handler) server {
		router := chi.NewRouter()
		if auth == nil {
			router.Use(callers)
		}
		if err := api.RegisterRoutes(router, api.Config{DB: db, Logger: zap.NewNop(), AuthMiddleware: auth, IdempotencyStore: idempotency.NewSQLStore(raw, dialect, api.IdempotencyTable)}); err != nil {
			t.Fatal(err)
		}
		listening := httptest.NewServer(router)
		t.Cleanup(listening.Close)
		return server{base: listening.URL}
	}
	s := serve(callers)

	t.Run("a batch writes each row, and answers each in the order asked", func(t *testing.T) {
		board := s.board(t)
		a, b, c := s.task(t, board, "a", nil), s.task(t, board, "b", nil), s.task(t, board, "c", nil)
		rows := resultsOf(s.ok(t, "POST", batchUpdate, owner, object{"ids": []string{c, a, b}, "input": object{"note": "all"}}))
		var got []any
		for _, row := range rows {
			value := row["value"].(object)
			got = append(got, []any{row["id"], row["ok"], value["title"], value["note"], row["problem"]})
		}
		equal(t, "results", got, []any{[]any{c, true, "c", "all", nil}, []any{a, true, "a", "all", nil}, []any{b, true, "b", "all", nil}})
	})

	t.Run("a row the caller may not edit rolls an aborting batch back, and is named", func(t *testing.T) {
		board := s.board(t)
		a, b, c := s.task(t, board, "a", shared), s.task(t, board, "b", readOnly), s.task(t, board, "c", shared)
		alone := s.call(t, "PATCH", "tasks/"+b, guest, object{"title": "x"})
		equal(t, "alone", alone.status, 403)
		got := s.call(t, "POST", batchUpdate, guest, object{"ids": []string{a, b, c}, "input": object{"title": "x"}})
		want := said(alone.body)
		want["details"].(object)["batch"] = object{"id": b, "index": 1}
		equal(t, "the problem", []any{got.status, said(got.body)}, []any{403, want})
		equal(t, "the type", got.header.Get("Content-Type"), alone.header.Get("Content-Type"))
		equal(t, "titles", s.field(t, "title", a, b, c), []any{"a", "b", "c"})
	})

	t.Run("a batch that continues writes the rows it may, and says why not the others", func(t *testing.T) {
		board := s.board(t)
		hidden := s.task(t, board, "hidden", unshared)
		a, b, c := s.task(t, board, "a", shared), s.task(t, board, "b", readOnly), s.task(t, board, "c", shared)
		alone := func(task string) object {
			return said(s.call(t, "PATCH", "tasks/"+task, guest, object{"title": "x"}).body)
		}
		data := s.ok(t, "POST", batchUpdate, guest, object{"ids": []string{a, b, hidden, c}, "input": object{"title": "x"}, "onError": "continue"})
		equal(t, "ok", oks(data), []bool{true, false, false, true})
		rows := resultsOf(data)
		// The problem of each is what its own request answers, and a row the
		// caller may not see is no row.
		equal(t, "b", rows[1]["problem"], alone(b))
		equal(t, "hidden", rows[2]["problem"], alone(hidden))
		equal(t, "nowhere", rows[2]["problem"], alone(nowhere))
		if _, ok := rows[1]["value"]; ok {
			t.Error("a refused row has a value")
		}
		equal(t, "titles", s.field(t, "title", a, b, hidden, c), []any{"x", "b", "hidden", "x"})
	})

	t.Run("a batch keeps the operation's permission, its by, and the parents its path names", func(t *testing.T) {
		board, other := s.board(t), s.board(t)
		a, elsewhere := s.task(t, board, "a", shared), s.task(t, other, "elsewhere", shared)
		one := object{"ids": []string{a}, "input": object{"title": "mine"}}
		equal(t, "no permission", s.call(t, "POST", batchUpdate, ownerID+":tasks.read", one).status, 403)
		equal(t, "not the caller's", s.call(t, "POST", "mine/tasks/batch-update-own-task", guest, one).status, 404)
		s.ok(t, "POST", "mine/tasks/batch-update-own-task", owner, one)
		equal(t, "title", s.field(t, "title", a), []any{"mine"})
		both := object{"ids": []string{a, elsewhere}}
		refused := s.call(t, "POST", "boards/"+board+"/tasks/batch-delete-task", owner, both)
		equal(t, "refused", []any{refused.status, batchOf(refused)}, []any{404, object{"id": elsewhere, "index": 1}})
		both["onError"] = "continue"
		equal(t, "ok", oks(s.ok(t, "POST", "boards/"+board+"/tasks/batch-delete-task", owner, both)), []bool{true, false})
		equal(t, "deleted", s.call(t, "GET", "tasks/"+a, owner, nil).status, 404)
		equal(t, "elsewhere", s.field(t, "title", elsewhere), []any{"elsewhere"})
	})

	t.Run("a batch of a behavior's operation runs the behaviors' core for each row", func(t *testing.T) {
		board := s.board(t)
		a, b, c := s.task(t, board, "a", nil), s.task(t, board, "b", nil), s.task(t, board, "c", nil)
		s.ok(t, "POST", "task/"+b+"/status/transition", owner, object{"to": "done"})
		alone := s.call(t, "POST", "task/"+b+"/status/transition", owner, object{"to": "dropped"})
		body := object{"ids": []string{a, b, c}, "input": object{"to": "dropped"}}
		refused := s.call(t, "POST", "task/status/batch-transition", owner, body)
		equal(t, "refused", []any{refused.status, refused.body["code"], refused.body["detail"], batchOf(refused)},
			[]any{alone.status, alone.body["code"], alone.body["detail"], object{"id": b, "index": 1}})
		equal(t, "statuses", s.field(t, "status", a, b, c), []any{"open", "done", "open"})
		body["onError"] = "continue"
		data := s.ok(t, "POST", "task/status/batch-transition", owner, body)
		equal(t, "ok", oks(data), []bool{true, false, true})
		equal(t, "b", resultsOf(data)[1]["problem"], said(alone.body))
		equal(t, "statuses", s.field(t, "status", a, b, c), []any{"dropped", "done", "dropped"})
	})

	t.Run("each row written leaves its own event, and a row rolled back leaves none", func(t *testing.T) {
		var remarks []string
		for _, body := range []string{"a", "b", "c"} {
			remarks = append(remarks, id(s.ok(t, "POST", "remarks", owner, object{"body": body})))
		}
		events := func() []string {
			rows, err := raw.Query("SELECT row_key FROM remark_event_queue")
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var keys []string
			for rows.Next() {
				var key string
				if err := rows.Scan(&key); err != nil {
					t.Fatal(err)
				}
				parsed, err := orm.ParseUserID(key)
				if err != nil {
					t.Fatal(err)
				}
				keys = append(keys, parsed.String())
			}
			slices.Sort(keys)
			return keys
		}
		s.ok(t, "POST", "remark/"+remarks[1]+"/moderation/report", guest, object{"reason": "spam"})
		equal(t, "events", events(), []string{remarks[1]})
		// b is reported already: the batch is refused, and a's event with it.
		body := object{"ids": remarks, "input": object{"reason": "spam"}}
		refused := s.call(t, "POST", "remark/moderation/batch-report", guest, body)
		equal(t, "refused", []any{refused.status, refused.body["code"]}, []any{409, "vetoed"})
		equal(t, "events", events(), []string{remarks[1]})
		body["onError"] = "continue"
		equal(t, "ok", oks(s.ok(t, "POST", "remark/moderation/batch-report", guest, body)), []bool{true, false, true})
		slices.Sort(remarks)
		equal(t, "events", events(), remarks)
	})

	t.Run("a batch refuses an id twice, none, and more than its limit", func(t *testing.T) {
		a := s.task(t, s.board(t), "a", nil)
		batch := func(ids ...string) answer {
			return s.call(t, "POST", batchUpdate, owner, object{"ids": ids, "input": object{"title": "x"}})
		}
		twice := batch(a, nowhere, a, a)
		again := []any{object{"validator": "unique", "message": "names the row ids[0] names"}}
		equal(t, "twice", []any{twice.status, twice.body["errors"]}, []any{400, object{"ids[2]": again, "ids[3]": again}})
		for name, got := range map[string]answer{
			"none":         s.call(t, "POST", batchUpdate, owner, object{"ids": []string{}, "input": object{"title": "x"}}),
			"too many":     batch(uuid(1), uuid(2), uuid(3), uuid(4), uuid(5)),
			"no id":        batch("no uuid"),
			"no input":     s.call(t, "POST", batchUpdate, owner, object{"ids": []string{a}}),
			"a bad input":  s.call(t, "POST", batchUpdate, owner, object{"ids": []string{a}, "input": object{"title": ""}}),
			"a bad policy": s.call(t, "POST", batchUpdate, owner, object{"ids": []string{a}, "input": object{"title": "x"}, "onError": "skip"}),
		} {
			equal(t, name, got.status, 400)
		}
		equal(t, "title", s.field(t, "title", a), []any{"a"})
	})

	t.Run("two ids are one row's as the key's type compares them", func(t *testing.T) {
		update := func(path string, input object, ids ...string) answer {
			return s.call(t, "POST", path, owner, object{"ids": ids, "input": input, "onError": "continue"})
		}
		named := func(got answer) []any {
			var out []any
			data, _ := got.body["data"].(object)
			for _, row := range resultsOf(data) {
				out = append(out, []any{row["id"], row["ok"]})
			}
			return out
		}
		// Text that would be one number in base62 is as many keys.
		slugs := []string{"a1", "0a1", "07", "007"}
		// By SQL: the Go ORM's insert on Postgres leaves out a key it takes
		// for one the database makes.
		if _, err := raw.Exec("INSERT INTO label (code, title) VALUES ('a1', 'a'), ('0a1', 'b'), ('07', 'c'), ('007', 'd')"); err != nil {
			t.Fatal(err)
		}
		equal(t, "slugs", named(update("labels/batch-update-label", object{"title": "x"}, slugs...)),
			[]any{[]any{"a1", true}, []any{"0a1", true}, []any{"07", true}, []any{"007", true}})
		again := update("labels/batch-update-label", object{"title": "x"}, "a1", "0a1", "a1")
		equal(t, "a slug again", []any{again.status, again.body["errors"]}, []any{400, object{"ids[2]": []any{object{"validator": "unique", "message": "names the row ids[0] names"}}}})

		task := s.task(t, s.board(t), "a", nil)
		parsed, err := orm.ParseUserID(task)
		if err != nil {
			t.Fatal(err)
		}
		hyphenated := googleuuid.UUID(parsed).String()
		spelled := []string{task, hyphenated, strings.ToUpper(hyphenated)}
		twice := update(batchUpdate, object{"note": "x"}, spelled...)
		first := []any{object{"validator": "unique", "message": "names the row ids[0] names"}}
		equal(t, "a UUID again", []any{twice.status, twice.body["errors"]}, []any{400, object{"ids[1]": first, "ids[2]": first}})
		// The answer names each row as every answer does, in base62.
		for _, spelling := range spelled {
			equal(t, spelling, named(update(batchUpdate, object{"note": spelling}, spelling, nowhere)), []any{[]any{task, true}, []any{nowhere, false}})
		}
		refused := s.call(t, "POST", batchUpdate, guest, object{"ids": []string{spelled[2]}, "input": object{"note": "x"}})
		equal(t, "the row refused", batchOf(refused), object{"id": task, "index": 0})
	})

	t.Run("one Idempotency-Key covers a batch", func(t *testing.T) {
		board := s.board(t)
		a, b := s.task(t, board, "a", nil), s.task(t, board, "b", nil)
		body := object{"ids": []string{a, b}, "input": object{"title": "once"}}
		first := s.keyed(t, "POST", batchUpdate, owner, body, "batch-1")
		equal(t, "first", first.status, 200)
		s.ok(t, "PATCH", "tasks/"+a, owner, object{"title": "since"})
		again := s.keyed(t, "POST", batchUpdate, owner, body, "batch-1")
		equal(t, "again", []any{again.header.Get("Idempotent-Replay"), again.body["data"]}, []any{"true", first.body["data"]})
		equal(t, "title", s.field(t, "title", a), []any{"since"})
		body["ids"] = []string{a}
		equal(t, "another batch", s.keyed(t, "POST", batchUpdate, owner, body, "batch-1").status, 422)
	})

	t.Run("a batch is a tool where its operation is one, and an export is none", func(t *testing.T) {
		mcp := func(method string, params object) object {
			t.Helper()
			encoded, err := json.Marshal(object{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
			if err != nil {
				t.Fatal(err)
			}
			request, err := http.NewRequest("POST", s.base+"/api/mcp", bytes.NewReader(encoded))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Accept", "application/json, text/event-stream")
			request.Header.Set("Authorization", "Bearer "+owner)
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			raw, _ := io.ReadAll(response.Body)
			var message struct{ Result object }
			if err := json.Unmarshal(raw[max(bytes.IndexByte(raw, '{'), 0):], &message); err != nil || message.Result == nil {
				t.Fatalf("%s: %d %s", method, response.StatusCode, raw)
			}
			return message.Result
		}
		listed := map[string]bool{}
		for _, tool := range mcp("tools/list", object{})["tools"].([]any) {
			name := tool.(object)["name"].(string)
			listed[name] = true
			if strings.Contains(name, "export") {
				t.Errorf("the tool %s is an export's", name)
			}
		}
		for _, name := range []string{"update_task", "batch_update_task", "batch_delete_task", "batch_task_status_transition"} {
			if !listed[name] {
				t.Errorf("%s is no tool: %v", name, listed)
			}
		}
		board := s.board(t)
		a, b := s.task(t, board, "a", nil), s.task(t, board, "b", nil)
		called := mcp("tools/call", object{"name": "batch_update_task", "arguments": object{
			"ids": []string{a, nowhere, b}, "input": object{"title": "by tool"}, "onError": "continue",
		}})
		content, ok := called["structuredContent"].(object)
		if !ok {
			t.Fatalf("batch_update_task answered %v", called)
		}
		equal(t, "ok", oks(content), []bool{true, false, true})
		equal(t, "titles", s.field(t, "title", a, b), []any{"by tool", "by tool"})
	})

	t.Run("batches over the same rows in opposite orders end, and none is half done", func(t *testing.T) {
		board := s.board(t)
		var ids []string
		for _, title := range []string{"a", "b", "c", "d"} {
			ids = append(ids, s.task(t, board, title, nil))
		}
		back := slices.Clone(ids)
		slices.Reverse(back)
		for round := range 3 {
			statuses := make(chan int, 2)
			for n, order := range [][]string{ids, back} {
				go func() {
					statuses <- s.call(t, "POST", batchUpdate, owner, object{"ids": order, "input": object{"title": fmt.Sprintf("%d.%d", round, n)}}).status
				}()
			}
			// A row another batch wrote since this one read it is 409, as it
			// is to a request for that row alone.
			got := []int{<-statuses, <-statuses}
			if !slices.Contains(got, 200) || slices.ContainsFunc(got, func(status int) bool { return status != 200 && status != 409 }) {
				t.Errorf("round %d answered %v", round, got)
			}
			if now := s.field(t, "title", ids...); now[0] != now[1] || now[0] != now[2] || now[0] != now[3] {
				t.Errorf("round %d left %v", round, now)
			}
		}
	})

	if dialect == idempotency.Postgres {
		t.Run("a batch the database ends to break a deadlock runs again, and is written", func(t *testing.T) {
			board := s.board(t)
			a, b := s.task(t, board, "lock a", nil), s.task(t, board, "lock b", nil)
			tx, err := raw.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			hold := func(title string) {
				t.Helper()
				if _, err := tx.Exec("UPDATE task SET note = 'held' WHERE title = $1", title); err != nil {
					t.Fatal(err)
				}
			}
			hold("lock b")
			got := make(chan answer, 1)
			go func() {
				got <- s.call(t, "POST", batchUpdate, owner, object{"ids": []string{a, b}, "input": object{"title": "x"}})
			}()
			time.Sleep(300 * time.Millisecond)
			// Waits for the batch's lock on a, while the batch waits for b's.
			hold("lock a")
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if batch := <-got; batch.status != 200 {
				t.Fatalf("the batch answered %d %v", batch.status, batch.body)
			}
			equal(t, "titles", s.field(t, "title", a, b), []any{"x", "x"})
			equal(t, "notes", s.field(t, "note", a, b), []any{"held", "held"})
		})
	}

	export := func(t *testing.T, ctx context.Context, board, query, as string) *http.Response {
		t.Helper()
		response := s.send(t, ctx, "GET", "boards/"+board+"/tasks/export-tasks"+query, as, nil, "")
		t.Cleanup(func() { _ = response.Body.Close() })
		return response
	}

	t.Run("an export streams the rows its caller reads, filtered and in order, and says it is whole", func(t *testing.T) {
		board := s.board(t)
		for _, task := range []struct {
			title   string
			sharing object
		}{{"g", shared}, {"b", readOnly}, {"e", unshared}, {"a", shared}, {"f", object{"audience": "named", "audienceNamed": []string{guestID}}}, {"c", shared}, {"d", shared}, {"z", shared}} {
			s.task(t, board, task.title, task.sharing)
		}
		response := export(t, context.Background(), board, "?sort=-title&filter[title][ne]=z", guest)
		equal(t, "answer", []any{response.StatusCode, response.Header.Get("Content-Type")}, []any{200, "application/x-ndjson"})
		rows := lines(t, response.Body)
		equal(t, "the last line", rows[len(rows)-1], object{"$end": object{"rows": 6}})
		equal(t, "titles", titles(rows[:len(rows)-1]), []string{"g", "f", "d", "c", "b", "a"})
		// A line is the list's row.
		equal(t, "a row", rows[0], s.ok(t, "GET", "boards/"+board+"/tasks?sort=-title&filter[title]=g", guest, nil)["items"].([]any)[0])
		equal(t, "no rows", lines(t, export(t, context.Background(), s.board(t), "", guest).Body), []object{{"$end": object{"rows": 0}}})
	})

	t.Run("an export refused before its first row answers the list's problem", func(t *testing.T) {
		path := "boards/" + s.board(t) + "/tasks/export-tasks"
		equal(t, "no permission", s.call(t, "GET", path, guestID, nil).status, 403)
		equal(t, "a sort", s.call(t, "GET", path+"?sort=note", owner, nil).status, 400)
		equal(t, "a filter", s.call(t, "GET", path+"?filter[note]=x", owner, nil).status, 400)
	})

	// The rows below are longer than what the kernel holds for a client that
	// does not read, so the server waits for it.
	long := strings.Repeat("n", 1<<20)

	t.Run("a row written behind the cursor is not sent, one written before it is, and none is sent twice", func(t *testing.T) {
		board := s.board(t)
		var ids []string
		for n := range 24 {
			ids = append(ids, s.task(t, board, fmt.Sprintf("m%02d", n), nil))
		}
		for chunk := range slices.Chunk(ids, 4) {
			s.ok(t, "POST", batchUpdate, owner, object{"ids": chunk, "input": object{"note": long}})
		}
		response := export(t, context.Background(), board, "?sort=title", owner)
		body := bufio.NewReaderSize(response.Body, 1<<16)
		first, err := body.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		s.task(t, board, "a", nil)
		s.task(t, board, "z", nil)
		var got []string
		end := object{}
		for line, err := first, error(nil); ; line, err = body.ReadBytes('\n') {
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			var row object
			if err := json.Unmarshal(line, &row); err != nil {
				t.Fatal(err)
			}
			if title, ok := row["title"].(string); ok {
				got = append(got, title)
			} else {
				end = row
			}
		}
		equal(t, "the last line", end, object{"$end": object{"rows": 25}})
		if !slices.IsSorted(got) || got[0] != "m00" || got[24] != "z" || len(slices.Compact(got)) != 25 {
			t.Errorf("the rows are %v", got)
		}

		t.Run("an export that fails under way ends with its problem, and never looks whole", func(t *testing.T) {
			response := export(t, context.Background(), board, "?sort=-title", owner)
			body := bufio.NewReaderSize(response.Body, 1<<16)
			if _, err := body.ReadBytes('\n'); err != nil {
				t.Fatal(err)
			}
			if _, err := raw.Exec("ALTER TABLE task RENAME TO task_away"); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if _, err := raw.Exec("ALTER TABLE task_away RENAME TO task"); err != nil {
					t.Fatal(err)
				}
			}()
			rest, err := io.ReadAll(body)
			if err != nil {
				t.Fatal(err)
			}
			all := strings.Split(strings.TrimSpace(string(rest)), "\n")
			last := all[len(all)-1]
			var line struct {
				Error object `json:"$error"`
			}
			if err := json.Unmarshal([]byte(last), &line); err != nil || line.Error["status"] != 500.0 || strings.Contains(last, "relation") {
				t.Errorf("the last line is %.200s (%v)", last, err)
			}
			if strings.Contains(string(rest), "$end") {
				t.Error("an export that failed says it is whole")
			}
		})

		t.Run("an export whose caller may no longer read ends with the refusal", func(t *testing.T) {
			for name, permissions := range map[string][]string{"no permission": {"tasks.write"}, "signed out": nil} {
				response := export(t, context.Background(), board, "?sort=title", owner)
				body := bufio.NewReaderSize(response.Body, 1<<16)
				if _, err := body.ReadBytes('\n'); err != nil {
					t.Fatal(err)
				}
				changed.Store(ownerID, permissions)
				rest := lines(t, body)
				refused := s.call(t, "GET", "boards/"+board+"/tasks", owner, nil)
				changed.Delete(ownerID)
				last, _ := rest[len(rest)-1]["$error"].(object)
				if refused.status != 401 && refused.status != 403 || len(rest) > 20 {
					t.Errorf("%s: the list answers %d, and the export sent %d lines", name, refused.status, len(rest))
				}
				equal(t, name, said(last), said(refused.body))
			}
			// The API cannot run a middleware in front of its routes again.
			front := serve(nil).send(t, context.Background(), "GET", "boards/"+board+"/tasks/export-tasks?sort=title", owner, nil, "")
			defer front.Body.Close()
			whole := lines(t, front.Body)
			equal(t, "a caller of a middleware in front", whole[len(whole)-1], object{"$end": object{"rows": 26}})
		})

		if pool, ok := db.(interface{ Stats() *pgxpool.Stat }); ok {
			t.Run("an export reads as its client takes, and stops when the client goes", func(t *testing.T) {
				ctx, leave := context.WithCancel(context.Background())
				defer leave()
				before := pool.Stats().AcquireCount()
				response := export(t, ctx, board, "?sort=title", owner)
				if _, err := bufio.NewReaderSize(response.Body, 1<<16).ReadBytes('\n'); err != nil {
					t.Fatal(err)
				}
				// Eight pages and more hold the list: a server that did not
				// wait would have read them all by now.
				time.Sleep(500 * time.Millisecond)
				taken := pool.Stats().AcquireCount()
				if taken == before || taken-before > 7 {
					t.Errorf("the server took %d connections for a client that reads one row", taken-before)
				}
				leave()
				time.Sleep(300 * time.Millisecond)
				if now := pool.Stats(); now.AcquireCount() > taken+1 || now.AcquiredConns() != 0 {
					t.Errorf("after the client left: %d connections taken since, %d held", now.AcquireCount()-taken, now.AcquiredConns())
				}
			})
		}
	})
}
