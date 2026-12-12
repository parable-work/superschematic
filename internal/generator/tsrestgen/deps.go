package tsrestgen

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/graphdesc"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The implementation side of a TypeScript API (D51; docs/stack-model.md,
// sections 8.5 and 8.6): deps.ts declares Deps, what the implementation is
// built from, and the types of the implementation's create and
// authenticate, and of its createManualRoutes for an API with a
// @manualRouteRegistration operation, the twin of the Go API's deps.go;
// the scaffold writes the implementation's package once, at the naming
// file's [implementation_paths] typescript template.

const (
	// PGPeerRange is the pg the package peers on when Deps holds a pool:
	// the HTTP runtime's ./postgres entry's range.
	PGPeerRange = ">=8.11.0"
	// PGTypesVersion pins the @types/pg deps.ts type-checks against.
	PGTypesVersion = "8.23.1"
	// NodeTypesVersion pins the @types/node the generated package and the
	// scaffold type-check against.
	NodeTypesVersion = "22.19.9"
)

// DepsInfo is what Deps holds beside the config and the logger: the API's
// database, a pg Pool or a SqlDatabase by its DB service's first dialect,
// an SDK client per API it calls, and a Bucket per bucket it lists (D54).
type DepsInfo struct {
	// Database is the DB service Deps.db reaches: the API's authDb, or its
	// one DB-kind dependency. Empty when the API has neither.
	Database string

	// Dialect is the first dialect Database's outputs.sql.dialects lists,
	// which types Deps.db (D64; docs/stack-model.md, section 18.6):
	// postgres, or empty, a pg Pool; sqlite, the HTTP runtime's
	// SqlDatabase, D1's interface, which a D1 binding gives a Worker and
	// openSqlite gives a server under stack dev.
	Dialect string

	// Calls are the API's calls entries, in order.
	Calls []DepsCall

	// Buckets are the API's buckets entries, in order (D54).
	Buckets []DepsBucket

	// MemoryStores are the memory stores the API lists, its rateLimitStore
	// among them, sorted by service (D75).
	MemoryStores []DepsMemoryStore

	// RateLimitStore is the memory store the API's @rateLimit routes count
	// in, its config's rateLimitStore, which MemoryStores lists; empty
	// keeps each replica's in-process limiter (D75).
	RateLimitStore string

	// DatabaseTypesPackage is the TypeScript types package of Database
	// when the API declares a worker (D53): it declares the queues'
	// messages, which the Workers interface takes, and exports their
	// definitions from its ./queues entry, which a worker claims with and
	// an implementation enqueues with. It is set too when Deps holds the
	// database's repositories (ORM). Empty otherwise.
	DatabaseTypesPackage string

	// ORM is the type of the repositories Deps.orm holds (D79), which
	// DatabaseTypesPackage's ./orm entry exports: ShopDbOrm. Set when
	// Deps.db is a pool and Database's TypeScript types write orm.ts;
	// empty otherwise.
	ORM string

	// Graphs are the version graphs Database declares, by name, whose
	// facades Deps.graphs holds (#1033), each built over Deps.db: set when
	// Deps holds the repositories of a Postgres database that declares
	// one, and empty otherwise. An operation of the implementation's runs
	// a graph's writes through one, in a transaction of its own or, with
	// the facade's inTransaction, in a transaction of the repositories'.
	Graphs []DepsGraph

	// ORMFieldKeys is the field of the API's env config that holds the keys
	// of Database's Encrypted<T> fields, which the entrypoints open Deps.orm
	// with (D85): its key. Empty for a database without one.
	ORMFieldKeys string

	// MCPConfirmationKey is the field of the API's env config that holds
	// the key its MCP endpoint signs confirmations with, which a server's
	// entrypoint builds the router with (D93): its key, the field
	// outputs.api.mcpConfirmationKey names. Empty for an API whose
	// endpoint serves no tool that asks.
	MCPConfirmationKey string

	// Agents is the agent dispatcher Deps holds when Database uses the
	// agent orchestration (D158, D183), its repositories in Deps.orm; nil
	// otherwise.
	Agents *DepsAgents

	// Providers are the runtime providers Deps holds when the API's config
	// names provider slots (D159), nil otherwise.
	Providers *DepsProviders

	// Notifier is the notifier Deps holds when Database declares one
	// (D153), and Inbound the inbound path when it declares conversations
	// and run requests (D157); nil otherwise.
	Notifier *DepsNotifier
	Inbound  *DepsInbound

	// Routes are the runtime's routes over Database the server mounts, and
	// the grants and the access log around its router (D152, D155, D156).
	Routes DepsRoutes

	// MCPTasks are Database's @mcpTasks tables and MCPEvents its
	// @mcpEvents tables (#1106), which back the MCP endpoint's durable
	// task and event sets (mcp_durable.go); nil for none.
	MCPTasks  *DepsMCPTasks
	MCPEvents *DepsMCPEvents

	// Apps are the API's `@app` declarations, sorted by name (D78, #654):
	// each gets a Parts interface in apps.ts.
	Apps []AppInfo
}

// DepsAgents is the agent dispatcher in Deps (D158, D183): createAgents
// over Deps.orm and the database's @agents("requests") queue, with the
// options the implementation's createAgentOptions answers. A @worker of
// the requests queue is the dispatcher's, and so is one of D157's
// @runRequests queue: the server's entrypoint hands each message to
// agents.handle, and the Workers interface has no method for either.
type DepsAgents struct {
	// Requests is the database's @agents("requests") queue class.
	Requests string

	// RunRequests is the database's @runRequests queue class (D157),
	// whose inbound messages' run requests the dispatcher takes as they
	// are; empty when the database declares none.
	RunRequests string
}

// RequestsConst is the name the database's types export the requests
// queue's definition as.
func (a *DepsAgents) RequestsConst() string { return tsgen.QueueConst(a.Requests) }

// Dispatches reports whether a @worker of queue is the dispatcher's: the
// requests queue, or the run requests queue.
func (a *DepsAgents) Dispatches(queue string) bool {
	return a != nil && queue != "" && (queue == a.Requests || queue == a.RunRequests)
}

// AgentsFile is the module of the API package that built Deps.agents
// before runtime.ts did (D183): a build removes it.
const AgentsFile = "agents.ts"

// AgentOptionsFunc is the function an implementation of an API whose Deps
// holds the agent dispatcher exports, of the generated
// AgentOptionsConstructor's type: what the dispatcher is built with beside
// its ORM and its queue (D183).
const AgentOptionsFunc = "createAgentOptions"

// HasAgents reports whether Deps holds the agent dispatcher (D183).
func (o *APIOutput) HasAgents() bool { return o.Deps.Agents != nil }

// DepsBucket is a bucket in Deps: the HTTP runtime's provider-neutral
// Bucket, which the entrypoint opens on the bucket's provider (D54).
type DepsBucket struct {
	// Service is the Bucket service.
	Service string

	// Field is the Deps member that holds the bucket.
	Field string

	// ContentAddressed is the Bucket service's contentAddressed (D142):
	// Deps then holds a content bucket over it, which puts at most
	// MaxBytes.
	ContentAddressed bool
	MaxBytes         int64
}

// DepsMemoryStore is a memory store in Deps: the HTTP runtime's
// MemoryStore, which the entrypoint opens on Redis, or disabled when its
// field is unset (D75).
type DepsMemoryStore struct {
	// Service is the MemoryStore service.
	Service string

	// Field is the Deps member that holds the store.
	Field string

	// Definitions is the npm package of the store's TypeScript
	// definitions, which the implementation's package depends on to name a
	// channel or a key; empty when the store's outputs write none.
	Definitions string
}

// DepsCall is an SDK client in Deps.
type DepsCall struct {
	// Service is the called API service.
	Service string

	// Field is the Deps member that holds the client.
	Field string

	// Package is the service's TypeScript SDK package, which exports
	// Client.
	Package string

	// Client is the SDK's root client class.
	Client string
}

// SQLiteDialect is outputs.sql.dialects' name of SQLite.
const SQLiteDialect = "sqlite"

// DepsPool reports whether Deps.db is a pg Pool: the API has a database
// whose DB service lists postgres first.
func (o *APIOutput) DepsPool() bool {
	return o.Deps.Database != "" && !o.DepsSQLite()
}

// DepsORM reports whether Deps holds the database's repositories, orm
// (D79): the database's types write orm.ts, whose repositories run over
// Deps.db, a pool on Postgres, or a SQLite file or a D1 binding for a
// database whose DB service lists sqlite first (D116).
func (o *APIOutput) DepsORM() bool {
	return depsORM(o.Deps)
}

// DepsGraph is a version graph whose facade Deps.graphs holds (#1033):
// the member that holds it (recipe) and the facade's class in the
// database's types package's ./versiongraph entry (RecipeGraph).
type DepsGraph struct {
	Member string
	Facade string
}

// DepsGraphsOf are the version graphs of db, an API's database, as its
// Deps.graphs holds their facades: one per graph, in graph name order.
func DepsGraphsOf(db *ir.Schema) ([]DepsGraph, error) {
	graphs, err := graphdesc.Graphs(db)
	if err != nil {
		return nil, err
	}
	out := make([]DepsGraph, 0, len(graphs))
	for _, g := range graphs {
		out = append(out, DepsGraph{Member: codegen.LowerFirst(g.Name), Facade: g.Name + "Graph"})
	}
	return out, nil
}

// DepsGraphs reports whether Deps holds the facades of its database's
// version graphs (#1033).
func (o *APIOutput) DepsGraphs() bool {
	return o.DepsPool() && o.DepsORM() && len(o.Deps.Graphs) > 0
}

// DepsGraphFacades are the facade classes deps.ts imports as types from
// the database's types package's ./versiongraph entry, sorted.
func (o *APIOutput) DepsGraphFacades() []string {
	out := make([]string, 0, len(o.Deps.Graphs))
	for _, g := range o.Deps.Graphs {
		out = append(out, g.Facade)
	}
	slices.Sort(out)
	return out
}

// depsORM reports whether deps holds the database's repositories: a
// database, and the type of orm.ts's repositories.
func depsORM(deps DepsInfo) bool {
	return deps.Database != "" && deps.ORM != "" && deps.DatabaseTypesPackage != ""
}

// checkBehaviorDeps refuses deps for an API that serves a table's behavior
// operations (D103) when they hold no repositories: the router runs each
// operation through RouterOptions.orm, which a server builds from Deps.orm,
// the repositories the database's TypeScript types export.
func (o *APIOutput) checkBehaviorDeps(deps DepsInfo) error {
	routes := o.BehaviorRoutes()
	if len(routes) == 0 || depsORM(deps) {
		return nil
	}
	route := routes[0]
	return fmt.Errorf("tsrestgen: %s serves the behavior operations of %s's %s, %s (@behaviorOperations on %s), which run through Deps.orm, the repositories %s's TypeScript types export; enable outputs.types.typescript in %s's config", o.SchemaName, route.Type, route.Use, behaviortypes.An(route.Behavior), route.Set, route.Database, route.Database)
}

// checkTableDeps refuses deps for an API with a table operation (D106)
// when they hold no repositories, as checkBehaviorDeps does for a
// behavior operation: the router runs each through RouterOptions.orm.
func (o *APIOutput) checkTableDeps(deps DepsInfo) error {
	routes := o.TableRoutes()
	if len(routes) == 0 || depsORM(deps) {
		return nil
	}
	route := routes[0]
	return fmt.Errorf("tsrestgen: %s serves %s, a @tableOperation (a %s of %s), which runs through Deps.orm, the repositories %s's TypeScript types export; enable outputs.types.typescript in %s's config", o.SchemaName, route.Operation, route.Kind, route.Type, route.Database, route.Database)
}

// DepsSQLite reports whether Deps.db is a SqlDatabase: the API has a
// database whose DB service lists sqlite first (D64).
func (o *APIOutput) DepsSQLite() bool {
	return o.Deps.Database != "" && o.Deps.Dialect == SQLiteDialect
}

// depsFields are the members every Deps may hold beside its clients and
// its buckets.
var depsFields = []string{"config", "db", "orm", "engine", "logger", "agents", "providers", "notifier", "inbound"}

// SetDeps sets what Deps holds, refusing a client, a bucket or a memory
// store whose member
// would take the name of another of its members, and, for an API that
// serves a table's behavior operations (D103) or has a table operation
// (D106), Deps without the repositories they run through.
func (o *APIOutput) SetDeps(deps DepsInfo) error {
	if deps.Providers != nil && len(deps.Providers.Apps) > 0 {
		if len(deps.Apps) == 0 {
			deps.Apps = slices.Clone(deps.Providers.Apps)
		}
		deps.Providers.Apps = nil
		if len(deps.Providers.Slots) == 0 && len(deps.Providers.Packages) == 0 && !deps.Providers.CallerKeys {
			deps.Providers = nil
		}
	}
	if err := o.checkBehaviorDeps(deps); err != nil {
		return err
	}
	if err := o.checkTableDeps(deps); err != nil {
		return err
	}
	if err := o.checkGraphDeps(deps); err != nil {
		return err
	}
	if err := o.checkAccessGrantsDeps(deps); err != nil {
		return err
	}
	if err := o.checkRowFeatureDeps(deps); err != nil {
		return err
	}
	if err := o.checkTriageDeps(deps); err != nil {
		return err
	}
	if err := o.checkBehaviorWorkers(deps); err != nil {
		return err
	}
	seen := map[string]string{}
	for _, name := range depsFields {
		seen[name] = "Deps." + name
	}
	if len(deps.Graphs) > 0 {
		// The facades of the database's version graphs (#1033).
		seen["graphs"] = "Deps.graphs"
	}
	for _, call := range deps.Calls {
		if prev, clash := seen[call.Field]; clash {
			return fmt.Errorf("tsrestgen: %s calls %s, whose client would be Deps.%s, the member of %s", o.SchemaName, call.Service, call.Field, prev)
		}
		seen[call.Field] = call.Service
	}
	for _, b := range deps.Buckets {
		if prev, clash := seen[b.Field]; clash {
			return fmt.Errorf("tsrestgen: %s lists bucket %s, which would be Deps.%s, the member of %s", o.SchemaName, b.Service, b.Field, prev)
		}
		seen[b.Field] = b.Service
	}
	for _, m := range deps.MemoryStores {
		if prev, clash := seen[m.Field]; clash {
			return fmt.Errorf("tsrestgen: %s lists memory store %s, which would be Deps.%s, the member of %s", o.SchemaName, m.Service, m.Field, prev)
		}
		seen[m.Field] = m.Service
	}
	if deps.Agents != nil && !depsORM(deps) {
		return fmt.Errorf("tsrestgen: %s's Deps holds the agent dispatcher (D183), which runs over the repositories %s's TypeScript types export, and holds none", o.SchemaName, deps.Database)
	}
	if err := o.checkRuntimeDeps(deps); err != nil {
		return err
	}
	// A @worker of the dispatcher's queues is the dispatcher's (D183), one
	// of the notifier's dispatch queue the notifier's (D153), and one of a
	// @searchable declaration's queue search's (D155).
	workers := make([]WorkerInfo, len(o.Workers))
	hasNotifier := deps.Notifier != nil
	for i, w := range o.Workers {
		w.Runtime = ""
		if w.Behavior == nil {
			w.Runtime = runtimeOf(deps, w.Queue)
		} else {
			b := *w.Behavior
			b.HasNotifier = hasNotifier
			w.Behavior = &b
		}
		workers[i] = w
	}
	o.Workers = workers
	o.Deps = deps
	return nil
}

// ChecksEndUsers reports whether an operation requires an authenticated
// end user, which the router establishes with RouterOptions.authenticate:
// the implementation then exports authenticate, an AuthenticatorFactory.
// An API whose authDb has a User table has the identity service establish
// every end user (D50), so its implementation exports none, as a Go
// implementation of such an API writes no AuthMiddleware.
func (o *APIOutput) ChecksEndUsers() bool {
	if o.Identity != nil {
		return false
	}
	for _, ep := range o.Endpoints {
		if ep.RequiresAuth && !ep.PublicRoute {
			return true
		}
	}
	return false
}

// DepsPeerPackages lists the packages deps.ts imports beside the runtime:
// each callee's SDK, in order, then the types of the database whose queues
// the Workers interface's messages are, when the API declares a worker,
// whose tables the Derivers interface's methods fill (D146), or whose
// repositories Deps.orm holds (D79).
func (o *APIOutput) DepsPeerPackages() []string {
	var out []string
	for _, call := range o.Deps.Calls {
		out = append(out, call.Package)
	}
	if (o.HasWorkers() || o.HasDerivers() || o.DepsORM()) && o.Deps.DatabaseTypesPackage != "" && !slices.Contains(o.PeerPackages, o.Deps.DatabaseTypesPackage) {
		out = append(out, o.Deps.DatabaseTypesPackage)
	}
	return out
}

// JobInfo is a job of the API (D52): a method of the generated Jobs
// interface, which a job's entrypoint calls once per run.
type JobInfo struct {
	// Name is the job's `@job` class, and Method the Jobs method that runs
	// it, the class in camel case.
	Name   string
	Method string

	// Schedule is the decorator's schedule, for the method's comment;
	// empty for a job that runs only on demand.
	Schedule string
}

// WorkerInfo is a worker of the API (D53): a method of the generated
// Workers interface, which handles one message of its queue; or a behavior
// worker (D103), whose handler behavior-workers.ts holds.
type WorkerInfo struct {
	// Name is the worker's `@worker` class, and Method the Workers method
	// that handles a message, the class in camel case; empty for a
	// behavior worker.
	Name   string
	Method string

	// Queue is the `@queue` class of the API's database whose messages the
	// worker handles: the message's type in the database's TypeScript
	// types.
	Queue string

	// Concurrency is the decorator's concurrency, for the method's
	// comment, and a behavior worker's for each of its queues.
	Concurrency int

	// Behavior is set for a @behaviorWorker (D103): a worker whose handler
	// the generator writes, which the Workers interface has no method for.
	Behavior *apigen.BehaviorWorkerInfo

	// Runtime names the runtime piece whose handler takes the @worker's
	// messages (WorkerAgents, WorkerNotifier, WorkerSearch): the agent
	// dispatcher's for its requests queue or the run requests queue
	// (D183), the notifier's for its dispatch queue (D153), search's for a
	// @searchable declaration's queue (D155). The Workers interface has no
	// method for it. Empty for a worker the implementation handles.
	// SetDeps sets it.
	Runtime string

	// MCP is true when @worker({ mcp: true }) opted in to attaching the
	// API's generated mcpBridge onto Deps.agents inside worker entrypoints (#793).
	MCP bool

	// KeyUUID reports that a behavior worker's table's key is a UUID,
	// which its event sinks are given in its wire form (#1096).
	KeyUUID bool
}

// Dispatcher reports whether the worker's handler is the agent
// dispatcher's (D183).
func (w WorkerInfo) Dispatcher() bool { return w.Runtime == WorkerAgents }

// eventKeyIsUUID reports whether the key of a behavior worker's table is a
// UUID, read from the type the loader adds for its first event: a sink is
// then given the key in its wire form (#1096).
func eventKeyIsUUID(schema *ir.Schema, w *ir.Worker) bool {
	for _, event := range w.Events {
		td := schema.Types[event.Event]
		if td == nil {
			continue
		}
		for _, fd := range td.Fields {
			if fd != nil && fd.Name == "key" {
				return fd.TypeRef.Name == ir.CanonicalUUIDScalarName || fd.TypeRef.Name == "Identity.UserID"
			}
		}
	}
	return false
}

// jobsOf reads the API's jobs, sorted by name.
func jobsOf(schema *ir.Schema) []JobInfo {
	var jobs []JobInfo
	for _, job := range schema.Jobs {
		if job != nil {
			jobs = append(jobs, JobInfo{Name: job.Name, Method: tsutil.ToCamelCase(job.Name), Schedule: job.Schedule})
		}
	}
	slices.SortFunc(jobs, func(a, b JobInfo) int { return strings.Compare(a.Name, b.Name) })
	return jobs
}

// workersOf reads the API's workers, sorted by name, a behavior worker's
// queues and the behaviors that arm and hear them from its database among
// deps (apigen.BehaviorWorkerOf).
func workersOf(schema *ir.Schema, deps map[string]*ir.Schema) []WorkerInfo {
	var workers []WorkerInfo
	for _, w := range schema.Workers {
		if w == nil {
			continue
		}
		concurrency := w.Concurrency
		if concurrency <= 0 {
			concurrency = ir.DefaultWorkerConcurrency
		}
		info := WorkerInfo{Name: w.Name, Method: tsutil.ToCamelCase(w.Name), Queue: w.Queue, Concurrency: concurrency, MCP: w.MCP}
		if w.BehaviorWorker != nil {
			info.Method = ""
			info.Behavior = apigen.BehaviorWorkerOf(schema, deps, w)
			// A TypeScript worker runs the sinks the schema declares
			// (#1096): an event with one is no method of Workers.
			info.Behavior.DispatchesSinks = true
			info.KeyUUID = eventKeyIsUUID(schema, w)
		}
		workers = append(workers, info)
	}
	slices.SortFunc(workers, func(a, b WorkerInfo) int { return strings.Compare(a.Name, b.Name) })
	return workers
}

// OrdinaryWorkers are the API's @worker workers, each a method of the
// generated Workers interface; a behavior worker is none (D103), and
// neither is the agent dispatcher's (D183).
func (o *APIOutput) OrdinaryWorkers() []WorkerInfo {
	var out []WorkerInfo
	for _, w := range o.Workers {
		if w.Behavior == nil && w.Runtime == "" {
			out = append(out, w)
		}
	}
	return out
}

// DispatcherWorkers are the API's @worker workers of the agent
// dispatcher's queues (D183), whose handler is Deps.agents.handle.
func (o *APIOutput) DispatcherWorkers() []WorkerInfo {
	var out []WorkerInfo
	for _, w := range o.Workers {
		if w.Dispatcher() {
			out = append(out, w)
		}
	}
	return out
}

// BehaviorWorkers are the API's @behaviorWorker workers (D103), whose
// queues behavior-workers.ts exports.
func (o *APIOutput) BehaviorWorkers() []WorkerInfo {
	var out []WorkerInfo
	for _, w := range o.Workers {
		if w.Behavior != nil {
			out = append(out, w)
		}
	}
	return out
}

// HasBehaviorWorkers reports whether the API declares a @behaviorWorker
// (D103): the package then holds behavior-workers.ts.
func (o *APIOutput) HasBehaviorWorkers() bool { return len(o.BehaviorWorkers()) > 0 }

// BehaviorWorkersFile is the module of the API package that exports each
// behavior worker's queues (D103), which index.ts exports.
const BehaviorWorkersFile = "behavior-workers.ts"

// QueuesFunc is the function behavior-workers.ts exports that builds a
// behavior worker's queues (D103), the worker's class in camel case and
// Queues: ticketTimersQueues, which the worker's main calls.
func (w WorkerInfo) QueuesFunc() string { return tsutil.ToCamelCase(w.Name) + "Queues" }

// Possessive is the worker's class as an owner: TicketTimers'.
func (w WorkerInfo) Possessive() string {
	if strings.HasSuffix(w.Name, "s") {
		return w.Name + "'"
	}
	return w.Name + "'s"
}

// CallerConst is the constant behavior-workers.ts declares a behavior
// worker's caller as (D103): ticketTimersCaller.
func (w WorkerInfo) CallerConst() string { return tsutil.ToCamelCase(w.Name) + "Caller" }

// Repository is the ORM's member that holds the repository of a behavior
// worker's table, as tsgen names it: ticket.
func (w WorkerInfo) Repository() string {
	if w.Behavior == nil {
		return ""
	}
	return codegen.LowerFirst(w.Behavior.Table)
}

// DeadlineQueueConst is the definition of a behavior worker's deadline
// queue as the database's queues.ts exports it, ticketDeadlineQueue; ""
// for a worker of a table whose behaviors arm none.
func (w WorkerInfo) DeadlineQueueConst() string {
	if w.Behavior == nil || w.Behavior.DeadlineQueue == "" {
		return ""
	}
	return tsgen.QueueConst(w.Behavior.DeadlineQueue)
}

// ChangeQueueConst is the definition of a behavior worker's change queue
// (D103) as the database's queues.ts exports it, ticketChangeQueue; "" for
// a worker of a table nothing hears.
func (w WorkerInfo) ChangeQueueConst() string {
	if w.Behavior == nil || w.Behavior.ChangeQueue == "" {
		return ""
	}
	return tsgen.QueueConst(w.Behavior.ChangeQueue)
}

// EventQueueConst is the definition of a behavior worker's event queue
// (D104) as the database's queues.ts exports it, problemEventQueue; "" for
// a worker of a table whose behaviors emit none.
func (w WorkerInfo) EventQueueConst() string {
	if w.Behavior == nil || w.Behavior.EventQueue == "" {
		return ""
	}
	return tsgen.QueueConst(w.Behavior.EventQueue)
}

// Emits reports whether a behavior worker's table's behaviors emit events
// (D104), each of which its event queue hands to a method of the API's
// Workers.
func (w WorkerInfo) Emits() bool { return w.Behavior != nil && w.Behavior.Emits() }

// EventFunc is the function behavior-workers.ts declares that hands an
// event of a behavior worker's event queue to the Workers method of its
// use and kind (D104), the worker's class in camel case and Event:
// problemWakeUpsEvent.
func (w WorkerInfo) EventFunc() string { return tsutil.ToCamelCase(w.Name) + "Event" }

// WorkerEvent is an event a behavior worker's table emits (D104), which the
// worker's event queue carries and a method of the API's Workers handles:
// the worker, its table and its event queue, and the event as the loader
// filled it (ir.BehaviorWorkerEvent: the use, the kind, the Workers
// method's name and the API types of the event and its payload).
type WorkerEvent struct {
	Worker  string
	Table   string
	Queue   string
	Subject string
	ir.BehaviorWorkerEvent
}

// TSMethod is the Workers method that handles the event, its name in camel
// case: problemWakeUpsSchedulesRun.
func (e WorkerEvent) TSMethod() string { return tsutil.ToCamelCase(e.Method) }

// Events are the events a behavior worker's event queue hands to methods
// of the API's Workers (D104), in the order the loader lists them,
// omitting those forwarded directly to the database's notifier (#713).
func (w WorkerInfo) Events() []WorkerEvent {
	if w.Behavior == nil {
		return nil
	}
	var out []WorkerEvent
	for _, event := range w.Behavior.WorkerEvents() {
		out = append(out, WorkerEvent{Worker: w.Name, Table: w.Behavior.Table, Queue: w.Behavior.EventQueue, Subject: w.Behavior.Subject, BehaviorWorkerEvent: event})
	}
	return out
}

// NotifierEvents are the events a behavior worker's event queue forwards
// directly to the database's notifier (#713), in the order the loader
// lists them.
func (w WorkerInfo) NotifierEvents() []WorkerEvent {
	if w.Behavior == nil {
		return nil
	}
	var out []WorkerEvent
	for _, event := range w.Behavior.NotifierEvents() {
		out = append(out, WorkerEvent{Worker: w.Name, Table: w.Behavior.Table, Queue: w.Behavior.EventQueue, Subject: w.Behavior.Subject, BehaviorWorkerEvent: event})
	}
	return out
}

// Notifies reports whether the behavior worker forwards any event directly
// to the database's notifier (#713).
func (w WorkerInfo) Notifies() bool { return w.Behavior != nil && w.Behavior.Notifies() }

// NeedsWorkers reports whether the behavior worker hands any event to
// methods of the API's Workers (#713).
func (w WorkerInfo) NeedsWorkers() bool { return w.Behavior != nil && w.Behavior.NeedsWorkers() }

// QueueKinds names what a behavior worker's queues hold, for its queues
// function's comment: deadlines, changes, or deadlines and changes, and,
// for a table whose behaviors emit events (D104), the parts it has joined
// as a list (deadlines, changes and events).
func (w WorkerInfo) QueueKinds() string {
	switch {
	case w.Behavior == nil:
		return ""
	case w.Behavior.EventQueue != "":
		var parts []string
		if w.Behavior.DeadlineQueue != "" {
			parts = append(parts, "deadlines")
		}
		if w.Behavior.ChangeQueue != "" {
			parts = append(parts, "changes")
		}
		parts = append(parts, "events")
		if len(parts) == 1 {
			return parts[0]
		}
		return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
	case w.Behavior.DeadlineQueue != "" && w.Behavior.ChangeQueue != "":
		return "deadlines and changes"
	case w.Behavior.ChangeQueue != "":
		return "changes"
	}
	return "deadlines"
}

// QueueOrder is what a behavior worker's queues function's comment says
// of their order: deadlines first, when it runs deadlines and another
// queue; "" otherwise.
func (w WorkerInfo) QueueOrder() string {
	if w.Behavior == nil || w.Behavior.DeadlineQueue == "" || (w.Behavior.ChangeQueue == "" && w.Behavior.EventQueue == "") {
		return ""
	}
	return ", deadlines first"
}

// DepsTx is the type of a transaction of the repositories Deps.orm holds
// (D79), which DatabaseTypesPackage's ./orm entry exports beside the ORM:
// FixtureSchedulesDbTx. A Workers method of a behavior worker's event takes
// one (D104).
func (o *APIOutput) DepsTx() string { return tsgen.ORMTypeName(o.Deps.Database) + "Tx" }

// EmittingWorkers are the API's behavior workers whose tables' behaviors
// emit events (D104), each a method of the generated Workers interface
// per event.
func (o *APIOutput) EmittingWorkers() []WorkerInfo {
	var out []WorkerInfo
	for _, w := range o.BehaviorWorkers() {
		if w.Emits() {
			out = append(out, w)
		}
	}
	return out
}

// WorkerEvents are the events of every behavior worker of the API (D104),
// the workers by name and each one's in its order: each a method of the
// generated Workers interface, omitting those forwarded directly to the
// database's notifier (#713).
func (o *APIOutput) WorkerEvents() []WorkerEvent {
	var out []WorkerEvent
	for _, w := range o.EmittingWorkers() {
		out = append(out, w.Events()...)
	}
	return out
}

// HasNotifierBehaviorEvents reports whether any behavior worker forwards
// events directly to the database's notifier (#713).
func (o *APIOutput) HasNotifierBehaviorEvents() bool {
	for _, w := range o.BehaviorWorkers() {
		if w.Notifies() {
			return true
		}
	}
	return false
}

// HasWorkerBehaviorEvents reports whether any behavior worker hands events
// to methods of the API's Workers (#713).
func (o *APIOutput) HasWorkerBehaviorEvents() bool {
	return len(o.WorkerEvents()) > 0
}

// WorkerEventTypes are the API types deps.ts imports from the API's types
// package for the Workers methods of its behavior workers' events (D104):
// each event's type, sorted and each once.
func (o *APIOutput) WorkerEventTypes() []string {
	var out []string
	for _, e := range o.WorkerEvents() {
		if !slices.Contains(out, e.Event) {
			out = append(out, e.Event)
		}
	}
	slices.Sort(out)
	return out
}

// BehaviorEventTypes are the API types behavior-workers.ts imports from
// the API's types package for its dispatchers (D104): each event's
// payload type, sorted and each once.
func (o *APIOutput) BehaviorEventTypes() []string {
	var out []string
	for _, e := range o.WorkerEvents() {
		if !slices.Contains(out, e.Payload) {
			out = append(out, e.Payload)
		}
	}
	slices.Sort(out)
	return out
}

// BehaviorEventMessages are the message types behavior-workers.ts imports
// from the database's TypeScript types for its dispatchers (D104): each
// emitting worker's event queue, sorted and each once.
func (o *APIOutput) BehaviorEventMessages() []string {
	var out []string
	for _, w := range o.EmittingWorkers() {
		if !slices.Contains(out, w.Behavior.EventQueue) {
			out = append(out, w.Behavior.EventQueue)
		}
	}
	slices.Sort(out)
	return out
}

// BehaviorQueueConsts are the queue definitions behavior-workers.ts
// imports from the database's queues.ts, sorted and each once.
func (o *APIOutput) BehaviorQueueConsts() []string {
	var out []string
	for _, w := range o.BehaviorWorkers() {
		for _, queue := range w.Behavior.Queues {
			if name := tsgen.QueueConst(queue); !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	slices.Sort(out)
	return out
}

// QueuesEntry and ORMEntry are the entries of the database's types package
// behavior-workers.ts imports from: its queues and its repositories.
func (o *APIOutput) QueuesEntry() string { return tsgen.QueuesEntry }
func (o *APIOutput) ORMEntry() string    { return tsgen.ORMEntry }

// checkBehaviorWorkers refuses deps for an API that declares a behavior
// worker (D103) when they hold no repositories: its handlers run each
// deadline and each change through Deps.orm's repository of the table,
// with its queues claimed over the pool, or over the SqlDatabase on a
// sqlite-first database (D186, #702).
func (o *APIOutput) checkBehaviorWorkers(deps DepsInfo) error {
	workers := o.BehaviorWorkers()
	if len(workers) == 0 {
		return nil
	}
	w := workers[0]
	if depsORM(deps) {
		return nil
	}
	return fmt.Errorf("tsrestgen: worker %s runs %s, through the repositories %s's TypeScript types export (D103); enable outputs.types.typescript in %s's config", w.Name, w.Behavior.Runs(), deps.Database, deps.Database)
}

// HasJobs reports whether the API declares a job, for which deps.ts
// declares Jobs and JobsConstructor.
func (o *APIOutput) HasJobs() bool { return len(o.Jobs) > 0 }

// HasWorkers reports whether the API declares a @worker, or a behavior
// worker whose table's behaviors emit events handed to Workers (D104,
// #713), for which deps.ts declares Workers and WorkersConstructor. Any
// other behavior worker is not one: its handlers are generated (D103) or
// forwarded directly to the database's notifier (#713).
func (o *APIOutput) HasWorkers() bool {
	return len(o.OrdinaryWorkers()) > 0 || o.HasWorkerBehaviorEvents()
}

// WorkerQueues are the queues the API's @worker workers handle, sorted and
// each once: the message types deps.ts imports from the database's types.
func (o *APIOutput) WorkerQueues() []string {
	var out []string
	for _, w := range o.OrdinaryWorkers() {
		if !slices.Contains(out, w.Queue) {
			out = append(out, w.Queue)
		}
	}
	slices.Sort(out)
	return out
}

// The functions an implementation of an API with jobs or workers exports,
// of the generated JobsConstructor's and WorkersConstructor's types, and
// the one an implementation of an API with a @manualRouteRegistration
// operation exports, of ManualRoutesConstructor's, whose handlers a
// server's entrypoint hands buildRouter (D51).
const (
	JobsFunc         = "createJobs"
	WorkersFunc      = "createWorkers"
	ManualRoutesFunc = "createManualRoutes"
)

// exportPattern matches a declaration that exports a name, by the name's
// place in the match: `export const createJobs`, `export function
// createJobs`, or a name in an export list, `export { createJobs }`.
var exportPattern = regexp.MustCompile(`(?m)^\s*export\s+(?:declare\s+)?(?:async\s+)?(?:const|let|var|function\*?|class)\s+([A-Za-z_$][\w$]*)|export\s*(?:type\s+)?\{([^}]*)\}`)

// reexportPattern matches a re-export of a whole module.
var reexportPattern = regexp.MustCompile(`(?m)^\s*export\s*\*\s*from`)

// ExportsName reports whether the TypeScript package at dir exports name
// from a file that is not a test: a declaration that exports it, or an
// export list that names it. A file that re-exports a whole module
// (`export * from`) may export it too, so it counts as exporting it.
func ExportsName(dir, name string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, fmt.Errorf("read implementation package %s: %w", dir, err)
	}
	for _, entry := range entries {
		file := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(file, ".ts") || strings.HasSuffix(file, ".d.ts") || strings.HasSuffix(file, ".test.ts") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			return false, fmt.Errorf("read implementation package %s: %w", dir, err)
		}
		text := string(data)
		if reexportPattern.MatchString(text) {
			return true, nil
		}
		for _, m := range exportPattern.FindAllStringSubmatch(text, -1) {
			if m[1] == name {
				return true, nil
			}
			for _, item := range strings.Split(m[2], ",") {
				fields := strings.Fields(item)
				// `createJobs`, or `jobs as createJobs`.
				if len(fields) > 0 && fields[len(fields)-1] == name {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

// ImplementationFile is the file the scaffold writes the implementation
// in; the scaffold also writes package.json and tsconfig.json.
const ImplementationFile = "index.ts"

// WriteImplementationScaffold writes the scaffold of the API's
// TypeScript implementation into dir, the package the naming file's
// [implementation_paths] typescript template places it in, when the
// package is missing: when dir holds no .ts file. It never writes into a
// package that exists, so it never overwrites the engineer's code, and
// reports whether it wrote. The scaffold's create has the generated
// Constructor's type and each method throws the runtime's not-implemented
// problem, which answers 501.
func WriteImplementationScaffold(output *APIOutput, dir string) (bool, error) {
	exists, err := ImplementationExists(dir)
	if err != nil || exists {
		return false, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, fmt.Errorf("create implementation package %s: %w", dir, err)
	}
	for _, file := range []struct{ template, name string }{
		{"implementation-package.tmpl", "package.json"},
		{"implementation-tsconfig.tmpl", "tsconfig.json"},
		{"implementation.tmpl", ImplementationFile},
	} {
		path := filepath.Join(dir, file.name)
		if _, err := os.Stat(path); err == nil {
			// A package.json or tsconfig.json the engineer wrote stays.
			continue
		}
		if err := generateFile(file.template, path, output); err != nil {
			return false, fmt.Errorf("write implementation scaffold: %w", err)
		}
	}
	return true, nil
}

// ImplementationDependencies are what the scaffold's package.json depends
// on: the API's package and its types, the database's types when Deps
// reaches them and they are other than the API's, the definitions of each
// memory store the API lists that writes them, and the runtime. A stack's
// build warns of one an implementation it no longer writes lacks (D100).
func (o *APIOutput) ImplementationDependencies() []tsutil.Dependency {
	deps := []tsutil.Dependency{
		{Name: o.PackageName, Spec: tsutil.WorkspaceSpec},
		{Name: o.TypesPackage, Spec: tsutil.WorkspaceSpec},
	}
	if o.Deps.DatabaseTypesPackage != "" && o.Deps.DatabaseTypesPackage != o.TypesPackage {
		deps = append(deps, tsutil.Dependency{Name: o.Deps.DatabaseTypesPackage, Spec: tsutil.WorkspaceSpec})
	}
	for _, store := range o.Deps.MemoryStores {
		if store.Definitions != "" {
			deps = append(deps, tsutil.Dependency{Name: store.Definitions, Spec: tsutil.WorkspaceSpec})
		}
	}
	return append(deps, tsutil.Dependency{Name: o.RuntimePackage, Spec: "*"})
}

// ImplementationExists reports whether dir holds a TypeScript package: a
// .ts file.
func ImplementationExists(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read implementation package %s: %w", dir, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".ts") {
			return true, nil
		}
	}
	return false, nil
}

// PlainBuckets reports whether Deps holds a bucket that is not content
// addressed, and ContentBuckets one that is (D142): deps.ts imports the
// type of each.
func (d DepsInfo) PlainBuckets() bool {
	for _, b := range d.Buckets {
		if !b.ContentAddressed {
			return true
		}
	}
	return false
}

// ContentBuckets is PlainBuckets for content-addressed buckets.
func (d DepsInfo) ContentBuckets() bool {
	for _, b := range d.Buckets {
		if b.ContentAddressed {
			return true
		}
	}
	return false
}

// BehaviorWorkersTenancy reports whether behavior-workers.ts should restore
// TenantContext from claimed tenant-scoped messages (#923).
func (o *APIOutput) BehaviorWorkersTenancy() bool {
	return o.HasTenancy || o.DatabaseHasTenancy
}

// HasPublicNamespaces reports whether tenancy is enabled and at least one
// implementable namespace has all routes declared @publicRoute (#923).
func (o *APIOutput) HasPublicNamespaces() bool {
	if !o.HasTenancy {
		return false
	}
	for _, ns := range o.Namespaces {
		if ns.AllPublic {
			return true
		}
	}
	return false
}

// AllNamespacesPublic reports whether tenancy is enabled, there is at least
// one implementable namespace, and every implementable namespace is all
// @publicRoute (#923).
func (o *APIOutput) AllNamespacesPublic() bool {
	if !o.HasTenancy || len(o.Namespaces) == 0 {
		return false
	}
	for _, ns := range o.Namespaces {
		if !ns.AllPublic {
			return false
		}
	}
	return true
}

// PublicDepsGlobalORM reports whether PublicDeps exposes a globalOrm view
// restricted strictly to @tenantGlobal repositories (#923).
func (o *APIOutput) PublicDepsGlobalORM() bool {
	return o.HasTenancy && o.HasPublicAllowTenantGlobalDB && o.DepsORM() && len(o.TenantGlobalTables) > 0
}

// PublicDepsGlobalORMType returns the TypeScript Pick type for PublicDeps.globalOrm
// restricted strictly to @tenantGlobal repositories (#923).
func (o *APIOutput) PublicDepsGlobalORMType() string {
	if !o.PublicDepsGlobalORM() {
		return ""
	}
	parts := make([]string, len(o.TenantGlobalTables))
	for i, name := range o.TenantGlobalTables {
		parts[i] = tsString(name)
	}
	return "Pick<" + o.Deps.ORM + ", " + strings.Join(parts, " | ") + ">"
}

// HasTenantScopedDeps reports whether Deps holds an ORM, bucket, or memory
// store that tenantDepsOf scopes to an active TenantContext (#923).
func (o *APIOutput) HasTenantScopedDeps() bool {
	return o.DepsORM() || len(o.Deps.Buckets) > 0 || len(o.Deps.MemoryStores) > 0
}

// DepsRuntimeRootImport renders deps.ts's import from RuntimePackage when
// HasTenancy is true, keeping value and type imports deduplicated and unused-free.
func (o *APIOutput) DepsRuntimeRootImport() string {
	values := []string{"NoTenantError", "currentTenant", "tenantBucket", "tenantMemoryStore"}
	if o.Deps.ContentBuckets() {
		values = append(values, "contentBucket")
	}
	slices.Sort(values)
	types := []string{"Bucket", "Logger", "MemoryStore", "TenantContext"}
	if o.ChecksEndUsers() {
		types = append(types, "Authenticator")
	}
	if o.Deps.ContentBuckets() {
		types = append(types, "ContentBucket")
	}
	slices.Sort(types)
	items := make([]string, 0, len(values)+len(types))
	items = append(items, values...)
	for _, t := range types {
		items = append(items, "type "+t)
	}
	return "import { " + strings.Join(items, ", ") + " } from " + tsString(o.RuntimePackage) + ";"
}
