package ruleshandler

// A file one host wrote, the other reads (D117): superschematic-dev, the
// Rust host (runtime/engine/rust/rules-dev, its server feature), serves a
// SQLite file this library then opens, and this library writes a file
// superschematic-dev then serves. Each reads the other's rows, versions,
// sub-table rows, deadlines and shared tables' rows, answers as the writer
// answered, and writes on. Both files hold the same tables. The TypeScript
// library's test/crosshost.test.ts holds its host to the same.
//
// The binary is built here whenever cargo is on PATH (a build of crates
// that have not changed is cargo's to skip); SUPERSCHEMATIC_DEV_BIN names
// one built elsewhere. Without either the test is skipped and says so.

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// devBinary is superschematic-dev, built when cargo is on PATH, or "".
func devBinary(t *testing.T) string {
	t.Helper()
	if named := os.Getenv("SUPERSCHEMATIC_DEV_BIN"); named != "" {
		return named
	}
	workspace := filepath.Join(checkout, "runtime/engine/rust")
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(workspace, "target")
	}
	built := filepath.Join(target, "debug", "superschematic-dev")
	if _, err := exec.LookPath("cargo"); err == nil {
		build := exec.Command("cargo", "build", "-q", "-p", "superschematic-rules-dev", "--features", "server", "--bin", "superschematic-dev")
		build.Dir = workspace
		build.Env = os.Environ()
		if os.Getenv("RUSTUP_TOOLCHAIN") == "" {
			tools, err := os.ReadFile(filepath.Join(checkout, "tools.env"))
			if err != nil {
				t.Fatal(err)
			}
			if match := regexp.MustCompile(`(?m)^RUST_VERSION=(\S+)`).FindSubmatch(tools); match != nil {
				build.Env = append(build.Env, "RUSTUP_TOOLCHAIN="+string(match[1]))
			}
		}
		build.Stdout, build.Stderr = os.Stderr, os.Stderr
		if err := build.Run(); err != nil {
			t.Fatalf("build superschematic-dev: %v", err)
		}
	}
	if _, err := os.Stat(built); err != nil {
		return ""
	}
	return built
}

// serving runs superschematic-dev over a file until the test stops it: the
// base URL of its default namespace and the function that stops it.
func serving(t *testing.T, bin, db string) (string, func()) {
	t.Helper()
	child := exec.Command(bin, "--db", db, "--listen", "127.0.0.1:0", "--as", "alice", "--permissions", "orders")
	stderr, err := child.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			_ = child.Process.Signal(syscall.SIGTERM)
			done := make(chan struct{})
			go func() { _ = child.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				_ = child.Process.Kill()
				<-done
			}
		})
	}
	lines := bufio.NewScanner(stderr)
	serves := regexp.MustCompile(`serving (http://[^/\s]+)`)
	var seen strings.Builder
	for lines.Scan() {
		seen.WriteString(lines.Text() + "\n")
		if match := serves.FindStringSubmatch(lines.Text()); match != nil {
			go func() { _, _ = io.Copy(io.Discard, stderr) }()
			return match[1] + "/namespaces/default", stop
		}
	}
	stop()
	t.Fatalf("superschematic-dev exited: %s", seen.String())
	return "", nil
}

// over sends a request to superschematic-dev, its body's text as it is, and
// returns its answer's data.
func over(t *testing.T, url, method, path, body string) json.RawMessage {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	request, err := http.NewRequest(method, url+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		request.Header.Set("content-type", "application/json")
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	text, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode >= 300 {
		t.Fatalf("%s %s: %d %s", method, path, response.StatusCode, text)
	}
	var answer struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(text, &answer); err != nil {
		t.Fatalf("%s %s: %v: %s", method, path, err, text)
	}
	return answer.Data
}

// ask serves one request over a store as alice, then, unless drain is
// false, runs the queues as the system: its answer, failing on a refusal.
func ask(t *testing.T, store *SqliteStore, request string, drain bool) json.RawMessage {
	t.Helper()
	ctx := context.Background()
	id, key := fresh()
	outcome, err := Serve(ctx, store, json.RawMessage(request), Context{Caller: alice, Now: time.Now().UnixMilli(), Request: id, ID: key}, ServeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !outcome.OK() {
		t.Fatalf("%s: refused: %s", request, text(t, outcome.Refused))
	}
	if drain {
		if _, err := RunDue(ctx, store, time.Now().UnixMilli(), SystemCaller(), fresh, ServeOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	return outcome.Response
}

var alice = Caller{Subject: "alice", Permissions: []string{"orders"}}

const (
	taskType = `{"name":"Task","behaviors":[` +
		`{"name":"Workflow","field":"status","config":{"states":["todo","doing","done"],"transitions":[{"from":"todo","to":"doing"},{"from":"doing","to":"done"}]}},` +
		`{"name":"Timers","config":{"deadlines":{"nudge":{"start":{"create":true},"afterMs":86400000,"then":{"transition":"doing"}}}}}],` +
		`"fields":[{"name":"id","typeRef":{"name":"string"},"key":true},{"name":"title","typeRef":{"name":"string"},"required":true},{"name":"points","typeRef":{"name":"Generic.Int64"}}]}`
	invoiceType = `{"name":"Invoice","behaviors":[{"name":"Numbering","field":"number","config":{"format":"INV-{seq:2}"}}],` +
		`"fields":[{"name":"id","typeRef":{"name":"string"},"key":true},{"name":"title","typeRef":{"name":"string"}}]}`
)

// tablesOf is the tables a file holds, as SQLite keeps their DDL.
func tablesOf(t *testing.T, path string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT type, name, tbl_name, sql FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var kind, name, table string
		var ddl sql.NullString
		if err := rows.Scan(&kind, &name, &table, &ddl); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s %s %s %s", kind, name, table, ddl.String))
	}
	return out
}

func expectSame(t *testing.T, what string, expected, actual json.RawMessage) {
	t.Helper()
	if !sameJSON(t, expected, actual) {
		t.Errorf("%s:\n  expected %s\n  actual   %s", what, expected, actual)
	}
}

func TestFilesCrossHosts(t *testing.T) {
	bin := devBinary(t)
	if bin == "" {
		t.Skip("crosshost: cargo is not on PATH and SUPERSCHEMATIC_DEV_BIN names no superschematic-dev, so the files are not read across hosts")
	}
	dir := t.TempDir()
	fromRust := filepath.Join(dir, "from-rust.db")
	fromGo := filepath.Join(dir, "from-go.db")

	t.Run("a file superschematic-dev wrote is read and written on by this library", func(t *testing.T) {
		var tasks, invoices, t1 json.RawMessage
		url, stop := serving(t, bin, fromRust)
		func() {
			defer stop()
			over(t, url, "POST", "/schemas", taskType)
			over(t, url, "POST", "/schemas/Task/publish", "")
			over(t, url, "POST", "/schemas", invoiceType)
			over(t, url, "POST", "/schemas/Invoice/publish", "")
			over(t, url, "POST", "/schemas/Task/instances", `{"data": {"id": "t1", "title": "Write", "points": 9007199254740993}}`)
			over(t, url, "POST", "/schemas/Task/instances", `{"data": {"id": "t2", "title": "Ship", "points": 2}}`)
			over(t, url, "POST", "/schemas/Task/instances/t1/operations/transition", `{"to": "doing"}`)
			over(t, url, "POST", "/schemas/Invoice/instances", `{"data": {"id": "i1", "title": "a"}}`)
			tasks = over(t, url, "GET", "/schemas/Task/instances", "")
			invoices = over(t, url, "GET", "/schemas/Invoice/instances", "")
			t1 = over(t, url, "GET", "/schemas/Task/instances/t1", "")
		}()

		store := openStore(t, fromRust)
		expectSame(t, "the tasks", tasks, ask(t, store, `{"kind":"list","type":"Task"}`, false))
		expectSame(t, "the invoices", invoices, ask(t, store, `{"kind":"list","type":"Invoice"}`, false))
		expectSame(t, "t1", t1, ask(t, store, `{"kind":"get","type":"Task","id":"t1"}`, false))
		var described struct {
			Version int `json:"version"`
		}
		if err := json.Unmarshal(ask(t, store, `{"kind":"describe","type":"Task"}`, false), &described); err != nil || described.Version != 1 {
			t.Errorf("Task is described at version %d (%v), not 1", described.Version, err)
		}
		// A value wider than a double reaches the handler as the file
		// holds it.
		row, err := store.Read(context.Background(), StoreRead{Kind: "row", Type: "Task", ID: "t1"})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(row), `"points":9007199254740993`) {
			t.Errorf("t1 reads %s", row)
		}
		// Its sub-table rows, deadlines and shared table's count are this
		// library's to move on.
		moved := ask(t, store, `{"kind":"operation","type":"Task","id":"t2","use":"status","operation":"transition","params":{"to":"doing"}}`, false)
		expectSame(t, "the transition", json.RawMessage(`{"from":"todo","to":"doing"}`), moved)
		var second struct {
			Number string `json:"number"`
		}
		if err := json.Unmarshal(ask(t, store, `{"kind":"create","type":"Invoice","data":{"id":"i2","title":"b"}}`, false), &second); err != nil || second.Number != "INV-02" {
			t.Errorf("the second invoice is numbered %q (%v), not INV-02", second.Number, err)
		}
	})

	t.Run("a file this library wrote is read and written on by superschematic-dev, with the same tables", func(t *testing.T) {
		layout, err := LayoutOf("")
		if err != nil {
			t.Fatal(err)
		}
		store, err := OpenSqlite(context.Background(), fromGo, layout)
		if err != nil {
			t.Fatal(err)
		}
		ask(t, store, `{"kind":"define","document":`+taskType+`}`, true)
		ask(t, store, `{"kind":"publish","type":"Task"}`, true)
		ask(t, store, `{"kind":"define","document":`+invoiceType+`}`, true)
		ask(t, store, `{"kind":"publish","type":"Invoice"}`, true)
		ask(t, store, `{"kind":"create","type":"Task","data":{"id":"t1","title":"Write","points":3}}`, true)
		ask(t, store, `{"kind":"create","type":"Task","data":{"id":"t2","title":"Ship","points":2}}`, true)
		ask(t, store, `{"kind":"operation","type":"Task","id":"t1","use":"","operation":"transition","params":{"to":"doing"}}`, true)
		ask(t, store, `{"kind":"create","type":"Invoice","data":{"id":"i1","title":"a"}}`, true)
		tasks := ask(t, store, `{"kind":"list","type":"Task"}`, true)
		invoices := ask(t, store, `{"kind":"list","type":"Invoice"}`, true)
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}

		url, stop := serving(t, bin, fromGo)
		defer stop()
		expectSame(t, "the tasks", tasks, over(t, url, "GET", "/schemas/Task/instances", ""))
		expectSame(t, "the invoices", invoices, over(t, url, "GET", "/schemas/Invoice/instances", ""))
		var described struct {
			Version int `json:"version"`
		}
		if err := json.Unmarshal(over(t, url, "GET", "/schemas/Task/describe", ""), &described); err != nil || described.Version != 1 {
			t.Errorf("Task is described at version %d (%v), not 1", described.Version, err)
		}
		expectSame(t, "the transition", json.RawMessage(`{"from":"doing","to":"done"}`), over(t, url, "POST", "/schemas/Task/instances/t1/operations/transition", `{"to": "done"}`))
		var second struct {
			Number string `json:"number"`
		}
		if err := json.Unmarshal(over(t, url, "POST", "/schemas/Invoice/instances", `{"data": {"id": "i2", "title": "b"}}`), &second); err != nil || second.Number != "INV-02" {
			t.Errorf("the second invoice is numbered %q (%v), not INV-02", second.Number, err)
		}
		var t2 struct {
			TimersDeadlines struct {
				Nudge struct {
					Fired *bool `json:"fired"`
				} `json:"nudge"`
			} `json:"timersDeadlines"`
		}
		if err := json.Unmarshal(over(t, url, "GET", "/schemas/Task/instances/t2", ""), &t2); err != nil || t2.TimersDeadlines.Nudge.Fired == nil || *t2.TimersDeadlines.Nudge.Fired {
			t.Errorf("t2's nudge reads %+v (%v), not unfired", t2, err)
		}
		stop()
		if _, err := os.Stat(fromRust); err == nil {
			rust, ours := tablesOf(t, fromRust), tablesOf(t, fromGo)
			if strings.Join(rust, "\n") != strings.Join(ours, "\n") {
				t.Errorf("the files' tables differ:\nRust's:\n%s\nours:\n%s", strings.Join(rust, "\n"), strings.Join(ours, "\n"))
			}
		}
	})
}
