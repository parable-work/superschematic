package generator

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/pgtest"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// The Collaborative fixture on a Go server (#1169): fixture-collaborative-api,
// whose @behaviorOperations set serves the Collaborative operations of
// fixture-collaborative-db's Note, the draft's stream among them, on the
// server fixture-collaborative-go-stack deploys it to.
const (
	collaborativeGoDB    = "fixture-collaborative-db"
	collaborativeGoAPI   = "fixture-collaborative-api"
	collaborativeGoStack = "fixture-collaborative-go-stack"
)

// buildCollaborativeGoStack builds the Collaborative fixture with its API on
// a Go server over Postgres into repoRoot's output root, which it returns.
func buildCollaborativeGoStack(t *testing.T, repoRoot string) string {
	t.Helper()
	outputRoot := filepath.Join(repoRoot, "schemas", "dist")
	schemas := map[string]*ir.Schema{}
	configs := map[string]*schemaconfig.SchemaConfig{}
	for name, dir := range map[string]string{collaborativeGoDB: tsFixtures, collaborativeGoAPI: tsFixtures, collaborativeGoStack: depsFixtures} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		schemas[name], configs[name] = schema, cfg
	}
	enabled := map[string]any{"enabled": true}
	db := *configs[collaborativeGoDB]
	db.Outputs = map[string]any{"types": map[string]any{"go": enabled}, "sql": map[string]any{"dialects": []any{"postgres"}}}
	configs[collaborativeGoDB] = &db
	api := *configs[collaborativeGoAPI]
	api.Outputs = map[string]any{"types": map[string]any{"go": enabled}, "api": map[string]any{"enabled": true, "language": "GO"}}
	// A Go server authenticates its table operation's caller through the
	// implementation's AuthMiddleware, which a public API's takes.
	api.Public = true
	configs[collaborativeGoAPI] = &api
	for _, service := range []string{collaborativeGoDB, collaborativeGoAPI, collaborativeGoStack} {
		if _, err := Run(schemas[service], configs[service], Options{
			OutputRoot:     outputRoot,
			Paths:          testpaths.Local(t),
			Naming:         naming.Default(),
			Clock:          codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			RepositoryRoot: repoRoot,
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
	return outputRoot
}

// collaborativeGoScaffoldAuth is the scaffold's AuthMiddleware, which
// refuses everyone; collaborativeGoAuth takes its place: a bearer token is
// the principal it names, "Bearer ada" ada.
const (
	collaborativeGoScaffoldAuth = `		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			api.RespondError(w, r, http.StatusUnauthorized, "Authentication required")
		})`
	collaborativeGoAuth = `		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok || token == "" {
				api.RespondError(w, r, http.StatusUnauthorized, "Authentication required")
				return
			}
			next.ServeHTTP(w, r.WithContext(api.ContextWithPrincipalID(r.Context(), token)))
		})`
)

// collaborativeGoProbe makes and drops the test's schema, with the
// database's tables, from the server's module, which requires pgx:
// "setup <schema> <create.sql>" and "drop <schema>".
const collaborativeGoProbe = `package main

import (
	"context"
	"fmt"
	"os"

	"github.com/jackc/pgx/v5"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv("PROBE_DATABASE_URL"))
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	switch args[0] {
	case "setup":
		ddl, err := os.ReadFile(args[2])
		if err != nil {
			return err
		}
		if _, err := conn.Exec(ctx, "CREATE SCHEMA "+args[1]); err != nil {
			return err
		}
		if _, err := conn.Exec(ctx, "SET search_path TO "+args[1]+", public"); err != nil {
			return err
		}
		_, err = conn.Exec(ctx, string(ddl))
		return err
	case "drop":
		_, err := conn.Exec(ctx, "DROP SCHEMA "+args[1]+" CASCADE")
		return err
	}
	return fmt.Errorf("unknown command %q", args[0])
}
`

// collaborativeGoUpdate is a Loro update, base64, that inserts "Shared " at
// the start of the title text of a document with no history: merged into a
// note's draft, its title stays a string, so it commits (the TypeScript
// server's test's tsCollaborativeUpdate).
const collaborativeGoUpdate = "bG9ybwAAAAAAAAAAAAAAAFKCnnkABEQABwAHARABBwAAAAAAAAABAQAAAAAABQEAAAEABgEEAQIAAAYFdGl0bGUADgEEAgEAAgEAAgEFAgEHAAgHU2hhcmVkIA=="

// TestGoCollaborativeServerPublishesSignals (#1169), the Go server's half of
// servergen's TestTypeScriptCollaborativeServerPublishesSignals: a Go
// server whose database has a subscription hub, for the Collaborative
// draft's stream, and a table whose behavior sends signals gives its ORM's
// OnBehaviorSignals the hub's publish, so the signals a committed
// transaction sent reach the streams open on the row. The server runs over
// the Postgres behaviorServerDatabaseEnv names, in a schema of its own: a
// note's draft held open as a stream is sent event: signal with presence
// after another editor's send-presence, which writes no row, and with
// draftCommitted after an apply-update that commits; a send-presence the
// core refuses, whose transaction rolls back, sends none. It skips without
// the database or the core's archive, and in -short mode.
func TestGoCollaborativeServerPublishesSignals(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Go Collaborative server in -short mode")
	}
	dsn := os.Getenv(behaviorServerDatabaseEnv)
	if dsn == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the Go Collaborative server against Postgres")
	}
	repoRoot := testpaths.TempDir(t)
	outputRoot := buildCollaborativeGoStack(t, repoRoot)
	serverDir := servergen.ServerDir(outputRoot, collaborativeGoStack, collaborativeGoAPI)
	main, err := os.ReadFile(filepath.Join(serverDir, servergen.MainFile))
	if err != nil {
		t.Fatal(err)
	}
	if want := "subscribe.PublishBehaviorSignals(fixtureCollaborativeDbSubscriptions, published)"; !strings.Contains(string(main), want) {
		t.Fatalf("main.go publishes no behavior signals (%s):\n%s", want, main)
	}
	implFile := filepath.Join(naming.Default().GoImplementationDir(repoRoot, collaborativeGoAPI), "implementation.go")
	impl, err := os.ReadFile(implFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(impl), collaborativeGoScaffoldAuth) {
		t.Fatalf("the scaffold's AuthMiddleware is not the one the test replaces:\n%s", impl)
	}
	written := strings.Replace(string(impl), collaborativeGoScaffoldAuth, collaborativeGoAuth, 1)
	written = strings.Replace(written, "import (\n\t\"net/http\"\n", "import (\n\t\"net/http\"\n\t\"strings\"\n", 1)
	if err := os.WriteFile(implFile, []byte(written), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(serverDir, "probe"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(serverDir, "probe", "main.go"), []byte(collaborativeGoProbe), 0o644); err != nil {
		t.Fatal(err)
	}
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	bin := t.TempDir()
	goIn(t, serverDir, env, "mod", "tidy")
	goIn(t, serverDir, env, "vet", ".", "./probe")
	goIn(t, serverDir, env, "build", "-o", filepath.Join(bin, "server"), ".")
	goIn(t, serverDir, env, "build", "-o", filepath.Join(bin, "probe"), "./probe")

	// The database's tables, in a schema of the test's own.
	probe := func(args ...string) {
		t.Helper()
		cmd := exec.Command(filepath.Join(bin, "probe"), args...)
		cmd.Env = append(os.Environ(), "PROBE_DATABASE_URL="+dsn)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("probe %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	schema := fmt.Sprintf("collaborative_go_%d", time.Now().UnixNano())
	createSQL := filepath.Join(t.TempDir(), "create.sql")
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, collaborativeGoDB), "create.sql"), createSQL)
	probe("setup", schema, createSQL)
	t.Cleanup(func() { probe("drop", schema) })

	port := freeLocalPort(t)
	base := "http://127.0.0.1:" + port
	output := &syncBuffer{}
	server := exec.Command(filepath.Join(bin, "server"))
	server.Env = append(os.Environ(), "PORT="+port, "FIXTURE_COLLABORATIVE_DB_DATABASE_URL="+withSearchPath(t, dsn, schema))
	server.Stdout, server.Stderr = output, output
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Process.Kill(); _, _ = server.Process.Wait() })
	for deadline := time.Now().Add(30 * time.Second); ; {
		if status, _ := httpGet(base + "/readyz"); status == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the server is not ready within 30s:\n%s", output.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
	call := func(token, method, path, body string, into any) int {
		t.Helper()
		req, err := http.NewRequest(method, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		answer, _ := io.ReadAll(resp.Body)
		if into != nil {
			if resp.StatusCode/100 != 2 {
				t.Fatalf("%s %s = %d: %s\n%s", method, path, resp.StatusCode, answer, output.String())
			}
			if err := json.Unmarshal(answer, into); err != nil {
				t.Fatalf("%s %s answered %s: %v", method, path, answer, err)
			}
		}
		return resp.StatusCode
	}

	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	call("ada", http.MethodPost, "/api/notes", `{"title": "first", "content": null}`, &created)
	if created.Data.ID == "" {
		t.Fatal("createNote answered no id")
	}
	row := "/api/note/" + created.Data.ID + "/collaborative"

	// Ada holds the draft open.
	req, err := http.NewRequest(http.MethodGet, base+row+"/draft", nil)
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
		t.Fatalf("GET %s/draft = %d %s: %s\n%s", row, resp.StatusCode, resp.Header.Get("Content-Type"), answer, output.String())
	}
	type event struct{ name, data string }
	events := make(chan event, 64)
	go func() {
		defer close(events)
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
		var e event
		for scanner.Scan() {
			line := scanner.Text()
			switch {
			case line == "":
				if e.name != "" || e.data != "" {
					events <- e
				}
				e = event{}
			case strings.HasPrefix(line, "event:"):
				e.name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				e.data += strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			}
		}
	}()
	var seen []event
	next := func(what string, match func(event) bool) event {
		t.Helper()
		timeout := time.After(15 * time.Second)
		for {
			select {
			case e, ok := <-events:
				if !ok {
					t.Fatalf("the draft's stream ended before %s, after %+v\n%s", what, seen, output.String())
				}
				seen = append(seen, e)
				if match(e) {
					return e
				}
			case <-timeout:
				t.Fatalf("the draft's stream sent no %s, only %+v\n%s", what, seen, output.String())
			}
		}
	}
	next("draft", func(e event) bool { return e.name == "data" })

	// A send-presence the core refuses, its clientId empty, rolls back and
	// sends nothing; Bob's cursor then reaches Ada, though presence writes
	// no row.
	if status := call("bob", http.MethodPost, row+"/send-presence", `{"clientId": "", "state": {"cursor": 1}}`, nil); status/100 == 2 {
		t.Fatalf("a send-presence with an empty clientId = %d, want it refused", status)
	}
	var presence struct {
		Data struct {
			Sent bool `json:"sent"`
		} `json:"data"`
	}
	call("bob", http.MethodPost, row+"/send-presence", `{"clientId": "b-1", "state": {"cursor": 9}}`, &presence)
	signal := next("presence signal", func(e event) bool { return e.name == "signal" })
	var sent struct {
		UseID string `json:"useId"`
		Name  string `json:"name"`
		Data  struct {
			ClientID string         `json:"clientId"`
			State    map[string]any `json:"state"`
		} `json:"data"`
		Ephemeral bool `json:"ephemeral"`
	}
	if err := json.Unmarshal([]byte(signal.data), &sent); err != nil {
		t.Fatalf("the signal's data %s: %v", signal.data, err)
	}
	if sent.UseID != "Collaborative" || sent.Name != "presence" || !sent.Ephemeral || sent.Data.ClientID != "b-1" || sent.Data.State["cursor"] != float64(9) {
		t.Errorf("the stream's first signal = %s, want Bob's presence, ephemeral, and none from the refused one", signal.data)
	}

	// Bob's edit commits, and the stream is told.
	var applied struct {
		Data struct {
			Committed bool `json:"committed"`
		} `json:"data"`
	}
	call("bob", http.MethodPost, row+"/apply-update", `{"update": "`+collaborativeGoUpdate+`", "clientId": "b-1"}`, &applied)
	if !applied.Data.Committed {
		t.Fatalf("apply-update did not commit: %+v", applied.Data)
	}
	committed := next("draftCommitted signal", func(e event) bool {
		return e.name == "signal" && strings.Contains(e.data, `"draftCommitted"`)
	})
	if !strings.Contains(committed.data, `"committedBy":"bob"`) {
		t.Errorf("the draftCommitted signal = %s, want it committed by bob", committed.data)
	}
}
