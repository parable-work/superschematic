package rustrestgen

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The implementation side of a Rust API (D57; docs/stack-model.md, section
// 8.5): src/deps.rs declares Deps, what the implementation is built from,
// Handlers, what its create returns, and Implementations::new, which joins
// the handlers with what the server's entrypoint builds, the twin of the
// Go API's deps.go and the TypeScript API's deps.ts; the scaffold writes
// the implementation's crate once, at the naming file's
// [implementation_paths] rust template.

// TracingVersion is the tracing crate Deps.span is of: the HTTP runtime's
// version, without its default features, as the runtime takes it.
const TracingVersion = "0.1.41"

// DepsInfo is what Deps holds beside the config and the span: a pool of
// the API's database, a Rust SDK client per API it calls, and the HTTP
// runtime's Bucket per bucket it lists (D54).
type DepsInfo struct {
	// Database is the DB service whose pool Deps.db is: the API's authDb,
	// or its one DB-kind dependency. Empty when the API has neither.
	Database string

	// SQLite is whether Database's DB service lists the sqlite dialect
	// first (D116): Deps.db is then the HTTP runtime's SQLite file, in the
	// pool's place, and the repositories the crate serves its table
	// operations from are SQLite's.
	SQLite bool

	// FieldKeys is the field of the API's EnvConfig that holds the keys of
	// Database's Encrypted<T> fields (D85), the secret its DB service's
	// config names, when the API serves table operations from its
	// repositories, which seal and open with them; empty for a database
	// without such a field.
	FieldKeys string

	// FormulaSource is the first field of Database's tables whose Formulas
	// config gives its source (#1314), as Table.field, tables and fields
	// in name order: the entrypoints start the formula evaluator, which
	// settles such a field in the write's transaction. Empty for a database
	// with none.
	FormulaSource string

	// Calls are the API's calls entries, in order.
	Calls []DepsCall

	// Buckets are the API's buckets entries, in order (D54).
	Buckets []DepsBucket

	// MemoryStores are the API's memoryStores entries, its rateLimitStore
	// among them, in order (D75), and RateLimitStore the service of its
	// rateLimitStore, "" without one: the store its server's entrypoint
	// counts its @rateLimit routes in.
	MemoryStores   []DepsMemoryStore
	RateLimitStore string

	// DatabaseTypesCrate is the Rust types crate of Database when the API
	// declares a worker (D65): it declares the queues' messages, which the
	// Workers trait takes, and holds their descriptors in src/queues.rs,
	// which a worker claims with and an implementation enqueues with. The
	// API crate re-exports it as database_types (DatabaseTypesModule), and
	// DatabaseTypesPath is its directory relative to the API crate's,
	// which Cargo.toml depends on. Both are empty otherwise.
	DatabaseTypesCrate string
	DatabaseTypesPath  string

	// FileProcessing is whether the API's @envVars class names a files
	// slot and Database declares @attachments (D159, #614): the crate then
	// writes src/files.rs, the file processor's pass over the database's
	// attachments.
	FileProcessing bool

	// Behaviors is what the crate runs its behavior operations with
	// (D103), when its @behaviorOperations sets serve tables of Database
	// whose fields are behaviors: the layout of Database's tables and the
	// paths of the adapter's and the behaviors' crates. Nil otherwise.
	Behaviors *DepsBehaviors

	// Wiring is the runtime parts of Database the server builds (#620,
	// #622, #617, #610), which SetDeps reads from its schema: nil for a
	// database on SQLite or with none of them.
	Wiring *DepsWiring

	// Moderation is what the moderation service of the API's
	// @moderationOperations (#931) runs on, which SetDeps reads from
	// Database's schema: nil for an API with none.
	Moderation *sqlutil.Moderation

	// Erasure is what the erasure service of the API's @erasureOperations
	// (#926) runs on, which SetDeps reads from Database's schema: nil for
	// an API with none.
	Erasure *sqlutil.Erasure
}

// DatabaseTypesCrateIdent is DatabaseTypesCrate as Rust source spells it.
func (d DepsInfo) DatabaseTypesCrateIdent() string {
	return strings.ReplaceAll(d.DatabaseTypesCrate, "-", "_")
}

// DatabaseTypesModule is the name the API crate re-exports the Rust types
// of its database as, for an API with workers (D65): the implementation
// names a worker's message, and enqueues with a queue's descriptor,
// through it, and a worker's entrypoint claims with the descriptor.
const DatabaseTypesModule = "database_types"

// DepsCall is a Rust SDK client in Deps.
type DepsCall struct {
	// Service is the called API service.
	Service string

	// Field is the Deps field that holds the client.
	Field string

	// Crate is the service's Rust SDK crate, and Path its directory
	// relative to the API crate's, which Cargo.toml depends on.
	Crate string
	Path  string

	// Client is the SDK's struct, which its new builds from a
	// ClientConfig.
	Client string
}

// DepsBucket is a bucket in Deps: an Arc of the HTTP runtime's
// provider-neutral bucket::Bucket, which the entrypoint opens on the
// bucket's provider (D54), GCS's through the runtime's gcs feature.
type DepsBucket struct {
	// Service is the Bucket service.
	Service string

	// Field is the Deps field that holds the bucket.
	Field string

	// ContentAddressed is the Bucket service's contentAddressed (D142):
	// Deps then holds the runtime's bucket::ContentBucket over the bucket,
	// which puts at most MaxBytes.
	ContentAddressed bool
	MaxBytes         int64
}

// DepsMemoryStore is a memory store in Deps (D75): an Arc of the HTTP
// runtime's memorystore::MemoryStore, which the entrypoint opens once, on
// Redis through the runtime's memorystore-redis feature, or disabled while
// the store's field is unset.
type DepsMemoryStore struct {
	// Service is the MemoryStore service.
	Service string

	// Field is the Deps field that holds the store.
	Field string

	// Definitions is the crate of the store's Rust definitions, which the
	// implementation's crate depends on to name a channel or a key, and
	// DefinitionsPath its directory relative to the API crate's; both are
	// empty when the store's outputs write none.
	Definitions     string
	DefinitionsPath string
}

// CrateIdent is the SDK crate as Rust source spells it.
func (c DepsCall) CrateIdent() string {
	return strings.ReplaceAll(c.Crate, "-", "_")
}

// depsFields are the fields every Deps may hold beside its clients.
var depsFields = []string{"config", "db", "engine", "span"}

// JobInfo is a job of the API (D52, D65): a method of the generated Jobs
// trait, which a job's entrypoint calls once per run.
type JobInfo struct {
	// Name is the job's @job class, and Method the Jobs method that runs
	// it, the class in snake case.
	Name   string
	Method string

	// Schedule is the decorator's five-field cron, empty for a job that
	// runs only on demand, and TimeZone the zone it is read in, empty for
	// UTC.
	Schedule string
	TimeZone string

	// TimeoutSeconds bounds one run: the decorator's timeout, or
	// ir.DefaultJobTimeoutSeconds. Retries is how many times a failed run
	// is run again.
	TimeoutSeconds int
	Retries        int
}

// WorkerInfo is a worker of the API (D53, D65): a method of the generated
// Workers trait, which handles one message of its queue.
type WorkerInfo struct {
	// Name is the worker's @worker class, and Method the Workers method
	// that handles a message, the class in snake case.
	Name   string
	Method string

	// Queue is the @queue class of the API's database whose messages the
	// worker handles: the message's type in the database's Rust types
	// (DepsInfo.DatabaseTypesCrate), whose src/queues.rs holds the
	// queue's descriptor in the constant QueueConst (ORDER_PLACED_QUEUE).
	Queue      string
	QueueConst string

	// Concurrency is the decorator's concurrency, how many messages an
	// instance handles at a time unless an environment changes it, and
	// GraceSeconds the decorator's grace, how long a stopped worker lets
	// its running handlers finish.
	Concurrency  int
	GraceSeconds int

	// Behavior is set for a @behaviorWorker (D103): the worker runs its
	// table's behavior queues through the behaviors' core, by functions
	// src/behaviors.rs holds, so Method is empty, and the Workers trait has
	// no method for it but one per event its event queue carries (D104).
	// BehaviorQueues are those queues as src/behaviors.rs names them:
	// deadlines, then changes, then events.
	Behavior       *apigen.BehaviorWorkerInfo
	BehaviorQueues []BehaviorQueue

	// Runtime is the runtime part that handles the worker's queue, one of
	// RuntimeNotifier, RuntimeAgents, RuntimeRuns and RuntimeSearch, for a
	// worker of APIOutput.RuntimeWorkers (#620, #622, #617); empty for one
	// the implementation's Workers handle.
	Runtime string
}

// BehaviorQueue is a queue a behavior worker runs (D103), as
// src/behaviors.rs names it.
type BehaviorQueue struct {
	// Queue is the queue's class in the database, the message's type in
	// its Rust types (TicketDeadline), and Const the constant that holds
	// its descriptor there (TICKET_DEADLINE_QUEUE).
	Queue string
	Const string

	// Kind is what the queue holds: ir.BehaviorQueueDeadlines, the
	// table's deadlines, ir.BehaviorQueueChanges, the writes of its rows
	// its behaviors hear, or ir.BehaviorQueueEvents, the events they emit
	// about its rows (D104).
	Kind string

	// Func is the function that opens the queue on a pool of the
	// database, and Handler the one that runs a message claimed from it
	// (ticket_timers_deadlines and run_ticket_timers_deadline,
	// ticket_timers_changes and run_ticket_timers_change,
	// problem_wake_ups_events and run_problem_wake_ups_event), which the
	// worker's main hands to the HTTP runtime's claim loop.
	Func    string
	Handler string
}

// Changes reports whether the queue is a table's change queue, whose
// handler runs the core's change command.
func (q BehaviorQueue) Changes() bool { return q.Kind == ir.BehaviorQueueChanges }

// Events reports whether the queue is a table's event queue (D104), whose
// handler hands each event to a method of the API's Workers.
func (q BehaviorQueue) Events() bool { return q.Kind == ir.BehaviorQueueEvents }

// Deadlines reports whether the queue is a table's deadline queue, whose
// handler runs the core's deadline command.
func (q BehaviorQueue) Deadlines() bool { return q.Kind == ir.BehaviorQueueDeadlines }

// CallerFunc is the function of src/behaviors.rs that gives the caller a
// behavior worker's commands run as: ticket_timers_caller.
func (w WorkerInfo) CallerFunc() string {
	return rustutil.ToSnakeCase(w.Name) + "_caller"
}

// jobsOf reads the API's jobs, sorted by name.
func jobsOf(schema *ir.Schema) ([]JobInfo, error) {
	var jobs []JobInfo
	for _, job := range apigen.SortedJobs(schema) {
		timeout := ir.DefaultJobTimeoutSeconds
		if job.Timeout != "" {
			seconds, err := registry.TimeoutSeconds(job.Timeout)
			if err != nil {
				return nil, fmt.Errorf("rustrestgen: job %s: timeout: %w", job.Name, err)
			}
			timeout = seconds
		}
		jobs = append(jobs, JobInfo{
			Name:           job.Name,
			Method:         rustutil.Identifier(job.Name, "run"),
			Schedule:       job.Schedule,
			TimeZone:       job.TimeZone,
			TimeoutSeconds: timeout,
			Retries:        job.Retries,
		})
	}
	return jobs, nil
}

// workersOf reads the API's workers, sorted by name: its @worker classes,
// and apart its @behaviorWorker classes (D103), whose handlers
// src/behaviors.rs holds, each with its table's deadline queue, change
// queue and event queue (D104), in that order, and the behaviors that arm
// and hear them from its database among deps (apigen.BehaviorWorkerOf).
func workersOf(schema *ir.Schema, deps map[string]*ir.Schema) (workers, behaviorWorkers []WorkerInfo, err error) {
	for _, w := range apigen.SortedWorkers(schema) {
		if err := registry.CheckWorker(w); err != nil {
			return nil, nil, fmt.Errorf("rustrestgen: worker %s: %w", w.Name, err)
		}
		info := WorkerInfo{
			Name:         w.Name,
			Method:       rustutil.Identifier(w.Name, "handle"),
			Queue:        w.Queue,
			QueueConst:   rustgen.QueueConst(w.Queue),
			Concurrency:  registry.WorkerConcurrency(w),
			GraceSeconds: registry.WorkerGraceSeconds(w),
		}
		if b := w.BehaviorWorker; b != nil {
			info.Method = ""
			info.Behavior = apigen.BehaviorWorkerOf(schema, deps, w)
			if info.Behavior == nil || len(info.Behavior.Queues) == 0 {
				return nil, nil, fmt.Errorf("rustrestgen: @behaviorWorker %s runs %s's behaviors (D103), and the loader gave it no queue: load the schema with its verification, which adds %s's deadline, change and event queues", w.Name, b.Type, b.Type)
			}
			stem := rustutil.ToSnakeCase(w.Name)
			for _, queue := range info.Behavior.Queues {
				q := BehaviorQueue{Queue: queue, Const: rustgen.QueueConst(queue)}
				switch queue {
				case info.Behavior.DeadlineQueue:
					q.Kind, q.Func, q.Handler = ir.BehaviorQueueDeadlines, stem+"_deadlines", "run_"+stem+"_deadline"
				case info.Behavior.ChangeQueue:
					q.Kind, q.Func, q.Handler = ir.BehaviorQueueChanges, stem+"_changes", "run_"+stem+"_change"
				case info.Behavior.EventQueue:
					q.Kind, q.Func, q.Handler = ir.BehaviorQueueEvents, stem+"_events", "run_"+stem+"_event"
				default:
					return nil, nil, fmt.Errorf("rustrestgen: @behaviorWorker %s runs %s, which is none of %s's deadline queue, its change queue and its event queue (D103, D104)", w.Name, queue, b.Type)
				}
				info.BehaviorQueues = append(info.BehaviorQueues, q)
			}
			if info.Behavior.EventQueue == "" && info.Behavior.Emits() {
				return nil, nil, fmt.Errorf("rustrestgen: @behaviorWorker %s hands %s's events to the API's Workers (D104), and the loader gave it no event queue: load the schema with its verification, which adds %s's event queue", w.Name, b.Type, b.Type)
			}
			behaviorWorkers = append(behaviorWorkers, info)
			continue
		}
		workers = append(workers, info)
	}
	return workers, behaviorWorkers, nil
}

// HasJobs reports whether the API declares a job, for which deps.rs
// declares Jobs and the scaffold create_jobs.
func (o *APIOutput) HasJobs() bool { return o.Deps != nil && len(o.Jobs) > 0 }

// HasWorkers reports whether deps.rs declares Workers and the scaffold
// create_workers: the API declares a worker, or a behavior worker whose
// table's behaviors emit events, each handed to a method of Workers (D104).
func (o *APIOutput) HasWorkers() bool {
	return o.Deps != nil && (len(o.Workers) > 0 || len(o.EventHandlers()) > 0)
}

// HasBackgroundWork reports whether deps.rs declares Jobs or Workers, and
// BoxError, the error their methods return.
func (o *APIOutput) HasBackgroundWork() bool { return o.HasJobs() || o.HasWorkers() }

// HasTraits reports whether deps.rs declares a trait an implementation
// implements beside a namespace's, whose methods fail with BoxError: Jobs,
// Workers or a deriver's (D74).
func (o *APIOutput) HasTraits() bool { return o.HasBackgroundWork() || o.HasDerivers() }

// The functions an implementation of an API with jobs or workers declares
// in its src/lib.rs, which a job's and a worker's entrypoint call with the
// API's Deps (D65).
const (
	JobsFunc    = "create_jobs"
	WorkersFunc = "create_workers"
)

// JobSignature is the signature of job's method in the Jobs trait.
func (o *APIOutput) JobSignature(job JobInfo) string {
	return rustSignature("    ", "async fn "+job.Method, []string{"&self", "shutdown: Shutdown"}, "Result<(), BoxError>", ";")
}

// WorkerSignature is the signature of worker's method in the Workers
// trait, its message typed by the database's Rust types.
func (o *APIOutput) WorkerSignature(worker WorkerInfo) string {
	return rustSignature("    ", "async fn "+worker.Method, []string{"&self", "message: " + o.Deps.DatabaseTypesCrateIdent() + "::" + worker.Queue}, "Result<(), BoxError>", ";")
}

// EventSignature is the signature of an event handler's method in the
// Workers trait (D104): the event, typed by the API's types, and the
// EventRun its behavior worker runs it in.
func (o *APIOutput) EventSignature(h EventHandler) string {
	return rustSignature("    ", "async fn "+h.Fn, []string{"&self", "event: crate::types::" + h.Event, "run: &crate::behaviors::EventRun<'_>"}, "Result<(), BoxError>", ";")
}

// ManualRoutesFunc is the function an implementation of an API with a
// @manualRouteRegistration operation declares in its src/lib.rs, which a
// server's entrypoint calls with the API's Deps and whose handlers it
// mounts with build_router_with_manual_routes (D51).
const ManualRoutesFunc = "create_manual_routes"

// ManualSignature is the signature of the method of the manual operation
// endpoint in the ManualRoutes trait: the operation's namespace and name,
// as the router names its handler.
func (o *APIOutput) ManualSignature(endpoint EndpointInfo) string {
	return rustSignature("    ", "async fn "+endpoint.SnakeName(), []string{"&self", "ctx: RequestContext", "request: Request"}, "Result<Response, ApiError>", ";")
}

// DepsExports are the items lib.rs re-exports from deps.rs: Deps and
// Handlers, and Jobs, Workers and BoxError for an API with either.
func (o *APIOutput) DepsExports() string {
	names := []string{"Deps", "Handlers"}
	if o.HasPublicDeps() {
		names = append(names, "PublicDeps")
	}
	if o.HasPublicGlobalDB() {
		names = append(names, "PublicGlobalDb", "PublicGlobalRepositories")
		if o.Deps == nil || !o.Deps.SQLite {
			names = append(names, "PublicGlobalConn", "PublicGlobalTx")
		}
	}
	if o.HasTenantBucketHelpers() {
		names = append(names, "SharedBucket")
	}
	if o.HasTraits() || o.HasWiring() {
		names = append(names, "BoxError")
	}
	if o.HasJobs() {
		names = append(names, "Jobs")
	}
	if o.HasWorkers() {
		names = append(names, "Workers")
	}
	names = append(names, o.DeriverExports()...)
	return strings.TrimPrefix(rustutil.UseLine("deps", names), "use ")
}

// HasDatabaseTypes reports whether the crate re-exports its database's
// Rust types as database_types: for its workers' messages and queues,
// a behavior worker's among them (D65, D103), and for the repositories its
// table operations, graph operations and, on a database whose rows keep
// to a caller, behavior operations read through (D106, D138, D181).
func (o *APIOutput) HasDatabaseTypes() bool {
	return o.Deps != nil && o.Deps.DatabaseTypesCrate != "" && (len(o.Workers) > 0 || len(o.BehaviorWorkers) > 0 || o.HasTableOperations() || o.HasGraphOperations() || o.HasRowFeatureOperations() || o.HasAccessGrantOperations() || o.HasShareOperations() || o.HasTriageOperations() || o.HasFileProcessing() || o.BehaviorsHeld() || o.HasWiring() || o.HasPublicGlobalDB() || o.HasFilterCopies())
}

// DatabaseTypesDependency is the Cargo.toml dependency on the database's
// Rust types for an API with workers or derivers, nil without one or when
// the crate depends on them already for a dependency's validators.
func (o *APIOutput) DatabaseTypesDependency() *DependencyCrate {
	if o.Deps == nil || (!o.HasDatabaseTypes() && !o.HasDerivers()) || o.Deps.DatabaseTypesCrate == "" {
		return nil
	}
	for _, crate := range o.DependencyCrates {
		if crate.Name == o.Deps.DatabaseTypesCrate {
			return nil
		}
	}
	return &DependencyCrate{Name: o.Deps.DatabaseTypesCrate, Path: o.Deps.DatabaseTypesPath}
}

// DependencyFeatures is what follows the path of the Cargo.toml dependency
// on the crate name: for the database's Rust types of an API with table
// operations, graph operations or a deriver of tables, the feature of the
// database's dialect, which the repositories they are served from, or
// pulled and settled through, are behind (D116, D138, D146), of an API
// whose database has a calendar source or a @searchable table, whose
// calendar and search read the repositories' definition (D188), and of an
// API whose behavior operations check the caller's reach of a row through
// the repositories (BehaviorsHeld, D181), or that builds its database's
// runtime parts (HasWiring); empty for any other crate.
func (o *APIOutput) DependencyFeatures(name string) string {
	if o.Deps == nil || name != o.Deps.DatabaseTypesCrate || (!o.HasTableOperations() && !o.HasGraphOperations() && !o.HasRowFeatureOperations() && !o.HasAccessGrantOperations() && !o.HasShareOperations() && !o.HasTriageOperations() && !o.HasFileProcessing() && !o.HasDerivers() && !o.ReadsAcrossTables && !o.BehaviorsHeld() && !o.HasWiring() && !o.HasPublicGlobalDB() && !o.HasFilterCopies()) {
		return ""
	}
	return `, features = ["` + o.DatabaseDialect() + `"]`
}

// SetDeps sets what Deps holds, so the crate writes src/deps.rs, refusing
// a client or a bucket whose field would take the name of another of its
// fields.
func (o *APIOutput) SetDeps(deps DepsInfo) error {
	seen := map[string]string{}
	for _, name := range depsFields {
		seen[name] = "Deps." + name
	}
	for _, call := range deps.Calls {
		if prev, clash := seen[call.Field]; clash {
			return fmt.Errorf("rustrestgen: %s calls %s, whose client would be Deps.%s, the field of %s", o.SchemaName, call.Service, call.Field, prev)
		}
		seen[call.Field] = call.Service
	}
	for _, b := range deps.Buckets {
		if prev, clash := seen[b.Field]; clash {
			return fmt.Errorf("rustrestgen: %s lists bucket %s, which would be Deps.%s, the field of %s", o.SchemaName, b.Service, b.Field, prev)
		}
		seen[b.Field] = b.Service
	}
	for _, m := range deps.MemoryStores {
		if prev, clash := seen[m.Field]; clash {
			return fmt.Errorf("rustrestgen: %s lists memory store %s, which would be Deps.%s, the field of %s", o.SchemaName, m.Service, m.Field, prev)
		}
		seen[m.Field] = m.Service
	}
	if err := o.setWiring(&deps); err != nil {
		return err
	}
	if err := o.checkMcpWebhookKeys(&deps); err != nil {
		return err
	}
	if err := o.checkWebhookEndpointService(&deps); err != nil {
		return err
	}
	hasNotifier := deps.Wiring != nil && deps.Wiring.Notifier()
	for i := range o.BehaviorWorkers {
		if o.BehaviorWorkers[i].Behavior != nil {
			b := *o.BehaviorWorkers[i].Behavior
			b.HasNotifier = hasNotifier
			o.BehaviorWorkers[i].Behavior = &b
		}
	}
	if (len(o.Workers) > 0 || len(o.BehaviorWorkers) > 0 || len(o.RuntimeWorkers) > 0) && deps.DatabaseTypesCrate == "" {
		return fmt.Errorf("rustrestgen: %s declares workers, whose messages are its database's Rust types, and its Deps names none", o.SchemaName)
	}
	if len(o.Derivers) > 0 && deps.DatabaseTypesCrate == "" {
		return fmt.Errorf("rustrestgen: %s declares derivers, whose methods its database's Rust types type, and its Deps names none", o.SchemaName)
	}
	if err := o.checkBehaviorDeps(&deps); err != nil {
		return err
	}
	// Implementations::new builds the store of the idempotency keys over
	// Deps.db (D140).
	if o.HasIdempotent() && deps.Database == "" {
		return fmt.Errorf("rustrestgen: %s has @idempotent operations, whose keys its database keeps (D140), and its Deps names no database", o.SchemaName)
	}
	if err := o.checkSQLiteDeps(&deps); err != nil {
		return err
	}
	o.Deps = &deps
	if err := o.checkTableDeps(); err != nil {
		o.Deps = nil
		return err
	}
	if err := o.checkImporterDeps(); err != nil {
		o.Deps = nil
		return err
	}
	if err := o.checkGraphDeps(); err != nil {
		o.Deps = nil
		return err
	}
	if err := o.checkRowFeatureDeps(); err != nil {
		o.Deps = nil
		return err
	}
	if err := o.checkAccessGrantsDeps(); err != nil {
		o.Deps = nil
		return err
	}
	if err := o.checkShareDeps(); err != nil {
		o.Deps = nil
		return err
	}
	if err := o.checkTriageDeps(); err != nil {
		o.Deps = nil
		return err
	}
	if err := o.checkFileProcessingDeps(); err != nil {
		o.Deps = nil
		return err
	}
	if err := o.checkFileProcessingDeps(); err != nil {
		o.Deps = nil
		return err
	}
	return nil
}

// DepsField is the Deps field of the client of the API service named
// service, of the bucket of the Bucket service named service, or of the
// store of the MemoryStore service named service: its name
// in snake_case (shop-api is shop_api).
func DepsField(service string) string {
	return rustutil.ToSnakeCase(service)
}

// ChecksEndUsers reports whether an operation needs a caller that the
// implementation establishes: Handlers then holds the authenticator. An
// API whose authDb has a User table has the identity runtime establish
// every end user (D50), whose authenticator the entrypoint builds.
func (o *APIOutput) ChecksEndUsers() bool {
	return o.HasAuth && o.Identity == nil
}

// NonWebhookHandlersFields are the unconditional fields of Handlers (excluding
// server-only webhook_verifiers).
func (o *APIOutput) NonWebhookHandlersFields() []string {
	var fields []string
	for _, ns := range o.Namespaces {
		fields = append(fields, rustutil.ToSnakeCase(ns))
	}
	if o.ChecksEndUsers() {
		fields = append(fields, "authenticator")
	}
	return fields
}

// HandlersFields are the fields of Handlers: one per namespace, the
// authenticator when the implementation establishes the end user, and the
// webhook verifiers.
func (o *APIOutput) HandlersFields() []string {
	fields := o.NonWebhookHandlersFields()
	if o.HasImporters() {
		fields = append(fields, "import_person")
	}
	if len(o.WebhookProviders) > 0 {
		fields = append(fields, "webhook_verifiers")
	}
	return fields
}

// DepsUses are the use declarations of src/deps.rs beside std's: the
// config, what it names from the interfaces module (each namespace's trait,
// Implementations and the webhook verifier's trait), async_trait for Jobs
// and Workers, and the runtime's Bucket, pool, authenticators and
// Shutdown.
func (o *APIOutput) DepsUses() []string {
	var uses []string
	if o.HasEnvConfig {
		uses = append(uses, "use crate::config::EnvConfig;")
	}
	interfaces := []string{"Implementations"}
	for _, ns := range o.Namespaces {
		interfaces = append(interfaces, rustutil.ToPascalCase(ns)+"Implementation")
	}
	if o.HasDerivers() {
		// The database's types, which type the derivers' methods (D74).
		uses = append(uses, "use crate::"+DatabaseTypesModule+";")
	}
	uses = append(uses, rustutil.UseLine("crate::interfaces", interfaces))
	if len(o.WebhookProviders) > 0 {
		uses = append(uses, "#[cfg(feature = \"server\")]\nuse crate::interfaces::WebhookVerifier;")
	}
	if o.HasTraits() || o.HasTenantBucketHelpers() {
		// The Jobs, Workers, derivers' traits, and SharedBucket impl, after
		// crate's paths, as rustfmt orders them.
		uses = append(uses, "use async_trait::async_trait;")
	}
	if o.HasDerivers() {
		uses = append(uses, "use serde::{Deserialize, Serialize};")
	}
	var runtime []string
	var bucketItems []string
	if o.Deps != nil && slices.ContainsFunc(o.Deps.Buckets, func(b DepsBucket) bool { return !b.ContentAddressed }) {
		bucketItems = append(bucketItems, "Bucket")
	}
	if o.Deps != nil && slices.ContainsFunc(o.Deps.Buckets, func(b DepsBucket) bool { return b.ContentAddressed }) {
		bucketItems = append(bucketItems, "ContentBucket")
	}
	if o.HasTenantBucketHelpers() {
		bucketItems = append(bucketItems, "Bucket", "BucketError", "TenantBucket")
	}
	if len(bucketItems) > 0 {
		runtime = append(runtime, formatRuntimeModuleUse("bucket", bucketItems))
	}
	var memoryStoreItems []string
	if o.Deps != nil && len(o.Deps.MemoryStores) > 0 {
		memoryStoreItems = append(memoryStoreItems, "MemoryStore")
	}
	if o.HasTenantMemoryStoreHelpers() {
		memoryStoreItems = append(memoryStoreItems, "for_tenant", "MemoryStoreError", "TenantMemoryStore")
	}
	if len(memoryStoreItems) > 0 {
		runtime = append(runtime, formatRuntimeModuleUse("memorystore", memoryStoreItems))
	}
	if o.HasTenancy {
		tenancyItems := []string{"TenantResolutionConfig"}
		if o.HasTenantBucketHelpers() || o.HasTenantMemoryStoreHelpers() {
			tenancyItems = append(tenancyItems, "TenantContext")
		}
		runtime = append(runtime, formatRuntimeModuleUse("tenancy", tenancyItems))
	}
	if w := o.Wiring(); w != nil {
		if w.Agents() {
			runtime = append(runtime, "orm::agents::Agents")
		}
		if w.Inbound {
			runtime = append(runtime, "orm::inbound::Inbound")
		}
		if w.Notifier() {
			runtime = append(runtime, "orm::notify::Notifier")
		}
	}
	if o.Providers != nil {
		runtime = append(runtime, "providers::Providers")
	}
	switch {
	case o.Deps != nil && o.Deps.Database != "" && o.Deps.SQLite:
		runtime = append(runtime, "orm::sqlite::Database")
	case o.Deps != nil && o.Deps.Database != "":
		runtime = append(runtime, "postgres::Pool")
	}
	if o.ChecksEndUsers() {
		runtime = append(runtime, "Authenticator")
	}
	if o.Identity != nil {
		runtime = append(runtime, "IdentityAuthenticator")
	}
	if o.HasServiceCallers {
		runtime = append(runtime, "ServiceAuthenticator")
	}
	if o.HasJobs() {
		runtime = append(runtime, "Shutdown")
	}
	if o.HasDerivers() {
		// A deriver answers the HTTP runtime's loop (D146).
		runtime = append(runtime, "deriver::{DerivationAnswer, DerivationItem}")
	}
	if len(runtime) > 0 {
		uses = append(uses, rustutil.UseLine(o.RuntimeCrateIdent, runtime))
	}
	return uses
}

// NewSignature is the signature of Implementations::new, indented as a
// method of an impl: the handlers, the identity runtime's authenticator for
// an API over the user model (D50), the service authenticator for an API
// with a service clause (D37), the pool of its database for an API with
// behavior operations (D103), table operations (D106), graph operations
// (D138) or row feature operations (#723), the keyring of the database's
// Encrypted<T> fields for table operations over one (D85), and the bucket
// the row feature operations sign a file's URLs of (#723), on one line
// when it fits.
func (o *APIOutput) NewSignature() string {
	params := []string{"handlers: Handlers"}
	if o.Identity != nil {
		params = append(params, "authenticator: Arc<IdentityAuthenticator>")
	}
	if o.HasServiceCallers {
		params = append(params, "service_authenticator: Arc<dyn ServiceAuthenticator>")
	}
	if o.HasBehaviorOperations() || o.HasTableOperations() || o.HasGraphOperations() || o.HasRowFeatureOperations() || o.HasAccessGrantOperations() || o.HasShareOperations() || o.HasIdempotent() {
		params = append(params, "db: "+o.DatabaseType())
	}
	if o.AnyFieldKeys() {
		params = append(params, "field_keys: Arc<crate::runtime::orm::FieldKeyring>")
	}
	if o.RowFeatureBucket() != "" {
		if o.RowFeatureBucketContentAddressed() {
			params = append(params, "attachments: ContentBucket")
		} else {
			params = append(params, "attachments: Arc<dyn Bucket>")
		}
	}
	if o.HasTriageOperations() {
		params = append(params, "inbound: Inbound")
	}
	if o.HasImporters() {
		params = append(params, "imports: crate::runtime::importer::Imports")
	}
	if o.HasTenancy {
		params = append(params, "tenancy: TenantResolutionConfig")
	}
	if o.HasModerationOperations() {
		params = append(params, "moderation: Arc<dyn crate::runtime::moderation::ModerationHandler>")
	}
	if o.HasErasureOperations() {
		params = append(params, "erasure: Arc<dyn crate::runtime::erasure::ErasureHandler>")
	}
	return rustFn("    ", "pub fn new", params, "Self")
}

// TableFieldKeys reports whether the router's table operations seal and
// open Encrypted<T> fields (D85): Implementations::new then takes the
// keyring of the database's key secret, which src/tables.rs reads from the
// API's config (field_keys).
func (o *APIOutput) TableFieldKeys() bool {
	return o.HasTableOperations() && o.Deps != nil && o.Deps.FieldKeys != ""
}

// RowFeatureFieldKeys reports whether the router's row feature operations
// seal and open Encrypted<T> fields (D85, #723): Implementations::new then
// takes the keyring of the database's key secret, which src/rowfeatures.rs
// reads from the API's config (field_keys).
func (o *APIOutput) RowFeatureFieldKeys() bool {
	return o.HasRowFeatureOperations() && o.Deps != nil && o.Deps.FieldKeys != ""
}

// ShareFieldKeys reports whether the router's share operations, which write
// a row's lists through its repository (#1360), need the keyring.
func (o *APIOutput) ShareFieldKeys() bool {
	return o.HasShareOperations() && o.Deps != nil && o.Deps.FieldKeys != ""
}

// AnyFieldKeys reports whether table operations, row feature operations or
// share operations need the Encrypted<T> field keyring (D85, #723).
func (o *APIOutput) AnyFieldKeys() bool { return o.FieldKeysModule() != "" }

// FieldKeysModule is the module of the crate whose field_keys reads the
// keyring from the API's config: the first of the ones that need it, and
// empty for an API that needs none.
func (o *APIOutput) FieldKeysModule() string {
	switch {
	case o.TableFieldKeys():
		return "tables"
	case o.RowFeatureFieldKeys():
		return "rowfeatures"
	case o.ShareFieldKeys():
		return "sharing"
	}
	return ""
}

// FieldKeysField is the field of EnvConfig that holds the key secret.
func (o *APIOutput) FieldKeysField() string {
	if o.Deps == nil {
		return ""
	}
	return o.Deps.FieldKeys
}

// IdempotencyStoreType is the HTTP runtime's store of idempotency keys over
// Deps.db (D140): Postgres's over the pool, or SQLite's over the file.
func (o *APIOutput) IdempotencyStoreType() string {
	if o.Deps != nil && o.Deps.SQLite {
		return o.RuntimeCrateIdent + "::idempotency::SqliteStore"
	}
	return o.RuntimeCrateIdent + "::idempotency::PostgresStore"
}

// DatabaseType is the type of Deps.db: a pool of the API's database, or,
// for a database whose DB service lists sqlite first, its SQLite file
// (D116).
func (o *APIOutput) DatabaseType() string {
	if o.Deps != nil && o.Deps.SQLite {
		return "Arc<Database>"
	}
	return "Pool"
}

// DatabaseDialect is the dialect of the API's database, postgres unless
// its DB service lists sqlite first.
func (o *APIOutput) DatabaseDialect() string {
	if o.Deps != nil && o.Deps.SQLite {
		return "sqlite"
	}
	return "postgres"
}

// NotImplemented is the body of endpoint's method in the implementation's
// impl: a 501 naming the method, laid out as rustfmt lays the call out.
func (s ImplementationScaffold) NotImplemented(endpoint EndpointInfo) string {
	message := rustString(rustutil.ToSnakeCase(endpoint.Namespace) + "." + endpoint.FunctionName + " is not implemented")
	if call := "ApiError::not_implemented(" + message + ")"; len(call) <= 60 {
		return "        Err(" + call + ")"
	}
	return "        Err(ApiError::not_implemented(\n            " + message + ",\n        ))"
}

// rustFn is a function's signature through its opening brace, indented by
// indent: on one line when it fits in 100 columns, as rustfmt lays it out,
// and otherwise a parameter to a line.
func rustFn(indent, name string, params []string, result string) string {
	return rustSignature(indent, name, params, result, " {")
}

// rustSignature is a function's signature followed by end, its opening
// brace or, in a trait, a semicolon, laid out as rustFn lays one out.
func rustSignature(indent, name string, params []string, result, end string) string {
	line := indent + name + "(" + strings.Join(params, ", ") + ") -> " + result + end
	if len(line) <= 100 {
		return line
	}
	var b strings.Builder
	b.WriteString(indent + name + "(\n")
	for _, param := range params {
		b.WriteString(indent + "    " + param + ",\n")
	}
	b.WriteString(indent + ") -> " + result + end)
	return b.String()
}

// RuntimeFeatures are the HTTP runtime's features the crate turns on:
// identity for the user model (D50); postgres, Deps.db's pool, for an API
// with a database, and identity-postgres beside both, so the identity store
// runs over the same pool; and http-client for an API that calls another,
// whose credential may be a Google ID token (D57), whose OAuth server
// fetches Client ID Metadata Documents (#695), or whose auth provider signs
// its users in, with keys the issuer serves (#1323).
func (o *APIOutput) RuntimeFeatures() []string {
	var features []string
	if o.Identity != nil {
		features = append(features, "identity")
	}
	if o.Deps != nil {
		// Deps.db's pool is the one the behavior operations run on (D103), so
		// a crate with them has a database.
		switch {
		case o.Deps.Database != "" && o.Deps.SQLite:
			features = append(features, "sqlite")
			// The identity store runs on a connection of its own to the file
			// (D116).
			if o.Identity != nil {
				features = append(features, "identity-sqlite")
			}
		case o.Deps.Database != "":
			features = append(features, "postgres")
			if o.Identity != nil {
				features = append(features, "identity-postgres")
			}
		}
		// A webhook delivery is POSTed through the runtime's checked client
		// (#1106).
		if len(o.Deps.Calls) > 0 || (o.Deps.SQLite && o.DeliversMcpWebhooks()) {
			features = append(features, "http-client")
		}
	}
	fetches := o.Identity != nil && (o.Identity.ExternalSignIn || (o.Identity.OAuth != nil && o.Identity.OAuth.MetadataDocuments))
	if fetches && !slices.Contains(features, "http-client") {
		features = append(features, "http-client")
	}
	return features
}

// ImplementationScaffold is the template view of the implementation
// crate's scaffold.
type ImplementationScaffold struct {
	*APIOutput
	// Crate is the implementation crate's name
	// (Naming.RustImplementationCrate).
	Crate string
	// APIPath and RuntimePath are the API crate's and the HTTP runtime's
	// directories relative to the implementation's, which its Cargo.toml
	// depends on.
	APIPath     string
	RuntimePath string
	// Definitions are the crates of the Rust definitions of the memory
	// stores the API lists (D75), by their paths relative to the
	// implementation's directory, which its Cargo.toml depends on.
	Definitions []ScaffoldDependency
}

// ScaffoldDependency is a crate the implementation's Cargo.toml depends on
// by path.
type ScaffoldDependency struct {
	Crate string
	Path  string
}

// CargoDependency is an entry of a Cargo.toml's [dependencies]: a crate
// and the value it is given, a version or an inline table.
type CargoDependency struct {
	Crate string
	Value string
}

// Line is the entry as Cargo.toml writes it.
func (d CargoDependency) Line() string { return d.Crate + " = " + d.Value }

// Dependencies are the [dependencies] the scaffold's Cargo.toml writes
// first: async-trait, axum for an API with a manual route, http for one
// whose routes check an end user, and the API crate and the HTTP runtime
// by their paths.
func (s ImplementationScaffold) Dependencies() []CargoDependency {
	deps := []CargoDependency{{Crate: "async-trait", Value: `"0.1.89"`}}
	if len(s.ManualEndpoints) > 0 {
		deps = append(deps, CargoDependency{Crate: "axum", Value: `"0.8.9"`})
	}
	if s.ChecksEndUsers() {
		deps = append(deps, CargoDependency{Crate: "http", Value: `"1"`})
	}
	return append(deps,
		CargoDependency{Crate: s.CrateName, Value: pathDependency(s.APIPath)},
		CargoDependency{Crate: s.RuntimeCrate, Value: pathDependency(s.RuntimePath)})
}

// DefinitionDependencies are the [dependencies] the scaffold's Cargo.toml
// writes after Dependencies: the definitions of each memory store the API
// lists, by their paths (D75).
func (s ImplementationScaffold) DefinitionDependencies() []CargoDependency {
	var deps []CargoDependency
	for _, d := range s.Definitions {
		deps = append(deps, CargoDependency{Crate: d.Crate, Value: pathDependency(d.Path)})
	}
	return deps
}

// pathDependency is the inline table of a dependency on the crate at path.
func pathDependency(path string) string {
	return `{ path = "` + path + `" }`
}

// CrateIdent is the API crate as Rust source spells it.
func (s ImplementationScaffold) CrateIdent() string {
	return strings.ReplaceAll(s.CrateName, "-", "_")
}

// UsesTypes reports whether a method signature of the implementation names
// the types crate: an endpoint's, or an event handler's (D104).
func (s ImplementationScaffold) UsesTypes() bool {
	for _, endpoint := range s.ImplementedEndpoints() {
		if endpoint.UsesTypes() {
			return true
		}
	}
	return s.HasWorkers() && len(s.EventHandlers()) > 0
}

// EventMethodSignature is the signature of an event handler's method in
// the scaffold's impl of Workers (D104), its event named through the API
// crate's types and its run through its behaviors module.
func (s ImplementationScaffold) EventMethodSignature(h EventHandler) string {
	return rustFn("    ", "async fn "+h.Fn, []string{"&self", "_event: types::" + h.Event, "_run: &EventRun<'_>"}, "Result<(), BoxError>")
}

// EventRunUse is the use declaration of the API crate's EventRun, which
// the scaffold's event handlers take (D104); empty without one.
func (s ImplementationScaffold) EventRunUse() string {
	if !s.HasWorkers() || len(s.EventHandlers()) == 0 {
		return ""
	}
	return "use " + s.CrateIdent() + "::behaviors::EventRun;"
}

// APIUse is the use declaration of what the implementation names from the
// API crate: Deps, Handlers, each namespace's trait and each Args struct
// its methods take.
func (s ImplementationScaffold) APIUse() string {
	names := []string{"Deps", "Handlers"}
	if s.HasPublicNamespaces() {
		names = append(names, "PublicDeps")
	}
	for _, ns := range s.Namespaces {
		names = append(names, rustutil.ToPascalCase(ns)+"Implementation")
	}
	for _, endpoint := range s.ImplementedEndpoints() {
		if endpoint.HasArgs() {
			names = append(names, endpoint.ArgsName)
		}
	}
	if s.HasTraits() || s.HasWiring() {
		names = append(names, "BoxError")
	}
	if s.HasJobs() {
		names = append(names, "Jobs")
	}
	if s.HasWiring() {
		names = append(names, "Wire", "WiringDeps")
	}
	if s.HasWorkers() {
		names = append(names, "Workers")
	}
	// A worker's message is of the database's types; an event handler's
	// event is of the API's (D104).
	if len(s.Workers) > 0 && s.HasWorkers() || s.HasDerivers() {
		names = append(names, DatabaseTypesModule)
	}
	if s.HasDerivers() {
		names = append(names, "DerivedAnswer", "DerivedItem", "Derivers")
		for _, d := range s.Derivers {
			names = append(names, d.Trait)
		}
		for _, m := range s.DerivedInputs() {
			names = append(names, m.Inputs)
		}
	}
	if len(s.ManualEndpoints) > 0 {
		names = append(names, "ManualRoutes")
	}
	return rustutil.UseLine(s.CrateIdent(), names)
}

// JobsStruct is the struct the scaffold implements Jobs with, named after
// the API: ShopStockJobs.
func (s ImplementationScaffold) JobsStruct() string {
	return rustutil.ToPascalCase(s.SchemaName) + "Jobs"
}

// WorkersStruct is the struct the scaffold implements Workers with:
// ShopStockWorkers.
func (s ImplementationScaffold) WorkersStruct() string {
	return rustutil.ToPascalCase(s.SchemaName) + "Workers"
}

// JobMethodSignature is the signature of job's method in the scaffold's
// impl of Jobs.
func (s ImplementationScaffold) JobMethodSignature(job JobInfo) string {
	return rustFn("    ", "async fn "+job.Method, []string{"&self", "_shutdown: Shutdown"}, "Result<(), BoxError>")
}

// WorkerMethodSignature is the signature of worker's method in the
// scaffold's impl of Workers, its message named through the API crate's
// re-export of its database's types.
func (s ImplementationScaffold) WorkerMethodSignature(worker WorkerInfo) string {
	return rustFn("    ", "async fn "+worker.Method, []string{"&self", "_message: " + DatabaseTypesModule + "::" + worker.Queue}, "Result<(), BoxError>")
}

// ManualRoutesStruct is the struct the scaffold implements ManualRoutes
// with, named after the API: ShopStockManualRoutes.
func (s ImplementationScaffold) ManualRoutesStruct() string {
	return rustutil.ToPascalCase(s.SchemaName) + "ManualRoutes"
}

// ManualMethodSignature is the signature of the manual operation
// endpoint's method in the scaffold's impl of ManualRoutes.
func (s ImplementationScaffold) ManualMethodSignature(endpoint EndpointInfo) string {
	return rustFn("    ", "async fn "+endpoint.SnakeName(), []string{"&self", "_ctx: RequestContext", "_request: Request"}, "Result<Response, ApiError>")
}

// Async reports whether the scaffold implements a trait, whose impls are
// #[async_trait] and hold their deps in an Arc: a namespace's, the
// authenticator's, Jobs, Workers or ManualRoutes.
func (s ImplementationScaffold) Async() bool {
	return len(s.Namespaces) > 0 || s.ChecksEndUsers() || s.HasTraits() || len(s.ManualEndpoints) > 0
}

// RuntimeUse is the use declaration of what the implementation names from
// the HTTP runtime: the error and the request context its methods take,
// and the authenticator's trait and principal when it establishes the end
// user. Empty when it names none.
func (s ImplementationScaffold) RuntimeUse() string {
	var names []string
	manual := len(s.ManualEndpoints) > 0
	if len(s.Namespaces) > 0 || s.ChecksEndUsers() || manual {
		names = append(names, "ApiError")
	}
	if len(s.Namespaces) > 0 || manual {
		names = append(names, "RequestContext")
	}
	if s.ChecksEndUsers() {
		names = append(names, "Authenticator", "Principal")
	}
	if s.HasJobs() {
		names = append(names, "Shutdown")
	}
	if len(names) == 0 {
		return ""
	}
	return rustutil.UseLine(s.RuntimeCrateIdent, names)
}

// MethodSignature is the signature of endpoint's method in the
// implementation's impl of its namespace's trait.
func (s ImplementationScaffold) MethodSignature(endpoint EndpointInfo) string {
	params := []string{"&self", "_ctx: RequestContext"}
	if endpoint.HasArgs() {
		params = append(params, "_args: "+endpoint.ArgsName)
	}
	return rustFn("    ", "async fn "+endpoint.FunctionName, params, "Result<"+endpoint.OutputRustType+", ApiError>")
}

// ImplementationManifest is the manifest the scaffold writes; a directory
// that holds one is an implementation, which the scaffold never writes into.
const ImplementationManifest = "Cargo.toml"

// ImplementationLib is the file the scaffold writes the implementation in.
var ImplementationLib = filepath.Join("src", "lib.rs")

// WriteImplementationScaffold writes the scaffold of the API's Rust
// implementation into dir, the crate the naming file's
// [implementation_paths] rust template places it in, when the crate is
// missing: when dir holds no Cargo.toml (D57). It never writes into a
// crate that exists, so it never overwrites the engineer's code, and
// reports whether it wrote. Its Cargo.toml depends on the API crate at
// apiDir and on the HTTP runtime at paths.HTTPRuntimeRust, by paths
// relative to dir, for the crate's editor and its own `cargo test`; a
// stack's server builds against the crate's mirror under its output root,
// whose Cargo.toml names that root's API crate (D65). Its create(deps)
// returns the Handlers, each method answering 501 Not Implemented. The
// output must have its Deps (SetDeps).
func WriteImplementationScaffold(output *APIOutput, dir, apiDir string, paths naming.LocalPaths, names naming.Naming) (bool, error) {
	exists, err := ImplementationExists(dir)
	if err != nil || exists {
		return false, err
	}
	view, err := implementationScaffold(output, dir, apiDir, paths, names)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		return false, fmt.Errorf("create implementation crate %s: %w", dir, err)
	}
	generateFile := newFileWriter()
	for _, file := range []struct{ template, name string }{
		{"implementation-cargo.tmpl", ImplementationManifest},
		{"implementation-lib.tmpl", ImplementationLib},
	} {
		if _, err := codegen.GenerateFileIfNotExists(generateFile, file.template, filepath.Join(dir, file.name), view); err != nil {
			return false, fmt.Errorf("write implementation scaffold: %w", err)
		}
	}
	return true, nil
}

// implementationScaffold is what the scaffold of the API's implementation
// at dir is written from: its crate's name and the paths from dir of the
// API crate at apiDir, the runtime and each memory store's definitions.
func implementationScaffold(output *APIOutput, dir, apiDir string, paths naming.LocalPaths, names naming.Naming) (ImplementationScaffold, error) {
	view := ImplementationScaffold{APIOutput: output, Crate: names.OrDefault().RustImplementationCrate(output.SchemaName)}
	if output.Deps == nil {
		return view, fmt.Errorf("rustrestgen: the implementation scaffold of %s needs its Deps", output.SchemaName)
	}
	if paths.HTTPRuntimeRust == "" {
		return view, fmt.Errorf("rustrestgen: [paths] http_runtime_rust is required to locate the http-runtime crate from the implementation of %s", output.SchemaName)
	}
	var err error
	if view.APIPath, err = naming.RelPath(dir, apiDir); err != nil {
		return view, fmt.Errorf("rustrestgen: the API crate's path from the implementation of %s: %w", output.SchemaName, err)
	}
	if view.RuntimePath, err = naming.RelPath(dir, paths.HTTPRuntimeRust); err != nil {
		return view, fmt.Errorf("rustrestgen: the runtime crate's path from the implementation of %s: %w", output.SchemaName, err)
	}
	for _, m := range output.Deps.MemoryStores {
		if m.Definitions == "" {
			continue
		}
		path, err := naming.RelPath(dir, filepath.Join(apiDir, m.DefinitionsPath))
		if err != nil {
			return view, fmt.Errorf("rustrestgen: the definitions of %s from the implementation of %s: %w", m.Service, output.SchemaName, err)
		}
		view.Definitions = append(view.Definitions, ScaffoldDependency{Crate: m.Definitions, Path: path})
	}
	return view, nil
}

// ImplementationDependencies are what the scaffold of the API's
// implementation at dir depends on now, by the entries its Cargo.toml
// writes (Dependencies, DefinitionDependencies). A stack's build warns of
// one an implementation it no longer writes lacks (D100).
func ImplementationDependencies(output *APIOutput, dir, apiDir string, paths naming.LocalPaths, names naming.Naming) ([]CargoDependency, error) {
	view, err := implementationScaffold(output, dir, apiDir, paths, names)
	if err != nil {
		return nil, err
	}
	return append(view.Dependencies(), view.DefinitionDependencies()...), nil
}

// MissingCargoDependencies returns each of deps that the Cargo.toml in dir
// names in none of its [dependencies], [dev-dependencies] and
// [build-dependencies], by its key or as the package a renamed one takes,
// in the order of deps (D100).
func MissingCargoDependencies(dir string, deps []CargoDependency) ([]CargoDependency, error) {
	path := filepath.Join(dir, ImplementationManifest)
	var manifest map[string]any
	if _, err := toml.DecodeFile(path, &manifest); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	listed := map[string]bool{}
	for _, table := range []string{"dependencies", "dev-dependencies", "build-dependencies"} {
		entries, _ := manifest[table].(map[string]any)
		for crate, value := range entries {
			listed[crate] = true
			if inline, ok := value.(map[string]any); ok {
				if pkg, ok := inline["package"].(string); ok {
					listed[pkg] = true
				}
			}
		}
	}
	var missing []CargoDependency
	for _, dep := range deps {
		if !listed[dep.Crate] {
			missing = append(missing, dep)
		}
	}
	return missing, nil
}

// fnPattern matches a public function at the top of a file, by its name in
// the match's first group: `pub async fn create_jobs`, or `pub fn`.
var fnPattern = regexp.MustCompile(`(?m)^[ \t]*pub[ \t]+(?:async[ \t]+)?fn[ \t]+([A-Za-z_][A-Za-z0-9_]*)`)

// usePattern matches a re-export, its tree in the match's first group:
// `pub use jobs::create_jobs;`, `pub use jobs::{build as create_jobs};`.
var usePattern = regexp.MustCompile(`(?m)^[ \t]*pub[ \t]+use[ \t]+([^;]*);`)

// DeclaresFunc reports whether the Rust implementation crate at dir
// declares, at its root, a public function named name, which a job's or a
// worker's entrypoint calls (D65): its src/lib.rs declares one, or
// re-exports one by that name. A glob re-export (`pub use jobs::*;`) may
// export it, so it counts as declaring it, as tsrestgen.ExportsName counts
// `export * from`.
func DeclaresFunc(dir, name string) (bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, ImplementationLib))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read implementation crate %s: %w", dir, err)
	}
	text := string(data)
	for _, m := range fnPattern.FindAllStringSubmatch(text, -1) {
		if m[1] == name {
			return true, nil
		}
	}
	for _, m := range usePattern.FindAllStringSubmatch(text, -1) {
		for _, item := range strings.FieldsFunc(m[1], func(r rune) bool { return r == ',' || r == '{' || r == '}' }) {
			fields := strings.Fields(item)
			if len(fields) == 0 {
				continue
			}
			// `path::create_jobs`, `path::build as create_jobs`, or a glob.
			last := fields[len(fields)-1]
			if strings.HasSuffix(last, "*") || last == name || strings.HasSuffix(last, "::"+name) {
				return true, nil
			}
		}
	}
	return false, nil
}

// ImplementationExists reports whether dir holds a Rust crate: a
// Cargo.toml.
func ImplementationExists(dir string) (bool, error) {
	_, err := os.Stat(filepath.Join(dir, ImplementationManifest))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read implementation crate %s: %w", dir, err)
	}
	return true, nil
}
