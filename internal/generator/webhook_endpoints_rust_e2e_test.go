package generator

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

const webhookRustStack = "webhook-rust-stack"

// The API's implementation, which names its callers, and the test's probe: a
// program beside the server's, over the same runtime.
var (
	//go:embed testdata/webhook-endpoints-rust/implementation.rs
	webhookRustImplementation string
	//go:embed testdata/webhook-endpoints-rust/probe.rs
	webhookRustProbe string
	//go:embed testdata/webhook-endpoints-rust/probe_sqlite.rs
	webhookRustProbeSQLite string
	//go:embed testdata/webhook-endpoints-rust/probe_postgres.rs
	webhookRustProbePostgres string
)

// webhookRustBuildStack returns a function that builds the webhook endpoints'
// fixtures (#821) and a stack that deploys their API with a Rust server and
// the notifier's worker, below repoRoot, and answers the outputs' root. The
// stack is built again once the implementation is written, which it mirrors.
// For a server on a SQLite file the database lists that dialect first.
func webhookRustBuildStack(t *testing.T, repoRoot string, sqlite bool) (outputRoot string, build func(services ...string)) {
	t.Helper()
	outputRoot = filepath.Join(repoRoot, "schemas", "dist")
	stackDir := filepath.Join(t.TempDir(), webhookRustStack)
	for file, text := range map[string]string{
		"schema.config.yaml": "name: " + webhookRustStack + "\nkind: Stack\noutputs: {}\n",
		"src/stack.schema.yaml": `kind: Stack
types:
  WebhookRust:
    name: WebhookRust
    role: EmbeddedStruct
    stack:
      deploy:
        - { name: ` + webhookEndpointsAPI + `, kind: API }
`,
	} {
		path := filepath.Join(stackDir, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	change := func(db, api *schemaconfig.SchemaConfig) {
		// Its implementation authenticates its callers.
		api.Public = true
		api.Outputs["api"].(map[string]any)["language"] = APILanguageRust
		if sqlite {
			db.Outputs["sql"].(map[string]any)["dialects"] = []any{"sqlite", "postgres"}
		}
	}
	load := func(name string) (*ir.Schema, *schemaconfig.SchemaConfig, error) {
		if name == webhookRustStack {
			return loader.LoadServiceWithConfig(stackDir)
		}
		schema, cfg := webhookEndpointsLoad(t, name, change)
		return schema, cfg, nil
	}
	return outputRoot, func(services ...string) {
		t.Helper()
		for _, service := range services {
			schema, cfg, err := load(service)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Run(schema, cfg, Options{
				OutputRoot:     outputRoot,
				Paths:          testpaths.Local(t),
				Naming:         naming.Default(),
				Clock:          codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
				RepositoryRoot: repoRoot,
				LoadDependency: func(name string) (*ir.Schema, error) {
					schema, _, err := load(name)
					return schema, err
				},
				DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
					_, cfg, err := load(name)
					return cfg, err == nil
				},
				LoadDependencyConfig: func(name string) (*schemaconfig.SchemaConfig, error) {
					_, cfg, err := load(name)
					return cfg, err
				},
			}); err != nil {
				t.Fatalf("run %s: %v", service, err)
			}
		}
	}
}

// webhookRustServer is the generated server and the notifier's worker, running
// over a database.
type webhookRustServer struct {
	t        *testing.T
	base     string
	bin      string
	database string
	output   *syncBuffer
}

// webhookRustStart builds the stack's programs, makes the database and runs
// them over it. dsn is the Postgres to use, "" for a SQLite file.
func webhookRustStart(t *testing.T, dsn string) *webhookRustServer {
	t.Helper()
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the Rust server's webhook endpoints end to end")
	}
	repoRoot := testpaths.TempDir(t)
	outputRoot, build := webhookRustBuildStack(t, repoRoot, dsn == "")
	build(webhookEndpointsDB, webhookEndpointsAPI, webhookRustStack)
	write := func(path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(naming.Default().RustImplementationDir(repoRoot, webhookEndpointsAPI), rustrestgen.ImplementationLib), webhookRustImplementation)
	build(webhookRustStack)
	database := webhookRustProbePostgres
	if dsn == "" {
		database = webhookRustProbeSQLite
	}
	probe := filepath.Join(servergen.ServerDir(outputRoot, webhookRustStack, webhookEndpointsAPI), "src", "bin", "probe")
	write(filepath.Join(probe, "main.rs"), webhookRustProbe)
	write(filepath.Join(probe, "database.rs"), database)

	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(testpaths.TempDir(t), "target")
	}
	for _, args := range [][]string{
		// The server's crate, and by it the API's: the endpoints are in no
		// other.
		{"clippy", "--locked", "--package", "schemas-" + webhookRustStack + "-" + webhookEndpointsAPI + "-server", "--quiet", "--", "-D", "warnings"},
		{"build", "--locked", "--workspace", "--quiet"},
	} {
		cmd := exec.Command(cargo, args...)
		cmd.Dir = outputRoot
		cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("cargo %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	s := &webhookRustServer{t: t, bin: filepath.Join(target, "debug"), output: &syncBuffer{}}

	sqlDir := SQLDir(outputRoot, webhookEndpointsDB)
	if dsn == "" {
		s.database = "sqlite:" + filepath.Join(t.TempDir(), "tickets.sqlite")
		s.probe("run", filepath.Join(sqlDir, SQLiteSubdir, "create.sql"))
	} else {
		schema := fmt.Sprintf("webhook_rust_%d", time.Now().UnixNano())
		s.database = dsn
		s.probe("query", "CREATE SCHEMA "+schema)
		t.Cleanup(func() {
			s.database = dsn
			s.probe("query", "DROP SCHEMA "+schema+" CASCADE")
		})
		create := filepath.Join(t.TempDir(), "create.sql")
		pgtest.WriteCreateSQL(t, filepath.Join(sqlDir, "create.sql"), create)
		separator := "?"
		if strings.Contains(dsn, "?") {
			separator = "&"
		}
		s.database = dsn + separator + "options=-csearch_path%3D" + schema + "%2Cpublic"
		s.probe("run", create)
	}

	port := freeLocalPort(t)
	s.base = "http://127.0.0.1:" + port
	for _, program := range []string{webhookEndpointsAPI, webhookEndpointsAPI + "-notify"} {
		cmd := exec.Command(filepath.Join(s.bin, program))
		cmd.Env = append(os.Environ(),
			"PORT="+port,
			"FIXTURE_WEBHOOK_ENDPOINTS_DB_DATABASE_URL="+s.database,
			"WEBHOOK_ENDPOINTS_FIELD_KEYS="+durableFieldKeys,
			// The policy admits the test's receivers, on 127.0.0.1 over
			// plain HTTP, and nothing else internal.
			"MCP_WEBHOOK_ALLOW_CIDRS=127.0.0.1/32",
			"MCP_WEBHOOK_ALLOW_HTTP=true",
		)
		cmd.Stdout, cmd.Stderr = s.output, s.output
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	}
	s.eventually("the server is ready", func() bool { status, _ := httpGet(s.base + "/readyz"); return status == http.StatusOK })
	return s
}

func (s *webhookRustServer) probe(args ...string) string {
	s.t.Helper()
	cmd := exec.Command(filepath.Join(s.bin, "probe"), args...)
	cmd.Env = append(os.Environ(), "PROBE_DATABASE_URL="+s.database)
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.t.Fatalf("probe %s: %v\n%s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

// query is a query's rows, each value as text and a null as nil.
func (s *webhookRustServer) query(sql string) []map[string]any {
	s.t.Helper()
	var rows []map[string]any
	if err := json.Unmarshal([]byte(s.probe("query", sql)), &rows); err != nil {
		s.t.Fatal(err)
	}
	return rows
}

func (s *webhookRustServer) eventually(what string, done func() bool) {
	s.t.Helper()
	for deadline := time.Now().Add(60 * time.Second); !done(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			s.t.Fatalf("not within a minute: %s\n%s", what, s.output.String())
		}
	}
}

// send is a request as who, "" for no one: its status, and its body's data,
// or the problem.
func (s *webhookRustServer) send(who, method, path string, body any) (int, any) {
	s.t.Helper()
	var reader io.Reader
	if body != nil {
		text, err := json.Marshal(body)
		if err != nil {
			s.t.Fatal(err)
		}
		reader = strings.NewReader(string(text))
	}
	req, err := http.NewRequest(method, s.base+"/api/"+path, reader)
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if who != "" {
		req.Header.Set("Authorization", "Bearer "+who)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	text, err := io.ReadAll(resp.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	// The MCP endpoint may answer as a stream of one event.
	if event, ok := strings.CutPrefix(string(text), "event: message\ndata: "); ok {
		text = []byte(event)
	}
	var answer map[string]any
	if err := json.Unmarshal(text, &answer); err != nil {
		s.t.Fatalf("%s %s answered %d %s", method, path, resp.StatusCode, text)
	}
	if data, ok := answer["data"]; ok {
		return resp.StatusCode, data
	}
	return resp.StatusCode, answer
}

// do is send of a request that is answered 200 with an object.
func (s *webhookRustServer) do(who, method, path string, body any) map[string]any {
	s.t.Helper()
	status, answer := s.send(who, method, path, body)
	object, ok := answer.(map[string]any)
	if status != http.StatusOK || !ok {
		s.t.Fatalf("%s %s as %s = %d %v\n%s", method, path, who, status, answer, s.output.String())
	}
	return object
}

// refused checks that a request is answered status, with the problem code the
// services name, and answers the problem.
func (s *webhookRustServer) refused(who, method, path string, body any, status int) map[string]any {
	s.t.Helper()
	got, answer := s.send(who, method, path, body)
	problem, _ := answer.(map[string]any)
	code := map[int]string{http.StatusBadRequest: "bad_request", http.StatusUnauthorized: "unauthorized", http.StatusForbidden: "forbidden", http.StatusNotFound: "not_found", http.StatusConflict: "conflict"}[status]
	if got != status || (problem["code"] != nil && problem["code"] != code) {
		s.t.Errorf("%s %s as %q = %d %v, want %d %s", method, path, who, got, answer, status, code)
	}
	return problem
}

// items are a list's, as who reads it.
func (s *webhookRustServer) items(who, path string) []map[string]any {
	s.t.Helper()
	out := []map[string]any{}
	for _, item := range s.do(who, http.MethodGet, path, nil)["items"].([]any) {
		out = append(out, item.(map[string]any))
	}
	return out
}

// TestWebhookRustServerServesTheEndpoints runs the generated Rust server of an
// API that serves webhook endpoints (#821), and the notifier's worker, on
// SQLite and on the Postgres behaviorServerDatabaseEnv names. Another system
// registers a URL over REST; a change of a ticket raises its @event, which
// reaches the URL signed, as the runtime's verifier says; and the endpoint's
// owner reads the delivery, rotates the secret, which signs beside the one
// before it, tests the endpoint and sends a delivery again. The webhook-id
// header, the body's eventId and the delivery's are one text each time, by
// which a receiver knows an event it has. A stranger finds nothing, and a
// manager stops the endpoint and reads neither its URL's path nor what it was
// sent. It needs cargo, and skips in -short mode.
func TestWebhookRustServerServesTheEndpoints(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Rust server's webhook endpoints end to end in -short mode")
	}
	t.Run("sqlite", func(t *testing.T) { webhookRustRunEndToEnd(t, webhookRustStart(t, "")) })
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv(behaviorServerDatabaseEnv)
		if dsn == "" {
			t.Skip("set " + behaviorServerDatabaseEnv + " to run the Rust server's webhook endpoints on Postgres")
		}
		webhookRustRunEndToEnd(t, webhookRustStart(t, dsn))
	})
}

func webhookRustRunEndToEnd(t *testing.T, s *webhookRustServer) {
	const get, post, patch, del = http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodDelete
	receiver := newWebhookReceiver(t, http.StatusNoContent)

	// Who may call, and what each is offered.
	s.refused("", get, "webhook-events", nil, http.StatusUnauthorized)
	s.refused("nia", get, "webhook-events", nil, http.StatusForbidden)
	for who, want := range map[string][]string{"ada": {"ticket.changed", "ticket.opened"}, "mel": {}} {
		_, answer := s.send(who, get, "webhook-events", nil)
		list, _ := answer.([]any)
		names := []string{}
		for _, event := range list {
			names = append(names, event.(map[string]any)["name"].(string))
		}
		if !slices.Equal(names, want) {
			t.Errorf("%s may receive %v, want %v", who, answer, want)
		}
	}
	problem := s.refused("ada", post, "webhook-endpoints", map[string]any{"event": "ticket.changed", "url": "http://10.0.0.7/in"}, http.StatusBadRequest)
	if errs, _ := problem["errors"].(map[string]any); len(errs) != 1 || errs["url"] == nil {
		t.Errorf("a private URL is refused with %v, want its url named", problem)
	}

	made := s.do("ada", post, "webhook-endpoints", map[string]any{
		"event": "ticket.changed", "url": receiver.server.URL + "/in?token=hidden-token",
		"filter": map[string]any{"status": "closed"}, "description": "the billing system",
	})
	endpoint, first := made["endpoint"].(map[string]any), made["secret"].(string)
	id := endpoint["id"].(string)
	path := "webhook-endpoints/" + id
	if !strings.HasPrefix(first, "whsec_") || endpoint["status"] != "active" || endpoint["mine"] != true || endpoint["filter"].(map[string]any)["status"] != "closed" {
		t.Fatalf("the endpoint is made as %v", endpoint)
	}
	if got := s.do("ada", get, path, nil); !reflect.DeepEqual(got, endpoint) {
		t.Errorf("the endpoint reads %v, want it as it was made, %v", got, endpoint)
	}

	// deliver waits for the receiver's next POST and holds it to be signed
	// with each of secrets, in their order, and its three ids to one text.
	posts := 0
	deliver := func(what string, secrets ...string) (receivedWebhook, map[string]any) {
		t.Helper()
		posts++
		s.eventually(what+" reaches the receiver", func() bool { return len(receiver.received()) >= posts })
		hook := receiver.received()[posts-1]
		signatures := strings.Fields(hook.signature)
		if len(signatures) != len(secrets) {
			t.Fatalf("%s has the signatures %q, want %d", what, hook.signature, len(secrets))
		}
		for i, secret := range secrets {
			// The whole header, as a receiver with that secret alone reads
			// it, and the signature that is that secret's.
			for _, signature := range []string{hook.signature, signatures[i]} {
				if s.probe("verify", secret, hook.id, hook.timestamp, signature, string(hook.body)) != "true" {
					t.Errorf("%s does not verify with secret %d of %d", what, i+1, len(secrets))
				}
			}
		}
		var delivery map[string]any
		s.eventually(what+" is recorded as delivered", func() bool {
			delivery = s.items("ada", path+"/deliveries")[0]
			return delivery["state"] == "delivered"
		})
		delivery = s.do("ada", get, path+"/deliveries/"+delivery["id"].(string), nil)
		var body map[string]any
		if err := json.Unmarshal(hook.body, &body); err != nil {
			t.Fatal(err)
		}
		if hook.id == "" || body["eventId"] != hook.id || delivery["eventId"] != hook.id {
			t.Errorf("%s: webhook-id is %q, the body's eventId %v and the delivery's %v", what, hook.id, body["eventId"], delivery["eventId"])
		}
		if !reflect.DeepEqual(delivery["payload"], any(body)) {
			t.Errorf("%s: the receiver got %v and the owner reads %v", what, body, delivery["payload"])
		}
		return hook, delivery
	}
	ticket := s.do("ada", post, "tickets", map[string]any{"title": "Pump", "status": "open"})["id"].(string)
	// change waits until the notifier has bridged the event, which it reads
	// the row for as it routes it: of two changes at once both would say the
	// second.
	changes := 0
	change := func(status string) {
		t.Helper()
		s.do("ada", patch, "tickets/"+ticket, map[string]any{"status": status})
		changes++
		s.eventually("the change is in the event log", func() bool {
			return s.query("SELECT count(*) AS n FROM mcp_event_log WHERE name = 'ticket.changed'")[0]["n"] == fmt.Sprint(changes)
		})
	}

	// A change of the row, its @event, the bridge, the filter, the worker.
	change("closed")
	hook, sent := deliver("the change", first)
	var body map[string]any
	if err := json.Unmarshal(hook.body, &body); err != nil {
		t.Fatal(err)
	}
	if data, _ := body["data"].(map[string]any); body["name"] != "ticket.changed" || data["status"] != "closed" || data["title"] != "Pump" || data["id"] != ticket {
		t.Errorf("the webhook says %s", hook.body)
	}
	if sent["event"] != "ticket.changed" || sent["test"] != false || sent["endpointId"] != id {
		t.Errorf("the delivery is %v", sent)
	}

	// The filter keeps this one out: the next POST is the one after it, with
	// a signature of each secret.
	change("open")
	rotated := s.do("ada", post, path+"/rotate-secret", map[string]any{})
	second := rotated["secret"].(string)
	if second == first || rotated["endpoint"].(map[string]any)["previousSecretUntil"] == nil {
		t.Errorf("rotating answered %v", rotated["endpoint"])
	}
	change("closed")
	deliver("the change after the rotation", second, first)

	// A test, and the first delivery again: the same event, in a delivery of
	// its own.
	test := s.do("ada", post, path+"/test", nil)
	if test["event"] != "webhook.test" || test["test"] != true || test["state"] != "waiting" {
		t.Errorf("a test answered %v", test)
	}
	if hook, _ := deliver("the test", second, first); hook.id != test["eventId"] {
		t.Errorf("the test's webhook-id is %q, and it answered %v", hook.id, test)
	}
	again := s.do("ada", post, path+"/deliveries/"+sent["id"].(string)+"/redeliver", nil)
	if again["id"] == sent["id"] || again["eventId"] != sent["eventId"] {
		t.Errorf("sending %v again answered %v", sent, again)
	}
	if resent, _ := deliver("the first sent again", second, first); resent.id != hook.id || string(resent.body) != string(hook.body) {
		t.Errorf("sent again the webhook is %s %s, want %s %s", resent.id, resent.body, hook.id, hook.body)
	}
	if got := s.items("ada", path+"/deliveries?state=dead"); len(got) != 0 {
		t.Errorf("the dead deliveries are %v", got)
	}
	if got := s.items("ada", path+"/deliveries?state=delivered"); len(got) != posts {
		t.Errorf("%d are delivered, want %d", len(got), posts)
	}

	// A stranger finds nothing, and sees none in a list.
	for _, request := range [][2]string{
		{get, path}, {del, path}, {post, path + "/disable"}, {post, path + "/enable"}, {post, path + "/test"},
		{get, path + "/deliveries"}, {get, path + "/deliveries/" + sent["id"].(string)}, {post, path + "/deliveries/" + sent["id"].(string) + "/redeliver"},
	} {
		s.refused("sam", request[0], request[1], nil, http.StatusNotFound)
	}
	s.refused("sam", patch, path, map[string]any{"description": "mine"}, http.StatusNotFound)
	s.refused("sam", post, path+"/rotate-secret", map[string]any{}, http.StatusNotFound)
	if got := s.items("sam", "webhook-endpoints"); len(got) != 0 {
		t.Errorf("a stranger lists %v", got)
	}
	s.refused("sam", get, "webhook-endpoints?all=true", nil, http.StatusForbidden)

	// A manager sees that it is there and stops it: not its URL's path, nor
	// what it was sent.
	if all := s.items("mel", "webhook-endpoints?all=true"); len(all) != 1 || all[0]["id"] != id || all[0]["url"] != receiver.server.URL || all[0]["mine"] != false {
		t.Errorf("a manager lists %v", all)
	}
	seen := s.do("mel", get, path+"/deliveries/"+sent["id"].(string), nil)
	if seen["payload"] != nil || seen["eventId"] != sent["eventId"] {
		t.Errorf("a manager reads the delivery as %v", seen)
	}
	s.refused("mel", post, path+"/test", nil, http.StatusForbidden)
	if got := s.do("mel", post, path+"/disable", nil); got["status"] != "disabled" || got["disabledReason"] != "manager" {
		t.Errorf("a manager disabled it as %v", got)
	}
	s.refused("ada", post, path+"/test", nil, http.StatusConflict)
	change("open")
	change("closed")

	// events/unsubscribe is an MCP client's, and leaves an endpoint alone.
	subscription := s.query("SELECT id FROM mcp_event_subscription")[0]["id"].(string)
	_, answer := s.send("ada", post, "mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "events/unsubscribe", "params": map[string]any{"subscriptionId": "sub_" + strings.ReplaceAll(subscription, "-", "")}})
	if result, _ := answer.(map[string]any)["result"].(map[string]any); result["unsubscribed"] != false {
		t.Errorf("events/unsubscribe of an endpoint answered %v", answer)
	}

	// A null clears a member and one left out stays; what happened while the
	// endpoint was disabled is not sent.
	if got := s.do("ada", patch, path, map[string]any{"filter": nil}); got["filter"] != nil || got["description"] != "the billing system" || got["status"] != "disabled" {
		t.Errorf("clearing the filter answered %v", got)
	}
	if got := s.do("ada", post, path+"/enable", nil); got["status"] != "active" || got["disabledReason"] != nil {
		t.Errorf("enabling answered %v", got)
	}
	change("open")
	hook, _ = deliver("a change once it is enabled again", second, first)
	if err := json.Unmarshal(hook.body, &body); err != nil || body["data"].(map[string]any)["status"] != "open" {
		t.Errorf("the first webhook after enabling is %s, %v", hook.body, err)
	}

	// A receiver that answers three with 410 has its endpoint disabled, and
	// the reason a delivery died names its origin alone.
	gone := newWebhookReceiver(t, http.StatusGone)
	failing := "webhook-endpoints/" + s.do("ada", post, "webhook-endpoints", map[string]any{"event": "ticket.changed", "url": gone.server.URL + "/in?token=hidden-token"})["endpoint"].(map[string]any)["id"].(string)
	for _, status := range []string{"closed", "open", "closed"} {
		change(status)
	}
	s.eventually("the failing endpoint is disabled", func() bool { return s.do("ada", get, failing, nil)["status"] == "disabled" })
	if got := s.do("ada", get, failing, nil); got["disabledReason"] != "failures" || got["disabledAt"] == nil {
		t.Errorf("the failing endpoint is %v", got)
	}
	dead := s.items("ada", failing+"/deliveries?state=dead")
	if len(dead) != 3 {
		t.Errorf("the failing endpoint's dead deliveries are %v, want three", dead)
	}
	for _, delivery := range dead {
		if text, _ := delivery["lastError"].(string); text == "" || strings.Contains(text, "hidden-token") {
			t.Errorf("a dead delivery's lastError is %q", text)
		}
	}

	// Each secret is sealed in its row, and in no log line.
	stored := s.query("SELECT secret, previous_secret FROM mcp_event_subscription ORDER BY previous_secret IS NULL")
	if len(stored) != 2 || stored[0]["previous_secret"] == nil || stored[1]["previous_secret"] != nil {
		t.Fatalf("%d rows are stored", len(stored))
	}
	for _, sealed := range []any{stored[0]["secret"], stored[0]["previous_secret"], stored[1]["secret"]} {
		if text, _ := sealed.(string); text == "" || strings.Contains(text, "whsec_") {
			t.Error("a secret is not sealed in its row")
		}
	}
	for what, hidden := range map[string]string{"the first secret": first, "the second secret": second, "the URL's token": "hidden-token", "a field key": durableFieldKeys} {
		if strings.Contains(s.output.String(), hidden) {
			t.Errorf("%s is in the logs", what)
		}
	}

	if status, deleted := s.send("mel", del, path, nil); status != http.StatusOK || deleted != true {
		t.Errorf("a manager deletes it: %d %v", status, deleted)
	}
	s.refused("ada", get, path, nil, http.StatusNotFound)
}
