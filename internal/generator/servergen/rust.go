package servergen

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The entrypoint of a Rust server (D57; docs/stack-model.md, sections 8.1
// and 8.6): a crate at `<output-root>/server/<stack>/<server>/` holding
// Cargo.toml and src/main.rs, a member of the output root's Cargo workspace
// (workspace.go), and a Dockerfile. main.rs does what the Go and
// TypeScript entrypoints do, on a tokio runtime: it loads each API's
// EnvConfig, opens one Postgres pool per database, builds one SDK client
// per API called with its credential source, opens one bucket per Bucket
// service on the provider its connection names, GCS or its emulator unless
// the environment names S3, Azure or a local directory (D54, #1088), calls
// each API's `create`
// with its Deps, builds each API's identity service over its authDb's pool,
// or on a connection of its own to its authDb's SQLite file (D116),
// and its service authenticator from its callers field, joins them with
// the handlers through `Implementations::new`, and serves every API's
// router beside /healthz and /readyz, under the site CORS of the APIs a
// site calls. It logs JSON lines through the HTTP runtime's logging, and
// exports its traces through the runtime's telemetry when the environment
// names an OTLP endpoint (D67).
//
// A Rust job's and a Rust worker's entrypoint (D65; sections 8.7 and 8.8)
// is a crate beside the servers', `<output-root>/server/<stack>/<job>/`, of
// the same files and a member of the same workspace. Its main.rs builds its
// one API's Deps as a server's does, from its EnvConfig, a pool per
// database, a client per API called and a bucket per Bucket service, and
// neither builds an identity
// service nor a router (D52, D53): a job's (job.rs.tmpl) calls the
// implementation's `create_jobs`, then the job's method once with a
// Shutdown that SIGTERM cancels, and exits 1 when it fails; a worker's
// (worker.rs.tmpl) calls `create_workers` and runs the HTTP runtime's claim
// loop over its queue, by the descriptor its database's Rust types carry.
// Over a database whose DB service lists sqlite first (D116), a job and a
// worker open the database's SQLite file in a pool's place, as a server
// does, and a worker's main.rs (worker_sqlite.rs.tmpl, and for a behavior
// worker behavior_worker_sqlite.rs.tmpl) runs the runtime's loop over the
// worker's drain, on connections of the worker's own to the file. A worker
// of a runtime part's queue (the notifier's, the dispatcher's, the run
// requests', a @searchable declaration's) runs it through the API crate's
// Wired on either dialect, in the claim loop (worker.rs.tmpl, #725): on the
// file the part's PartQueue claims on a connection of its own, with no
// slot and no next due time.
//
// A Rust app's entrypoint (D78) is a crate beside the servers' too,
// `<output-root>/server/<stack>/<app>/`. Its main.rs (app_main.rs.tmpl)
// builds its one API's Deps, identity service, service authenticator and
// Implementations as a server's does, and calls the app's program, the
// project's crate at the naming file's [implementation_paths] rust_app
// template, with the app's parts (rustrestgen's apps.rs). It mounts no routes of its own: the program
// serves every route, and the process ends when its `serve` returns.

// The files of a Rust entrypoint crate.
const (
	RustManifestFile = "Cargo.toml"
	RustMainFile     = "src/main.rs"
)

// The versions of the crates main.rs names beside the generated ones,
// which the generated API crates and the HTTP runtime pin, so the
// workspace's lockfile holds one of each: axum and tokio as the API
// crates take them, serde_json for the bodies of /healthz and /readyz, and
// tower, whose oneshot hands a request to the router of the API that
// takes it on a server that serves more than one.
const (
	rustAxumVersion      = "0.8.9"
	rustTokioVersion     = "1.52.2"
	rustSerdeJSONVersion = "1.0.149"
	rustTowerVersion     = "0.5"
)

// RustImplementation is where an API's Rust implementation crate lives
// (docs/stack-model.md, section 8.6).
type RustImplementation struct {
	// Dir is the crate's directory, at the naming file's
	// [implementation_paths] rust template.
	Dir string

	// Crate is its package name and Lib the name Rust source gives its
	// library: its Cargo.toml's, or the scaffold's when the scaffold
	// writes it (ReadRustImplementation).
	Crate string
	Lib   string

	// Manifest is its Cargo.toml, nil when the scaffold writes it, which
	// the plan of its mirror checks (D65; mirror.go).
	Manifest []byte
}

// RustAPIInput is one API a Rust server serves.
type RustAPIInput struct {
	// Output is the API's Rust crate, with its Deps.
	Output *rustrestgen.APIOutput

	// Routes is the API's server output, whose routes the build checks
	// against the other APIs' (checkRoutes).
	Routes *apigen.APIOutput

	// Config is the API's EnvConfig: its derived fields, its callers, CORS
	// and identity config fields. Nil when the API has none.
	Config *envgen.ConfigOutput

	// Dir is the API crate's directory, under the output root.
	Dir string

	// Implementation is where its implementation lives.
	Implementation RustImplementation

	// CORS is true when a site of the stack calls the API: its server then
	// answers CORS for the origins its CORS field lists (D55).
	CORS bool
}

// RustInput is what a Rust server's entrypoint is planned from.
type RustInput struct {
	// Stack is the stack's name; Server the server's name in the stack.
	Stack  string
	Server string

	// Dir is the crate's directory, ServerDir.
	Dir string

	// OutputRoot is the root of the Cargo workspace the crate joins.
	OutputRoot string

	// APIs are the APIs the server serves, sorted by service.
	APIs []RustAPIInput

	// Naming names the crate and the generated crates main.rs depends on.
	Naming naming.Naming

	// RepositoryRoot is the Dockerfile's build context: the repository
	// root, or the naming file's [paths] build_context. Every directory the
	// image reads must lie under it, or no Dockerfile is written.
	RepositoryRoot string

	// ImplementationRoot is the root the naming file's
	// [implementation_paths] rust template is relative to: the repository
	// root, the parent of the schemas root.
	ImplementationRoot string

	// Image is what the stack adds to the entrypoint's image, nil when it
	// adds nothing (D144).
	Image *ImageInput

	// SDKDirs are the directories of the Rust SDK of each API the served
	// APIs call, by service.
	SDKDirs map[string]string

	// DatabaseTypesDirs maps each database service name needed for
	// environment-wide search (#740) to its generated Rust types crate
	// directory.
	DatabaseTypesDirs map[string]string

	// EnvironmentSearch, when set, names the stack's search database and
	// source databases for environment-wide search (@stack({ search }), #740).
	EnvironmentSearch *EnvironmentSearchInput

	// Paths are the naming file's [paths]: the crate depends on the HTTP
	// runtime's checkout by path, and the image builds the checkouts every
	// generated crate depends on.
	Paths naming.LocalPaths

	// Job, when set, plans the entrypoint of a job of the one API in APIs
	// rather than a server's (D65): Server is then the job's deployable.
	Job *JobInput

	// Worker, when set, plans the entrypoint of a worker of the one API in
	// APIs (D65): Server is then the worker's deployable.
	Worker *WorkerInput

	// Deriver, when set, plans the entrypoint of a deriver of the one API
	// in APIs (D146): Server is then the deriver's deployable.
	Deriver *DeriverInput

	// App, when set, plans the entrypoint of an app of the one API in APIs
	// (D78): Server is then the app's deployable.
	App *AppInput

	// Embedded plans the wiring of every API of an environment's one
	// binary (D116; embedded.go): Server is then the binary's name, and
	// APIs the APIs of every server of the environment. The binary serves
	// each API under a path of its own, so PlanEmbedded checks the routes
	// of each server's APIs, and this plan checks none.
	Embedded bool
}

// RustServer is a planned Rust entrypoint, what the templates read: a
// server's, a job's when Job is set, or a worker's when Worker is.
type RustServer struct {
	Stack string
	Name  string

	// Kind is "server", "job", "worker", "deriver" or "app".
	Kind string

	// Job is what a job's entrypoint runs, nil for a server and a worker
	// (D65).
	Job *Job

	// Deriver is what a deriver's entrypoint runs, nil for every other
	// (D146).
	Deriver *RustDeriver

	// Worker is what a worker's entrypoint runs, nil for a server and a
	// job (D65).
	Worker *RustWorker

	// App is what an app's entrypoint runs, nil for every other (D78).
	App *RustApp

	// Package is the crate's name, and Binary the name of its one binary,
	// the server's: the local target runs it from the Cargo target
	// directory, and the image as /<Binary>.
	Package string
	Binary  string

	Naming naming.Naming

	// RustVersion is the toolchain pin: the edition's rust-version and the
	// Rust image the Dockerfile builds in.
	RustVersion string

	APIs      []*RustAPI
	Databases []*RustDatabase

	// Files are the databases on a SQLite file (D116), each the Deps.db of
	// an API whose DB service lists sqlite first: the entrypoint opens the
	// file its field names, in a pool's place.
	Files   []*RustDatabase
	Clients []*RustClient

	// Loopback is the server's loopback key, nil without one: a server
	// has one when it calls an API it serves itself whose operations have a
	// service clause (docs/stack-model.md, section 9.9).
	Loopback *Loopback

	// FormulasSubject is who the process settles the sources of formulas as
	// (#1314), the first API's whose database has a Formulas field that
	// gives its source: the entrypoint starts the evaluator, and the crate
	// depends on it and on the behaviors' adapter, which settles with it.
	// Empty for a process with no such database.
	FormulasSubject string

	// Buckets are the buckets main.rs opens once, for every API that lists
	// them (D54).
	Buckets []*RustBucket

	// MemoryStores are the memory stores main.rs opens once, for every API
	// that lists them, and closes when it stops (D75).
	MemoryStores []*RustMemoryStore

	// Dependencies are Cargo.toml's, the registry crates first, then the
	// HTTP runtime and the crates of the workspace, each in name order.
	Dependencies []CargoDependency

	// Features are Cargo.toml's features, in name order: for an entrypoint
	// that opens a bucket, the HTTP runtime's bucket providers beside GCS,
	// off by default, which a build for an environment that names another
	// provider turns on (#1088).
	Features []CargoDependency

	// Mirrors are the mirrors of the served APIs' implementations under
	// the output root, which the crate depends on in their place (D65;
	// mirror.go), and which the build writes beside it.
	Mirrors []*RustMirror

	// Docker is the Dockerfile's plan, nil when none is written, and
	// NoDocker says why.
	Docker   *RustDocker
	NoDocker string

	// EnvironmentSearch holds the stack-level environment search wiring when
	// the entrypoint serves or indexes environment-wide search (#740).
	EnvironmentSearch *RustEnvironmentSearch

	// DrainJitterMs is the max outputs.api.subscriptions.drainJitterMs across
	// served APIs (#927). Zero closes subscriptions immediately on shutdown.
	DrainJitterMs int
}

// FormulasCrate is the formula evaluator a Rust entrypoint settles formulas'
// sources with (#1314), an unpublished crate it depends on by path ([paths]
// formulas_rust).
const FormulasCrate = "superschematic-formulas"

// CargoDependency is a Cargo.toml dependency line: the crate's name and
// its table's inside, `version = ...` or `path = ...` with its features.
type CargoDependency struct {
	Name string
	Spec string
}

// RustWorker is the worker a Rust worker's entrypoint runs (D65): its
// @worker class, the method of the API's Workers that handles a message,
// the queue it claims from, a type of the database's Rust types, which the
// API crate re-exports as database_types, and QueueConst, the constant
// that holds its descriptor there; Database, the pool of the API's
// database the queue claims through; and its concurrency unless the
// environment sets one, and its grace.
type RustWorker struct {
	Name         string
	Method       string
	Queue        string
	QueueConst   string
	Database     *RustDatabase
	Concurrency  int
	GraceSeconds int

	// Message and Descriptor are the paths main.rs names the queue's
	// message type and its descriptor constant by, through the API crate.
	Message    string
	Descriptor string

	// Behavior is set for a @behaviorWorker (D103): main.rs runs each of
	// Queues, the table's behavior queues (deadlines, then changes, then
	// events), with the handler the API crate's behaviors module holds,
	// together. It builds no Deps and calls no create_workers unless the
	// table's behaviors emit events (D104), whose handler hands each to the
	// implementation's Workers method. Method, Message and Descriptor are
	// empty then. Nil for an ordinary worker.
	Behavior *apigen.BehaviorWorkerInfo
	Queues   []rustrestgen.BehaviorQueue

	// API is the alias main.rs uses the API crate under, which a behavior
	// worker's queues and handlers are named through.
	API string

	// Runtime is set for a worker of a queue a runtime part of the API's
	// database handles (#620, #622, #617): main.rs builds Deps and runs the
	// queue through the API crate's Wired (RunFunc), with no
	// create_workers, no queue of its own and no Message.
	Runtime string
	RunFunc string

	// TenantScoped reports whether the worker's queue carries a tenant_id
	// column (#923): the worker restores TenantContext and scopes handler
	// execution.
	TenantScoped bool
}

// QueueTenantScoped reports whether behavior queue q carries a tenant_id
// column (#923).
func (w *RustWorker) QueueTenantScoped(q rustrestgen.BehaviorQueue) bool {
	if w == nil {
		return false
	}
	if w.Behavior != nil {
		switch {
		case q.Events():
			return w.Behavior.EventTenantScoped
		case q.Changes():
			return w.Behavior.ChangeTenantScoped
		default:
			return w.Behavior.DeadlineTenantScoped
		}
	}
	return w.TenantScoped
}

// HasTenantBehaviorQueue reports whether any behavior queue run by w is
// tenant-scoped (#923).
func (w *RustWorker) HasTenantBehaviorQueue() bool {
	if w == nil || w.Behavior == nil {
		return false
	}
	for _, q := range w.Queues {
		if w.QueueTenantScoped(q) {
			return true
		}
	}
	return false
}

// Emits reports whether the behavior worker runs an event queue whose
// handler hands each event to the implementation's Workers (D104): its
// main.rs then builds the API's Deps and calls create_workers, as a
// worker's does.
func (w *RustWorker) Emits() bool {
	return w != nil && w.Behavior != nil && w.Behavior.Emits()
}

// bare reports whether the worker is a behavior worker that builds no
// Deps and calls no implementation (D103): one whose table's behaviors
// emit no events.
func (w *RustWorker) bare() bool {
	return w != nil && w.Behavior != nil && !w.Behavior.Emits()
}

// OnSQLite reports whether the worker's queue is of a database on a SQLite
// file (D116): its main.rs then runs the HTTP runtime's loop over the
// worker's drain, on connections of its own to the file, in the claim
// loop's place.
func (w *RustWorker) OnSQLite() bool {
	return w != nil && w.Database != nil && w.Database.SQLite
}

// DrainLet is main.rs's statement that builds a behavior worker on a
// SQLite file as a worker the runtime drains (D116), by the function the
// API crate's behaviors module holds, which takes the implementation's
// Workers when the table's behaviors emit events (D104).
func (w *RustWorker) DrainLet() string {
	var args []string
	if w.Emits() {
		args = append(args, "workers")
	}
	return rustLetCall("queues", w.API+"::behaviors::"+rustutil.ToSnakeCase(w.Name)+"_worker", "?", args...)
}

// QueueNames are the behavior worker's queues, as its log names them.
func (w *RustWorker) QueueNames() string {
	names := make([]string, len(w.Queues))
	for i, q := range w.Queues {
		names[i] = q.Queue
	}
	return strings.Join(names, ", ")
}

// QueueLet is main.rs's statement that opens a behavior queue on the pool
// of the API's database, the queue's handler completing its messages.
func (w *RustWorker) QueueLet(q rustrestgen.BehaviorQueue) string {
	return rustLetCall(w.QueueVar(q), w.API+"::behaviors::"+q.Func, "?", "&"+w.Database.Var)
}

// HandlerBlock is the async block of a behavior queue's handler, which
// calls the function the API crate's behaviors module holds, as rustfmt
// lays it out inside the handler's closure. An event queue's handler takes
// the implementation's Workers too (D104), a clone of the Arc main.rs
// holds them in.
func (w *RustWorker) HandlerBlock(q rustrestgen.BehaviorQueue) string {
	const indent = "        "
	args := "&pool, claimed"
	prefix := ""
	if q.Events() {
		args = "&pool, &*workers, claimed"
		prefix = indent + "let workers = Arc::clone(&workers);\n"
	}
	fn := w.API + "::behaviors::" + q.Handler
	call := fn + "(" + args + ").await"
	if line := indent + "async move { " + call + " }"; len(line) <= rustWidth {
		return prefix + line
	}
	if len(indent)+4+len(call) <= rustWidth {
		return prefix + indent + "async move {\n" + indent + "    " + call + "\n" + indent + "}"
	}
	inner := indent + "    "
	return prefix + indent + "async move {\n" + inner + fn + "(\n" + inner + "    " + args + ",\n" + inner + ")\n" + inner + ".await\n" + indent + "}"
}

// QueueVar is the variable main.rs holds a behavior queue in, named after
// what it holds: deadlines.
func (w *RustWorker) QueueVar(q rustrestgen.BehaviorQueue) string {
	return strings.TrimPrefix(q.Func, rustutil.ToSnakeCase(w.Name)+"_")
}

// HandlerVar is the variable main.rs holds a behavior queue's handler in:
// run_deadlines.
func (w *RustWorker) HandlerVar(q rustrestgen.BehaviorQueue) string {
	return "run_" + w.QueueVar(q)
}

// RustDeriver is the deriver a Rust deriver's entrypoint runs (D146): its
// @deriver class, the field of the API's Derivers that holds it, and the
// database whose repositories it pulls and settles through, as the
// principal Subject and Permissions name.
type RustDeriver struct {
	rustrestgen.DeriverInfo

	// Database is the database whose repositories the deriver pulls and
	// settles through, the pool or SQLite file Deps.db holds.
	Database *RustDatabase
}

// OnSQLite reports whether the deriver's tables live in a database on a
// SQLite file (D116, D146): its main.rs then opens the file and dispatches
// Derived operations through spawn_blocking over SqliteFile.
func (d *RustDeriver) OnSQLite() bool {
	return d != nil && d.Database != nil && d.Database.SQLite
}

// DerivedPermissions are the permissions a deriver of tables holds as a
// behavior caller: each Derived config's permission, which the core asks
// of a pull and a settle.
func (d *RustDeriver) DerivedPermissions() []string {
	var out []string
	for _, permission := range d.Permissions {
		if !slices.Contains(d.Schemas, permission) {
			out = append(out, permission)
		}
	}
	return out
}

// RustApp is the app a Rust app's entrypoint runs (D78): its @app class
// and the struct of its parts, from the API crate's apps.rs; its program,
// the crate Crate, whose library Rust source names Lib, at Dir from the
// repository root, which main.rs uses as Alias.
type RustApp struct {
	rustrestgen.AppInfo

	Crate string
	Lib   string
	Alias string
	Dir   string

	// APIField is the config field of the http edge from the app to its
	// API's own server (#1394), empty for an app that does not call it.
	APIField string
}

// EndpointLet is main.rs's statement that reads the endpoint of the app's
// own API, service, which the app calls over HTTP (#1394).
func (a *RustApp) EndpointLet(service string) string {
	return rustLet("endpoint", "stackconfig::load_service("+rustString(a.APIField)+")", "map_err(|err| format!(\"endpoint of "+service+": {err}\"))?")
}

// RustAPI is a served API in main.rs.
type RustAPI struct {
	Service string

	// Crate is the API crate's name and Alias the name main.rs uses it as;
	// ImplCrate, ImplAlias and ImplLib are its implementation's, and
	// ImplDir the implementation's directory from the repository root.
	Crate     string
	Alias     string
	ImplCrate string
	ImplLib   string
	ImplAlias string
	ImplDir   string

	// Config is the variable of its EnvConfig, empty when it has none, and
	// ConfigLoader the function of the API crate's config module that
	// loads it: load_env_config, or for a job or a worker of an API with a
	// callers field load_background_env_config, since a stack sets no
	// callers field for either (D65). Deps, Handlers, Implementations and
	// Router are the variables of the rest.
	Config          string
	ConfigLoader    string
	Deps            string
	Handlers        string
	Implementations string
	Router          string

	// Identity is the variable of its identity service when it
	// authenticates with the identity runtime over the user model (D50),
	// empty otherwise, and IdentityField the EnvConfig field its config
	// is. IdentityAuthenticator is the variable of its wrapped
	// IdentityAuthenticator when wired authenticators (grants, teams,
	// access log) and/or provider caller keys wrap it (#610, #614).
	Identity              string
	IdentityField         string
	IdentityAuthenticator string
	// IdentityVerifier reports that its identity service's email
	// confirmation routes (#815) send and check their code through the
	// notifier its Deps holds.
	IdentityVerifier bool
	// IdentityPushDevices reports that the API's database declares
	// @notifier("pushDevices") (#932), so session revocation revokes bound devices.
	IdentityPushDevices bool

	// ServiceAuthenticator is the variable of its service authenticator,
	// and Callers the EnvConfig field it verifies callers against, when an
	// operation has a service clause (D37).
	ServiceAuthenticator string
	Callers              string

	// CORS is the EnvConfig field of the origins a site of the stack calls
	// it from, when one does (D55); empty otherwise.
	CORS string

	// Webhooks is true when an operation is @hmacVerified: main.rs checks
	// the implementation's verifiers before build_router would panic.
	Webhooks bool

	// ManualRoutes is the variable of the handlers of its
	// @manualRouteRegistration operations, which the implementation's
	// create_manual_routes builds from Deps and
	// build_router_with_manual_routes mounts (D51); empty when it has none,
	// and for a job or a worker, which mounts no routes.
	ManualRoutes string

	// Imports is the variable of the API's importers (#820), which the API
	// crate's importers::importers builds of Deps and Handlers: a server's
	// Implementations::new takes them, and a worker of the @imports("work")
	// queue runs them. Empty for an API with none.
	Imports string

	// Providers is true when Deps holds the runtime providers the API's
	// config names (D159, D185), which the API crate's providers::from_config
	// reads from its config.
	Providers bool

	// CallerProviders is the variable a server keeps Deps' providers in
	// when a provider the API's config lists calls the app with its key
	// (#744, #614): the API's authenticator is then wrapped in the API
	// crate's providers::caller_authenticator, outermost.
	CallerProviders string
	// HandlersRest is whether Handlers has fields beside the
	// authenticator, which the wrapped handlers keep (..handlers).
	HandlersRest bool

	// Database is the pool Deps.db holds, nil without one.
	Database *RustDatabase

	// Behaviors is true when the API serves behavior operations (D103):
	// Implementations::new then takes Database's pool too, on which the
	// router's handlers run each through the behaviors' core.
	Behaviors bool

	// Tables is true when the API serves table operations (D106):
	// Implementations::new then takes Database's pool too, from whose
	// repositories the router's handlers serve each. FieldKeys is true
	// when those repositories seal and open Encrypted<T> fields (D85):
	// Implementations::new then takes the keyring of the database's key
	// secret too, which the API crate's tables::field_keys reads from its
	// config.
	Tables    bool
	FieldKeys bool

	// FieldKeysModule is the module of the API crate whose field_keys that
	// is: tables, unless something else alone needs the keyring.
	FieldKeysModule string

	// Graphs is true when the API serves a version graph's operations
	// (D138): Implementations::new then takes Database's pool too, over
	// which the router's handlers run each through the graph's facade.
	Graphs bool

	// RowFeatures is true when the API serves a table's references and
	// files (#723): Implementations::new then takes Database's pool too,
	// through whose repositories the router's handlers run each, and
	// AttachmentsBucket, the bucket main.rs opened that holds the files,
	// when its file operations sign URLs of one.
	RowFeatures       bool
	AttachmentsBucket *RustBucketUse

	// AccessGrants is true when the API lists the active grants (#735):
	// Implementations::new then takes Database's pool too, through whose
	// repositories the router's handler reads them.
	AccessGrants bool

	// Sharing is true when the API serves share links or invitations
	// (#1360): Implementations::new then takes Database's pool too, through
	// whose repositories the router's handlers run each.
	Sharing bool

	// Triage is true when the API serves the inbound path's triage (#746):
	// Implementations::new then takes a clone of Wired.inbound.
	Triage bool

	// Moderation is true when the API serves @moderationOperations (#931):
	// Implementations::new takes the service Wired.moderation builds.
	Moderation bool

	// Erasure is true when the API serves @erasureOperations (#926):
	// Implementations::new takes the service Wired.erasure builds.
	Erasure bool

	// Idempotency is true when the API has @idempotent operations (D140):
	// Implementations::new then takes Database's pool too, over which it
	// builds the store of their keys.
	Idempotency bool

	// Calls are Deps' clients.
	Calls []RustCall

	// Buckets are Deps' buckets (D54).
	Buckets []RustBucketUse

	// MemoryStores are Deps' memory stores (D75), and RateLimitStore the
	// one its @rateLimit routes count in, nil without one, whose router
	// options RouterOptions is the variable of.
	MemoryStores   []RustMemoryStoreUse
	RateLimitStore *RustMemoryStore
	RouterOptions  string

	// MCPConfirmationKey is the expression of its config that holds the key
	// its MCP endpoint signs confirmations with, which its router options
	// carry (D93, D116); empty for an API whose endpoint confirms no tool.
	// MCPConfirmationStore is the memory store it claims confirmation nonces
	// in across replicas (#668), nil for the in-process fallback.
	MCPConfirmationKey   string
	MCPConfirmationStore *RustMemoryStore

	// Wiring is how main.rs builds the runtime parts of the API's database
	// (#620, #622, #617, #610), nil for an API whose database has none.
	Wiring *RustWiring

	// MinClientVersions is the expression of its config that holds the
	// oldest version of each client it serves, which its router options
	// carry (D143); empty for an API whose config does not say
	// clientVersions.
	MinClientVersions string

	// Subscriptions is the variable name of the shared SubscriptionHub passed
	// via RouterOptions.subscriptions when this API has @subscribable GET
	// endpoints (#696).
	Subscriptions string

	// Multi-tenancy metadata (#923).
	HasTenancy                bool
	TenancyVar                string
	TenancyLookupVar          string
	TenancyMode               string
	FailClosedOnUnknownHost   bool
	TenancyIssuerClaim        string
	TenantTable               string
	TenantTableSQL            string
	TenantHostField           string
	TenantHostColumn          string
	TenantKeyField            string
	TenantKeyColumn           string
	TenantKeyIsUUID           bool
	DefaultTenantLookupFromDB bool
}

// RustCall is a client in an API's Deps.
type RustCall struct {
	Field  string
	Client *RustClient
}

// RustBucketUse is a bucket in an API's Deps.
type RustBucketUse struct {
	Field  string
	Bucket *RustBucket

	// ContentAddressed is true for a bucket Deps holds as the runtime's
	// bucket::ContentBucket, which puts at most MaxBytes (D142).
	ContentAddressed bool
	MaxBytes         int64
}

// Init is the Deps field's initializer, indented by indent, as rustfmt
// lays it out: the bucket main.rs opened, an Arc clone of it when shared,
// or, for a content bucket (D142), the ContentBucket over it.
func (b RustBucketUse) Init(indent string, shared bool) string {
	value := b.Bucket.Var
	if shared {
		value = "Arc::clone(&" + value + ")"
	}
	if !b.ContentAddressed {
		return indent + b.Field + ": " + value + ","
	}
	args := []string{value, strconv.FormatInt(b.MaxBytes, 10)}
	list := strings.Join(args, ", ")
	if line := indent + b.Field + ": ContentBucket::new(" + list + "),"; len(list) <= rustCallWidth && len(line) <= rustWidth {
		return line
	}
	return indent + b.Field + ": ContentBucket::new(\n" + indent + "    " + strings.Join(args, ",\n"+indent+"    ") + ",\n" + indent + "),"
}

// RustBucket is a bucket main.rs opens once, for every API that lists it,
// through the HTTP runtime's bucket::open, on the provider its connection
// names: GCS or the emulator it names through the gcs feature (D54), or S3,
// Azure or a local directory through the bucket-s3, bucket-azure and
// bucket-local features, which Cargo.toml forwards (#1088).
type RustBucket struct {
	Service string
	Var     string

	// Field is the derived config field the connection is read from, and
	// From the expression that reads it from the first API's config.
	Field string
	From  string
}

// RustMemoryStoreUse is a memory store in an API's Deps.
type RustMemoryStoreUse struct {
	Field string
	Store *RustMemoryStore
}

// RustMemoryStore is a memory store main.rs opens once, for every API that
// lists it, on Redis through the HTTP runtime's memorystore-redis feature,
// or disabled when its field is unset or its connection refused (D75).
type RustMemoryStore struct {
	Service string
	Var     string

	// Field is the derived config field the connection is read from, and
	// From the expression of its value in the first API's config, an
	// Option<MemoryStore>.
	Field string
	From  string
}

// OpenLet is main.rs's statement that opens the store, as rustfmt lays
// it out.
func (m *RustMemoryStore) OpenLet() string {
	const indent = "    "
	fn := "memorystore::redis::open_or_disabled"
	args := []string{rustString(m.Service), rustString(m.Field), m.From + ".as_ref()"}
	list := strings.Join(args, ", ")
	if len(list) <= rustCallWidth {
		if line := indent + "let " + m.Var + " = " + fn + "(" + list + ").await;"; len(line) <= rustWidth {
			return line
		}
		if line := indent + indent + fn + "(" + list + ").await;"; len(line) <= rustWidth {
			return indent + "let " + m.Var + " =\n" + line
		}
	}
	return indent + "let " + m.Var + " = " + fn + "(\n" + indent + indent + strings.Join(args, ",\n"+indent+indent) + ",\n" + indent + ")\n" + indent + ".await;"
}

// RouterOptionsLet is main.rs's statement that builds the router options
// of an API with a rateLimitStore, a registry whose limiters count in the
// store (D75), and of one whose MCP endpoint confirms a tool, the key it
// signs its confirmations with (D93, D116), and of one whose config says
// clientVersions, the minimums its config read (D143), and of one that serves
// webhook endpoints, the service their routes run through (#821).
func (a *RustAPI) RouterOptionsLet() string {
	const indent = "    "
	var fields []string
	if a.RateLimitStore != nil {
		limits := "RateLimits::with_store(" + rustString(a.Service) + ", Arc::clone(&" + a.RateLimitStore.Var + "))"
		field := indent + indent + "rate_limits: " + limits + ","
		if len(field) > rustWidth {
			field = indent + indent + "rate_limits: RateLimits::with_store(\n" + indent + indent + indent + rustString(a.Service) + ",\n" + indent + indent + indent + "Arc::clone(&" + a.RateLimitStore.Var + "),\n" + indent + indent + "),"
		}
		fields = append(fields, field)
	}
	if a.MCPConfirmationKey != "" || a.WiresMcp() {
		fields = append(fields, a.McpOptions(indent+indent))
	}
	if a.MinClientVersions != "" {
		fields = append(fields, indent+indent+"min_client_versions: "+a.MinClientVersions+".clone(),")
	}
	if a.WiresRouteGate() {
		field := indent + indent + "route_gate: Some(" + a.Wiring.Wired + ".agents.route_gate()),"
		if len(field) > rustWidth {
			field = indent + indent + "route_gate: Some(\n" + indent + indent + indent + a.Wiring.Wired + ".agents.route_gate(),\n" + indent + indent + "),"
		}
		fields = append(fields, field)
	}
	if a.Wiring != nil && a.Wiring.WebhookEndpoints {
		// What the @webhookEndpointOperations routes run through (#821).
		field := indent + indent + "webhook_endpoints: Some(" + a.Wiring.Wired + ".webhook_endpoints()),"
		if len(field) > rustWidth {
			field = indent + indent + "webhook_endpoints: Some(\n" + indent + indent + indent + a.Wiring.Wired + ".webhook_endpoints(),\n" + indent + indent + "),"
		}
		fields = append(fields, field)
	}
	if a.Subscriptions != "" {
		fields = append(fields, indent+indent+"subscriptions: "+a.Subscriptions+".clone(),")
	}
	return indent + "let " + a.RouterOptions + " = " + a.Alias + "::RouterOptions {\n" + strings.Join(fields, "\n") + "\n" + indent + indent + ".." + a.Alias + "::RouterOptions::default()\n" + indent + "};"
}

// RouterOptionsExpr is the router options main.rs builds the API's router
// with: its own, or the defaults.
func (a *RustAPI) RouterOptionsExpr() string {
	if a.RouterOptions != "" {
		return a.RouterOptions
	}
	return a.Alias + "::RouterOptions::default()"
}

// RustDatabase is a database the server opens one pool to, for every API
// on it.
type RustDatabase struct {
	Service string
	Var     string

	// Field is the derived config field the connection is read from, and
	// From the expression that reads it from the first API's config.
	// LoadFromEnv is true when the entrypoint reads Field directly via
	// stackconfig::load_database(Field) rather than from an API's EnvConfig
	// (#740).
	Field       string
	From        string
	LoadFromEnv bool

	// SQLite is a database on a SQLite file (D116), which the entrypoint
	// opens in a pool's place.
	SQLite bool

	// Store is the variable of the identity store over the pool when an
	// API on the database authenticates with the identity runtime (D50),
	// empty otherwise; StoreAPI is the alias of the API crate whose
	// identity::store builds it, the first such API's. The store reads the
	// database's descriptor, which every API over it holds alike.
	Store    string
	StoreAPI string

	// SubscriptionsHub and SubscriptionsListener hold the shared
	// SubscriptionHub and its Postgres LISTEN / SQLite commit bridge when an
	// API on this database has @subscribable GET operations (#696).
	SubscriptionsHub      string
	SubscriptionsListener string

	// SubscriptionsStore is the memory store SubscriptionsHub shares its
	// notices through with the server's other replicas (#696): the
	// rateLimitStore of the first API on the hub that lists a memory
	// store, else its first listed store; nil when none lists one.
	// SubscriptionsBridge is the variable of the bridge.
	SubscriptionsStore  *RustMemoryStore
	SubscriptionsBridge string
}

// SubscriptionsBridgeLet is main.rs's statement that attaches the
// database's subscription hub to its memory store's subscription-changes
// channel of the database (#696), as rustfmt lays it out.
func (d *RustDatabase) SubscriptionsBridgeLet() string {
	const indent = "    "
	fn := "attach_memory_store_subscriptions"
	args := []string{"Arc::clone(&" + d.SubscriptionsStore.Var + ")", "subscription_changes_ref(" + rustString(d.Service) + ")?", d.SubscriptionsHub + ".clone()"}
	if list := strings.Join(args, ", "); len(list) <= rustCallWidth {
		if line := indent + "let " + d.SubscriptionsBridge + " = " + fn + "(" + list + ").await;"; len(line) <= rustWidth {
			return line
		}
	}
	return indent + "let " + d.SubscriptionsBridge + " = " + fn + "(\n" + indent + indent + strings.Join(args, ",\n"+indent+indent) + ",\n" + indent + ")\n" + indent + ".await;"
}

// SubscriptionBridges are the databases and files whose subscription hub
// shares its notices with the server's other replicas through a memory
// store (#696).
func (s *RustServer) SubscriptionBridges() []*RustDatabase {
	var out []*RustDatabase
	for _, d := range append(slices.Clone(s.Databases), s.Files...) {
		if d.SubscriptionsStore != nil {
			out = append(out, d)
		}
	}
	return out
}

// RustClient is an SDK client of an API called, built once for every API
// that calls it, by the function Constructor names.
type RustClient struct {
	Service     string
	Var         string
	Constructor string

	// Crate is the SDK crate's name, Alias the name main.rs uses it as and
	// Client its struct.
	Crate  string
	Alias  string
	Client string

	// From is the expression that reads the callee's endpoint from the
	// first calling API's config.
	From string

	// Loopback is the variable of the server's loopback key when the
	// callee is an API the server serves itself whose operations have a
	// service clause: the client then sends the server's loopback
	// credential when its endpoint carries none. Empty otherwise.
	Loopback string
}

// RustDocker is a Rust server's Dockerfile plan. Paths are relative to the
// build context, slash-separated.
type RustDocker struct {
	// Dockerfile is the Dockerfile's path, Context the crate's directory
	// and Workspace the output root, the Cargo workspace's root.
	Dockerfile string
	Context    string
	Workspace  string

	// Include are the paths the build context holds: the workspace's root
	// and lockfile, and every crate a member of the workspace reaches by
	// path, which Cargo reads to check the lockfile, whichever stack's
	// server the member is: the generated crates and the implementations'
	// mirrors under the output root, and the runtimes' checkouts.
	Include []string

	// Image is what the stack adds to the image, nil when it adds
	// nothing (D144).
	Image *Image

	// TopcoatAssets is true for a Rust app whose crate depends on topcoat
	// directly or through a path dependency (#654): Dockerfile.rs.tmpl then
	// installs topcoat-cli at TopcoatCLIVersion, runs `topcoat asset bundle`
	// against the built release binary, and copies the resulting /assets
	// directory beside /<Binary> so AssetBundle::load finds it at runtime.
	TopcoatAssets     bool
	TopcoatCLIVersion string
}

// rustBinaryName is the shape of a binary's name cargo builds, which the
// local target holds a Rust server's crate to too.
var rustBinaryName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// rustReserved are the names main.rs declares or uses beside the served
// APIs' own: an API, database or client never takes one. The crates main.rs
// names by their own names are among them.
var rustReserved = []string{
	"axum", "cors", "logging", "postgres", "stackconfig", "tracing", "serde_json", "tokio", "tower", "std",
	"superschematic_http_runtime", "main", "run", "serve", "configure", "connect", "listen_port",
	"healthz", "readyz", "dispatch", "port", "app", "readiness", "dependencies", "signals", "draining",
	"api", "apis", "request", "router", "endpoint", "credential", "service_credential", "err",
	"jobs", "workers", "worker", "queue", "shutdown", "started", "definition", "concurrency", "options",
	"handle", "message", "bucket", "gcs", "open_bucket", "field", "service", "connection",
	"memorystore", "open_or_disabled",
	"token", "headers",
	// A deriver's (D146).
	"derive", "derivers", "deriver", "answer", "derived", "item", "schema", "schemas", "principal",
	"unread", "derivation_answer",
	// An app's (D78).
	"parts", "served", "addr",
	// A worker's on a SQLite file (D116).
	"queues", "connections", "wake", "sqlite", "open_file", "block_on",
}

// rustNames hands out snake_case identifiers no other declaration of
// main.rs takes, beside extra.
func rustNames(extra ...string) *codegen.NameAllocator {
	return codegen.NewNameAllocator("_", rustutil.IsRustKeyword, append(slices.Clone(rustReserved), extra...)...)
}

// rustStem is a service's name as the stem of a Rust variable: shop-orders
// is shop_orders.
func rustStem(service string) string {
	return rustutil.Identifier(service, "service")
}

// crateIdent is a crate's name as Rust source spells it.
func crateIdent(crate string) string {
	return strings.ReplaceAll(crate, "-", "_")
}

// PlanRust plans the entrypoint of one Rust server. It refuses a server
// whose APIs register one method and path between them, and an API whose
// config holds no field for a database, a callee, a bucket or a clause its
// entrypoint needs. With in.Job it plans a job's entrypoint instead, and
// with in.Worker a worker's (D65): one API, whose Deps it builds as a
// server does, and no routes, identity service or service authenticator.
func PlanRust(in RustInput) (*RustServer, error) {
	n := in.Naming.OrDefault()
	s := &RustServer{
		Stack:       in.Stack,
		Name:        in.Server,
		Kind:        "server",
		Package:     n.RustServerCrate(in.Stack, in.Server),
		Binary:      in.Server,
		Naming:      n,
		RustVersion: RustVersion,
	}
	switch {
	case in.Job != nil:
		if len(in.APIs) != 1 {
			return nil, fmt.Errorf("stack %s: job %s runs a job of %d APIs; a job belongs to one", in.Stack, in.Server, len(in.APIs))
		}
		o := in.APIs[0].Output
		i := slices.IndexFunc(o.Jobs, func(j rustrestgen.JobInfo) bool { return j.Name == in.Job.Name })
		if i < 0 {
			return nil, fmt.Errorf("stack %s: job %s runs %s of %s, which declares no such job", in.Stack, in.Server, in.Job.Name, o.SchemaName)
		}
		s.Kind = "job"
		s.Job = &Job{Name: o.Jobs[i].Name, Method: o.Jobs[i].Method}
		s.Package = n.RustJobCrate(in.Stack, in.Server)
	case in.Worker != nil:
		if len(in.APIs) != 1 {
			return nil, fmt.Errorf("stack %s: worker %s runs a worker of %d APIs; a worker belongs to one", in.Stack, in.Server, len(in.APIs))
		}
		o := in.APIs[0].Output
		named := func(w rustrestgen.WorkerInfo) bool { return w.Name == in.Worker.Name }
		var w rustrestgen.WorkerInfo
		if i := slices.IndexFunc(o.Workers, named); i >= 0 {
			w = o.Workers[i]
		} else if i := slices.IndexFunc(o.RuntimeWorkers, named); i >= 0 {
			// A queue of a runtime part runs through it (#620, #622).
			w = o.RuntimeWorkers[i]
		} else if i := slices.IndexFunc(o.BehaviorWorkers, named); i >= 0 {
			// A behavior worker runs its table's behavior queues (D103).
			w = o.BehaviorWorkers[i]
		} else {
			return nil, fmt.Errorf("stack %s: worker %s runs %s of %s, which declares no such worker", in.Stack, in.Server, in.Worker.Name, o.SchemaName)
		}
		if o.Deps == nil || o.Deps.Database == "" {
			return nil, fmt.Errorf("stack %s: worker %s of %s claims queue %s, and %s connects to no database", in.Stack, in.Server, o.SchemaName, w.Queue, o.SchemaName)
		}
		if o.Deps.DatabaseTypesCrate == "" {
			return nil, fmt.Errorf("stack %s: worker %s of %s claims queue %s of %s, whose Rust types the API crate does not re-export as %s", in.Stack, in.Server, o.SchemaName, w.Queue, o.Deps.Database, rustrestgen.DatabaseTypesModule)
		}
		grace := in.Worker.GraceSeconds
		if grace <= 0 {
			grace = ir.DefaultWorkerGraceSeconds
		}
		s.Kind = "worker"
		tenantScoped := false
		if w.Behavior != nil {
			tenantScoped = w.Behavior.DeadlineTenantScoped || w.Behavior.ChangeTenantScoped || w.Behavior.EventTenantScoped
		} else if in.APIs[0].Routes != nil {
			if idx := slices.IndexFunc(in.APIs[0].Routes.Workers, func(aw apigen.WorkerInfo) bool { return aw.Name == w.Name }); idx >= 0 {
				tenantScoped = in.APIs[0].Routes.Workers[idx].TenantScoped
			}
		}
		s.Worker = &RustWorker{
			Name:         w.Name,
			Method:       w.Method,
			Queue:        w.Queue,
			QueueConst:   w.QueueConst,
			Concurrency:  max(w.Concurrency, 1),
			GraceSeconds: grace,
			Behavior:     w.Behavior,
			Queues:       w.BehaviorQueues,
			Runtime:      w.Runtime,
			TenantScoped: tenantScoped,
		}
		if w.Runtime != "" && w.Runtime != rustrestgen.RuntimeImports {
			s.Worker.RunFunc = w.RunFunc()
		}
		s.Package = n.RustWorkerCrate(in.Stack, in.Server)
	case in.Deriver != nil:
		if len(in.APIs) != 1 {
			return nil, fmt.Errorf("stack %s: deriver %s runs a deriver of %d APIs; a deriver belongs to one", in.Stack, in.Server, len(in.APIs))
		}
		o := in.APIs[0].Output
		d := o.Deriver(in.Deriver.Name)
		if d == nil {
			return nil, fmt.Errorf("stack %s: deriver %s runs %s of %s, which declares no such deriver (D146)", in.Stack, in.Server, in.Deriver.Name, o.SchemaName)
		}
		s.Kind = "deriver"
		s.Deriver = &RustDeriver{DeriverInfo: *d}
		s.Package = n.RustDeriverCrate(in.Stack, in.Server)
	case in.App != nil:
		if len(in.APIs) != 1 {
			return nil, fmt.Errorf("stack %s: app %s runs an app of %d APIs; an app belongs to one", in.Stack, in.Server, len(in.APIs))
		}
		o := in.APIs[0].Output
		info := o.App(in.App.Name)
		if info == nil || !o.HasApps() {
			return nil, fmt.Errorf("stack %s: app %s runs %s of %s, which declares no such app", in.Stack, in.Server, in.App.Name, o.SchemaName)
		}
		s.Kind = "app"
		s.App = &RustApp{AppInfo: *info, Crate: in.App.Implementation.Crate, Lib: in.App.Implementation.Lib, APIField: ownAPIField(info.CallsAPI, o.SchemaName, in.Naming)}
		if in.ImplementationRoot != "" {
			if rel, err := filepath.Rel(in.ImplementationRoot, in.App.Implementation.Dir); err == nil {
				s.App.Dir = filepath.ToSlash(rel)
			}
		}
		s.Package = n.RustAppCrate(in.Stack, in.Server)
	case len(in.APIs) == 0:
		return nil, fmt.Errorf("stack %s: server %s serves no API", in.Stack, in.Server)
	case in.Embedded:
		// PlanEmbedded checked each server's routes.
	default:
		routes := Input{Stack: in.Stack, Server: in.Server}
		for _, a := range in.APIs {
			routes.APIs = append(routes.APIs, APIInput{Output: a.Routes})
		}
		if err := checkRoutes(routes); err != nil {
			return nil, err
		}
	}
	if !rustBinaryName.MatchString(in.Server) {
		return nil, fmt.Errorf("stack %s: %s %s is a Rust %s, whose binary is its name, and cargo names a binary with letters, digits, '-' and '_' alone; rename the %s", in.Stack, s.Kind, in.Server, s.Kind, s.Kind)
	}
	// A job or a worker serves no request: it answers no CORS, establishes
	// no end user, and verifies no caller (D52, D53).
	background := s.Background()
	taken := rustNames()
	databases := map[string]*RustDatabase{}
	clients := map[string]*RustClient{}
	buckets := map[string]*RustBucket{}
	if s.App != nil {
		// The app's program, as main.rs names it.
		s.App.Alias = taken.Take(rustStem(in.Server) + "_app")
	}
	stores := map[string]*RustMemoryStore{}
	// A behavior worker opens the API's database alone: it builds no Deps,
	// so it opens no client, bucket or memory store (D103), unless
	// its table's behaviors emit events, whose handler hands each to the
	// implementation's Workers, which its Deps build (D104).
	behaviorWorker := s.Worker != nil && s.Worker.Behavior != nil
	bare := s.Worker.bare()
	for _, a := range in.APIs {
		o := a.Output
		stem := rustStem(o.SchemaName)
		api := &RustAPI{
			Service:         o.SchemaName,
			Crate:           o.CrateName,
			Alias:           taken.Take(stem + "_api"),
			ImplCrate:       a.Implementation.Crate,
			ImplLib:         a.Implementation.Lib,
			ImplAlias:       taken.Take(stem + "_impl"),
			Deps:            taken.Take(stem + "_deps"),
			Handlers:        taken.Take(stem + "_handlers"),
			Implementations: taken.Take(stem + "_implementations"),
			Router:          taken.Take(stem + "_router"),
			Webhooks:        len(o.WebhookProviders) > 0 && !background,
			ConfigLoader:    "load_env_config",
		}
		// An app mounts no routes of the API's: its program serves them.
		if len(o.ManualEndpoints) > 0 && !background && s.App == nil {
			api.ManualRoutes = taken.Take(stem + "_manual_routes")
		}
		if in.ImplementationRoot != "" {
			if rel, err := filepath.Rel(in.ImplementationRoot, a.Implementation.Dir); err == nil {
				api.ImplDir = filepath.ToSlash(rel)
			}
		}
		derived := map[string]string{}
		if a.Config != nil && o.HasEnvConfig {
			api.Config = taken.Take(stem + "_config")
			api.Providers = o.Providers != nil
			if api.Providers && o.Providers.CallerKeys && (o.ChecksEndUsers() || o.Identity != nil) && !background {
				api.CallerProviders = taken.Take(stem + "_caller_providers")
				api.HandlersRest = len(o.HandlersFields()) > 1
			}
			for _, f := range a.Config.Derived {
				derived[string(f.Kind)+" "+f.Service] = f.Key
			}
			switch {
			case background && a.Config.CallersField != "":
				api.ConfigLoader = "load_background_env_config"
			case a.Config.CallersField != "":
				api.Callers = envgen.RustFieldName(a.Config.CallersField)
			}
			if a.CORS && a.Config.CORSField != "" && !background {
				api.CORS = envgen.RustFieldName(a.Config.CORSField)
			}
			if a.Config.IdentityField != "" && !background {
				api.IdentityField = envgen.RustFieldName(a.Config.IdentityField)
			}
		}
		if o.HasServiceCallers && !background {
			if api.Callers == "" {
				return nil, fmt.Errorf("stack %s: server %s serves %s, whose operations have a service clause, and whose config has no callers field", in.Stack, in.Server, o.SchemaName)
			}
			api.ServiceAuthenticator = taken.Take(stem + "_service_authenticator")
		}
		if a.CORS && api.CORS == "" && !background {
			return nil, fmt.Errorf("stack %s: server %s serves %s, which a site calls, and whose config has no CORS field", in.Stack, in.Server, o.SchemaName)
		}
		if o.Deps == nil {
			return nil, fmt.Errorf("stack %s: server %s serves %s, whose crate has no Deps", in.Stack, in.Server, o.SchemaName)
		}
		if db := o.Deps.Database; db != "" {
			d := databases[db]
			if d == nil {
				key, ok := derived[string(ir.EdgeSQL)+" "+db]
				if !ok || api.Config == "" {
					return nil, fmt.Errorf("stack %s: %s %s serves %s, whose config has no field for its database %s", in.Stack, s.Kind, in.Server, o.SchemaName, db)
				}
				d = &RustDatabase{
					Service: db,
					Var:     taken.Take(rustStem(db) + "_pool"),
					Field:   key,
					From:    api.Config + "." + envgen.RustFieldName(key),
				}
				databases[db] = d
				switch {
				case o.Deps.SQLite:
					d.SQLite = true
					s.Files = append(s.Files, d)
				default:
					s.Databases = append(s.Databases, d)
				}
			}
			api.Database = d
			if source := o.Deps.FormulaSource; source != "" && s.FormulasSubject == "" {
				if in.Paths.FormulasRust == "" || in.Paths.RulesAdapterRust == "" {
					return nil, fmt.Errorf("stack %s: %s %s of %s opens %s, whose %s gives its formula's source (#1314), which the %s settles through superschematic-rules-adapter and superschematic-formulas, and the naming file's [paths] rules_adapter_rust or formulas_rust is unset", in.Stack, s.Kind, in.Server, o.SchemaName, db, source, s.Kind)
				}
				s.FormulasSubject = ir.BehaviorWorkerSubject(o.SchemaName, formulasBehavior)
			}
		}
		if o.HasBehaviorOperations() {
			if api.Database == nil || api.Database.Service != o.BehaviorDatabase() {
				return nil, fmt.Errorf("stack %s: %s %s serves %s, whose behavior operations run on %s (D103), and opens no pool on it", in.Stack, s.Kind, in.Server, o.SchemaName, o.BehaviorDatabase())
			}
			api.Behaviors = true
		}
		if o.HasTableOperations() {
			if api.Database == nil || api.Database.Service != o.TableDatabase() {
				return nil, fmt.Errorf("stack %s: %s %s serves %s, whose table operations are served from %s (D106), and opens no pool on it", in.Stack, s.Kind, in.Server, o.SchemaName, o.TableDatabase())
			}
			api.Tables = true
			api.FieldKeys = o.TableFieldKeys()
		}
		if o.HasImporters() && (!background || (s.Worker != nil && s.Worker.Runtime == rustrestgen.RuntimeImports)) {
			api.Imports = taken.Take(stem + "_imports")
		}
		if o.HasGraphOperations() {
			if api.Database == nil || api.Database.Service != o.GraphDatabase() {
				return nil, fmt.Errorf("stack %s: %s %s serves %s, whose graph operations run on %s (D138), and opens no pool on it", in.Stack, s.Kind, in.Server, o.SchemaName, o.GraphDatabase())
			}
			api.Graphs = true
		}
		if o.HasRowFeatureOperations() && !background {
			if api.Database == nil || api.Database.Service != o.RowFeatureDatabase() {
				return nil, fmt.Errorf("stack %s: %s %s serves %s, whose row feature operations run on %s (#723), and opens no pool on it", in.Stack, s.Kind, in.Server, o.SchemaName, o.RowFeatureDatabase())
			}
			api.RowFeatures = true
			api.FieldKeys = api.FieldKeys || o.RowFeatureFieldKeys()
		}
		if o.HasAccessGrantOperations() && !background {
			if api.Database == nil || api.Database.Service != o.AccessGrantsDatabase() {
				return nil, fmt.Errorf("stack %s: %s %s serves %s, whose active grants are read from %s (#735), and opens no pool on it", in.Stack, s.Kind, in.Server, o.SchemaName, o.AccessGrantsDatabase())
			}
			api.AccessGrants = true
		}
		if o.HasShareOperations() && !background {
			if api.Database == nil || api.Database.Service != o.ShareDatabase() {
				return nil, fmt.Errorf("stack %s: %s %s serves %s, whose links and invitations share rows of %s (#1360), and opens no pool on it", in.Stack, s.Kind, in.Server, o.SchemaName, o.ShareDatabase())
			}
			api.Sharing = true
			api.FieldKeys = api.FieldKeys || o.ShareFieldKeys()
		}
		api.FieldKeysModule = o.FieldKeysModule()
		if o.HasTriageOperations() && !background {
			if o.Wiring() == nil || !o.Wiring().Inbound {
				return nil, fmt.Errorf("stack %s: %s %s serves %s, whose triage operations run through Wired.inbound (#746), and wires no inbound path for %s", in.Stack, s.Kind, in.Server, o.SchemaName, o.TriageDatabase())
			}
			api.Triage = true
		}
		if o.HasModerationOperations() && !background {
			if !o.HasModerationService() || api.Database == nil {
				return nil, fmt.Errorf("stack %s: server %s serves %s, whose moderation operations (#931) run on %s, and opens no connection to it", in.Stack, in.Server, o.SchemaName, o.ModerationDatabase())
			}
			api.Moderation = true
		}
		if o.HasErasureOperations() && !background {
			if !o.HasErasureService() || api.Database == nil {
				return nil, fmt.Errorf("stack %s: server %s serves %s, whose erasure operations (#926) run on %s, a Postgres database, and opens no connection to it", in.Stack, in.Server, o.SchemaName, o.ErasureDatabase())
			}
			api.Erasure = true
		}
		if o.HasIdempotent() && !background {
			if api.Database == nil {
				return nil, fmt.Errorf("stack %s: server %s serves %s, whose @idempotent operations keep their keys in its database (D140), and opens no pool on it", in.Stack, in.Server, o.SchemaName)
			}
			api.Idempotency = true
		}
		if o.HasTenancy || (a.Routes != nil && a.Routes.HasTenancy) {
			api.HasTenancy = true
			api.TenancyMode = o.TenancyMode
			api.FailClosedOnUnknownHost = o.FailClosedOnUnknownHost
			api.TenancyIssuerClaim = o.TenancyIssuerClaim
			if a.Routes != nil {
				if api.TenancyMode == "" {
					api.TenancyMode = a.Routes.TenancyMode
				}
				if !o.HasTenancy {
					api.FailClosedOnUnknownHost = a.Routes.FailClosedOnUnknownHost
				}
				if api.TenancyIssuerClaim == "" {
					api.TenancyIssuerClaim = a.Routes.TenancyIssuerClaim
				}
				api.TenantTable = a.Routes.TenantTable
				api.TenantTableSQL = a.Routes.TenantTableSQL
				api.TenantHostField = a.Routes.TenantHostField
				api.TenantHostColumn = a.Routes.TenantHostColumn
				api.TenantKeyField = a.Routes.TenantKeyField
				api.TenantKeyColumn = a.Routes.TenantKeyColumn
				api.TenantKeyIsUUID = a.Routes.TenantKeyIsUUID
			}
			if api.TenancyMode == "" {
				api.TenancyMode = ir.TenancyResolveHost
			}
			if api.TenantTable != "" && api.TenantTableSQL == "" {
				api.TenantTableSQL = codegen.ToSnakeCase(api.TenantTable)
			}
			if api.TenantKeyColumn == "" {
				api.TenantKeyColumn = "id"
			}
			if !background && s.App == nil {
				api.TenancyVar = taken.Take(stem + "_tenancy")
			}
		}
		if o.Identity != nil && !background {
			d := api.Database
			if d == nil || d.Service != o.Identity.AuthDB {
				return nil, fmt.Errorf("stack %s: server %s serves %s, which authenticates with the identity runtime over %s, its authDb, and opens no pool on it to build its identity store over", in.Stack, in.Server, o.SchemaName, o.Identity.AuthDB)
			}
			if api.IdentityField == "" {
				return nil, fmt.Errorf("stack %s: server %s serves %s, which authenticates with the identity runtime, and whose config has no identity config field", in.Stack, in.Server, o.SchemaName)
			}
			if d.Store == "" {
				d.Store = taken.Take(rustStem(d.Service) + "_identity_store")
				d.StoreAPI = api.Alias
			}
			api.Identity = taken.Take(stem + "_identity")
			api.IdentityVerifier = o.Identity.EmailConfirmation != "" && o.Deps.Wiring.Notifier()
			api.IdentityPushDevices = o.Deps.Wiring.Notifier() && o.Deps.Wiring.PushDevices
		}
		if api.HasTenancy && !background && s.App == nil && api.Identity == "" && api.Database != nil && api.TenantTableSQL != "" {
			switch api.TenancyMode {
			case "", ir.TenancyResolveHost:
				if api.TenantHostColumn != "" {
					api.DefaultTenantLookupFromDB = true
				}
			case ir.TenancyResolvePathPrefix:
				if api.TenantKeyColumn != "" {
					api.DefaultTenantLookupFromDB = true
				}
			}
			if api.DefaultTenantLookupFromDB {
				api.TenancyLookupVar = taken.Take(stem + "_tenant_lookup")
			}
		}
		site := handleSite{Stack: in.Stack, Kind: s.Kind, Server: in.Server, Schema: o.SchemaName, Derived: derived, Config: api.Config != ""}
		for _, call := range o.Deps.Calls {
			if bare {
				break
			}
			c, err := shareHandle(clients, &s.Clients, call.Service, func() (*RustClient, error) {
				key, err := site.key(ir.EdgeHTTP, call.Service)
				if err != nil {
					return nil, err
				}
				callee := rustStem(call.Service)
				return &RustClient{
					Service:     call.Service,
					Var:         taken.Take(callee + "_client"),
					Constructor: taken.Take("new_" + callee + "_client"),
					Crate:       call.Crate,
					Alias:       taken.Take(callee + "_sdk"),
					Client:      call.Client,
					From:        api.Config + "." + envgen.RustFieldName(key),
				}, nil
			})
			if err != nil {
				return nil, err
			}
			api.Calls = append(api.Calls, RustCall{Field: call.Field, Client: c})
		}
		for _, b := range o.Deps.Buckets {
			if bare {
				break
			}
			h, err := shareHandle(buckets, &s.Buckets, b.Service, func() (*RustBucket, error) {
				key, err := site.key(ir.EdgeBucket, b.Service)
				if err != nil {
					return nil, err
				}
				return &RustBucket{
					Service: b.Service,
					Var:     taken.Take(rustStem(b.Service) + "_bucket"),
					Field:   key,
					From:    api.Config + "." + envgen.RustFieldName(key),
				}, nil
			})
			if err != nil {
				return nil, err
			}
			use := RustBucketUse{Field: b.Field, Bucket: h, ContentAddressed: b.ContentAddressed, MaxBytes: b.MaxBytes}
			api.Buckets = append(api.Buckets, use)
			if b.Field == o.RowFeatureBucketField() {
				u := use
				api.AttachmentsBucket = &u
			}
		}
		if api.RowFeatures && o.RowFeatureBucket() != "" && api.AttachmentsBucket == nil {
			return nil, fmt.Errorf("stack %s: %s %s serves %s, whose file operations sign the URLs of bucket %s (#723), and opens no bucket for it", in.Stack, s.Kind, in.Server, o.SchemaName, o.RowFeatureBucket())
		}
		for _, m := range o.Deps.MemoryStores {
			if bare {
				break
			}
			h, err := shareHandle(stores, &s.MemoryStores, m.Service, func() (*RustMemoryStore, error) {
				key, err := site.key(ir.EdgeMemoryStore, m.Service)
				if err != nil {
					return nil, err
				}
				return &RustMemoryStore{
					Service: m.Service,
					Var:     taken.Take(rustStem(m.Service) + "_store"),
					Field:   key,
					From:    api.Config + "." + envgen.RustFieldName(key),
				}, nil
			})
			if err != nil {
				return nil, err
			}
			api.MemoryStores = append(api.MemoryStores, RustMemoryStoreUse{Field: m.Field, Store: h})
			// A job or a worker serves no route, whose rate limit it would
			// count.
			if o.Deps.RateLimitStore == m.Service && !background {
				api.RateLimitStore = h
				api.RouterOptions = taken.Take(stem + "_router_options")
			}
		}
		if o.MCP != nil && len(o.MCP.Confirming) > 0 && !background {
			// The MCP endpoint signs the confirmations of its tools that
			// ask with the secret its config names (D93, D116).
			tools := strings.Join(o.MCP.Confirming, ", ")
			if o.MCP.ConfirmationKey == "" || api.Config == "" {
				return nil, fmt.Errorf("stack %s: %s %s serves %s, whose MCP endpoint runs %s only once the person confirms the call, and whose config holds no confirmation key; set outputs.api.mcpConfirmationKey (D93)", in.Stack, s.Kind, in.Server, o.SchemaName, tools)
			}
			api.MCPConfirmationKey = api.Config + "." + envgen.RustFieldName(o.MCP.ConfirmationKey)
			if s.App == nil {
				if api.RateLimitStore != nil {
					api.MCPConfirmationStore = api.RateLimitStore
				} else if len(api.MemoryStores) > 0 {
					api.MCPConfirmationStore = api.MemoryStores[0].Store
				}
				if api.RouterOptions == "" {
					api.RouterOptions = taken.Take(stem + "_router_options")
				}
			}
		}
		if a.Config != nil && a.Config.ClientVersions && api.Config != "" && !background && s.App == nil {
			// A job or a worker serves no request, so it turns no client
			// away, and an app's program builds its router itself (D143).
			api.MinClientVersions = api.Config + "." + envgen.RustFieldName(ir.MinClientVersionsSetting)
			if api.RouterOptions == "" {
				api.RouterOptions = taken.Take(stem + "_router_options")
			}
		}
		if o.HasWiring() && !bare {
			planRustWiring(o, api, taken, stem, background, s.Worker != nil && s.Worker.RunFunc != "")
			if (api.WiresMcp() || api.WiresRouteGate()) && api.RouterOptions == "" {
				api.RouterOptions = taken.Take(stem + "_router_options")
			}
		}
		if api.Wiring != nil && api.Wiring.McpEvents && s.App == nil && api.Database != nil && !api.Database.SQLite {
			// The MCP endpoint's streams wake on the change notices of
			// every replica's publishes (#1106), which the database's
			// listener hears.
			if api.Database.SubscriptionsHub == "" {
				dbStem := rustStem(api.Database.Service)
				api.Database.SubscriptionsHub = taken.Take(dbStem + "_subscriptions")
				api.Database.SubscriptionsListener = taken.Take(dbStem + "_subscription_listener")
			}
			api.Wiring.McpEventsHub = api.Database.SubscriptionsHub
		}
		if o.HasSubscribableEndpoints() && !background && s.App == nil && api.Database != nil {
			if api.Database.SubscriptionsHub == "" {
				dbStem := rustStem(api.Database.Service)
				api.Database.SubscriptionsHub = taken.Take(dbStem + "_subscriptions")
				api.Database.SubscriptionsListener = taken.Take(dbStem + "_subscription_listener")
			}
			api.Subscriptions = api.Database.SubscriptionsHub
			if api.RouterOptions == "" {
				api.RouterOptions = taken.Take(stem + "_router_options")
			}
		}
		if jitter := o.SubscriptionsDrainJitterMs(); jitter > s.DrainJitterMs {
			s.DrainJitterMs = jitter
		}
		if api.WrapsIdentity() {
			api.IdentityAuthenticator = taken.Take(stem + "_authenticator")
		}
		if s.Worker != nil {
			if api.Database == nil {
				return nil, fmt.Errorf("stack %s: worker %s of %s opens no pool on %s, whose queue it claims", in.Stack, in.Server, o.SchemaName, o.Deps.Database)
			}
			s.Worker.Database = api.Database
			s.Worker.API = api.Alias
			if !behaviorWorker && s.Worker.Runtime == "" {
				types := api.Alias + "::" + rustrestgen.DatabaseTypesModule + "::"
				s.Worker.Message, s.Worker.Descriptor = types+s.Worker.Queue, types+s.Worker.QueueConst
			}
			if s.Worker.RunFunc != "" && api.Wiring == nil {
				return nil, fmt.Errorf("stack %s: worker %s of %s runs %s through a runtime part of %s, which the API's crate builds none of", in.Stack, in.Server, o.SchemaName, s.Worker.Queue, o.Deps.Database)
			}
		}
		s.APIs = append(s.APIs, api)
	}
	// A database's subscription hub shares its notices with the server's
	// other replicas through a memory store an API on it lists (#696).
	for _, api := range s.APIs {
		d := api.Database
		if api.Subscriptions == "" || d == nil || d.SubscriptionsHub != api.Subscriptions || d.SubscriptionsStore != nil {
			continue
		}
		store := api.RateLimitStore
		if store == nil && len(api.MemoryStores) > 0 {
			store = api.MemoryStores[0].Store
		}
		if store == nil {
			continue
		}
		d.SubscriptionsStore = store
		d.SubscriptionsBridge = taken.Take(d.SubscriptionsHub + "_bridge")
	}
	if s.Deriver != nil {
		// A deriver of tables pulls and settles through the repositories
		// of the API's database, on its pool (D146).
		if s.APIs[0].Database == nil {
			return nil, fmt.Errorf("stack %s: deriver %s of %s fills the Derived fields of %s through the repositories of its database, and %s connects to none (D146)", in.Stack, in.Server, s.APIs[0].Service, strings.Join(s.Deriver.Schemas, ", "), s.APIs[0].Service)
		}
		s.Deriver.Database = s.APIs[0].Database
	}
	if err := s.planRustEnvironmentSearch(in, databases, taken); err != nil {
		return nil, err
	}
	s.planLoopback(taken)
	for _, a := range in.APIs {
		if a.Implementation.Dir == "" {
			continue
		}
		m, err := planRustMirror(in.OutputRoot, a)
		if err != nil {
			return nil, fmt.Errorf("stack %s: %s %s: %w", in.Stack, s.Kind, in.Server, err)
		}
		s.Mirrors = append(s.Mirrors, m)
	}
	if s.App != nil && in.App.Implementation.Dir != "" {
		m, err := planRustAppMirror(in.OutputRoot, in.APIs[0], in.App)
		if err != nil {
			return nil, fmt.Errorf("stack %s: app %s: %w", in.Stack, in.Server, err)
		}
		s.Mirrors = append(s.Mirrors, m)
	}
	dir, err := filepath.Abs(in.Dir)
	if err != nil {
		return nil, err
	}
	if err := s.planManifest(in, dir); err != nil {
		return nil, err
	}
	s.Docker, s.NoDocker, err = planRustDocker(in, s, dir)
	if err != nil {
		return nil, err
	}
	if s.Docker != nil {
		if s.Docker.Image, s.Docker.Include, err = planImage(in.Image, s.Kind, s.Name, in.RepositoryRoot, s.Docker.Include); err != nil {
			return nil, fmt.Errorf("stack %s: %w", in.Stack, err)
		}
	}
	return s, nil
}

// planLoopback gives a server that calls an API it serves itself, whose
// operations have a service clause, its loopback key, and has each such
// client send it (docs/stack-model.md, section 9.9). A job or a worker has
// none: an API it calls is served by another deployable, whose connector
// gives the call its credential.
func (s *RustServer) planLoopback(taken *codegen.NameAllocator) {
	// An app serves none of its API's routes, which its API's servers
	// serve: a call to its API reaches one of them, whose connector gives
	// the call its credential (D78).
	if s.Background() || s.App != nil {
		return
	}
	var sends []bool
	s.Loopback, sends = planLoopback(s.APIs, func(a *RustAPI) (string, bool) { return a.Service, a.ServiceAuthenticator != "" },
		s.Clients, func(c *RustClient) string { return c.Service }, taken.Take)
	for i, c := range s.Clients {
		if sends[i] {
			c.Loopback = s.Loopback.Var
		}
	}
}

// LoopbackLet is main.rs's statement that generates the server's loopback
// key, as rustfmt lays it out.
func (s *RustServer) LoopbackLet() string {
	serves := make([]string, len(s.Loopback.Serves))
	for i, api := range s.Loopback.Serves {
		serves[i] = rustString(api)
	}
	return rustLet(s.Loopback.Var, "Loopback::generate("+rustString(s.Name)+", ["+strings.Join(serves, ", ")+"])", `map_err(|err| format!("loopback key: {err}"))?`)
}

// ServiceAuthenticatorLet is main.rs's statement that builds the API's
// service authenticator over its callers field, and the server's loopback
// key when it has one, as rustfmt lays it out.
func (a *RustAPI) ServiceAuthenticatorLet(loopback *Loopback) string {
	failure := `map_err(|err| format!("service authenticator of ` + a.Service + `: {err}"))?`
	if loopback == nil {
		return rustLet(a.ServiceAuthenticator, "JwtServiceAuthenticator::new("+a.Config+"."+a.Callers+".clone())", failure)
	}
	return rustLet(a.ServiceAuthenticator, loopback.Var, "accept("+a.Config+"."+a.Callers+".clone())", "and_then(JwtServiceAuthenticator::new)", failure)
}

// Signature is the first line, or lines, of the client's constructor, as
// rustfmt lays them out: its parameters on the line when it fits, and each
// on a line of its own otherwise. A client without the loopback key keeps
// its one line.
func (c *RustClient) Signature() string {
	params := []string{"endpoint: &Service"}
	if c.Loopback != "" {
		params = append(params, c.Loopback+": &Loopback")
	}
	ret := ") -> Result<" + c.Alias + "::" + c.Client + ", Failure> {"
	if line := "fn " + c.Constructor + "(" + strings.Join(params, ", ") + ret; len(line) <= rustWidth || c.Loopback == "" {
		return line
	}
	return "fn " + c.Constructor + "(\n    " + strings.Join(params, ",\n    ") + ",\n" + ret
}

// ClientLet is main.rs's statement that builds the client, as rustfmt lays
// it out.
func (c *RustClient) ClientLet() string {
	args := []string{"&" + c.From}
	if c.Loopback != "" {
		args = append(args, "&"+c.Loopback)
	}
	return rustLetCall(c.Var, c.Constructor, "?", args...)
}

// planManifest plans Cargo.toml's dependencies: axum, serde_json and tokio
// with the features main.rs uses, tower for a server of more than one API,
// the HTTP runtime from its checkout with the features main.rs and the
// served APIs use, gcs among them for a bucket (D54), each API crate, its implementation's mirror under the
// output root (D65), and each callee's SDK, by paths relative to the
// crate. A job's or a worker's main.rs serves nothing, and takes tokio
// alone of the registry's crates, for its runtime.
func (s *RustServer) planManifest(in RustInput, dir string) error {
	if in.Paths.HTTPRuntimeRust == "" {
		return fmt.Errorf("stack %s: %s %s is a Rust %s, whose crate depends on the HTTP runtime's checkout, and the naming file's [paths] http_runtime_rust is unset", in.Stack, s.Kind, in.Server, s.Kind)
	}
	registry := []CargoDependency{
		{"axum", quoteToml(rustAxumVersion)},
		{"serde_json", quoteToml(rustSerdeJSONVersion)},
		{"tokio", fmt.Sprintf(`{ version = %s, features = ["macros", "net", "rt-multi-thread", "signal", "sync", "time"] }`, quoteToml(rustTokioVersion))},
	}
	if s.Background() || s.App != nil {
		// An app's main.rs serves nothing itself either: its program does
		// (D78).
		registry = []CargoDependency{{"tokio", fmt.Sprintf(`{ version = %s, features = ["macros", "rt-multi-thread"] }`, quoteToml(rustTokioVersion))}}
		if s.Deriver != nil {
			// A deriver of tables passes its operations' parameters and
			// results as JSON (D146).
			registry = append([]CargoDependency{{"serde_json", quoteToml(rustSerdeJSONVersion)}}, registry...)
		}
	}
	if len(s.APIs) > 1 {
		registry = append(registry, CargoDependency{"tower", fmt.Sprintf(`{ version = %s, features = ["util"] }`, quoteToml(rustTowerVersion))})
	}
	// Every server, job and worker exports its traces when the environment
	// names an OTLP endpoint (D67).
	features := map[string]bool{"logging": true, "otel": true}
	if len(s.Databases) > 0 {
		features["postgres"] = true
	}
	if len(s.Files) > 0 {
		features["sqlite"] = true
	}
	if len(s.Clients) > 0 || (s.App != nil && s.App.APIField != "") {
		// A callee's credential may be a Google ID token, which the
		// runtime asks the metadata server for, and so may that of an
		// app's own API (#1394).
		features["http-client"] = true
	}
	switch {
	case len(s.Buckets) > 0 && in.Embedded:
		// An embedded binary keeps each bucket in a directory under its
		// data directory, and opens it on the local provider alone
		// (#1088).
		features["bucket-local"] = true
	case len(s.Buckets) > 0:
		// Every connection the gcp target and the local target's emulator
		// derive is GCS's, so the build takes gcs, as Go's and
		// TypeScript's do (D54). The other providers, which an environment
		// names with <field>_PROVIDER, are features of the crate's own,
		// off by default, which stack dev turns on for a bucket in a
		// directory and a Dockerfile's CARGO_FEATURES build argument for
		// an image (#1088).
		features["gcs"] = true
		runtimeCrate := s.Naming.HTTPRuntimeRustCrate
		for _, f := range []string{"bucket-all", "bucket-azure", "bucket-local", "bucket-s3"} {
			s.Features = append(s.Features, CargoDependency{f, "[" + quoteToml(runtimeCrate+"/"+f) + "]"})
		}
	}
	if len(s.MemoryStores) > 0 && !in.Embedded {
		// Only an entrypoint whose APIs list a store links the Redis
		// client (D75). An embedded binary runs InProcessMemoryStore instead.
		features["memorystore-redis"] = true
	}
	for _, a := range in.APIs {
		for _, f := range a.Output.RuntimeFeatures() {
			features[f] = true
		}
	}
	rel := func(target string) (string, error) {
		r, err := naming.RelPath(dir, target)
		if err != nil {
			return "", fmt.Errorf("stack %s: %s %s: %w", in.Stack, s.Kind, in.Server, err)
		}
		return r, nil
	}
	pathDep := func(target string, features ...string) (string, error) {
		r, err := rel(target)
		if err != nil {
			return "", err
		}
		spec := "{ path = " + quoteToml(r)
		if len(features) > 0 {
			quoted := make([]string, len(features))
			for i, f := range features {
				quoted[i] = quoteToml(f)
			}
			spec += ", features = [" + strings.Join(quoted, ", ") + "]"
		}
		return spec + " }", nil
	}
	runtime, err := pathDep(in.Paths.HTTPRuntimeRust, slices.Sorted(maps.Keys(features))...)
	if err != nil {
		return err
	}
	local := map[string]string{s.Naming.HTTPRuntimeRustCrate: runtime}
	for _, a := range in.APIs {
		if local[a.Output.CrateName], err = pathDep(a.Dir); err != nil {
			return err
		}
		// A behavior worker builds no Deps and calls no implementation:
		// its handlers are the API crate's (D103), unless its table's
		// behaviors emit events, which go to the implementation's Workers
		// (D104).
		if s.Worker.bare() {
			continue
		}
		if local[a.Implementation.Crate], err = pathDep(MirrorDir(in.OutputRoot, a.Output.SchemaName)); err != nil {
			return err
		}
	}
	if s.App != nil {
		// The app's program, through its mirror (D78).
		if _, clash := local[s.App.Crate]; clash {
			return fmt.Errorf("stack %s: app %s: its crate, at %s, is named %s, like a crate the entrypoint depends on beside it; rename it in its Cargo.toml", in.Stack, in.Server, in.App.Implementation.Dir, s.App.Crate)
		}
		if local[s.App.Crate], err = pathDep(AppMirrorDir(in.OutputRoot, in.APIs[0].Output.SchemaName, in.App.Name)); err != nil {
			return err
		}
	}
	if s.FormulasSubject != "" {
		if local[rustrestgen.RulesAdapterCrate], err = pathDep(in.Paths.RulesAdapterRust); err != nil {
			return err
		}
		if local[FormulasCrate], err = pathDep(in.Paths.FormulasRust); err != nil {
			return err
		}
	}
	for _, c := range s.Clients {
		sdk, ok := in.SDKDirs[c.Service]
		if !ok {
			return fmt.Errorf("stack %s: %s %s: no directory for the Rust SDK of %s", in.Stack, s.Kind, in.Server, c.Service)
		}
		if local[c.Crate], err = pathDep(sdk); err != nil {
			return err
		}
	}
	if s.EnvironmentSearch != nil {
		for _, c := range s.EnvironmentSearch.Crates {
			dir, ok := in.DatabaseTypesDirs[c.Service]
			if !ok {
				return fmt.Errorf("stack %s: %s %s: no directory for the Rust types crate of %s", in.Stack, s.Kind, in.Server, c.Service)
			}
			if local[c.Crate], err = pathDep(dir); err != nil {
				return err
			}
		}
	}
	s.Dependencies = registry
	for _, name := range slices.Sorted(maps.Keys(local)) {
		s.Dependencies = append(s.Dependencies, CargoDependency{name, local[name]})
	}
	return nil
}

// quoteToml is s as a TOML basic string (codegen.QuoteTOML).
func quoteToml(s string) string {
	return codegen.QuoteTOML(s)
}

// planRustDocker plans the Dockerfile, or says why there is none. The image
// builds the server with `cargo build --release --locked` in the output
// root's workspace, which reads every member's manifest and every crate a
// member reaches by path to check the lockfile: the generated crates and
// the implementations' mirrors under the output root (D65), and the
// checkouts of the HTTP runtime, the schema runtime, superscalar and,
// where the naming file names it, the version graph's engine. Every one
// must lie under the build context.
func planRustDocker(in RustInput, s *RustServer, dir string) (*RustDocker, string, error) {
	if in.RepositoryRoot == "" {
		return nil, "no repository root to take as the build context", nil
	}
	for _, p := range []struct{ key, dir string }{
		{"scalar_rust", in.Paths.ScalarRust},
		{"schema_runtime_rust", in.Paths.SchemaRuntimeRust},
	} {
		if p.dir == "" {
			return nil, fmt.Sprintf("the naming file's [paths] %s is unset, and the image builds the generated crates, which depend on its checkout by path; set it", p.key), nil
		}
	}
	root, err := filepath.Abs(in.RepositoryRoot)
	if err != nil {
		return nil, "", err
	}
	rel := func(p string) (string, bool) {
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", false
		}
		r, err := filepath.Rel(root, abs)
		if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			return "", false
		}
		return filepath.ToSlash(r), true
	}
	outside := func(what, p string) string {
		return fmt.Sprintf("%s %s lies outside the repository root %s, the build context", what, p, root)
	}
	d := &RustDocker{}
	var ok bool
	if d.Workspace, ok = rel(in.OutputRoot); !ok {
		return nil, outside("the output root", in.OutputRoot), nil
	}
	if d.Context, ok = rel(dir); !ok {
		return nil, outside("the "+s.Kind+"'s crate", dir), nil
	}
	d.Dockerfile = path.Join(d.Context, DockerFile)
	// Every crate the workspace's members reach by path, by where the
	// build lays it out, so the context does not depend on which stack's
	// servers were built: a member's manifest and its main.rs, each Rust
	// API crate's manifest, sources and the OpenAPI document its source
	// embeds, the Rust SDKs and types, and every implementation's mirror
	// whole, which holds the implementation's files alone. No
	// implementation's own directory goes in.
	d.Include = []string{
		d.Workspace + "/" + RustManifestFile,
		d.Workspace + "/" + RustLockfileName + "*",
		d.Workspace + "/server/*/*/" + RustManifestFile,
		d.Workspace + "/server/*/*/src",
		d.Workspace + "/api/*/" + RustManifestFile,
		d.Workspace + "/api/*/src",
		d.Workspace + "/api/*/openapi.json",
		d.Workspace + "/" + MirrorRoot,
		d.Workspace + "/types/rust",
		d.Context,
	}
	// The Rust SDKs, when an API's build wrote one: a stack whose APIs
	// call none has none, and a deploy's context refuses a path its
	// ignore file takes in and does not hold.
	if _, err := os.Stat(filepath.Join(in.OutputRoot, "sdk", "rust")); err == nil {
		d.Include = append(d.Include, d.Workspace+"/sdk/rust")
	}
	for _, p := range []struct{ what, dir string }{
		{"the HTTP runtime's Rust crate", in.Paths.HTTPRuntimeRust},
		{"the schema runtime's Rust crate", in.Paths.SchemaRuntimeRust},
		{"superscalar's Rust crate", in.Paths.ScalarRust},
		{"the version graph's Rust engine", in.Paths.VersionGraphRust},
	} {
		if p.dir == "" {
			continue
		}
		r, ok := rel(p.dir)
		if !ok {
			return nil, outside(p.what, p.dir), nil
		}
		d.Include = append(d.Include, r)
	}
	// superscalar's crate inherits its lints from its workspace's root,
	// which Cargo reads when it loads the crate.
	scalar, _ := rel(in.Paths.ScalarRust)
	if path.Base(path.Dir(scalar)) == "crates" {
		d.Include = append(d.Include, path.Dir(path.Dir(scalar))+"/"+RustManifestFile)
	}
	behaviors, why := behaviorDockerIncludes(in, rel)
	if why != "" {
		return nil, why, nil
	}
	d.Include = append(d.Include, behaviors...)
	if s.App != nil {
		crates, why, err := appDockerIncludes(in, s, d.Include, rel)
		if err != nil || why != "" {
			return nil, why, err
		}
		d.Include = append(d.Include, crates...)
		usesTopcoat, err := appUsesTopcoat(in, s)
		if err != nil {
			return nil, "", err
		}
		if usesTopcoat {
			d.TopcoatAssets = true
			d.TopcoatCLIVersion = TopcoatCLIVersion
		}
	}
	slices.Sort(d.Include)
	d.Include = slices.Compact(d.Include)
	return d, "", nil
}

// appUsesTopcoat reports whether an app crate, or any crate it reaches by
// path through its mirror's re-based dependencies, depends on the `topcoat`
// package (#654).
func appUsesTopcoat(in RustInput, s *RustServer) (bool, error) {
	if s.App == nil || in.App == nil || in.App.Implementation.Manifest == nil {
		return false, nil
	}
	var rootDoc map[string]any
	if _, err := toml.Decode(string(in.App.Implementation.Manifest), &rootDoc); err != nil {
		return false, nil
	}
	if manifestDependsOnPackage(rootDoc, "topcoat") {
		return true, nil
	}
	var mirror *RustMirror
	for _, m := range s.Mirrors {
		if m.App != "" {
			mirror = m
			break
		}
	}
	if mirror == nil {
		return false, nil
	}
	queue, err := mirror.pathDependencies(in.App.Implementation.Manifest)
	if err != nil {
		return false, err
	}
	seen := map[string]bool{}
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		if seen[dir] {
			continue
		}
		seen[dir] = true
		data, err := os.ReadFile(filepath.Join(dir, RustManifestFile))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return false, err
		}
		var doc map[string]any
		if _, err := toml.Decode(string(data), &doc); err != nil {
			return false, fmt.Errorf("the crate at %s, which %s reaches by path: Cargo.toml: %w", dir, mirror.what(), err)
		}
		if manifestDependsOnPackage(doc, "topcoat") {
			return true, nil
		}
		for _, dep := range pathDependencies(doc) {
			p := filepath.FromSlash(dep.path)
			if !filepath.IsAbs(p) {
				p = filepath.Join(dir, p)
			}
			queue = append(queue, filepath.Clean(p))
		}
	}
	return false, nil
}

// manifestDependsOnPackage reports whether doc declares a normal or build
// dependency on the Cargo package named target (directly or renamed via
// `package = "..."`).
func manifestDependsOnPackage(doc map[string]any, target string) bool {
	for _, deps := range buildDependencyTables(doc) {
		for name, spec := range deps {
			pkg := ""
			if s, ok := spec.(map[string]any); ok {
				pkg, _ = s["package"].(string)
			}
			if pkg == "" {
				pkg, _, _ = strings.Cut(name, ":")
			}
			if pkg == target {
				return true
			}
		}
	}
	return false
}

// appDockerIncludes are the crates an app's image reads that the context
// takes in for no other entrypoint (D78): each crate the app's crate
// reaches by path, through its mirror's re-based path dependencies and
// theirs in turn, that no pattern of include already holds. A crate an
// extension writes under the output root, such as the Topcoat crate at
// <output-root>/topcoat/<api>, is one; so is a crate of the project's own
// beside the app's. Each is taken in whole. A crate not yet written is
// left out, so cargo, not the context, says it is missing.
func appDockerIncludes(in RustInput, s *RustServer, include []string, rel func(string) (string, bool)) ([]string, string, error) {
	var mirror *RustMirror
	for _, m := range s.Mirrors {
		if m.App != "" {
			mirror = m
		}
	}
	if mirror == nil || in.App == nil || in.App.Implementation.Manifest == nil {
		return nil, "", nil
	}
	queue, err := mirror.pathDependencies(in.App.Implementation.Manifest)
	if err != nil {
		return nil, "", err
	}
	var out []string
	seen := map[string]bool{}
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		if seen[dir] {
			continue
		}
		seen[dir] = true
		r, ok := rel(dir)
		if !ok {
			return nil, fmt.Sprintf("the crate at %s, which %s reaches by path, lies outside the repository root, the build context", dir, mirror.what()), nil
		}
		// A crate whose manifest the context already takes in, such as
		// its API's crate, is the other patterns' to take in whole.
		if manifest := r + "/" + RustManifestFile; includes(include, manifest) || includes(out, manifest) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, RustManifestFile))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, "", err
		}
		out = append(out, r)
		var doc map[string]any
		if _, err := toml.Decode(string(data), &doc); err != nil {
			return nil, "", fmt.Errorf("the crate at %s, which %s reaches by path: Cargo.toml: %w", dir, mirror.what(), err)
		}
		for _, dep := range pathDependencies(doc) {
			p := filepath.FromSlash(dep.path)
			if !filepath.IsAbs(p) {
				p = filepath.Join(dir, p)
			}
			queue = append(queue, filepath.Clean(p))
		}
	}
	return out, "", nil
}

// includes reports whether a pattern of include, as the ignore file
// takes it in, holds p: p is the pattern's path or lies under it, each
// segment matched as a glob.
func includes(include []string, p string) bool {
	segments := strings.Split(p, "/")
	for _, pattern := range include {
		parts := strings.Split(pattern, "/")
		if len(parts) > len(segments) {
			continue
		}
		matched := true
		for i, part := range parts {
			if ok, err := path.Match(part, segments[i]); err != nil || !ok {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// ReadRustImplementation reads the names of the Rust implementation crate
// of service at dir: its Cargo.toml's package name and library name, or
// the scaffold's when dir holds no Cargo.toml yet, and the Cargo.toml
// itself. The server's Cargo.toml depends on the implementation's mirror
// by that name, so a Cargo.toml without one fails.
func ReadRustImplementation(n naming.Naming, service, dir string) (RustImplementation, error) {
	return readRustCrate(dir, n.OrDefault().RustImplementationCrate(service), "the implementation of "+service, "the server's")
}

// ReadRustApp reads the names of the crate of app, an @app class of the
// Rust API service, at dir (D78), as ReadRustImplementation reads an
// implementation's: the app's entrypoint depends on its mirror by name.
func ReadRustApp(n naming.Naming, service, app, dir string) (RustImplementation, error) {
	return readRustCrate(dir, n.OrDefault().RustAppImplementationCrate(service, app), "the crate of app "+app+" of "+service, "the app's")
}

// readRustCrate reads the names of the crate at dir, what, whose scaffold
// names it scaffolded; whose names the Cargo.toml of an entrypoint, by
// whom, depends on it by.
func readRustCrate(dir, scaffolded, what, by string) (RustImplementation, error) {
	impl := RustImplementation{Dir: dir}
	var manifest struct {
		Package struct {
			Name string `toml:"name"`
		} `toml:"package"`
		Lib struct {
			Name string `toml:"name"`
		} `toml:"lib"`
	}
	file := filepath.Join(dir, RustManifestFile)
	data, err := os.ReadFile(file)
	if err == nil {
		impl.Manifest = data
		_, err = toml.Decode(string(data), &manifest)
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		impl.Crate = scaffolded
	case err != nil:
		return impl, fmt.Errorf("%s: %s: %w", what, file, err)
	case manifest.Package.Name == "":
		return impl, fmt.Errorf("%s, at %s, has a Cargo.toml with no [package] name, and %s Cargo.toml depends on it by name; name it, as the scaffold names it %s", what, dir, by, scaffolded)
	default:
		impl.Crate = manifest.Package.Name
	}
	impl.Lib = crateIdent(impl.Crate)
	if manifest.Lib.Name != "" {
		impl.Lib = manifest.Lib.Name
	}
	return impl, nil
}

// Background reports whether the entrypoint is a job's, a worker's or a
// deriver's, which serves no request: it mounts no routes, listens on no
// port, and verifies no end user or caller.
func (s *RustServer) Background() bool {
	return s.Job != nil || s.Worker != nil || s.Deriver != nil
}

// Sections are the sections of docs/stack-model.md the entrypoint's
// comments cite: the Rust servers' and the jobs' or the workers'.
func (s *RustServer) Sections() string {
	switch {
	case s.Job != nil:
		return "sections 8.6 and 8.7"
	case s.Worker != nil:
		return "sections 8.6 and 8.8"
	case s.Deriver != nil:
		return "section 8.6"
	case s.App != nil:
		return "sections 8.1 and 8.6"
	}
	return "sections 8.1 and 8.6"
}

// AnyIdentity reports whether an API of the server authenticates with the
// identity runtime.
func (s *RustServer) AnyIdentity() bool {
	return slices.ContainsFunc(s.APIs, func(a *RustAPI) bool { return a.Identity != "" })
}

// AnyWrapsIdentity reports whether an API of the server wraps its
// IdentityAuthenticator in wired authenticators and/or provider caller
// keys, so main.rs imports Authenticator (#610, #614).
func (s *RustServer) AnyWrapsIdentity() bool {
	return slices.ContainsFunc(s.APIs, func(a *RustAPI) bool { return a.WrapsIdentity() })
}

// AnyServiceAuth reports whether an API of the server verifies its
// callers' service credentials.
func (s *RustServer) AnyServiceAuth() bool {
	return slices.ContainsFunc(s.APIs, func(a *RustAPI) bool { return a.ServiceAuthenticator != "" })
}

// AnyCORS reports whether a site of the stack calls an API the server
// serves, which then answers CORS (D55).
func (s *RustServer) AnyCORS() bool {
	return slices.ContainsFunc(s.APIs, func(a *RustAPI) bool { return a.CORS != "" })
}

// AnyTenancy reports whether any API served by s has multi-tenancy enabled (#923).
func (s *RustServer) AnyTenancy() bool {
	return slices.ContainsFunc(s.APIs, func(a *RustAPI) bool { return a.HasTenancy })
}

// AnyIdentityTenancy reports whether any API served by s wires identity-backed
// tenant lookups in main.rs (#923).
func (s *RustServer) AnyIdentityTenancy() bool {
	return slices.ContainsFunc(s.APIs, func(a *RustAPI) bool { return a.HasTenancy && a.Identity != "" })
}

// AnyPostgresDBTenantLookup reports whether any API served by s wires a direct
// Postgres @tenant lookup adapter in main.rs (#923).
func (s *RustServer) AnyPostgresDBTenantLookup() bool {
	return slices.ContainsFunc(s.APIs, func(a *RustAPI) bool {
		return a.DefaultTenantLookupFromDB && a.Database != nil && !a.Database.SQLite
	})
}

// AnySQLiteDBTenantLookup reports whether any API served by s wires a direct
// SQLite @tenant lookup adapter in main.rs (#923).
func (s *RustServer) AnySQLiteDBTenantLookup() bool {
	return slices.ContainsFunc(s.APIs, func(a *RustAPI) bool {
		return a.DefaultTenantLookupFromDB && a.Database != nil && a.Database.SQLite
	})
}

// AnyDBTenantLookup reports whether any API served by s wires a direct DB
// @tenant lookup adapter in main.rs (#923).
func (s *RustServer) AnyDBTenantLookup() bool {
	return s.AnyPostgresDBTenantLookup() || s.AnySQLiteDBTenantLookup()
}

// AnyTenancyWiredRoutes reports whether any multi-tenant API served by s also
// mounts wired runtime routes that must be wrapped in tenant_layer (#923).
func (s *RustServer) AnyTenancyWiredRoutes() bool {
	return slices.ContainsFunc(s.APIs, func(a *RustAPI) bool {
		return a.HasTenancy && a.Wiring != nil && a.Wiring.Routes != ""
	})
}

// TenancyHostQuery returns the parameterized SQL query resolving a normalized
// host to a tenant identifier on the API's @tenant table, or empty when no
// host column is configured (#923). Each identifier is quoted as the SQL
// generators quote it (sqlutil.QuoteIdentifier, #1223).
func (a *RustAPI) TenancyHostQuery() string {
	if a.TenantTableSQL == "" || a.TenantHostColumn == "" {
		return ""
	}
	placeholder := "$1"
	if a.Database != nil && a.Database.SQLite {
		placeholder = "?1"
	}
	return fmt.Sprintf(`SELECT CAST(%s AS TEXT) FROM %s WHERE LOWER(%s) = LOWER(%s) LIMIT 1`, sqlutil.QuoteIdentifier(a.TenantKeyColumn), sqlutil.QuoteIdentifier(a.TenantTableSQL), sqlutil.QuoteIdentifier(a.TenantHostColumn), placeholder)
}

// TenancyKeyQuery returns the parameterized SQL query resolving a path-prefix
// key to a tenant identifier on the API's @tenant table, or empty when no
// tenant table is configured (#923).
func (a *RustAPI) TenancyKeyQuery() string {
	if a.TenantTableSQL == "" || a.TenantKeyColumn == "" {
		return ""
	}
	placeholder := "$1"
	if a.Database != nil && a.Database.SQLite {
		placeholder = "?1"
	}
	return fmt.Sprintf(`SELECT CAST(%s AS TEXT) FROM %s WHERE CAST(%s AS TEXT) = %s LIMIT 1`, sqlutil.QuoteIdentifier(a.TenantKeyColumn), sqlutil.QuoteIdentifier(a.TenantTableSQL), sqlutil.QuoteIdentifier(a.TenantKeyColumn), placeholder)
}

// TenancyLet returns the main.rs statements that construct the API's
// TenantResolutionConfig (#923), attaching StoreTenantHostLookup /
// StoreTenantKeyLookup when identity is wired or a DB lookup adapter when
// DefaultTenantLookupFromDB is set.
func (a *RustAPI) TenancyLet() string {
	const indent = "    "
	if a.Identity != "" {
		return fmt.Sprintf(
			"%slet %s = %s::tenancy_config()\n%s    .with_host_lookup(Arc::new(StoreTenantHostLookup::new(Arc::clone(\n%s        &%s,\n%s    ))))\n%s    .with_key_lookup(Arc::new(StoreTenantKeyLookup::new(Arc::clone(\n%s        &%s,\n%s    ))));",
			indent, a.TenancyVar, a.Alias,
			indent, indent, a.Database.Store, indent,
			indent, indent, a.Database.Store, indent,
		)
	}
	if a.DefaultTenantLookupFromDB {
		hostExpr := "None"
		if q := a.TenancyHostQuery(); q != "" {
			hostExpr = "Some(" + rustString(q) + ")"
		}
		keyExpr := "None"
		if q := a.TenancyKeyQuery(); q != "" {
			keyExpr = "Some(" + rustString(q) + ")"
		}
		var b strings.Builder
		if a.Database.SQLite {
			fmt.Fprintf(&b, "%slet %s = Arc::new(SqliteTenantLookup {\n", indent, a.TenancyLookupVar)
			fmt.Fprintf(&b, "%s    db: Arc::clone(&%s),\n", indent, a.Database.Var)
		} else {
			fmt.Fprintf(&b, "%slet %s = Arc::new(PostgresTenantLookup {\n", indent, a.TenancyLookupVar)
			fmt.Fprintf(&b, "%s    pool: %s.clone(),\n", indent, a.Database.Var)
		}
		fmt.Fprintf(&b, "%s    host_query: %s,\n", indent, hostExpr)
		fmt.Fprintf(&b, "%s    key_query: %s,\n", indent, keyExpr)
		fmt.Fprintf(&b, "%s});\n", indent)
		fmt.Fprintf(&b, "%slet %s = %s::tenancy_config()\n", indent, a.TenancyVar, a.Alias)
		fmt.Fprintf(&b, "%s    .with_host_lookup(Arc::clone(&%s) as Arc<dyn TenantHostLookup>)\n", indent, a.TenancyLookupVar)
		fmt.Fprintf(&b, "%s    .with_key_lookup(%s as Arc<dyn TenantKeyLookup>);", indent, a.TenancyLookupVar)
		return b.String()
	}
	return rustLet(a.TenancyVar, a.Alias+"::tenancy_config()")
}

// HasPostgresSubscriptions reports whether any Postgres database in the server
// wires a dedicated LISTEN subscription listener (#696).
func (s *RustServer) HasPostgresSubscriptions() bool {
	return slices.ContainsFunc(s.Databases, func(d *RustDatabase) bool { return d.SubscriptionsHub != "" })
}

// HasSQLiteSubscriptions reports whether any SQLite file in the server wires
// an in-process SQLite subscription bridge (#696).
func (s *RustServer) HasSQLiteSubscriptions() bool {
	return slices.ContainsFunc(s.Files, func(d *RustDatabase) bool { return d.SubscriptionsHub != "" })
}

// HasSubscriptions reports whether the server wires any SSE subscription hub.
func (s *RustServer) HasSubscriptions() bool {
	return s.HasPostgresSubscriptions() || s.HasSQLiteSubscriptions()
}

// Closes reports whether main.rs closes anything once it stops serving or
// running: a memory store (D75), the wakes its enqueues sent (D145), or a
// subscription listener (#696).
func (s *RustServer) Closes() bool {
	return len(s.MemoryStores) > 0 || s.SettlesWakes() || s.HasSubscriptions() || s.RunsMcpTasks()
}

// SettlesWakes reports whether the entrypoint awaits the wakes its
// enqueues sent before it ends (D145), so a wake sent just before the end
// still goes out: a job's or a worker's with a pool, whose queue client
// sends them.
func (s *RustServer) SettlesWakes() bool {
	return (s.Job != nil || (s.Worker != nil && !s.Worker.OnSQLite())) && len(s.Databases) > 0
}

// Dispatches reports whether the server serves more than one API, whose
// routers it dispatches between.
func (s *RustServer) Dispatches() bool {
	return len(s.APIs) > 1
}

// RuntimeUses are the use declarations of main.rs from the HTTP runtime.
func (s *RustServer) RuntimeUses() []string {
	runtime := crateIdent(s.Naming.HTTPRuntimeRustCrate)
	if s.Background() {
		return s.backgroundUses(runtime)
	}
	if s.App != nil {
		return s.appUses(runtime)
	}
	uses := s.bucketUses(runtime)
	if s.AnyIdentity() {
		// The identity store runs over a database's pool, and on a
		// connection of its own to a database's SQLite file (D116), which
		// the API crate's identity module opens.
		identity := []string{"Store"}
		if slices.ContainsFunc(s.Databases, func(d *RustDatabase) bool { return d.Store != "" }) {
			identity = append(identity, "PostgresPool")
		}
		if s.AnyIdentityTenancy() {
			identity = append(identity, "StoreTenantHostLookup", "StoreTenantKeyLookup")
		}
		slices.Sort(identity)
		uses = append(uses, rustutil.UseLine(runtime+"::identity", identity))
	}
	uses = append(uses, rustutil.UseLine(runtime+"::logging", []string{"self", "tracing"}))
	if slices.ContainsFunc(s.APIs, func(a *RustAPI) bool { return a.MCPConfirmationKey != "" || a.WiresMcp() }) {
		mcpUses := []string{"EndpointOptions"}
		if s.McpTaskPermissions() {
			mcpUses = append(mcpUses, "IdentityTaskPermissions")
		}
		if slices.ContainsFunc(s.APIs, func(a *RustAPI) bool { return a.MCPConfirmationStore != nil }) {
			mcpUses = append(mcpUses, "MemoryStoreConfirmationStore")
		}
		uses = append(uses, rustutil.UseLine(runtime+"::mcp", mcpUses))
	}
	uses = append(uses, s.memoryStoreUses(runtime)...)
	if s.AnySQLiteDBTenantLookup() {
		uses = append(uses, "use "+runtime+"::orm;")
	}
	if len(s.Files) > 0 {
		uses = append(uses, "use "+runtime+"::orm::sqlite::{self, Database as SqliteFile};")
	}
	if len(s.Databases) > 0 {
		uses = append(uses, rustutil.UseLine(runtime+"::postgres", []string{"self", "Pool"}))
	}
	if stackconfig := s.stackconfigUses(); len(stackconfig) > 0 {
		uses = append(uses, rustutil.UseLine(runtime+"::stackconfig", stackconfig))
	}
	if s.HasSubscriptions() {
		subUses := []string{"SubscriptionHub"}
		if s.HasPostgresSubscriptions() {
			subUses = append(subUses, "spawn_postgres_subscription_listener")
		}
		if s.HasSQLiteSubscriptions() {
			subUses = append(subUses, "spawn_sqlite_subscription_bridge")
		}
		if len(s.SubscriptionBridges()) > 0 {
			subUses = append(subUses, "attach_memory_store_subscriptions", "subscription_changes_ref")
		}
		slices.Sort(subUses)
		uses = append(uses, rustutil.UseLine(runtime+"::subscribe", subUses))
	}
	uses = append(uses, rustutil.UseLine(runtime+"::telemetry", []string{"self", "Defaults"}))
	if s.AnyDBTenantLookup() || s.AnyTenancyWiredRoutes() {
		tenancyItems := []string{"self"}
		if s.AnyDBTenantLookup() {
			tenancyItems = append(tenancyItems, "TenantError", "TenantHostLookup", "TenantKeyLookup")
		}
		uses = append(uses, rustutil.UseLine(runtime+"::tenancy", tenancyItems))
	}
	if s.RunsMcpTasks() {
		uses = append(uses, "use "+runtime+"::worker;")
	}
	var root []string
	if s.AnyCORS() || s.Dispatches() {
		root = append(root, "cors")
	}
	if s.AnyWrapsIdentity() {
		root = append(root, "Authenticator")
	}
	if s.AnyIdentity() {
		root = append(root, "IdentityAuthenticator")
	}
	if s.AnyServiceAuth() {
		root = append(root, "JwtServiceAuthenticator")
	}
	if s.Loopback != nil {
		root = append(root, "Loopback")
	}
	if s.Dispatches() {
		root = append(root, "OperationInfo")
	}
	if s.RunsMcpTasks() {
		root = append(root, "Shutdown")
	}
	if slices.ContainsFunc(s.APIs, func(a *RustAPI) bool { return a.RateLimitStore != nil }) {
		root = append(root, "RateLimits")
	}
	if len(root) > 0 {
		uses = append(uses, rustutil.UseLine(runtime, root))
	}
	return uses
}

// backgroundUses are the use declarations of a job's or a worker's main.rs
// from the HTTP runtime, in the order rustfmt sorts them: its buckets', its
// log, its pool and the readers of its fields, the queue for a worker, its
// trace export (D67), the claim loop for a worker, and the Shutdown it
// stops on.
func (s *RustServer) backgroundUses(runtime string) []string {
	uses := s.bucketUses(runtime)
	if s.Deriver != nil {
		// The loop of a deriver (D146).
		uses = append(uses, rustutil.UseLine(runtime+"::deriver", []string{"self", "DerivationAnswer", "DerivationItem", "DeriverOptions"}))
	}
	uses = append(uses, rustutil.UseLine(runtime+"::logging", []string{"self", "tracing"}))
	uses = append(uses, s.memoryStoreUses(runtime)...)
	if s.Deriver != nil {
		// The repositories' caller and failures (D146), before orm::sqlite
		// so rustfmt's import order holds.
		uses = append(uses, "use "+runtime+"::orm;")
	}
	if len(s.Files) > 0 {
		// A database on a SQLite file (D116), which a job, a worker and a
		// deriver open as a server does.
		uses = append(uses, "use "+runtime+"::orm::sqlite::{self, Database as SqliteFile};")
	}
	if len(s.Databases) > 0 {
		uses = append(uses, rustutil.UseLine(runtime+"::postgres", []string{"self", "Pool"}))
	}
	switch {
	case s.Worker == nil || s.Worker.Runtime != "":
		// A runtime part's queue is its Wired's (#620).
	case s.Worker.Behavior != nil:
		// A behavior worker's queues are its API crate's to open (D103), except
		// a tenant-scoped SQLite behavior worker which parses each queue
		// descriptor to restore TenantContext per claimed message (#923).
		if s.Worker.OnSQLite() && s.Worker.HasTenantBehaviorQueue() {
			uses = append(uses, "use "+runtime+"::queue::QueueDefinition;")
		}
	case s.Worker.OnSQLite() && s.Worker.TenantScoped:
		// A tenant-scoped SQLite worker claims through SqliteQueue so
		// claim.tenant_id is restored into TenantContext (#923).
		uses = append(uses, rustutil.UseLine(runtime+"::queue", []string{"QueueDefinition", "SqliteQueue"}))
	case s.Worker.OnSQLite():
		uses = append(uses, "use "+runtime+"::queue::QueueDefinition;")
	default:
		uses = append(uses, rustutil.UseLine(runtime+"::queue", []string{"PostgresQueue", "QueueDefinition"}))
	}
	if stackconfig := s.stackconfigUses(); len(stackconfig) > 0 {
		uses = append(uses, rustutil.UseLine(runtime+"::stackconfig", stackconfig))
	}
	if s.HasSubscriptions() {
		subUses := []string{"SubscriptionHub"}
		if s.HasPostgresSubscriptions() {
			subUses = append(subUses, "spawn_postgres_subscription_listener")
		}
		if s.HasSQLiteSubscriptions() {
			subUses = append(subUses, "spawn_sqlite_subscription_bridge")
		}
		slices.Sort(subUses)
		uses = append(uses, rustutil.UseLine(runtime+"::subscribe", subUses))
	}
	uses = append(uses, rustutil.UseLine(runtime+"::telemetry", []string{"self", "Defaults"}))
	if s.Worker != nil && s.Worker.Runtime == "" && (s.Worker.TenantScoped || s.Worker.HasTenantBehaviorQueue()) {
		uses = append(uses, "use "+runtime+"::tenancy;")
	}
	root := []string{"Shutdown"}
	if s.SettlesWakes() {
		root = append(root, "wake")
	}
	switch {
	case s.Worker == nil:
	case s.Worker.Behavior != nil && !s.Worker.OnSQLite() && s.Worker.HasTenantBehaviorQueue():
		uses = append(uses, rustutil.UseLine(runtime+"::worker", []string{"self", "Claimed", "Options"}))
	case !s.Worker.OnSQLite() || s.Worker.Runtime != "" || (s.Worker.Behavior == nil && s.Worker.TenantScoped):
		// A runtime part's queue, Postgres workers, and tenant-scoped SQLite
		// workers run in the claim loop (#725, #923).
		uses = append(uses, rustutil.UseLine(runtime+"::worker", []string{"self", "Options"}))
	case s.Worker.Behavior != nil && s.Worker.HasTenantBehaviorQueue():
		uses = append(uses, rustutil.UseLine(runtime+"::worker", []string{"self", "Claimed", "DrainOptions", "SqliteWorker", "Unit"}))
		root = append(root, "block_on")
	case s.Worker.Behavior != nil:
		// On a SQLite file a worker is drained (D116).
		uses = append(uses, rustutil.UseLine(runtime+"::worker", []string{"self", "DrainOptions"}))
	default:
		// Its method's future is driven where the drain runs.
		uses = append(uses, rustutil.UseLine(runtime+"::worker", []string{"self", "DrainOptions", "SqliteWorker"}))
		root = append(root, "block_on")
	}
	if s.Deriver != nil {
		// The deriver reads its concurrency as a worker does (D74).
		uses = append(uses, "use "+runtime+"::worker;")
	}
	return append(uses, rustutil.UseLine(runtime, root))
}

// appUses are the use declarations of an app's main.rs from the HTTP
// runtime (D78), in the order rustfmt sorts them: a server's, but for the
// router's, the loopback key's and the dispatch's.
func (s *RustServer) appUses(runtime string) []string {
	uses := s.bucketUses(runtime)
	if s.AnyIdentity() {
		identity := []string{"Store"}
		if slices.ContainsFunc(s.Databases, func(d *RustDatabase) bool { return d.Store != "" }) {
			identity = append(identity, "PostgresPool")
		}
		uses = append(uses, rustutil.UseLine(runtime+"::identity", identity))
	}
	uses = append(uses, rustutil.UseLine(runtime+"::logging", []string{"self", "tracing"}))
	uses = append(uses, s.memoryStoreUses(runtime)...)
	if len(s.Files) > 0 {
		uses = append(uses, "use "+runtime+"::orm::sqlite::{self, Database as SqliteFile};")
	}
	if len(s.Databases) > 0 {
		uses = append(uses, rustutil.UseLine(runtime+"::postgres", []string{"self", "Pool"}))
	}
	if stackconfig := s.stackconfigUses(); len(stackconfig) > 0 {
		uses = append(uses, rustutil.UseLine(runtime+"::stackconfig", stackconfig))
	}
	if s.HasSubscriptions() {
		subUses := []string{"SubscriptionHub"}
		if s.HasPostgresSubscriptions() {
			subUses = append(subUses, "spawn_postgres_subscription_listener")
		}
		if s.HasSQLiteSubscriptions() {
			subUses = append(subUses, "spawn_sqlite_subscription_bridge")
		}
		slices.Sort(subUses)
		uses = append(uses, rustutil.UseLine(runtime+"::subscribe", subUses))
	}
	uses = append(uses, rustutil.UseLine(runtime+"::telemetry", []string{"self", "Defaults"}))
	var root []string
	if s.AnyWrapsIdentity() {
		root = append(root, "Authenticator")
	}
	if s.AnyIdentity() {
		root = append(root, "IdentityAuthenticator")
	}
	if s.AnyServiceAuth() {
		root = append(root, "JwtServiceAuthenticator")
	}
	if len(root) > 0 {
		uses = append(uses, rustutil.UseLine(runtime, root))
	}
	return uses
}

// bucketUses are the use declarations of main.rs from the HTTP runtime for
// its buckets (D54): the bucket module, whose open opens each on its
// provider (#1088), the Bucket each API's Deps holds and the ContentBucket
// over one that names its objects by their content (D142), none without a
// bucket.
func (s *RustServer) bucketUses(runtime string) []string {
	if len(s.Buckets) == 0 {
		return nil
	}
	items := []string{"self", "Bucket"}
	if slices.ContainsFunc(s.APIs, func(a *RustAPI) bool {
		return slices.ContainsFunc(a.Buckets, func(b RustBucketUse) bool { return b.ContentAddressed })
	}) {
		items = append(items, "ContentBucket")
	}
	return []string{rustutil.UseLine(runtime+"::bucket", items)}
}

// memoryStoreUses are the use declarations of main.rs from the HTTP
// runtime for its memory stores (D75): the memorystore module, whose redis
// opens each, none without a store.
func (s *RustServer) memoryStoreUses(runtime string) []string {
	if len(s.MemoryStores) == 0 {
		return nil
	}
	return []string{"use " + runtime + "::memorystore;"}
}

// stackconfigUses are what main.rs names from the HTTP runtime's
// stackconfig: the module itself for a client's credential source, a
// bucket's connection and an app's endpoint of its own API (#1394), Service
// for a client, and Database for a pool.
func (s *RustServer) stackconfigUses() []string {
	var items []string
	loadsDB := slices.ContainsFunc(s.Databases, func(d *RustDatabase) bool { return d.LoadFromEnv })
	callsOwnAPI := s.App != nil && s.App.APIField != ""
	if len(s.Clients) > 0 || len(s.Buckets) > 0 || loadsDB || callsOwnAPI {
		items = append(items, "self")
	}
	if len(s.Clients) > 0 {
		items = append(items, "Service")
	}
	if len(s.Databases) > 0 || len(s.Files) > 0 {
		items = append(items, "Database")
	}
	return items
}

// CrateUses are main.rs's use declarations of the generated crates and the
// implementations, each under its alias, in the order rustfmt sorts them.
func (s *RustServer) CrateUses() []string {
	var uses []string
	for _, a := range s.APIs {
		uses = append(uses, "use "+crateIdent(a.Crate)+" as "+a.Alias+";")
		// A behavior worker calls no implementation (D103) but the
		// Workers of the events its table's behaviors emit (D104).
		if !s.Worker.bare() {
			uses = append(uses, "use "+a.ImplLib+" as "+a.ImplAlias+";")
		}
	}
	for _, c := range s.Clients {
		uses = append(uses, "use "+crateIdent(c.Crate)+" as "+c.Alias+";")
	}
	if s.EnvironmentSearch != nil {
		for _, c := range s.EnvironmentSearch.Crates {
			uses = append(uses, "use "+crateIdent(c.Crate)+" as "+c.Alias+";")
		}
	}
	if s.App != nil {
		uses = append(uses, "use "+s.App.Lib+" as "+s.App.Alias+";")
	}
	slices.Sort(uses)
	return slices.Compact(uses)
}

// ImplementationsArgs are the arguments main.rs builds the API's
// Implementations with, beside its handlers: the identity runtime's
// authenticator over its identity service, its service authenticator, and
// the pool of its database, which its behavior operations run on (D103).
func (a *RustAPI) ImplementationsArgs() []string {
	args := []string{a.Handlers}
	if a.Identity != "" {
		if a.WrapsIdentity() {
			args = append(args, a.IdentityAuthenticator)
		} else {
			args = append(args, "Arc::new(IdentityAuthenticator::new(Arc::new("+a.Identity+")))")
		}
	}
	if a.ServiceAuthenticator != "" {
		args = append(args, "Arc::new("+a.ServiceAuthenticator+")")
	}
	if a.Behaviors || a.Tables || a.Graphs || a.RowFeatures || a.AccessGrants || a.Sharing || a.Idempotency {
		args = append(args, a.Database.Var+".clone()")
	}
	if a.FieldKeys {
		args = append(args, a.Alias+"::"+a.FieldKeysModule+"::field_keys(&"+a.Config+")?")
	}
	if a.RowFeatures && a.AttachmentsBucket != nil {
		if a.AttachmentsBucket.ContentAddressed {
			args = append(args, "ContentBucket::new(Arc::clone(&"+a.AttachmentsBucket.Bucket.Var+"), "+strconv.FormatInt(a.AttachmentsBucket.MaxBytes, 10)+")")
		} else {
			args = append(args, "Arc::clone(&"+a.AttachmentsBucket.Bucket.Var+")")
		}
	}
	if a.Triage && a.Wiring != nil {
		args = append(args, a.Wiring.Wired+".inbound.clone()")
	}
	if a.Imports != "" {
		args = append(args, a.Imports)
	}
	if a.HasTenancy {
		if a.TenancyVar != "" {
			args = append(args, a.TenancyVar)
		} else {
			args = append(args, a.Alias+"::tenancy_config()")
		}
	}
	if a.Moderation && a.Wiring != nil {
		users := ""
		if a.Identity != "" && a.Database.Store != "" {
			users = "Arc::clone(&" + a.Database.Store + ")"
		}
		args = append(args, a.Wiring.Wired+".moderation("+users+")?")
	}
	if a.Erasure && a.Wiring != nil {
		args = append(args, a.Wiring.Wired+".erasure()?")
	}
	return args
}

// CreateLet is the statement that builds the API's Handlers through its
// implementation's create. Its importers read Deps after (#820).
func (a *RustAPI) CreateLet() string {
	deps := a.Deps
	if a.Imports != "" {
		deps += ".clone()"
	}
	return rustLet(a.Handlers, a.ImplAlias+"::create("+deps+")", ".await", "map_err(|err| format!(\"implementation of "+a.Service+": {err}\"))?")
}

// ImportsLet is the statement that builds the API's importers (#820).
func (a *RustAPI) ImportsLet() string {
	return rustLet(a.Imports, a.Alias+"::importers::importers(&"+a.Deps+", &"+a.Handlers+")", "map_err(|err| format!(\"importers of "+a.Service+": {err}\"))?")
}

// rustCallWidth is the widest a call's arguments run on one line before
// rustfmt puts each on a line of its own (fn_call_width).
const rustCallWidth = 60

// ImplementationsLet is main.rs's statement that builds the API's
// Implementations, as rustfmt lays it out (rustLetCall).
func (a *RustAPI) ImplementationsLet() string {
	return rustLetCall(a.Implementations, a.Alias+"::Implementations::new", "", a.ImplementationsArgs()...)
}

// WriteRust writes the entrypoint crate into dir: Cargo.toml and
// src/main.rs, and the Dockerfile with its ignore file when s.Docker is
// planned. A job's main.rs runs the job (job.rs.tmpl), and a worker's its
// claim loop (worker.rs.tmpl); every main.rs template takes the functions
// they share from wiring.rs.tmpl.
func WriteRust(s *RustServer, dir string) error {
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		return fmt.Errorf("servergen: %w", err)
	}
	main := "main.rs.tmpl"
	switch {
	case s.Job != nil:
		main = "job.rs.tmpl"
	case s.Worker != nil && s.Worker.Behavior != nil && s.Worker.OnSQLite():
		main = "behavior_worker_sqlite.rs.tmpl"
	case s.Worker != nil && s.Worker.Behavior != nil:
		main = "behavior_worker.rs.tmpl"
	case s.Worker != nil && s.Worker.OnSQLite() && s.Worker.Runtime == "":
		// A runtime part's worker on a SQLite file runs the claim loop
		// over the part's queue on the file (#725), as on Postgres.
		main = "worker_sqlite.rs.tmpl"
	case s.Worker != nil:
		main = "worker.rs.tmpl"
	case s.Deriver != nil && s.Deriver.OnSQLite():
		main = "table_deriver_sqlite.rs.tmpl"
	case s.Deriver != nil:
		main = "table_deriver.rs.tmpl"
	case s.App != nil:
		main = "app_main.rs.tmpl"
	}
	files := []struct{ template, name string }{
		{main, RustMainFile},
		{"Cargo.toml.tmpl", RustManifestFile},
	}
	if s.Docker != nil {
		files = append(files, struct{ template, name string }{"Dockerfile.rs.tmpl", DockerFile}, struct{ template, name string }{"dockerignore.rs.tmpl", DockerIgnoreFile})
	}
	for _, f := range files {
		if err := render(f.template, filepath.Join(dir, filepath.FromSlash(f.name)), s); err != nil {
			return fmt.Errorf("servergen: %s %s: %w", s.Kind, s.Name, err)
		}
	}
	return nil
}

// rustString is s as a Rust string literal (rustutil.Quote).
func rustString(s string) string {
	return rustutil.Quote(s)
}

// rustWidth is the width rustfmt lays a line out in.
const rustWidth = 100

// rustLet is the statement `let name = root.calls...;` inside a function
// body, indented four spaces, as rustfmt lays it out: on one line when it
// fits; else the root after the `=` and a call to a line below it when
// that line fits; else the root, with its calls, on the line below the
// `=`. Each of calls is a method call or `.await`, without its dot.
func rustLet(name, root string, calls ...string) string {
	const indent = "    "
	chain := root
	for _, c := range calls {
		chain += "." + strings.TrimPrefix(c, ".")
	}
	head := indent + "let " + name + " ="
	if line := head + " " + chain + ";"; len(line) <= rustWidth {
		return line
	}
	broken := func(indent, root string) string {
		var b strings.Builder
		b.WriteString(root)
		for _, c := range calls {
			b.WriteString("\n" + indent + "    ." + strings.TrimPrefix(c, "."))
		}
		return b.String() + ";"
	}
	if len(calls) > 0 && len(head+" "+root) <= rustWidth {
		return head + " " + broken(indent, root)
	}
	if line := indent + "    " + chain + ";"; len(line) <= rustWidth || len(calls) == 0 {
		return head + "\n" + line
	}
	return head + "\n" + indent + "    " + broken(indent+"    ", root)
}

// rustLetCall is the statement `let name = fn(args...)suffix;` inside a
// function body, indented four spaces, as rustfmt lays it out: on one line
// when the arguments take rustCallWidth columns at most and the line fits;
// else the call on the line below the `=` when that fits; else each
// argument on a line of its own. suffix follows the call's parenthesis, a
// `?` or nothing.
func rustLetCall(name, fn, suffix string, args ...string) string {
	const indent = "    "
	list := strings.Join(args, ", ")
	call := fn + "(" + list + ")" + suffix + ";"
	if len(list) <= rustCallWidth {
		if line := indent + "let " + name + " = " + call; len(line) <= rustWidth {
			return line
		}
		if line := indent + indent + call; len(line) <= rustWidth {
			return indent + "let " + name + " =\n" + line
		}
	}
	return indent + "let " + name + " = " + fn + "(\n" + indent + indent + strings.Join(args, ",\n"+indent+indent) + ",\n" + indent + ")" + suffix + ";"
}

// rustMacro is the statement `name!(args...);` inside a function body,
// indented four spaces, as rustfmt lays out a macro whose arguments are
// expressions: on one line when they take rustCallWidth columns at most
// and the line fits, and each on a line of its own otherwise, with no
// trailing comma.
func rustMacro(name string, args ...string) string {
	const indent = "    "
	list := strings.Join(args, ", ")
	if line := indent + name + "!(" + list + ");"; len(list) <= rustCallWidth && len(line) <= rustWidth {
		return line
	}
	return indent + name + "!(\n" + indent + indent + strings.Join(args, ",\n"+indent+indent) + "\n" + indent + ");"
}

// rustChainWidth is the widest a chain of calls runs on one line before
// rustfmt puts each call on a line of its own (chain_width).
const rustChainWidth = 60

// rustLetChain is the statement `let name = root.calls...;` inside a
// function body, indented four spaces, as rustfmt lays out a chain: on one
// line when the chain takes rustChainWidth columns at most and the line
// fits, and else the root after the `=` and each call on a line below it.
// Each of calls is a method call or `.await`, without its dot, and may end
// in `?`.
func rustLetChain(name, root string, calls ...string) string {
	const indent = "    "
	chain := root
	for _, c := range calls {
		chain += "." + c
	}
	if line := indent + "let " + name + " = " + chain + ";"; len(chain) <= rustChainWidth && len(line) <= rustWidth {
		return line
	}
	var b strings.Builder
	b.WriteString(indent + "let " + name + " = " + root)
	for _, c := range calls {
		b.WriteString("\n" + indent + indent + "." + c)
	}
	return b.String() + ";"
}

// ServerSpans is main.rs's statement that layers the server spans of trace
// export around the app (D67), with the operations of every API it serves,
// as rustfmt lays it out: on one line when the layer's call takes
// rustCallWidth columns at most and the line fits, and each API's
// operations to a line otherwise.
func (s *RustServer) ServerSpans() string {
	operations := make([]string, len(s.APIs))
	for i, a := range s.APIs {
		operations[i] = a.Alias + "::operations::ALL"
	}
	const open, close = "    let app = app.layer(telemetry::ServerLayer::new(&[", "]));"
	call := "telemetry::ServerLayer::new(&[" + strings.Join(operations, ", ") + "])"
	if line := open + strings.Join(operations, ", ") + close; len(call) <= rustCallWidth && len(line) <= rustWidth {
		return line
	}
	return open + "\n        " + strings.Join(operations, ",\n        ") + ",\n    " + close
}

// JobRun is a job's main.rs's last expression, which runs the job's method
// in the span of trace export (D67), as rustfmt lays it out: on one line
// when it fits, and each argument on a line of its own otherwise. When
// main.rs closes something once the job ends it is instead the statement
// that keeps the run in ran, so they close before main returns it.
func (s *RustServer) JobRun() string {
	const indent = "    "
	lead, end := "", ""
	if s.Closes() {
		lead, end = "let ran = ", ";"
	}
	args := []string{rustString(s.Job.Name), "jobs." + s.Job.Method + "(shutdown)"}
	if line := indent + lead + "telemetry::job(" + strings.Join(args, ", ") + ").await" + end; len(line) <= rustWidth {
		return line
	}
	return indent + lead + "telemetry::job(\n" + indent + indent + strings.Join(args, ",\n"+indent+indent) + ",\n" + indent + ")\n" + indent + ".await" + end
}

// SiteCORS is main.rs's statement that layers the site CORS of the APIs a
// site calls around the app, as rustfmt lays it out: the one API's
// arguments overflowing the list, or each API to a line.
func (s *RustServer) SiteCORS() string {
	var apis []string
	var args [][2]string
	for _, a := range s.APIs {
		if a.CORS == "" {
			continue
		}
		args = append(args, [2]string{"&" + a.Config + "." + a.CORS, a.Alias + "::operations::ALL"})
		apis = append(apis, "cors::Api::new("+args[len(args)-1][0]+", "+args[len(args)-1][1]+")")
	}
	const open, close = "    let app = app.layer(cors::SiteCorsLayer::new(vec![", "]));"
	if line := open + strings.Join(apis, ", ") + close; len(line) <= rustWidth {
		return line
	}
	if len(apis) == 1 {
		return open + "cors::Api::new(\n        " + args[0][0] + ",\n        " + args[0][1] + ",\n    )" + close
	}
	return open + "\n        " + strings.Join(apis, ",\n        ") + ",\n    " + close
}
