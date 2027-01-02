// Package servergen writes the entrypoint of a stack's server
// (docs/stack-model.md, sections 8.1, 8.2 and 8.6). A Go server's is a
// module at `<output-root>/server/<stack>/<server>/` holding main.go,
// go.mod and a Dockerfile. main.go loads each served API's config, connects
// one pool per database, builds one SDK client per API called, builds each
// API's implementation from its Deps and mounts every API's routes on one
// handler beside /healthz and /readyz, and starts the HTTP runtime's trace
// export, which the environment turns on (D67). cloudsql.go beside it connects a
// database through the Cloud SQL connector, on a server that some
// environment places on Cloud SQL, and buckets.go opens each bucket on GCS,
// or on an emulator that serves its API, on a server whose APIs list one
// (D54). A TypeScript server's is a package at
// the same place, whose main.ts does the same on Bun (typescript.go), and
// a Rust server's a crate there, whose main.rs does the same on tokio, a
// member of the output root's Cargo workspace (rust.go, workspace.go). The
// generator package plans what each server serves from the stack and the
// APIs' server outputs; this package turns that plan into files.
package servergen

import (
	"bytes"
	"embed"
	"fmt"
	"go/format"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"text/template"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/goutil"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	"github.com/parable-work/superschematic/internal/release"
	ir "github.com/parable-work/superschematic/ir"
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

// GoVersion is the go directive of the modules this package writes and the
// Go image the Dockerfile builds in (goutil.GoVersion, tools.env's
// GO_VERSION).
const GoVersion = goutil.GoVersion

// RustVersion is the Rust image the Dockerfile builds the static archives
// in: tools.env's RUST_VERSION, which scripts/superscalar-dep.sh and
// scripts/versiongraph-archive.sh build them with, since archives two Rust
// releases built do not link into one binary. A Rust server's image builds
// the server with it, and its crate states it as its rust-version (D57).
const RustVersion = rustutil.RustVersion

// TopcoatCLIVersion is the topcoat-cli release a Topcoat Rust app's
// Dockerfile installs to bundle static assets beside the release binary:
// tools.env's TOPCOAT_CLI_VERSION (#654).
const TopcoatCLIVersion = "0.12.1"

// RustCraneliftNightly is the opt-in nightly toolchain pinned in tools.env
// (RUST_CRANELIFT_NIGHTLY) for local rustc_codegen_cranelift dev builds.
// Production images and release builds always remain on stable RustVersion.
const RustCraneliftNightly = "nightly-2026-12-01"

// The files of an entrypoint module.
const (
	MainFile         = "main.go"
	CloudSQLFile     = "cloudsql.go"
	BucketsFile      = "buckets.go"
	MemoryStoresFile = "memorystores.go"
	ModFile          = "go.mod"
	DockerFile       = "Dockerfile"
	DockerIgnoreFile = "Dockerfile.dockerignore"
)

// The versions of the third-party modules main.go imports, those the
// generated API and ORM modules require, and of the Cloud SQL Go connector
// cloudsql.go imports, whose own pgx requirement is pgxVersion.
const (
	chiVersion          = "v5.4.0"
	pgxVersion          = "v5.11.0"
	zapVersion          = "v1.28.0"
	cloudSQLConnVersion = "v1.25.3"
)

// cloudSQLConnModule is the Cloud SQL Go connector's module.
const cloudSQLConnModule = "cloud.google.com/go/cloudsqlconn"

// The GCS Go client buckets.go imports, and the version of
// google.golang.org/api it requires, whose iterator and option packages
// buckets.go imports too (D54).
const (
	storageModule    = "cloud.google.com/go/storage"
	storageVersion   = "v1.69.0"
	googleAPIModule  = "google.golang.org/api"
	googleAPIVersion = "v0.288.0"
)

// The Redis client memorystores.go imports (D75).
const (
	redisModule  = "github.com/redis/go-redis/v9"
	redisVersion = "v9.23.0"
)

// ZeroVersion is the version a go.mod requires a module at that a replace
// points at a directory, as the generated modules require one another.
const ZeroVersion = goutil.ZeroVersion

// Module is a Go module the entrypoint's go.mod requires, and the directory
// a replace points it at.
type Module struct {
	// Path is the module path.
	Path string

	// Version is the version required; ZeroVersion when empty.
	Version string

	// Dir is the module's directory, absolute, or "" for no replace.
	Dir string

	// Pinned replaces every version of the module with Version, which the
	// module proxy serves: a module of the release that generates the
	// server, which no [paths] key names a checkout of. The generated
	// modules require it at a version only a checkout's replace resolves.
	Pinned bool

	// Direct is true for a module main.go imports a package of.
	Direct bool
}

// Implementation is where an API's implementation package lives
// (docs/stack-model.md, section 8.5).
type Implementation struct {
	// Dir is the package's directory, at the naming file's
	// [implementation_paths] go template.
	Dir string

	// Import is the package's import path.
	Import string

	// Module is the path of the module that holds the package, and
	// ModuleDir its directory.
	Module    string
	ModuleDir string
}

// APIInput is one API a server serves.
type APIInput struct {
	// Output is the API's Go server output, with its config, its Deps and
	// the modules its go.mod reaches.
	Output *apigen.APIOutput

	// Implementation is where its implementation lives.
	Implementation Implementation

	// CORS is true when a site of the stack calls the API: its server then
	// answers CORS for the origins its CORS field lists (D55).
	CORS bool
}

// Input is what a server's entrypoint is planned from.
type Input struct {
	// Stack is the stack's name, the service that declares it; Server is
	// the server's name in the stack.
	Stack  string
	Server string

	// Dir is the module's directory, ServerDir.
	Dir string

	// APIs are the APIs the server serves, sorted by service.
	APIs []APIInput

	// Modules are the modules the server's go.mod requires beside the
	// third-party ones main.go imports: the generated modules, the
	// runtime modules and the implementations' modules.
	Modules []Module

	// Naming names the entrypoint's module and the runtime packages
	// main.go imports.
	Naming naming.Naming

	// RepositoryRoot is the Dockerfile's build context: the repository
	// root, or the naming file's [paths] build_context. Every directory a
	// replace points at must lie under it, or no Dockerfile is written.
	RepositoryRoot string

	// ScalarGo is the directory of the scalar library's Go binding, the
	// naming file's [paths] scalar_go. The Dockerfile builds its static
	// archive from the workspace that holds it. Without it the Dockerfile
	// downloads the static archives Release ships, or, from a binary that
	// names none, no Dockerfile is written.
	ScalarGo string

	// Release is the release of superschematic that generates the
	// entrypoint (D47, amended).
	Release release.Release

	// VersionGraphGo is the directory of the version graph's Go binding,
	// when a database the server connects to declares a version graph. The
	// Dockerfile builds its static archive from the crate beside it.
	VersionGraphGo string

	// CloudSQL are the DB services some environment of the stack connects
	// the server to with a Cloud SQL connector configuration. The server
	// links the Cloud SQL connector when one of them is a database it
	// connects to.
	CloudSQL []string

	// RulesGo is the directory of the rules module (D103), when a database
	// the server connects to has a table whose fields are behaviors, whose
	// ORM requires it: it links the behaviors' core's static archive, which
	// a checkout's Dockerfile builds from the engine's Cargo workspace, the
	// rules-wasm crate's staticlib, and a release's archives hold.
	RulesGo string

	// FormulasGo is the directory of the formula evaluator's module
	// (#1314), when a database the server connects to has a formula that
	// gives its source. The module is pure Go, so the Dockerfile copies it
	// and builds nothing for it.
	FormulasGo string

	// Image is what the stack adds to the entrypoint's image, nil when it
	// adds nothing (D144).
	Image *ImageInput

	// linksRules is true when an API's Deps holds the ORM of a database
	// whose tables' fields are behaviors (D103), whose binary links the
	// behaviors' core's archive.
	linksRules bool

	// linksFormulas is true when an API's Deps holds the ORM of a database
	// with a formula that gives its source (#1314), which the entrypoint
	// settles with the formula evaluator.
	linksFormulas bool

	// Job, when set, plans the entrypoint of a job of the one API in APIs
	// rather than a server's (D52): Server is then the job's deployable.
	Job *JobInput
	// Worker, when set, plans the entrypoint of a worker of the one API in
	// APIs (D53): Server is then the worker's deployable.
	Worker *WorkerInput
	// Deriver, when set, plans the entrypoint of a deriver of tables of the
	// one API in APIs (D146): Server is then the deriver's deployable.
	Deriver *DeriverInput
	// App, when set, plans the entrypoint of an app of the one API in APIs
	// (D78, #654): Server is then the app's deployable.
	App *GoAppInput

	// EnvironmentSearch, when set, names the stack's search database and
	// source databases for environment-wide search (@stack({ search }), #740).
	EnvironmentSearch *EnvironmentSearchInput
}

// JobInput is the job a job's entrypoint runs.
type JobInput struct {
	// Name is the job's @job class.
	Name string

	// TimeoutSeconds bounds one try and Retries is how many times a failed
	// try is run again, as its @job says: a TypeScript job's scheduled.ts
	// runs its tries itself, within one Cron Trigger's run (D64). Zero
	// TimeoutSeconds is ir.DefaultJobTimeoutSeconds.
	TimeoutSeconds int
	Retries        int
}

// WorkerInput is the worker a worker's entrypoint runs.
type WorkerInput struct {
	// Name is the worker's @worker class.
	Name string

	// GraceSeconds is how long the worker lets its running handlers finish
	// once it is told to stop.
	GraceSeconds int
}

// DeriverInput is the deriver a deriver's entrypoint runs (D74).
type DeriverInput struct {
	// Name is the deriver's @deriver class.
	Name string
}

// AppInput is the app an app's entrypoint runs (D78).
type AppInput struct {
	// Name is the app's @app class.
	Name string

	// Implementation is the app's crate, the program the project writes
	// at the naming file's [implementation_paths] rust_app template
	// (ReadRustApp).
	Implementation RustImplementation
}

// GoAppInput is the app a Go app's entrypoint runs (D78, #654).
type GoAppInput struct {
	// Name is the app's @app class.
	Name string

	// Implementation is the app's Go package, the program the project
	// writes at the naming file's [implementation_paths] go_app template.
	Implementation Implementation
}

// GoApp is the app a Go app's entrypoint runs (D78, #654): its @app class,
// its Parts type in the API package, and the app package its main imports
// and calls Serve on.
type GoApp struct {
	apigen.AppInfo
	Package string
	Import  string

	// APIField is the config field of the http edge from the app to its
	// API's own server (#1394), empty for an app that does not call it.
	APIField string
}

// CallsOwnAPI reports whether the entrypoint is of an app that calls its
// API's own server over HTTP (#1394).
func (s *Server) CallsOwnAPI() bool { return s.App != nil && s.App.APIField != "" }

// ownAPIField is the config field of the http edge from an app to the server
// of its own API, api, when the app calls it (#1394), and empty otherwise.
// The API's EnvConfig holds no such field, since the API does not call
// itself, so the app's entrypoint reads it.
func ownAPIField(calls bool, api string, n naming.Naming) string {
	if !calls {
		return ""
	}
	return n.OrDefault().DerivedFields.FieldNames().Field(ir.EdgeHTTP, api)
}

// ServerDir is where the entrypoint of server in stack is written; a job's
// is beside the servers', under the job's deployable name.
func ServerDir(outputRoot, stack, server string) string {
	return filepath.Join(StackDir(outputRoot, stack), server)
}

// StackDir is where the entrypoints of every server of stack are written.
func StackDir(outputRoot, stack string) string {
	return filepath.Join(outputRoot, "server", stack)
}

// ModulePath is the module path of the entrypoint of server in stack.
func ModulePath(n naming.Naming, stack, server string) string {
	return n.OrDefault().GoModuleRoot + "/server/" + stack + "/" + server
}

// Server is a planned entrypoint, what the templates read: a server's, or
// a job's when Job is set.
type Server struct {
	Stack  string
	Name   string
	Module string
	Naming naming.Naming

	// Kind is "server", or "job" for a job's entrypoint; Binary is the
	// name the image builds the binary under.
	Kind   string
	Binary string

	// Job is what a job's entrypoint runs, nil for a server.
	Job *Job

	// Worker is what a worker's entrypoint runs, nil for a server and a
	// job (D53).
	Worker *Worker

	// Deriver is what a deriver's entrypoint runs, nil for every other
	// (D146).
	Deriver *Deriver

	// App is what a Go app's entrypoint runs, nil for every other (D78, #654).
	App *GoApp

	// GoVersion and RustVersion are the toolchain pins.
	GoVersion   string
	RustVersion string

	APIs      []*API
	Databases []*Database
	Clients   []*Client

	// Loopback is the server's loopback key, nil without one: a server
	// has one when it calls an API it serves itself whose operations have a
	// service clause (docs/stack-model.md, section 9.9).
	Loopback *Loopback

	// FormulasSubject is who the process settles the sources of formulas as
	// (#1314), the first API's whose database has a Formulas field that
	// gives its source: the entrypoint starts the evaluator and gives it to
	// the rules module, which settles with it. Empty for a process with no
	// such database.
	FormulasSubject string

	// Buckets are the buckets the server opens once, for every API that
	// lists it. With one, buckets.go opens each on GCS, or on an emulator
	// that serves its API, and go.mod requires GCS's Go client; with none
	// the server does not link it (D54).
	Buckets []*Bucket

	// MemoryStores are the memory stores the entrypoint opens once, for
	// every API that lists it. With one, memorystores.go opens each on
	// Redis, or disabled, and go.mod requires go-redis; with none the
	// entrypoint does not link it (D75).
	MemoryStores []*MemoryStore

	// CloudSQL are the databases, by service and sorted, that some
	// environment places on Cloud SQL. When there is one, cloudsql.go
	// connects them through the Cloud SQL connector, which go.mod
	// requires; with none the server does not link it.
	CloudSQL []string

	// Requires are the go.mod's direct requires and Indirect its
	// indirect ones, sorted by path; Replaces point each module that has
	// a directory at it.
	Requires []Require
	Indirect []Require
	Replaces []Replace

	// Docker is the Dockerfile's plan, nil when none is written, and
	// NoDocker says why.
	Docker *Docker

	// EnvironmentSearch holds the stack-level environment search wiring when
	// the entrypoint serves or indexes environment-wide search (#740).
	EnvironmentSearch *GoEnvironmentSearch
	// DrainJitterMs is the max outputs.api.subscriptions.drainJitterMs across
	// served APIs (#927). Zero closes subscriptions immediately on shutdown.
	DrainJitterMs int
	NoDocker      string
}

// Pinned reports whether a replace takes a module of the release from the
// module proxy.
func (s *Server) Pinned() bool {
	return slices.ContainsFunc(s.Replaces, func(r Replace) bool { return r.Version != "" })
}

// Loopback is a server's loopback key (docs/stack-model.md, section 9.9):
// a call between two APIs the server serves reaches it on its own loopback
// address, and no connector gives it a credential. So the server generates
// an Ed25519 key pair when it starts, which only its process holds; each
// client of an API it serves whose operations have a service clause sends
// a token signed with it, and the service authenticator of each API it
// serves with a service clause accepts the key beside its callers field,
// as the server serving Serves. Var is its variable in run, and its
// parameter's name where it is passed.
type Loopback struct {
	Var    string
	Serves []string
}

// planLoopback is the loopback key of a server that calls an API it serves
// itself, whose operations have a service clause, and which of its clients
// send it, by index: apis are the APIs it serves, apiOf giving each one's
// service and whether its operations have a service clause, clients its
// clients, clientOf giving the service each calls, and take the variable
// of the key. It is nil, and no client sends it, when no client calls such
// an API.
func planLoopback[A, C any](apis []A, apiOf func(A) (string, bool), clients []C, clientOf func(C) string, take func(string) string) (*Loopback, []bool) {
	serves := make([]string, len(apis))
	guarded := map[string]bool{}
	for i, a := range apis {
		service, guard := apiOf(a)
		serves[i] = service
		guarded[service] = guard
	}
	sends := make([]bool, len(clients))
	for i, c := range clients {
		sends[i] = guarded[clientOf(c)]
	}
	if !slices.Contains(sends, true) {
		return nil, sends
	}
	return &Loopback{Var: take("loopback"), Serves: serves}, sends
}

// Job is the job a job's entrypoint runs: its @job class and the method of
// the API's Jobs interface that runs it. A TypeScript job on Workers also
// reads the timeout of a try, and how many tries a run makes, from it
// (scheduled.ts, D64).
type Job struct {
	Name   string
	Method string

	TimeoutSeconds int
	Tries          int
}

// Worker is the worker a worker's entrypoint runs (D53): its @worker class,
// the method of the API's Workers interface that handles a message, the
// queue it claims from, a class of Database, the API's database, its
// concurrency unless the environment sets one, and its grace.
type Worker struct {
	Name         string
	Method       string
	Queue        string
	Database     *Database
	Concurrency  int
	GraceSeconds int

	// Behavior is set for a @behaviorWorker (D103), whose handler the
	// API's generator writes: its main runs the table's behavior queues
	// and builds no Deps or Workers, unless the table's behaviors emit
	// events, each of which it hands to a method of the implementation's
	// Workers, which it builds from the API's Deps (D104). Method is empty
	// then. Nil for an ordinary worker.
	Behavior *apigen.BehaviorWorkerInfo

	// Runtime is set for a @worker of a queue the runtime handles (D190,
	// D192, D187; apigen.WorkerInfo.Runtime): its main builds the API's
	// Deps, with the runtime wired, and runs the queue the API package's
	// QueueFunc builds, calling no NewWorkers.
	Runtime   string
	QueueFunc string

	// TenantScoped reports whether Queue carries a tenant_id column (#923):
	// worker entrypoints restore the tenant context before invoking the
	// handler. Shared across Go, TypeScript, and Rust servergen.
	TenantScoped bool
}

// Background reports whether the entrypoint is a job's, a worker's or a
// deriver's, which serves no request: it mounts no routes, listens on no
// port, verifies no end user or caller, and decrypts no payload.
func (s *Server) Background() bool {
	return s.Job != nil || s.Worker != nil || s.Deriver != nil
}

// Deriver is the deriver a Go deriver's entrypoint runs (D146): its
// @deriver class, the field of the API's Derivers that holds it, the tables
// it fills and a method per derived field, and Database, the API's
// database, whose repositories it pulls and settles through.
type Deriver struct {
	apigen.GoDeriver
	Database *Database
}

// DerivedPermissions are the permissions the deriver holds as a behavior
// caller: each Derived config's permission, which the core asks of a pull
// and a settle.
func (d *Deriver) DerivedPermissions() []string {
	var out []string
	for _, permission := range d.Permissions {
		if !slices.Contains(d.Schemas, permission) {
			out = append(out, permission)
		}
	}
	return out
}

// BehaviorWorker reports whether the entrypoint is a behavior worker's
// (D103): it opens the API's database and its ORM, and runs the queues of
// the worker's generated handler, building no Deps and no implementation
// unless it hands events on (EventWorker).
func (s *Server) BehaviorWorker() bool {
	return s.Worker != nil && s.Worker.Behavior != nil
}

// EventWorker reports whether the entrypoint is a behavior worker's whose
// table's behaviors emit events (D104): it builds the API's Deps and the
// implementation's Workers, as a @worker's entrypoint does, and hands each
// event to the Workers method of its use and kind.
func (s *Server) EventWorker() bool {
	return s.BehaviorWorker() && s.Worker.Behavior.Emits()
}

// ImportWorker reports whether the entrypoint is the worker of an API's
// @imports("work") queue (#820): it builds the implementation, whose
// ImportPerson and PermissionMatcher its importers use, and no Workers.
func (s *Server) ImportWorker() bool {
	return s.Worker != nil && s.Worker.Runtime == apigen.RuntimeImports
}

// QueuesFunc is the function of the API package that returns a behavior
// worker's queues (D103), as apigen writes it.
func (w *Worker) QueuesFunc() string {
	return apigen.WorkerInfo{Name: w.Name, Behavior: w.Behavior}.QueuesFunc()
}

// Require is a go.mod require line.
type Require struct {
	Path    string
	Version string
}

// Replace is a go.mod replace line: the module at its directory, relative
// to the module, or, with a Version, the module at that version.
type Replace struct {
	Path    string
	Dir     string
	Version string
}

// Line is the replace entry as go.mod writes it.
func (r Replace) Line() string {
	if r.Version != "" {
		return r.Path + " => " + r.Path + " " + r.Version
	}
	return r.Path + " => " + r.Dir
}

// API is a served API in main.go.
type API struct {
	Service string
	// Var is the stem of its variables; Package and Impl are the import
	// names of its API package and its implementation.
	Var     string
	Package string
	Impl    string
	Module  string
	Import  string

	// Config is true when the API has an EnvConfig, which Deps holds;
	// Public when its Config takes the database and the auth middleware;
	// Encrypted when it takes a payload decryptor; ServiceAuth when it
	// takes a service authenticator, which an operation's service clause
	// needs (D37); Identity when it authenticates with the identity
	// runtime over the user model (D50), so its Config takes the identity
	// service, built over its database's identity store, in place of an
	// auth middleware; ManualRoutes when it takes the handlers of its
	// @manualRouteRegistration operations, which the implementation's
	// NewManualRoutes builds from Deps (D51); Behaviors when it serves a
	// table's behavior operations, which run through the ORM of its
	// database, so its Config takes the database too (D103); and Tables
	// when it serves table operations, which are served from the tables
	// of its database through the same ORM (D106).
	Config bool
	Public bool
	// CustomAuth is true when the server builds and passes the
	// implementation's AuthMiddleware(deps) to Config.AuthMiddleware: a
	// public non-identity API, or a non-public non-user-model API whose
	// behavior routes require an end-user caller.
	CustomAuth  bool
	Encrypted   bool
	ServiceAuth bool
	Identity    bool
	// EmailConfirmation is true when the API's identity service serves
	// @userSessions({ emailConfirmation }) (#815): the entrypoint passes
	// it the API package's WithEmailConfirmation, over Deps.Notifier when
	// the API's database has a notifier (NotifierVerifier) and nil
	// otherwise.
	EmailConfirmation   bool
	NotifierVerifier    bool
	NotifierPushDevices bool
	ManualRoutes        bool
	Behaviors           bool
	// PermissionMatcher is true when the API's Implementations holds the
	// project's own PermissionMatcher, which the server passes to
	// RegisterRoutes (D103): an API whose behavior caller names a
	// permission (apigen.APIOutput.HasBehaviorPermissions).
	PermissionMatcher bool
	// AgentsMatcher is true when Wire builds the API's agent dispatcher
	// (apigen.APIOutput.HasWiredAgents): the server hands it the
	// Implementations' PermissionMatcher after New (#587).
	AgentsMatcher bool
	Tables        bool
	// Graphs is true when the API serves a version graph's operations,
	// which read through the ORM of its database and run through each
	// graph's facade, GraphsOf its ORM (D138).
	Graphs bool
	// RowFeatures is true when the API serves a table's references and
	// files, which run through the ORM of its database (#723), and
	// Attachments when one of them reads the bucket that holds the files,
	// AttachmentsOf its Deps.
	RowFeatures bool
	Attachments bool
	// AccessGrants is true when the API lists the active grants, which
	// are read through the ORM of its database (#735).
	AccessGrants bool

	// Shares is true when the API's database keeps share links, or the API
	// serves them or its invitations, which RegisterRoutes takes the
	// database's ORM for (#1360).
	Shares bool
	// Triage is true when the API serves the inbound path's triage, which
	// runs through Deps.Inbound (#746).
	Triage bool
	// Importers is true when the entrypoint builds the API's importers
	// (#820): a server for the start and cancel routes, and the worker of
	// their queue. ImportsIdentity is true when they look a person up in
	// the identity store of the API's user model.
	Importers       bool
	ImportsIdentity bool

	// Moderation is true when the API serves @moderationOperations (#931),
	// which run through the moderation service the API package builds over
	// its database.
	Moderation bool

	// Erasure is true when the API serves @erasureOperations (#926), which
	// run through the erasure service the API package builds over its
	// database.
	Erasure bool

	// WebhookEndpoints is true when the API serves
	// @webhookEndpointOperations (#821), which run through the service the
	// API package builds from what its MCP endpoint's event store has.
	WebhookEndpoints bool

	// CORS is true when a site of the stack calls the API, whose server
	// then answers CORS for the origins its CORS field lists, with
	// CORSMethods, the methods of its operations, sorted (D55).
	CORS        bool
	CORSMethods []string

	// Database is the ORM Deps.DB holds, nil without one.
	Database *Database

	// AuthDatabase is the ORM of the API's auth schema when it differs from
	// Database (a public API whose graph operations run on another database,
	// D138); nil when they are the same database.
	AuthDatabase *Database

	// GraphDatabase is the ORM of the API's graph database when it differs
	// from Database (a public API whose Deps.DB is its auth schema while its
	// graph operations run on another database, D138); nil when they are the
	// same database.
	GraphDatabase *Database

	// Calls are Deps' clients.
	Calls []Call

	// Buckets are Deps' buckets (D54).
	Buckets []BucketUse

	// MemoryStores are Deps' memory stores, and RateLimitStore the one the
	// API's @rateLimit routes count in, its config's rateLimitStore (D75).
	MemoryStores   []MemoryStoreUse
	RateLimitStore *MemoryStore

	// ClientVersions is true for an API whose config says clientVersions
	// (D143): its routes take the minimums its EnvConfig read from
	// MIN_CLIENT_VERSIONS.
	ClientVersions bool

	// Idempotent is true for an API with an @idempotent operation, whose
	// Config takes the store of their keys: the entrypoint builds it over
	// the pool of the API's database, on the table the API package names
	// (D140).
	Idempotent bool

	// Providers is true for an API whose Deps holds runtime providers
	// (D159, D184), which the entrypoint reads from its config with the
	// API package's ProvidersOf.
	Providers bool

	// CallerKeys is true for a server's API whose routes take a provider's
	// key, a provider its config lists calling the app (#744): the API
	// package's CallerAuthenticator wraps the auth step of its routes,
	// outermost, around the grants' or its AuthMiddleware, or is the step
	// of an API with neither.
	CallerKeys bool

	// Wiring is the runtime the entrypoint wires over the API's database
	// (D190, D192, D187, D180), nil for none (go_wiring.go).
	Wiring *apigen.DepsWiring

	// EnvironmentSearch and EnvironmentCopy hold the stack-level environment
	// search options wired into this API's Wiring (#740).
	EnvironmentSearch *GoEnvironmentSearch
	EnvironmentCopy   *GoEnvironmentCopy

	// MCP is true for a server's API that serves its MCP endpoint (D81,
	// #660), MCPConfirmationKey the expression of its config that holds the
	// key the endpoint signs confirmations with (go_mcp.go), and
	// MCPConfirmationStore the memory store it claims confirmation nonces
	// in across replicas (#668), nil for the in-process fallback.
	MCP                  bool
	MCPConfirmationKey   string
	MCPConfirmationStore *MemoryStore

	// MCPTasks and MCPEvents are the tables of the durable task and event
	// sets the endpoint keeps its tasks and events in (#1106), in
	// Database, nil for none: the entrypoint builds each over the
	// database's handle, runs the task work queue's worker in process,
	// and wakes events/stream on MCPEventsHub, which a Postgres LISTEN on
	// the event log's channel, MCPEventsListener, feeds, or which is the
	// SQLite file's commit-hook hub.
	MCPTasks          *apigen.GoMCPTasks
	MCPEvents         *apigen.GoMCPEvents
	MCPEventsHub      string
	MCPEventsListener string

	// Subscriptions is the variable of the subscribe.Hub passed as
	// Config.Subscriptions when this API serves @subscribable operations
	// (#696). Empty when none or for a background entrypoint.
	Subscriptions string

	// Multi-tenancy metadata (#923), shared across Go, TypeScript, and Rust
	// servergen planning.
	HasTenancy                bool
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

// TenancyModeConst returns the Go tenancy.Mode constant name for a.TenancyMode.
func (a *API) TenancyModeConst() string {
	switch a.TenancyMode {
	case ir.TenancyResolvePathPrefix:
		return "ModePathPrefix"
	case ir.TenancyResolveIssuerClaim:
		return "ModeIssuerClaim"
	default:
		return "ModeHost"
	}
}

// TenantMiddlewareVar is the variable of the API's tenant middleware in main.go.
func (a *API) TenantMiddlewareVar() string { return a.Var + "TenantMiddleware" }

// BuildsTenantMiddlewareInMain reports whether main.go constructs a
// tenancy.Middleware directly (backed by IdentityStore for user-model APIs, or
// issuer-claim mode when no DB lookup applies).
func (a *API) BuildsTenantMiddlewareInMain() bool {
	return a.HasTenancy && (a.Identity || (!a.DefaultTenantLookupFromDB && a.TenancyMode == ir.TenancyResolveIssuerClaim))
}

// PassesTenantMiddleware reports whether main.go builds and passes a
// TenantMiddleware variable into RegisterRoutes (and wraps wired routes when
// present).
func (a *API) PassesTenantMiddleware() bool {
	if !a.HasTenancy {
		return false
	}
	if a.BuildsTenantMiddlewareInMain() {
		return true
	}
	return a.DefaultTenantLookupFromDB && a.Wiring != nil && a.Wiring.Serves()
}

// ConfigDB is the database passed to Config.DB and the API's identity store:
// AuthDatabase when the API's auth schema differs from Deps.DB, else Database.
func (a *API) ConfigDB() *Database {
	if a.AuthDatabase != nil {
		return a.AuthDatabase
	}
	return a.Database
}

// GraphsDB is the database passed to GraphsOf: GraphDatabase when the API's
// graph database differs from Deps.DB, else Database.
func (a *API) GraphsDB() *Database {
	if a.GraphDatabase != nil {
		return a.GraphDatabase
	}
	return a.Database
}

// Call is a client in an API's Deps.
type Call struct {
	Field  string
	Client *Client
}

// BucketUse is a bucket in an API's Deps.
type BucketUse struct {
	Field  string
	Bucket *Bucket

	// ContentAddressed is true for a bucket Deps holds as a content
	// bucket, which puts at most MaxBytes (D142).
	ContentAddressed bool
	MaxBytes         int64
}

// Bucket is a bucket the server opens once, for every API that lists it
// (D54).
type Bucket struct {
	Service string
	Var     string

	// Field is the derived config field the bucket's connection is read
	// from, and From the expression that reads it from the first listing
	// API's config.
	Field string
	From  string
}

// MemoryStoreUse is a memory store in an API's Deps.
type MemoryStoreUse struct {
	Field string
	Store *MemoryStore
}

// MemoryStore is a memory store the entrypoint opens once, for every API
// that lists it (D75).
type MemoryStore struct {
	Service string
	Var     string

	// Field is the derived config field the store's connection is read
	// from, and From the expression that reads it from the first listing
	// API's config.
	Field string
	From  string
}

// Database is a database the server connects to once, for every API on it.
type Database struct {
	Service string
	Var     string
	Package string
	Module  string

	// Identity is true when an API on the database authenticates with
	// the identity runtime: the server builds one identity store over
	// the database's pool, from the descriptor constant of its Go types,
	// whose import name and module are Types and TypesModule.
	Identity    bool
	Types       string
	TypesModule string

	// Idempotency is true when an API on the database keeps the keys of
	// its @idempotent operations in it (D140): the entrypoint opens the
	// database/sql handle over the pool that each one's store reads
	// through, as the identity store does. MCPStores is true when an
	// API's MCP endpoint keeps its tasks or events in it (#1106), which
	// read through that handle too.
	// Moderation is true when an API's moderation service runs on it (#931),
	// through that handle again.
	Idempotency bool
	MCPStores   bool
	Moderation  bool
	// Erasure is true when an API's erasure service runs on it (#926),
	// through that handle again.
	Erasure bool

	// Field is the derived config field the connection is read from, and
	// From the expression that reads it from the first API's config.
	Field string
	From  string

	// FieldKeys is the expression of the first API's config that holds the
	// keys of the database's Encrypted<T> fields, which the ORM opens with
	// (D85): every API on the database holds the one secret. Empty for a
	// database without one.
	FieldKeys string

	// Queues is true when the database declares a queue: the entrypoint
	// gives its ORM's OnEnqueue the wakes the environment holds, so an
	// enqueue starts the queue's worker where it runs in drain mode
	// (D145).
	Queues bool

	// SQLite is a database whose DB service lists sqlite first (D116): the
	// entrypoint opens its SQLite file in a pool's place, and the ORM's
	// repositories, the identity store and the idempotency keys run on it.
	SQLite bool

	// LoadFromEnv is true when the entrypoint reads this database's
	// stackconfig.Database directly via stackconfig.LoadDatabaseFrom rather
	// than from an API's EnvConfig (used for the stack's search database, #740).
	LoadFromEnv bool

	// SubscriptionsHub and SubscriptionsListener are the subscribe.Hub and
	// Postgres LISTEN listener variables created when at least one served API
	// on this database has @subscribable operations (#696). For SQLite
	// databases, SubscriptionsHub is populated and SubscriptionsListener is
	// empty (in-process SQLite commit hooks feed SubscriptionsHub).
	SubscriptionsHub      string
	SubscriptionsListener string

	// SubscriptionsStore is the memory store SubscriptionsHub shares its
	// notices through with the server's other replicas (#696): the
	// rateLimitStore of the first API on the hub that lists a memory
	// store, else its first listed store; nil when none lists one.
	// SubscriptionsChannel and SubscriptionsDetach are the variables of
	// the store's channel ref and of the bridge's detach.
	SubscriptionsStore   *MemoryStore
	SubscriptionsChannel string
	SubscriptionsDetach  string

	// Signals is true when a table of the database composes a behavior
	// that declares signals (D77's primitive 2): with SubscriptionsHub set,
	// the entrypoint gives its ORM's OnBehaviorSignals the hub's publish,
	// so the signals a committed transaction sent reach the streams open on
	// their rows, and through SubscriptionsStore the other replicas'
	// (#1169), as a TypeScript server's onBehaviorSignals does.
	Signals bool
}

// Client is an SDK client of an API called, built once for every API
// that calls it, by the function Constructor names.
type Client struct {
	Service     string
	Var         string
	Constructor string
	Package     string
	Module      string
	Type        string

	// From is the expression that reads the callee's endpoint from the
	// first calling API's config.
	From string

	// Loopback is true when the callee is an API the server serves itself
	// whose operations have a service clause: the client then sends the
	// server's loopback credential when its endpoint carries none.
	Loopback bool
}

// Docker is a Dockerfile's plan. Paths are relative to the repository
// root, slash-separated.
type Docker struct {
	// Dockerfile is the Dockerfile's path, Context the module's directory.
	Dockerfile string
	Context    string

	// ScalarGo is the scalar library's Go binding and ScalarWorkspace the
	// Cargo workspace that holds it.
	ScalarGo        string
	ScalarWorkspace string

	// VersionGraphGo is the version graph's Go binding and
	// VersionGraphCrate its crate, empty when no database declares one.
	VersionGraphGo    string
	VersionGraphCrate string

	// Rules is where the rules stage builds the behaviors' core's archive
	// from, nil when no database the entrypoint connects to has a table
	// whose fields are behaviors, or it downloads the release's archives
	// (D103).
	Rules *rulesDocker

	// Archives, when set, are the static archives of the release the
	// build stage downloads, in place of the stages that build them from
	// checkouts.
	Archives *Archives

	// LinksRules is true when the binary links the behaviors' core's
	// archive (D103): the rules stage builds it, or the release's archives
	// hold it.
	LinksRules bool

	// Image is what the stack adds to the image, nil when it adds
	// nothing (D144).
	Image *Image

	// Include are the paths the build context holds.
	Include []string
}

// Archives are a release's static archives for the platforms an image
// builds for, which the Dockerfile downloads.
type Archives struct {
	// Version is the release.
	Version string

	// Base is where the release's assets download from.
	Base string

	// Platforms are the image's platforms, by GOARCH.
	Platforms []ArchivePlatform
}

// ArchivePlatform is the archives tarball for linux and one GOARCH, and
// its hex SHA-256.
type ArchivePlatform struct {
	GOARCH string
	Name   string
	SHA256 string
}

// archiveArches are the architectures an image builds for, linux's.
var archiveArches = []string{"amd64", "arm64"}

// reserved are the names main.go and cloudsql.go declare or import beside
// the served APIs' own: an API, database or client never takes one.
var reserved = []string{
	"chi", "chimiddleware", "context", "dependency", "dispatch", "draining", "err", "errors", "fmt", "handler", "http", "json",
	"logger", "main", "net", "newHandler", "os", "pgxpool", "run", "runtimemiddleware", "serve", "served", "serviceCredential",
	"signal", "stackconfig", "stop", "atomic", "syscall", "time", "writeJSON", "zap", "connect", "ctx", "api", "apis",
	"serviceauth", "serviceAuthenticator", "endpoint", "cfg", "token", "headers",
	"connectCloudSQL", "cloudSQLDialer", "cloudSQLDial", "cloudSQLConfig",
	"identity", "identityConfig", "stdlib", "method", "requested", "idempotency",
	"jobs", "started",
	"openBucket", "openGCSBucket", "contentBucket", "closeBuckets", "gcsBucket", "gcsClient", "gcsClients", "emulatorEndpoint", "emulatorSigner",
	"emulatorSigning", "emulatorKey", "objectOf", "bucket", "storage", "iterator", "option", "io", "rand", "rsa",
	"x509", "pem", "strings", "sync", "url",
	"workers", "worker", "queue", "concurrency",
	"cloudSQLProxy", "cloudSQLDialerOf", "runtimemiddleware", "identity", "serviceauth", "streams", "filepath", "slog",
	"keywordValue", "apperror", "principal", "stop",
	"openMemoryStore", "openRedisStore", "redisStore", "redisOptions", "memoryStoreRetryBackoff", "installRedisLog",
	"isConnectionError", "redis", "maintnotifications", "memorystore", "runtimemcp", "tls", "strconv",
	"wiredIdentityCORS", "wiredTenancy", "tenancy", "prefixedRedisStore", "crosstable", "addr", "parts", "port", "defaultPort",
}

// goNames hands out identifiers no other declaration of main.go takes.
func goNames() *codegen.NameAllocator {
	return codegen.NewNameAllocator("", token.IsKeyword, reserved...)
}

// varStem is a service's name as the stem of a Go variable: shop-orders is
// shopOrders.
func varStem(service string) string {
	public := goutil.GoPublicIdentifier(service)
	return strings.ToLower(public[:1]) + public[1:]
}

// packageName is a service's name as a Go package name: shop-orders is
// shoporders.
func packageName(service string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(service) {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteRune(c)
		}
	}
	name := b.String()
	if name == "" || (name[0] >= '0' && name[0] <= '9') {
		name = "s" + name
	}
	return name
}

// Plan plans the entrypoint of one server. It refuses a server whose APIs
// register one method and path between them, since one router answers
// each once, and an API whose generated Config cannot be filled. With
// in.Job it plans a job's entrypoint instead (D52): one API, the job's,
// whose Deps it builds as a server does, and no routes.
func Plan(in Input) (*Server, error) {
	s := &Server{
		Stack:       in.Stack,
		Name:        in.Server,
		Module:      ModulePath(in.Naming, in.Stack, in.Server),
		Naming:      in.Naming.OrDefault(),
		Kind:        "server",
		Binary:      "server",
		GoVersion:   GoVersion,
		RustVersion: RustVersion,
	}
	switch {
	case in.Job != nil:
		if len(in.APIs) != 1 {
			return nil, fmt.Errorf("stack %s: job %s runs a job of %d APIs; a job belongs to one", in.Stack, in.Server, len(in.APIs))
		}
		o := in.APIs[0].Output
		i := slices.IndexFunc(o.Jobs, func(j apigen.JobInfo) bool { return j.Name == in.Job.Name })
		if i < 0 {
			return nil, fmt.Errorf("stack %s: job %s runs %s of %s, which declares no such job", in.Stack, in.Server, in.Job.Name, o.SchemaName)
		}
		s.Kind, s.Binary = "job", "job"
		s.Job = &Job{Name: o.Jobs[i].Name, Method: o.Jobs[i].Method}
	case in.Worker != nil:
		if len(in.APIs) != 1 {
			return nil, fmt.Errorf("stack %s: worker %s runs a worker of %d APIs; a worker belongs to one", in.Stack, in.Server, len(in.APIs))
		}
		o := in.APIs[0].Output
		i := slices.IndexFunc(o.Workers, func(w apigen.WorkerInfo) bool { return w.Name == in.Worker.Name })
		if i < 0 {
			return nil, fmt.Errorf("stack %s: worker %s runs %s of %s, which declares no such worker", in.Stack, in.Server, in.Worker.Name, o.SchemaName)
		}
		if o.Deps.Database == "" {
			return nil, fmt.Errorf("stack %s: worker %s of %s claims queue %s, and %s connects to no database", in.Stack, in.Server, o.SchemaName, o.Workers[i].Queue, o.SchemaName)
		}
		grace := in.Worker.GraceSeconds
		if grace <= 0 {
			grace = ir.DefaultWorkerGraceSeconds
		}
		s.Kind, s.Binary = "worker", "worker"
		s.Worker = &Worker{
			Name:         o.Workers[i].Name,
			Method:       o.Workers[i].Method,
			Queue:        o.Workers[i].Queue,
			Concurrency:  o.Workers[i].Concurrency,
			GraceSeconds: grace,
			Behavior:     o.Workers[i].Behavior,
			TenantScoped: o.Workers[i].TenantScoped,
		}
		if o.Workers[i].Runtime != "" {
			s.Worker.Runtime, s.Worker.QueueFunc = o.Workers[i].Runtime, o.Workers[i].QueueFunc()
		}
	case in.Deriver != nil:
		if len(in.APIs) != 1 {
			return nil, fmt.Errorf("stack %s: deriver %s runs a deriver of %d APIs; a deriver belongs to one", in.Stack, in.Server, len(in.APIs))
		}
		o := in.APIs[0].Output
		d := o.GoDeriver(in.Deriver.Name)
		if d == nil {
			return nil, fmt.Errorf("stack %s: deriver %s runs %s of %s, which declares no such deriver of tables (D146)", in.Stack, in.Server, in.Deriver.Name, o.SchemaName)
		}
		if o.Deps.Database == "" || !o.Deps.Rules {
			return nil, fmt.Errorf("stack %s: deriver %s of %s fills the Derived fields of %s through the repositories of its database, and %s connects to no database whose tables compose behaviors", in.Stack, in.Server, o.SchemaName, strings.Join(d.Schemas, ", "), o.SchemaName)
		}
		s.Kind, s.Binary = "deriver", "deriver"
		s.Deriver = &Deriver{GoDeriver: *d}
	case in.App != nil:
		if len(in.APIs) != 1 {
			return nil, fmt.Errorf("stack %s: app %s runs an app of %d APIs; an app belongs to one", in.Stack, in.Server, len(in.APIs))
		}
		o := in.APIs[0].Output
		info := o.App(in.App.Name)
		if info == nil {
			return nil, fmt.Errorf("stack %s: app %s runs %s of %s, which declares no such @app", in.Stack, in.Server, in.App.Name, o.SchemaName)
		}
		s.Kind, s.Binary = "app", "app"
		s.App = &GoApp{AppInfo: *info, Import: in.App.Implementation.Import, APIField: ownAPIField(info.CallsAPI, o.SchemaName, in.Naming)}
	case len(in.APIs) == 0:
		return nil, fmt.Errorf("stack %s: server %s serves no API", in.Stack, in.Server)
	default:
		if err := checkRoutes(in); err != nil {
			return nil, err
		}
	}
	taken := goNames()
	for _, a := range in.APIs {
		if o := a.Output; o.Deps.FormulaSource != "" && s.FormulasSubject == "" {
			s.FormulasSubject = ir.BehaviorWorkerSubject(o.SchemaName, formulasBehavior)
			// What main.go names for the evaluator, which a service of an
			// entrypoint without one may take.
			for _, name := range []string{"formulas", "rules", "evaluator"} {
				taken.Take(name)
			}
		}
	}
	apis := make([]*API, len(in.APIs))
	for i, a := range in.APIs {
		o := a.Output
		stem := taken.Take(varStem(o.SchemaName))
		pkg := taken.Take(packageName(o.SchemaName))
		apis[i] = &API{
			Service: o.SchemaName,
			Var:     stem,
			Package: pkg,
			Impl:    taken.Take(pkg + "impl"),
			Module:  o.ModulePath,
			Import:  a.Implementation.Import,
			Config:  o.HasEnvConfig(),
			// Deps holds the runtime providers of the API's slots, which
			// the entrypoint reads from its config (D159, D184).
			Providers:                 o.Deps.Providers != nil && o.HasEnvConfig(),
			HasTenancy:                o.HasTenancy,
			TenancyMode:               o.TenancyMode,
			FailClosedOnUnknownHost:   o.FailClosedOnUnknownHost,
			TenancyIssuerClaim:        o.TenancyIssuerClaim,
			TenantTable:               o.TenantTable,
			TenantTableSQL:            o.TenantTableSQL,
			TenantHostField:           o.TenantHostField,
			TenantHostColumn:          o.TenantHostColumn,
			TenantKeyField:            o.TenantKeyField,
			TenantKeyColumn:           o.TenantKeyColumn,
			TenantKeyIsUUID:           o.TenantKeyIsUUID,
			DefaultTenantLookupFromDB: o.DefaultTenantLookupFromDB(),
		}
		if !s.Background() {
			// A job, worker or deriver serves no request: it mounts no routes,
			// verifies no end user or caller, and builds no identity service.
			// An app serves its own routes over the API's auth and handlers,
			// so it receives Identity/AuthMiddleware and ServiceAuthenticator
			// but does not mount the API's generated router.
			apis[i].Public = o.IsPublic
			apis[i].ServiceAuth = o.HasServiceCallers
			apis[i].Identity = o.Auth.Identity
			apis[i].EmailConfirmation = o.Auth.Identity && o.EmailConfirmation != ""
			apis[i].NotifierVerifier = apis[i].EmailConfirmation && o.Deps.Wiring != nil && o.Deps.Wiring.Notifier != ""
			apis[i].NotifierPushDevices = o.Auth.Identity && o.Deps.Wiring != nil && o.Deps.Wiring.PushDevices
			if s.App == nil {
				apis[i].CustomAuth = o.ScaffoldsAuthMiddleware()
				apis[i].Encrypted = o.HasEncryptedEndpoints
				apis[i].Idempotent = o.HasIdempotent()
				apis[i].ManualRoutes = o.HasManualRoutes()
				apis[i].Behaviors = o.HasBehaviorEndpoints()
				apis[i].PermissionMatcher = o.HasBehaviorPermissions()
				apis[i].AgentsMatcher = o.HasWiredAgents()
				apis[i].Tables = o.HasTableEndpoints()
				apis[i].Graphs = o.HasGraphEndpoints()
				apis[i].RowFeatures = o.HasRowFeatureEndpoints()
				apis[i].AccessGrants = o.HasAccessGrantEndpoints()
				apis[i].Shares = o.HasShareEndpoints() || o.HasShareLinks()
				apis[i].Triage = o.HasTriageEndpoints()
				apis[i].Moderation = o.HasModerationService()
				apis[i].Erasure = o.HasErasureService()
				apis[i].WebhookEndpoints = o.HasWebhookEndpoints()
				apis[i].Importers = o.HasImporters()
				apis[i].Attachments = o.RowFeatureBucket() != ""
				// A provider that calls the app with its key runs as itself on
				// the API's routes (#744), whether the API authenticates with
				// its own middleware or the identity service.
				apis[i].CallerKeys = apis[i].Providers && o.Deps.Providers.CallerKeys
				if a.CORS {
					apis[i].CORS = true
					apis[i].CORSMethods = endpointMethods(o)
				}
			}
		}
	}
	if s.ImportWorker() {
		apis[0].Importers = true
	}
	for i, a := range in.APIs {
		apis[i].ImportsIdentity = apis[i].Importers && a.Output.Auth.Identity
	}
	if s.App != nil {
		s.App.Package = taken.Take(apigen.AppPackageName(s.App.Name))
	}
	databases := map[string]*Database{}
	clients := map[string]*Client{}
	buckets := map[string]*Bucket{}
	stores := map[string]*MemoryStore{}
	for i, a := range in.APIs {
		o, api := a.Output, apis[i]
		derived := map[string]string{}
		if o.EnvConfig != nil {
			for _, f := range o.EnvConfig.Derived {
				derived[string(f.Kind)+" "+f.Service] = f.GoName
				if f.Kind == ir.EdgeSQL || f.Kind == ir.EdgeBucket || f.Kind == ir.EdgeMemoryStore {
					derived[string(f.Kind)+" field "+f.Service] = f.Key
				}
			}
		}
		if o.IsPublic && o.Deps.Database != o.UpstreamSchema && !o.HasGraphEndpoints() {
			return nil, fmt.Errorf("stack %s: server %s serves %s, whose Deps database %q is not its auth database %q", in.Stack, in.Server, o.SchemaName, o.Deps.Database, o.UpstreamSchema)
		}
		openExtraDB := func(service, module string) *Database {
			if d := databases[service]; d != nil {
				return d
			}
			stem := taken.Take(varStem(service))
			d := &Database{
				Service: service,
				Var:     stem,
				Package: taken.Take(packageName(service) + "orm"),
				Module:  module,
			}
			if goName, ok := derived[string(ir.EdgeSQL)+" "+service]; ok && api.Config {
				d.Field = derived[string(ir.EdgeSQL)+" field "+service]
				d.From = api.Var + "Config." + goName
			} else {
				d.Field = in.Naming.OrDefault().DerivedFields.FieldNames().Field(ir.EdgeSQL, service)
				d.LoadFromEnv = true
			}
			databases[service] = d
			s.Databases = append(s.Databases, d)
			if slices.Contains(in.CloudSQL, service) && !slices.Contains(s.CloudSQL, service) {
				s.CloudSQL = append(s.CloudSQL, service)
			}
			return d
		}
		if db := o.Deps.Database; db != "" {
			d := databases[db]
			if d == nil {
				goName, ok := derived[string(ir.EdgeSQL)+" "+db]
				if !ok || !api.Config {
					return nil, fmt.Errorf("stack %s: server %s serves %s, whose config has no field for its database %s", in.Stack, in.Server, o.SchemaName, db)
				}
				stem := taken.Take(varStem(db))
				d = &Database{
					Service: db,
					Var:     stem,
					Package: taken.Take(packageName(db) + "orm"),
					Module:  o.Deps.ORMModule,
					Field:   derived[string(ir.EdgeSQL)+" field "+db],
					From:    api.Var + "Config." + goName,
				}
				if keys := o.Deps.FieldKeys; keys != "" {
					d.FieldKeys = api.Var + "Config." + keys
				}
				d.Queues = o.Deps.Queues
				d.Signals = o.Deps.Signals
				if o.Deps.SQLite {
					// A Go server, job and worker open the SQLite file
					// (D116), and a worker claims its queue there (#717),
					// with the keys of its Encrypted<T> fields (D85, D180).
					d.SQLite = true
				}
				databases[db] = d
				s.Databases = append(s.Databases, d)
				if slices.Contains(in.CloudSQL, db) {
					s.CloudSQL = append(s.CloudSQL, db)
				}
			}
			api.Database = d
		}
		if o.IsPublic && o.HasGraphEndpoints() && o.UpstreamSchema != "" && o.Deps.Database != o.UpstreamSchema {
			api.AuthDatabase = openExtraDB(o.UpstreamSchema, o.ORMModule)
		}
		if api.Behaviors && api.Database == nil {
			return nil, fmt.Errorf("stack %s: server %s serves %s, whose behavior operations run through the ORM of its database (D103), and it has no database", in.Stack, in.Server, o.SchemaName)
		}
		if api.Behaviors {
			if err := checkBehaviorCallers(in, o); err != nil {
				return nil, err
			}
		}
		if api.Tables && api.Database == nil {
			return nil, fmt.Errorf("stack %s: server %s serves %s, whose table operations are served from the tables of its database through its ORM (D106), and it has no database", in.Stack, in.Server, o.SchemaName)
		}
		if api.Tables {
			if err := checkTableCallers(in, o); err != nil {
				return nil, err
			}
		}
		if api.Graphs {
			if graphDB := o.GraphDatabase(); o.IsPublic && api.Database != nil && graphDB != "" && api.Database.Service != graphDB {
				api.GraphDatabase = openExtraDB(graphDB, in.Naming.OrDefault().GoORMModule(graphDB))
			}
			if api.GraphsDB() == nil {
				return nil, fmt.Errorf("stack %s: server %s serves %s, whose graph operations run through the ORM of its database (D138), and it has no database", in.Stack, in.Server, o.SchemaName)
			}
		}
		if api.Idempotent {
			if api.Database == nil {
				return nil, fmt.Errorf("stack %s: server %s serves %s, whose @idempotent operations keep their keys in its database (D140), and it has no database", in.Stack, in.Server, o.SchemaName)
			}
			api.Database.Idempotency = true
		}
		if api.Moderation {
			if api.Database == nil {
				return nil, fmt.Errorf("stack %s: server %s serves %s, whose moderation operations run over the tables of its database (#931), and it has no database", in.Stack, in.Server, o.SchemaName)
			}
			api.Database.Moderation = true
		}
		if api.Erasure {
			if api.Database == nil {
				return nil, fmt.Errorf("stack %s: server %s serves %s, whose erasure operations run over the tables of its database (#926), and it has no database", in.Stack, in.Server, o.SchemaName)
			}
			api.Database.Erasure = true
		}
		if o.HasSubscribableEndpoints() && !s.Background() && s.App == nil && api.Database != nil {
			if api.Database.SubscriptionsHub == "" {
				api.Database.SubscriptionsHub = taken.Take(varStem(api.Database.Service) + "Subscriptions")
				if !api.Database.SQLite {
					api.Database.SubscriptionsListener = taken.Take(varStem(api.Database.Service) + "SubscriptionListener")
				}
			}
			api.Subscriptions = api.Database.SubscriptionsHub
		}
		if jitter := o.SubscriptionsDrainJitterMs(); jitter > s.DrainJitterMs {
			s.DrainJitterMs = jitter
		}
		if api.Identity || api.ImportsIdentity {
			d := api.ConfigDB()
			if d == nil {
				return nil, fmt.Errorf("stack %s: server %s serves %s, which authenticates with the identity runtime and has no database to build its identity store over", in.Stack, in.Server, o.SchemaName)
			}
			if !d.Identity {
				d.Identity = true
				d.Types = taken.Take(packageName(d.Service) + "types")
				d.TypesModule = in.Naming.OrDefault().GoTypesModule(d.Service)
			}
		}
		if s.BehaviorWorker() && !s.EventWorker() {
			// A behavior worker builds no Deps: it opens the database alone,
			// whose ORM its handler runs on (D103), unless it hands events to
			// the implementation's Workers, which it builds from Deps (D104).
			continue
		}
		site := handleSite{Stack: in.Stack, Kind: s.Kind, Server: in.Server, Schema: o.SchemaName, Derived: derived, Config: api.Config}
		for _, call := range o.Deps.Calls {
			c, err := shareHandle(clients, &s.Clients, call.Service, func() (*Client, error) {
				goName, err := site.key(ir.EdgeHTTP, call.Service)
				if err != nil {
					return nil, err
				}
				return &Client{
					Service:     call.Service,
					Var:         taken.Take(varStem(call.Service) + "Client"),
					Constructor: taken.Take("new" + goutil.GoPublicIdentifier(call.Service) + "Client"),
					Package:     taken.Take(packageName(call.Service) + "sdk"),
					Module:      call.Module,
					Type:        call.Client,
					From:        api.Var + "Config." + goName,
				}, nil
			})
			if err != nil {
				return nil, err
			}
			api.Calls = append(api.Calls, Call{Field: call.Field, Client: c})
		}
		for _, b := range o.Deps.Buckets {
			h, err := shareHandle(buckets, &s.Buckets, b.Service, func() (*Bucket, error) {
				goName, err := site.key(ir.EdgeBucket, b.Service)
				if err != nil {
					return nil, err
				}
				return &Bucket{
					Service: b.Service,
					Var:     taken.Take(varStem(b.Service) + "Bucket"),
					Field:   derived[string(ir.EdgeBucket)+" field "+b.Service],
					From:    api.Var + "Config." + goName,
				}, nil
			})
			if err != nil {
				return nil, err
			}
			api.Buckets = append(api.Buckets, BucketUse{Field: b.Field, Bucket: h, ContentAddressed: b.ContentAddressed, MaxBytes: b.MaxBytes})
		}
		for _, m := range o.Deps.MemoryStores {
			h, err := shareHandle(stores, &s.MemoryStores, m.Service, func() (*MemoryStore, error) {
				goName, err := site.key(ir.EdgeMemoryStore, m.Service)
				if err != nil {
					return nil, err
				}
				return &MemoryStore{
					Service: m.Service,
					Var:     taken.Take(varStem(m.Service) + "Store"),
					Field:   derived[string(ir.EdgeMemoryStore)+" field "+m.Service],
					From:    api.Var + "Config." + goName,
				}, nil
			})
			if err != nil {
				return nil, err
			}
			api.MemoryStores = append(api.MemoryStores, MemoryStoreUse{Field: m.Field, Store: h})
			if m.Service == o.Deps.RateLimitStore && !s.Background() && s.App == nil {
				api.RateLimitStore = h
			}
		}
		// A job, worker, deriver or app does not mount the API's generated router.
		api.ClientVersions = o.HasEnvConfig() && o.EnvConfig.ClientVersions && !s.Background() && s.App == nil
		planMCP(api, o, s)
		if api.WebhookEndpoints && api.MCPEvents == nil {
			return nil, fmt.Errorf("stack %s: server %s serves %s, whose webhook endpoints are kept in the MCP event tables of its database (#821), and it opens no connection to it", in.Stack, in.Server, o.SchemaName)
		}
		if api.MCPEvents != nil {
			if api.Database.SQLite {
				// The SQLite file's commit hook wakes events/stream.
				if api.Database.SubscriptionsHub == "" {
					api.Database.SubscriptionsHub = taken.Take(varStem(api.Database.Service) + "Subscriptions")
				}
				api.MCPEventsHub = api.Database.SubscriptionsHub
			} else {
				api.MCPEventsHub = taken.Take(api.Var + "MCPEventsHub")
				api.MCPEventsListener = taken.Take(api.Var + "MCPEventsListener")
			}
		}
	}
	s.APIs = apis
	// A database's subscription hub shares its notices with the server's
	// other replicas through a memory store an API on it lists (#696).
	for _, api := range apis {
		d := api.Database
		if api.Subscriptions == "" || d == nil || d.SubscriptionsStore != nil {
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
		d.SubscriptionsChannel = taken.Take(d.SubscriptionsHub + "Channel")
		d.SubscriptionsDetach = taken.Take("detach" + goutil.GoPublicIdentifier(d.SubscriptionsHub))
	}
	s.planWiring(in)
	for _, a := range s.APIs {
		if a.Triage && (a.Wiring == nil || !a.Wiring.Inbound) {
			return nil, fmt.Errorf("stack %s: server %s serves %s, whose triage operations run through Deps.Inbound (#746), and it wires no inbound path", in.Stack, in.Server, a.Service)
		}
		if a.CORS && a.Wiring != nil {
			a.CORSMethods = mergeMethods(a.CORSMethods, wiredCORSMethods(a.Wiring))
		}
	}
	if s.Worker != nil {
		s.Worker.Database = apis[0].Database
	}
	if s.Deriver != nil {
		s.Deriver.Database = apis[0].Database
	}
	s.planGoEnvironmentSearch(in, databases, taken)
	s.planLoopback(taken)
	slices.Sort(s.CloudSQL)
	dir, err := filepath.Abs(in.Dir)
	if err != nil {
		return nil, err
	}
	if err := s.planModule(in, dir); err != nil {
		return nil, err
	}
	in.linksRules = slices.ContainsFunc(in.APIs, func(a APIInput) bool { return a.Output.Deps.Rules })
	in.linksFormulas = s.FormulasSubject != ""
	s.Docker, s.NoDocker, err = planDocker(in, dir)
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
// operations have a service clause, its loopback key, and marks each such
// client to send it (docs/stack-model.md, section 9.9). A job or a worker
// has none: an API it calls is served by another deployable, whose
// connector gives the call its credential.
func (s *Server) planLoopback(taken *codegen.NameAllocator) {
	if s.Background() || s.App != nil {
		return
	}
	var sends []bool
	s.Loopback, sends = planLoopback(s.APIs, func(a *API) (string, bool) { return a.Service, a.ServiceAuth },
		s.Clients, func(c *Client) string { return c.Service }, taken.Take)
	for i, c := range s.Clients {
		c.Loopback = sends[i]
	}
}

// planModule plans go.mod: the third-party modules main.go, cloudsql.go
// and buckets.go import, then in.Modules, each replaced by its directory.
func (s *Server) planModule(in Input, dir string) error {
	direct := []Require{{"go.uber.org/zap", zapVersion}}
	if !s.Background() && s.App == nil {
		direct = append(direct, Require{"github.com/go-chi/chi/v5", chiVersion})
	}
	if len(s.Databases) > 0 {
		direct = append(direct, Require{"github.com/jackc/pgx/v5", pgxVersion})
	}
	if len(s.CloudSQL) > 0 {
		direct = append(direct, Require{cloudSQLConnModule, cloudSQLConnVersion})
	}
	if len(s.Buckets) > 0 {
		direct = append(direct, Require{storageModule, storageVersion}, Require{googleAPIModule, googleAPIVersion})
	}
	if len(s.MemoryStores) > 0 {
		direct = append(direct, Require{redisModule, redisVersion})
	}
	seen := map[string]bool{}
	for _, r := range direct {
		seen[r.Path] = true
	}
	var indirect []Require
	for _, m := range in.Modules {
		if s.EnvironmentSearch != nil && m.Path == s.Naming.SchemaRuntimeGoModule {
			m.Direct = true
		}
		if seen[m.Path] {
			if m.Direct {
				if idx := slices.IndexFunc(indirect, func(r Require) bool { return r.Path == m.Path }); idx >= 0 {
					direct = append(direct, indirect[idx])
					indirect = slices.Delete(indirect, idx, idx+1)
				}
			}
			continue
		}
		seen[m.Path] = true
		version := m.Version
		if version == "" {
			version = ZeroVersion
		}
		if m.Direct {
			direct = append(direct, Require{m.Path, version})
		} else {
			indirect = append(indirect, Require{m.Path, version})
		}
		if m.Pinned {
			s.Replaces = append(s.Replaces, Replace{Path: m.Path, Version: version})
			continue
		}
		if m.Dir == "" {
			continue
		}
		rel, err := naming.RelPath(dir, m.Dir)
		if err != nil {
			return err
		}
		s.Replaces = append(s.Replaces, Replace{Path: m.Path, Dir: rel})
	}
	byPath := func(a, b Require) int { return strings.Compare(a.Path, b.Path) }
	slices.SortFunc(direct, byPath)
	slices.SortFunc(indirect, byPath)
	slices.SortFunc(s.Replaces, func(a, b Replace) int { return strings.Compare(a.Path, b.Path) })
	s.Requires, s.Indirect = direct, indirect
	return nil
}

// planDocker plans the Dockerfile, or says why there is none: every
// directory the build reads must lie under the repository root, the build
// context. The static archives come from the checkout of the scalar
// library's Go binding the naming file names, which the image builds
// them from, or, without one, from the release, which ships them.
func planDocker(in Input, dir string) (*Docker, string, error) {
	if in.RepositoryRoot == "" {
		return nil, "no repository root to take as the build context", nil
	}
	var archives *Archives
	if in.ScalarGo == "" {
		var why string
		if archives, why = releaseArchives(in.Release); archives == nil {
			return nil, why, nil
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
	d := &Docker{LinksRules: in.linksRules}
	var ok bool
	if d.Context, ok = rel(dir); !ok {
		return nil, fmt.Sprintf("the output root holding %s lies outside the repository root %s, the build context", dir, root), nil
	}
	d.Dockerfile = path.Join(d.Context, DockerFile)
	include := []string{d.Context}
	if archives != nil {
		d.Archives = archives
		if in.VersionGraphGo != "" {
			if d.VersionGraphGo, ok = rel(in.VersionGraphGo); !ok {
				return nil, fmt.Sprintf("the version graph's Go binding %s lies outside the repository root %s, the build context", in.VersionGraphGo, root), nil
			}
		}
		return finish(d, in, root, include, rel)
	}
	if d.ScalarGo, ok = rel(in.ScalarGo); !ok {
		return nil, fmt.Sprintf("superscalar's Go binding %s lies outside the repository root %s, the build context", in.ScalarGo, root), nil
	}
	d.ScalarWorkspace = path.Dir(d.ScalarGo)
	include = append(include, d.ScalarGo, d.ScalarWorkspace+"/Cargo.toml", d.ScalarWorkspace+"/Cargo.lock", d.ScalarWorkspace+"/crates")
	if in.VersionGraphGo != "" {
		if d.VersionGraphGo, ok = rel(in.VersionGraphGo); !ok {
			return nil, fmt.Sprintf("the version graph's Go binding %s lies outside the repository root %s, the build context", in.VersionGraphGo, root), nil
		}
		d.VersionGraphCrate = path.Join(path.Dir(d.VersionGraphGo), "rust")
		include = append(include, d.VersionGraphGo, d.VersionGraphCrate+"/Cargo.toml", d.VersionGraphCrate+"/Cargo.lock", d.VersionGraphCrate+"/src")
	}
	if in.linksRules {
		if in.RulesGo == "" {
			return nil, "a database the entrypoint connects to has a table whose fields are behaviors, whose ORM links the behaviors' core (D103), and the naming file's [paths] rules_go, the rules module, whose engine workspace the image builds the core's archive from, is unset while [paths] scalar_go names a checkout to build superscalar's from; set rules_go to the same checkout's runtime/rules/go", nil
		}
		rules, why := planRulesDocker(in.RulesGo, root, rel)
		if rules == nil {
			return nil, why, nil
		}
		d.Rules = rules
		include = append(include, rules.Go, rules.Workspace)
		include = append(include, rules.Crates...)
	}
	if in.linksFormulas && in.FormulasGo == "" {
		return nil, "a database the entrypoint connects to has a Formulas field that gives its source (#1314), which the entrypoint settles with the formula evaluator, and the naming file's [paths] formulas_go, the evaluator's Go module, is unset while [paths] scalar_go names a checkout to build superscalar's archive from; set formulas_go to the same checkout's runtime/formulas/go", nil
	}
	return finish(d, in, root, include, rel)
}

// finish adds the directory of every module a replace points at to the
// paths the context holds, include, and sets d.Include, or says which
// module lies outside the context, root, and plans no Dockerfile.
func finish(d *Docker, in Input, root string, include []string, rel func(string) (string, bool)) (*Docker, string, error) {
	for _, m := range in.Modules {
		if m.Dir == "" {
			continue
		}
		r, ok := rel(m.Dir)
		if !ok {
			return nil, fmt.Sprintf("module %s, at %s, lies outside the repository root %s, the build context", m.Path, m.Dir, root), nil
		}
		include = append(include, r)
	}
	slices.Sort(include)
	d.Include = slices.Compact(include)
	return d, "", nil
}

// releaseArchives are the static archives of r for the platforms an image
// builds for, or nil and why the image cannot take them: a binary built
// from a checkout is no release, and one its release workflow did not
// build names no digests.
func releaseArchives(r release.Release) (*Archives, string) {
	const unset = "the naming file's [paths] scalar_go is unset, so the image links the static archives superschematic's release ships"
	if r.Version == "" {
		return nil, unset + ", and this superschematic is built from a checkout, which is no release; set [paths] scalar_go to a superscalar checkout to build them from"
	}
	a := &Archives{Version: r.Version, Base: strings.TrimSuffix(release.DownloadURL(r.Version, ""), "/")}
	for _, arch := range archiveArches {
		platform := release.Platform("linux", arch)
		digest, ok := r.Archive(platform)
		if !ok {
			return nil, fmt.Sprintf("%s, and this superschematic %s, which its release workflow did not build, names no digest of them for %s", unset, r.Version, platform)
		}
		a.Platforms = append(a.Platforms, ArchivePlatform{GOARCH: arch, Name: release.ArchiveName(r.Version, platform), SHA256: digest})
	}
	return a, ""
}

// routeParam matches a path parameter, which a router matches whatever its
// name.
var routeParam = regexp.MustCompile(`\{[^}]*\}`)

// checkRoutes refuses two served APIs that register one method and path:
// one router answers each once. A manually registered operation counts:
// every server's router mounts it, with the handler the implementation
// builds (D51).
func checkRoutes(in Input) error {
	type route struct{ method, path string }
	owner := map[route]string{}
	declared := map[route]string{}
	var problems []string
	for _, a := range in.APIs {
		for _, ep := range a.Output.Endpoints {
			key := route{ep.Method, routeParam.ReplaceAllString(ep.Path, "{}")}
			prev, clash := owner[key]
			if !clash {
				owner[key] = a.Output.SchemaName
				declared[key] = ep.Path
				continue
			}
			if prev == a.Output.SchemaName {
				continue
			}
			problems = append(problems, fmt.Sprintf("%s registers %s %s and %s registers %s %s", prev, ep.Method, declared[key], a.Output.SchemaName, ep.Method, ep.Path))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("stack %s: server %s serves APIs that register one route twice, and one router answers each method and path once: %s; serve them from separate servers or change a path", in.Stack, in.Server, strings.Join(problems, "; "))
	}
	return nil
}

// Write writes the entrypoint module into dir: main.go, go.mod,
// cloudsql.go when some environment places a database of the server on
// Cloud SQL, buckets.go when its APIs list a bucket (D54), memorystores.go
// when they list a memory store (D75), and the
// Dockerfile with its ignore file when s.Docker is planned.
//
// A job's module holds the same files but serviceauth.go and identity.go,
// and its main.go runs the job (job.go.tmpl); a worker's runs the worker's
// claim loop (worker.go.tmpl, D53). Every main.go template takes the wiring
// they share from wiring.tmpl.
func Write(s *Server, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("servergen: %w", err)
	}
	main := "main.go.tmpl"
	switch {
	case s.Job != nil:
		main = "job.go.tmpl"
	case s.Worker != nil:
		main = "worker.go.tmpl"
	case s.Deriver != nil:
		main = "deriver.go.tmpl"
	case s.App != nil:
		main = "app_main.go.tmpl"
	}
	files := []struct{ template, name string }{
		{main, MainFile},
		{"go.mod.tmpl", ModFile},
	}
	if len(s.CloudSQL) > 0 {
		files = append(files, struct{ template, name string }{"cloudsql.go.tmpl", CloudSQLFile})
	}
	if len(s.Buckets) > 0 {
		files = append(files, struct{ template, name string }{"buckets.go.tmpl", BucketsFile})
	}
	if len(s.MemoryStores) > 0 {
		files = append(files, struct{ template, name string }{"memorystores.go.tmpl", MemoryStoresFile})
	}
	if s.Docker != nil {
		files = append(files, struct{ template, name string }{"Dockerfile.tmpl", DockerFile}, struct{ template, name string }{"dockerignore.tmpl", DockerIgnoreFile})
	}
	for _, f := range files {
		if err := render(f.template, filepath.Join(dir, f.name), s); err != nil {
			return fmt.Errorf("servergen: %s %s: %w", s.Kind, s.Name, err)
		}
	}
	if err := writeServiceAuth(s, dir); err != nil {
		return err
	}
	if err := writeIdentity(s, dir); err != nil {
		return err
	}
	return writeCORS(s, dir)
}

// templates is every template of the package parsed into one set, so that
// main.go's templates execute the named templates wiring.tmpl defines.
var templates = sync.OnceValues(func() (*template.Template, error) {
	return template.New("servergen").Funcs(codegen.BaseTemplateFuncs()).Funcs(templateFuncs()).ParseFS(templatesFS, "templates/*.tmpl")
})

// render executes the template named name with data into path, formatting
// a Go file with gofmt.
func render(name, path string, data any) error {
	set, err := templates()
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := set.ExecuteTemplate(&buf, name, data); err != nil {
		return err
	}
	out := buf.Bytes()
	if strings.HasSuffix(path, ".go") {
		formatted, err := format.Source(out)
		if err != nil {
			_ = os.WriteFile(path, out, 0o644)
			return fmt.Errorf("format %s: %w (unformatted output written for debugging)", path, err)
		}
		out = formatted
	}
	return os.WriteFile(path, out, 0o644)
}

// ImplementationModule is the module the scaffold of an implementation
// writes beside it when no go.mod holds the package.
type ImplementationModule struct {
	Service  string
	Path     string
	Requires []Require
	Indirect []Require
	Replaces []Replace
}

// ImplementationModulePath is the module path of the implementation of
// service when its scaffold writes its module.
func ImplementationModulePath(n naming.Naming, service string) string {
	return n.OrDefault().GoModuleRoot + "/implementation/" + service
}

// AppModulePath is the module path of app of service when its scaffold writes
// its module (D78, #654).
func AppModulePath(n naming.Naming, service, app string) string {
	return n.OrDefault().GoModuleRoot + "/apps/" + ir.AppDeployableName(service, app)
}

// WriteAppModule writes go.mod into the Go app package impl.Dir, making it a
// module of its own whose requires and replaces are modules, its API module
// the direct one, so the package builds and tests on its own (D78, #654).
func WriteAppModule(n naming.Naming, service, app string, impl Implementation, apiModule string, modules []Module) error {
	return WriteImplementationModule(n, fmt.Sprintf("app %s of %s", app, service), impl, apiModule, modules)
}

// WriteImplementationModule writes go.mod into the implementation package
// impl.Dir, making it a module of its own whose requires and replaces are
// modules, its API module the direct one, so the package builds and tests
// on its own. The caller writes it once, beside a scaffold it just wrote.
func WriteImplementationModule(n naming.Naming, service string, impl Implementation, apiModule string, modules []Module) error {
	m := ImplementationModule{Service: service, Path: impl.Module}
	seen := map[string]bool{}
	for _, mod := range modules {
		if seen[mod.Path] || (impl.Module != "" && mod.Path == impl.Module) {
			continue
		}
		seen[mod.Path] = true
		version := mod.Version
		if version == "" {
			version = ZeroVersion
		}
		if mod.Path == apiModule {
			m.Requires = append(m.Requires, Require{mod.Path, version})
		} else {
			m.Indirect = append(m.Indirect, Require{mod.Path, version})
		}
	}
	var err error
	if m.Replaces, err = implementationReplaces(impl.Dir, impl.Module, modules); err != nil {
		return err
	}
	slices.SortFunc(m.Indirect, func(a, b Require) int { return strings.Compare(a.Path, b.Path) })
	gen := codegen.NewFileGenerator(templatesFS, templateFuncs())
	cfg := codegen.NewFileConfig(templatesFS, "implementation.go.mod.tmpl", filepath.Join(impl.Dir, ModFile), struct {
		ImplementationModule
		GoVersion string
	}{m, GoVersion}, nil)
	if err := gen.GenerateFile(cfg); err != nil {
		return fmt.Errorf("servergen: implementation module of %s: %w", service, err)
	}
	return nil
}

// implementationReplaces computes the sorted replace directives for an
// implementation module at moduleDir (named implModule) from modules, using
// the same local and pinned rules as WriteImplementationModule and skipping
// implModule itself.
func implementationReplaces(moduleDir, implModule string, modules []Module) ([]Replace, error) {
	seen := map[string]bool{}
	var replaces []Replace
	for _, mod := range modules {
		if seen[mod.Path] || (implModule != "" && mod.Path == implModule) {
			continue
		}
		seen[mod.Path] = true
		if mod.Pinned {
			version := mod.Version
			if version == "" {
				version = ZeroVersion
			}
			replaces = append(replaces, Replace{Path: mod.Path, Version: version})
			continue
		}
		if mod.Dir == "" {
			continue
		}
		rel, err := replaceDir(moduleDir, mod.Dir)
		if err != nil {
			return nil, err
		}
		replaces = append(replaces, Replace{Path: mod.Path, Dir: rel})
	}
	slices.SortFunc(replaces, func(a, b Replace) int { return strings.Compare(a.Path, b.Path) })
	return replaces, nil
}

// replaceDir returns targetDir relative to moduleDir as a go.mod local
// replace path: slash-separated and prefixed with "./" when it does not
// already begin with "./", "../", or an absolute path.
func replaceDir(moduleDir, targetDir string) (string, error) {
	rel, err := naming.RelPath(moduleDir, targetDir)
	if err != nil {
		return "", err
	}
	if rel != "" && rel != "." && rel != ".." && !strings.HasPrefix(rel, "./") && !strings.HasPrefix(rel, "../") && !filepath.IsAbs(rel) {
		rel = "./" + rel
	}
	return rel, nil
}

// MissingImplementationReplaces returns each replace directive that
// WriteImplementationModule writes for modules (skipping implModule itself)
// that the go.mod in moduleDir does not list, sorted by module path (D100).
// Relative replace paths are computed from moduleDir, which may be an
// enclosing project go.mod found by FindModule rather than the
// implementation package directory itself.
func MissingImplementationReplaces(moduleDir, implModule string, modules []Module) ([]Replace, error) {
	path := filepath.Join(moduleDir, ModFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	want, err := implementationReplaces(moduleDir, implModule, modules)
	if err != nil {
		return nil, err
	}
	replaced := parseGoModReplaces(data)
	var missing []Replace
	for _, rep := range want {
		if !replaced[rep.Path] {
			missing = append(missing, rep)
		}
	}
	return missing, nil
}

// parseGoModReplaces returns the set of module paths that have a replace
// directive in a go.mod file's bytes, covering both single-line replace
// directives and replace ( ... ) blocks.
func parseGoModReplaces(data []byte) map[string]bool {
	replaced := map[string]bool{}
	record := func(tokens []string) {
		arrow := slices.Index(tokens, "=>")
		if arrow != 1 && arrow != 2 {
			return
		}
		right := len(tokens) - arrow - 1
		if right != 1 && right != 2 {
			return
		}
		if tokens[0] != "" {
			replaced[tokens[0]] = true
		}
	}
	inReplace := false
	for _, line := range strings.Split(string(data), "\n") {
		tokens := tokenizeGoModLine(line)
		if len(tokens) == 0 {
			continue
		}
		if inReplace {
			if end := slices.Index(tokens, ")"); end >= 0 {
				if end > 0 {
					record(tokens[:end])
				}
				inReplace = false
				continue
			}
			record(tokens)
			continue
		}
		if tokens[0] != "replace" {
			continue
		}
		rest := tokens[1:]
		if len(rest) == 0 {
			continue
		}
		if rest[0] == "(" {
			rest = rest[1:]
			if end := slices.Index(rest, ")"); end >= 0 {
				if end > 0 {
					record(rest[:end])
				}
				continue
			}
			inReplace = true
			if len(rest) > 0 {
				record(rest)
			}
			continue
		}
		record(rest)
	}
	return replaced
}

// tokenizeGoModLine splits one line of a go.mod file into tokens, stripping
// trailing // comments outside string literals, breaking out '(' and ')' as
// standalone tokens, and unquoting double-quoted and backtick-quoted strings.
func tokenizeGoModLine(line string) []string {
	var tokens []string
	for i := 0; i < len(line); {
		switch c := line[i]; {
		case c == ' ' || c == '\t' || c == '\r':
			i++
		case c == '/' && i+1 < len(line) && line[i+1] == '/':
			return tokens
		case c == '(' || c == ')':
			tokens = append(tokens, string(c))
			i++
		case c == '"':
			start := i
			i++
			for i < len(line) && line[i] != '"' {
				if line[i] == '\\' && i+1 < len(line) {
					i++
				}
				i++
			}
			if i < len(line) {
				i++
			}
			raw := line[start:i]
			if unquoted, err := strconv.Unquote(raw); err == nil {
				tokens = append(tokens, unquoted)
			} else {
				tokens = append(tokens, strings.Trim(raw, `"`))
			}
		case c == '`':
			start := i + 1
			i++
			for i < len(line) && line[i] != '`' {
				i++
			}
			tokens = append(tokens, line[start:i])
			if i < len(line) {
				i++
			}
		default:
			start := i
			for i < len(line) {
				ch := line[i]
				if ch == ' ' || ch == '\t' || ch == '\r' || ch == '(' || ch == ')' || ch == '"' || ch == '`' {
					break
				}
				if ch == '/' && i+1 < len(line) && line[i+1] == '/' {
					break
				}
				i++
			}
			tokens = append(tokens, line[start:i])
		}
	}
	return tokens
}

// moduleLine reads a go.mod's module path.
var moduleLine = regexp.MustCompile(`(?m)^\s*module\s+("?)([^\s"]+)("?)\s*(//.*)?$`)

// FindModule returns the module that holds dir: the nearest go.mod at dir
// or above it, up to root and no further. found is false when none does.
func FindModule(dir, root string) (module, moduleDir string, found bool, err error) {
	dir, err = filepath.Abs(dir)
	if err != nil {
		return "", "", false, err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return "", "", false, err
	}
	for cur := dir; ; cur = filepath.Dir(cur) {
		data, err := os.ReadFile(filepath.Join(cur, ModFile))
		if err == nil {
			match := moduleLine.FindSubmatch(data)
			if match == nil {
				return "", "", false, fmt.Errorf("%s names no module", filepath.Join(cur, ModFile))
			}
			return string(match[2]), cur, true, nil
		}
		if !os.IsNotExist(err) {
			return "", "", false, err
		}
		if cur == root || filepath.Dir(cur) == cur {
			return "", "", false, nil
		}
		if rel, err := filepath.Rel(root, cur); err != nil || strings.HasPrefix(rel, "..") {
			return "", "", false, nil
		}
	}
}

// ImportPath is the import path of the package at dir in the module at
// moduleDir named module.
func ImportPath(module, moduleDir, dir string) (string, error) {
	rel, err := filepath.Rel(moduleDir, dir)
	if err != nil {
		return "", err
	}
	if rel == "." {
		return module, nil
	}
	return module + "/" + filepath.ToSlash(rel), nil
}

func templateFuncs() template.FuncMap {
	return template.FuncMap{
		"quote":               func(s string) string { return fmt.Sprintf("%q", s) },
		"capitalize":          func(s string) string { return strings.ToUpper(s[:1]) + s[1:] },
		"dockerPath":          dockerPath,
		"dockerignorePattern": dockerignorePattern,
		"serviceList": func(apis []*API) string {
			names := make([]string, len(apis))
			for i, a := range apis {
				names[i] = a.Service
			}
			switch len(names) {
			case 1:
				return names[0]
			case 2:
				return names[0] + " and " + names[1]
			}
			return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
		},
		"anyServiceAuth": func(apis []*API) bool {
			return slices.ContainsFunc(apis, func(a *API) bool { return a.ServiceAuth })
		},
		"anyIdentity": func(apis []*API) bool {
			return slices.ContainsFunc(apis, func(a *API) bool { return a.Identity || a.ImportsIdentity })
		},
		"anyIdentityWired": func(apis []*API) bool {
			return slices.ContainsFunc(apis, func(a *API) bool { return a.Identity && a.Wiring != nil && a.Wiring.Serves() })
		},
		"anyIdempotent": func(apis []*API) bool {
			return slices.ContainsFunc(apis, func(a *API) bool { return a.Idempotent })
		},
		"anyMCPConfirmationStore": func(apis []*API) bool {
			return slices.ContainsFunc(apis, func(a *API) bool { return a.MCPConfirmationStore != nil })
		},
		"anyQueues": func(databases []*Database) bool {
			return slices.ContainsFunc(databases, func(d *Database) bool { return d.Queues })
		},
		// A database on Postgres is connected through a pool, and one on a
		// SQLite file opened from it (D116); a Postgres one's identity
		// store and idempotency keys read a database/sql handle over its
		// pool.
		"anyPostgres": func(databases []*Database) bool {
			return slices.ContainsFunc(databases, func(d *Database) bool { return !d.SQLite })
		},
		"anySQLite": func(databases []*Database) bool {
			return slices.ContainsFunc(databases, func(d *Database) bool { return d.SQLite })
		},
		"anyPlainSQLite": func(databases []*Database) bool {
			return slices.ContainsFunc(databases, func(d *Database) bool { return d.SQLite && d.SubscriptionsHub == "" })
		},
		"anySubscriptions": func(databases []*Database) bool {
			return slices.ContainsFunc(databases, func(d *Database) bool { return d.SubscriptionsHub != "" })
		},
		"anyPostgresHandle": func(databases []*Database) bool {
			return slices.ContainsFunc(databases, func(d *Database) bool {
				return !d.SQLite && (d.Identity || d.Idempotency || d.MCPStores || d.Moderation || d.Erasure)
			})
		},
		"anyMCPStores": func(apis []*API) bool {
			return slices.ContainsFunc(apis, func(a *API) bool { return a.MCPTasks != nil || a.MCPEvents != nil })
		},
		"anyMCPTasks": func(apis []*API) bool {
			return slices.ContainsFunc(apis, func(a *API) bool { return a.MCPTasks != nil })
		},
		"anyMCPWebhooks": func(apis []*API) bool {
			return slices.ContainsFunc(apis, func(a *API) bool { return a.MCPEvents.Webhooks() })
		},
		"anyMCPEventsListener": func(apis []*API) bool {
			return slices.ContainsFunc(apis, func(a *API) bool { return a.MCPEventsListener != "" })
		},
		"anyCORS": func(apis []*API) bool {
			return slices.ContainsFunc(apis, func(a *API) bool { return a.CORS })
		},
		"anyTenancy": func(apis []*API) bool {
			return slices.ContainsFunc(apis, func(a *API) bool { return a.HasTenancy })
		},
		"anyMainTenancy": func(apis []*API) bool {
			return slices.ContainsFunc(apis, func(a *API) bool {
				return a.BuildsTenantMiddlewareInMain() || a.RestoresMCPDeliveryTenant() || a.RestoresMCPWorkTenant()
			})
		},
		"anyTenancyWired": func(apis []*API) bool {
			return slices.ContainsFunc(apis, func(a *API) bool { return a.PassesTenantMiddleware() && a.Wiring != nil && a.Wiring.Serves() })
		},
		"tsQuote": tsQuote,
		// A package.json's strings: JSON's, which Go's %q (quote) does not
		// always write.
		"jsonQuote": tsutil.QuoteDouble,
		"join":      strings.Join,
		"joinNames": joinNames,
		"tsServiceList": func(apis []*TypeScriptAPI) string {
			names := make([]string, len(apis))
			for i, a := range apis {
				names[i] = a.Service
			}
			return joinNames(names)
		},
		"rustServiceList": func(apis []*RustAPI) string {
			names := make([]string, len(apis))
			for i, a := range apis {
				names[i] = a.Service
			}
			return joinNames(names)
		},
		"rustString":   rustString,
		"rustLet":      rustLet,
		"rustLetCall":  rustLetCall,
		"rustLetChain": rustLetChain,
		"rustMacro":    rustMacro,
		// rustDocLine is a path or name inside one line of a Rust comment,
		// rustFormatText one inside the format string of format!.
		"rustDocLine":    rustutil.DocLine,
		"rustFormatText": rustutil.EscapeFormat,
		// tomlString is a TOML basic string, for Cargo.toml; Go's %q
		// writes escapes TOML does not read.
		"tomlString": codegen.QuoteTOML,
	}
}

// tsQuote is s as a TypeScript string literal, in single quotes.
func tsQuote(s string) string {
	return tsutil.Quote(s)
}

// joinNames joins names as a sentence lists them: a, b and c.
func joinNames(names []string) string {
	switch len(names) {
	case 1:
		return names[0]
	case 2:
		return names[0] + " and " + names[1]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}
