package servergen

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The entrypoint of a TypeScript server (D51; docs/stack-model.md,
// sections 8.1 and 8.6): a package at `<output-root>/server/<stack>/<server>/`
// holding main.ts, package.json and tsconfig.json, a member of the output
// root's Bun workspace, and a Dockerfile. Bun runs main.ts as it is, as it
// runs every generated package, so nothing is built. main.ts does what the
// Go entrypoint's main does: it loads each API's config, opens one pg Pool
// per database, or for a database whose DB service lists sqlite first the
// SQLite file its sqlite: URL names (D64), builds one SDK client per API
// called, builds each API's
// implementation from its Deps and mounts every API's router on one Hono
// app beside /healthz and /readyz. It exports its traces through the HTTP
// runtime's ./telemetry entry when the environment names an OTLP endpoint
// (D67). An API whose authDb has a User table
// authenticates with the identity runtime (D50), as on a Go server: main.ts
// builds one identity store over the pool of that database, from the
// descriptor its TypeScript types export, and the API's identity service
// from its identity config field. A server whose APIs list a
// bucket opens each through the HTTP runtime's ./buckets entry, on the
// provider its connection names (#1088), and depends on GCS's Node client,
// which the ./gcs entry that opens one on GCS imports (D54).

// BunVersion is the oven/bun image a TypeScript server's Dockerfile runs it
// on: tools.env's BUN_VERSION, the Bun the repository's checks run on.
const BunVersion = "1.4.2"

// The files of a TypeScript entrypoint package.
const (
	TypeScriptMainFile    = "main.ts"
	TypeScriptPackageFile = "package.json"
	TypeScriptConfigFile  = "tsconfig.json"
)

// The files the package of a TypeScript server some environment places on
// Cloudflare Workers holds beside main.ts (docs/stack-model.md, section
// 18.5, D64): the Workers entrypoint, the script that bundles it, which a
// deploy runs as `bun bundle.ts <dir>`, and the declaration of the
// cloudflare:workers module fetch.ts imports, which the bundle leaves to
// workerd.
const (
	TypeScriptFetchFile        = "fetch.ts"
	TypeScriptBundleFile       = "bundle.ts"
	TypeScriptWorkersTypesFile = "workers.d.ts"
)

// TypeScriptScheduledFile is the Workers entrypoint of a TypeScript job some
// environment places on Cloudflare's Cron Triggers, which its package holds
// beside main.ts in place of fetch.ts, and which its bundle.ts bundles
// (docs/stack-model.md, section 18.9, D64).
const TypeScriptScheduledFile = "scheduled.ts"

// TypeScriptDrainFile is the Workers entrypoint of a TypeScript worker some
// environment places on Cloudflare Workers, under a Cron Trigger every
// minute, which its package holds beside main.ts, and which its bundle.ts
// bundles (D92).
const TypeScriptDrainFile = "drain.ts"

// The versions of the third-party packages main.ts imports beside Hono,
// which the API packages pin: pg, within the HTTP runtime's and the API
// packages' peer range, and the Cloud SQL Node connector the runtime's
// ./postgres entry loads, which only a server some environment places on
// Cloud SQL depends on, as only such a Go server links the Go connector.
const (
	pgVersion                = "8.23.0"
	cloudSQLConnectorPackage = "@google-cloud/cloud-sql-connector"
	cloudSQLConnectorVersion = "1.12.0"
)

// formulasBehavior is the behavior whose fields' sources a TypeScript
// server's formula evaluator runs (#1314).
const formulasBehavior = "Formulas"

// TelemetryPackages are the OpenTelemetry packages the HTTP runtime's
// ./telemetry entry imports, which every Bun server, job and worker
// depends on (D67): the runtime's optional peer dependencies, at the
// versions its tests run with.
var TelemetryPackages = map[string]string{
	"@opentelemetry/api":                         "1.9.1",
	"@opentelemetry/api-logs":                    "0.223.0",
	"@opentelemetry/context-async-hooks":         "2.12.0",
	"@opentelemetry/core":                        "2.12.0",
	"@opentelemetry/exporter-logs-otlp-proto":    "0.223.0",
	"@opentelemetry/exporter-metrics-otlp-proto": "0.223.0",
	"@opentelemetry/exporter-trace-otlp-proto":   "0.223.0",
	"@opentelemetry/resources":                   "2.12.0",
	"@opentelemetry/sdk-logs":                    "0.223.0",
	"@opentelemetry/sdk-metrics":                 "2.12.0",
	"@opentelemetry/sdk-trace":                   "2.12.0",
}

// WorkersTelemetryPackages are the OpenTelemetry packages the HTTP
// runtime's ./workers-telemetry entry imports beside TelemetryPackages,
// which a server or a job on Workers depends on too (D64, amended): it
// sends with OpenTelemetry's own protobuf serializer.
var WorkersTelemetryPackages = map[string]string{
	"@opentelemetry/otlp-transformer": "0.223.0",
}

// The GCS Node client the HTTP runtime's ./gcs entry imports, which the
// ./buckets entry imports for a connection on GCS, and which only a server
// whose APIs list a bucket depends on (D54): the release the runtime is
// checked against.
const (
	storagePackage = "@google-cloud/storage"
	storageNodeVer = "8.3.0"

	// redisClientPackage is the Redis client the HTTP runtime's ./redis
	// entry opens a memory store with, which a package depends on only when
	// an API it serves lists a store (D75), at redisClientVersion, the
	// runtime's pin.
	redisClientPackage = "@redis/client"
	redisClientVersion = "5.12.1"
)

// TypeScriptImplementation is where an API's TypeScript implementation
// lives (docs/stack-model.md, section 8.6).
type TypeScriptImplementation struct {
	// Dir is the package's directory, at the naming file's
	// [implementation_paths] typescript template.
	Dir string

	// Package is its npm name: its package.json's, or the scaffold's when
	// the scaffold writes it (ImplementationPackage).
	Package string
}

// TypeScriptAPIInput is one API a TypeScript server serves.
type TypeScriptAPIInput struct {
	// Output is the API's TypeScript package, with its Deps.
	Output *tsrestgen.APIOutput

	// Routes is the API's server output, whose routes the build checks
	// against the other APIs' (checkRoutes).
	Routes *apigen.APIOutput

	// Config is the API's EnvConfig: its derived fields and its callers
	// field. Nil when the API has none.
	Config *envgen.ConfigOutput

	// Implementation is where its implementation lives.
	Implementation TypeScriptImplementation

	// CORS is true when a site of the stack calls the API: its server then
	// answers CORS for the origins its CORS field lists (D55).
	CORS bool
}

// TypeScriptInput is what a TypeScript server's entrypoint is planned
// from.
type TypeScriptInput struct {
	// Stack is the stack's name; Server the server's name in the stack.
	Stack  string
	Server string

	// Dir is the package's directory, ServerDir.
	Dir string

	// OutputRoot is the root of the Bun workspace the package joins.
	OutputRoot string

	// DefaultOutputRoot is the output root whose Bun workspace the
	// project's own packages are members of, the implementations among
	// them (tsgen.DefaultOutputRoot). Under any other output root the
	// server builds against mirrors of the implementations its APIs serve,
	// which the build copies under the root's impl/ (D65; tsmirror.go).
	// Empty takes OutputRoot as the default.
	DefaultOutputRoot string

	// APIs are the APIs the server serves, sorted by service.
	APIs []TypeScriptAPIInput

	// Naming names the package and the runtime packages main.ts imports.
	Naming naming.Naming

	// RepositoryRoot is the Dockerfile's build context: the repository
	// root, or the naming file's [paths] build_context. Every directory the
	// image reads must lie under it, or no Dockerfile is written.
	RepositoryRoot string

	// ImplementationRoot is the root the naming file's
	// [implementation_paths] typescript template is relative to: the
	// repository root, the parent of the schemas root.
	ImplementationRoot string

	// Image is what the stack adds to the entrypoint's image, nil when it
	// adds nothing (D144).
	Image *ImageInput

	// PackageDirs are the directories of the workspace packages the
	// server depends on, by npm name: each API package, implementation
	// and SDK, which its image holds whole.
	PackageDirs map[string]string

	// ProviderDirs are the directories of directory-listed runtime provider
	// packages imported by the APIs the server serves (#608, #702).
	ProviderDirs []string

	// BoundProviders holds, by API service name, the runtime provider names
	// bound across all environments that build a bundle for this deployable
	// (#608, #702). When non-nil and Workers is true, listed providers of a
	// served API not present in BoundProviders[service] are pruned from
	// bundle.ts.
	BoundProviders map[string][]string

	// Paths are the naming file's [paths]: the image builds superscalar's
	// Node addon and the HTTP runtime's package from the checkouts they
	// name, which the workspace's root overrides the packages with.
	Paths naming.LocalPaths

	// CloudSQL are the DB services some environment of the stack connects
	// the server to with a Cloud SQL connector configuration. The server
	// depends on the Cloud SQL Node connector when one of them is a
	// database it connects to.
	CloudSQL []string

	// Job, when set, plans the entrypoint of a job of the one API in APIs
	// rather than a server's (D52): Server is then the job's deployable.
	Job *JobInput

	// Worker, when set, plans the entrypoint of a worker of the one API in
	// APIs (D53): Server is then the worker's deployable.
	Worker *WorkerInput

	// Workers is true when some environment of the stack places the server
	// on a platform whose artifact is a bundle, Cloudflare Workers (D64), or
	// runs it in workerd, on a managed host or in local development: its
	// package gets fetch.ts and bundle.ts beside main.ts, which stack
	// dev still runs on Bun; a job's gets scheduled.ts in place of
	// fetch.ts, for Cron Triggers, and a worker's drain.ts (D92).
	Workers bool

	// Deriver, when set, plans the entrypoint of a deriver of the one API
	// in APIs (D146): Server is then the deriver's deployable.
	Deriver *DeriverInput

	// App, when set, plans the entrypoint of an app of the one API in APIs
	// (D78, #654): Server is then the app's deployable.
	App *TypeScriptAppInput

	// EnvironmentSearch, when set, names the stack's search database and
	// source databases for environment-wide search (@stack({ search }), #740).
	EnvironmentSearch *EnvironmentSearchInput
}

// TypeScriptAppInput is the app a TypeScript app's entrypoint runs (D78, #654).
type TypeScriptAppInput struct {
	// Name is the app's @app class.
	Name string

	// Implementation is the app's package, the program the project writes at
	// the naming file's [implementation_paths] typescript_app template.
	Implementation TypeScriptImplementation
}

// TypeScriptApp is the app a TypeScript app's entrypoint runs (D78, #654):
// its @app class, its Parts interface in the API package, its npm package
// name, the import namespace main.ts imports it as, and its directory from
// the repository root.
type TypeScriptApp struct {
	tsrestgen.AppInfo
	Package string
	Module  string
	Dir     string

	// APIField is the config field of the http edge from the app to its
	// API's own server (#1394), empty for an app that does not call it.
	APIField string
}

// TypeScriptServer is a planned TypeScript entrypoint, what the templates
// read: a server's, a job's when Job is set, or a worker's when Worker is.
type TypeScriptServer struct {
	Stack   string
	Name    string
	Package string
	Naming  naming.Naming

	// Kind is "server", "job", "worker", "deriver" or "app".
	Kind string

	// Job is what a job's entrypoint runs, nil for a server and a worker
	// (D52).
	Job *Job

	// Deriver is what a deriver's entrypoint runs, nil for every other
	// (D146).
	Deriver *TypeScriptDeriver

	// Worker is what a worker's entrypoint runs, nil for a server and a
	// job (D53).
	Worker *TypeScriptWorker

	// App is what a TypeScript app's entrypoint runs, nil for every other
	// (D78, #654).
	App *TypeScriptApp

	// Workers is true for a server some environment places on Cloudflare
	// Workers, whose package holds fetch.ts and bundle.ts beside main.ts,
	// for a job some environment places on Cron Triggers, whose package
	// holds scheduled.ts and bundle.ts (D64), and for a worker some
	// environment places on Workers, whose package holds drain.ts and
	// bundle.ts (D92).
	Workers bool

	// SQLiteFieldKeys is whether an API's repositories on a sqlite-first
	// database open Encrypted<T> fields, whose keyring main.ts reads with
	// parseFieldKeys of the runtime's ./sqlite (D85, D182).
	SQLiteFieldKeys bool

	// RustVersion and BunVersion are the toolchain pins.
	RustVersion string
	BunVersion  string

	APIs      []*TypeScriptAPI
	Databases []*TypeScriptDatabase
	Clients   []*TypeScriptClient

	// Loopback is the server's loopback key, nil without one: a server
	// has one when it calls an API it serves itself whose operations have a
	// service clause (docs/stack-model.md, section 9.9). The shared wiring's
	// ts-loopback builds it, and each such client and service authenticator
	// takes it.
	Loopback *Loopback

	// Buckets are the buckets main.ts opens once, for every API that lists
	// it. With one, the package depends on GCS's Node client (D54).
	Buckets []*TypeScriptBucket

	// MemoryStores are the memory stores the entrypoint opens once, for
	// every API that lists it (D75). With one, the package depends on the
	// Redis client, which a Workers entry never imports: on Workers each
	// store is disabled.
	MemoryStores []*TypeScriptMemoryStore

	// CloudSQL are the databases, by service and sorted, that some
	// environment places on Cloud SQL. With one, the package depends on
	// the Cloud SQL Node connector; with none main.ts refuses a Cloud SQL
	// configuration.
	CloudSQL []string

	// Dependencies and DevDependencies are package.json's, sorted by name.
	Dependencies    []NpmDependency
	DevDependencies []NpmDependency

	// Rules is true when the entrypoint opens the repositories of a
	// database one of whose tables' fields are behaviors (D103), whose
	// orm.ts runs them through the behaviors' core's package
	// (Naming.RulesNpmPackage): the package depends on it, which the
	// workspace's root overrides with the checkout the naming file's
	// [paths] rules_typescript names, and a checkout's image builds its
	// WebAssembly module and emits its dist/.
	Rules bool

	// Formulas is the variable that holds the formula evaluator
	// (Naming.FormulasNpmPackage) when the entrypoint opens the
	// repositories of a database one of whose tables gives a Formulas
	// field its source (#1314): the entrypoint makes it once and opens
	// each such database's repositories with it, which settle a row's
	// sources in the write's transaction. The package then depends on the
	// evaluator's package, which the workspace's root overrides with the
	// checkout the naming file's [paths] formulas_typescript names. Empty
	// otherwise.
	//
	// FormulasIsolate is what a Workers entrypoint keeps the evaluator in
	// for its isolate, which makes it on the first use: fetch.ts,
	// scheduled.ts and drain.ts take Formulas from it where they build
	// Deps, at an isolate's first request or at each firing, so an isolate
	// instantiates the engine once. Empty for a server no environment
	// places on Workers.
	Formulas        string
	FormulasIsolate string

	// VersionGraphPool is the name the entrypoint imports the version-graph
	// package's pgPool as (Naming.VersionGraphNpmPackage's ./postgres
	// entry), which each graph's facade is built over, when an API the
	// server serves has a @graphOperations set (D138); empty otherwise. The
	// package then depends on the version-graph package.
	VersionGraphPool string

	// Docker is the Dockerfile's plan, nil when none is written, and
	// NoDocker says why.
	Docker   *TypeScriptDocker
	NoDocker string

	// Mirrors are the mirrors of the served APIs' implementations under
	// the output root, which the server builds against outside the default
	// output root (D65), one per API; none in the default one.
	Mirrors []*TypeScriptMirror

	// UnboundProviders are listed runtime provider packages of served APIs
	// that no Workers environment binds on any slot (#608, #702). bundle.ts
	// stubs out their imports from providers.ts so Node-only provider
	// dependencies are never bundled into Workers.
	UnboundProviders []UnboundProvider

	// EnvironmentSearch holds the stack-level environment search wiring when
	// the entrypoint serves or indexes environment-wide search (#740).
	EnvironmentSearch *TypeScriptEnvironmentSearch
}

// UnboundProvider is a runtime provider package listed in a served API's
// config that no bundle environment binds on any slot (#608, #702).
type UnboundProvider struct {
	// Name is the provider's name in its manifest.
	Name string
	// Import is the specifier written in providers.ts.
	Import string
	// RelDir is the provider package directory relative to the server
	// package directory (slash-separated) for directory-listed providers;
	// empty for npm-named providers.
	RelDir string
	// RelImporter is the API package's providers.ts path relative to the
	// server package directory (slash-separated), or empty when unknown.
	RelImporter string
}

// TypeScriptWorker is the worker a TypeScript worker's entrypoint runs
// (D53): its @worker class, the method of the API's Workers that handles a
// message, the queue it claims from, a class of Database, the API's
// database, its concurrency unless the environment sets one, and its grace.
// Definition is the name the database's TypeScript types export the
// queue's definition as, from Module, their ./queues entry, of Package.
type TypeScriptWorker struct {
	Name         string
	Method       string
	Queue        string
	Database     *TypeScriptDatabase
	Concurrency  int
	GraceSeconds int

	Definition string
	Module     string
	Package    string

	// Behavior is set for a @behaviorWorker (D103), whose entrypoint
	// (behavior_worker.ts.tmpl) runs each of the table's behavior queues
	// that QueuesFunc, the API package's export, builds over the
	// database's repositories, and builds no Deps or Workers, unless its
	// table's behaviors emit events (Behavior.Emits, D104), whose handlers
	// are the implementation's Workers methods: it then builds Deps and
	// calls createWorkers, as a worker's entrypoint does. Method is empty
	// then.
	Behavior   *apigen.BehaviorWorkerInfo
	QueuesFunc string

	// Handler is the API package's function a @worker of a runtime
	// piece's queue hands each message to (typescript_wiring.go): the
	// agent dispatcher's requests queue or the run requests queue
	// (dispatchAgentMessage, D183), the notifier's dispatch queue
	// (notifyMessage, D153), a @searchable declaration's queue
	// (indexSearchMessage, D155), which takes the runtime options too
	// (HandlerOptions), a @mentions declaration's queue
	// (tellMentionedMessage, #1348), which takes the message's id
	// (HandlerID). The entrypoint calls no createWorkers then. Empty
	// for a worker the implementation handles. Transcripts is set for the
	// dispatcher's requests queue, whose prune also deletes the
	// transcripts past their retention (agents.prune). Upkeep is set for
	// the notifier's dispatch queue, whose prune also asks every channel
	// adapter's health on its schedule and deletes the deliveries past
	// their retention (notifierUpkeepOf, #702).
	Handler        string
	HandlerOptions bool
	HandlerID      bool
	Transcripts    bool
	Upkeep         bool

	// EnvironmentCopy is set for a @searchable worker in a stack with
	// @stack({ search }) (#740): worker.ts / drain.ts pass it to
	// indexSearchMessage so rows copy into the stack's search database.
	EnvironmentCopy *TypeScriptEnvironmentCopy

	// MCP is true when @worker({ mcp: true }) opted in to wiring
	// Deps.agents.attachMcp(mcpBridge(router, ...)) inside worker.ts and
	// drain.ts (#793).
	MCP bool

	// MCPTasks is set for a worker of the @mcpTasks("work") queue
	// (#1106): worker.ts builds the API's router, as for mcp: true, and
	// hands each message to mcpTaskRunner, which runs the task's tool call
	// through mcpBridge(router) as the task's caller.
	MCPTasks bool

	// Imports is set for a worker of the @imports("work") queue (#820):
	// worker.ts builds the API's importers and hands each message to them,
	// which settles the lines of a part of an import.
	Imports bool

	// MCPDeliveries is set for a worker of the @mcpEvents("deliveries")
	// queue (#1106): worker.ts hands each message to the API's
	// mcpEventDeliverer, which POSTs it, signed, under the webhook target
	// policy, opening each subscription's secret with
	// MCPDeliveriesFieldKeys, the expression of the database's field keys.
	MCPDeliveries          bool
	MCPDeliveriesFieldKeys string

	// TenantScoped reports whether the worker's queue (or any of a behavior
	// worker's queues) carries a tenant_id column (#923): worker entrypoints
	// restore TenantContext via restoreWorkerTenantContext and withTenant
	// before invoking the handler.
	TenantScoped bool
}

// Messages names what a behavior worker's messages carry, for its main's
// comment (D103): its table's deadline, change, or deadline or change.
func (w *TypeScriptWorker) Messages() string {
	switch {
	case w == nil || w.Behavior == nil:
		return ""
	case w.Behavior.DeadlineQueue != "" && w.Behavior.ChangeQueue != "":
		return "deadline or change"
	case w.Behavior.ChangeQueue != "":
		return "change"
	}
	return "deadline"
}

// TypeScriptDeriver is the deriver a TypeScript deriver's entrypoint runs
// (D146): its @deriver class, the member of the API's Derivers that holds
// its methods, and the repositories of the API's database it pulls from
// and settles to, as the principal Subject and Permissions name.
type TypeScriptDeriver struct {
	tsrestgen.DeriverInfo

	// Database is the database whose repositories the deriver pulls and
	// settles through.
	Database *TypeScriptDatabase
}

// Sources are the tables a deriver of tables fills, each with the member
// of the database's repositories that holds its repository.
func (d *TypeScriptDeriver) Sources() []TypeScriptDerivedTable {
	out := make([]TypeScriptDerivedTable, 0, len(d.Schemas))
	for i, schema := range d.Schemas {
		if i < len(d.Repositories) {
			out = append(out, TypeScriptDerivedTable{Schema: schema, Repository: d.Repositories[i]})
		}
	}
	return out
}

// DerivedPermissions are the permissions a deriver of tables holds as a
// behavior caller: each Derived config's permission, which the core asks
// of a pull and a settle.
func (d *TypeScriptDeriver) DerivedPermissions() []string {
	var out []string
	for _, permission := range d.Permissions {
		if !slices.Contains(d.Schemas, permission) {
			out = append(out, permission)
		}
	}
	return out
}

// TypeScriptDerivedTable is a table a deriver of tables fills (D146).
type TypeScriptDerivedTable struct {
	Schema     string
	Repository string
}

// Background reports whether the entrypoint is a job's, a worker's or a
// deriver's, which serves no request: it mounts no routes, listens on no
// port, and verifies no end user or caller.
func (s *TypeScriptServer) Background() bool {
	return s.Job != nil || s.Worker != nil || s.Deriver != nil
}

// NpmDependency is a package.json dependency.
type NpmDependency struct {
	Name string
	Spec string
}

// TypeScriptAPI is a served API in main.ts.
type TypeScriptAPI struct {
	Service string

	// Module and Impl are the namespaces main.ts imports the API package
	// and its implementation as; Package and ImplPackage their npm names,
	// and ImplDir the implementation's directory from the repository root.
	Module      string
	Impl        string
	Package     string
	ImplPackage string
	ImplDir     string

	// Config, Deps, Implementations and Authenticate are the variables of
	// its config, its Deps, its implementations and its authenticator.
	// Config is empty when the API has no EnvConfig, and Authenticate when
	// no route needs an end user or the identity service establishes it.
	// ConfigLoader is the function of the API package that loads Config:
	// loadEnvConfig, or for a job or a worker of an API with a callers
	// field loadBackgroundEnvConfig, since a stack sets no callers field
	// for either (D65).
	Config          string
	ConfigLoader    string
	Deps            string
	Implementations string
	Authenticate    string

	// ManualRoutes is the variable of the handlers of its
	// @manualRouteRegistration operations, which the implementation's
	// createManualRoutes builds from Deps and the router mounts behind
	// each one's auth gate (D51); empty when it has none, and for a job or
	// a worker, which mounts no routes.
	ManualRoutes string

	// Identity is the variable of its identity service when it
	// authenticates with the identity runtime over the user model (D50),
	// empty otherwise, and IdentityField the identity config field the
	// service's config is read from (ir.IdentityConfigField).
	// WrapAuthenticate is the wrapper function passed to
	// RouterOptions.wrapAuthenticate (and applied around
	// identityAuthenticator for wired runtime routes) when an identity API
	// also wires grants, teams, or provider caller keys (#605, #702).
	Identity         string
	IdentityField    string
	WrapAuthenticate string
	// IdentityVerifier is true when the API's @userSessions({
	// emailConfirmation }) (#815) sends its code through the notifier Deps
	// holds, which the identity service takes as its verifier.
	IdentityVerifier bool
	// IdentitySignIn is true when the project's auth provider signs its
	// users in (#1323): the identity service takes the API module's
	// externalSignIn over the environment as its signIn.
	IdentitySignIn bool
	// IdentityPushDevices is true when the API's database declares
	// @notifier("pushDevices") (#932), so session revocation revokes bound devices.
	IdentityPushDevices bool

	// Callers is its callers field, which serviceAuthenticator reads, when
	// an operation has a service clause (D37), and Loopback the variable of
	// the server's loopback key, which that authenticator accepts beside
	// the field, when the server has one (section 9.9).
	Callers  string
	Loopback string

	// CORS is the variable of the origins its CORS field lists, which
	// loadCors reads, and CORSField that field, when a site of the stack
	// calls it (D55); both empty otherwise.
	CORS      string
	CORSField string

	// Database is the pool Deps.db holds, nil without one.
	Database *TypeScriptDatabase

	// Agents is true when Deps holds the agent dispatcher (D158, D183),
	// which the implementation's createAgentOptions gives its options
	// (AgentOptions, their variable), and a server's MCP endpoint holds
	// its calls to a run's autonomy (agents.mcpGate).
	Agents       bool
	AgentOptions string

	// The runtime pieces the API package's runtime.ts wires
	// (typescript_wiring.go): Runtime is true when it has any, and the
	// entrypoint builds Deps but them as DepsBase, asks the
	// implementation for the runtime options (RuntimeOptions, their
	// variable) and builds Deps with withRuntime. A server mounts their
	// routes beside the router (RuntimeRoutes, the handler's variable) and
	// serves their MCP tools on the API's endpoint (RuntimeMCP).
	// Providers is true when Deps holds the runtime providers (D159),
	// which providersOf reads from the config. Grants and AccessLog wrap
	// the router's authenticator in grantAuthenticator and give it the
	// access log (D156).
	Runtime        bool
	DepsBase       string
	RuntimeOptions string
	// MCPEventBridge is true when the notifier's bridge fans webhooks
	// out: the runtime options take mcpEvents.subscriberPrincipal from
	// the implementation's mcpEventSubscriberPrincipal (#1106).
	MCPEventBridge bool
	RuntimeRoutes  string
	RuntimeMCP     bool
	// EnvironmentSearch holds the stack-level environment search wiring for
	// this API's search routes and MCP search tool (#740).
	EnvironmentSearch *TypeScriptEnvironmentSearch
	Providers         bool
	Grants            bool
	AccessLog         bool
	// Teams wraps the router's authenticator in teamAuthenticator, which
	// puts a caller's teams on its principal (#735).
	Teams bool
	// ShareLinks wraps the router's authenticator in shareLinkAuthenticator,
	// which resolves the Share-Link header (#1360). LinksAlone is true where
	// that is the whole of it: an API whose routes establish no end user.
	ShareLinks bool
	LinksAlone bool
	// SingleflightAuthCacheMs configures optional short-TTL singleflight
	// coalescing on teamAuthenticator (#927). 0 disables caching.
	SingleflightAuthCacheMs int
	// SubscriptionsDrainJitterMs is outputs.api.subscriptions.drainJitterMs (#927).
	SubscriptionsDrainJitterMs int
	// MultiplexWebSocket is outputs.api.subscriptions.multiplexWebSocket (#927).
	MultiplexWebSocket string
	// SubscriptionsSSEDisabled is true when outputs.api.subscriptions.sse is false (#927).
	SubscriptionsSSEDisabled bool
	// SubscriptionsMaxQueueFrames and SubscriptionsMaxQueueBytes are
	// outputs.api.subscriptions' slow-consumer bounds (#927), 0 for the
	// runtime's default.
	SubscriptionsMaxQueueFrames int
	SubscriptionsMaxQueueBytes  int

	// Moderation wraps the router's authenticator in moderationAuthenticator,
	// enforcing active bans and timeouts at the identity seam (#931).
	Moderation bool

	// ModerationService gives the router the API package's moderation
	// service, which its @moderationOperations routes run through (#931).
	ModerationService bool
	// WebhookEndpoints gives the router the API package's
	// webhookEndpointService, over the database and the field keys of its
	// event store, which its @webhookEndpointOperations routes run through
	// (#821).
	WebhookEndpoints bool

	// ErasureService gives the router the API package's erasure service,
	// which its @erasureOperations routes run through (#926).
	ErasureService bool

	// CallerKeys is true when a provider the API's config lists calls the
	// app with its key (#744): the router's authenticator is the API
	// package's callerAuthenticator, outermost, around the grants' or the
	// implementation's.
	CallerKeys bool

	// MCP is true when the server serves the API's MCP endpoint (D81).
	MCP bool

	// Router is the variable holding the built Hono router when the server
	// attaches its in-process MCP bridge to Deps.agents (Agents && MCP);
	// empty otherwise so the router is mounted directly.
	Router string

	// ORM is whether Deps.orm holds the repositories of Database (D79),
	// which the entrypoint builds over its pool with Database.ORM.
	ORM bool

	// ORMFieldKeys is the expression of the API's config that holds the
	// keys of Database's Encrypted<T> fields, which the repositories open
	// with (D85); empty for a database without one.
	ORMFieldKeys string

	// Formulas is the server's formula evaluator, TypeScriptServer.Formulas,
	// when Database has a table whose Formulas field gives its source
	// (#1314), which the repositories open with; empty otherwise.
	// FormulasSubject is who they settle as: the API as a behavior worker
	// of its is named (ir.BehaviorWorkerSubject), the behavior in the
	// worker's place, to whom each settle gives the permission its table's
	// config names.
	Formulas        string
	FormulasSubject string

	// Behaviors is true when the API serves a table's behavior operations
	// (D103) or has an operation marked @tableOperation (D106), which its
	// router runs through Deps.orm: main.ts hands the router the
	// repositories as RouterOptions.orm. False for a job's, a worker's and
	// a deriver's API, which mount no routes.
	Behaviors bool

	// Graphs are the version graphs whose operations the API serves
	// (D138): main.ts hands the router each one's facade, the one Deps
	// holds, as RouterOptions.graphs. None for a job's, a worker's and a
	// deriver's API.
	Graphs []TypeScriptGraphUse

	// DepsGraphs are the version graphs of Database, whose facades Deps
	// holds (#1033): every entrypoint builds each over Database's pool, as
	// Deps.graphs.
	DepsGraphs []TypeScriptGraphUse

	// AttachmentsBucket is the member of Deps that holds the bucket the
	// API's file operations sign a URL of (#723): main.ts hands it to the
	// router as RouterOptions.attachmentsBucket. Empty for an API that
	// serves none, and for a job's, a worker's and a deriver's.
	AttachmentsBucket string

	// Imports is true when the API declares an @importer class (#820) and
	// the entrypoint builds its router, which takes RouterOptions.imports.
	Imports bool

	// Triage is true when the API serves the inbound path's triage
	// (#746): main.ts hands Deps.inbound to the router as
	// RouterOptions.inbound. False for an API that serves none, and for a
	// job's, a worker's and a deriver's.
	Triage bool

	// Subscriptions is the variable of the SubscriptionHub backed by Postgres
	// LISTEN for this API's @subscribable operations (#696), passed as
	// RouterOptions.subscriptions. Empty when the API has no subscribable routes
	// or is a background entrypoint.
	Subscriptions string

	// onWorkers is true for the copy of the API fetch.ts builds Deps of
	// (OnWorkers): a Worker holds no subscription hub.
	onWorkers bool

	// Calls are Deps' clients.
	Calls []TypeScriptCall

	// Buckets are Deps' buckets (D54).
	Buckets []TypeScriptBucketUse

	// MemoryStores are Deps' memory stores, and RateLimitStore the one its
	// @rateLimit routes count in, nil for none (D75).
	MemoryStores   []TypeScriptMemoryStoreUse
	RateLimitStore *TypeScriptMemoryStore

	// MinClientVersions is the expression of its config that holds the
	// oldest version of each client it serves, which its router options
	// carry (D143); empty for an API whose config does not say
	// clientVersions.
	MinClientVersions string

	// IdempotencyStore is the expression that builds the store of its
	// @idempotent operations' keys over its database, on the table the API
	// package names, which its router options carry (D140); empty for an
	// API with none.
	IdempotencyStore string

	// Secrets are the Secret<T> fields of its config, which a Worker binds
	// as Secrets Store secrets and fetch.ts awaits per isolate (D64), and
	// OptionalSecrets those of them that are optional, whose binding the
	// Worker may lack (#702).
	Secrets         []string
	OptionalSecrets []string

	// MCPConfirmationKey is the expression of its config that holds the key
	// its MCP endpoint signs confirmations with, which its router is built
	// with (D93); empty for an API whose endpoint serves no tool that asks.
	// MCPConfirmationStore is the memory store it claims confirmation nonces
	// in across replicas (#668), nil for the in-process fallback.
	MCPConfirmationKey   string
	MCPConfirmationStore *TypeScriptMemoryStore

	// MCPTaskStore and MCPEventStore are the expressions that build its
	// MCP endpoint's durable task and event sets over its database
	// (#1106), which its router options carry as mcp.tasks and mcp.events;
	// empty for an API whose database declares no @mcpTasks or
	// @mcpEvents tables, or whose endpoint serves no task tool or event.
	// MCPEventHub is the hub of its database's change notices, which
	// wakes an events/stream when another replica publishes; empty on
	// Workers.
	// MCPEventStore is the database variable the event set is built over,
	// and MCPEventFieldKeys the expression of the keys its subscriptions'
	// secrets are sealed with, empty for none.
	MCPTaskStore      string
	MCPEventStore     string
	MCPEventHub       string
	MCPEventFieldKeys string
	// MCPEventWebhooks is true when its event store fans webhooks out,
	// whose subscribers the server narrows to what they hold now
	// (mcpEventSubscribers: the implementation's mcpEventSubscriberPrincipal,
	// or the identity store's user).
	MCPEventWebhooks bool

	// Row-level multi-tenancy (#923): populated when the API or its database
	// enables tenancy and the entrypoint builds a router.
	HasTenancy bool
	// RouterResolvesTenant: the API's router runs the tenant middleware
	// (its schema has a tenancy block), so it exports the multiplexed
	// socket's multiplexTenantResolver.
	RouterResolvesTenant      bool
	TenancyMode               string
	FailClosedOnUnknownHost   bool
	TenancyIssuerClaim        string
	TenantTable               string
	TenantRepository          string
	TenantHostField           string
	TenantHostColumn          string
	TenantKeyField            string
	TenantKeyColumn           string
	TenantKeyIsUUID           bool
	DefaultTenantLookupFromDB bool
	TenancyOptionsVar         string
}

// TypeScriptCall is a client in an API's Deps.
type TypeScriptCall struct {
	Field  string
	Client *TypeScriptClient
}

// TypeScriptBucketUse is a bucket in an API's Deps.
type TypeScriptBucketUse struct {
	Field  string
	Bucket *TypeScriptBucket

	// ContentAddressed is true for a bucket Deps holds as a content
	// bucket, which puts at most MaxBytes (D142).
	ContentAddressed bool
	MaxBytes         int64
}

// TypeScriptBucket is a bucket main.ts opens once, for every API that
// lists it (D54).
type TypeScriptBucket struct {
	Service string
	Var     string

	// From is the expression that reads the bucket's connection from the
	// first listing API's config, and Field the config field it reads.
	From  string
	Field string
}

// TypeScriptMemoryStoreUse is a memory store in an API's Deps.
type TypeScriptMemoryStoreUse struct {
	Field string
	Store *TypeScriptMemoryStore
}

// TypeScriptMemoryStore is a memory store the entrypoint opens once, for
// every API that lists it (D75): from the first listing API's config
// field, on Redis, or disabled when the field is unset or the connection
// is refused.
type TypeScriptMemoryStore struct {
	Service string
	Var     string

	// From is the expression that reads the store's connection from the
	// first listing API's config, and Field the config field it reads.
	From  string
	Field string
}

// TypeScriptDatabase is a database the server opens once, for every API on
// it: a pg Pool, or for a database whose DB service lists sqlite first the
// SQLite file its sqlite: URL names (D64).
type TypeScriptDatabase struct {
	Service string
	Var     string

	// SQLite is true for a database whose DB service lists sqlite first:
	// the entrypoint opens it with openSqlite, and Deps.db is a
	// SqlDatabase.
	SQLite bool

	// Field is the derived config field the connection is read from, and
	// From the expression that reads it from the first API's config.
	// LoadFromEnv is true when the entrypoint reads Field directly via
	// loadDatabase(Field) rather than from an API's EnvConfig (#740).
	Field       string
	From        string
	LoadFromEnv bool

	// SubscriptionsHub and SubscriptionsListener are the hub and dedicated
	// Postgres LISTEN listener variables created when at least one served API
	// on this database has @subscribable operations (#696). A SQLite file's
	// hub has no listener: its commits reach the hub in the process (#891).
	SubscriptionsHub      string
	SubscriptionsListener string

	// SubscriptionsStore is the memory store SubscriptionsHub shares its
	// notices through with the server's other replicas (#696): the
	// rateLimitStore of the first API on the hub that lists a memory
	// store, else its first listed store; nil when none lists one, and in
	// a Workers entry, which holds no hub. SubscriptionsDetach is the
	// variable of the bridge's detach.
	SubscriptionsStore  *TypeScriptMemoryStore
	SubscriptionsDetach string

	// Signals is true when a table of the database composes a behavior
	// that declares signals (D77's primitive 2): with SubscriptionsHub set,
	// a server opens the repositories of every API on the database with
	// onBehaviorSignals publishing them to the hub (#1169).
	Signals bool

	// Store is the variable of the identity store over the pool when an
	// API on the database authenticates with the identity runtime (D50),
	// empty otherwise. Descriptor is the name main.ts imports the
	// database's identity descriptor as, from DescriptorModule, an entry of
	// its TypeScript types package, DescriptorPackage.
	Store             string
	Descriptor        string
	DescriptorModule  string
	DescriptorPackage string

	// ORM is the name the entrypoint imports createOrm of the database's
	// repositories as (D79), from ORMModule, the ./orm entry of its
	// TypeScript types package, ORMPackage, or for a sqlite-first database
	// its ./orm/sqlite entry, whose createOrm opens them over the SQLite
	// file under Bun and the D1 binding on Workers (D182), when an API on
	// the database holds them in Deps.orm; empty otherwise.
	ORM        string
	ORMModule  string
	ORMPackage string

	// EnvironmentSearch is the identifier main.ts/worker.ts imports the
	// search database's exported environmentSearch definition as (#740).
	EnvironmentSearch string

	// Graphs are the facades of the database's version graphs the
	// entrypoint imports (D138), from the ./versiongraph entry of its
	// TypeScript types package, each once.
	Graphs []*TypeScriptGraph
}

// TypeScriptClient is an SDK client of an API called, built once for
// every API that calls it, by the function Constructor names.
type TypeScriptClient struct {
	Service     string
	Var         string
	Constructor string
	Module      string
	Package     string
	Class       string

	// From is the expression that reads the callee's endpoint from the
	// first calling API's config, and Field the config field it reads.
	From  string
	Field string

	// InProcess is set on a server on Workers for a callee the server
	// serves itself: fetch.ts hands the client's requests to its own app,
	// since the call stays in process and its endpoint names no binding
	// (D64, section 18.2).
	InProcess bool

	// Loopback is true when the callee is an API the server serves itself
	// whose operations have a service clause: the client then sends the
	// server's loopback credential when its endpoint carries none.
	Loopback bool
}

// TypeScriptDocker is a TypeScript server's Dockerfile plan. Paths are
// relative to the build context, slash-separated.
type TypeScriptDocker struct {
	// Dockerfile is the Dockerfile's path, Context the package's directory
	// and Workspace the output root, the Bun workspace's root.
	Dockerfile string
	Context    string
	Workspace  string

	// ScalarTypeScript is superscalar's TypeScript binding, whose native/
	// directory the addon goes in, and ScalarWorkspace the Cargo
	// workspace that holds the binding and its napi crate.
	ScalarTypeScript string
	ScalarWorkspace  string

	// HTTPRuntime is the HTTP runtime's TypeScript package, and
	// ScalarLink the binding's path from its node_modules, where the
	// runtime's own build resolves superscalar.
	HTTPRuntime string
	ScalarLink  string

	// Rules is where the rules stage builds the behaviors' core's
	// WebAssembly module from, nil when the entrypoint opens the
	// repositories of no database whose fields are behaviors (D103).
	Rules *tsRulesDocker

	// VersionGraph is where the versiongraph stage builds the
	// version-graph core's WebAssembly module from, nil when the server
	// serves no version graph's operations (D138).
	VersionGraph *tsVersionGraphDocker

	// Formulas is the formula evaluator's npm package (#1314), whose
	// dist/ the build stage emits, when the entrypoint makes the
	// evaluator; empty otherwise.
	Formulas string

	// Runtime are the directories the image copies from the build stage:
	// the workspace's root, then every package the server reaches outside
	// it, each with the node_modules the install linked into it.
	Runtime []string

	// Providers are directory-listed runtime provider packages whose
	// node_modules gets a fallback symlink to the server's HTTP runtime copy
	// in Dockerfile when their package.json omits it (#608, #702).
	Providers []tsProviderDocker

	// Image is what the stack adds to the image, nil when it adds
	// nothing (D144).
	Image *Image

	// Include are the paths the build context holds, and Exclude the
	// paths under them it leaves out: what a checkout builds, which the
	// image builds again.
	Include []string
	Exclude []string
}

// tsProviderDocker describes one directory-listed runtime provider package
// for Dockerfile's fallback link to the HTTP runtime (#608, #702).
type tsProviderDocker struct {
	Dir             string
	RuntimeScopeDir string
	RuntimeLink     string
}

// tsRulesDocker is the behaviors' core's npm package (D103), TypeScript,
// whose dist/ the build stage emits with the WebAssembly module the rules
// stage builds in it, from the engine's Cargo workspace, Workspace, which
// holds the core's crates, and the crates it reaches by path, Crates; or,
// when the checkout pins a prebuilt rules family its sources key, Prebuilt,
// fetches from that prerelease (D82, #657).
type tsRulesDocker struct {
	TypeScript string
	Workspace  string
	Crates     []string
	Prebuilt   *tsRulesPrebuilt
}

// RulesModule is the WebAssembly module of the behaviors' core, which the
// package's index.js loads from its dist/.
const RulesModule = "superschematic_rules_wasm.wasm"

// Module is RulesModule, for the template.
func (d *tsRulesDocker) Module() string { return RulesModule }

// tsVersionGraphDocker is the version-graph runtime's npm package (D138),
// TypeScript, whose dist/ the build stage emits with the WebAssembly
// module the versiongraph stage builds in it, from the version-graph
// core's crate beside the package, Crate, which reaches no crate by path.
type tsVersionGraphDocker struct {
	TypeScript string
	Crate      string
}

// VersionGraphModule is the WebAssembly module of the version-graph core,
// which the package's index.js loads from its dist/.
const VersionGraphModule = "superschematic_versiongraph.wasm"

// Module is VersionGraphModule, for the template.
func (d *tsVersionGraphDocker) Module() string { return VersionGraphModule }

// SuperscalarModule is superscalar's WebAssembly module, which its workerd
// build imports, and FormulasModule the formula evaluator's engine (#1314),
// which its package's workerd entry imports.
const (
	SuperscalarModule = "superscalar_wasm_bg.wasm"
	FormulasModule    = "superschematic_formulas_quickjs.wasm"
)

// TypeScriptBundleModule is a WebAssembly module a Workers bundle carries
// beside superscalar's, as bundle.ts names it: its file name, the constant
// that holds it, the variable that holds where the bundle's import found
// it, and whose it is, as a sentence says it.
type TypeScriptBundleModule struct {
	File, Const, Var, Owner string
}

// BundleModules are the WebAssembly modules the server's Workers bundle
// carries beside superscalar's, in the order bundle.ts names them: the
// behaviors' core's (D103, #600), the version graph core's (D138, #592)
// and the formula evaluator's engine (#1314), each only for a server that
// runs it.
func (s *TypeScriptServer) BundleModules() []TypeScriptBundleModule {
	var out []TypeScriptBundleModule
	if s.Rules {
		out = append(out, TypeScriptBundleModule{File: RulesModule, Const: "RULES_WASM", Var: "rulesWasm", Owner: "the behaviors' core's"})
	}
	if s.VersionGraphPool != "" {
		out = append(out, TypeScriptBundleModule{File: VersionGraphModule, Const: "VERSIONGRAPH_WASM", Var: "versionGraphWasm", Owner: "the version graph core's"})
	}
	if s.Formulas != "" {
		out = append(out, TypeScriptBundleModule{File: FormulasModule, Const: "FORMULAS_WASM", Var: "formulasWasm", Owner: "the formula evaluator's"})
	}
	return out
}

// BundleModuleFiles are the file names of every WebAssembly module a bundle
// of the server's Workers entrypoint imports, each as `./<name>`:
// superscalar's, then each of BundleModules'.
func (s *TypeScriptServer) BundleModuleFiles() []string {
	files := []string{SuperscalarModule}
	for _, m := range s.BundleModules() {
		files = append(files, m.File)
	}
	return files
}

// BundleModuleOwners is whose WebAssembly modules the bundle carries, as
// bundle.ts refuses any other: superscalar's, and each of BundleModules'.
func (s *TypeScriptServer) BundleModuleOwners() string {
	owners := []string{"superscalar's"}
	for _, m := range s.BundleModules() {
		owners = append(owners, m.Owner)
	}
	return joinNames(owners)
}

// BundleFileConsts are bundle.ts's constants of the bundle's files, as an
// array's elements: the main module, its source map, superscalar's module
// and each of BundleModules'.
func (s *TypeScriptServer) BundleFileConsts() string {
	return strings.Join(s.bundleFileConsts(), ", ")
}

// BundleFileNames is the bundle's files as bundle.ts's message lists them
// when Bun.build wrote another: each constant interpolated.
func (s *TypeScriptServer) BundleFileNames() string {
	consts := s.bundleFileConsts()
	for i, c := range consts {
		consts[i] = "${" + c + "}"
	}
	return joinNames(consts)
}

func (s *TypeScriptServer) bundleFileConsts() []string {
	consts := []string{"MAIN", "SOURCE_MAP", "WASM"}
	for _, m := range s.BundleModules() {
		consts = append(consts, m.Const)
	}
	return consts
}

// tsReserved are the names main.ts declares or imports beside the served
// APIs' own: an API, database or client never takes one.
var tsReserved = []string{
	"Hono", "createLogger", "serviceAuthenticator", "serviceCredentialFor", "errorHandler", "notFoundHandler",
	"connectPostgres", "ping", "Pool", "Database", "Service", "DEFAULT_PORT", "SHUTDOWN_TIMEOUT_MS",
	"READINESS_TIMEOUT_MS", "BunServer", "BunRuntime", "Dependency", "logger", "exitCodes", "main",
	"listenPort", "configure", "construct", "connect", "drain", "app", "draining", "dependencies", "bun",
	"server", "stopping", "shutdown", "port", "process", "openBucket", "contentBucket",
	"parseIdentityConfigJSON", "postgresIdentityStore", "sqlDatabaseIdentityStore", "d1IdentityStore", "IdentityConfig", "identityConfig",
	"loadCors", "corsHandler", "corsMethods", "matchOperations", "handle",
	"run", "jobs", "workers", "queue", "stop", "signal", "started", "concurrency", "pools",
	"postgresQueue", "runWorker", "workerConcurrency", "loopbackServiceAuth", "Loopback",
	"openSqlite", "sqliteFile", "SqliteDatabase", "pingSqlDatabase", "openDatabase", "DatabaseConnection",
	"d1Database", "SqlDatabase", "unavailable",
	// fetch.ts's, the Workers entrypoint's (D64).
	"env", "build", "perIsolate", "requestIP", "stackEnvOf", "stackEnvWithSecrets", "binding", "serviceFetch",
	"workerdServiceCredential", "workerdServiceKeys",
	"openR2Bucket", "openDurableObjectMemoryStore", "openWorkersMemoryStore", "bindingName", "values", "bindings", "Handle",
	// scheduled.ts's, a job's on Cron Triggers (D64).
	"ScheduledController", "TIMEOUT_MS", "TRIES", "tryOnce", "untilAborted", "controller", "attempt", "last",
	"timer", "deadline", "failure",
	// A database on Hyperdrive's, and drain.ts's, a worker's on Workers (D92).
	"hyperdrivePool", "workersPostgresPool", "withHyperdrive", "hyperdriveDatabase", "pingPool", "respond", "GRACE_MS",
	"drainSeconds", "workerDrainSeconds", "tickSeconds", "workerTickSeconds", "scheduleSelfWake", "firing",
	"Authenticator", "Principal", "Logger", "cloudSqlSocket", "loadDatabase", "principal", "alive", "stopped",
	// A deriver's of tables (D146).
	"derivers", "deriver", "runDeriver", "inProcess", "DerivationAnswer", "DerivationItem", "answer", "item",
	"deriving", "DerivedTable", "table",
	// An app's (D78, #654).
	"addr", "parts", "authenticateService",
	// The formula evaluator's (#1314).
	"openFormulaEvaluator", "stripTypeScriptTypes",
}

// PlanTypeScript plans the entrypoint of one TypeScript server. It refuses
// a server whose APIs register one method and path between them, since one
// app answers each once, and an API whose config holds no field for a
// database or a callee its Deps needs. With in.Job it plans a job's
// entrypoint instead (D52), and with in.Worker a worker's (D53): one API,
// whose Deps it builds as a server does, and no routes.
func PlanTypeScript(in TypeScriptInput) (*TypeScriptServer, error) {
	n := in.Naming.OrDefault()
	s := &TypeScriptServer{
		Stack:       in.Stack,
		Name:        in.Server,
		Package:     n.NpmServerPackage(in.Stack, in.Server),
		Naming:      n,
		Kind:        "server",
		RustVersion: RustVersion,
		BunVersion:  BunVersion,
	}
	switch {
	case in.Job != nil:
		if len(in.APIs) != 1 {
			return nil, fmt.Errorf("stack %s: job %s runs a job of %d APIs; a job belongs to one", in.Stack, in.Server, len(in.APIs))
		}
		o := in.APIs[0].Output
		i := slices.IndexFunc(o.Jobs, func(j tsrestgen.JobInfo) bool { return j.Name == in.Job.Name })
		if i < 0 {
			return nil, fmt.Errorf("stack %s: job %s runs %s of %s, which declares no such job", in.Stack, in.Server, in.Job.Name, o.SchemaName)
		}
		s.Kind = "job"
		s.Job = &Job{Name: o.Jobs[i].Name, Method: o.Jobs[i].Method, TimeoutSeconds: in.Job.TimeoutSeconds, Tries: in.Job.Retries + 1}
		if s.Job.TimeoutSeconds <= 0 {
			s.Job.TimeoutSeconds = ir.DefaultJobTimeoutSeconds
		}
	case in.Worker != nil:
		if len(in.APIs) != 1 {
			return nil, fmt.Errorf("stack %s: worker %s runs a worker of %d APIs; a worker belongs to one", in.Stack, in.Server, len(in.APIs))
		}
		o := in.APIs[0].Output
		i := slices.IndexFunc(o.Workers, func(w tsrestgen.WorkerInfo) bool { return w.Name == in.Worker.Name })
		if i < 0 {
			return nil, fmt.Errorf("stack %s: worker %s runs %s of %s, which declares no such worker", in.Stack, in.Server, in.Worker.Name, o.SchemaName)
		}
		w := o.Workers[i]
		if o.Deps.Database == "" {
			return nil, fmt.Errorf("stack %s: worker %s of %s claims queue %s, and %s connects to no database", in.Stack, in.Server, o.SchemaName, w.Queue, o.SchemaName)
		}
		if o.Deps.DatabaseTypesPackage == "" {
			return nil, fmt.Errorf("stack %s: worker %s of %s claims queue %s of %s, whose TypeScript types export no queue definitions", in.Stack, in.Server, o.SchemaName, w.Queue, o.Deps.Database)
		}
		grace := in.Worker.GraceSeconds
		if grace <= 0 {
			grace = ir.DefaultWorkerGraceSeconds
		}
		if w.MCP && (!o.HasAgents() || o.MCP == nil) {
			return nil, fmt.Errorf("stack %s: worker %s of %s sets mcp: true, which requires @agents and outputs.api.mcp on %s (#793)", in.Stack, in.Server, o.SchemaName, o.SchemaName)
		}
		tenantScoped := w.Behavior != nil && (w.Behavior.DeadlineTenantScoped || w.Behavior.ChangeTenantScoped || w.Behavior.EventTenantScoped)
		if r := in.APIs[0].Routes; r != nil {
			if ri := slices.IndexFunc(r.Workers, func(rw apigen.WorkerInfo) bool { return rw.Name == w.Name }); ri >= 0 {
				rw := r.Workers[ri]
				if rw.TenantScoped {
					tenantScoped = true
				}
				if rw.Behavior != nil && (rw.Behavior.DeadlineTenantScoped || rw.Behavior.ChangeTenantScoped || rw.Behavior.EventTenantScoped) {
					tenantScoped = true
				}
			}
		}
		s.Kind = "worker"
		s.Worker = &TypeScriptWorker{
			Name:         w.Name,
			Method:       w.Method,
			Queue:        w.Queue,
			Concurrency:  w.Concurrency,
			GraceSeconds: grace,
			Definition:   tsgen.QueueConst(w.Queue),
			Module:       o.Deps.DatabaseTypesPackage + tsgen.QueuesEntry,
			Package:      o.Deps.DatabaseTypesPackage,
			MCP:          w.MCP,
			TenantScoped: tenantScoped,
		}
		// A runtime piece's queue: its handler takes each message.
		s.Worker.planRuntimeHandler(o, w)
		if s.Worker.MCPTasks {
			if !o.DurableMCPTasks() {
				return nil, fmt.Errorf("stack %s: worker %s of %s claims %s, the @mcpTasks(\"work\") queue of %s, and %s's MCP endpoint serves no @mcp({ task }) tool whose tasks it would run; turn outputs.api.mcp on and give an operation a task, or drop the worker (#1106)", in.Stack, in.Server, o.SchemaName, w.Queue, o.Deps.Database, o.SchemaName)
			}
			if in.Workers {
				return nil, fmt.Errorf("stack %s: worker %s of %s claims %s, the @mcpTasks(\"work\") queue, whose durable MCP tasks a Workers drain does not run yet; run the worker in a container (#1106)", in.Stack, in.Server, o.SchemaName, w.Queue)
			}
		}
		if s.Worker.Imports {
			if !o.HasImporters() {
				return nil, fmt.Errorf("stack %s: worker %s of %s claims %s, the @imports(\"work\") queue of %s, and %s declares no @importer whose lines it would settle; claim it with a worker of the API that declares them (#820)", in.Stack, in.Server, o.SchemaName, w.Queue, o.Deps.Database, o.SchemaName)
			}
			if in.Workers {
				return nil, fmt.Errorf("stack %s: worker %s of %s claims %s, the @imports(\"work\") queue, whose lines each run in an interactive transaction, which a Workers drain does not settle yet; run the worker in a container (#820)", in.Stack, in.Server, o.SchemaName, w.Queue)
			}
		}
		if s.Worker.MCPDeliveries {
			if !o.WebhookMCPEvents() {
				return nil, fmt.Errorf("stack %s: worker %s of %s claims %s, the @mcpEvents(\"deliveries\") queue of %s, and %s's MCP endpoint serves no event with webhook delivery over %s's @mcpEvents(\"log\") and @mcpEvents(\"subscriptions\"); give an event modes: [webhook], or drop the worker (#1106)", in.Stack, in.Server, o.SchemaName, w.Queue, o.Deps.Database, o.SchemaName, o.Deps.Database)
			}
			if in.Workers {
				// postWebhook connects over node:http with a checked lookup,
				// which a Worker has not.
				return nil, fmt.Errorf("stack %s: worker %s of %s claims %s, the @mcpEvents(\"deliveries\") queue, whose webhook POSTs a Workers drain does not send; run the worker in a container (#1106)", in.Stack, in.Server, o.SchemaName, w.Queue)
			}
		}
		if w.Behavior != nil {
			// A behavior worker runs its table's deadlines and changes
			// through the repositories, claimed over the pool, or over the
			// SQLite file or the D1 binding (D103, #702).
			if !o.DepsORM() {
				return nil, fmt.Errorf("stack %s: worker %s runs %s of %s, a behavior worker (D103), which runs %s through the repositories %s's TypeScript types export, and %s has none; enable outputs.types.typescript in %s's config", in.Stack, in.Server, w.Name, o.SchemaName, w.Behavior.Runs(), o.Deps.Database, o.SchemaName, o.Deps.Database)
			}
			s.Worker.Behavior = w.Behavior
			s.Worker.QueuesFunc = w.QueuesFunc()
		}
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
		s.Deriver = &TypeScriptDeriver{DeriverInfo: *d}
	case in.App != nil:
		if len(in.APIs) != 1 {
			return nil, fmt.Errorf("stack %s: app %s runs an app of %d APIs; an app belongs to one", in.Stack, in.Server, len(in.APIs))
		}
		o := in.APIs[0].Output
		info := o.App(in.App.Name)
		if info == nil {
			return nil, fmt.Errorf("stack %s: app %s runs %s of %s, which declares no such @app", in.Stack, in.Server, in.App.Name, o.SchemaName)
		}
		s.Kind = "app"
		s.Package = n.NpmAppPackage(in.Stack, in.Server)
		s.App = &TypeScriptApp{AppInfo: *info, Package: in.App.Implementation.Package, APIField: ownAPIField(info.CallsAPI, o.SchemaName, in.Naming)}
		if in.ImplementationRoot != "" {
			if rel, err := filepath.Rel(in.ImplementationRoot, in.App.Implementation.Dir); err == nil {
				s.App.Dir = filepath.ToSlash(rel)
			}
		}
	case len(in.APIs) == 0:
		return nil, fmt.Errorf("stack %s: server %s serves no API", in.Stack, in.Server)
	default:
		// A TypeScript router mounts every operation, a manually routed one
		// included, whose handler the implementation hands it.
		routes := Input{Stack: in.Stack, Server: in.Server}
		for _, a := range in.APIs {
			routes.APIs = append(routes.APIs, APIInput{Output: a.Routes})
		}
		if err := checkRoutes(routes); err != nil {
			return nil, err
		}
	}
	background := s.Background()
	// A worker of the @mcpTasks("work") queue runs each task's call through
	// the router too (#1106).
	workerMCP := s.Worker != nil && (s.Worker.MCP || s.Worker.MCPTasks)
	mountRoutes := !background && s.App == nil
	needsRouter := mountRoutes || workerMCP
	if in.Workers {
		// A server's Workers entrypoint is fetch.ts, a job's scheduled.ts
		// and a worker's drain.ts, which claims for a window at each firing
		// of a Cron Trigger (D92); a deriver fills its fields in a loop no
		// Worker runs (D146), and an app runs in a container (#654).
		if s.Deriver != nil || s.App != nil {
			return nil, fmt.Errorf("stack %s: %s %s runs on a platform whose artifact is a bundle, and a Workers entrypoint is built for a server, a job or a worker alone (D64, D92)", in.Stack, s.Kind, in.Server)
		}
		// A behavior worker's drain.ts runs its table's behavior queues at
		// each firing, as its main.ts runs them (D151).
		s.Workers = true
	}
	taken := codegen.NewNameAllocator("", tsutil.IsReservedWord, tsReserved...)
	databases := map[string]*TypeScriptDatabase{}
	clients := map[string]*TypeScriptClient{}
	buckets := map[string]*TypeScriptBucket{}
	memoryStores := map[string]*TypeScriptMemoryStore{}
	for _, a := range in.APIs {
		o := a.Output
		stem := varStem(o.SchemaName)
		api := &TypeScriptAPI{
			Service:         o.SchemaName,
			Module:          taken.Take(stem + "Api"),
			Impl:            taken.Take(stem + "Impl"),
			Package:         o.PackageName,
			ImplPackage:     a.Implementation.Package,
			Deps:            taken.Take(stem + "Deps"),
			Implementations: taken.Take(stem + "Implementations"),
			ConfigLoader:    "loadEnvConfig",
		}
		if in.ImplementationRoot != "" {
			if rel, err := filepath.Rel(in.ImplementationRoot, a.Implementation.Dir); err == nil {
				api.ImplDir = filepath.ToSlash(rel)
			}
		}
		derived := map[string]string{}
		if a.Config != nil {
			for _, f := range a.Config.Derived {
				derived[string(f.Kind)+" "+f.Service] = f.Key
			}
			switch {
			case background && a.Config.CallersField != "":
				api.ConfigLoader = "loadBackgroundEnvConfig"
			case !background:
				api.Callers = a.Config.CallersField
			}
		}
		if o.HasEnvConfig {
			api.Config = taken.Take(stem + "Config")
		}
		if a.Config != nil {
			for _, f := range a.Config.Fields {
				if f.Secret {
					api.Secrets = append(api.Secrets, f.Key)
					if !f.Required {
						api.OptionalSecrets = append(api.OptionalSecrets, f.Key)
					}
				}
			}
		}
		// A job or a worker serves no request: it answers no CORS,
		// establishes no end user, and verifies no caller (D52, D50).
		// An app serves its own routes, so it receives auth and identity
		// but mounts no generated router.
		if a.CORS && mountRoutes {
			api.CORS = taken.Take(stem + "Origins")
			api.CORSField = ir.CORSField(o.SchemaName)
		}
		if o.ChecksEndUsers() && (!background || workerMCP) {
			api.Authenticate = taken.Take(stem + "Authenticate")
		}
		if o.HasManualRoutes() && needsRouter {
			api.ManualRoutes = taken.Take(stem + "ManualRoutes")
		}
		if o.Identity != nil && (!background || workerMCP) {
			api.Identity = taken.Take(stem + "Identity")
			api.IdentityField = ir.IdentityConfigField(o.SchemaName)
			api.IdentityVerifier = o.Identity.EmailConfirmation != "" && o.HasNotifier()
			api.IdentitySignIn = o.Identity.ExternalSignIn
			api.IdentityPushDevices = o.HasNotifier() && o.Deps.Notifier != nil && o.Deps.Notifier.PushDevices
		}
		if a.Config != nil && a.Config.ClientVersions && api.Config != "" && mountRoutes {
			// A job or a worker serves no request, so it turns no client
			// away (D143).
			api.MinClientVersions = api.Config + "." + ir.MinClientVersionsSetting
		}
		api.MCP = o.MCP != nil && needsRouter
		// The runtime pieces its database declares (D159, D153, D157,
		// D152, D155, D156, D158).
		api.planRuntime(o, stem, taken, !needsRouter)
		if s.Worker != nil && s.Worker.MCPDeliveries {
			// The deliverer opens each subscription's secret with the
			// database's field keys (D85).
			if o.Deps.ORMFieldKeys == "" || api.Config == "" {
				return nil, fmt.Errorf("stack %s: worker %s of %s claims %s, the @mcpEvents(\"deliveries\") queue, and %s's config holds no field keys to open the subscriptions' secrets with; set outputs.sql.encryption on %s (#1106)", in.Stack, in.Server, o.SchemaName, s.Worker.Queue, o.SchemaName, o.Deps.Database)
			}
			s.Worker.MCPDeliveriesFieldKeys = api.Config + "." + o.Deps.ORMFieldKeys
		}
		if s.Worker != nil && s.Worker.MCPTasks && api.Router == "" {
			// The task worker runs each task's call through the router
			// (#1106).
			api.Router = taken.Take(stem + "Router")
		}
		if !mountRoutes {
			// A worker with mcp: true attaches mcpBridge(router) without mounting HTTP runtime routes (#793).
			api.RuntimeRoutes = ""
		}
		if o.MCP != nil && len(o.MCP.Confirming) > 0 && needsRouter {
			// The MCP endpoint signs the confirmations of its tools that
			// ask with the secret the API's config holds (D93).
			if o.Deps.MCPConfirmationKey == "" || api.Config == "" {
				return nil, fmt.Errorf("stack %s: server %s serves %s, whose MCP endpoint runs %s only once the person confirms the call, and whose config holds no confirmation key; set outputs.api.mcpConfirmationKey (D93)", in.Stack, in.Server, o.SchemaName, strings.Join(o.MCP.Confirming, ", "))
			}
			api.MCPConfirmationKey = api.Config + "." + o.Deps.MCPConfirmationKey
		} else if s.App != nil && o.Deps.MCPConfirmationKey != "" && api.Config != "" {
			api.MCPConfirmationKey = api.Config + "." + o.Deps.MCPConfirmationKey
		}
		if o.HasServiceCallers && !background && (api.Callers == "" || api.Config == "") {
			return nil, fmt.Errorf("stack %s: server %s serves %s, whose operations have a service clause, and whose config has no callers field", in.Stack, in.Server, o.SchemaName)
		}
		if db := o.Deps.Database; db != "" {
			d := databases[db]
			if d == nil {
				key, ok := derived[string(ir.EdgeSQL)+" "+db]
				if !ok || api.Config == "" {
					return nil, fmt.Errorf("stack %s: %s %s serves %s, whose config has no field for its database %s", in.Stack, s.Kind, in.Server, o.SchemaName, db)
				}
				suffix := "Pool"
				if o.DepsSQLite() {
					suffix = "Database"
				}
				d = &TypeScriptDatabase{
					Service: db,
					Var:     taken.Take(varStem(db) + suffix),
					SQLite:  o.DepsSQLite(),
					Field:   key,
					From:    api.Config + "." + key,
				}
				databases[db] = d
				s.Databases = append(s.Databases, d)
				if slices.Contains(in.CloudSQL, db) {
					s.CloudSQL = append(s.CloudSQL, db)
				}
			}
			api.Database = d
			if o.IdempotencyTable != nil && needsRouter {
				// A job or a worker without mcp: true serves no request, so it keeps no key.
				store := "postgresIdempotencyStore"
				if d.SQLite {
					store = "sqliteIdempotencyStore"
				}
				api.IdempotencyStore = fmt.Sprintf("%s(%s, %s.idempotencyTable)", store, d.Var, api.Module)
			}
			if o.DurableMCPTasks() && needsRouter {
				// The endpoint's durable tasks, each step a message of the
				// work queue (#1106).
				api.MCPTaskStore = fmt.Sprintf("%s.mcpTaskStore(%s)", api.Module, d.Var)
			}
			if o.DurableMCPEvents() && needsRouter {
				// The endpoint's durable events (#1106): a server's stream
				// wakes on the database's change notices, which the hub
				// hears, as the @subscribable routes' do.
				if key := o.Deps.ORMFieldKeys; key != "" && api.Config != "" {
					// A webhook subscription's secret is sealed as an
					// Encrypted field is (D85).
					api.MCPEventFieldKeys = api.Config + "." + key
				}
				if mountRoutes {
					if d.SubscriptionsHub == "" {
						d.SubscriptionsHub = taken.Take(varStem(db) + "Subscriptions")
						if !d.SQLite {
							d.SubscriptionsListener = taken.Take(varStem(db) + "SubscriptionListener")
						}
					}
					api.MCPEventHub = d.SubscriptionsHub
				}
				api.MCPEventStore = d.Var
				api.MCPEventWebhooks = o.WebhookMCPEvents()
				api.WebhookEndpoints = o.HasWebhookEndpointService() && api.MCPEventFieldKeys != ""
			}
			if o.HasSubscribable() && mountRoutes {
				if d.SubscriptionsHub == "" {
					d.SubscriptionsHub = taken.Take(varStem(db) + "Subscriptions")
					// A SQLite file's hub hears the file's own commits in the
					// process (#891); a Postgres database's hears LISTEN.
					if !d.SQLite {
						d.SubscriptionsListener = taken.Take(varStem(db) + "SubscriptionListener")
					}
				}
				api.Subscriptions = d.SubscriptionsHub
			}
			if o.DepsORM() {
				api.ORM = true
				// The signals its behaviors send reach the streams open on
				// their rows through the database's hub, when it has one
				// (#1169).
				d.Signals = d.Signals || o.BehaviorSignals
				// orm.ts of a database whose fields are behaviors imports
				// the behaviors' core (D103).
				s.Rules = s.Rules || o.TableBehaviors
				if key := o.Deps.ORMFieldKeys; key != "" && api.Config != "" {
					// On Postgres, ormOf parses the key secret with node:crypto;
					// on SQLite and D1, sqliteOrm falls back to WebCrypto
					// (fieldcrypt-web.ts), so main.ts, fetch.ts, scheduled.ts,
					// drain.ts and table_deriver.ts all pass the secret as-is
					// without importing node:crypto (D85, D182).
					api.ORMFieldKeys = api.Config + "." + key
				}
				if o.Deps.FormulaSource != "" {
					// The repositories settle a formula's source with the
					// host's evaluator (#1314). On Workers its engine is a
					// WebAssembly module of the bundle's, beside
					// superscalar's, the behaviors' core's and the version
					// graph core's, and the isolate keeps the one evaluator.
					if s.Formulas == "" {
						s.Formulas = taken.Take("formulaEvaluator")
						if s.Workers {
							s.FormulasIsolate = taken.Take("isolateFormulaEvaluator")
						}
					}
					api.Formulas = s.Formulas
					api.FormulasSubject = ir.BehaviorWorkerSubject(o.SchemaName, formulasBehavior)
				}
				if d.ORM == "" {
					stem := varStem(d.Service)
					d.ORM = taken.Take("create" + strings.ToUpper(stem[:1]) + stem[1:] + "Orm")
					d.ORMModule = o.Deps.DatabaseTypesPackage + tsgen.ORMEntry
					if d.SQLite {
						// The repositories on SQLite and D1 (D182).
						d.ORMModule = o.Deps.DatabaseTypesPackage + tsgen.ORMSQLiteEntry
					}
					d.ORMPackage = o.Deps.DatabaseTypesPackage
				}
			}
		}
		api.SingleflightAuthCacheMs = o.SubscriptionsSingleflightAuthCacheMs()
		api.SubscriptionsDrainJitterMs = o.SubscriptionsDrainJitterMs()
		api.SubscriptionsSSEDisabled = o.HasSubscribable() && !o.SubscriptionsSSEEnabled()
		if o.HasSubscribable() {
			api.SubscriptionsMaxQueueFrames = o.SubscriptionsMaxQueueFrames()
			api.SubscriptionsMaxQueueBytes = o.SubscriptionsMaxQueueBytes()
		}
		if o.HasMultiplexWebSocket() && mountRoutes {
			if s.Workers {
				return nil, fmt.Errorf("stack %s: server %s serves %s on Cloudflare Workers, where the generated fetch handler cannot upgrade outputs.api.subscriptions.multiplexWebSocket %q. Run the server on Bun or use SSE without multiplexWebSocket", in.Stack, in.Server, o.SchemaName, o.MultiplexWebSocketPath())
			}
			api.MultiplexWebSocket = o.MultiplexWebSocketPath()
			if api.Router == "" {
				api.Router = taken.Take(stem + "Router")
			}
		}
		if o.DepsGraphs() && api.Database != nil {
			// Deps holds the facade of each version graph of the database
			// (#1033), which the entrypoint builds over the database's
			// pool.
			if s.VersionGraphPool == "" {
				s.VersionGraphPool = taken.Take("versionGraphPool")
			}
			for _, g := range o.Deps.Graphs {
				graph := api.Database.graph(g.Facade, o.GraphFacadeModule(), taken)
				api.DepsGraphs = append(api.DepsGraphs, TypeScriptGraphUse{Member: g.Member, Graph: graph, Pool: s.VersionGraphPool})
			}
		}
		if o.HasGraphs() && needsRouter && api.Database != nil {
			// The router runs a version graph's operations (D138) through
			// the graph's facade, which the entrypoint builds over the
			// database's pool.
			if s.VersionGraphPool == "" {
				s.VersionGraphPool = taken.Take("versionGraphPool")
			}
			for _, set := range o.GraphSets {
				graph := api.Database.graph(set.Facade, o.GraphFacadeModule(), taken)
				api.Graphs = append(api.Graphs, TypeScriptGraphUse{Member: set.Member, Graph: graph, Pool: s.VersionGraphPool})
			}
		}
		if o.RouterNeedsORM() && needsRouter {
			// The router runs the behavior operations (D103) and the
			// table operations (D106) through the repositories.
			if !api.ORM {
				what, decisions := o.ORMOperations()
				return nil, fmt.Errorf("stack %s: %s %s serves %s, whose %s (%s) run through Deps.orm, the repositories of %s, and the %s opens none", in.Stack, s.Kind, in.Server, o.SchemaName, strings.TrimPrefix(what, "the "), decisions, o.Deps.Database, s.Kind)
			}
			if s.Workers && api.Database != nil && api.Database.SQLite {
				for _, route := range o.TableRoutes() {
					if route.Kind == ir.TableOperationMerge {
						return nil, fmt.Errorf("stack %s: server %s serves %s, whose @tableOperation merge of %s (D147) runs on %s on Cloudflare Workers (D1), where D1 has no interactive transactions so mergeInto is refused (D182); run the server on Bun over a SQLite file, list postgres first in %s's outputs.sql.dialects, or leave the merge route out of %s", in.Stack, in.Server, o.SchemaName, route.Type, api.Database.Service, api.Database.Service, o.SchemaName)
					}
				}
			}
			api.Behaviors = true
			// A table's files sign their URLs of the bucket the set names
			// (#723).
			api.AttachmentsBucket = o.RowFeatureBucketField()
		}
		// The moderation operations run through the API package's
		// moderation service, over the repositories (#931).
		api.ModerationService = o.HasModerationService() && needsRouter
		if o.HasWebhookEndpoints() && needsRouter && !api.WebhookEndpoints {
			return nil, fmt.Errorf("stack %s: server %s serves %s, whose webhook endpoints (#821) are kept with its MCP events' webhook subscriptions, their secrets sealed with the keys of its config, and it has no such store: it needs the database with its @mcpEvents parts, an event with webhook delivery, and outputs.sql.encryption", in.Stack, in.Server, o.SchemaName)
		}
		// So do the erasure operations through its erasure service (#926).
		api.ErasureService = o.HasErasureService() && needsRouter
		if o.HasImporters() && needsRouter {
			if in.Workers {
				return nil, fmt.Errorf("stack %s: server %s serves %s, whose @importer classes (#820) keep a file and its import in one interactive transaction, which a server on Cloudflare Workers does not run yet; run the server in a container", in.Stack, in.Server, o.SchemaName)
			}
			api.Imports = true
		}
		if o.HasTriage() && needsRouter {
			// The triage operations run through the inbound path the
			// runtime builds into Deps (#746, #702).
			if !o.HasInbound() {
				return nil, fmt.Errorf("stack %s: %s %s serves %s, whose triage operations (#746) run through Deps.inbound, and its Deps holds no inbound path", in.Stack, s.Kind, in.Server, o.SchemaName)
			}
			api.Triage = true
		}
		if s.Worker != nil {
			if api.Database == nil {
				return nil, fmt.Errorf("stack %s: worker %s of %s opens no pool on %s, whose queue it claims", in.Stack, in.Server, o.SchemaName, o.Deps.Database)
			}
			// A sqlite-first database's worker claims on its SQLite file
			// with sqliteQueue (D53, amended).
			s.Worker.Database = api.Database
		}
		if s.Deriver != nil {
			// A deriver of tables pulls and settles through the
			// repositories, on Postgres or SQLite (D146), as a behavior
			// worker runs its queues.
			if !api.ORM {
				return nil, fmt.Errorf("stack %s: deriver %s runs %s of %s, which fills the Derived fields of %s through the repositories %s's TypeScript types export (D146), and %s has none: enable %s's TypeScript types", in.Stack, in.Server, s.Deriver.Name, o.SchemaName, strings.Join(s.Deriver.Schemas, ", "), o.Deps.Database, o.SchemaName, o.Deps.Database)
			}
			s.Deriver.Database = api.Database
		}
		// The importers' worker looks up whom an import acts as in the
		// store, and serves no identity route (#820).
		if o.Identity != nil && (!background || workerMCP || (s.Worker != nil && s.Worker.Imports)) {
			d := api.Database
			if d == nil || d.Service != o.Identity.AuthDB {
				return nil, fmt.Errorf("stack %s: server %s serves %s, which authenticates with the identity runtime over %s, its authDb, and opens no pool on it to build its identity store over", in.Stack, in.Server, o.SchemaName, o.Identity.AuthDB)
			}
			if d.Store == "" {
				stem := varStem(d.Service)
				d.Store = taken.Take(stem + "IdentityStore")
				d.Descriptor = taken.Take(stem + "IdentityDescriptor")
				d.DescriptorModule = o.Identity.DescriptorModule
				d.DescriptorPackage = n.NpmTypesPackage(d.Service)
			}
		}
		if needsRouter {
			api.planTenancy(o, a.Routes, stem, taken)
		}
		site := handleSite{Stack: in.Stack, Kind: s.Kind, Server: in.Server, Schema: o.SchemaName, Derived: derived, Config: api.Config != ""}
		for _, call := range o.Deps.Calls {
			c, err := shareHandle(clients, &s.Clients, call.Service, func() (*TypeScriptClient, error) {
				key, err := site.key(ir.EdgeHTTP, call.Service)
				if err != nil {
					return nil, err
				}
				callee := varStem(call.Service)
				served := slices.ContainsFunc(in.APIs, func(a TypeScriptAPIInput) bool { return a.Output.SchemaName == call.Service })
				return &TypeScriptClient{
					// A job has no app of its own, so it calls through a
					// service binding even an API it serves.
					InProcess:   s.Workers && served && !background,
					Service:     call.Service,
					Var:         taken.Take(callee + "Client"),
					Constructor: taken.Take("new" + strings.ToUpper(callee[:1]) + callee[1:] + "Client"),
					Module:      taken.Take(callee + "Sdk"),
					Package:     call.Package,
					Class:       call.Client,
					From:        api.Config + "." + key,
					Field:       key,
				}, nil
			})
			if err != nil {
				return nil, err
			}
			api.Calls = append(api.Calls, TypeScriptCall{Field: call.Field, Client: c})
		}
		for _, b := range o.Deps.Buckets {
			h, err := shareHandle(buckets, &s.Buckets, b.Service, func() (*TypeScriptBucket, error) {
				key, err := site.key(ir.EdgeBucket, b.Service)
				if err != nil {
					return nil, err
				}
				return &TypeScriptBucket{
					Service: b.Service,
					Var:     taken.Take(varStem(b.Service) + "Bucket"),
					From:    api.Config + "." + key,
					Field:   key,
				}, nil
			})
			if err != nil {
				return nil, err
			}
			api.Buckets = append(api.Buckets, TypeScriptBucketUse{Field: b.Field, Bucket: h, ContentAddressed: b.ContentAddressed, MaxBytes: b.MaxBytes})
		}
		for _, m := range o.Deps.MemoryStores {
			h, err := shareHandle(memoryStores, &s.MemoryStores, m.Service, func() (*TypeScriptMemoryStore, error) {
				key, err := site.key(ir.EdgeMemoryStore, m.Service)
				if err != nil {
					return nil, err
				}
				return &TypeScriptMemoryStore{
					Service: m.Service,
					Var:     taken.Take(varStem(m.Service) + "Store"),
					From:    api.Config + "." + key,
					Field:   key,
				}, nil
			})
			if err != nil {
				return nil, err
			}
			api.MemoryStores = append(api.MemoryStores, TypeScriptMemoryStoreUse{Field: m.Field, Store: h})
			if m.Service == o.Deps.RateLimitStore && needsRouter {
				api.RateLimitStore = h
			}
		}
		if api.MCPConfirmationKey != "" && needsRouter {
			if api.RateLimitStore != nil {
				api.MCPConfirmationStore = api.RateLimitStore
			} else if len(api.MemoryStores) > 0 {
				api.MCPConfirmationStore = api.MemoryStores[0].Store
			}
		}
		s.APIs = append(s.APIs, api)
	}
	if !s.Workers {
		// A database's subscription hub shares its notices with the
		// server's other replicas through a memory store an API on it
		// lists (#696).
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
			d.SubscriptionsDetach = taken.Take("detach" + strings.ToUpper(d.SubscriptionsHub[:1]) + d.SubscriptionsHub[1:])
		}
	}
	if s.App != nil {
		s.App.Module = taken.Take(varStem(s.App.Name) + "App")
	}
	s.planTypeScriptEnvironmentSearch(in, databases, taken)
	slices.Sort(s.CloudSQL)
	s.planLoopback(taken)
	s.planPackage()
	if s.Workers && in.BoundProviders != nil {
		if err := s.planUnboundProviders(in); err != nil {
			return nil, err
		}
	}
	if in.DefaultOutputRoot != "" && !tsgen.SamePath(in.OutputRoot, in.DefaultOutputRoot) {
		// The image holds each mirror whole in place of its package.
		dirs := maps.Clone(in.PackageDirs)
		for _, a := range in.APIs {
			m, err := planTypeScriptMirror(in.OutputRoot, in.DefaultOutputRoot, a)
			if err != nil {
				return nil, err
			}
			s.Mirrors = append(s.Mirrors, m)
			if dirs != nil {
				dirs[a.Implementation.Package] = m.Dir
			}
		}
		if in.App != nil {
			m, err := planTypeScriptAppMirror(in.OutputRoot, in.DefaultOutputRoot, in.APIs[0], in.App)
			if err != nil {
				return nil, err
			}
			s.Mirrors = append(s.Mirrors, m)
			if dirs != nil {
				dirs[in.App.Implementation.Package] = m.Dir
			}
		}
		in.PackageDirs = dirs
	}
	dir, err := filepath.Abs(in.Dir)
	if err != nil {
		return nil, err
	}
	s.Docker, s.NoDocker, err = planTypeScriptDocker(in, s, dir)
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

// planUnboundProviders collects the listed runtime providers of s's served
// APIs that no Workers environment binds on any slot (#608, #702).
func (s *TypeScriptServer) planUnboundProviders(in TypeScriptInput) error {
	serverDir, err := filepath.Abs(in.Dir)
	if err != nil {
		return err
	}
	for _, a := range in.APIs {
		o := a.Output
		if o == nil || o.Deps.Providers == nil {
			continue
		}
		bound := in.BoundProviders[o.SchemaName]
		var relImporter string
		apiDir := in.PackageDirs[o.PackageName]
		if apiDir != "" {
			if rel, err := naming.PhysicalRelPath(serverDir, filepath.Join(apiDir, tsrestgen.ProvidersFile)); err == nil {
				relImporter = rel
			}
		}
		for _, pkg := range o.Deps.Providers.Packages {
			if slices.Contains(bound, pkg.Name) {
				continue
			}
			var relDir string
			if strings.HasPrefix(pkg.Import, ".") {
				dir := pkg.Dir
				if dir == "" && apiDir != "" {
					dir = filepath.Join(apiDir, filepath.FromSlash(pkg.Import))
				}
				if dir != "" {
					if rel, err := naming.PhysicalRelPath(serverDir, dir); err == nil {
						relDir = rel
					}
				}
			}
			s.UnboundProviders = append(s.UnboundProviders, UnboundProvider{
				Name:        pkg.Name,
				Import:      pkg.Import,
				RelDir:      relDir,
				RelImporter: relImporter,
			})
		}
	}
	slices.SortFunc(s.UnboundProviders, func(a, b UnboundProvider) int {
		if c := strings.Compare(a.RelImporter, b.RelImporter); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return nil
}

// planLoopback gives a server that calls an API it serves itself, whose
// operations have a service clause, its loopback key, marks each such
// client to send it, and has each API with a callers field accept it
// (docs/stack-model.md, section 9.9). A job or a worker has none: an API
// it calls is served by another deployable, whose connector gives the call
// its credential.
func (s *TypeScriptServer) planLoopback(taken *codegen.NameAllocator) {
	if s.Background() || s.App != nil {
		return
	}
	var sends []bool
	s.Loopback, sends = planLoopback(s.APIs, func(a *TypeScriptAPI) (string, bool) { return a.Service, a.Callers != "" },
		s.Clients, func(c *TypeScriptClient) string { return c.Service }, taken.Take)
	for i, c := range s.Clients {
		c.Loopback = sends[i]
	}
	if s.Loopback == nil {
		return
	}
	for _, a := range s.APIs {
		if a.Callers != "" {
			a.Loopback = s.Loopback.Var
		}
	}
}

// RouterOptions are the members of the options main.ts builds the API's
// router with: its authenticator or its identity service, the service
// authenticator over its callers field, the handlers of its manually
// registered operations, which the router mounts behind their auth gates,
// and the implementation's permission matcher.
// RouterOptions returns the router options object properties for main.ts.
func (a *TypeScriptAPI) RouterOptions() []string {
	return a.routerOptions(false)
}

// WorkersRouterOptions returns the router options object properties for
// fetch.ts: when a Durable Object memory store is available, MCP confirmations
// share single-use claims across isolates; when the store is disabled
// (`enabled: false`), confirmations keep their in-process fallback instead of
// wiring a fail-closed disabled store.
func (a *TypeScriptAPI) WorkersRouterOptions() []string {
	return a.routerOptions(true)
}

func (a *TypeScriptAPI) routerOptions(workers bool) []string {
	var out []string
	if a.Authenticate != "" {
		out = append(out, "authenticate: "+a.Authenticate)
	}
	if a.Identity != "" {
		out = append(out, "identity: "+a.Identity)
	}
	if a.WrapAuthenticate != "" {
		out = append(out, "wrapAuthenticate: "+a.WrapAuthenticate)
	}
	if a.Callers != "" {
		accepted := a.Config + "." + a.Callers
		if a.Loopback != "" {
			accepted = a.Loopback + ".accept(" + accepted + ")"
		}
		if workers {
			// A caller in the same workerd bundle has its key there.
			accepted += ", workerdServiceKeys(env)"
		}
		out = append(out, "authenticateService: serviceAuthenticator("+accepted+")")
	}
	if a.ManualRoutes != "" {
		out = append(out, "manualRoutes: "+a.ManualRoutes)
	}
	if a.Authenticate != "" || a.Identity != "" {
		// The implementation's permissionMatcher, when it exports one,
		// decides its routes' permissions, and the behaviors' core's
		// (D103, #587).
		out = append(out, "..."+a.Module+".matcherOptionsOf("+a.Impl+")")
	}
	if a.ModerationService {
		// Its @moderationOperations routes run through the API package's
		// service, over Deps' repositories, with what the implementation's
		// moderationOptions sets (#931).
		arg := ""
		if a.Identity != "" && a.Database != nil && a.Database.Store != "" {
			// Whether someone is a peer moderator or an owner is their
			// roles' to say.
			arg = ", { store: " + a.Database.Store + " }"
		}
		out = append(out, "moderation: "+a.Module+".moderationService("+a.Impl+", "+a.Deps+arg+")")
	}
	if a.WebhookEndpoints {
		// Its @webhookEndpointOperations routes run through the API
		// package's service, over what its event store has (#821).
		opts := "fieldKeys: " + a.MCPEventFieldKeys
		if a.Authenticate != "" || a.Identity != "" {
			opts += ", permissionMatcher: " + a.Module + ".matcherOptionsOf(" + a.Impl + ").permissionMatcher"
		}
		out = append(out, "webhookEndpoints: "+a.Module+".webhookEndpointService("+a.MCPEventStore+", { "+opts+" })")
	}
	if a.ErasureService {
		// Its @erasureOperations routes run through the API package's
		// service, with what the implementation's erasureOptions sets (#926).
		out = append(out, "erasure: "+a.Module+".erasureService("+a.Impl+", "+a.Deps+")")
	}
	if a.RateLimitStore != nil {
		// Its @rateLimit routes count in the store, and in process while
		// the store is unavailable (D75).
		out = append(out, fmt.Sprintf("rateLimit: { store: memoryStoreRateLimitStore(%s, %s) }", a.RateLimitStore.Var, tsQuote(a.Service)))
	}
	var mcp []string
	if a.MCPConfirmationKey != "" {
		// Its MCP endpoint signs confirmations with the secret (D93).
		mcp = append(mcp, "confirmationKey: "+a.MCPConfirmationKey)
		if a.MCPConfirmationStore != nil {
			// Share single-use confirmation claims across replicas/isolates in the configured memory store (#668, #652).
			if workers {
				mcp = append(mcp, fmt.Sprintf("...(%s.available() ? { confirmationStore: memoryStoreConfirmationStore(%s, %s) } : {})", a.MCPConfirmationStore.Var, a.MCPConfirmationStore.Var, tsQuote(a.Service)))
			} else {
				mcp = append(mcp, fmt.Sprintf("confirmationStore: memoryStoreConfirmationStore(%s, %s)", a.MCPConfirmationStore.Var, tsQuote(a.Service)))
			}
		}
	}
	if a.Agents && a.MCP {
		// A call an agent run makes with its token is held to the run's
		// autonomy, by the tool's @autonomy (D158, D183).
		mcp = append(mcp, "callGate: "+a.Deps+".agents.mcpGate")
	}
	// The runtime pieces' tools beside the routes' (D152, D155).
	mcp = append(mcp, a.runtimeMCPOptions()...)
	if a.MCPTaskStore != "" {
		// Its task tools' calls run as durable tasks (#1106).
		mcp = append(mcp, "tasks: "+a.MCPTaskStore)
	}
	if a.MCPEventStore != "" {
		// Its events are read from the database's log (#1106).
		var opts []string
		if a.MCPEventFieldKeys != "" {
			opts = append(opts, "fieldKeys: "+a.MCPEventFieldKeys)
		}
		if !workers && a.MCPEventHub != "" {
			opts = append(opts, "subscriptions: "+a.MCPEventHub)
		}
		if a.ORM {
			// An occurrence about a row is read only by a caller who reads
			// the row through its table's repository (#1106).
			opts = append(opts, "subjects: "+a.Deps+".orm")
		}
		if a.MCPEventWebhooks {
			// A webhook subscriber is narrowed to what it holds now
			// before each fan-out, as the Go server narrows it.
			arg := ""
			if a.Identity != "" && a.Database != nil && a.Database.Store != "" {
				arg = ", { store: " + a.Database.Store + " }"
			}
			opts = append(opts, "subscriberPrincipal: "+a.Module+".mcpEventSubscribers("+a.Impl+", "+a.Deps+arg+")")
		}
		if a.Authenticate != "" || a.Identity != "" {
			// Each event is read only by a caller its route would
			// admit, by the implementation's permissionMatcher.
			opts = append(opts, "permissionMatcher: "+a.Module+".matcherOptionsOf("+a.Impl+").permissionMatcher")
		}
		events := a.Module + ".mcpEventStore(" + a.MCPEventStore
		if len(opts) > 0 {
			events += ", { " + strings.Join(opts, ", ") + " }"
		}
		mcp = append(mcp, "events: "+events+")")
	}
	if len(mcp) > 0 {
		out = append(out, "mcp: { "+strings.Join(mcp, ", ")+" }")
	}
	if a.MinClientVersions != "" {
		// Its routes turn away a client under its minimum (D143).
		out = append(out, "minClientVersions: "+a.MinClientVersions)
	}
	if a.IdempotencyStore != "" {
		// Its @idempotent routes keep their keys in its database (D140).
		out = append(out, "idempotencyStore: "+a.IdempotencyStore)
	}
	// The access log its database keeps (D156).
	out = append(out, a.runtimeRouterOptions()...)
	if a.Behaviors {
		// Its behavior operations (D103) and its table operations (D106)
		// run through the repositories Deps holds.
		out = append(out, "orm: "+a.Deps+".orm")
	}
	if len(a.Graphs) > 0 {
		// Its graph operations (D138) run through each graph's facade,
		// built over the database's pool.
		members := make([]string, 0, len(a.Graphs))
		for _, use := range a.Graphs {
			if a.holdsGraph(use.Member) {
				// The facade Deps holds (#1033), so the router and the
				// implementation run the graph through one.
				members = append(members, fmt.Sprintf("%s: %s.graphs.%s", use.Member, a.Deps, use.Member))
				continue
			}
			members = append(members, fmt.Sprintf("%s: new %s(%s(%s))", use.Member, use.Graph.Class, use.Pool, a.Database.Var))
		}
		out = append(out, "graphs: { "+strings.Join(members, ", ")+" }")
	}
	if a.AttachmentsBucket != "" {
		// Its file operations sign their URLs of the bucket (#723).
		out = append(out, "attachmentsBucket: "+a.Deps+"."+a.AttachmentsBucket)
	}
	if a.Triage {
		// Its triage operations run through the inbound path (#746).
		out = append(out, "inbound: "+a.Deps+".inbound")
	}
	if !workers && a.Subscriptions != "" {
		// Its @subscribable routes share the Postgres LISTEN hub (#696).
		out = append(out, "subscriptions: "+a.Subscriptions)
	}
	if tenancy := a.tenancyRouterOption(); tenancy != "" {
		// Multi-tenancy (#923): wire tenant resolution options into buildRouter.
		out = append(out, tenancy)
	}
	if a.SubscriptionsSSEDisabled {
		out = append(out, "subscriptionsSse: false")
	}
	// The slow-consumer bounds of each route's stream (#927).
	if a.SubscriptionsMaxQueueFrames > 0 {
		out = append(out, fmt.Sprintf("subscriptionsMaxQueueFrames: %d", a.SubscriptionsMaxQueueFrames))
	}
	if a.SubscriptionsMaxQueueBytes > 0 {
		out = append(out, fmt.Sprintf("subscriptionsMaxQueueBytes: %d", a.SubscriptionsMaxQueueBytes))
	}
	// The server's logger, where the router writes the error behind each
	// 500 it answers (#1124); every entrypoint that builds a router holds
	// one named logger.
	out = append(out, "logger")
	return out
}

// SignalHub is the hub its repositories publish the signals of the
// database's behaviors to (#1169), which ts-deps opens Deps.orm with as
// onBehaviorSignals: behaviorSignalHook(hub), so the signals a committed
// transaction sent reach the streams open on their rows, the draft of a
// Collaborative row's among them. Empty for an API whose database has no
// subscription hub, which only a server that mounts @subscribable routes
// makes, or no table whose behavior declares signals, and in fetch.ts.
func (a *TypeScriptAPI) SignalHub() string {
	if a.onWorkers || !a.ORM || a.Database == nil || !a.Database.Signals {
		return ""
	}
	return a.Database.SubscriptionsHub
}

// OnWorkers is the API as fetch.ts builds its Deps: a Worker opens no
// subscription hub, so its repositories publish no signals.
func (a *TypeScriptAPI) OnWorkers() *TypeScriptAPI {
	c := *a
	c.onWorkers = true
	return &c
}

// IdentityStoreImports are the identity stores main.ts imports from the
// runtime's ./identity entry: postgresIdentityStore over a pool, and
// sqlDatabaseIdentityStore over a sqlite-first database's file (D116).
func (s *TypeScriptServer) IdentityStoreImports() []string {
	var postgres, sqlite bool
	for _, d := range s.Databases {
		if d.Store == "" {
			continue
		}
		if d.SQLite {
			sqlite = true
		} else {
			postgres = true
		}
	}
	var out []string
	if postgres {
		out = append(out, "postgresIdentityStore")
	}
	if sqlite {
		out = append(out, "sqlDatabaseIdentityStore")
	}
	return out
}

// WorkersIdentityStoreImports are the identity stores fetch.ts imports from the
// runtime's ./identity entry: postgresIdentityStore over a Hyperdrive pool, and
// d1IdentityStore over a D1 binding (D92).
func (s *TypeScriptServer) WorkersIdentityStoreImports() []string {
	var postgres, d1 bool
	for _, d := range s.Databases {
		if d.Store == "" {
			continue
		}
		if d.SQLite {
			d1 = true
		} else {
			postgres = true
		}
	}
	var out []string
	if postgres {
		out = append(out, "postgresIdentityStore")
	}
	if d1 {
		out = append(out, "d1IdentityStore")
	}
	return out
}

// Identity reports whether an API of the server authenticates with the
// identity runtime, so main.ts imports its ./identity entry.
func (s *TypeScriptServer) Identity() bool {
	return slices.ContainsFunc(s.APIs, func(a *TypeScriptAPI) bool { return a.Identity != "" })
}

// AnyCORS reports whether a site of the stack calls an API the server
// serves, which then answers CORS (D55).
func (s *TypeScriptServer) AnyCORS() bool {
	return slices.ContainsFunc(s.APIs, func(a *TypeScriptAPI) bool { return a.CORS != "" })
}

// HasPostgresSubscriptions reports whether any Postgres database served by the
// server backs @subscribable operations (#696).
func (s *TypeScriptServer) HasPostgresSubscriptions() bool {
	return len(s.SubscriptionDatabases()) > 0
}

// SQLiteSubscriptionDatabases returns the SQLite files whose commits wake a
// hub of @subscribable read operations in the process (#891).
func (s *TypeScriptServer) SQLiteSubscriptionDatabases() []*TypeScriptDatabase {
	var out []*TypeScriptDatabase
	for _, d := range s.Databases {
		if d.SQLite && d.SubscriptionsHub != "" {
			out = append(out, d)
		}
	}
	return out
}

// SubscriptionBridges returns the databases whose subscription hub shares
// its notices with the server's other replicas through a memory store
// (#696).
func (s *TypeScriptServer) SubscriptionBridges() []*TypeScriptDatabase {
	var out []*TypeScriptDatabase
	for _, d := range s.Databases {
		if d.SubscriptionsStore != nil {
			out = append(out, d)
		}
	}
	return out
}

// SubscriptionDatabases returns the Postgres databases that open a dedicated
// LISTEN subscription listener (#696).
func (s *TypeScriptServer) SubscriptionDatabases() []*TypeScriptDatabase {
	var out []*TypeScriptDatabase
	for _, d := range s.Databases {
		if d.SubscriptionsListener != "" {
			out = append(out, d)
		}
	}
	return out
}

// DrainJitterMs returns the max outputs.api.subscriptions.drainJitterMs across
// served APIs (#927).
func (s *TypeScriptServer) DrainJitterMs() int {
	maxJitter := 0
	for _, a := range s.APIs {
		if a.SubscriptionsDrainJitterMs > maxJitter {
			maxJitter = a.SubscriptionsDrainJitterMs
		}
	}
	return maxJitter
}

// HasMultiplexWebSocket reports whether any served API configures
// outputs.api.subscriptions.multiplexWebSocket (#927).
func (s *TypeScriptServer) HasMultiplexWebSocket() bool {
	return len(s.MultiplexWebSocketAPIs()) > 0
}

// MultiplexWebSocketAPIs returns the served APIs that configure a multiplexed
// WebSocket subscription endpoint (#927).
func (s *TypeScriptServer) MultiplexWebSocketAPIs() []*TypeScriptAPI {
	var out []*TypeScriptAPI
	for _, a := range s.APIs {
		if a.MultiplexWebSocket != "" {
			out = append(out, a)
		}
	}
	return out
}

// RuntimeImports are the names main.ts imports from the HTTP runtime's
// main entry.
func (s *TypeScriptServer) RuntimeImports() []string {
	out := []string{"createLogger"}
	if s.HasPostgresSubscriptions() || s.HasMultiplexWebSocket() || len(s.SQLiteSubscriptionDatabases()) > 0 {
		out = append(out, "createSubscriptionHub")
	}
	if len(s.SQLiteSubscriptionDatabases()) > 0 {
		out = append(out, "attachSqliteSubscriptions")
	}
	if len(s.SubscriptionBridges()) > 0 {
		out = append(out, "attachMemoryStoreSubscriptions", "subscriptionChangesRef")
	}
	if slices.ContainsFunc(s.APIs, func(a *TypeScriptAPI) bool { return a.SignalHub() != "" }) {
		out = append(out, "behaviorSignalHook")
	}
	if s.HasMultiplexWebSocket() {
		out = append(out, "multiplexWebSockets", "type MultiplexServerSocket", "type MultiplexSocketData")
	}
	if slices.ContainsFunc(s.APIs, func(a *TypeScriptAPI) bool { return a.Callers != "" }) {
		out = append(out, "serviceAuthenticator")
	}
	if len(s.Clients) > 0 {
		out = append(out, "serviceCredentialFor")
	}
	if s.App != nil && s.App.APIField != "" {
		out = append(out, "loadService")
	}
	if s.Loopback != nil {
		out = append(out, "loopbackServiceAuth", "type Loopback")
	}
	if s.AnyCORS() {
		out = append(out, "corsHandler", "corsMethods", "loadCors", "matchOperations")
	}
	if len(s.PostgresDatabases()) > 0 {
		out = append(out, "type Database")
	}
	if len(s.SQLiteDatabases()) > 0 {
		out = append(out, "type DatabaseConnection")
	}
	if len(s.Clients) > 0 {
		out = append(out, "type Service")
	}
	if len(s.MemoryStores) > 0 {
		out = append(out, "disabledMemoryStore", "type MemoryStore", "type MemoryStoreConnection")
	}
	if slices.ContainsFunc(s.APIs, func(a *TypeScriptAPI) bool { return a.RateLimitStore != nil }) {
		out = append(out, "memoryStoreRateLimitStore")
	}
	if slices.ContainsFunc(s.APIs, func(a *TypeScriptAPI) bool { return a.MCPConfirmationStore != nil }) {
		out = append(out, "memoryStoreConfirmationStore")
	}
	if slices.ContainsFunc(s.APIs, func(a *TypeScriptAPI) bool {
		return slices.ContainsFunc(a.Buckets, func(b TypeScriptBucketUse) bool { return b.ContentAddressed })
	}) {
		// Deps holds a content bucket over the bucket main.ts opens (D142).
		out = append(out, "contentBucket")
	}
	for _, store := range []string{"postgresIdempotencyStore", "sqliteIdempotencyStore"} {
		// The store of an API's idempotency keys, over its database (D140).
		if slices.ContainsFunc(s.APIs, func(a *TypeScriptAPI) bool { return strings.HasPrefix(a.IdempotencyStore, store+"(") }) {
			out = append(out, store)
		}
	}
	if request, _ := s.routesAuthenticate(); request {
		// The runtime's routes authenticate as the router does (D153).
		out = append(out, "requestAuthenticator")
	}
	if slices.ContainsFunc(s.APIs, func(a *TypeScriptAPI) bool { return a.Moderation }) {
		out = append(out, "moderationAuthenticator")
	}
	if slices.ContainsFunc(s.APIs, func(a *TypeScriptAPI) bool { return a.WrapAuthenticate != "" }) {
		out = append(out, "type Authenticator")
	}
	if s.LoadsDatabaseFromEnv() {
		out = append(out, "loadDatabase")
	}
	if s.Worker != nil && s.Worker.TenantScoped {
		out = append(out, "restoreWorkerTenantContext", "withTenant")
	}
	return out
}

// LoadsDatabaseFromEnv reports whether any database connection is read
// directly from the environment via loadDatabase (the stack's search database,
// #740).
func (s *TypeScriptServer) LoadsDatabaseFromEnv() bool {
	return slices.ContainsFunc(s.Databases, func(d *TypeScriptDatabase) bool { return d.LoadFromEnv })
}

// RoutesIdentity reports whether an API's runtime routes authenticate
// through its identity service, which identityAuthenticator adapts.
func (s *TypeScriptServer) RoutesIdentity() bool {
	_, identity := s.routesAuthenticate()
	return identity
}

// PostgresDatabases are the databases the entrypoint opens a pg Pool on.
func (s *TypeScriptServer) PostgresDatabases() []*TypeScriptDatabase {
	var out []*TypeScriptDatabase
	for _, d := range s.Databases {
		if !d.SQLite {
			out = append(out, d)
		}
	}
	return out
}

// SQLiteDatabases are the databases whose DB services list sqlite first,
// which the entrypoint opens with openSqlite (D64). With one, each
// database /readyz pings is a ping and a close rather than a pool.
func (s *TypeScriptServer) SQLiteDatabases() []*TypeScriptDatabase {
	var out []*TypeScriptDatabase
	for _, d := range s.Databases {
		if d.SQLite {
			out = append(out, d)
		}
	}
	return out
}

// BundleEntry is the module a Workers server's bundle.ts bundles: its
// fetch.ts, a job's scheduled.ts (D64), or a worker's drain.ts (D92).
func (s *TypeScriptServer) BundleEntry() string {
	switch {
	case s.Job != nil:
		return TypeScriptScheduledFile
	case s.Worker != nil:
		return TypeScriptDrainFile
	}
	return TypeScriptFetchFile
}

// NodeCompat reports whether the Workers bundle runs with Node's modules:
// it opens a Postgres database through Hyperdrive with node-postgres, or
// serves the identity runtime, which imports node:crypto and node:net (D92),
// so bundle.ts keeps Node's modules external. The repositories of a D1
// database without identity import none but node:async_hooks, which
// nodejs_als gives (D182).
func (s *TypeScriptServer) NodeCompat() bool {
	return s.Workers && (len(s.PostgresDatabases()) > 0 || s.Identity())
}

// DrainSeconds is how long each firing of a worker's drain.ts claims unless
// its Worker's WORKER_DRAIN_SECONDS binding says otherwise (D92).
func (s *TypeScriptServer) DrainSeconds() int { return ir.DefaultWorkerDrainSeconds }

// WorkersRuntimeImports are the names a Workers entrypoint imports from the
// HTTP runtime's main entry: main.ts's, with a Postgres database's
// connection read as any DatabaseConnection, which a Hyperdrive binding is
// (D92), in place of the Database a pool opens over, and the string
// bindings' type for an identity config.
func (s *TypeScriptServer) WorkersRuntimeImports() []string {
	var out []string
	for _, name := range s.RuntimeImports() {
		if name == "type Database" {
			name = "type DatabaseConnection"
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	if s.Identity() {
		// identityConfig reads the identity config field from the string
		// bindings (D92).
		out = append(out, "type StackEnv")
	}
	return out
}

// WorkflowClass is the class a job's scheduled.ts exports, which the
// cloudflare target's job runner starts an instance of, and BundleBinding
// the binding it reads its bundle's digest from (D64, amended).
func (s *TypeScriptServer) WorkflowClass() string { return ir.JobRunClass }
func (s *TypeScriptServer) BundleBinding() string { return ir.BundleDigestVariable }

// APIsWithConfig reports whether an API of the server has an EnvConfig,
// which fetch.ts reads from the Worker's bindings (D64).
func (s *TypeScriptServer) APIsWithConfig() bool {
	return slices.ContainsFunc(s.APIs, func(a *TypeScriptAPI) bool { return a.Config != "" })
}

// ReadsBindings reports whether fetch.ts reads the Worker's string and
// secret bindings when it builds the server: for an API's config, the
// origins its CORS field lists, or its identity config (D92).
func (s *TypeScriptServer) ReadsBindings() bool {
	return s.APIsWithConfig() || s.AnyCORS() || s.Identity() || s.LoadsDatabaseFromEnv()
}

// OptionalSecretBindings are the optional Secret<T> fields of every API's
// config, sorted: of SecretBindings, those a Worker may have no binding of,
// a provider's secret setting where the environment's provider of its slot
// reads none (D159, #702).
func (s *TypeScriptServer) OptionalSecretBindings() []string {
	var out []string
	for _, a := range s.APIs {
		out = append(out, a.OptionalSecrets...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// SecretBindings are the Secret<T> fields of every API's config, sorted:
// the Secrets Store secret bindings fetch.ts awaits once per isolate
// (D64).
func (s *TypeScriptServer) SecretBindings() []string {
	var out []string
	for _, a := range s.APIs {
		out = append(out, a.Secrets...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// BindsServices reports whether a client of a server on Workers reaches
// its callee through a service binding: the callee is another server's.
func (s *TypeScriptServer) BindsServices() bool {
	return slices.ContainsFunc(s.Clients, func(c *TypeScriptClient) bool { return !c.InProcess })
}

// CallsInProcess reports whether a client of a server on Workers calls an
// API the server serves itself, which fetch.ts hands to its own app (D64,
// section 18.2).
func (s *TypeScriptServer) CallsInProcess() bool {
	return slices.ContainsFunc(s.Clients, func(c *TypeScriptClient) bool { return c.InProcess })
}

// WorkersImports are the names fetch.ts imports from the HTTP runtime's
// ./workers entry (D64): the per-isolate builder and the client's address
// always (a job's and a worker's entry takes the builder alone, to keep a
// formula evaluator, #1314); the readers of the string bindings, and of the
// secret ones when a config has a Secret<T> field, when it reads a config;
// the binding lookup, with the transport through a service binding and the
// credential of a workerd bundle, when the server calls an API another
// server serves, lists a bucket or reaches a D1 database; and the reader of
// that bundle's keys when an API verifies its callers.
func (s *TypeScriptServer) WorkersImports() []string {
	var out []string
	if s.BindsServices() || len(s.Buckets) > 0 || len(s.Databases) > 0 || len(s.MemoryStores) > 0 {
		out = append(out, "binding")
	}
	if len(s.MemoryStores) > 0 {
		out = append(out, "openDurableObjectMemoryStore")
	}
	if s.Job == nil && s.Worker == nil {
		// A job's scheduled.ts and a worker's drain.ts build per firing and
		// serve no request.
		out = append(out, "perIsolate", "requestIP")
	} else if s.FormulasIsolate != "" {
		// They keep the formula evaluator from one firing to the next
		// (#1314).
		out = append(out, "perIsolate")
	}
	if s.BindsServices() {
		out = append(out, "serviceFetch")
	}
	if s.ReadsBindings() || s.Worker != nil {
		// drain.ts reads its concurrency and its window from the bindings.
		out = append(out, "stackEnvOf")
	}
	if len(s.SecretBindings()) > 0 {
		out = append(out, "stackEnvWithSecrets")
	}
	if s.WakesQueues() {
		out = append(out, "installQueueWakes", "queueWakesSettled")
	}
	if s.Worker != nil {
		// drain.ts starts its other instances' claim loops (#670) and its
		// self-wakes through its own wake relay.
		out = append(out, "fanOutFiring", "scheduleSelfWake")
	}
	if s.BindsServices() {
		out = append(out, "workerdServiceCredential")
	}
	if slices.ContainsFunc(s.APIs, func(a *TypeScriptAPI) bool { return a.Callers != "" }) {
		out = append(out, "workerdServiceKeys")
	}
	return out
}

// WakesQueues reports whether a Workers entrypoint installs the queue
// wakes its Worker's QUEUE_WAKES binding names and hands each invocation's
// waitUntil the wakes it sent (D151): one that reaches a database, a
// Postgres one through Hyperdrive or a D1 one through its binding, on
// either of which a worker on Workers claims (#702), so its enqueues, its
// deadlines and its events may leave a worker a message due before the
// worker's next firing.
func (s *TypeScriptServer) WakesQueues() bool {
	return s.Workers && len(s.Databases) > 0
}

// QueueWakeClass is the class a worker's drain.ts exports, the worker's
// Workflow, which a wake creates an instance of (D151).
func (s *TypeScriptServer) QueueWakeClass() string { return ir.QueueWakeClass }

// ImportsPostgres reports whether main.ts imports the HTTP runtime's
// ./postgres entry, for its pools. The repositories of a sqlite-first
// database import no pg (./orm/sqlite, D182).
func (s *TypeScriptServer) ImportsPostgres() bool {
	return len(s.PostgresDatabases()) > 0
}

// planPackage plans package.json's dependencies: each served API package,
// its implementation, each callee's SDK and the TypeScript types of each
// database an identity store reads, or a worker's queue is of, from the
// workspace; the HTTP
// runtime, which the workspace's root overrides with a checkout or the
// registry serves; and the third-party packages main.ts imports, the
// OpenTelemetry packages of the runtime's ./telemetry entry among them.
func (s *TypeScriptServer) planPackage() {
	deps := map[string]string{
		s.Naming.HTTPRuntimeNpmPackage: "*",
		"hono":                         s.Naming.TypeScript.HonoVersionOr(tsrestgen.HonoVersion),
	}
	maps.Copy(deps, TelemetryPackages)
	if s.Workers {
		// fetch.ts and scheduled.ts export through ./workers-telemetry.
		maps.Copy(deps, WorkersTelemetryPackages)
	}
	for _, a := range s.APIs {
		deps[a.Package] = "workspace:*"
		deps[a.ImplPackage] = "workspace:*"
	}
	if s.App != nil {
		deps[s.App.Package] = "workspace:*"
	}
	for _, c := range s.Clients {
		deps[c.Package] = "workspace:*"
	}
	for _, d := range s.Databases {
		if d.Store != "" {
			// main.ts imports the database's identity descriptor.
			deps[d.DescriptorPackage] = "workspace:*"
		}
	}
	if s.Worker != nil {
		// main.ts imports the queue's definition from the database's types.
		deps[s.Worker.Package] = "workspace:*"
	}
	for _, d := range s.Databases {
		if d.ORM != "" {
			// The entrypoint opens the database's repositories (D79).
			deps[d.ORMPackage] = "workspace:*"
		}
	}
	if s.EnvironmentSearch != nil {
		for _, src := range s.EnvironmentSearch.Sources {
			deps[src.Package] = "workspace:*"
		}
	}
	if s.Rules {
		// Which run a behavior through the behaviors' core (D103).
		deps[s.Naming.RulesNpmPackage] = "*"
	}
	if s.VersionGraphPool != "" {
		// The entrypoint builds a graph's facade over the version-graph
		// package's Postgres client (D138).
		deps[s.Naming.VersionGraphNpmPackage] = "*"
	}
	if s.Formulas != "" {
		// The entrypoint makes the formula evaluator (#1314).
		deps[s.Naming.FormulasNpmPackage] = "*"
	}
	dev := map[string]string{
		"@types/node": tsrestgen.NodeTypesVersion,
		"typescript":  tsrestgen.TypeScriptVersion,
	}
	if s.ImportsPostgres() {
		deps["pg"] = pgVersion
		dev["@types/pg"] = tsrestgen.PGTypesVersion
	}
	if len(s.CloudSQL) > 0 {
		deps[cloudSQLConnectorPackage] = cloudSQLConnectorVersion
	}
	if len(s.Buckets) > 0 {
		deps[storagePackage] = storageNodeVer
	}
	if len(s.MemoryStores) > 0 {
		deps[redisClientPackage] = redisClientVersion
	}
	sorted := func(m map[string]string) []NpmDependency {
		out := make([]NpmDependency, 0, len(m))
		for _, name := range slices.Sorted(maps.Keys(m)) {
			out = append(out, NpmDependency{Name: name, Spec: m[name]})
		}
		return out
	}
	s.Dependencies, s.DevDependencies = sorted(deps), sorted(dev)
}

// planTypeScriptDocker plans the Dockerfile, or says why there is none.
// The image builds superscalar's Node addon from the checkout the naming
// file's [paths] scalar_typescript names, which no published package ships
// yet, and the HTTP runtime's package from the one [paths]
// http_runtime_typescript names, and installs the workspace, whose root
// overrides both packages with their checkouts. Every directory it reads
// must lie under the build context.
func planTypeScriptDocker(in TypeScriptInput, s *TypeScriptServer, dir string) (*TypeScriptDocker, string, error) {
	if in.RepositoryRoot == "" {
		return nil, "no repository root to take as the build context", nil
	}
	if in.Paths.ScalarTypeScript == "" {
		return nil, "the naming file's [paths] scalar_typescript is unset, and the image builds superscalar's Node addon from a checkout, since no published package ships it yet; set it to a superscalar checkout's bindings/typescript", nil
	}
	if in.Paths.HTTPRuntimeTypeScript == "" {
		return nil, "the naming file's [paths] http_runtime_typescript is unset, and the image builds the HTTP runtime's package from a checkout, since none is published yet; set it to a superschematic checkout's runtime/http/typescript", nil
	}
	if s.servesGraphs() && in.Paths.VersionGraphTypeScript == "" {
		// A graph's facade loads the version-graph core's WebAssembly module,
		// which no published package ships: the image builds it from the
		// checkout the package lies in.
		return nil, fmt.Sprintf("the %s builds a version graph's facade (D138) over the version-graph package, %s, whose WebAssembly module no published package ships, and the naming file's [paths] versiongraph_typescript, the package the image builds it beside, is unset; set it to a superschematic checkout's runtime/versiongraph/typescript", s.Kind, s.Naming.VersionGraphNpmPackage), nil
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
	d := &TypeScriptDocker{}
	var ok bool
	if d.Workspace, ok = rel(in.OutputRoot); !ok {
		return nil, outside("the output root", in.OutputRoot), nil
	}
	if d.Context, ok = rel(dir); !ok {
		return nil, outside("the server's package", dir), nil
	}
	d.Dockerfile = path.Join(d.Context, DockerFile)
	if d.ScalarTypeScript, ok = rel(in.Paths.ScalarTypeScript); !ok {
		return nil, outside("superscalar's TypeScript binding", in.Paths.ScalarTypeScript), nil
	}
	d.ScalarWorkspace = path.Dir(path.Dir(d.ScalarTypeScript))
	if d.HTTPRuntime, ok = rel(in.Paths.HTTPRuntimeTypeScript); !ok {
		return nil, outside("the HTTP runtime's TypeScript package", in.Paths.HTTPRuntimeTypeScript), nil
	}
	link, err := filepath.Rel(filepath.Join(in.Paths.HTTPRuntimeTypeScript, "node_modules"), in.Paths.ScalarTypeScript)
	if err != nil {
		return nil, "", err
	}
	d.ScalarLink = filepath.ToSlash(link)

	// An install reads the workspace's root, its lockfile when the output
	// root's install wrote one, and the manifest of every member, which
	// patterns name, so the context does not depend on which services were
	// built before the stack. The server runs the packages it imports,
	// whole: every types package, whichever the generated packages it
	// imports reach, and each API package, SDK and implementation it
	// depends on. Outside the default output root the implementations are
	// the root's mirrors, its members under impl/ (D65), and no
	// implementation's own directory goes in.
	var implementations string
	if len(s.Mirrors) > 0 {
		implementations = d.Workspace + "/" + MirrorRoot + "/*"
	} else {
		if in.ImplementationRoot == "" {
			return nil, "no repository root to find the implementations under", nil
		}
		if implementations, ok = rel(filepath.Join(in.ImplementationRoot, filepath.FromSlash(in.Naming.OrDefault().TypeScriptImplementationGlob()))); !ok {
			return nil, outside("the TypeScript implementations at", in.Naming.OrDefault().TypeScriptImplementationGlob()), nil
		}
	}
	d.Include = []string{
		d.Workspace + "/package.json",
		d.Workspace + "/bun.lock*",
		d.Workspace + "/types/typescript",
		d.Workspace + "/sdk/typescript/*/package.json",
		d.Workspace + "/api/*/package.json",
		d.Workspace + "/server/*/*/package.json",
		implementations + "/package.json",
		d.Context,
	}
	if len(s.Mirrors) == 0 && in.ImplementationRoot != "" {
		appGlob := in.Naming.OrDefault().TypeScriptAppGlob()
		matches, _ := filepath.Glob(filepath.Join(in.ImplementationRoot, filepath.FromSlash(appGlob), TypeScriptPackageFile))
		if s.App != nil || len(matches) > 0 {
			appsRel, ok := rel(filepath.Join(in.ImplementationRoot, filepath.FromSlash(appGlob)))
			if ok {
				d.Include = append(d.Include, appsRel+"/"+TypeScriptPackageFile)
			} else if s.App != nil {
				return nil, outside("the TypeScript apps at", appGlob), nil
			}
		}
	}
	// The standalone packages the output root holds (#1098) are members of
	// its workspace too, whose manifests an install reads. A root without
	// one has the context it had.
	if matches, _ := filepath.Glob(filepath.Join(in.OutputRoot, filepath.FromSlash(tsgen.StandalonePackagePattern), TypeScriptPackageFile)); len(matches) > 0 {
		d.Include = append(d.Include, d.Workspace+"/"+tsgen.StandalonePackagePattern+"/"+TypeScriptPackageFile)
	}
	var runtime []string
	for _, name := range slices.Sorted(maps.Keys(in.PackageDirs)) {
		r, ok := rel(in.PackageDirs[name])
		if !ok {
			return nil, outside("package "+name+", at", in.PackageDirs[name]), nil
		}
		d.Include = append(d.Include, r)
		if r != d.Workspace && !strings.HasPrefix(r, d.Workspace+"/") {
			runtime = append(runtime, r)
		}
	}
	// Any other directory-listed provider that joined the output workspace
	// needs its package.json in the build context so bun install can read
	// every workspace member (#608, #702).
	if workspaceProviders, err := tsgen.WorkspaceProviderDirs(in.OutputRoot); err == nil {
		for _, pdir := range workspaceProviders {
			r, ok := rel(pdir)
			if !ok || slices.Contains(d.Include, r) {
				continue
			}
			d.Include = append(d.Include, r+"/"+TypeScriptPackageFile)
		}
	}
	// Directory-listed providers served by this server get a fallback link
	// to the server's HTTP runtime copy in Dockerfile when their own
	// package.json omits the HTTP runtime (#608, #702, #807).
	needRuntimeLink, err := tsgen.PathProvidersNeedingRuntimeLink(in.ProviderDirs, s.Naming.HTTPRuntimeNpmPackage)
	if err != nil {
		return nil, "", err
	}
	seenProvider := map[string]bool{}
	for _, pdir := range needRuntimeLink {
		r, ok := rel(pdir)
		if !ok || seenProvider[r] {
			continue
		}
		seenProvider[r] = true
		runtimeTarget := path.Join(d.Context, "node_modules", s.Naming.HTTPRuntimeNpmPackage)
		runtimeDest := path.Join(r, "node_modules", s.Naming.HTTPRuntimeNpmPackage)
		runtimeScopeDir := path.Dir(runtimeDest)
		runtimeLink, err := filepath.Rel(filepath.FromSlash(runtimeScopeDir), filepath.FromSlash(runtimeTarget))
		if err != nil {
			return nil, "", err
		}
		d.Providers = append(d.Providers, tsProviderDocker{
			Dir:             r,
			RuntimeScopeDir: runtimeScopeDir,
			RuntimeLink:     filepath.ToSlash(runtimeLink),
		})
	}
	slices.SortFunc(d.Providers, func(a, b tsProviderDocker) int { return strings.Compare(a.Dir, b.Dir) })
	d.Include = append(d.Include, d.ScalarTypeScript, d.HTTPRuntime,
		d.ScalarWorkspace+"/Cargo.toml", d.ScalarWorkspace+"/Cargo.lock", d.ScalarWorkspace+"/crates")
	if versionGraph := in.Paths.VersionGraphTypeScript; versionGraph != "" {
		// The workspace's root overrides the version-graph runtime too, so
		// an install reads its manifest, though the server may not import
		// it.
		vg, ok := rel(versionGraph)
		if !ok {
			return nil, outside("the version-graph runtime's TypeScript package", versionGraph), nil
		}
		if !s.servesGraphs() {
			d.Include = append(d.Include, vg+"/package.json")
		} else {
			// The versiongraph stage builds the core's WebAssembly module
			// from its crate beside the package, as the package's build does,
			// and the build stage emits the package's dist/ with it, which
			// the workspace's root overrides the package with (D138).
			crate, ok := rel(filepath.Join(filepath.Dir(versionGraph), "rust"))
			if !ok {
				return nil, outside("the version-graph core's crate beside", versionGraph), nil
			}
			d.VersionGraph = &tsVersionGraphDocker{TypeScript: vg, Crate: crate}
			d.Include = append(d.Include, vg, crate)
		}
	}
	if rules := in.Paths.RulesTypeScript; rules != "" && !s.Rules {
		// And the behaviors' core (D103), whose package the server does
		// not reach: it opens the repositories of no database whose
		// fields are behaviors.
		r, ok := rel(rules)
		if !ok {
			return nil, outside("the behaviors' core's TypeScript package", rules), nil
		}
		d.Include = append(d.Include, r+"/package.json")
	}
	if s.Rules {
		// The rules stage builds the core's WebAssembly module from the
		// engine's Cargo workspace, and the build stage emits the
		// package's dist/ with it, which the workspace's root overrides
		// the package with (D103).
		rules, why := planTSRulesDocker(in.Paths.RulesTypeScript, s.Kind, root, rel)
		if rules == nil {
			return nil, why, nil
		}
		d.Rules = rules
		d.Include = append(d.Include, rules.TypeScript)
		if rules.Prebuilt == nil {
			// A stage that fetches the prebuilt module reads no source.
			d.Include = append(d.Include, rules.Workspace)
			d.Include = append(d.Include, rules.Crates...)
		}
	}
	if formulas := in.Paths.FormulasTypeScript; formulas != "" || s.Formulas != "" {
		if formulas == "" {
			return nil, fmt.Sprintf("the %s opens the repositories of a database with a Formulas field that gives its source (#1314), which it settles with the formula evaluator, and the naming file's [paths] formulas_typescript, the evaluator's npm package, which no release publishes yet, is unset; set it to a superschematic checkout's runtime/formulas/typescript", s.Kind), nil
		}
		f, ok := rel(formulas)
		if !ok {
			return nil, outside("the formula evaluator's TypeScript package", formulas), nil
		}
		if s.Formulas == "" {
			// The workspace's root overrides the evaluator's package too,
			// so an install reads its manifest, though the server does
			// not import it.
			d.Include = append(d.Include, f+"/package.json")
		} else {
			// The build stage emits the package's dist/, which the
			// workspace's root overrides the package with.
			d.Formulas = f
			d.Include = append(d.Include, f)
		}
	}
	slices.Sort(d.Include)
	d.Include = slices.Compact(d.Include)
	slices.Sort(runtime)
	d.Runtime = append([]string{d.Workspace}, slices.Compact(runtime)...)
	// What a checkout builds, which the image builds again.
	d.Exclude = []string{d.ScalarTypeScript + "/dist", d.ScalarTypeScript + "/native", d.HTTPRuntime + "/dist"}
	if d.Rules != nil {
		d.Exclude = append(d.Exclude, d.Rules.TypeScript+"/dist", d.Rules.TypeScript+"/prebuilt")
	}
	if d.VersionGraph != nil {
		d.Exclude = append(d.Exclude, d.VersionGraph.TypeScript+"/dist", d.VersionGraph.TypeScript+"/prebuilt")
	}
	if d.Formulas != "" {
		d.Exclude = append(d.Exclude, d.Formulas+"/dist")
	}
	return d, "", nil
}

// planTSRulesDocker plans the rules stage of a checkout's Dockerfile from
// the behaviors' core's npm package at rulesTS (D103), or says why it cannot:
// the package, the engine's Cargo workspace of the checkout it lies in,
// runtime/engine/rust, which builds the core's WebAssembly module
// (superschematic-rules-wasm), and the crates that workspace reaches by
// path must be under the build context, root. When the checkout's
// prebuilt.pin pins a rules family its sources key, the stage fetches the
// module from that prerelease instead (pinnedRulesPrebuilt).
func planTSRulesDocker(rulesTS, kind, root string, rel func(string) (string, bool)) (*tsRulesDocker, string) {
	if rulesTS == "" {
		return nil, fmt.Sprintf("the %s opens the repositories of a database whose fields are behaviors (D103), which run them through the behaviors' core, and the naming file's [paths] rules_typescript, the core's npm package, whose WebAssembly module the image builds from the checkout it lies in, is unset; set it to a superschematic checkout's runtime/rules/typescript", kind)
	}
	pkg, ok := rel(rulesTS)
	if !ok {
		return nil, fmt.Sprintf("the behaviors' core's TypeScript package %s lies outside the repository root %s, the build context", rulesTS, root)
	}
	workspace, crates, why := rulesWorkspace(rulesTS, "the behaviors' core's package", root, rel)
	if why != "" {
		return nil, why
	}
	checkout := filepath.Dir(filepath.Dir(filepath.Dir(rulesTS)))
	return &tsRulesDocker{TypeScript: pkg, Workspace: workspace, Crates: crates, Prebuilt: pinnedRulesPrebuilt(checkout)}, ""
}

// manifestName reads the name of the manifest at dir.
func manifestName(dir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, TypeScriptPackageFile))
	if err != nil {
		return "", err
	}
	var manifest struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return "", fmt.Errorf("%s: %w", filepath.Join(dir, TypeScriptPackageFile), err)
	}
	return manifest.Name, nil
}

// ImplementationPackage is the npm name of the TypeScript implementation
// of service at dir: its package.json's name, or the scaffold's when dir
// holds no package.json yet. The server's package.json depends on the
// implementation by that name, so a package.json without one fails.
func ImplementationPackage(n naming.Naming, service, dir string) (string, error) {
	name, err := manifestName(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return n.OrDefault().NpmImplementationPackage(service), nil
	}
	if err != nil {
		return "", fmt.Errorf("the implementation of %s: %w", service, err)
	}
	if name == "" {
		return "", fmt.Errorf("the implementation of %s, at %s, has a package.json with no name, and the server's package.json depends on it by name; name it, as the scaffold names it %s", service, dir, n.OrDefault().NpmImplementationPackage(service))
	}
	return name, nil
}

// AppPackage is the npm name of the TypeScript app of service at dir: its
// package.json's name, or the scaffold's when dir holds no package.json yet
// (D78, #654).
func AppPackage(n naming.Naming, service, app, dir string) (string, error) {
	name, err := manifestName(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return n.OrDefault().NpmAppImplementationPackage(service, app), nil
	}
	if err != nil {
		return "", fmt.Errorf("app %s of %s: %w", app, service, err)
	}
	if name == "" {
		return "", fmt.Errorf("app %s of %s, at %s, has a package.json with no name, and the app's entrypoint depends on it by name; name it, as the scaffold names it %s", app, service, dir, n.OrDefault().NpmAppImplementationPackage(service, app))
	}
	return name, nil
}

// WriteTypeScript writes the entrypoint package into dir: main.ts,
// package.json and tsconfig.json, and the Dockerfile with its ignore file
// when s.Docker is planned. A job's main.ts runs the job
// (job.ts.tmpl), a worker's its claim loop (worker.ts.tmpl), and a
// behavior worker's its table's behavior queues (behavior_worker.ts.tmpl,
// D103); every
// main.ts template takes the wiring they share from wiring.ts.tmpl. A
// server some environment places on Workers also gets fetch.ts, its
// Workers entrypoint, bundle.ts, which bundles it, and workers.d.ts,
// which declares the cloudflare:workers module fetch.ts imports; a job
// some environment places on Cron Triggers gets scheduled.ts in place of
// fetch.ts (D64), and a worker some environment places on Workers drain.ts
// (D92).
func WriteTypeScript(s *TypeScriptServer, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("servergen: %w", err)
	}
	main := "main.ts.tmpl"
	switch {
	case s.Job != nil:
		main = "job.ts.tmpl"
	case s.Worker != nil && s.Worker.Behavior != nil:
		main = "behavior_worker.ts.tmpl"
	case s.Worker != nil:
		main = "worker.ts.tmpl"
	case s.Deriver != nil:
		main = "table_deriver.ts.tmpl"
	case s.App != nil:
		main = "app_main.ts.tmpl"
	}
	files := []struct{ template, name string }{
		{main, TypeScriptMainFile},
		{"package.json.tmpl", TypeScriptPackageFile},
		{"tsconfig.json.tmpl", TypeScriptConfigFile},
	}
	if s.Docker != nil {
		files = append(files, struct{ template, name string }{"Dockerfile.ts.tmpl", DockerFile}, struct{ template, name string }{"dockerignore.ts.tmpl", DockerIgnoreFile})
	}
	if s.Workers && s.Job != nil {
		// A job's Workers entrypoint runs on its Cron Trigger (D64).
		files = append(files,
			struct{ template, name string }{"scheduled.ts.tmpl", TypeScriptScheduledFile},
			struct{ template, name string }{"bundle.ts.tmpl", TypeScriptBundleFile},
			struct{ template, name string }{"workers.d.ts.tmpl", TypeScriptWorkersTypesFile},
		)
	} else if s.Workers && s.Worker != nil {
		// A worker's claims for a window at each firing of its Cron
		// Trigger (D92), a behavior worker's on each of its table's
		// behavior queues (D151).
		drain := "drain.ts.tmpl"
		if s.Worker.Behavior != nil {
			drain = "behavior_drain.ts.tmpl"
		}
		files = append(files,
			struct{ template, name string }{drain, TypeScriptDrainFile},
			struct{ template, name string }{"bundle.ts.tmpl", TypeScriptBundleFile},
			struct{ template, name string }{"workers.d.ts.tmpl", TypeScriptWorkersTypesFile},
		)
	} else if s.Workers {
		files = append(files,
			struct{ template, name string }{"fetch.ts.tmpl", TypeScriptFetchFile},
			struct{ template, name string }{"bundle.ts.tmpl", TypeScriptBundleFile},
			struct{ template, name string }{"workers.d.ts.tmpl", TypeScriptWorkersTypesFile},
		)
	}
	for _, f := range files {
		if err := render(f.template, filepath.Join(dir, f.name), s); err != nil {
			return fmt.Errorf("servergen: %s %s: %w", s.Kind, s.Name, err)
		}
	}
	return nil
}
