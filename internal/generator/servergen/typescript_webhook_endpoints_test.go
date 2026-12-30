package servergen_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// The webhook endpoints fixture (#821): webhook-endpoints-ts, a TypeScript API
// whose callers register URLs that receive ticket.opened, on
// webhook-endpoints-ts-db, which lists sqlite first. Its stack runs it on Bun in
// Local, and in Edge serves its routes from a bundle, as Cloudflare Workers'
// is, with its workers in containers.
const (
	webhookEndpointsTSDB    = "webhook-endpoints-ts-db"
	webhookEndpointsTS      = "webhook-endpoints-ts"
	webhookEndpointsTSStack = "webhook-endpoints-ts-stack"
	// The deployables of its workers.
	webhookEndpointsTSNotify  = "webhook-endpoints-ts-notify"
	webhookEndpointsTSDeliver = "webhook-endpoints-ts-deliver-events"
)

func webhookEndpointsTSFixture(t *testing.T) fixture {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), &stacktest.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	for _, name := range []string{webhookEndpointsTSDB, webhookEndpointsTS, webhookEndpointsTSStack} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsServicesRoot, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		f.schemas[name], f.configs[name] = schema, cfg
	}
	return f
}

// TestTypeScriptWebhookEndpointsWiring: the server builds the webhook
// endpoints' service from what its event store has, the database, the field
// keys and the implementation's permission matcher, and gives it to the
// router, on Bun and in a Worker alike (#821).
func TestTypeScriptWebhookEndpointsWiring(t *testing.T) {
	repoRoot := t.TempDir()
	f := webhookEndpointsTSFixture(t)
	f.build(t, repoRoot, testpaths.Local(t), webhookEndpointsTSDB, webhookEndpointsTS, webhookEndpointsTSStack)
	out := filepath.Join(repoRoot, "schemas", "dist")
	server := servergen.ServerDir(out, webhookEndpointsTSStack, webhookEndpointsTS)
	const service = "webhookEndpoints: webhookEndpointsTsApi.webhookEndpointService(webhookEndpointsTsDbDatabase, { fieldKeys: webhookEndpointsTsConfig.WEBHOOK_ENDPOINTS_TS_FIELD_KEYS, permissionMatcher: webhookEndpointsTsApi.matcherOptionsOf(webhookEndpointsTsImpl).permissionMatcher })"
	for path, wants := range map[string][]string{
		filepath.Join(server, servergen.TypeScriptMainFile):  {service},
		filepath.Join(server, servergen.TypeScriptFetchFile): {service, "const webhookEndpointsTsDbDatabase = d1Database("},
		filepath.Join(out, "api", webhookEndpointsTS, tsrestgen.MCPFile): {
			"previousSecretUntil: 'previous_secret_until'",
			"export function webhookEndpointService(",
			"managePermission: 'webhooks.manage',",
			"deliveries: mcpEventDeliveryQueue,",
		},
		filepath.Join(out, "api", webhookEndpointsTS, "router.ts"): {
			"rotateWebhookEndpointSecret: 'rotateWebhookEndpointSecret',",
			"webhookEndpointOperation(options.webhookEndpoints, webhookEndpointOperations.listWebhookDeliveries, ctx, request, readPage(ctx.query, operationSpecs.listWebhookDeliveries.page)),",
		},
	} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range wants {
			if !strings.Contains(string(data), want) {
				t.Errorf("%s lacks %s:\n%s", path, want, data)
			}
		}
	}
	interfaces, err := os.ReadFile(filepath.Join(out, "api", webhookEndpointsTS, "interfaces.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(interfaces), "WebhookEndpoint") {
		t.Errorf("interfaces.ts asks the implementation for the webhook endpoints:\n%s", interfaces)
	}
}

// webhookEndpointsTSImplementation signs in the user x-user names, with the
// permissions of x-permissions, and opens a ticket as a row.
const webhookEndpointsTSImplementation = `import type { AuthenticatorFactory, Constructor } from '@schemas/webhook-endpoints-ts-api';

export const authenticate: AuthenticatorFactory = () => async ctx => {
  const subject = ctx.headers.get('x-user');
  return subject === null ? null : { subject, permissions: (ctx.headers.get('x-permissions') ?? '').split(',').filter(Boolean) };
};

export const create: Constructor = async deps => ({
  tickets: {
    async openTicket({ id, status }) {
      await deps.db.prepare('INSERT INTO ticket (id, status) VALUES (?1, ?2)').bind(id, status).run();
      return { id, status };
    },
  },
});
`

// webhookEndpointsTSCall sends a request as the user, a JSON body unless it is
// empty, and answers the envelope's data, or the problem when the status is
// one of a refusal.
func webhookEndpointsTSCall(t *testing.T, server *started, user, method, path, body string, status int) map[string]any {
	t.Helper()
	req, err := http.NewRequest(method, server.base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	permissions := map[string]string{
		"ada": "tickets.read,tickets.write,webhooks.use",
		"sam": "tickets.read,webhooks.use",
		"mel": "webhooks.use,webhooks.manage",
		"nia": "tickets.read",
	}
	if user != "" {
		req.Header.Set("x-user", user)
		req.Header.Set("x-permissions", permissions[user])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != status {
		t.Fatalf("%s %s as %q answered %d, want %d: %s\n%s", method, path, user, resp.StatusCode, status, answer, server.out.String())
	}
	var envelope map[string]any
	if err := json.Unmarshal(answer, &envelope); err != nil {
		t.Fatalf("%s %s answered %s: %v", method, path, answer, err)
	}
	if status >= 400 {
		return envelope
	}
	if data, ok := envelope["data"].(map[string]any); ok {
		return data
	}
	return envelope
}

// TestTypeScriptWebhookEndpointsServe serves webhook-endpoints-ts on Bun with its
// two workers, as another system uses it (#821): ada registers a receiver's
// URL and is answered its secret once; a ticket is opened, which raises
// ticket.opened; the receiver gets the POST and verifies its signature; ada
// reads the delivery with its body, rotates the secret, tests the endpoint,
// whose POST both secrets verify, and sends the first delivery again. The
// event's id is the same text in the webhook-id header, in the body and in the
// delivery log, for an event, for a test and for one sent again. Anyone else
// hears of no such endpoint, and a manager sees its origin, stops it, and
// reads none of its payloads.
func TestTypeScriptWebhookEndpointsServe(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated server's webhook endpoints in -short mode")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths := testpaths.Local(t)
	installTypeScriptRuntime(t, bun, paths)
	repoRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := webhookEndpointsTSFixture(t)
	f.build(t, repoRoot, paths, webhookEndpointsTSDB, webhookEndpointsTS, webhookEndpointsTSStack)
	out := filepath.Join(repoRoot, "schemas", "dist")
	install := exec.Command(bun, "install")
	install.Dir = out
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, output))
	}
	impl := naming.Default().TypeScriptImplementationDir(repoRoot, webhookEndpointsTS)
	if err := os.WriteFile(filepath.Join(impl, tsrestgen.ImplementationFile), []byte(webhookEndpointsTSImplementation), 0o644); err != nil {
		t.Fatal(err)
	}
	serverDir := servergen.ServerDir(out, webhookEndpointsTSStack, webhookEndpointsTS)
	notifyDir := servergen.ServerDir(out, webhookEndpointsTSStack, webhookEndpointsTSNotify)
	deliverDir := servergen.ServerDir(out, webhookEndpointsTSStack, webhookEndpointsTSDeliver)
	// The server's tsconfig.json takes in fetch.ts, the Worker's entrypoint.
	for _, dir := range []string{impl, serverDir, notifyDir, deliverDir} {
		cmd := exec.Command(filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc"), "--noEmit", "-p", "tsconfig.json")
		cmd.Dir = dir
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("tsc in %s: %v\n%s", dir, err, output)
		}
	}

	file := filepath.Join(t.TempDir(), "tickets.sqlite")
	env := []string{
		"WEBHOOK_ENDPOINTS_TS_DB_DATABASE_URL=sqlite:" + filepath.ToSlash(file),
		"WEBHOOK_ENDPOINTS_TS_FIELD_KEYS=" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)),
		"CHANNEL=ts-tasks-channel",
		// The receiver listens on 127.0.0.1 over plain http.
		"MCP_WEBHOOK_ALLOW_CIDRS=127.0.0.1/32",
		"MCP_WEBHOOK_ALLOW_HTTP=true",
	}
	model, err := sqlmigrate.BuildModel(f.schemas[webhookEndpointsTSDB], sqlgen.Options{SchemaName: webhookEndpointsTSDB}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	ddl, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	sql := liteSQL(t, bun, file)
	sql(ddl)
	if err := os.WriteFile(filepath.Join(serverDir, "verify.ts"), []byte(tsTasksVerify), 0o644); err != nil {
		t.Fatal(err)
	}
	verify := func(secret string, post hookPost) {
		t.Helper()
		headers, err := json.Marshal(map[string]string{
			"webhook-id":        post.header.Get("webhook-id"),
			"webhook-timestamp": post.header.Get("webhook-timestamp"),
			"webhook-signature": post.header.Get("webhook-signature"),
		})
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bun, "verify.ts", secret, string(headers), post.body)
		cmd.Dir = serverDir
		if output, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(output)) != "true" {
			t.Errorf("the delivery's signature %q does not verify: %v %s", post.header.Get("webhook-signature"), err, output)
		}
	}

	server := bunServer(t, bun, serverDir, env...)
	defer server.stop(t)
	call := func(user, method, path, body string, status int) map[string]any {
		t.Helper()
		return webhookEndpointsTSCall(t, server, user, method, path, body, status)
	}
	receiver := newHookReceiver(t, http.StatusNoContent)
	const endpoints = "/api/webhook-endpoints"

	// Who may call at all, and what a body has to be.
	target := receiver.URL + "/in?token=t0ps3cret"
	registration := fmt.Sprintf(`{"event":"ticket.opened","url":%q,"filter":{"status":"open"},"description":"the CRM"}`, target)
	call("", http.MethodPost, endpoints, registration, http.StatusUnauthorized)
	call("nia", http.MethodPost, endpoints, registration, http.StatusForbidden)
	for body, member := range map[string]string{
		`{"event":"ticket.closed","url":"https://hooks.example.com"}`:                         "event",
		`{"event":"ticket.opened","url":"http://10.1.2.3/hook"}`:                              "url",
		`{"event":"ticket.opened","url":"https://hooks.example.com","filter":{"colour":"x"}}`: "filter.colour",
		`{"event":"ticket.opened","url":"https://hooks.example.com","secret":"short"}`:        "secret",
	} {
		refused := call("ada", http.MethodPost, endpoints, body, http.StatusBadRequest)
		if errors, _ := refused["errors"].(map[string]any); errors[member] == nil {
			t.Errorf("the refusal of %s is %v, want an error of %s", body, refused, member)
		}
	}

	created := call("ada", http.MethodPost, endpoints, registration, http.StatusOK)
	first, _ := created["secret"].(string)
	endpoint, _ := created["endpoint"].(map[string]any)
	if !strings.HasPrefix(first, "whsec_") || endpoint["url"] != target || endpoint["owner"] != "user:ada" || endpoint["status"] != "active" {
		t.Fatalf("a registration answered %v", created)
	}
	own := endpoints + "/" + fmt.Sprint(endpoint["id"])
	if rows := sql("SELECT * FROM mcp_event_subscription"); strings.Contains(rows, first) {
		t.Errorf("the endpoint's secret is kept in the clear: %s", rows)
	}
	if read, _ := json.Marshal(call("ada", http.MethodGet, own, "", http.StatusOK)); strings.Contains(string(read), "whsec_") {
		t.Errorf("a read of the endpoint answers its secret: %s", read)
	}

	// A ticket is opened, and one the filter leaves out: the receiver gets the first.
	call("ada", http.MethodPost, "/api/tickets", `{"id":"t1","status":"open"}`, http.StatusOK)
	call("ada", http.MethodPost, "/api/tickets", `{"id":"t2","status":"draft"}`, http.StatusOK)
	runTaskWorker(t, bun, notifyDir, env, func() bool {
		return strings.TrimSpace(sql("SELECT COUNT(*) AS n FROM mcp_event_log")) == `[{"n":2}]`
	})
	deliver := func(posts int) hookPost {
		t.Helper()
		runTaskWorker(t, bun, deliverDir, env, func() bool {
			return len(receiver.received()) == posts && strings.TrimSpace(sql("SELECT COUNT(*) AS n FROM mcp_event_delivery_queue WHERE state <> 'done'")) == `[{"n":0}]`
		})
		return receiver.received()[posts-1]
	}
	// eventID holds the id's three texts to one: the header's, the body's and
	// the delivery log's, which a receiver compares whole.
	eventID := func(what string, post hookPost, delivery map[string]any) string {
		t.Helper()
		var body map[string]any
		if err := json.Unmarshal([]byte(post.body), &body); err != nil {
			t.Fatalf("%s posted %s: %v", what, post.body, err)
		}
		id := post.header.Get("webhook-id")
		if id == "" || body["eventId"] != id || delivery["eventId"] != id {
			t.Errorf("%s names its event %q in webhook-id, %v in the body and %v in the delivery log, want one text", what, id, body["eventId"], delivery["eventId"])
		}
		return id
	}
	newest := func() map[string]any {
		t.Helper()
		items, _ := call("ada", http.MethodGet, own+"/deliveries?limit=1", "", http.StatusOK)["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("the delivery log answered %v", items)
		}
		return items[0].(map[string]any)
	}

	post := deliver(1)
	verify(first, post)
	delivery := newest()
	opened := eventID("ticket.opened", post, delivery)
	if delivery["state"] != "delivered" || delivery["event"] != "ticket.opened" || delivery["test"] != false {
		t.Errorf("the delivery log holds %v", delivery)
	}
	sent := own + "/deliveries/" + fmt.Sprint(delivery["id"])
	payload, _ := call("ada", http.MethodGet, sent, "", http.StatusOK)["payload"].(map[string]any)
	if data, _ := payload["data"].(map[string]any); payload["eventId"] != opened || data["id"] != "t1" || data["status"] != "open" {
		t.Errorf("the delivery's payload is %v, want the ticket's", payload)
	}

	// Another caller hears of none of it, in any operation that names it.
	for _, request := range [][2]string{
		{http.MethodGet, own}, {http.MethodDelete, own}, {http.MethodPost, own + "/disable"}, {http.MethodPost, own + "/test"},
		{http.MethodPost, own + "/rotate-secret"}, {http.MethodGet, own + "/deliveries"}, {http.MethodGet, sent}, {http.MethodPost, sent + "/redeliver"},
	} {
		body := ""
		if strings.HasSuffix(request[1], "/rotate-secret") {
			body = "{}"
		}
		if refused := call("sam", request[0], request[1], body, http.StatusNotFound); refused["detail"] != "WebhookEndpoint not found" {
			t.Errorf("%s %s answered a stranger %v", request[0], request[1], refused)
		}
	}
	if items, _ := call("sam", http.MethodGet, endpoints, "", http.StatusOK)["items"].([]any); len(items) != 0 {
		t.Errorf("a stranger lists %v", items)
	}

	// Rotated, both secrets sign while the first lasts, so either verifies.
	second, _ := call("ada", http.MethodPost, own+"/rotate-secret", `{"overlapSeconds":600}`, http.StatusOK)["secret"].(string)
	if !strings.HasPrefix(second, "whsec_") || second == first {
		t.Fatalf("a rotation answered the secret %q", second)
	}
	tested := call("ada", http.MethodPost, own+"/test", "", http.StatusOK)
	if tested["event"] != "webhook.test" || tested["test"] != true || tested["state"] != "waiting" {
		t.Errorf("a test answered %v", tested)
	}
	post = deliver(2)
	verify(first, post)
	verify(second, post)
	if id := eventID("a test", post, newest()); id != tested["eventId"] || id == opened {
		t.Errorf("a test's delivery is of %q, want %v", id, tested["eventId"])
	}

	// Sent again, the delivered event is a new delivery of the same event,
	// with the body it had.
	again := call("ada", http.MethodPost, sent+"/redeliver", "", http.StatusOK)
	if again["id"] == delivery["id"] {
		t.Errorf("a delivered event sent again is the same delivery: %v", again)
	}
	post = deliver(3)
	verify(second, post)
	if id := eventID("a redelivery", post, newest()); id != opened {
		t.Errorf("a redelivery is of %q, want %q", id, opened)
	}
	if posts := receiver.received(); posts[2].body != posts[0].body {
		t.Errorf("a redelivery posted %s, want %s", posts[2].body, posts[0].body)
	}

	// A null filter and description are cleared, a url left out stays, and
	// a null url is refused.
	updated := call("ada", http.MethodPatch, own, `{"filter":null,"description":null}`, http.StatusOK)
	if updated["filter"] != nil || updated["description"] != nil || updated["url"] != target {
		t.Errorf("an update answered %v", updated)
	}
	call("ada", http.MethodPatch, own, `{"url":null}`, http.StatusBadRequest)

	// A manager sees the origin alone and no payload, does not use the
	// endpoint, and stops it: what happens next is not sent.
	if seen := call("mel", http.MethodGet, own, "", http.StatusOK); seen["url"] != receiver.URL || seen["mine"] != false {
		t.Errorf("a manager reads %v", seen)
	}
	if seen := call("mel", http.MethodGet, sent, "", http.StatusOK); seen["payload"] != nil {
		t.Errorf("a manager reads the payload of %v", seen)
	}
	call("mel", http.MethodPost, sent+"/redeliver", "", http.StatusForbidden)
	call("sam", http.MethodGet, endpoints+"?all=true", "", http.StatusForbidden)
	if items, _ := call("mel", http.MethodGet, endpoints+"?all=true", "", http.StatusOK)["items"].([]any); len(items) != 1 {
		t.Errorf("a manager lists %v", items)
	}
	if stopped := call("mel", http.MethodPost, own+"/disable", "", http.StatusOK); stopped["status"] != "disabled" || stopped["disabledReason"] != "manager" {
		t.Errorf("a manager's disabling answered %v", stopped)
	}
	call("ada", http.MethodPost, own+"/test", "", http.StatusConflict)
	call("ada", http.MethodPost, "/api/tickets", `{"id":"t3","status":"open"}`, http.StatusOK)
	runTaskWorker(t, bun, notifyDir, env, func() bool {
		return strings.TrimSpace(sql("SELECT COUNT(*) AS n FROM mcp_event_log")) == `[{"n":3}]`
	})
	if queued := strings.TrimSpace(sql("SELECT COUNT(*) AS n FROM mcp_event_delivery_queue")); queued != `[{"n":3}]` {
		t.Errorf("a disabled endpoint has %s deliveries, want the three before", queued)
	}
	call("ada", http.MethodDelete, own, "", http.StatusOK)
	call("ada", http.MethodGet, own, "", http.StatusNotFound)

	for _, secret := range []string{first, second, "t0ps3cret"} {
		if strings.Contains(server.out.String(), secret) {
			t.Errorf("the server's log holds %q", secret)
		}
	}
}
