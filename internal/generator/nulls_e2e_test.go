package generator

import (
	"bufio"
	"bytes"
	"cmp"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// nullsAPI is the API whose updates and restores clear, keep and write a
// column of each kind that may be null (#1260).
const (
	nullsAPI = "fixture-nulls-api"
	nullsDB  = "fixture-nulls-db"
)

var (
	//go:embed testdata/nulls_sdk/main.ts
	nullsSDKTypeScript string
	//go:embed testdata/nulls_sdk/main.go.txt
	nullsSDKGo string
	//go:embed testdata/nulls_sdk/main.py
	nullsSDKPython string
	//go:embed testdata/nulls_sdk/main.rs
	nullsSDKRust string
	//go:embed testdata/nulls_serve.go.txt
	nullsServeGo string
	//go:embed testdata/nulls_serve.rs
	nullsServeRust string
)

// nullsCalls is every write the program of each SDK makes, with the members
// it sends, and what the server answers, whose nulls are left out. A card
// with every column written holds passcode, an Encrypted<T>, and body, a
// RichText document. A memo's checks let a document and any JSON go with the
// text beside it, when a null clears both.
//
// A create reads a null as it reads a member left out. moveCard's body is
// also its answer, so its class holds no null apart from absent.
const nullsCalls = `POST cards {"title":"top"}
  {"id":"card1","priority":0,"title":"top"}
POST cards {"title":"card"}
  {"id":"card2","priority":0,"title":"card"}
PATCH cards/card2 {"body":DOC,"data":{"k":1},"dueOn":"2026-01-02","estimate":1.5,"note":"n","parentId":"card1","passcode":"p","pinned":true,"points":2,"priority":3,"remindAt":"2026-01-02T03:04:05Z","stage":"final","tags":["t"],"title":"written"}
  {"body":DOC,"data":{"k":1},"dueOn":"2026-01-02","estimate":1.5,"id":"card2","note":"n","parentId":"card1","passcode":"p","pinned":true,"points":2,"priority":3,"remindAt":"2026-01-02T03:04:05Z","stage":"final","tags":["t"],"title":"written"}
PATCH cards/card2 {"title":"kept"}
  {"body":DOC,"data":{"k":1},"dueOn":"2026-01-02","estimate":1.5,"id":"card2","note":"n","parentId":"card1","passcode":"p","pinned":true,"points":2,"priority":3,"remindAt":"2026-01-02T03:04:05Z","stage":"final","tags":["t"],"title":"kept"}
PATCH cards/card2 {"estimate":0,"note":"","passcode":"","pinned":false,"points":0,"tags":[]}
  {"body":DOC,"data":{"k":1},"dueOn":"2026-01-02","estimate":0,"id":"card2","note":"","parentId":"card1","passcode":"","pinned":false,"points":0,"priority":3,"remindAt":"2026-01-02T03:04:05Z","stage":"final","tags":[],"title":"kept"}
PATCH cards/card2 {"body":null,"data":null,"dueOn":null,"estimate":null,"note":null,"parentId":null,"passcode":null,"pinned":null,"points":null,"remindAt":null,"stage":null,"tags":null}
  {"id":"card2","priority":3,"title":"kept"}
PATCH cards/card2/place {"note":"moved","parentId":"card1"}
  {"note":"moved","parentId":"card1"}
PATCH cards/card2/place {"note":"n"}
  {"note":"n","parentId":"card1"}
DELETE cards/card2
  {"id":"card2","note":"n","parentId":"card1","priority":3,"title":"kept"}
POST cards/card2/restore {}
  {"id":"card2","note":"n","parentId":"card1","priority":3,"title":"kept"}
DELETE cards/card2
  {"id":"card2","note":"n","parentId":"card1","priority":3,"title":"kept"}
POST cards/card2/restore {"parentId":null}
  {"id":"card2","note":"n","priority":3,"title":"kept"}
DELETE cards/card2
  {"id":"card2","note":"n","priority":3,"title":"kept"}
POST cards/card2/restore {"note":null,"parentId":"card1"}
  {"id":"card2","parentId":"card1","priority":3,"title":"kept"}
POST cards/batch-update-card {"ids":["card1","card2"],"input":{"note":"both"}}
  {"results":[{"id":"card1","ok":true,"value":{"id":"card1","note":"both","priority":0,"title":"top"}},{"id":"card2","ok":true,"value":{"id":"card2","note":"both","parentId":"card1","priority":3,"title":"kept"}}]}
POST cards/batch-update-card {"ids":["card1","card2"],"input":{"note":null}}
  {"results":[{"id":"card1","ok":true,"value":{"id":"card1","priority":0,"title":"top"}},{"id":"card2","ok":true,"value":{"id":"card2","parentId":"card1","priority":3,"title":"kept"}}]}
POST stickers {"color":"red","label":null}
  {"color":"red","id":"sticker1"}
PATCH stickers/sticker1 {"label":"l"}
  {"color":"red","id":"sticker1","label":"l"}
PATCH stickers/sticker1 {"color":null}
  {"id":"sticker1","label":"l"}
POST memos {"body":DOC,"code":"c","data":{"k":1},"link":"l","title":"memo"}
  {"body":DOC,"code":"c","data":{"k":1},"id":"memo1","link":"l","title":"memo"}
PATCH memos/memo1 {"body":null,"code":null}
  {"data":{"k":1},"id":"memo1","link":"l","title":"memo"}
PATCH memos/memo1 {"data":null,"link":null}
  {"id":"memo1","title":"memo"}
`

// TestNullsEndToEnd calls fixture-nulls-api, served by the generated Go
// server and by the generated Rust one over a SQLite file, with each
// generated SDK: an update, a batch of one and a restore clear a column by
// null, keep one left out and write a value, in the same requests from each
// language, whatever kind of column it is. It calls two tools of each
// server too, whose arguments hold a null as a request's body does.
//
// It needs cargo, bun and pydantic for the SDKs of those languages, and
// runs outside -short.
func TestNullsEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated SDKs' builds in -short mode")
	}
	every := map[string]any{}
	for _, language := range []string{"go", "typescript", "python", "rust"} {
		every[language] = map[string]any{"enabled": true}
	}
	build := func(language string) string {
		root := testpaths.TempDir(t)
		runServed(t, root, nullsDB, nullsAPI, func(db, api *schemaconfig.SchemaConfig) {
			db.Outputs["types"], api.Outputs["types"], api.Outputs["sdk"] = every, every, every
			api.Outputs["api"] = map[string]any{"enabled": true, "language": language, "mcp": true}
		})
		return root
	}
	root := build("GO")
	programs := sdkPrograms{
		db: nullsDB, api: nullsAPI, env: "NULLS_URL",
		typescript: nullsSDKTypeScript, golang: nullsSDKGo, python: nullsSDKPython, rust: nullsSDKRust,
	}
	for _, server := range []struct {
		name    string
		start   func(t *testing.T) string
		answers func(calls string) string
		// unset is how the server refuses a row of table without the values of
		// members, in the table's order: by the errors of its 400, or by its
		// detail.
		unset func(table string, members ...string) string
		// color is what a new tag holds that leaves it out, whose default only
		// the body declares.
		color string
	}{
		{"go", func(t *testing.T) string { return nullsServeWithGo(t, root) }, func(calls string) string {
			// A result of the Go server leaves out an empty string and a
			// float of zero.
			return strings.NewReplacer(`"estimate":0,"id"`, `"id"`, `"note":"","parentId":"card1","passcode":"","pinned"`, `"parentId":"card1","pinned"`).Replace(calls)
		}, func(_ string, members ...string) string {
			return strings.Join(slices.Sorted(slices.Values(members)), ": required, ") + ": required"
		}, "red"},
		{"rust", func(t *testing.T) string { return nullsServeWithRust(t, build(APILanguageRust)) }, func(calls string) string { return calls }, func(table string, members ...string) string {
			return "create " + table + ": " + members[0] + " is required"
		}, ""},
	} {
		t.Run(server.name, func(t *testing.T) {
			upstream := server.start(t)
			for _, sdk := range []struct {
				name string
				run  func(t *testing.T, root, url string) string
			}{
				{"typescript", programs.runTypeScript},
				{"go", programs.runGo},
				{"python", programs.runPython},
				{"rust", programs.runRust},
			} {
				t.Run(sdk.name, func(t *testing.T) {
					calls := &nullsRecorder{t: t, upstream: upstream}
					listening := httptest.NewServer(calls)
					defer listening.Close()
					sdk.run(t, root, listening.URL)
					// TypeScript's create sends the null that the types of the
					// other languages leave out, and each language writes an
					// instant its own way.
					got := strings.NewReplacer(`{"note":null,"title":"card"}`, `{"title":"card"}`, `:05.000Z"`, `:05Z"`, `:05+00:00"`, `:05Z"`).Replace(calls.lines.String())
					if want := server.answers(nullsCalls); got != want {
						t.Errorf("the SDK's calls went\n%s\nwant\n%s", got, want)
					}
				})
			}
			t.Run("tools", func(t *testing.T) { nullsTools(t, upstream) })
			t.Run("refused", func(t *testing.T) { nullsRefused(t, upstream, server.unset, server.color) })
		})
	}
}

// nullsRecorder hands each request to the server at upstream, and keeps a
// line of what each write sent and one of what it was answered, each row's
// id as the name of the row, its table and number.
type nullsRecorder struct {
	t        *testing.T
	upstream string
	lines    strings.Builder
	rows     []string
}

func (n *nullsRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sent, err := io.ReadAll(r.Body)
	if err != nil {
		n.t.Error(err)
	}
	request, err := http.NewRequestWithContext(r.Context(), r.Method, n.upstream+r.URL.Path, bytes.NewReader(sent))
	if err != nil {
		n.t.Error(err)
		return
	}
	request.Header = r.Header.Clone()
	response, err := http.DefaultTransport.RoundTrip(request)
	if err != nil {
		n.t.Errorf("%s %s: %v", r.Method, r.URL.Path, err)
		return
	}
	defer func() { _ = response.Body.Close() }()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		n.t.Error(err)
	}
	for name, values := range response.Header {
		w.Header()[name] = values
	}
	w.WriteHeader(response.StatusCode)
	_, _ = w.Write(answer)

	path := strings.TrimPrefix(r.URL.Path, "/api/")
	var body struct{ Data any }
	if err := json.Unmarshal(answer, &body); err != nil || response.StatusCode != http.StatusOK {
		n.t.Errorf("%s %s with %s answered %d: %s", r.Method, path, sent, response.StatusCode, answer)
		return
	}
	if r.Method == http.MethodPost && !strings.Contains(path, "/") {
		id, _ := body.Data.(map[string]any)["id"].(string)
		table, made := strings.TrimSuffix(path, "s"), 1
		for _, row := range n.rows {
			if strings.HasPrefix(row, table) {
				made++
			}
		}
		n.rows = append(n.rows, fmt.Sprintf("%s%d", table, made), id)
	}
	line := r.Method + " " + path
	if len(sent) > 0 {
		var members any
		if err := json.Unmarshal(sent, &members); err != nil {
			n.t.Errorf("%s: %v: %s", line, err, sent)
		}
		line += " " + nullsJSON(n.t, members)
	}
	line += "\n  " + nullsJSON(n.t, nullsLeftOut(body.Data)) + "\n"
	for i := 0; i < len(n.rows); i += 2 {
		line = strings.ReplaceAll(line, n.rows[i+1], n.rows[i])
	}
	n.lines.WriteString(strings.ReplaceAll(line, `{"content":[{"content":[{"text":"b","type":"text"}],"type":"paragraph"}],"type":"doc"}`, "DOC"))
}

func nullsJSON(t *testing.T, value any) string {
	t.Helper()
	text, err := json.Marshal(value)
	if err != nil {
		t.Error(err)
	}
	return string(text)
}

// nullsLeftOut is value without the members whose value is null, which a
// server answers or leaves out.
func nullsLeftOut(value any) any {
	switch value := value.(type) {
	case []any:
		for i := range value {
			value[i] = nullsLeftOut(value[i])
		}
	case map[string]any:
		for name, member := range value {
			if member == nil {
				delete(value, name)
				continue
			}
			value[name] = nullsLeftOut(member)
		}
	}
	return value
}

// nullsTools calls two tools of the server at url, whose null clears a
// column as the routes' does: an agent sends the arguments' JSON.
func nullsTools(t *testing.T, url string) {
	call := func(name, arguments string) map[string]any {
		t.Helper()
		message := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, arguments)
		request, err := http.NewRequest(http.MethodPost, url+"/api/mcp", strings.NewReader(message))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		var answer struct {
			Result struct {
				IsError           bool
				StructuredContent map[string]any
			}
		}
		text, _ := io.ReadAll(response.Body)
		message = strings.TrimPrefix(string(text), "event: message\ndata: ")
		if err := json.Unmarshal([]byte(message), &answer); err != nil || answer.Result.IsError || answer.Result.StructuredContent == nil {
			t.Fatalf("%s answered %s", name, text)
		}
		return answer.Result.StructuredContent
	}
	made := call("create_card", `{"title":"by tool","note":"n"}`)
	id := nullsJSON(t, made["id"])
	if made["note"] != "n" {
		t.Errorf("create_card answered %v", made)
	}
	if kept := call("update_card", `{"id":`+id+`,"points":2}`); kept["note"] != "n" {
		t.Errorf("update_card without a note answered %v", kept)
	}
	if cleared := call("update_card", `{"id":`+id+`,"note":null}`); cleared["note"] != nil || cleared["points"] == nil {
		t.Errorf("update_card with a null note answered %v", cleared)
	}
	call("delete_card", `{"id":`+id+`}`)
	if cleared := call("restore_card", `{"id":`+id+`,"note":"back","parentId":null}`); cleared["note"] != "back" || cleared["points"] == nil {
		t.Errorf("restore_card answered %v", cleared)
	}
}

// nullsRefused sends the server at url the writes it refuses for a member with
// no value, a null or one left out, each with the members and the validators of
// its 400, or the detail of one that names none, which unset writes of a row
// without its values. No refused write stores a row or changes the one there.
// color is what a new tag holds that leaves it out, or "" for a server that
// refuses it.
func nullsRefused(t *testing.T, url string, unset func(table string, members ...string) string, color string) {
	send := func(method, path, body string) (int, []byte) {
		t.Helper()
		request, err := http.NewRequest(method, url+"/api/"+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		answer, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, answer
	}
	type memo struct{ Id, Title string }
	type tag struct {
		Slug, Title, Stage, Color, Shade string
		Weight                           float64
	}
	read := func(what string, status int, answer []byte, data any) {
		t.Helper()
		if err := json.Unmarshal(answer, &struct{ Data any }{data}); err != nil || status != http.StatusOK {
			t.Fatalf("%s answered %d: %s", what, status, answer)
		}
	}
	stored := func() int {
		t.Helper()
		status, answer := send(http.MethodGet, "memos", "")
		var page struct{ Items []memo }
		read("the list of memos", status, answer, &page)
		return len(page.Items)
	}
	status, answer := send(http.MethodPost, "memos", `{"title":"whole","code":"c","body":{"type":"doc"},"link":"l","data":{"k":1}}`)
	var made memo
	read("a whole memo", status, answer, &made)
	const absent = "memos/7c1b0a52-5d3e-4a53-9d0c-0d6f4c1f2a11"
	const held = "tags/held"
	status, answer = send(http.MethodPut, held, `{"title":"whole","stage":"draft","color":"blue","weight":2,"shade":"pale"}`)
	var whole tag
	read("a whole tag", status, answer, &whole)
	untitled := unset("Memo", "title")
	before := stored()
	const both = "body: coded_body whole, code: coded_body, data: linked_data whole, link: linked_data"
	for _, of := range []struct{ method, path, body, want string }{
		{http.MethodPatch, "memos/" + made.Id, `{"code":"c","body":null,"link":null,"data":{"k":1}}`, both},
		{http.MethodPatch, "memos/" + made.Id, `{"code":null,"body":{"type":"doc"},"link":"l","data":null}`, both},
		{http.MethodPatch, "memos/" + made.Id, `{"title":null}`, "title: required"},
		{http.MethodPost, "memos", `{}`, untitled},
		{http.MethodPost, "memos", `{"title":null}`, untitled},
		{http.MethodPost, "memos", `{"code":"c","body":{"type":"doc"},"data":{"k":1},"link":"l"}`, untitled},
		{http.MethodPut, absent, `{}`, untitled},
		{http.MethodPut, absent, `{"title":null}`, "title: required"},
		// A PUT states the whole row, so one that is there keeps no value the
		// request leaves out.
		{http.MethodPut, "memos/" + made.Id, `{}`, untitled},
		{http.MethodPost, "tags", `{}`, unset("Tag", "slug", "title", "stage")},
		{http.MethodPost, "tags", `{"slug":null,"title":"t","stage":"draft"}`, unset("Tag", "slug")},
		{http.MethodPut, held, `{}`, unset("Tag", "title", "stage")},
		{http.MethodPut, held, `{"stage":"final"}`, unset("Tag", "title")},
		{http.MethodPut, held, `{"title":"t"}`, unset("Tag", "stage")},
	} {
		status, answer := send(of.method, of.path, of.body)
		var refused struct {
			Detail string
			Errors map[string][]struct{ Validator string }
		}
		if err := json.Unmarshal(answer, &refused); err != nil {
			t.Errorf("%s %s: %v: %s", of.method, of.path, err, answer)
		}
		var members []string
		for _, member := range slices.Sorted(maps.Keys(refused.Errors)) {
			var validators []string
			for _, each := range refused.Errors[member] {
				validators = append(validators, each.Validator)
			}
			slices.Sort(validators)
			members = append(members, member+": "+strings.Join(validators, " "))
		}
		if got := cmp.Or(strings.Join(members, ", "), refused.Detail); status != http.StatusBadRequest || got != of.want {
			t.Errorf("%s %s with %s answered %d for %q, want 400 for %q: %s", of.method, of.path, of.body, status, got, of.want, answer)
		}
	}
	if after := stored(); after != before {
		t.Errorf("the refused writes stored %d memos", after-before)
	}
	status, answer = send(http.MethodGet, held, "")
	var after tag
	if read("the tag", status, answer, &after); after != whole {
		t.Errorf("the refused writes left the tag %+v, which was %+v", after, whole)
	}

	// The body's own default of a member left out, or sent as null, comes
	// before the table's, in a new row and in one that is replaced.
	for _, of := range []struct{ method, path, body string }{
		{http.MethodPost, "tags", `{"slug":"left-out","title":"t","stage":"draft"}`},
		{http.MethodPost, "tags", `{"slug":"null","title":"t","stage":"draft","color":null,"weight":null,"shade":null}`},
		{http.MethodPut, held, `{"title":"t","stage":"draft"}`},
	} {
		status, answer := send(of.method, of.path, of.body)
		if color == "" {
			if want := unset("Tag", "color"); status != http.StatusBadRequest || !strings.Contains(string(answer), want) {
				t.Errorf("%s %s with %s answered %d, want 400 for %q: %s", of.method, of.path, of.body, status, want, answer)
			}
			continue
		}
		var got tag
		read(of.method+" "+of.path, status, answer, &got)
		if want := (tag{Slug: got.Slug, Title: "t", Stage: "draft", Color: color, Shade: "dark", Weight: 1}); got != want {
			t.Errorf("%s %s with %s wrote %+v, want %+v", of.method, of.path, of.body, got, want)
		}
	}

	// An empty title is a value, which a row may hold.
	status, answer = send(http.MethodPost, "memos", `{"title":""}`)
	read("a memo with an empty title", status, answer, &memo{})
}

// nullsServeWithGo builds and starts the generated Go server of root, and
// returns its address.
func nullsServeWithGo(t *testing.T, root string) string {
	t.Helper()
	dir := APIDir(root, nullsAPI)
	batchOpSDKFile(t, filepath.Join(dir, "serve", "main.go"), nullsServeGo)
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	batchOpSDKCommand(t, dir, env, "go", "mod", "tidy")
	batchOpSDKCommand(t, dir, env, "go", "vet", "./...")
	program := filepath.Join(t.TempDir(), "serve")
	batchOpSDKCommand(t, dir, env, "go", "build", "-o", program, "./serve")
	return nullsServe(t, root, program)
}

// nullsServeWithRust is nullsServeWithGo of the generated Rust server.
func nullsServeWithRust(t *testing.T, root string) string {
	t.Helper()
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the generated Rust server")
	}
	lock, err := os.ReadFile(filepath.Join(testpaths.Local(t).HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("the HTTP runtime's lockfile: %v", err)
	}
	api, dir := APIDir(root, nullsAPI), filepath.Join(root, "server", "nulls")
	ptRoutesWrite(t, dir, map[string]string{
		"Cargo.toml":  fmt.Sprintf(nullsServeManifest, naming.Default().RustAPICrate(nullsAPI), filepath.ToSlash(api)),
		"Cargo.lock":  string(lock),
		"src/main.rs": nullsServeRust,
	})
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(root, "target")
	}
	env := []string{"CARGO_TARGET_DIR=" + target}
	batchOpSDKCommand(t, api, env, cargo, "clippy", "--quiet", "--", "-D", "warnings")
	batchOpSDKCommand(t, dir, env, cargo, "clippy", "--quiet", "--", "-D", "warnings")
	batchOpSDKCommand(t, dir, env, cargo, "build", "--quiet")
	return nullsServe(t, root, filepath.Join(target, "debug", "nulls-serve"))
}

// nullsServe runs program over a new SQLite file until the test ends, and
// returns the URL it writes that it listens on.
func nullsServe(t *testing.T, root, program string) string {
	t.Helper()
	cmd := exec.Command(program, filepath.Join(SQLDir(root, nullsDB), SQLiteSubdir, "create.sql"), filepath.Join(t.TempDir(), "cards.sqlite"))
	cmd.Env = append(cmd.Environ(), "CARD_FIELD_KEYS=AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=", "FIXTURE_NULLS_DB_DATABASE_URL=sqlite::memory:")
	var failed strings.Builder
	cmd.Stderr = &failed
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	address, readErr := bufio.NewReader(out).ReadString('\n')
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	if readErr != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("the server did not start: %v\n%s", readErr, failed.String())
	}
	return "http://" + strings.TrimSpace(address)
}

// nullsServeManifest is the Rust server program's Cargo.toml, given the API
// crate's name and its directory.
const nullsServeManifest = `# Serves the generated Rust server of fixture-nulls-api (#1260).
[package]
name = "nulls-serve"
version = "0.0.0"
edition = "2021"
publish = false

[dependencies]
async-trait = "0.1.89"
axum = "0.8.9"
http = "1"
tokio = { version = "1.52.2", features = ["macros", "net", "rt-multi-thread"] }
api = { package = %q, path = %q }

# Its own workspace, so no manifest above the test's directory claims it.
[workspace]
`
