package servergen_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// The TypeScript Collaborative fixture (#697, #1169):
// fixture-collaborative-api, whose @behaviorOperations set serves the
// Collaborative operations of fixture-collaborative-db's Note, the draft's
// stream among them, and makes notes with a table operation, and
// collaborative-ts-stack, which serves it from its default server on the
// local target.
const (
	tsCollaborativeStack = "collaborative-ts-stack"
	tsCollaborativeAPI   = "fixture-collaborative-api"
	tsCollaborativeDB    = "fixture-collaborative-db"
	// tsCollaborativeGoldenRoot holds the server's main.ts as the output
	// root lays it out.
	tsCollaborativeGoldenRoot = "testdata/golden/behaviors/typescript-collaborative"
)

// tsCollaborativeOrder is the order a build-all builds the fixture in.
var tsCollaborativeOrder = []string{tsCollaborativeDB, tsCollaborativeAPI, tsCollaborativeStack}

// loadTypeScriptCollaborativeFixture loads the fixture with the core
// registry and stacktest's fake target, the configs narrowed to what the
// TypeScript server reads: the database's TypeScript types and Postgres
// DDL, with the Go types a DB service always generates, and the API's
// TypeScript types and server.
func loadTypeScriptCollaborativeFixture(t *testing.T) fixture {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), &stacktest.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	for _, name := range tsCollaborativeOrder {
		root := tsBehaviorsServicesRoot
		if name == tsCollaborativeStack {
			root = tsBehaviorsStackRoot
		}
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(root, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		f.schemas[name], f.configs[name] = schema, cfg
	}
	enabled := map[string]any{"enabled": true}
	f.configs[tsCollaborativeDB].Outputs = map[string]any{
		"types": map[string]any{"go": enabled, "typescript": enabled},
		"sql":   map[string]any{"dialects": []any{"postgres"}},
	}
	f.configs[tsCollaborativeAPI].Outputs = map[string]any{
		"types": map[string]any{"typescript": enabled},
		"api":   map[string]any{"enabled": true, "language": "TYPESCRIPT"},
	}
	return f
}

// tsCollaborativeAuthenticator takes the place of the scaffold's, which
// establishes no one: a bearer token is the subject of the signed-in user
// it names, "Bearer ada" ada. The implementation's operations are the
// table's and the behaviors', which the router runs through Deps.orm.
const (
	tsCollaborativeScaffoldAuthenticator = "export const authenticate: AuthenticatorFactory = () => async () => null;"
	tsCollaborativeAuthenticator         = "export const authenticate: AuthenticatorFactory = () => async ctx =>\n  ctx.bearerToken ? { subject: ctx.bearerToken, kind: 'user', permissions: [] } : null;"
)

// tsCollaborativeUpdate is a Loro update, base64, that inserts "Shared "
// at the start of the title text of a document with no history (peer 7),
// as loro 1.20's LoroDoc::export(ExportMode::updates) writes it: merged
// into a note's draft, its title stays a string, so it commits.
const tsCollaborativeUpdate = "bG9ybwAAAAAAAAAAAAAAAFKCnnkABEQABwAHARABBwAAAAAAAAABAQAAAAAABQEAAAEABgEEAQIAAAYFdGl0bGUADgEEAgEAAgEAAgEFAgEHAAgHU2hhcmVkIA=="

// sseEvent is one event of a text/event-stream: its name and its data.
// A comment line is one too, named sseComment.
type sseEvent struct {
	name, data string
}

// sseComment names the sseEvent readEvents sends for a comment line.
const sseComment = ":"

// tsQuietStreamHold is how long the test holds a stream open with nothing
// to report: longer than a generated TypeScript server's idle timeout.
const tsQuietStreamHold = 12 * time.Second

// TestTypeScriptCollaborativeServerPublishesSignals (#1169): a TypeScript
// server whose database has a subscription hub, for the Collaborative
// draft's stream, and a table whose behavior emits signals opens that
// database's repositories with onBehaviorSignals: behaviorSignalHook(hub),
// so the signals a committed transaction emitted reach the streams open on
// the row. main.ts is held to a golden. Outside -short mode, with
// SUPERSCHEMATIC_IDENTITY_TEST_DATABASE_URL (or the ORM's) set, the server
// runs under Bun over Postgres: a note's draft held open as a stream stays
// open while nothing happens for longer than Bun's idle timeout, sent
// keepalive comments, and is sent event: signal with presence after another editor's send-presence,
// which writes no row, and with draftCommitted after an apply-update that
// commits. Regenerate with:
//
//	go test ./internal/generator/servergen -run TestTypeScriptCollaborativeServerPublishesSignals -update
func TestTypeScriptCollaborativeServerPublishesSignals(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadTypeScriptCollaborativeFixture(t)
	f.build(t, repoRoot, tsBehaviorsFakePaths(repoRoot), tsCollaborativeOrder...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	dir := servergen.ServerDir(out, tsCollaborativeStack, tsCollaborativeAPI)
	compareGoldens(t, tsCollaborativeGoldenRoot, map[string]string{
		filepath.Join("server", tsCollaborativeStack, tsCollaborativeAPI, servergen.TypeScriptMainFile): filepath.Join(dir, servergen.TypeScriptMainFile),
	})
	main, err := os.ReadFile(filepath.Join(dir, servergen.TypeScriptMainFile))
	if err != nil {
		t.Fatal(err)
	}
	if want := "onBehaviorSignals: behaviorSignalHook(fixtureCollaborativeDbSubscriptions)"; !strings.Contains(string(main), want) {
		t.Errorf("main.ts opens the repositories without publishing their signals (%s):\n%s", want, main)
	}
	if testing.Short() {
		return
	}

	postgres := os.Getenv(identityDatabaseEnv)
	if postgres == "" {
		postgres = os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	}
	if postgres == "" {
		t.Skipf("set %s to run the Collaborative TypeScript server against Postgres", identityDatabaseEnv)
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths := testpaths.Local(t)
	installTypeScriptRuntime(t, bun, paths)
	testpaths.BuildRulesPackage(t, bun, paths)
	realRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f = loadTypeScriptCollaborativeFixture(t)
	f.build(t, realRoot, paths, tsCollaborativeOrder...)
	realOut := filepath.Join(realRoot, "schemas", "dist")
	impl := naming.Default().TypeScriptImplementationDir(realRoot, tsCollaborativeAPI)
	scaffold, err := os.ReadFile(filepath.Join(impl, "index.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(scaffold), tsCollaborativeScaffoldAuthenticator) {
		t.Fatalf("the scaffold has no %s:\n%s", tsCollaborativeScaffoldAuthenticator, scaffold)
	}
	written := strings.Replace(string(scaffold), tsCollaborativeScaffoldAuthenticator, tsCollaborativeAuthenticator, 1)
	if err := os.WriteFile(filepath.Join(impl, "index.ts"), []byte(written), 0o644); err != nil {
		t.Fatal(err)
	}
	install := exec.Command(bun, "install")
	install.Dir = realOut
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, output))
	}
	server := servergen.ServerDir(realOut, tsCollaborativeStack, tsCollaborativeAPI)
	tsc := filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc")
	for _, pkg := range []string{server, impl} {
		check := exec.Command(tsc, "--noEmit", "-p", "tsconfig.json")
		check.Dir = pkg
		if output, err := check.CombinedOutput(); err != nil {
			t.Fatalf("tsc in %s: %v\n%s", pkg, err, output)
		}
	}

	databaseURL := identitySchemaTS(t, bun, server, postgres, filepath.Join(generator.SQLDir(realOut, tsCollaborativeDB), "create.sql"))
	s := bunServer(t, bun, server, "FIXTURE_COLLABORATIVE_DB_DATABASE_URL="+databaseURL)

	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	callJSON(t, s, "ada", http.MethodPost, "/api/notes", `{"title": "first", "content": null}`, &created)
	if created.Data.ID == "" {
		t.Fatal("createNote answered no id")
	}
	row := "/api/note/" + created.Data.ID + "/collaborative"

	// Ada holds the draft open.
	req, err := http.NewRequest(http.MethodGet, s.base+row+"/draft", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer ada")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		answer, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET %s/draft = %d %s: %s\n%s", row, resp.StatusCode, resp.Header.Get("Content-Type"), answer, s.out.String())
	}
	events := make(chan sseEvent, 64)
	go readEvents(resp.Body, events)
	var seen []sseEvent
	next := func(what string, match func(sseEvent) bool) sseEvent {
		t.Helper()
		timeout := time.After(15 * time.Second)
		for {
			select {
			case event, ok := <-events:
				if !ok {
					t.Fatalf("the draft's stream ended before %s, after %+v\n%s", what, seen, s.out.String())
				}
				seen = append(seen, event)
				if match(event) {
					return event
				}
			case <-timeout:
				t.Fatalf("the draft's stream sent no %s, only %+v\n%s", what, seen, s.out.String())
			}
		}
	}
	next("draft", func(e sseEvent) bool { return e.name == "data" })

	// Nothing happens for longer than the server's idle timeout (Bun's,
	// 10 seconds): the stream, sent keepalive comments, stays open.
	quiet := time.After(tsQuietStreamHold)
	for held := false; !held; {
		select {
		case event, ok := <-events:
			if !ok {
				t.Fatalf("the quiet draft's stream ended within %s, after %+v\n%s", tsQuietStreamHold, seen, s.out.String())
			}
			seen = append(seen, event)
		case <-quiet:
			held = true
		}
	}
	if !slices.ContainsFunc(seen, func(e sseEvent) bool { return e.name == sseComment }) {
		t.Errorf("the quiet draft's stream sent no keepalive comment in %s, only %+v", tsQuietStreamHold, seen)
	}

	// Bob's cursor reaches Ada, though presence writes no row.
	var presence struct {
		Data struct {
			Sent bool `json:"sent"`
		} `json:"data"`
	}
	callJSON(t, s, "bob", http.MethodPost, row+"/send-presence", `{"clientId": "b-1", "state": {"cursor": 9}}`, &presence)
	signal := next("presence signal", func(e sseEvent) bool { return e.name == "signal" })
	var sent struct {
		Name string `json:"name"`
		Data struct {
			ClientID string         `json:"clientId"`
			State    map[string]any `json:"state"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(signal.data), &sent); err != nil {
		t.Fatalf("the signal's data %s: %v", signal.data, err)
	}
	if sent.Name != "presence" || sent.Data.ClientID != "b-1" || sent.Data.State["cursor"] != float64(9) {
		t.Errorf("the stream's signal = %s, want Bob's presence", signal.data)
	}

	// Bob's edit commits, and the stream is told.
	var applied struct {
		Data struct {
			Committed bool           `json:"committed"`
			Values    map[string]any `json:"values"`
		} `json:"data"`
	}
	callJSON(t, s, "bob", http.MethodPost, row+"/apply-update", `{"update": "`+tsCollaborativeUpdate+`", "clientId": "b-1"}`, &applied)
	if !applied.Data.Committed {
		t.Fatalf("apply-update did not commit: %+v", applied.Data)
	}
	committed := next("draftCommitted signal", func(e sseEvent) bool {
		return e.name == "signal" && strings.Contains(e.data, `"draftCommitted"`)
	})
	if !strings.Contains(committed.data, `"committedBy":"bob"`) {
		t.Errorf("the draftCommitted signal = %s, want it committed by bob", committed.data)
	}
	resp.Body.Close()
	s.stop(t)
}

// readEvents sends each event body holds to events, and closes events when
// body ends.
func readEvents(body io.Reader, events chan<- sseEvent) {
	defer close(events)
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	var event sseEvent
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			if event.name != "" || event.data != "" {
				events <- event
			}
			event = sseEvent{}
		case strings.HasPrefix(line, ":"):
			events <- sseEvent{name: sseComment, data: strings.TrimSpace(strings.TrimPrefix(line, ":"))}
		case strings.HasPrefix(line, "event:"):
			event.name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			event.data += strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		}
	}
	if err := scanner.Err(); err != nil {
		events <- sseEvent{name: "error", data: err.Error()}
	}
}
