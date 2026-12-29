package rustrestgen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The runtime parts of an API's database that a generated Rust server
// builds itself (#620, #622, #617, #610): the notifier (D191) with its
// inbox and relay routes, the agent dispatcher (D193) with its routes and
// its MCP endpoint's call gate, the inbound path (D193), the calendar and
// search routes (D188), and the grants' authenticator and the access log
// (D181). src/wiring.rs builds them over the API's database, in the order
// they take each other, and hands each to the implementation's Wire, whose
// methods' defaults are the generated wiring, so an app changes or adds to
// a part where it needs to. Deps holds the notifier, the dispatcher and the
// inbound path, a server mounts their routes, and a @worker of a queue the
// runtime handles runs through them with no method of the Workers trait:
// the parts' queues, a @searchable declaration's, and an @audience
// declaration's (#734), whose worker resolves a changed parent's children.
// On Postgres, over the pool, or on the database's SQLite file when its DB
// service lists sqlite first (D116, #725): the parts are built over the
// file's Tables, the grants' authenticator and the access log are
// access::sqlite's, the calendar's and the search's routes and tools are
// their sqlite modules', and each queue is claimed on the file, an
// @audience queue's resolving each batch in a write of the file (#734).

// WiringFile is the module of the API crate that builds the runtime parts.
const WiringFile = "wiring.rs"

// WiringFunc is the function an implementation of an API whose database
// has runtime parts declares (#620): the Wire that shapes them.
const WiringFunc = "create_wiring"

// The runtime a RuntimeWorker's queue is handled by.
const (
	RuntimeNotifier = "notifier"
	RuntimeAgents   = "agents"
	RuntimeRuns     = "runs"
	RuntimeSearch   = "search"
	RuntimeAudience = "audience"
	RuntimeMentions = "mentions"
	RuntimeMcpTasks = "mcptasks"
	// RuntimeMcpWebhooks is the @mcpEvents("deliveries") queue's: each
	// message a webhook delivery (#1106).
	RuntimeMcpWebhooks = "mcpwebhooks"
)

// DepsWiring is what src/wiring.rs builds over the API's database.
type DepsWiring struct {
	// SQLite is whether the database's DB service lists sqlite first
	// (D116): the parts are then built over its SQLite file (#725).
	SQLite bool

	// Dispatch is the notifier's @notifier("dispatch") queue class, empty
	// for a database without the notifier, and DispatchConst the constant
	// its descriptor is in the database's Rust types.
	Dispatch      string
	DispatchConst string

	// PushDevices reports whether the database declares @notifier("pushDevices") (#932).
	PushDevices bool

	// Requests is the agent dispatcher's @agents("requests") queue, empty
	// without the orchestration.
	Requests      string
	RequestsConst string

	// RunRequests is the @runRequests queue (D157), which the inbound path
	// enqueues and the dispatcher takes, empty without one.
	RunRequests      string
	RunRequestsConst string

	// Inbound is whether the database holds the inbound path's tables:
	// the conversations, the messages and the channel identities, with
	// the run requests queue and the notifier it is built over.
	Inbound bool

	// Search are the queues of the database's @searchable declarations,
	// sorted (D155), each a SearchQueue.
	Search []SearchQueue

	// SearchEnvironment is whether a Postgres @searchable database sets
	// outputs.sql.search.environment (#740): Wired accepts stack-level
	// environment search wiring pointing at the stack's search database.
	SearchEnvironment bool

	// Audience are the queues of the database's @audience declarations
	// (D156, #734), sorted, whose worker resolves a changed parent's
	// children again a batch at a time (orm::resolve_audience).
	Audience []SearchQueue

	// Mentions are the queues of the database's @mentions declarations
	// (#1348), sorted, whose worker hands the notifier the people a write
	// added to those a row's documents mention (Notifier::mentioned). The
	// loader takes @mentions only beside the notifier.
	Mentions []SearchQueue

	// Calendar is whether a table is a @calendarSource (D152).
	Calendar bool

	// Grants is whether the database holds @accessGrants and the UserRole
	// table its roles are rows of (D156), and AccessLog whether it holds
	// an @accessLog table.
	Grants    bool
	AccessLog bool

	// Teams is whether the database holds @teamMembers (#735): the
	// caller's teams go on its principal, read on every call.
	Teams bool

	// Links is whether the database holds @shareLinks (#1360): a request's
	// link is resolved on every call.
	Links bool

	// McpTasks is the SQL name of the @mcpTasks("tasks") table (#1106),
	// empty without one, and McpWork the @queue() @mcpTasks("work") class,
	// whose worker runs each task, with McpWorkConst its descriptor's
	// constant. A server's MCP endpoint keeps its tasks there.
	McpTasks     string
	McpWork      string
	McpWorkConst string

	// McpTasksTenant is the tenant column of the tasks table when it is
	// @tenantScoped (#1269), empty for a table of the deployment: the task
	// set names the tenant in each statement on it. The work queue's
	// descriptor says whether the queue is a tenant's, as any queue's
	// does (#923).
	McpTasksTenant string

	// McpEventLog is the SQL name of the @mcpEvents("log") table (#1106),
	// empty without one, and McpEventSubscriptions the
	// @mcpEvents("subscriptions") table's, whose class McpEventSubscription
	// names, empty without one. A server's MCP endpoint keeps its events'
	// occurrences, and its webhook subscriptions, there.
	McpEventLog           string
	McpEventSubscriptions string
	McpEventSubscription  string

	// McpEventLogTenant and McpEventSubscriptionsTenant are the tenant
	// columns of the log and the subscriptions when they are @tenantScoped
	// (#1166), empty for a table of the deployment: the event set names
	// the tenant in each statement on them.
	McpEventLogTenant           string
	McpEventSubscriptionsTenant string

	// McpWebhookEndpoints is whether the subscriptions' table keeps webhook
	// endpoints too (#821), which each API over the database leaves to
	// their owner and signs for with a rotated secret.
	McpWebhookEndpoints bool

	// McpDeliveries is the @queue() @mcpEvents("deliveries") class
	// (#1106), empty without one or without the subscriptions, with
	// McpDeliveriesConst its descriptor's constant: each message a
	// delivery of an occurrence to a webhook.
	McpDeliveries      string
	McpDeliveriesConst string

	// ModerationRestrictionsTable is the SQL table name of the database's
	// @moderation("restrictions") table (#931), which wrap_authenticator
	// enforces via ModerationAuthenticator when non-empty.
	ModerationRestrictionsTable string
}

// SearchQueue is a @searchable declaration's queue, or an @audience or a
// @mentions declaration's: its class and its descriptor's constant.
type SearchQueue struct {
	Queue string
	Const string
}

// Notifier is whether the database has the notifier.
func (w *DepsWiring) Notifier() bool { return w != nil && w.Dispatch != "" }

// Agents is whether the database has the agent orchestration.
func (w *DepsWiring) Agents() bool { return w != nil && w.Requests != "" }

// wiringOf is the wiring of db, nil for a database with none of its parts;
// sqlite is whether its DB service lists sqlite first (#725).
func wiringOf(db *ir.Schema, sqlite bool) *DepsWiring {
	if db == nil {
		return nil
	}
	w := &DepsWiring{SQLite: sqlite}
	if t := db.NotifierTable(ir.NotifierDispatch); t != nil {
		w.Dispatch, w.DispatchConst = t.Name, rustgen.QueueConst(t.Name)
		w.PushDevices = db.NotifierTable(ir.NotifierPushDevices) != nil
	}
	if t := db.AgentsTable(ir.AgentRequests); t != nil {
		w.Requests, w.RequestsConst = t.Name, rustgen.QueueConst(t.Name)
	}
	if t := db.RunRequestsQueue(); t != nil {
		w.RunRequests, w.RunRequestsConst = t.Name, rustgen.QueueConst(t.Name)
	}
	w.Inbound = w.Notifier() && w.RunRequests != "" && db.ConversationsTable(ir.ConversationsPart) != nil && db.ConversationsTable("messages") != nil && db.ChannelIdentitiesTable() != nil
	seen := map[string]bool{}
	for _, td := range db.SearchableTables() {
		if q := td.Searchable.Queue; q != "" && !seen[q] {
			seen[q] = true
			w.Search = append(w.Search, SearchQueue{Queue: q, Const: rustgen.QueueConst(q)})
		}
	}
	slices.SortFunc(w.Search, func(a, b SearchQueue) int { return strings.Compare(a.Queue, b.Queue) })
	w.SearchEnvironment = len(w.Search) > 0 && !sqlite && db.SearchesEnvironment()
	for _, td := range db.AudienceTables() {
		if q := td.Audience.Queue; q != "" && !slices.ContainsFunc(w.Audience, func(a SearchQueue) bool { return a.Queue == q }) {
			w.Audience = append(w.Audience, SearchQueue{Queue: q, Const: rustgen.QueueConst(q)})
		}
	}
	slices.SortFunc(w.Audience, func(a, b SearchQueue) int { return strings.Compare(a.Queue, b.Queue) })
	if w.Notifier() {
		for _, td := range db.MentionsTables() {
			if q := td.Mentions.Queue; q != "" && !slices.ContainsFunc(w.Mentions, func(m SearchQueue) bool { return m.Queue == q }) {
				w.Mentions = append(w.Mentions, SearchQueue{Queue: q, Const: rustgen.QueueConst(q)})
			}
		}
		slices.SortFunc(w.Mentions, func(a, b SearchQueue) int { return strings.Compare(a.Queue, b.Queue) })
	}
	for _, td := range db.Types {
		if td != nil && len(td.CalendarSources) > 0 {
			w.Calendar = true
		}
	}
	w.Grants = db.AccessGrantsTable() != nil && db.UserRoleTable() != nil
	w.AccessLog = db.AccessLogTable() != nil
	w.Teams = db.TeamMembersTable() != nil
	w.Links = db.ShareLinksTable() != nil
	if restr := db.ModerationTable(ir.ModerationRestrictions); restr != nil {
		w.ModerationRestrictionsTable = sqlNameOf(restr)
	}
	if t := db.MCPTasksPart(ir.MCPTasksPartTasks); t != nil {
		w.McpTasks, w.McpTasksTenant = sqlNameOf(t), mcpEventsTenant(t)
		if q := db.MCPTasksPart(ir.MCPTasksPartWork); q != nil {
			w.McpWork, w.McpWorkConst = q.Name, rustgen.QueueConst(q.Name)
		}
	}
	if t := db.MCPEventsPart(ir.MCPEventsPartLog); t != nil {
		w.McpEventLog, w.McpEventLogTenant = sqlNameOf(t), mcpEventsTenant(t)
		if s := db.MCPEventsPart(ir.MCPEventsPartSubscriptions); s != nil {
			w.McpEventSubscriptions, w.McpEventSubscription = sqlNameOf(s), s.Name
			w.McpEventSubscriptionsTenant = mcpEventsTenant(s)
			w.McpWebhookEndpoints = s.KeepsWebhookEndpoints()
			if d := db.MCPEventsPart(ir.MCPEventsPartDeliveries); d != nil {
				w.McpDeliveries, w.McpDeliveriesConst = d.Name, rustgen.QueueConst(d.Name)
			}
		}
	}
	if !w.Notifier() && !w.Agents() && len(w.Search) == 0 && len(w.Audience) == 0 && !w.Calendar && !w.Grants && !w.AccessLog && !w.Teams && !w.Links && w.ModerationRestrictionsTable == "" && w.McpTasks == "" && w.McpEventLog == "" {
		return nil
	}
	return w
}

// sqlNameOf is td's SQL table name: its own, or its class's in snake case.
func sqlNameOf(td *ir.TypeDef) string {
	if td.SQLName != "" {
		return td.SQLName
	}
	return codegen.ToSnakeCase(td.Name)
}

// McpStores reports whether the database keeps an MCP endpoint's tasks or
// events (#1106).
func (w *DepsWiring) McpStores() bool {
	return w != nil && (w.McpTasks != "" || w.McpEventLog != "")
}

// HasRuntimeParts reports whether a Rust API over db builds its runtime
// parts, on either dialect.
func HasRuntimeParts(db *ir.Schema) bool { return wiringOf(db, false) != nil }

// RuntimeOf is the runtime that handles a message of queue, empty for a
// queue an implementation's Workers handle. A @runRequests queue is the
// dispatcher's when the database has the orchestration, and the
// implementation's otherwise.
func (w *DepsWiring) RuntimeOf(queue string) string {
	switch {
	case w == nil || queue == "":
		return ""
	case queue == w.Dispatch:
		return RuntimeNotifier
	case queue == w.Requests:
		return RuntimeAgents
	case queue == w.RunRequests && w.Agents() && w.Inbound:
		return RuntimeRuns
	case slices.ContainsFunc(w.Search, func(q SearchQueue) bool { return q.Queue == queue }):
		return RuntimeSearch
	case slices.ContainsFunc(w.Audience, func(q SearchQueue) bool { return q.Queue == queue }):
		return RuntimeAudience
	case slices.ContainsFunc(w.Mentions, func(q SearchQueue) bool { return q.Queue == queue }):
		return RuntimeMentions
	case queue == w.McpWork:
		return RuntimeMcpTasks
	case queue == w.McpDeliveries:
		return RuntimeMcpWebhooks
	}
	return ""
}

// RuntimeQueues are the queues of db whose @worker the runtime handles
// (#620, #622, #617, #734): what a build's check of an implementation's
// Workers leaves out, on either dialect.
func RuntimeQueues(db *ir.Schema) map[string]bool {
	out := map[string]bool{}
	w := wiringOf(db, false)
	for _, q := range []string{w.dispatchOf(), w.requestsOf(), w.runRequestsOf(), w.mcpWorkOf(), w.mcpDeliveriesOf()} {
		if q != "" && w.RuntimeOf(q) != "" {
			out[q] = true
		}
	}
	if w != nil {
		for _, q := range slices.Concat(w.Search, w.Audience, w.Mentions) {
			out[q.Queue] = true
		}
	}
	return out
}

func (w *DepsWiring) mcpWorkOf() string {
	if w == nil {
		return ""
	}
	return w.McpWork
}

func (w *DepsWiring) mcpDeliveriesOf() string {
	if w == nil {
		return ""
	}
	return w.McpDeliveries
}

func (w *DepsWiring) dispatchOf() string {
	if w == nil {
		return ""
	}
	return w.Dispatch
}

func (w *DepsWiring) requestsOf() string {
	if w == nil {
		return ""
	}
	return w.Requests
}

func (w *DepsWiring) runRequestsOf() string {
	if w == nil {
		return ""
	}
	return w.RunRequests
}

// HasWiring reports whether the crate writes src/wiring.rs: its Deps'
// database has a runtime part.
func (o *APIOutput) HasWiring() bool { return o.Deps != nil && o.Deps.Wiring != nil }

// Wiring is the crate's wiring, nil without one.
func (o *APIOutput) Wiring() *DepsWiring {
	if o.Deps == nil {
		return nil
	}
	return o.Deps.Wiring
}

// WiringAuthenticates reports whether src/wiring.rs wraps the API's
// authenticator: in the grants' authenticator, the caller's teams (#735),
// the share links' (#1360), the access log, or each (#610), for both custom-auth and user-model APIs.
func (o *APIOutput) WiringAuthenticates() bool {
	w := o.Wiring()
	return w != nil && o.HasAuth && (w.Grants || w.Teams || w.Links || w.AccessLog || w.ModerationRestrictionsTable != "")
}

// KeepsWire reports whether Wired keeps the implementation's Wire, which it
// asks for more after it is built: the authenticator, or the options of the
// moderation or erasure service.
func (o *APIOutput) KeepsWire() bool { return o.WiringAuthenticates() || o.HasErasureService() }

// RoutesAuthenticator is the expression of Implementations' authenticator
// the wiring's routes establish their callers with (Wired::routes): the
// implementation's, wrapped, or the identity runtime's; None for an API no
// route of which needs a caller.
func (o *APIOutput) RoutesAuthenticator() string {
	switch {
	case o.Identity != nil:
		return "Some(implementations.authenticator.clone() as Arc<dyn Authenticator>)"
	case o.HasAuth:
		return "Some(implementations.authenticator.clone())"
	}
	return "None"
}

// setWiring reads the wiring of deps' database, on Postgres or on its
// SQLite file (#725), into deps, and moves the @worker classes of the
// queues the runtime handles out of Workers into RuntimeWorkers.
func (o *APIOutput) setWiring(deps *DepsInfo) error {
	deps.Wiring, deps.Moderation, deps.Erasure = nil, nil, nil
	workers := append(slices.Clone(o.Workers), o.RuntimeWorkers...)
	slices.SortFunc(workers, func(a, b WorkerInfo) int { return strings.Compare(a.Name, b.Name) })
	o.Workers, o.RuntimeWorkers = nil, nil
	if deps.Database != "" {
		deps.Wiring = wiringOf(o.databases[deps.Database], deps.SQLite)
		moderation, err := sqlutil.ModerationOf(o.databases[deps.Database], o.moderationOperations)
		if err != nil {
			return fmt.Errorf("rustrestgen: %s: %w", o.SchemaName, err)
		}
		deps.Moderation = moderation
		erasure, err := sqlutil.ErasureOf(o.databases[deps.Database], o.erasureOperations)
		if err != nil {
			return fmt.Errorf("rustrestgen: %s: %w", o.SchemaName, err)
		}
		deps.Erasure = erasure
		if deps.Wiring == nil && erasure != nil && !deps.SQLite {
			// The erasure service is a part of its own: Wire::erasure sets
			// its options.
			deps.Wiring = &DepsWiring{SQLite: deps.SQLite}
		}
	}
	for _, w := range workers {
		runtime := deps.Wiring.RuntimeOf(w.Queue)
		if o.ImportsWork(w.Queue) {
			runtime = RuntimeImports
		}
		if runtime != "" {
			w.Runtime = runtime
			o.RuntimeWorkers = append(o.RuntimeWorkers, w)
			continue
		}
		w.Runtime = ""
		o.Workers = append(o.Workers, w)
	}
	if deps.Wiring != nil && deps.DatabaseTypesCrate == "" {
		return fmt.Errorf("rustrestgen: %s's server builds the runtime parts of %s (#620, #622), over its Rust types' repositories and queues, and its Deps names none of them", o.SchemaName, deps.Database)
	}
	return nil
}

// WiredWorkers are the RuntimeWorkers whose queue src/wiring.rs runs: all
// but the imports', which the runtime's Imports runs (#820).
func (o *APIOutput) WiredWorkers() []WorkerInfo {
	return slices.DeleteFunc(slices.Clone(o.RuntimeWorkers), func(w WorkerInfo) bool { return w.Runtime == RuntimeImports })
}

// RunFunc is the method of Wired that runs a RuntimeWorker's queue:
// run_notice_work.
func (w WorkerInfo) RunFunc() string {
	return "run_" + rustutil.ToSnakeCase(w.Queue)
}

// WiringStruct is the struct the scaffold implements Wire with: ShopWiring.
func (s ImplementationScaffold) WiringStruct() string {
	return rustutil.ToPascalCase(s.SchemaName) + "Wiring"
}

// RunsRequests reports whether src/wiring.rs runs the run requests queue
// through the agent dispatcher.
func (w *DepsWiring) RunsRequests() bool { return w.RuntimeOf(w.runRequestsOf()) == RuntimeRuns }

// RunsRuntime reports whether a RuntimeWorker of the API runs through the
// part runtime names, so src/wiring.rs names what its run takes.
func (o *APIOutput) RunsRuntime(runtime string) bool {
	return slices.ContainsFunc(o.RuntimeWorkers, func(w WorkerInfo) bool { return w.Runtime == runtime })
}

// WiringQueueUse is src/wiring.rs's use of the runtime's queue module:
// the descriptors its parts and its search and audience workers parse, the
// error its workers' runs fail with, and the queue a search or an audience
// worker claims from on Postgres (on SQLite, a PartQueue over the file).
func (o *APIOutput) WiringQueueUse() string {
	w := o.Wiring()
	var names []string
	claims := o.RunsRuntime(RuntimeSearch) || o.RunsRuntime(RuntimeAudience) || o.RunsMcpTasks() || o.DeliversMcpWebhooks()
	if claims && !w.SQLite {
		names = append(names, "PostgresQueue")
	}
	if w.Agents() || w.Notifier() || claims || w.McpWork != "" {
		names = append(names, "QueueDefinition")
	}
	if len(o.WiredWorkers()) > 0 || o.ServerRunsMcpTasks() || o.ServerRunsMcpWebhooks() {
		names = append(names, "QueueError")
	}
	if len(names) == 0 {
		return ""
	}
	return rustutil.UseLine("crate::runtime::queue", names)
}

// WiringStoreUse is src/wiring.rs's use of the runtime's orm::store on a
// SQLite file: the PartQueue a search worker (#725) or an audience
// worker (#734) claims on the file.
func (o *APIOutput) WiringStoreUse() string {
	if w := o.Wiring(); w == nil || !w.SQLite || (!o.RunsRuntime(RuntimeSearch) && !o.RunsRuntime(RuntimeAudience) && !o.RunsMcpTasks() && !o.DeliversMcpWebhooks()) {
		return ""
	}
	return "use crate::runtime::orm::store::{PartQueue, Store};"
}

// WiresMcpEvents reports whether src/wiring.rs builds the MCP endpoint's
// event set (#1106): the database has an @mcpEvents("log") table and the
// API's endpoint declares events.
func (o *APIOutput) WiresMcpEvents() bool {
	w := o.Wiring()
	return w != nil && w.McpEventLog != "" && o.MCP != nil && len(o.MCP.Events) > 0
}

// BridgesMcpEvents reports whether src/wiring.rs bridges the database's
// @event into the MCP event log (#1106): it builds the event set and the
// notifier, which routes each event, and the API declares an @mcpEvents
// set.
func (o *APIOutput) BridgesMcpEvents() bool {
	return o.WiresMcpEvents() && o.Wiring().Notifier() && len(o.MCP.Bridged) > 0
}

// DeliversMcpWebhooks reports whether src/wiring.rs delivers the bridged
// events to their webhook subscriptions (#1106): an event offers webhook
// delivery, the database has the subscriptions and their deliveries'
// queue, and the crate reads the field keys their secrets are sealed with.
func (o *APIOutput) DeliversMcpWebhooks() bool {
	return o.BridgesMcpEvents() && o.MCP.BridgesWebhooks() && o.Wiring().McpDeliveries != "" && o.McpSubscriptionKeys()
}

// McpSubscriptionKeys reports whether src/wiring.rs keeps the MCP
// endpoint's webhook subscriptions (#1106): the database has them, and the
// crate reads the field keys their secrets are sealed with. Tables takes the
// keys from the config even when no table or row feature operation does.
func (o *APIOutput) McpSubscriptionKeys() bool {
	w := o.Wiring()
	return o.WiresMcpEvents() && w.McpEventSubscriptions != "" && o.FieldKeysField() != ""
}

// checkMcpWebhookKeys refuses a crate whose MCP endpoint offers an event by
// webhook over a database with webhook subscriptions, and whose Deps names
// no field keys to seal and open their secrets with (#1106): its webhooks
// would never be kept or delivered.
func (o *APIOutput) checkMcpWebhookKeys(deps *DepsInfo) error {
	if deps.Wiring == nil || deps.Wiring.McpEventLog == "" || deps.Wiring.McpEventSubscriptions == "" || o.MCP == nil || deps.FieldKeys != "" {
		return nil
	}
	for _, ev := range o.MCP.Events {
		if slices.Contains(ev.DeliveryModes, ir.MCPEventModeWebhook) {
			return fmt.Errorf("rustrestgen: %s's MCP event %s offers webhook delivery over %s's @mcpEvents(\"subscriptions\"), whose signing secrets are sealed with the database's field keys, and its Deps names no field of its config that holds them; set outputs.sql.encryption.key in %s's config and declare that secret in the API's @envVars class", o.SchemaName, ev.Name, deps.Database, deps.Database)
		}
	}
	return nil
}

// ServerRunsMcpWebhooks reports whether the server delivers the webhooks
// in process, through Wired::run_mcp_webhook_deliveries: with no @worker
// of the deliveries' queue (#1106).
func (o *APIOutput) ServerRunsMcpWebhooks() bool {
	return o.DeliversMcpWebhooks() && !o.RunsRuntime(RuntimeMcpWebhooks)
}

// WiresMcpStores reports whether src/wiring.rs builds a store of the MCP
// endpoint: its task set, or its event set (#1106).
func (o *APIOutput) WiresMcpStores() bool {
	w := o.Wiring()
	return w != nil && (w.McpTasks != "" || o.WiresMcpEvents())
}

// WiringMcpUse is src/wiring.rs's use of the runtime's mcp module: the
// dispatcher's call gate, the calendar's and the search's tools, and the
// MCP endpoint's task and event sets with what builds them (#1106).
func (o *APIOutput) WiringMcpUse() string {
	w := o.Wiring()
	var names []string
	if w.Agents() {
		names = append(names, "CallGate")
	}
	if len(w.Search) > 0 || w.Calendar {
		names = append(names, "EndpointTool")
	}
	if w.McpTasks != "" {
		names = append(names, "McpRouteTaskRunner", "McpTaskPermissions", "McpTaskRunner", "McpTaskTable", "SqlTaskSet", "TaskSet")
	}
	if o.RunsMcpTasks() {
		names = append(names, "McpTaskWork", "McpTaskWorker")
	}
	if o.WiresMcpEvents() {
		names = append(names, "EventDefinition", "EventSet", "McpEventLogTable", "SqlEventSet")
		if o.McpSubscriptionKeys() {
			names = append(names, "McpEventSubscriptionTable", "WebhookPolicy")
			if w.McpWebhookEndpoints {
				names = append(names, "McpWebhookEndpointColumns")
			}
		}
		if o.BridgesMcpEvents() {
			names = append(names, "EventSource", "NotifierSubjectAuthorizer")
			if o.MCP.BridgesMasks() {
				names = append(names, "SecretMask")
			}
		}
		if o.DeliversMcpWebhooks() {
			names = append(names, "McpEventDelivery", "McpWebhookDeliveries")
		}
		if o.HasWebhookEndpointService() {
			names = append(names, "WebhookEndpointHandler", "WebhookEndpoints")
		}
	}
	if len(names) == 0 {
		return ""
	}
	return rustutil.UseLine("crate::runtime::mcp", names)
}

// RunsMcpTasks reports whether src/wiring.rs runs the MCP endpoint's
// tasks (#1106): through a @worker of the @mcpTasks("work") queue, or,
// without one, Wired::run_mcp_tasks, which the server runs in process.
func (o *APIOutput) RunsMcpTasks() bool {
	w := o.Wiring()
	return w != nil && w.McpTasks != "" && w.McpWork != ""
}

// ServerRunsMcpTasks reports whether the server runs the MCP endpoint's
// tasks in process, through Wired::run_mcp_tasks: it has the tasks and
// their work queue, and no @worker of the queue (#1106).
func (o *APIOutput) ServerRunsMcpTasks() bool {
	return o.RunsMcpTasks() && !o.RunsRuntime(RuntimeMcpTasks)
}

// McpTaskTableExpr is the McpTaskTable of the database's @mcpTasks("tasks")
// table, as src/wiring.rs passes it.
func (w *DepsWiring) McpTaskTableExpr() string {
	if w.McpTasks == "mcp_task" && w.McpTasksTenant == "" {
		return "&McpTaskTable::DEFAULT"
	}
	fields := ""
	if w.McpTasks != "mcp_task" {
		fields += "            table: " + rustutil.Quote(w.McpTasks) + ",\n"
	}
	if w.McpTasksTenant != "" {
		fields += "            tenant: Some(" + rustutil.Quote(w.McpTasksTenant) + "),\n"
	}
	return "&McpTaskTable {\n" + fields + "            ..McpTaskTable::DEFAULT\n        }"
}

// mcpEventsTenant is the tenant column of an @mcpEvents table that is
// @tenantScoped (#1166), as the SQL generator writes it; empty for one of
// the deployment. An @mcpTasks("tasks") table's is the same (#1269).
func mcpEventsTenant(t *ir.TypeDef) string {
	if t.TenantScoped && !t.TenantGlobal {
		return "tenant_id"
	}
	return ""
}

// McpEventLogTableExpr is the McpEventLogTable of the database's
// @mcpEvents("log") table.
func (w *DepsWiring) McpEventLogTableExpr() string {
	if w.McpEventLog == "mcp_event_log" && w.McpEventLogTenant == "" {
		return "&McpEventLogTable::DEFAULT"
	}
	fields := ""
	if w.McpEventLog != "mcp_event_log" {
		fields += "            table: " + rustutil.Quote(w.McpEventLog) + ",\n"
	}
	if w.McpEventLogTenant != "" {
		fields += "            tenant: Some(" + rustutil.Quote(w.McpEventLogTenant) + "),\n"
	}
	return "&McpEventLogTable {\n" + fields + "            ..McpEventLogTable::DEFAULT\n        }"
}

// McpEventSubscriptionTableExpr is the McpEventSubscriptionTable of the
// database's @mcpEvents("subscriptions") table.
func (w *DepsWiring) McpEventSubscriptionTableExpr() string {
	if w.McpEventSubscriptions == "mcp_event_subscription" && w.McpEventSubscription == "McpEventSubscription" && w.McpEventSubscriptionsTenant == "" && !w.McpWebhookEndpoints {
		return "&McpEventSubscriptionTable::DEFAULT"
	}
	fields := ""
	if w.McpEventSubscriptions != "mcp_event_subscription" || w.McpEventSubscription != "McpEventSubscription" {
		fields += "                type_name: " + rustutil.Quote(w.McpEventSubscription) + ",\n                table: " + rustutil.Quote(w.McpEventSubscriptions) + ",\n"
	}
	if w.McpEventSubscriptionsTenant != "" {
		fields += "                tenant: Some(" + rustutil.Quote(w.McpEventSubscriptionsTenant) + "),\n"
	}
	if w.McpWebhookEndpoints {
		fields += "                endpoints: Some(McpWebhookEndpointColumns::DEFAULT),\n"
	}
	return "&McpEventSubscriptionTable {\n" + fields + "                ..McpEventSubscriptionTable::DEFAULT\n            }"
}
