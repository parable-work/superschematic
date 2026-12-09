package generator

import (
	"context"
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

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/loader/mcpevents"
	"github.com/parable-work/superschematic/internal/loader/mcptasks"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// The generated Go server's durable MCP tasks and events (#1106):
// fixture-agent-runs-db with @mcpTasks("tasks"), @queue()
// @mcpTasks("work"), @mcpEvents("log") and @mcpEvents("subscriptions"),
// and fixture-agent-runs-go-api with get_task a task-enabled tool, a slow
// tool a task's cancel stops, and an @mcpEvents set of Task.

// durableFieldKeys is the database's field keys in the test's
// environment: one 32-byte key, base64.
const durableFieldKeys = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="

// withDurableMCP adds the durable MCP tables to the database and the
// task-enabled tools and an event to the API.
func withDurableMCP(schemas map[string]*ir.Schema, configs map[string]*schemaconfig.SchemaConfig) {
	db := schemas[wiringDB]
	add := func(name string, queue bool, tasks, events string) {
		td := &ir.TypeDef{Name: name, Kind: ir.TypeKindObject, Role: ir.RoleDBTable}
		if queue {
			// A @queue() class is the queue's message, as the loader reads it.
			td.Role, td.Queue = ir.RoleEmbeddedStruct, &ir.QueueDef{}
		}
		if tasks != "" {
			td.MCPTasks = &ir.MCPTasksDef{Part: tasks}
		}
		if events != "" {
			td.MCPEvents = &ir.MCPEventsDef{Part: events}
		}
		db.Types[name] = td
	}
	add("McpTask", false, ir.MCPTasksPartTasks, "")
	add("McpTaskWork", true, ir.MCPTasksPartWork, "")
	add("McpEventLog", false, "", ir.MCPEventsPartLog)
	add("McpEventSubscription", false, "", ir.MCPEventsPartSubscriptions)
	mcptasks.Expand(db)
	mcpevents.Expand(db)
	// The subscription's signing secret is held sealed, Encrypted<T> (D85).
	for _, field := range db.Types["McpEventSubscription"].Fields {
		if field.Name == "secret" {
			field.Encrypted, field.EncryptedAtRest, field.Secret = false, true, true
		}
	}
	dbConfig := *configs[wiringDB]
	outputs := map[string]any{}
	for key, value := range dbConfig.Outputs {
		outputs[key] = value
	}
	sql := map[string]any{}
	if existing, ok := outputs["sql"].(map[string]any); ok {
		for key, value := range existing {
			sql[key] = value
		}
	}
	sql["encryption"] = map[string]any{"key": "FixtureAgentRunsGoConfig.FIELD_KEYS"}
	outputs["sql"] = sql
	dbConfig.Outputs = outputs
	configs[wiringDB] = &dbConfig

	api := schemas[wiringAPI]
	config := api.Types["FixtureAgentRunsGoConfig"]
	config.Fields = append(config.Fields, &ir.FieldDef{Name: "FIELD_KEYS", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Secret: true})
	ttl, poll := 8, 50
	for _, set := range api.OperationSets {
		for _, op := range set.Operations {
			if op.Name == "getTask" {
				op.MCP.Invocation = ir.MCPInvocation{}
				op.MCP.Task = &ir.MCPTaskConfig{Mode: ir.MCPTaskModeOptional, TTLSeconds: &ttl, PollIntervalMs: &poll}
			}
		}
	}
	api.OperationSets = append(api.OperationSets, &ir.OperationSet{
		Name:      "TaskEvents",
		MCPEvents: &ir.MCPEventsSetConfig{Table: "Task"},
		Operations: []*ir.FieldDef{{
			Name:        "changed",
			Auth:        true,
			Permissions: []string{"tasks.read"},
			TypeRef:     ir.TypeRef{Name: "TaskView"},
			MCPEvent:    &ir.MCPEventConfig{Name: "task.changed", Event: "changed", Description: "A task changed.", Modes: []string{ir.MCPEventModePoll, ir.MCPEventModePush, ir.MCPEventModeWebhook}},
		}, {
			// An event the customer's grant, which holds tasks.read, does
			// not reach.
			Name:        "audited",
			Auth:        true,
			Permissions: []string{"agents.approve"},
			TypeRef:     ir.TypeRef{Name: "TaskView"},
			MCPEvent:    &ir.MCPEventConfig{Name: "task.audited", Event: "changed", Description: "A task was audited.", Modes: []string{ir.MCPEventModePoll, ir.MCPEventModePush, ir.MCPEventModeWebhook}},
		}},
	})
}

// TestGoServerKeepsDurableMCPTasksAndEventsEndToEnd builds the stack with
// withDurableMCP and runs the generated server as a process on the
// Postgres behaviorServerDatabaseEnv names, in a schema of its own. Over
// the wire: a task-enabled get_task call is a task the server runs as the
// caller and tasks/get reads completed; a call held up by a lock on the task table is working
// until tasks/cancel cancels it; the task is gone after its TTL; a
// completed task reads the same after the server restarts; events/list
// offers task.changed to a caller and refuses an anonymous one, and an
// event needing a permission the caller lacks is neither listed nor
// served;
// events/poll reads what the log holds past its cursor; events/stream
// hears an occurrence another process appends, woken by its NOTIFY; and
// events/subscribe keeps the caller's webhook with its secret sealed,
// which events/unsubscribe removes. It skips without the database and in
// -short mode.
func TestGoServerKeepsDurableMCPTasksAndEventsEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Go server's durable MCP tasks and events end to end in -short mode")
	}
	dsn := os.Getenv(behaviorServerDatabaseEnv)
	if dsn == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the Go server's durable MCP tasks and events against Postgres")
	}
	runDurableMCPEndToEnd(t, wiringDialect{
		dialects: []any{"postgres"},
		probe:    wiringProbe,
		open: func(t *testing.T, outputRoot string, probe func(database string, args ...string) string) string {
			schema := fmt.Sprintf("mcp_durable_%d", time.Now().UnixNano())
			createSQL := filepath.Join(t.TempDir(), "create.sql")
			pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, wiringDB), "create.sql"), createSQL)
			probe(dsn, "setup", schema, createSQL)
			t.Cleanup(func() { probe(dsn, "drop", schema) })
			return withSearchPath(t, dsn, schema)
		},
	}, true)
}

// TestGoServerKeepsDurableMCPTasksAndEventsOnSQLiteEndToEnd is
// TestGoServerKeepsDurableMCPTasksAndEventsEndToEnd over a SQLite file,
// but for the held call: a cancel of a completed task is refused. It
// skips in -short mode.
func TestGoServerKeepsDurableMCPTasksAndEventsOnSQLiteEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Go server's durable MCP tasks and events on SQLite end to end in -short mode")
	}
	runDurableMCPEndToEnd(t, wiringDialect{
		dialects: []any{"sqlite", "postgres"},
		probe:    wiringProbeSQLite,
		open: func(t *testing.T, outputRoot string, probe func(database string, args ...string) string) string {
			database := "sqlite:" + filepath.Join(t.TempDir(), wiringDB+".sqlite")
			probe(database, "setup", filepath.Join(SQLDir(outputRoot, wiringDB), SQLiteSubdir, "create.sql"))
			return database
		},
	}, false)
}

func runDurableMCPEndToEnd(t *testing.T, d wiringDialect, postgres bool) {
	t.Helper()
	repoRoot := testpaths.TempDir(t)
	outputRoot := buildMCPWiringStackWith(t, repoRoot, withDurableMCP, d.dialects...)
	serverDir := servergen.ServerDir(outputRoot, wiringStack, wiringServer)
	main, err := os.ReadFile(filepath.Join(serverDir, servergen.MainFile))
	if err != nil {
		t.Fatal(err)
	}
	words := strings.Join(strings.Fields(string(main)), " ")
	for _, want := range []string{
		"Tasks: fixtureAgentRunsGoApiMCPTasks,",
		"Events: fixtureAgentRunsGoApiMCPEvents,",
		"return fixtureAgentRunsGoApiMCPTasks.HandleWork(ctx, claim.Message.TaskId.String(), claim.Message.Action)",
	} {
		if !strings.Contains(words, want) {
			t.Errorf("main.go lacks %s:\n%s", want, main)
		}
	}
	implFile := filepath.Join(naming.Default().GoImplementationDir(repoRoot, wiringAPI), "implementation.go")
	impl, err := os.ReadFile(implFile)
	if err != nil {
		t.Fatal(err)
	}
	scaffolded := `Agents: agents.Options{Endpoint: "http://localhost:8080/api/agents"},`
	if err := os.WriteFile(implFile, []byte(strings.Replace(string(impl), scaffolded, `Agents: agents.Options{Endpoint: deps.Config.AgentEndpoint},`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(serverDir, "probe"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(serverDir, "probe", "main.go"), []byte(d.probe), 0o644); err != nil {
		t.Fatal(err)
	}
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	bin := t.TempDir()
	goIn(t, serverDir, env, "mod", "tidy")
	goIn(t, serverDir, env, "vet", ".", "./probe")
	goIn(t, serverDir, env, "build", "-o", filepath.Join(bin, "server"), ".")
	goIn(t, serverDir, env, "build", "-o", filepath.Join(bin, "probe"), "./probe")

	probeCmd := func(database string, args ...string) *exec.Cmd {
		cmd := exec.Command(filepath.Join(bin, "probe"), args...)
		cmd.Env = append(os.Environ(), "PROBE_DATABASE_URL="+database)
		return cmd
	}
	probe := func(database string, args ...string) string {
		t.Helper()
		out, err := probeCmd(database, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("probe %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	database := d.open(t, outputRoot, probe)
	var seeded map[string]string
	if err := json.Unmarshal([]byte(probe(database, "seed")), &seeded); err != nil {
		t.Fatal(err)
	}
	token, task := seeded["token"], seeded["task"]

	relay := newStandInRelay(t)
	port := freeLocalPort(t)
	base := "http://127.0.0.1:" + port
	runEnv := append(os.Environ(),
		"PORT="+port,
		"FIXTURE_AGENT_RUNS_DB_DATABASE_URL="+database,
		"SMS=sms-relay-a", "SMS_URL="+relay.server.URL, "SMS_TOKEN="+wiringRelayToken, "SMS_SENDER=+15550109999",
		"AGENT_ENDPOINT="+base+"/api/agents",
		"MCP_CONFIRMATION_KEY="+mcpWiringKey,
		"FIELD_KEYS="+durableFieldKeys,
	)
	output := &syncBuffer{}
	var server *exec.Cmd
	start := func() {
		t.Helper()
		server = exec.Command(filepath.Join(bin, "server"))
		server.Env = runEnv
		server.Stdout, server.Stderr = output, output
		if err := server.Start(); err != nil {
			t.Fatal(err)
		}
		running := server
		t.Cleanup(func() { _ = running.Process.Kill(); _, _ = running.Process.Wait() })
		for deadline := time.Now().Add(30 * time.Second); ; {
			if status, _ := httpGet(base + "/readyz"); status == http.StatusOK {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("the server is not ready within 30s:\n%s", output.String())
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	start()

	// A request of the 2026-07-28 era, from a client with the tasks
	// extension.
	request := func(ctx context.Context, bearer, method string, params map[string]any) *http.Request {
		t.Helper()
		merged := map[string]any{"_meta": map[string]any{
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
			"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "durable-e2e", "version": "1.0.0"},
			"io.modelcontextprotocol/clientCapabilities": map[string]any{"extensions": map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}},
		}}
		for key, value := range params {
			merged[key] = value
		}
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": merged})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/mcp", strings.NewReader(string(body)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", method)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		return req
	}
	rpcAs := func(t *testing.T, bearer, method string, params map[string]any) (int, map[string]any) {
		t.Helper()
		resp, err := http.DefaultClient.Do(request(context.Background(), bearer, method, params))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		text := strings.TrimSuffix(strings.TrimPrefix(string(data), "event: message\ndata: "), "\n\n")
		var answer map[string]any
		_ = json.Unmarshal([]byte(text), &answer)
		return resp.StatusCode, answer
	}
	rpc := func(t *testing.T, method string, params map[string]any) map[string]any {
		t.Helper()
		_, answer := rpcAs(t, token, method, params)
		result, _ := answer["result"].(map[string]any)
		if result == nil {
			t.Fatalf("%s answered %v\n%s", method, answer, output.String())
		}
		return result
	}
	rpcError := func(t *testing.T, method string, params map[string]any) map[string]any {
		t.Helper()
		_, answer := rpcAs(t, token, method, params)
		failure, _ := answer["error"].(map[string]any)
		if failure == nil {
			t.Fatalf("%s answered %v, want an error", method, answer)
		}
		return failure
	}
	callTask := func(t *testing.T, arguments map[string]any) string {
		t.Helper()
		created := rpc(t, "tools/call", map[string]any{"name": "get_task", "arguments": arguments})
		id, _ := created["taskId"].(string)
		if created["resultType"] != "task" || id == "" || created["ttlMs"] != float64(8000) || created["pollIntervalMs"] != float64(50) {
			t.Fatalf("a task-enabled get_task answered %v", created)
		}
		return id
	}
	waitStatus := func(t *testing.T, id, status string) map[string]any {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); ; {
			got := rpc(t, "tasks/get", map[string]any{"taskId": id})
			if got["status"] == status {
				return got
			}
			if time.Now().After(deadline) {
				t.Fatalf("task %s is %v, want %s\n%s", id, got, status, output.String())
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	// A task runs get_task's route as the caller, and its result is the
	// route's answer.
	done := callTask(t, map[string]any{"id": task})
	completed := waitStatus(t, done, "completed")
	if sc, _ := completed["result"].(map[string]any)["structuredContent"].(map[string]any); sc["title"] != "Pump overhaul" {
		t.Errorf("the completed task's result = %v", completed["result"])
	}
	// A second task of the same call is another task. (An idempotency key
	// is a tool argument only an @idempotent route takes, which get_task is
	// not: the stores' tests cover a key's task, on one replica and two.)
	first := callTask(t, map[string]any{"id": task})
	firstAt := time.Now()
	if first == done {
		t.Errorf("a second call answered the first's task %s", done)
	}
	waitStatus(t, first, "completed")

	// The cancel of a task that ended is refused; on Postgres, a call a
	// lock on its table holds up is working until tasks/cancel cancels
	// it.
	if failure := rpcError(t, "tasks/cancel", map[string]any{"taskId": done}); failure["code"] != float64(-32602) {
		t.Errorf("the cancel of a completed task answered %v", failure)
	}
	if postgres {
		hold := probeCmd(database, "hold", "20", "LOCK TABLE task IN ACCESS EXCLUSIVE MODE")
		stdout, err := hold.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := hold.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = hold.Process.Kill(); _, _ = hold.Process.Wait() })
		line := make([]byte, 5)
		if _, err := io.ReadFull(stdout, line); err != nil || string(line) != "held\n" {
			t.Fatalf("the probe did not hold the lock: %q %v", line, err)
		}
		held := callTask(t, map[string]any{"id": task})
		time.Sleep(300 * time.Millisecond)
		if got := rpc(t, "tasks/get", map[string]any{"taskId": held}); got["status"] != "working" {
			t.Errorf("the held task is %v, want working", got)
		}
		if cancelled := rpc(t, "tasks/cancel", map[string]any{"taskId": held}); cancelled["status"] != "cancelled" {
			t.Errorf("tasks/cancel answered %v", cancelled)
		}
		_ = hold.Process.Kill()
		_, _ = hold.Process.Wait()
		time.Sleep(300 * time.Millisecond)
		if got := rpc(t, "tasks/get", map[string]any{"taskId": held}); got["status"] != "cancelled" {
			t.Errorf("the cancelled task is %v once its call could go on", got)
		}
	}

	// After a restart the completed task reads the same.
	_ = server.Process.Kill()
	_, _ = server.Process.Wait()
	start()
	if got := rpc(t, "tasks/get", map[string]any{"taskId": first}); got["status"] != "completed" || got["result"] == nil {
		t.Errorf("after a restart the task reads %v", got)
	}

	// Events: the caller is offered task.changed, an anonymous one is
	// refused, and a poll with no cursor starts at the log's end.
	if status, _ := rpcAs(t, "", "events/list", nil); status != http.StatusUnauthorized {
		t.Errorf("an anonymous events/list = %d, want 401", status)
	}
	listed := rpc(t, "events/list", nil)
	if events, _ := listed["events"].([]any); len(events) != 1 || events[0].(map[string]any)["name"] != "task.changed" {
		t.Errorf("events/list = %v", listed)
	}
	// task.audited needs agents.approve, which the caller does not hold:
	// it is not listed, and poll, stream and subscribe refuse it.
	for _, method := range []string{"events/poll", "events/stream", "events/subscribe"} {
		params := map[string]any{"name": "task.audited", "cursor": "0"}
		if method == "events/subscribe" {
			params = map[string]any{"name": "task.audited", "callbackUrl": "https://hooks.example.com/a", "secret": "0123456789abcdef0123", "ttlSeconds": 600}
		}
		rpcError(t, method, params)
	}
	if polled := rpc(t, "events/poll", map[string]any{"name": "task.changed"}); polled["cursor"] != "0" {
		t.Errorf("a first poll = %v, want cursor 0", polled)
	}
	appendEvent := func(t *testing.T, eventID, state string) {
		t.Helper()
		payload := `{"id":"` + task + `","title":"Pump overhaul","state":"` + state + `"}`
		if postgres {
			probe(database, "query", `WITH n AS (INSERT INTO mcp_event_log (seq, event_id, "name", subject_table, subject_key, payload_json) SELECT COALESCE(MAX(seq), 0) + 1, CAST($1 AS UUID), 'task.changed', '', '', CAST($2 AS JSONB) FROM mcp_event_log RETURNING seq) SELECT pg_notify('superschematic_mcp_events', CAST(seq AS TEXT)) FROM n`, eventID, payload)
			return
		}
		probe(database, "query", `INSERT INTO mcp_event_log (id, seq, event_id, "name", subject_table, subject_key, payload_json) SELECT $1, COALESCE(MAX(seq), 0) + 1, $1, 'task.changed', '', '', $2 FROM mcp_event_log RETURNING seq`, eventID, payload)
	}
	appendEvent(t, "00000000-0000-4000-8000-0000000000e1", "open")
	appendEvent(t, "00000000-0000-4000-8000-0000000000e2", "done")
	polled := rpc(t, "events/poll", map[string]any{"name": "task.changed", "cursor": "0"})
	if events, _ := polled["events"].([]any); len(events) != 2 || polled["cursor"] != "2" || events[1].(map[string]any)["data"].(map[string]any)["state"] != "done" {
		t.Errorf("a poll from 0 = %v, want the two occurrences", polled)
	}

	// A stream from the log's end hears an occurrence another process
	// appends.
	streamCtx, stopStream := context.WithCancel(context.Background())
	defer stopStream()
	heard := make(chan string, 1)
	go func() {
		resp, err := http.DefaultClient.Do(request(streamCtx, token, "events/stream", map[string]any{"name": "task.changed", "cursor": "2"}))
		if err != nil {
			heard <- err.Error()
			return
		}
		defer resp.Body.Close()
		var seen strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := resp.Body.Read(buf)
			seen.Write(buf[:n])
			if strings.Contains(seen.String(), "notifications/events/occurrence") {
				heard <- seen.String()
				return
			}
			if err != nil {
				heard <- seen.String()
				return
			}
		}
	}()
	time.Sleep(500 * time.Millisecond)
	appendEvent(t, "00000000-0000-4000-8000-0000000000e3", "reopened")
	// Postgres wakes the stream by the NOTIFY; a SQLite file another
	// process writes, by the stream's poll.
	wait := 5 * time.Second
	if !postgres {
		wait = 25 * time.Second
	}
	select {
	case frames := <-heard:
		if !strings.Contains(frames, "reopened") {
			t.Errorf("the stream answered %q", frames)
		}
	case <-time.After(wait):
		t.Errorf("the stream did not hear the appended occurrence within %s", wait)
	}
	stopStream()

	// A webhook subscription is the caller's, its secret sealed, until it
	// unsubscribes.
	const secret = "whsec-durable-e2e-0123456789"
	sub := rpc(t, "events/subscribe", map[string]any{"name": "task.changed", "callbackUrl": "https://hooks.example.com/tasks", "secret": secret, "ttlSeconds": 600})
	subID, _ := sub["subscriptionId"].(string)
	if subID == "" || sub["cursor"] != "3" {
		t.Fatalf("events/subscribe answered %v", sub)
	}
	var stored []map[string]string
	if err := json.Unmarshal([]byte(probe(database, "query", `SELECT secret, callback_url FROM mcp_event_subscription`)), &stored); err != nil || len(stored) != 1 {
		t.Fatalf("the subscriptions: %v %v", stored, err)
	}
	if stored[0]["secret"] == secret || !strings.HasPrefix(stored[0]["secret"], "v1:") || stored[0]["callback_url"] != "https://hooks.example.com/tasks" {
		t.Errorf("the stored subscription = %v, want its secret sealed", stored[0])
	}
	if got := rpc(t, "events/unsubscribe", map[string]any{"subscriptionId": subID}); got["unsubscribed"] != true {
		t.Errorf("events/unsubscribe answered %v", got)
	}
	if got := rpc(t, "events/unsubscribe", map[string]any{"subscriptionId": subID}); got["unsubscribed"] != false {
		t.Errorf("a second events/unsubscribe answered %v", got)
	}

	// The task's TTL, 8s, ends it.
	time.Sleep(time.Until(firstAt.Add(8500 * time.Millisecond)))
	if failure := rpcError(t, "tasks/get", map[string]any{"taskId": first}); failure["code"] != float64(-32602) {
		t.Errorf("an expired task answered %v", failure)
	}
	if strings.Contains(output.String(), durableFieldKeys) || strings.Contains(output.String(), secret) {
		t.Errorf("a key or a webhook secret reached the logs")
	}
}
