// The routes @moderationOperations generates (#931) end to end, run in the
// generated module of fixture-moderation-api by TestGoModerationEndToEnd: the
// cases of moderation_runtime.test.ts, over the generated Go routes.
// MODERATION_DIALECT is the dialect create.sql is of.
package fixturemoderationapi_test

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
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/parable-work/superschematic/runtime/http/go/moderation"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
	"go.uber.org/zap"
	_ "modernc.org/sqlite"

	api "example.com/schemas/api/fixture-moderation-api"
	orm "example.com/schemas/orm/fixture-moderation-db"
)

type object = map[string]any

func hyphenated(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012x", n) }

// wire is a UUID in base62, from either of its forms, and empty for a text
// that is none.
func wire(id string) string { return rowrefs.UUIDFromDB(rowrefs.UUIDToDB(id)) }

func uuid(n int) string { return wire(hyphenated(n)) }

var (
	reader    = uuid(0xb1)
	other     = uuid(0xb2)
	moderator = uuid(0xc1) + ":moderation.act,moderation.escalate"
	// nowhere is a key no row holds.
	nowhere = uuid(0xff)
)

// openDatabase is the ORM and a handle beside it over create.sql: on
// Postgres in a schema of its own, on SQLite in a file.
func openDatabase(t *testing.T) (orm.DatabaseInterface, *sql.DB) {
	t.Helper()
	ctx := context.Background()
	ddl, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("MODERATION_DIALECT") == "sqlite" {
		raw, err := sql.Open("sqlite", orm.SQLiteDSN(filepath.Join(t.TempDir(), "moderation.sqlite")))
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
		return db, raw
	}
	target := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	admin, err := pgxpool.New(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("moderation_go_%d", time.Now().UnixNano())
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
	return db, raw
}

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
		ctx := session.ContextWithCaller(r.Context(), session.Caller{Subject: who, Kind: access.KindUser})
		ctx = session.ContextWithRoles(ctx, []session.Role{{Name: "test", Permissions: permissions}})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// service is the moderation of raw's tables.
func service(raw *sql.DB) *moderation.Service {
	return moderation.NewService(moderation.ServiceOptions{
		DB:                raw,
		Postgres:          os.Getenv("MODERATION_DIALECT") != "sqlite",
		ReportsTable:      "moderation_report",
		RestrictionsTable: "moderation_restriction",
		AuditTable:        "moderation_decision",
		EscalationsTable:  "platform_escalation_queue",
		Targets: map[string]moderation.TargetConfig{
			"Post": {
				Table: "Post", SQLTable: "post", KeyColumn: "id", Reasons: []string{"spam", "harassment"},
				ModeratorPermission: "moderation.act", EscalatePermission: "moderation.escalate", OwnerPermission: "moderation.owner",
				TombstoneField: "body", AuthorField: "createdBy", AuthorColumn: "created_by",
			},
			"Topic": {
				Table: "Topic", SQLTable: "topic", KeyColumn: "slug", Reasons: []string{"spam"},
				ModeratorPermission: "moderation.act", EscalatePermission: "moderation.escalate",
				TombstoneField: "about", AuthorField: "createdBy", AuthorColumn: "created_by",
			},
		},
	})
}

type server struct{ base string }

func (s server) call(t *testing.T, method, path, as string, body any) (int, object) {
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
	raw, _ := io.ReadAll(response.Body)
	var out object
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s %s: %d %s", method, path, response.StatusCode, raw)
	}
	return response.StatusCode, out
}

// ok is the data of a call that succeeds.
func (s server) ok(t *testing.T, method, path, as string, body any) object {
	t.Helper()
	status, out := s.call(t, method, path, as, body)
	if status != http.StatusOK {
		t.Fatalf("%s %s: %d %v, want a 200", method, path, status, out)
	}
	data, _ := out["data"].(object)
	return data
}

func (s server) post(t *testing.T, author string) string {
	t.Helper()
	return s.ok(t, "POST", "posts", author, object{"body": "hello"})["id"].(string)
}

func (s server) report(t *testing.T, id, as string, body object) string {
	t.Helper()
	return s.ok(t, "POST", "post/"+id+"/report", as, body)["reportId"].(string)
}

// act is a moderator's decision about a post, or what body says.
func (s server) act(t *testing.T, body object) object {
	t.Helper()
	full := object{"targetType": "Post", "sanitizedReason": "rules"}
	for name, value := range body {
		full[name] = value
	}
	return s.ok(t, "POST", "moderation/act", moderator, full)
}

func (s server) queue(t *testing.T, query string) []object {
	t.Helper()
	var out []object
	for _, item := range s.ok(t, "GET", "moderation/queue?limit=100"+query, moderator, nil)["items"].([]any) {
		out = append(out, item.(object))
	}
	return out
}

// queued is the queue's item of a target, or nil.
func (s server) queued(t *testing.T, id string) object {
	t.Helper()
	for _, item := range s.queue(t, "") {
		if item["targetId"] == id {
			return item
		}
	}
	return nil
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

// taken removes a member a test cannot foretell, of which check holds.
func taken(t *testing.T, from object, name string, check func(string) bool) string {
	t.Helper()
	value, _ := from[name].(string)
	if !check(value) {
		t.Errorf("%s is %v", name, from[name])
	}
	delete(from, name)
	return value
}

func isWire(id string) bool { return id != "" && wire(id) == id }

func isTime(text string) bool {
	_, err := time.Parse(time.RFC3339Nano, text)
	return err == nil
}

func texts(t *testing.T, raw *sql.DB, columns int, query string) []string {
	t.Helper()
	held := make([]sql.NullString, columns)
	into := make([]any, columns)
	for i := range held {
		into[i] = &held[i]
	}
	if err := raw.QueryRow(query).Scan(into...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	var out []string
	for _, value := range held {
		out = append(out, value.String)
	}
	return out
}

func TestModeration(t *testing.T) {
	db, raw := openDatabase(t)
	router := chi.NewRouter()
	reads := moderation.Authenticator(moderation.NewORMRestrictions(db, "moderation_restriction"), callers)
	if err := api.RegisterRoutes(router, api.Config{DB: db, Logger: zap.NewNop(), AuthMiddleware: reads, Moderation: service(raw)}); err != nil {
		t.Fatal(err)
	}
	listening := httptest.NewServer(router)
	t.Cleanup(listening.Close)
	s := server{base: listening.URL}
	spam := object{"reason": "spam"}

	t.Run("a post is reported by the id its route carries", func(t *testing.T) {
		id := s.post(t, uuid(0xa1))
		receipt := s.ok(t, "POST", "post/"+id+"/report", reader, object{"reason": "spam", "note": "look"})
		taken(t, receipt, "reportId", isWire)
		equal(t, "the receipt", receipt, object{"status": "open"})
		status, body := s.call(t, "POST", "post/"+id+"/report", reader, spam)
		equal(t, "a second report", []any{status, body["code"]}, []any{409, "duplicate_report"})
		if status, body := s.call(t, "POST", "post/"+nowhere+"/report", reader, spam); status != 404 {
			t.Errorf("a report of no post: %d %v", status, body)
		}
	})

	t.Run("the queue lists a reported post as it is declared", func(t *testing.T) {
		author := uuid(0xa2)
		id := s.post(t, author)
		first := s.report(t, id, reader, object{"reason": "spam", "note": "look"})
		second := s.report(t, id, other, object{"reason": "harassment"})
		page := s.ok(t, "GET", "moderation/queue?targetType=Post&limit=100", moderator, nil)
		if _, ok := page["next"]; !ok || len(page) != 2 {
			t.Errorf("the page is %v", page)
		}
		at := slices.IndexFunc(page["items"].([]any), func(item any) bool { return item.(object)["targetId"] == id })
		item := page["items"].([]any)[at].(object)
		reports, reasons := item["reports"].([]any), item["reasons"].([]any)
		sort.Slice(reports, func(i, j int) bool {
			return reports[i].(object)["reason"].(string) > reports[j].(object)["reason"].(string)
		})
		sort.Slice(reasons, func(i, j int) bool { return reasons[i].(string) < reasons[j].(string) })
		for _, report := range reports {
			taken(t, report.(object), "createdAt", isTime)
		}
		taken(t, item, "latestReportedAt", isTime)
		taken(t, item, "targetAuthorId", func(id string) bool { return wire(id) == author })
		equal(t, "the item", item, object{
			"targetType": "Post", "targetId": id, "reportCount": 2, "reasons": []string{"harassment", "spam"},
			"reports": []object{
				{"id": first, "reporterId": reader, "reason": "spam", "note": "look"},
				{"id": second, "reporterId": other, "reason": "harassment"},
			},
			"authorHistory": object{"priorRestrictionsCount": 0},
		})
		if items := s.queue(t, "&targetType=Topic"); len(items) != 0 {
			t.Errorf("the topics' queue is %v", items)
		}
		if status, body := s.call(t, "GET", "moderation/queue", reader, nil); status != 403 {
			t.Errorf("a reader's queue: %d %v", status, body)
		}
	})

	t.Run("a ban by the post's id holds its author", func(t *testing.T) {
		author := uuid(0xa3)
		id := s.post(t, author)
		report := s.report(t, id, reader, spam)
		decision := s.act(t, object{"targetId": id, "action": "ban"})
		taken(t, decision, "decisionId", isWire)
		taken(t, decision, "restrictionId", isWire)
		equal(t, "the decision", decision, object{"action": "ban", "targetType": "Post", "targetId": id, "resolvedReportIds": []string{report}})
		status, body := s.call(t, "GET", "posts/"+id, author, nil)
		equal(t, "the author's request", []any{status, body["code"]}, []any{403, "account_banned"})
		if item := s.queued(t, id); item != nil {
			t.Errorf("the queue still holds %v", item)
		}
		equal(t, "the report", texts(t, raw, 1, "SELECT status FROM moderation_report WHERE target_id = '"+id+"'"), []string{"resolved"})
		if held := texts(t, raw, 1, "SELECT principal_id FROM moderation_restriction WHERE kind = 'ban'"); wire(held[0]) != author {
			t.Errorf("the ban holds %s, want %s", held[0], author)
		}
	})

	t.Run("a removal by the post's id masks it to its readers", func(t *testing.T) {
		id := s.post(t, uuid(0xa4))
		s.report(t, id, reader, spam)
		s.act(t, object{"targetId": id, "action": "remove"})
		seen := s.ok(t, "GET", "posts/"+id, reader, nil)
		if removed, _ := seen["moderationRemovedAt"].(string); seen["body"] != nil || !isTime(removed) {
			t.Errorf("a reader sees %v", seen)
		}
		equal(t, "a moderator sees", s.ok(t, "GET", "posts/"+id, moderator, nil)["body"], "hello")
	})

	t.Run("a decision resolves the reports it names, by the ids the queue carries", func(t *testing.T) {
		id := s.post(t, uuid(0xa5))
		s.report(t, id, reader, spam)
		s.report(t, id, other, object{"reason": "harassment"})
		var named string
		for _, report := range s.queued(t, id)["reports"].([]any) {
			if report.(object)["reporterId"] == other {
				named = report.(object)["id"].(string)
			}
		}
		decision := s.act(t, object{"targetId": id, "action": "dismiss", "reportIds": []string{named}})
		equal(t, "the resolved", decision["resolvedReportIds"], []string{named})
		left := s.queued(t, id)["reports"].([]any)
		if len(left) != 1 || left[0].(object)["reporterId"] != reader {
			t.Errorf("the queue holds %v", left)
		}
	})

	t.Run("a decision resolves a report that holds the post's id hyphenated", func(t *testing.T) {
		id := s.post(t, uuid(0xa6))
		report := s.report(t, id, reader, spam)
		held := texts(t, raw, 1, "SELECT CAST(id AS TEXT) FROM post WHERE created_by = '"+hyphenated(0xa6)+"'")[0]
		if _, err := raw.Exec("UPDATE moderation_report SET target_id = '" + held + "' WHERE target_id = '" + id + "'"); err != nil {
			t.Fatal(err)
		}
		equal(t, "the resolved", s.act(t, object{"targetId": id, "action": "dismiss"})["resolvedReportIds"], []string{report})
	})

	t.Run("a timeout says when it ends, and an escalation names its message", func(t *testing.T) {
		author := uuid(0xa7)
		id := s.post(t, author)
		s.report(t, id, reader, spam)
		escalated := s.act(t, object{"targetId": id, "action": "escalate", "internalNote": "urgent"})
		message := texts(t, raw, 7, "SELECT CAST(id AS TEXT), state, target_id, escalated_by, reason, internal_note, CAST(target_snapshot AS TEXT) FROM platform_escalation_queue")
		var snapshot object
		if err := json.Unmarshal([]byte(message[6]), &snapshot); err != nil || snapshot["body"] != "hello" {
			t.Errorf("the snapshot is %s (%v)", message[6], err)
		}
		message[0] = wire(message[0])
		equal(t, "the message", message[:6], []any{escalated["escalationId"], "ready", id, uuid(0xc1), "rules", "urgent"})
		timeout := s.act(t, object{"targetId": id, "action": "timeout", "durationSeconds": 3600})
		taken(t, timeout, "expiresAt", isTime)
		status, body := s.call(t, "POST", "posts", author, object{"body": "again"})
		equal(t, "the author's request", []any{status, body["code"]}, []any{403, "account_timed_out"})
		s.report(t, id, other, spam)
		history := s.queued(t, id)["authorHistory"].(object)
		taken(t, history, "activeRestrictionExpiresAt", isTime)
		equal(t, "the author's history", history, object{"priorRestrictionsCount": 1, "activeRestrictionKind": "timeout"})
	})

	t.Run("a topic keyed by a text is reported, listed and removed by it", func(t *testing.T) {
		// Both are shaped as one base62 UUID.
		for _, slug := range []string{"7", "007"} {
			s.ok(t, "POST", "topics", uuid(0xa8), object{"slug": slug, "about": slug})
		}
		s.ok(t, "POST", "topic/007/report", reader, spam)
		if status, body := s.call(t, "POST", "topic/07/report", reader, spam); status != 404 {
			t.Errorf("a report of no topic: %d %v", status, body)
		}
		equal(t, "the queued", s.queued(t, "007")["targetType"], "Topic")
		equal(t, "the other's resolved", s.act(t, object{"targetType": "Topic", "targetId": "7", "action": "dismiss"})["resolvedReportIds"], []string{})
		if resolved := s.act(t, object{"targetType": "Topic", "targetId": "007", "action": "remove"})["resolvedReportIds"].([]any); len(resolved) != 1 {
			t.Errorf("the resolved are %v", resolved)
		}
		equal(t, "the other", s.ok(t, "GET", "topics/7", reader, nil)["about"], "7")
		equal(t, "the removed", s.ok(t, "GET", "topics/007", reader, nil)["about"], nil)
	})

	t.Run("the queue is read a page at a time", func(t *testing.T) {
		var ids []string
		for range 3 {
			ids = append(ids, s.post(t, uuid(0xa9)))
			s.report(t, ids[len(ids)-1], reader, spam)
		}
		var all, paged []string
		for _, item := range s.queue(t, "") {
			all = append(all, item["targetId"].(string))
		}
		slices.Reverse(ids)
		equal(t, "the newest", all[:3], ids)
		for query := ""; ; {
			page := s.ok(t, "GET", "moderation/queue?limit=1"+query, moderator, nil)
			items := page["items"].([]any)
			if len(items) != 1 {
				t.Fatalf("a page of one holds %v", items)
			}
			paged = append(paged, items[0].(object)["targetId"].(string))
			next, _ := page["next"].(string)
			if next == "" {
				break
			}
			query = "&cursor=" + next
		}
		equal(t, "the pages", paged, all)
		if status, body := s.call(t, "GET", "moderation/queue?cursor=nope", moderator, nil); status != 400 {
			t.Errorf("a cursor of no page: %d %v", status, body)
		}
	})
}
