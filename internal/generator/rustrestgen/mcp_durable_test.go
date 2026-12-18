package rustrestgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// The fixture of an MCP endpoint's durable tasks and events (#1106):
// fixture-mcp-durable-api, whose tool runs as a task and whose
// @mcpEvents(Ticket) set offers ticket.changed by webhook too, over
// fixture-mcp-durable-db, which declares @mcpTasks("tasks"), the
// @mcpTasks("work") queue, @mcpEvents("log"), its subscriptions and
// deliveries' queue, and the notifier, whose worker the API declares. The
// API declares no @worker of the work queue or the deliveries' queue, so
// the server runs them.
const (
	mcpDurableAPI = "fixture-mcp-durable-api"
	mcpDurableDB  = "fixture-mcp-durable-db"
)

// mcpDurableOutput is fixture-mcp-durable-api's crate with outputs.api.mcp
// on and its Deps set, over Postgres or, with sqlite, the SQLite file.
func mcpDurableOutput(t *testing.T, sqlite bool, workers ...WorkerInfo) *APIOutput {
	t.Helper()
	output, err := mcpDurableDeps(t, sqlite, nil, "mcp_durable_field_keys", workers...)
	if err != nil {
		t.Fatalf("set deps: %v", err)
	}
	return output
}

// mcpDurableDeps is mcpDurableOutput with the API changed by mutate, when
// set, and fieldKeys its Deps' field of the field keys: SetDeps' error.
func mcpDurableDeps(t *testing.T, sqlite bool, mutate func(api *ir.Schema), fieldKeys string, workers ...WorkerInfo) (*APIOutput, error) {
	t.Helper()
	db, err := loader.LoadService(filepath.Join(fixturesDir, mcpDurableDB))
	if err != nil {
		t.Fatalf("load %s: %v", mcpDurableDB, err)
	}
	api, err := loader.LoadService(filepath.Join(fixturesDir, mcpDurableAPI))
	if err != nil {
		t.Fatalf("load %s: %v", mcpDurableAPI, err)
	}
	if mutate != nil {
		mutate(api)
	}
	outDir := t.TempDir()
	output, err := generateFrom(api, apiSource{upstream: mcpDurableDB, upstreamIR: db}, Options{
		SchemaName:   mcpDurableAPI,
		Dependencies: map[string]*ir.Schema{mcpDurableDB: db},
		TypesCrate:   "schemas-" + mcpDurableAPI + "-types",
		TypesDir:     filepath.Join(outDir, "types", "rust", mcpDurableAPI),
		OutputDir:    filepath.Join(outDir, "api", mcpDurableAPI),
		Clock:        codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		MCP:          true,
	})
	if err != nil || output == nil {
		t.Fatalf("generate %s: %v, %v", mcpDurableAPI, output, err)
	}
	output.Workers = append(output.Workers, workers...)
	return output, output.SetDeps(DepsInfo{
		Database:           mcpDurableDB,
		SQLite:             sqlite,
		DatabaseTypesCrate: naming.Default().RustTypesCrate(mcpDurableDB),
		DatabaseTypesPath:  "../../types/rust/" + mcpDurableDB,
		FieldKeys:          fieldKeys,
	})
}

// TestMcpWebhooksTakeTheFieldKeys: an API that serves no table operation
// still reads the field keys from its config for its webhook
// subscriptions, and delivers them, and one whose Deps names no field keys
// is refused, since its webhooks would never be kept (#1106).
func TestMcpWebhooksTakeTheFieldKeys(t *testing.T) {
	noTableOperations := func(api *ir.Schema) {
		for _, set := range api.OperationSets {
			for _, op := range set.Operations {
				op.TableOperation = nil
			}
		}
	}
	output, err := mcpDurableDeps(t, false, noTableOperations, "mcp_durable_field_keys")
	if err != nil {
		t.Fatalf("set deps: %v", err)
	}
	if output.TableFieldKeys() || !output.McpSubscriptionKeys() || !output.ServerRunsMcpWebhooks() {
		t.Fatalf("table keys %v, subscription keys %v, webhooks %v: want the subscriptions' keys and their deliveries", output.TableFieldKeys(), output.McpSubscriptionKeys(), output.ServerRunsMcpWebhooks())
	}
	outDir := t.TempDir()
	if err := WriteAPI(output, outDir); err != nil {
		t.Fatal(err)
	}
	wiring, err := os.ReadFile(filepath.Join(outDir, "src", WiringFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		".with_keys(Arc::new(crate::runtime::orm::FieldKeyring::parse(&deps.config.mcp_durable_field_keys)?))",
		"mcp_events.with_subscriptions(&McpEventSubscriptionTable::DEFAULT, Arc::clone(keys));",
		"pub async fn run_mcp_webhook_deliveries(",
	} {
		if !strings.Contains(string(wiring), want) {
			t.Errorf("src/wiring.rs lacks %q:\n%s", want, wiring)
		}
	}
	if _, err := mcpDurableDeps(t, false, noTableOperations, ""); err == nil || !strings.Contains(err.Error(), "offers webhook delivery") {
		t.Errorf("no field keys: %v, want the build refused", err)
	}
}

// TestWriteRustAPIGoldenMcpDurableWiring pins the wiring of
// fixture-mcp-durable-api on Postgres and on its SQLite file (#1106):
// src/wiring.rs builds the MCP endpoint's task set over the tasks table,
// enqueuing on the work queue and reading each tool's task configuration
// from the router's tool table, and its event set over the log with the
// router's event definitions; Wired::run_mcp_tasks, which the server
// runs, runs each task through Wire::mcp_task_runner, by default the
// generated runner over the endpoint's routes, or a @worker of the work
// queue does; and the router's mcp module is the crate's, for its tables. Regenerate with:
//
//	go test ./internal/generator/rustrestgen -run TestWriteRustAPIGoldenMcpDurableWiring -update
func TestWriteRustAPIGoldenMcpDurableWiring(t *testing.T) {
	for _, c := range []struct {
		root   string
		sqlite bool
		want   []string
	}{
		{"testdata/golden", false, []string{
			"let mcp_tasks = SqlTaskSet::postgres(deps.db.clone(), &McpTaskTable::DEFAULT)",
			"PostgresQueue::<McpTaskWork>::new(self.tables.pool().clone(), definition);",
			"pub fn mcp_events_on(&self, hub: &SubscriptionHub) -> Arc<dyn EventSet> {",
		}},
		{"testdata/golden-sqlite", true, []string{
			"let mcp_tasks = SqlTaskSet::sqlite(deps.db.clone(), &McpTaskTable::DEFAULT)",
			"PartQueue::<McpTaskWork>::of(&Store::from(self.tables.clone()), definition)?;",
		}},
	} {
		output := mcpDurableOutput(t, c.sqlite)
		w := output.Wiring()
		if w == nil || w.McpTasks != "mcp_task" || w.McpWork != "McpTaskWork" || w.McpWorkConst != "MCP_TASK_WORK_QUEUE" || w.McpEventLog != "mcp_event_log" || w.SQLite != c.sqlite {
			t.Fatalf("wiring = %+v, want the tasks, the work queue and the log", w)
		}
		if len(output.RuntimeWorkers) != 1 || output.RuntimeWorkers[0].Runtime != RuntimeNotifier || len(output.Workers) != 0 || !output.ServerRunsMcpTasks() || !output.ServerRunsMcpWebhooks() {
			t.Fatalf("runtime workers %+v, workers %+v, want the notifier's: the server runs the tasks and the webhooks", output.RuntimeWorkers, output.Workers)
		}
		if w.McpDeliveries != "McpEventDelivery" || len(output.MCP.Bridged) != 1 || output.MCP.Bridged[0] != (BridgedEvent{Name: "ticket.changed", Table: "Ticket", Event: "ticket.changed", View: "TicketView", RequiresAuth: true, Webhook: true}) {
			t.Fatalf("deliveries %q, bridged %+v, want ticket.changed bridged with webhooks", w.McpDeliveries, output.MCP.Bridged)
		}
		generated := writeWiringGolden(t, c.root, mcpDurableAPI, output, "src/wiring.rs", "src/deps.rs", "src/router.rs")
		for _, want := range append([]string{
			"let mcp_work = QueueDefinition::parse(database_types::queues::MCP_TASK_WORK_QUEUE)?;",
			".with_work_queue(mcp_work)",
			".with_tools_json(crate::router::mcp::TOOLS)?;",
			"serde_json::from_str(crate::router::mcp::EVENTS)?;",
			"fn mcp_task_runner(&self, runner: Arc<dyn McpTaskRunner>) -> Arc<dyn McpTaskRunner> {",
			"mcp_task_runner: wire.mcp_task_runner(Arc::new(mcp_route_runner.clone())),",
			"pub fn mcp_route_runner(&self) -> McpRouteTaskRunner {",
			"pub fn with_mcp_task_permissions(",
			"pub fn mcp_tasks(&self) -> Arc<dyn TaskSet> {",
			"pub fn mcp_events(&self) -> Arc<dyn EventSet> {",
			"pub async fn run_mcp_tasks(",
			"McpTaskWorker::new(self.mcp_tasks.clone(), Arc::clone(&self.mcp_task_runner));",
			"fn mcp_task_permissions(&self) -> Option<Arc<dyn McpTaskPermissions>> {",
			"worker = worker.with_current_permissions(Arc::clone(permissions));",
			"let mcp_webhook_policy = WebhookPolicy::from_env()?;",
			"EventSource::new(\"ticket.changed\", \"Ticket\", \"ticket.changed\")",
			".viewed_as::<crate::types::TicketView>(),",
			".requiring_auth([\"ticket.changed\"])",
			"let notifier = notifier.with_routed_events(Arc::new(mcp_bridge));",
			"Arc::new(NotifierSubjectAuthorizer::new(notifier.clone()))",
			"pub async fn run_mcp_webhook_deliveries(",
			"self.mcp_webhook_deliveries.worker_queue(queue),",
		}, c.want...) {
			if !strings.Contains(generated["src/wiring.rs"], want) {
				t.Errorf("src/wiring.rs does not contain %q:\n%s", want, generated["src/wiring.rs"])
			}
		}
		if !strings.Contains(generated["src/router.rs"], "pub(crate) mod mcp;") {
			t.Errorf("the router's mcp module is not the crate's")
		}
		if strings.Contains(generated["src/deps.rs"], "async fn run_mcp_tasks(") {
			t.Errorf("Workers has a method for the work queue's worker:\n%s", generated["src/deps.rs"])
		}
		// With a @worker of the work queue, the worker runs the tasks
		// through Wired, and the server does not.
		worker := mcpDurableOutput(t, c.sqlite, WorkerInfo{Name: "RunMcpTasks", Method: "run_mcp_tasks", Queue: "McpTaskWork", QueueConst: "MCP_TASK_WORK_QUEUE"})
		if len(worker.RuntimeWorkers) != 2 || worker.RuntimeWorkers[0].Runtime != RuntimeNotifier || worker.RuntimeWorkers[1].Runtime != RuntimeMcpTasks || worker.ServerRunsMcpTasks() {
			t.Fatalf("runtime workers %+v: want Notify and RunMcpTasks the runtime's", worker.RuntimeWorkers)
		}
		outDir := t.TempDir()
		if err := WriteAPI(worker, outDir); err != nil {
			t.Fatal(err)
		}
		wiring, err := os.ReadFile(filepath.Join(outDir, "src", WiringFile))
		if err != nil {
			t.Fatal(err)
		}
		if run := "pub async fn " + worker.RuntimeWorkers[1].RunFunc() + "("; !strings.Contains(string(wiring), run) || strings.Contains(string(wiring), "pub async fn run_mcp_tasks(") {
			t.Errorf("src/wiring.rs with a @worker of the work queue lacks %s, or has run_mcp_tasks:\n%s", run, wiring)
		}
	}
	if queues := RuntimeQueues(mustLoad(t, mcpDurableDB)); !queues["McpTaskWork"] || !queues["McpEventDelivery"] {
		t.Errorf("RuntimeQueues %v leaves the work or the deliveries' queue to the implementation", queues)
	}
}

// TestMcpStoresWiringNeedsTheTables: a database with none of the tables
// has no MCP store in its wiring, and one with an event log alone builds
// no task set.
func TestMcpStoresWiringNeedsTheTables(t *testing.T) {
	db := mustLoad(t, mcpDurableDB)
	if w := wiringOf(db, false); !w.McpStores() || w.McpTasks == "" {
		t.Fatalf("wiring %+v, want the MCP stores", w)
	}
	delete(db.Types, "McpTask")
	delete(db.Types, "McpTaskWork")
	if w := wiringOf(db, false); w == nil || w.McpTasks != "" || w.McpWork != "" || w.McpEventLog != "mcp_event_log" {
		t.Errorf("an event log alone: %+v", w)
	}
	for _, name := range []string{"McpEventLog", "Notice", "Delivery", "NoticeRoute", "NoticeWork"} {
		delete(db.Types, name)
	}
	if w := wiringOf(db, false); w != nil {
		t.Errorf("no MCP table: wiring %+v, want none", w)
	}
}

func mustLoad(t *testing.T, service string) *ir.Schema {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
	if err != nil {
		t.Fatalf("load %s: %v", service, err)
	}
	return schema
}

// TestMcpEventTablesNameTheirTenant: a @tenantScoped log and subscriptions
// hand the event set their tenant column, so its statements name the
// tenant, and @tenantGlobal ones, or ones of no tenancy, do not (#1166).
func TestMcpEventTablesNameTheirTenant(t *testing.T) {
	db := mustLoad(t, mcpDurableDB)
	w := wiringOf(db, false)
	if w.McpEventLogTableExpr() != "&McpEventLogTable::DEFAULT" || w.McpEventSubscriptionTableExpr() != "&McpEventSubscriptionTable::DEFAULT" {
		t.Fatalf("no tenancy: %s, %s", w.McpEventLogTableExpr(), w.McpEventSubscriptionTableExpr())
	}
	for _, part := range []string{ir.MCPEventsPartLog, ir.MCPEventsPartSubscriptions} {
		db.MCPEventsPart(part).TenantScoped = true
	}
	w = wiringOf(db, false)
	if got, want := w.McpEventLogTableExpr(), "&McpEventLogTable {\n            tenant: Some(\"tenant_id\"),\n            ..McpEventLogTable::DEFAULT\n        }"; got != want {
		t.Errorf("a tenant's log:\n%s\nwant\n%s", got, want)
	}
	if got, want := w.McpEventSubscriptionTableExpr(), "&McpEventSubscriptionTable {\n                tenant: Some(\"tenant_id\"),\n                ..McpEventSubscriptionTable::DEFAULT\n            }"; got != want {
		t.Errorf("a tenant's subscriptions:\n%s\nwant\n%s", got, want)
	}
	for _, part := range []string{ir.MCPEventsPartLog, ir.MCPEventsPartSubscriptions} {
		db.MCPEventsPart(part).TenantGlobal = true
	}
	w = wiringOf(db, false)
	if w.McpEventLogTenant != "" || w.McpEventSubscriptionsTenant != "" {
		t.Errorf("@tenantGlobal tables: %q, %q, want no tenant", w.McpEventLogTenant, w.McpEventSubscriptionsTenant)
	}
}

// TestMcpTaskTableNamesItsTenant: a @tenantScoped tasks table hands the
// task set its tenant column, so its statements name the tenant, and a
// @tenantGlobal one, or one of no tenancy, does not (#1269). The work
// queue's descriptor says the queue is a tenant's, as any queue's does.
func TestMcpTaskTableNamesItsTenant(t *testing.T) {
	db := mustLoad(t, mcpDurableDB)
	w := wiringOf(db, false)
	if w.McpTaskTableExpr() != "&McpTaskTable::DEFAULT" {
		t.Fatalf("no tenancy: %s", w.McpTaskTableExpr())
	}
	tasks := db.MCPTasksPart(ir.MCPTasksPartTasks)
	tasks.TenantScoped = true
	w = wiringOf(db, false)
	if got, want := w.McpTaskTableExpr(), "&McpTaskTable {\n            tenant: Some(\"tenant_id\"),\n            ..McpTaskTable::DEFAULT\n        }"; got != want {
		t.Errorf("a tenant's tasks:\n%s\nwant\n%s", got, want)
	}
	w.McpTasks = "agent_task"
	if got, want := w.McpTaskTableExpr(), "&McpTaskTable {\n            table: \"agent_task\",\n            tenant: Some(\"tenant_id\"),\n            ..McpTaskTable::DEFAULT\n        }"; got != want {
		t.Errorf("a tenant's tasks under another name:\n%s\nwant\n%s", got, want)
	}
	tasks.TenantGlobal = true
	if w = wiringOf(db, false); w.McpTasksTenant != "" {
		t.Errorf("a @tenantGlobal table: %q, want no tenant", w.McpTasksTenant)
	}
}
