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
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// The webhook endpoints of a generated Go server (#821), over HTTP.

const webhookGoStack = "webhook-go-stack"

//go:embed testdata/webhook_go_probe.go
var webhookGoProbe string

// webhookGoAuth is the implementation's auth: a bearer token is who calls,
// with what they hold.
const webhookGoAuth = `package fixturewebhookendpointsapi

import (
	"net/http"
	"strings"

	api "example.com/schemas/api/fixture-webhook-endpoints-api"
	"github.com/parable-work/superschematic/runtime/http/go/session"
)

var holds = map[string][]string{
	"ada": {"webhooks.use", "tickets.read", "tickets.write"},
	"sam": {"webhooks.use", "tickets.read"},
	"mel": {"webhooks.use", "webhooks.manage"},
	"nia": {"tickets.read"},
}

func AuthMiddleware(deps api.Deps) (func(http.Handler) http.Handler, error) {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			name := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			permissions, ok := holds[name]
			if !ok {
				api.RespondError(w, r, http.StatusUnauthorized, "Authentication required")
				return
			}
			ctx := session.ContextWithPrincipalID(r.Context(), name)
			ctx = session.ContextWithRoles(ctx, []session.Role{{Name: name, Permissions: permissions}})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}, nil
}
`

// webhookGoFixtures are the schemas and the configs of the webhook endpoints'
// fixtures, which a test may change before a build.
type webhookGoFixtures struct {
	db, api             *ir.Schema
	dbConfig, apiConfig *schemaconfig.SchemaConfig
}

// webhookGoPublic makes the API public: its implementation authenticates its
// callers, which the server of a stack needs for the tables it serves (D106).
func webhookGoPublic(f *webhookGoFixtures) { f.apiConfig.Public = true }

// webhookGoBuild builds the fixtures as change leaves them, nil for as they
// are written, and with stack also a stack that deploys the API with a Go
// server and the notifier's worker, below a repository's root. It answers the
// root and the outputs' root.
func webhookGoBuild(t *testing.T, stack bool, change func(f *webhookGoFixtures)) (repoRoot, outputRoot string, err error) {
	t.Helper()
	repoRoot = testpaths.TempDir(t)
	outputRoot = filepath.Join(repoRoot, "schemas", "dist")
	stackDir := filepath.Join(t.TempDir(), webhookGoStack)
	for file, text := range map[string]string{
		"schema.config.yaml": "name: " + webhookGoStack + "\nkind: Stack\noutputs: {}\n",
		"src/stack.schema.yaml": `kind: Stack
types:
  WebhookGo:
    name: WebhookGo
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
	load := func(name string) (*ir.Schema, *schemaconfig.SchemaConfig) {
		t.Helper()
		if name == webhookGoStack {
			schema, cfg, err := loader.LoadServiceWithConfig(stackDir)
			if err != nil {
				t.Fatal(err)
			}
			return schema, cfg
		}
		var f webhookGoFixtures
		f.db, f.dbConfig = webhookEndpointsLoad(t, webhookEndpointsDB, nil)
		f.api, f.apiConfig = webhookEndpointsLoad(t, webhookEndpointsAPI, nil)
		if change != nil {
			change(&f)
		}
		if name == webhookEndpointsDB {
			return f.db, f.dbConfig
		}
		return f.api, f.apiConfig
	}
	services := []string{webhookEndpointsDB, webhookEndpointsAPI}
	if stack {
		services = append(services, webhookGoStack)
	}
	for _, service := range services {
		schema, cfg := load(service)
		if _, err := Run(schema, cfg, Options{
			OutputRoot:     outputRoot,
			Paths:          testpaths.Local(t),
			Naming:         naming.Default(),
			Clock:          codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			RepositoryRoot: repoRoot,
			LoadDependency: func(name string) (*ir.Schema, error) {
				schema, _ := load(name)
				return schema, nil
			},
			DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
				_, cfg := load(name)
				return cfg, true
			},
			LoadDependencyConfig: func(name string) (*schemaconfig.SchemaConfig, error) {
				_, cfg := load(name)
				return cfg, nil
			},
		}); err != nil {
			return repoRoot, outputRoot, fmt.Errorf("run %s: %w", service, err)
		}
	}
	return repoRoot, outputRoot, nil
}

// webhookGoServer is a generated server and the notifier's worker, running
// over a database.
type webhookGoServer struct {
	t        *testing.T
	base     string
	bin      string
	database string
	output   *syncBuffer
}

// webhookGoStart builds the stack's programs, makes the database and runs
// them over it. dsn is the Postgres to use, "" for a SQLite file.
func webhookGoStart(t *testing.T, dsn string) *webhookGoServer {
	t.Helper()
	repoRoot, outputRoot, err := webhookGoBuild(t, true, func(f *webhookGoFixtures) {
		webhookGoPublic(f)
		if dsn == "" {
			// The server runs on the database's first dialect.
			f.dbConfig.Outputs["sql"].(map[string]any)["dialects"] = []any{"sqlite", "postgres"}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	implementation := filepath.Join(naming.Default().GoImplementationDir(repoRoot, webhookEndpointsAPI), "implementation.go")
	scaffold, err := os.ReadFile(implementation)
	if err != nil {
		t.Fatal(err)
	}
	// The scaffold's AuthMiddleware is replaced by the test's, in a file of
	// its own.
	rest, _, ok := strings.Cut(string(scaffold), "// AuthMiddleware authenticates")
	if !ok {
		t.Fatalf("the scaffold has no AuthMiddleware:\n%s", scaffold)
	}
	serverDir := servergen.ServerDir(outputRoot, webhookGoStack, webhookEndpointsAPI)
	for path, text := range map[string]string{
		implementation: strings.Replace(rest, "\t\"net/http\"\n\n", "", 1),
		filepath.Join(filepath.Dir(implementation), "auth.go"): webhookGoAuth,
		filepath.Join(serverDir, "probe", "main.go"):           webhookGoProbe,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	s := &webhookGoServer{t: t, bin: t.TempDir(), output: &syncBuffer{}}
	goIn(t, serverDir, env, "mod", "tidy")
	goIn(t, serverDir, env, "vet", "./...")
	goIn(t, serverDir, env, "build", "-o", filepath.Join(s.bin, "server"), ".")
	goIn(t, serverDir, env, "build", "-o", filepath.Join(s.bin, "probe"), "./probe")
	notifyDir := servergen.ServerDir(outputRoot, webhookGoStack, webhookEndpointsAPI+"-notify")
	goIn(t, notifyDir, env, "mod", "tidy")
	goIn(t, notifyDir, env, "build", "-o", filepath.Join(s.bin, "notify"), ".")

	sqlDir := SQLDir(outputRoot, webhookEndpointsDB)
	if dsn == "" {
		s.database = "sqlite:" + filepath.Join(t.TempDir(), "tickets.sqlite")
		s.probe("run", filepath.Join(sqlDir, SQLiteSubdir, "create.sql"))
	} else {
		schema := fmt.Sprintf("webhook_go_%d", time.Now().UnixNano())
		// The probe runs a file's statements at once, which the simple
		// protocol takes.
		simple := func(dsn string) string {
			separator := "?"
			if strings.Contains(dsn, "?") {
				separator = "&"
			}
			return dsn + separator + "default_query_exec_mode=simple_protocol"
		}
		file := func(name, text string) string {
			path := filepath.Join(t.TempDir(), name)
			if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
			return path
		}
		s.database = simple(dsn)
		s.probe("run", file("schema.sql", "CREATE SCHEMA "+schema))
		t.Cleanup(func() {
			s.database = simple(dsn)
			s.probe("run", file("drop.sql", "DROP SCHEMA "+schema+" CASCADE"))
		})
		create := filepath.Join(t.TempDir(), "create.sql")
		pgtest.WriteCreateSQL(t, filepath.Join(sqlDir, "create.sql"), create)
		dsn = withSearchPath(t, dsn, schema)
		s.database = simple(dsn)
		s.probe("run", create)
	}

	port := freeLocalPort(t)
	s.base = "http://127.0.0.1:" + port
	database := s.database
	if dsn != "" {
		database = dsn
	}
	for _, program := range []string{"server", "notify"} {
		cmd := exec.Command(filepath.Join(s.bin, program))
		cmd.Env = append(os.Environ(),
			"PORT="+port,
			"FIXTURE_WEBHOOK_ENDPOINTS_DB_DATABASE_URL="+database,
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

func (s *webhookGoServer) probe(args ...string) string {
	s.t.Helper()
	cmd := exec.Command(filepath.Join(s.bin, "probe"), args...)
	cmd.Env = append(os.Environ(), "PROBE_DATABASE_URL="+s.database)
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.t.Fatalf("probe %s: %v\n%s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

func (s *webhookGoServer) eventually(what string, done func() bool) {
	s.t.Helper()
	for deadline := time.Now().Add(60 * time.Second); !done(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			s.t.Fatalf("not within a minute: %s\n%s", what, s.output.String())
		}
	}
}

// send is a request as who, "" for no one: its status, and its body's data,
// or the problem.
func (s *webhookGoServer) send(who, method, path string, body any) (int, any) {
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
func (s *webhookGoServer) do(who, method, path string, body any) map[string]any {
	s.t.Helper()
	status, answer := s.send(who, method, path, body)
	object, ok := answer.(map[string]any)
	if status != http.StatusOK || !ok {
		s.t.Fatalf("%s %s as %s = %d %v\n%s", method, path, who, status, answer, s.output.String())
	}
	return object
}

// refused checks that a request is answered status with code, and answers the
// problem. code is nil for what the route's middleware refuses, whose problem
// names none.
func (s *webhookGoServer) refused(who, method, path string, body any, status int, code any) map[string]any {
	s.t.Helper()
	got, answer := s.send(who, method, path, body)
	problem, _ := answer.(map[string]any)
	if got != status || problem["code"] != code {
		s.t.Errorf("%s %s as %q = %d %v, want %d %v", method, path, who, got, answer, status, code)
	}
	return problem
}

// items are a list's, as who reads it.
func (s *webhookGoServer) items(who, path string) []map[string]any {
	s.t.Helper()
	out := []map[string]any{}
	for _, item := range s.do(who, http.MethodGet, path, nil)["items"].([]any) {
		out = append(out, item.(map[string]any))
	}
	return out
}

// verified reports whether the runtime's verifier accepts hook with secret.
func (s *webhookGoServer) verified(secret any, hook receivedWebhook) bool {
	s.t.Helper()
	return s.probe("verify", secret.(string), hook.id, hook.timestamp, hook.signature, string(hook.body)) == "true"
}

// TestWebhookGoServerServesTheEndpoints runs the generated server of an API
// that serves webhook endpoints, and the notifier's worker, on SQLite and on
// the Postgres behaviorServerDatabaseEnv names: another system registers a URL
// over REST, a change of a ticket reaches it signed, and its owner reads the
// delivery, rotates the secret, tests the endpoint and sends a delivery
// again. A stranger finds nothing, and a manager stops the endpoint and reads
// neither its URL's path nor what it was sent. It skips in -short mode.
func TestWebhookGoServerServesTheEndpoints(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Go server's webhook endpoints end to end in -short mode")
	}
	t.Run("sqlite", func(t *testing.T) { webhookGoRunEndToEnd(t, webhookGoStart(t, "")) })
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv(behaviorServerDatabaseEnv)
		if dsn == "" {
			t.Skip("set " + behaviorServerDatabaseEnv + " to run the Go server's webhook endpoints on Postgres")
		}
		webhookGoRunEndToEnd(t, webhookGoStart(t, dsn))
	})
}

func webhookGoRunEndToEnd(t *testing.T, s *webhookGoServer) {
	receiver := newWebhookReceiver(t, http.StatusNoContent)

	// Who may call, and what they are offered.
	s.refused("", http.MethodGet, "webhook-events", nil, http.StatusUnauthorized, nil)
	s.refused("nia", http.MethodGet, "webhook-events", nil, http.StatusForbidden, nil)
	for who, want := range map[string][]string{"ada": {"ticket.changed", "ticket.opened"}, "mel": {}} {
		_, answer := s.send(who, http.MethodGet, "webhook-events", nil)
		names := []string{}
		list, _ := answer.([]any)
		for _, event := range list {
			names = append(names, event.(map[string]any)["name"].(string))
		}
		if !slices.Equal(names, want) {
			t.Errorf("%s may receive %v, want %v", who, answer, want)
		}
	}

	// A body the service refuses names the member, as the policy names why.
	problem := s.refused("ada", http.MethodPost, "webhook-endpoints", map[string]any{"event": "ticket.changed", "url": "http://10.0.0.7/in"}, http.StatusBadRequest, "bad_request")
	if errs, _ := problem["errors"].(map[string]any); len(errs) != 1 || !strings.Contains(fmt.Sprint(errs["url"]), "validator:private") {
		t.Errorf("a private URL is refused with %v", problem)
	}

	made := s.do("ada", http.MethodPost, "webhook-endpoints", map[string]any{"event": "ticket.changed", "url": receiver.server.URL + "/in?token=hidden-token", "filter": map[string]any{"status": "closed"}, "description": "the billing system"})
	endpoint := made["endpoint"].(map[string]any)
	first, _ := made["secret"].(string)
	id := endpoint["id"].(string)
	path := "webhook-endpoints/" + id
	if !strings.HasPrefix(first, "whsec_") || endpoint["status"] != "active" || endpoint["owner"] != "user:ada" || endpoint["mine"] != true {
		t.Fatalf("the endpoint is made as %v", endpoint)
	}
	if got := s.do("ada", http.MethodGet, path, nil); !reflect.DeepEqual(got, endpoint) {
		t.Errorf("the endpoint reads %v, want it as it was made, %v", got, endpoint)
	}

	// deliver waits until the receiver has one POST more, which the runtime
	// verifies with each of secrets, and holds the ids of the delivery to one
	// text: the webhook-id header, the body's eventId and the delivery's.
	posts := 0
	deliver := func(what string, secrets ...string) (receivedWebhook, map[string]any) {
		t.Helper()
		posts++
		s.eventually(what+" reaches the receiver", func() bool { return len(receiver.received()) >= posts })
		hook := receiver.received()[posts-1]
		if n := len(strings.Fields(hook.signature)); n != len(secrets) {
			t.Errorf("%s has %d signatures, want %d", what, n, len(secrets))
		}
		for i, secret := range secrets {
			if !s.verified(secret, hook) {
				t.Errorf("%s does not verify with secret %d of %d", what, i+1, len(secrets))
			}
		}
		var delivery map[string]any
		s.eventually(what+" is recorded as delivered", func() bool {
			delivery = s.items("ada", path+"/deliveries")[0]
			return delivery["state"] == "delivered"
		})
		delivery = s.do("ada", http.MethodGet, path+"/deliveries/"+delivery["id"].(string), nil)
		var body map[string]any
		if err := json.Unmarshal(hook.body, &body); err != nil {
			t.Fatal(err)
		}
		if hook.id == "" || body["eventId"] != hook.id || delivery["eventId"] != hook.id {
			t.Errorf("%s: webhook-id is %q, the body's eventId %v and the delivery's %v", what, hook.id, body["eventId"], delivery["eventId"])
		}
		if body["subscriptionId"] != id || !reflect.DeepEqual(delivery["payload"], any(body)) {
			t.Errorf("%s: the receiver got %v and the owner reads %v", what, body, delivery["payload"])
		}
		return hook, delivery
	}
	ticket := s.do("ada", http.MethodPost, "tickets", map[string]any{"title": "Pump", "status": "open"})["id"].(string)
	// change waits until the notifier has raised the event: it reads the row
	// as it routes the event, so of two changes at once both would say the
	// second.
	changes := 0
	change := func(status string) {
		t.Helper()
		s.do("ada", http.MethodPatch, "tickets/"+ticket, map[string]any{"status": status})
		changes++
		s.eventually("the change is in the event log", func() bool {
			var rows []map[string]string
			if err := json.Unmarshal([]byte(s.probe("query", "SELECT count(*) AS n FROM mcp_event_log WHERE name = 'ticket.changed'")), &rows); err != nil {
				t.Fatal(err)
			}
			return rows[0]["n"] == fmt.Sprint(changes)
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

	// The filter keeps this one out: the next POST is the one after it.
	change("open")
	rotated := s.do("ada", http.MethodPost, path+"/rotate-secret", map[string]any{})
	second, _ := rotated["secret"].(string)
	if second == first || rotated["endpoint"].(map[string]any)["previousSecretUntil"] == nil {
		t.Errorf("rotating answered %v", rotated["endpoint"])
	}
	change("closed")
	if hook, _ := deliver("the change after the rotation", second, first); !strings.HasPrefix(hook.signature, "v1,") {
		t.Errorf("signed %q", hook.signature)
	}

	// A test, and the first delivery again: the same event, a delivery of its
	// own.
	test := s.do("ada", http.MethodPost, path+"/test", nil)
	if test["event"] != "webhook.test" || test["test"] != true || test["state"] != "waiting" {
		t.Errorf("a test answered %v", test)
	}
	deliver("the test", second, first)
	again := s.do("ada", http.MethodPost, path+"/deliveries/"+sent["id"].(string)+"/redeliver", nil)
	if again["id"] == sent["id"] || again["eventId"] != sent["eventId"] {
		t.Errorf("sending %v again answered %v", sent, again)
	}
	if resent, _ := deliver("the first sent again", second, first); resent.id != hook.id || string(resent.body) != string(hook.body) {
		t.Errorf("sent again the webhook is %s %s, want %s %s", resent.id, resent.body, hook.id, hook.body)
	}
	if got := s.items("ada", path+"/deliveries?state=dead"); len(got) != 0 {
		t.Errorf("the dead deliveries are %v", got)
	}

	// What the input type, the route and the service each refuse.
	for name, request := range map[string]struct {
		method, path string
		body         any
	}{
		"an overlap over a week":          {http.MethodPost, path + "/rotate-secret", map[string]any{"overlapSeconds": 604801}},
		"an overlap below none":           {http.MethodPost, path + "/rotate-secret", map[string]any{"overlapSeconds": -1}},
		"a URL cleared":                   {http.MethodPatch, path, map[string]any{"url": nil}},
		"a filter by no property":         {http.MethodPatch, path, map[string]any{"filter": map[string]any{"title": "Pump"}}},
		"a state no delivery has":         {http.MethodGet, path + "/deliveries?state=lost", nil},
		"a cursor no operation gave":      {http.MethodGet, path + "/deliveries?cursor=bm9uZQ", nil},
		"a page over the most a page has": {http.MethodGet, "webhook-endpoints?limit=201", nil},
	} {
		if status, answer := s.send("ada", request.method, request.path, request.body); status != http.StatusBadRequest || answer.(map[string]any)["code"] != "bad_request" {
			t.Errorf("%s answered %d %v", name, status, answer)
		}
	}
	// A page, and the one after it.
	page := s.do("ada", http.MethodGet, path+"/deliveries?limit=3", nil)
	next, _ := page["next"].(string)
	if rest := s.items("ada", path+"/deliveries?limit=3&cursor="+next); next == "" || len(page["items"].([]any)) != 3 || len(rest) != 1 || rest[0]["id"] != sent["id"] {
		t.Errorf("four deliveries by three are %v and %v", page, rest)
	}

	// A stranger finds nothing, and sees none in the list.
	for _, request := range [][2]string{{http.MethodGet, path}, {http.MethodDelete, path}, {http.MethodPost, path + "/disable"}, {http.MethodPost, path + "/test"}, {http.MethodGet, path + "/deliveries"}, {http.MethodGet, path + "/deliveries/" + sent["id"].(string)}} {
		s.refused("sam", request[0], request[1], nil, http.StatusNotFound, "not_found")
	}
	if got := s.items("sam", "webhook-endpoints"); len(got) != 0 {
		t.Errorf("a stranger lists %v", got)
	}
	s.refused("sam", http.MethodGet, "webhook-endpoints?all=true", nil, http.StatusForbidden, "forbidden")

	// A manager sees that it is there and stops it: not its URL's path, nor
	// what it was sent.
	all := s.items("mel", "webhook-endpoints?all=true")
	if len(all) != 1 || all[0]["id"] != id || all[0]["url"] != receiver.server.URL || all[0]["mine"] != false {
		t.Errorf("a manager lists %v", all)
	}
	seen := s.do("mel", http.MethodGet, path+"/deliveries/"+sent["id"].(string), nil)
	if _, has := seen["payload"]; has || seen["eventId"] != sent["eventId"] {
		t.Errorf("a manager reads the delivery as %v", seen)
	}
	s.refused("mel", http.MethodPost, path+"/test", nil, http.StatusForbidden, "forbidden")
	if got := s.do("mel", http.MethodPost, path+"/disable", nil); got["status"] != "disabled" || got["disabledReason"] != "manager" {
		t.Errorf("a manager disabled it as %v", got)
	}
	s.refused("ada", http.MethodPost, path+"/test", nil, http.StatusConflict, "conflict")
	change("open")
	change("closed")

	// events/unsubscribe is an MCP client's, and leaves an endpoint alone.
	_, answer := s.send("ada", http.MethodPost, "mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "events/unsubscribe", "params": map[string]any{"subscriptionId": id}})
	if result, _ := answer.(map[string]any)["result"].(map[string]any); result["unsubscribed"] != false {
		t.Errorf("events/unsubscribe of an endpoint answered %v", answer)
	}

	// A null clears a member and an absent one stays; what happened while it
	// was disabled is not sent.
	if got := s.do("ada", http.MethodPatch, path, map[string]any{"filter": nil}); got["filter"] != nil || got["description"] != "the billing system" || got["status"] != "disabled" {
		t.Errorf("clearing the filter answered %v", got)
	}
	if got := s.do("ada", http.MethodPost, path+"/enable", nil); got["status"] != "active" || got["disabledReason"] != nil {
		t.Errorf("enabling answered %v", got)
	}
	change("open")
	hook, _ = deliver("a change once it is enabled again", second, first)
	if err := json.Unmarshal(hook.body, &body); err != nil || body["data"].(map[string]any)["status"] != "open" {
		t.Errorf("the first webhook after enabling is %s, %v", hook.body, err)
	}

	// A receiver that refuses three ends its endpoint.
	gone := newWebhookReceiver(t, http.StatusGone)
	failing := "webhook-endpoints/" + s.do("ada", http.MethodPost, "webhook-endpoints", map[string]any{"event": "ticket.changed", "url": gone.server.URL + "/in"})["endpoint"].(map[string]any)["id"].(string)
	for _, status := range []string{"closed", "open", "closed"} {
		change(status)
	}
	s.eventually("the failing endpoint is disabled", func() bool { return s.do("ada", http.MethodGet, failing, nil)["status"] == "disabled" })
	if got := s.do("ada", http.MethodGet, failing, nil); got["disabledReason"] != "failures" || got["disabledAt"] == nil {
		t.Errorf("the failing endpoint is %v", got)
	}

	// Each secret is sealed, and in no log line.
	var stored []map[string]string
	if err := json.Unmarshal([]byte(s.probe("query", "SELECT secret, previous_secret FROM mcp_event_subscription")), &stored); err != nil || len(stored) != 2 {
		t.Fatalf("the rows are %v, %v", stored, err)
	}
	for _, row := range stored {
		if !strings.HasPrefix(row["secret"], "v1:") || (row["previous_secret"] != "" && !strings.HasPrefix(row["previous_secret"], "v1:")) {
			t.Error("a secret is not sealed in its row")
		}
	}
	for what, hidden := range map[string]string{"the first secret": first, "the second secret": second, "the URL's token": "hidden-token", "a field key": durableFieldKeys} {
		if strings.Contains(s.output.String(), hidden) {
			t.Errorf("%s is in the logs", what)
		}
	}

	if status, deleted := s.send("mel", http.MethodDelete, path, nil); status != http.StatusOK || deleted != true {
		t.Errorf("a manager deletes it: %d %v", status, deleted)
	}
	s.refused("ada", http.MethodGet, path, nil, http.StatusNotFound, "not_found")
}
