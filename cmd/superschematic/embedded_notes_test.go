package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/parable-work/superschematic/cli"
)

// TestEmbeddedNotesIsOneBinary is step 7 of D116 on examples/embedded-notes:
// an environment on the embedded target built as one binary and run.
//
// `superschematic stack build Desktop` builds the stack, runs the site's build, writes the plan a release recorded
// (plans/Desktop/notes-db/0001.json, which the example commits) and the
// site's files into the environment's crate, builds it with cargo, frozen
// to the committed lockfile, and prints the binary's path. The test starts
// the binary on a free port against a fresh data directory, which it
// migrates from the plan it carries; writes a note and reads it back
// through notes-api under /api/notes-api; reads the digest notes-digest
// counts by calling notes-api in the process, whose service clause holds;
// asks for the note to be pinned, which the worker the binary runs beside
// its server does from the queue the request wrote to; writes a task,
// whose table composes a Workflow, through the behaviors' core, and moves
// it by the Workflow's transition; lists notes-api's MCP tools and calls
// one; reads the site's
// page, which
// the binary carries with its digest as its ETag, the page's config, and
// the fallback for a path that names no file; stops it with SIGTERM; and
// starts it again on the same files, which need no plan and hold the
// note. Then it starts it on a file the first release's plan alone made,
// which the binary takes forward by the second. It listens on every
// interface only when told to in those words. Then a host with no async
// runtime links the binary's library, answers requests through its handle
// and drains its worker PinNotes on a thread of its own.
func TestEmbeddedNotesIsOneBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the cargo build of examples/embedded-notes in -short mode")
	}
	for _, tool := range []string{"cargo", "bun", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available; skipping the build of examples/embedded-notes", tool)
		}
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	// The example builds in place, as examples/acme-shop's does: its
	// lockfiles, which it commits, pin the workspaces of its own output
	// root, and everything else the build writes there git ignores.
	example := filepath.Join(repoRoot, "examples", "embedded-notes")
	schemasRoot := filepath.Join(example, "schemas")
	t.Chdir(example)
	stackDir := filepath.Join(schemasRoot, "services", "notes-stack")

	// A deploy has nothing to roll out, and says what builds the binary.
	if out, err := runErr("stack", "deploy", "Desktop", "--stack", stackDir); err == nil || !strings.Contains(err.Error(), "superschematic stack build Desktop") {
		t.Fatalf("stack deploy Desktop = %v, want a refusal that names stack build\n%s", err, out)
	}

	out := run(t, "stack", "build", "Desktop", "--stack", stackDir)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	binary := lines[len(lines)-1]
	if info, err := os.Stat(binary); err != nil || info.IsDir() {
		t.Fatalf("stack build printed %q last, which is no binary: %v\n%s", binary, err, out)
	}
	if filepath.Base(binary) != "notes-stack-desktop" {
		t.Errorf("the binary is %s, want notes-stack-desktop", binary)
	}
	// The build is no release: it carries the plans the example's four
	// releases recorded, as they are, and records nothing.
	crate := filepath.Join(schemasRoot, "dist", "embedded", "notes-stack", "Desktop")
	plans := filepath.Join(stackDir, "plans", "Desktop", "notes-db")
	for _, plan := range []string{"0001.json", "0002.json", "0003.json", "0004.json"} {
		recorded, err := os.ReadFile(filepath.Join(plans, plan))
		if err != nil {
			t.Fatal(err)
		}
		carried, err := os.ReadFile(filepath.Join(crate, "carried", "plans", "notes-db", plan))
		if err != nil || !bytes.Equal(carried, recorded) {
			t.Errorf("the binary does not carry the recorded plan %s as it is: %v", plan, err)
		}
	}
	if recorded, _ := filepath.Glob(filepath.Join(plans, "*.json")); len(recorded) != 4 {
		t.Errorf("a build that is no release recorded a plan: %v", recorded)
	}
	if !strings.Contains(out, "the binary carries 4 plan(s) of notes-db") {
		t.Errorf("stack build does not say what the binary carries:\n%s", out)
	}

	data := filepath.Join(t.TempDir(), "data")
	port := freePort(t)
	origin := fmt.Sprintf("http://127.0.0.1:%d", port)

	// It listens on every interface only when told to in those words.
	refused := exec.Command(binary, "--data", data, "--listen", "0.0.0.0")
	refused.Env = append(os.Environ(), fmt.Sprintf("PORT=%d", port))
	if output, err := refused.CombinedOutput(); err == nil || !strings.Contains(string(output), "--every-interface") {
		t.Fatalf("--listen 0.0.0.0 = %v, want a refusal that names --every-interface\n%s", err, output)
	}

	first := startBinary(t, binary, data, port)
	if !strings.Contains(first.wait(t, origin), "from an empty database") {
		t.Errorf("the first start applied no plan to the empty file:\n%s", first.log.String())
	}
	if _, err := os.Stat(filepath.Join(data, "databases", "notes_db.sqlite")); err != nil {
		t.Errorf("the database's file is not under the data directory as stack dev lays it out: %v", err)
	}

	var created struct {
		Data struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"data"`
	}
	status, _, body := request(t, http.MethodPost, origin+"/api/notes-api/api/notes", `{"title":"milk","body":"two litres"}`, nil)
	if err := json.Unmarshal(body, &created); status != http.StatusOK || err != nil || created.Data.Title != "milk" {
		t.Fatalf("POST /api/notes-api/api/notes = %d %s (%v)", status, body, err)
	}
	if status, _, body := request(t, http.MethodGet, origin+"/api/notes-api/api/notes/"+created.Data.ID, "", nil); status != http.StatusOK || !strings.Contains(string(body), "two litres") {
		t.Errorf("GET the note = %d %s", status, body)
	}
	// A request enqueues a message in its transaction, and the worker
	// PinNotes, which the binary runs beside the server, handles it: the
	// request's commit wakes it, and it pins the note.
	if status, _, body := request(t, http.MethodPost, origin+"/api/notes-api/api/notes/"+created.Data.ID+"/pin-requests", "", nil); status != http.StatusOK {
		t.Fatalf("POST a pin request = %d %s", status, body)
	}
	pinned := false
	for deadline := time.Now().Add(15 * time.Second); !pinned && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		_, _, body := request(t, http.MethodGet, origin+"/api/notes-api/api/notes/"+created.Data.ID, "", nil)
		pinned = strings.Contains(string(body), `"pinned":true`)
	}
	if !pinned {
		t.Errorf("the worker did not pin the note the request asked for:\n%s", first.log.String())
	}
	if log := first.log.String(); !strings.Contains(log, `"msg":"worker started"`) || !strings.Contains(log, `"worker":"notes-api-pin-notes"`) || !strings.Contains(log, `"msg":"message handled"`) {
		t.Errorf("the binary's log does not show its worker handling the message:\n%s", log)
	}

	// notes-digest, an API of another server of the binary, counts the
	// notes by calling notes-api through its SDK, in the process, with its
	// server's loopback credential, which notes-api's service clause
	// admits; the same route refuses a caller with no service credential,
	// as it does between two servers.
	if status, _, body := request(t, http.MethodGet, origin+"/api/notes-digest/api/digest", "", nil); status != http.StatusOK || !strings.Contains(string(body), `"notes":1`) {
		t.Errorf("GET the digest = %d %s, want one note counted through notes-api", status, body)
	}
	if status, _, body := request(t, http.MethodGet, origin+"/api/notes-api/api/internal/notes", "", nil); status != http.StatusUnauthorized || !strings.Contains(string(body), "service_unauthorized") {
		t.Errorf("GET notes-api's route for services with no credential = %d %s, want 401 service_unauthorized", status, body)
	}
	if status, _, _ := request(t, http.MethodGet, origin+"/api/no-such-api/notes", "", nil); status != http.StatusNotFound {
		t.Errorf("a path under /api that is no API's = %d, want 404, never the site's page", status)
	}

	// A table that composes behaviors (D103): a task's create runs through
	// the behaviors' core, which starts its Workflow open, and its move to
	// done is the Workflow's transition at the route @behaviorOperations
	// adds, both on the file's writing connection; a move to a state the
	// Workflow does not list is refused, and writes nothing.
	var task struct {
		Data struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"data"`
	}
	status, _, body = request(t, http.MethodPost, origin+"/api/notes-api/api/tasks", `{"title":"buy bread"}`, nil)
	if err := json.Unmarshal(body, &task); status != http.StatusOK || err != nil || task.Data.Status != "open" {
		t.Fatalf("POST a task = %d %s (%v), want it open", status, body, err)
	}
	moved := origin + "/api/notes-api/api/task/" + task.Data.ID + "/status/transition"
	if status, _, body := request(t, http.MethodPost, moved, `{"to":"done"}`, nil); status != http.StatusOK || !strings.Contains(string(body), `"to":"done"`) {
		t.Errorf("POST the task's transition to done = %d %s", status, body)
	}
	if status, _, body := request(t, http.MethodPost, moved, `{"to":"archived"}`, nil); status != http.StatusBadRequest {
		t.Errorf("POST the task's transition to a state the Workflow does not list = %d %s, want 400", status, body)
	}
	if status, _, body := request(t, http.MethodGet, origin+"/api/notes-api/api/tasks/"+task.Data.ID, "", nil); status != http.StatusOK || !strings.Contains(string(body), `"status":"done"`) {
		t.Errorf("GET the task = %d %s, want it done", status, body)
	}

	// notes-api's MCP endpoint, which the binary answers under the API's
	// path (D81): its tools are its table operations and its behavior
	// operations, by the names their declarations give them (D111), and
	// neither the route for services nor the operation the implementation
	// writes, which has no @mcp. A call is a request to the tool's route:
	// create_note writes the note the list then holds, and
	// task_status_transition moves the task through the behaviors' core.
	endpoint := origin + "/api/notes-api/api/mcp"
	tools, _ := mcpRequest(t, endpoint, "tools/list", map[string]any{})["tools"].([]any)
	handles := map[string]bool{}
	for _, tool := range tools {
		if tool, ok := tool.(map[string]any); ok {
			handles[fmt.Sprint(tool["name"])] = true
		}
	}
	for _, handle := range []string{"list_notes", "create_note", "create_task", "task_status_transition"} {
		if !handles[handle] {
			t.Errorf("the MCP endpoint lists no tool %s: %v", handle, handles)
		}
	}
	for _, handle := range []string{"list_notes_for_services", "request_pin"} {
		if handles[handle] {
			t.Errorf("the MCP endpoint lists the tool %s: %v", handle, handles)
		}
	}
	called := mcpRequest(t, endpoint, "tools/call", map[string]any{"name": "create_note", "arguments": map[string]any{"title": "bread"}})
	if content, _ := called["structuredContent"].(map[string]any); called["isError"] == true || content["title"] != "bread" {
		t.Errorf("tools/call create_note = %v, want the note it wrote", called)
	}
	if status, _, body := request(t, http.MethodGet, origin+"/api/notes-api/api/notes", "", nil); status != http.StatusOK || !strings.Contains(string(body), `"title":"bread"`) {
		t.Errorf("GET the notes after the tool's call = %d %s, want the note it wrote", status, body)
	}
	reopened := mcpRequest(t, endpoint, "tools/call", map[string]any{"name": "task_status_transition", "arguments": map[string]any{"id": task.Data.ID, "to": "open"}})
	if content, _ := reopened["structuredContent"].(map[string]any); reopened["isError"] == true || content["to"] != "open" {
		t.Errorf("tools/call task_status_transition = %v, want the task reopened", reopened)
	}

	status, header, page := request(t, http.MethodGet, origin+"/", "", nil)
	etag := header.Get("ETag")
	if status != http.StatusOK || !strings.HasPrefix(header.Get("Content-Type"), "text/html") || len(etag) != 66 || !bytes.Contains(page, []byte("<html")) {
		t.Fatalf("GET / = %d %s, ETag %q:\n%s", status, header.Get("Content-Type"), etag, page)
	}
	if status, _, body := request(t, http.MethodGet, origin+"/", "", map[string]string{"If-None-Match": etag}); status != http.StatusNotModified || len(body) != 0 {
		t.Errorf("GET / with the page's ETag = %d with %d bytes, want 304 with none", status, len(body))
	}
	if status, _, body := request(t, http.MethodGet, origin+"/notes/"+created.Data.ID, "", nil); status != http.StatusOK || !bytes.Equal(body, page) {
		t.Errorf("a path that names no file = %d, want the site's fallback, its page", status)
	}
	var config struct {
		APIs map[string]struct {
			URL string `json:"url"`
		} `json:"apis"`
	}
	status, _, body = request(t, http.MethodGet, origin+"/__superschematic/config.json", "", nil)
	if err := json.Unmarshal(body, &config); status != http.StatusOK || err != nil || config.APIs["notes-api"].URL != origin+"/api/notes-api" {
		t.Errorf("the site's config = %d %s (%v), want notes-api on the page's own origin", status, body, err)
	}
	first.stop(t)

	// The same files again: nothing to migrate, and the note is there.
	second := startBinary(t, binary, data, port)
	if log := second.wait(t, origin); strings.Contains(log, "applying plan") {
		t.Errorf("the second start applied a plan to a file at the last plan's model:\n%s", log)
	}
	status, _, body = request(t, http.MethodGet, origin+"/api/notes-api/api/notes", "", nil)
	if status != http.StatusOK || !strings.Contains(string(body), created.Data.ID) {
		t.Errorf("the notes after a restart = %d %s, want the note the first run wrote", status, body)
	}
	second.stop(t)
	if log := second.log.String(); !strings.Contains(log, `"msg":"worker stopped"`) {
		t.Errorf("the worker did not stop with the binary:\n%s", log)
	}

	// A file an earlier release wrote: the first release's plan alone,
	// applied by the migration runner, as that release's binary applied
	// it. The binary takes it forward by the second plan, which adds the
	// queue, the third, which adds the Task table, and the fourth, which
	// adds the queue's traceparent column, and serves it.
	earlier := filepath.Join(t.TempDir(), "data")
	file := filepath.Join(earlier, "databases", "notes_db.sqlite")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	runner := buildMigrateRunner(t, repoRoot)
	apply := exec.Command(runner, "apply", "--plan", filepath.Join(plans, "0001.json"), "--phase", "all", "--database-url", "sqlite:"+file)
	if output, err := apply.CombinedOutput(); err != nil {
		t.Fatalf("apply the first release's plan: %v\n%s", err, output)
	}
	third := startBinary(t, binary, earlier, port)
	log := third.wait(t, origin)
	if strings.Contains(log, "from an empty database") || strings.Count(log, "applying plan") != 3 {
		t.Errorf("the binary did not take the earlier release's file forward by the second, the third and the fourth plan:\n%s", log)
	}
	status, _, body = request(t, http.MethodPost, origin+"/api/notes-api/api/notes", `{"title":"eggs"}`, nil)
	if err := json.Unmarshal(body, &created); status != http.StatusOK || err != nil {
		t.Fatalf("POST a note on the migrated file = %d %s (%v)", status, body, err)
	}
	if status, _, body := request(t, http.MethodPost, origin+"/api/notes-api/api/notes/"+created.Data.ID+"/pin-requests", "", nil); status != http.StatusOK {
		t.Errorf("POST a pin request on the migrated file = %d %s", status, body)
	}
	if status, _, body := request(t, http.MethodPost, origin+"/api/notes-api/api/tasks", `{"title":"on the migrated file"}`, nil); status != http.StatusOK {
		t.Errorf("POST a task on the migrated file = %d %s", status, body)
	}
	third.stop(t)

	// A host with no async runtime links the binary's library and none of
	// its main.rs: it opens a data directory, answers requests through
	// handle, and drains the worker PinNotes on its own thread, which pins
	// the note a request asked for.
	host := buildNoRuntimeHost(t, schemasRoot, crate, repoRoot)
	output, err := exec.Command(host, filepath.Join(t.TempDir(), "data")).CombinedOutput()
	if err != nil || !strings.Contains(string(output), "a host with no async runtime drained 1 message, and the note is pinned") {
		t.Errorf("the host with no async runtime: %v\n%s", err, output)
	}
}

// mcpRequest sends one JSON-RPC request to the MCP endpoint at url and
// returns its result, which it holds the request to have.
func mcpRequest(t *testing.T, url, method string, params any) map[string]any {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	status, _, reply := request(t, http.MethodPost, url, string(payload), map[string]string{"Accept": "application/json, text/event-stream"})
	text := strings.TrimSpace(strings.TrimPrefix(string(reply), "event: message\ndata: "))
	var message struct {
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal([]byte(text), &message); status != http.StatusOK || err != nil || message.Result == nil {
		t.Fatalf("MCP %s = %d %s (%v)", method, status, reply, err)
	}
	return message.Result
}

// noRuntimeHost is the main.rs of a host that links the binary's library
// with no async runtime under it (D116): it polls each future with the
// runtime's block_on, which needs no reactor, and drains the worker
// PinNotes on its own thread after a commit of its own process wakes it.
const noRuntimeHost = `//! A host of the embedded-notes binary's library with no async runtime.

use std::time::{Duration, SystemTime};

use axum::body::Bytes;
use axum::http::{Request, StatusCode};
use notes_notes_stack_desktop_embedded::{Embedded, Options};
use serde_json::Value;
use superschematic_http_runtime::block_on;

fn call(embedded: &Embedded, method: &str, path: &str, body: &str) -> (StatusCode, Value) {
    let request = Request::builder()
        .method(method)
        .uri(path)
        .header("content-type", "application/json")
        .body(Bytes::from(body.to_owned()))
        .expect("a request");
    let response = block_on(embedded.handle(request));
    let status = response.status();
    (status, serde_json::from_slice(response.body()).unwrap_or(Value::Null))
}

fn main() {
    let data = std::env::args().nth(1).expect("the data directory");
    let embedded = block_on(Embedded::open(Options { data_dir: data.into() })).expect("open the binary");
    let (status, note) = call(&embedded, "POST", "/api/notes-api/api/notes", r#"{"title":"tea"}"#);
    assert_eq!(status, StatusCode::OK, "{note}");
    let id = note["data"]["id"].as_str().expect("the note's id").to_owned();

    let worker = embedded
        .workers()
        .iter()
        .find(|worker| worker.name() == "notes-api-pin-notes")
        .expect("the worker PinNotes");
    let mut connection = worker.connect().expect("the worker's connection");
    let seen = worker.wake().seen();
    let (status, body) = call(&embedded, "POST", &format!("/api/notes-api/api/notes/{id}/pin-requests"), "");
    assert_eq!(status, StatusCode::OK, "{body}");
    assert!(worker.wake().wait(seen, Duration::from_secs(5)), "the request's commit wakes the worker");
    let drained = worker.drain(&mut connection, SystemTime::now(), 16).expect("a drain");
    assert_eq!(drained.ran, 1, "{drained:?}");
    let (status, note) = call(&embedded, "GET", &format!("/api/notes-api/api/notes/{id}"), "");
    assert_eq!((status, note["data"]["pinned"].as_bool()), (StatusCode::OK, Some(true)), "{note}");
    embedded.close();
    println!("a host with no async runtime drained {} message, and the note is pinned", drained.ran);
}
`

// noRuntimeHostManifest is the host's Cargo.toml, given the binary's crate
// and the HTTP runtime's directories: the runtime with the features the
// binary takes, so the two build it once.
const noRuntimeHostManifest = `[package]
name = "notes-no-runtime-host"
version = "0.0.0"
edition = "2021"
publish = false

[dependencies]
axum = "0.8.9"
serde_json = "1.0.149"
notes-notes-stack-desktop-embedded = { path = %q }
superschematic-http-runtime = { path = %q, features = ["http-client", "logging", "otel", "sqlite"] }

# Its own workspace, so the output root's does not claim it.
[workspace]
`

// buildNoRuntimeHost writes and builds the host of noRuntimeHost over the
// binary's crate at crate, with the output root's lockfile and its target
// directory, so it builds on what the binary built, and returns its path.
func buildNoRuntimeHost(t *testing.T, schemasRoot, crate, repoRoot string) string {
	t.Helper()
	dir := t.TempDir()
	lock, err := os.ReadFile(filepath.Join(schemasRoot, "dist", "Cargo.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"Cargo.toml":  fmt.Sprintf(noRuntimeHostManifest, filepath.ToSlash(crate), filepath.ToSlash(filepath.Join(repoRoot, "runtime", "http", "rust"))),
		"Cargo.lock":  string(lock),
		"src/main.rs": noRuntimeHost,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(schemasRoot, "dist", "target")
	build := exec.Command("cargo", "build", "--release", "--quiet", "--target-dir", target)
	build.Dir = dir
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the host with no async runtime: %v\n%s", err, output)
	}
	return filepath.Join(target, "release", "notes-no-runtime-host")
}

// buildMigrateRunner builds superschematic-migrate, which holds the SQLite
// driver the compiler's module leaves out, and returns its path.
func buildMigrateRunner(t *testing.T, repoRoot string) string {
	t.Helper()
	runner := filepath.Join(t.TempDir(), "superschematic-migrate")
	build := exec.Command("go", "build", "-o", runner, "./cmd/superschematic-migrate")
	build.Dir = filepath.Join(repoRoot, "runtime", "migrate", "go")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build superschematic-migrate: %v\n%s", err, output)
	}
	return runner
}

// runErr runs the installed binary's command line with args, and returns
// what it printed and its error.
func runErr(args ...string) (string, error) {
	buf := new(bytes.Buffer)
	root := cli.New(cli.Config{Name: "superschematic"}, extensions()...)
	root.SetOut(buf)
	root.SetErr(buf)
	root.SetIn(strings.NewReader(""))
	root.SetArgs(args)
	err := root.Execute()
	return buf.String(), err
}

// freePort returns a port nothing listens on.
func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	return listener.Addr().(*net.TCPAddr).Port
}

// running is the example's binary, started.
type running struct {
	cmd  *exec.Cmd
	log  *bytes.Buffer
	done chan error
}

// startBinary starts the binary on data, listening on loopback at port.
func startBinary(t *testing.T, binary, data string, port int) *running {
	t.Helper()
	r := &running{cmd: exec.Command(binary, "--data", data), log: new(bytes.Buffer), done: make(chan error, 1)}
	r.cmd.Env = append(os.Environ(), fmt.Sprintf("PORT=%d", port))
	r.cmd.Stdout, r.cmd.Stderr = r.log, r.log
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { r.done <- r.cmd.Wait() }()
	t.Cleanup(func() {
		if r.cmd.ProcessState == nil {
			_ = r.cmd.Process.Kill()
		}
	})
	return r
}

// wait waits until the binary answers at origin, and returns its log so
// far.
func (r *running) wait(t *testing.T, origin string) string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-r.done:
			t.Fatalf("the binary stopped before it served: %v\n%s", err, r.log.String())
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/__superschematic/config.json", nil)
		resp, err := http.DefaultClient.Do(req)
		cancel()
		if err == nil {
			_ = resp.Body.Close()
			return r.log.String()
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the binary did not serve at %s:\n%s", origin, r.log.String())
	return ""
}

// stop stops the binary as a person's Ctrl-C or a supervisor does, and
// holds it to a clean exit.
func (r *running) stop(t *testing.T) {
	t.Helper()
	if err := r.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-r.done:
		var exit *exec.ExitError
		if errors.As(err, &exit) || err != nil {
			t.Fatalf("the binary did not stop cleanly on SIGTERM: %v\n%s", err, r.log.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("the binary did not stop on SIGTERM:\n%s", r.log.String())
	}
}

// request makes one request and returns its status, headers and body.
func request(t *testing.T, method, url, body string, headers map[string]string) (int, http.Header, []byte) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, data
}

// TestStackDevRunsEmbeddedNotesAsOneProcess: `superschematic stack dev`
// runs the example's environment as the one process it is (D116). It
// migrates notes-db's file under the environment's state directory as the
// local target does, with superschematic-migrate, from the model the file
// recorded to the schema's; builds the binary as a build that is no
// release; and runs it at the environment's port until it is interrupted,
// when the binary stops with it. The binary's own start finds the file at
// the model its carried plans end at, and applies none. The console
// serves over the binary's file (#700): its migration status, a note's
// row, the queue's counts and a retry of its dead messages, all through
// the migration runner, and the binary's lines.
func TestStackDevRunsEmbeddedNotesAsOneProcess(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the cargo build of examples/embedded-notes in -short mode")
	}
	for _, tool := range []string{"cargo", "bun", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available; skipping stack dev of examples/embedded-notes", tool)
		}
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	runner := buildMigrateRunner(t, repoRoot)
	t.Setenv("SUPERSCHEMATIC_MIGRATE", runner)
	example := filepath.Join(repoRoot, "examples", "embedded-notes")
	t.Chdir(example)
	state := filepath.Join(example, "schemas", ".superschematic")
	t.Cleanup(func() { _ = os.RemoveAll(state) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := new(syncBuffer)
	root := cli.New(cli.Config{Name: "superschematic"}, extensions()...)
	root.SetOut(log)
	root.SetErr(log)
	root.SetIn(strings.NewReader(""))
	consolePort := freePort(t)
	root.SetArgs([]string{"stack", "dev", "--remove-data", "--console-port", strconv.Itoa(consolePort)})
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()

	// The environment's values name its port.
	const origin = "http://127.0.0.1:4170"
	deadline := time.Now().Add(20 * time.Minute)
	for {
		select {
		case err := <-done:
			t.Fatalf("stack dev stopped before it served: %v\n%s", err, log.String())
		default:
		}
		if resp, err := http.Get(origin + "/__superschematic/config.json"); err == nil {
			_ = resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stack dev did not serve at %s:\n%s", origin, log.String())
		}
		time.Sleep(200 * time.Millisecond)
	}
	if status, _, body := request(t, http.MethodPost, origin+"/api/notes-api/api/notes", `{"title":"dev"}`, nil); status != http.StatusOK {
		t.Errorf("POST a note under stack dev = %d %s", status, body)
	}
	file := filepath.Join(state, "local", "notes-stack", "Desktop", "databases", "notes_db.sqlite")
	if _, err := os.Stat(file); err != nil {
		t.Errorf("the database's file is not under the state directory: %v", err)
	}
	checkConsoleOverTheBinary(t, fmt.Sprintf("http://127.0.0.1:%d", consolePort))
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("stack dev stopped with %v\n%s", err, log.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("stack dev did not stop:\n%s", log.String())
	}
	got := log.String()
	for _, want := range []string{"migrate notes-db: ", " steps to model", "is one binary", `"plans":0`, `"msg":"worker started"`,
		fmt.Sprintf("Console: http://127.0.0.1:%d/ (its API under /api/; it retries and drops a queue's dead messages, and runs no job)", consolePort)} {
		if !strings.Contains(got, want) {
			t.Errorf("stack dev's output lacks %q:\n%s", want, got)
		}
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("--remove-data left the database's file: %v", err)
	}
}

// checkConsoleOverTheBinary reads, through the console at base, what
// stack dev's binary holds: notes-db's migration status, which is this
// build's; the note the test wrote, from notes-db's file; PinRequested's
// counts, and a retry of its dead messages, of which there are none; and
// the binary's lines.
func checkConsoleOverTheBinary(t *testing.T, base string) {
	t.Helper()
	get := func(path string) []byte {
		t.Helper()
		status, _, body := request(t, http.MethodGet, base+path, "", nil)
		if status != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, status, body)
		}
		return body
	}
	var env struct {
		Databases []struct {
			Name     string `json:"name"`
			Services []struct {
				Name   string `json:"name"`
				Tables []struct {
					Name   string `json:"name"`
					Origin string `json:"origin"`
					Kind   string `json:"kind"`
				} `json:"tables"`
			} `json:"services"`
		} `json:"databases"`
	}
	if err := json.Unmarshal(get("/api/environment"), &env); err != nil || len(env.Databases) != 1 {
		t.Fatalf("the console's environment: %+v, %v", env, err)
	}
	db := env.Databases[0].Name
	if body := get("/api/databases/" + db + "/migrations"); !strings.Contains(string(body), `"current": true`) {
		t.Errorf("notes-db's migrations: %s", body)
	}
	table := ""
	for _, svc := range env.Databases[0].Services {
		for _, tb := range svc.Tables {
			if tb.Kind == "entity" && tb.Origin == "Note" {
				table = tb.Name
			}
		}
	}
	if table == "" {
		t.Fatalf("the console describes no table of Note: %+v", env)
	}
	if body := get("/api/databases/" + db + "/services/notes-db/tables/" + table + "/rows?filter=title:eq:dev"); !strings.Contains(string(body), `"dev"`) || !strings.Contains(string(body), `"total": 1`) {
		t.Errorf("the note's row: %s", body)
	}
	if body := get("/api/queues/notes-db/PinRequested"); !strings.Contains(string(body), `"dead": 0`) {
		t.Errorf("PinRequested's counts: %s", body)
	}
	headers := map[string]string{"X-Superschematic-Console": "write", "Content-Type": "application/json"}
	if status, _, body := request(t, http.MethodPost, base+"/api/queues/notes-db/PinRequested/retry", `{"all":true}`, headers); status != http.StatusOK {
		t.Errorf("a retry of PinRequested's dead messages = %d %s", status, body)
	}
	if body := get("/api/processes/binary/output"); !strings.Contains(string(body), "worker started") {
		t.Errorf("the binary's lines: %s", body)
	}
	if status, _, body := request(t, http.MethodGet, base+"/", "", nil); status != http.StatusOK || !strings.Contains(string(body), "superschematic console") {
		t.Errorf("the console's page = %d %s", status, body)
	}
}

// syncBuffer is a buffer a command writes while a test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
