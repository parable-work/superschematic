// Package richtypetest is the scenario the generated servers of
// fixture-rich-type-api are held to in every language and dialect (#1348):
// documents created, read, changed and refused over HTTP.
package richtypetest

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/pgtest"
)

// DB and API are the fixture's services, and Tables the ones the servers
// read.
const (
	DB  = "fixture-rich-type-db"
	API = "fixture-rich-type-api"
)

// The environment a server under the scenario reads: the database's URL or
// file, and the SQL it applies before it listens. It prints "listening on "
// and its address.
const (
	DatabaseEnv = "RICH_TYPE_DATABASE"
	CreateEnv   = "RICH_TYPE_CREATE"
)

// The checks each table's documents pass beside the generated DDL: an
// optional document that is none is SQL NULL, never a JSON null.
const (
	postgresChecks = `
ALTER TABLE memo ADD CONSTRAINT rich_type_objects CHECK (jsonb_typeof(body) = 'object' AND (summary IS NULL OR jsonb_typeof(summary) = 'object'));
`
	sqliteChecks = `
CREATE TRIGGER rich_type_objects_insert BEFORE INSERT ON memo
WHEN json_type(NEW.body) <> 'object' OR (NEW.summary IS NOT NULL AND json_type(NEW.summary) <> 'object')
BEGIN SELECT RAISE(ABORT, 'a document is no JSON object'); END;
CREATE TRIGGER rich_type_objects_update BEFORE UPDATE ON memo
WHEN json_type(NEW.body) <> 'object' OR (NEW.summary IS NOT NULL AND json_type(NEW.summary) <> 'object')
BEGIN SELECT RAISE(ABORT, 'a document is no JSON object'); END;
`
)

// Postgres is the environment of a server on the Postgres at dsn, with the
// tables of createSQL in a schema of their own, named schema, which the SQL
// it applies makes anew.
func Postgres(t testing.TB, dsn, schema, createSQL string) []string {
	t.Helper()
	return PostgresOf(t, dsn, schema, createSQL, postgresChecks)
}

// PostgresOf is Postgres of another fixture's tables, with checks applied
// after createSQL.
func PostgresOf(t testing.TB, dsn, schema, createSQL, checks string) []string {
	t.Helper()
	prepared := filepath.Join(t.TempDir(), "create.sql")
	pgtest.WriteCreateSQL(t, createSQL, prepared)
	sql, err := os.ReadFile(prepared)
	if err != nil {
		t.Fatal(err)
	}
	made := "DROP SCHEMA IF EXISTS " + schema + " CASCADE;\nCREATE SCHEMA " + schema + ";\n" + string(sql) + checks
	if err := os.WriteFile(prepared, []byte(made), 0o644); err != nil {
		t.Fatal(err)
	}
	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}
	return []string{
		DatabaseEnv + "=" + dsn + separator + "options=-c%20search_path%3D" + schema + "%2Cpublic",
		CreateEnv + "=" + prepared,
	}
}

// SQLite is the environment of a server on a new SQLite file with the
// tables of createSQL.
func SQLite(t testing.TB, createSQL string) []string {
	t.Helper()
	return SQLiteOf(t, createSQL, sqliteChecks)
}

// SQLiteOf is SQLite of another fixture's tables, with checks applied after
// createSQL.
func SQLiteOf(t testing.TB, createSQL, checks string) []string {
	t.Helper()
	sql, err := os.ReadFile(createSQL)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	prepared := filepath.Join(dir, "create.sql")
	if err := os.WriteFile(prepared, append(sql, checks...), 0o644); err != nil {
		t.Fatal(err)
	}
	return []string{DatabaseEnv + "=" + filepath.Join(dir, "pages.sqlite"), CreateEnv + "=" + prepared}
}

// Start runs a server until the test ends, and returns its address.
func Start(t *testing.T, server *exec.Cmd) string {
	t.Helper()
	server.Stderr = os.Stderr
	stdout, err := server.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("start %s: %v", server.Path, err)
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
	t.Fatalf("%s ended without saying where it listens", server.Path)
	return ""
}

const (
	page = `{"type":"doc","attrs":{"version":1},"content":[
		{"type":"heading","attrs":{"level":2,"id":"h"},"content":[{"type":"text","text":"Café \"plan\" 😀","marks":[{"type":"bold"},{"type":"comment","attrs":{"thread":"t1"}}]}]},
		{"type":"InvoiceCard","attrs":{"invoice":"i1","note":"to pay"}},
		{"type":"Panel","attrs":{"tone":"info","columns":2,"ratio":0.5,"pinned":false,"labels":["a"]},"content":[
			{"type":"bulletList","content":[{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"one"},{"type":"hardBreak"}]}]}]}
		]}
	]}`
	plain   = `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"short"}]}]}`
	hostile = `{"type":"doc","content":[
		{"type":"heading","attrs":{"level":9}},
		{"type":"paragraph","content":[{"type":"text","text":"x","marks":[{"type":"link","attrs":{"href":"Java\tScript:alert(1)"}}]}]},
		{"type":"InvoiceCard"}
	]}`
)

// Scenario creates, reads, changes and is refused documents of the server
// at base, whose authenticator takes any bearer token.
func Scenario(t *testing.T, base string) {
	call := func(t *testing.T, method, path, body string) (int, map[string]any, string) {
		t.Helper()
		request, err := http.NewRequest(method, base+"/api/"+path, bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer 11111111-1111-4111-8111-111111111111")
		if body != "" {
			request.Header.Set("Content-Type", "application/json")
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		raw, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		var envelope map[string]any
		if err := json.Unmarshal(raw, &envelope); err != nil {
			t.Fatalf("%s %s: %d %s", method, path, response.StatusCode, raw)
		}
		data, _ := envelope["data"].(map[string]any)
		return response.StatusCode, data, string(raw)
	}
	ok := func(t *testing.T, method, path, body string) map[string]any {
		t.Helper()
		status, data, raw := call(t, method, path, body)
		if status/100 != 2 || data == nil {
			t.Fatalf("%s %s %s: %d %s", method, path, body, status, raw)
		}
		return data
	}
	refused := func(t *testing.T, method, path, body string, wants ...string) {
		t.Helper()
		status, _, raw := call(t, method, path, body)
		if status != http.StatusBadRequest {
			t.Errorf("%s %s %s: %d %s, want a 400", method, path, body, status, raw)
		}
		for _, want := range wants {
			if !strings.Contains(raw, want) {
				t.Errorf("%s %s: the refusal has no %q: %s", method, path, want, raw)
			}
		}
	}
	holds := func(t *testing.T, row map[string]any, member, document string) {
		t.Helper()
		var want any
		if err := json.Unmarshal([]byte(document), &want); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(row[member], want) {
			got, _ := json.Marshal(row[member])
			t.Errorf("%s is %s, want %s", member, got, document)
		}
	}

	created := ok(t, "POST", "memos", `{"title":"Plan","body":`+page+`}`)
	id, _ := created["id"].(string)
	holds(t, created, "body", page)
	holds(t, created, "summary", "null")

	read := ok(t, "GET", "memos/"+id, "")
	holds(t, read, "body", page)
	holds(t, read, "summary", "null")

	second := ok(t, "POST", "memos", `{"title":"Both","body":{"type":"doc"},"summary":`+plain+`}`)
	holds(t, second, "body", `{"type":"doc"}`)
	holds(t, second, "summary", plain)
	holds(t, ok(t, "POST", "memos", `{"title":"Null","body":{"type":"doc"},"summary":null}`), "summary", "null")

	updated := ok(t, "PATCH", "memos/"+id, `{"summary":`+plain+`}`)
	holds(t, updated, "body", page)
	holds(t, updated, "summary", plain)
	updated = ok(t, "PATCH", "memos/"+id, `{"summary":null}`)
	holds(t, updated, "summary", "null")
	updated = ok(t, "PATCH", "memos/"+id, `{"body":`+plain+`}`)
	holds(t, updated, "body", plain)

	problems := []string{
		"/content/0/attrs/level: bad_attr",
		"/content/1/content/0/marks/0/attrs/href: bad_url",
		"/content/2/attrs/invoice: bad_attr",
	}
	refused(t, "POST", "memos", `{"title":"Bad","body":`+hostile+`}`, append(problems, `"body"`)...)
	refused(t, "PATCH", "memos/"+id, `{"body":`+hostile+`}`, append(problems, `"body"`)...)
	refused(t, "POST", "memos", `{"title":"Bad","body":"text"}`)
	refused(t, "POST", "memos", `{"title":"Bad","body":[1]}`)
	refused(t, "POST", "memos", `{"title":"Bad","body":null}`, `"body"`)
	refused(t, "POST", "memos", `{"title":"Bad"}`, `"body"`)
	refused(t, "PATCH", "memos/"+id, `{"body":null}`, `"body"`)
	// The summary takes the standard blocks alone.
	refused(t, "PATCH", "memos/"+id, `{"summary":{"type":"doc","content":[{"type":"InvoiceCard","attrs":{"invoice":"i1"}}]}}`, `"summary"`, "/content/0: unknown_type")
	holds(t, ok(t, "GET", "memos/"+id, ""), "body", plain)

	listed := ok(t, "GET", "memos", "")
	if items, _ := listed["items"].([]any); len(items) != 3 {
		t.Errorf("the list holds %d memos, want 3", len(items))
	}
}
