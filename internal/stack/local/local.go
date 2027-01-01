// Package local is the core's `local` target (docs/stack-model.md,
// sections 6.3 and 8.3): it runs an environment of a stack on the machine
// at hand. A server is a process run from its generated entrypoint: a Go
// server's binary, built from its module, a TypeScript server's main.ts on
// Bun (D51), or a Rust server's binary, built from its crate with cargo
// (D57). Every database deployable of the environment shares one Postgres
// container, with a database per hosted DB schema, a sql edge derives a
// connection string to that container, and an http edge the callee's
// loopback URL with a service credential the caller signs with the edge's
// Ed25519 key (D37), and gives the callee the edge's public key for its
// callers field. Every bucket deployable shares one storage emulator,
// fake-gcs-server, in a container of its own, with a bucket per Bucket
// service, and a bucket edge derives the bucket's name and the emulator's
// endpoint (D54). Every memoryStore deployable shares one Valkey server, in
// a container of its own with no persistence, and a memoryStore edge
// derives the store's name and the server's redis URL, with no
// authentication (D75).
// An app (D78) is a process as a Rust server is, on a port of its own,
// ready once it listens there.
//
// The target registers like any other (Register), but the core registers
// it, so a binary with no extension linked runs `stack dev`. Its resource
// vocabulary is the core's own, the `local` provider's types
// (TypeContainer, TypeDatabase, TypeKeyPair, TypeProcess, TypeJob,
// TypeBucket), not a Pulumi
// package's: no published provider schema describes a local process, and
// nothing but the local provisioner applies them (D30, amended: the local
// target).
//
// The platforms and connectors are pure. Provisioner applies their graph:
// it runs Docker, the migration runner, `go build`, `bun install`, `cargo
// build` and the servers, and creates each bucket through the emulator's
// API.
package local

import (
	"encoding/json"
	"fmt"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

// The names the target registers.
const (
	// Target is the target's name.
	Target = "local"

	// NetworkPlatform is the core's local development network provider.
	NetworkPlatform = "local"

	// Provider is the provider each platform of the target runs on: the
	// machine at hand. Its http edges are its own connector's, so the
	// generic connector never serves two of its platforms (D63).
	Provider = "local"

	// ServerPlatform runs a server as a process; DatabasePlatform runs a
	// database as databases on the environment's Postgres container;
	// JobPlatform runs a job as a process on its schedule, or once on
	// demand (D52).
	ServerPlatform   = "local.process"
	DatabasePlatform = "local.postgres"
	JobPlatform      = "local.job"

	// SQLitePlatform keeps a database whose DB services list sqlite first
	// in a SQLite file per hosted DB schema, under the environment's state
	// directory (D64): the target places such a database on it
	// (TargetSpec.DatabasePlatforms), so a TypeScript API's Deps.db is the
	// SqlDatabase its first dialect types.
	SQLitePlatform = "local.sqlite"

	// SitePlatform serves a site's built files and its config from a file
	// server in the provisioner, on loopback (D55).
	SitePlatform = "local.site"

	// SiteConnector connects a site to a process whose API it calls: the
	// process's loopback URL.
	SiteConnector = "local.site-process"

	// BucketPlatform keeps a bucket on the environment's storage emulator,
	// fake-gcs-server, which speaks GCS's API (D54).
	BucketPlatform = "local.gcs"

	// DirectoryPlatform keeps a bucket in a directory under the
	// environment's state directory, with no container (#1088): a
	// bucket's settings place it there (`platform: "local.directory"`),
	// and its edges derive a connection on the runtimes' local provider.
	DirectoryPlatform = "local.directory"

	// MemoryStorePlatform keeps a memory store on the environment's Valkey
	// container, which every store of the environment shares (D75).
	MemoryStorePlatform = "local.valkey"

	// WorkerPlatform runs a worker as a process with no port, ready once it
	// starts, beside the servers (D53).
	WorkerPlatform = "local.worker"

	// DeriverPlatform runs a deriver as a process with no port, ready once
	// it starts, as a worker is (D74).
	DeriverPlatform = "local.deriver"

	// AppPlatform runs an app as a process listening on its port, as a
	// Rust server is (D78): the project's own HTTP program, built from the
	// entrypoint crate the build writes, ready once it listens.
	AppPlatform = "local.app"

	// SQLConnector connects a process to a database on the container;
	// HTTPConnector connects a process to one it calls. JobSQLConnector
	// and JobHTTPConnector connect a job, whose edges are its API's, the
	// same way.
	SQLConnector     = "local.process-postgres"
	HTTPConnector    = "local.process-process"
	JobSQLConnector  = "local.job-postgres"
	JobHTTPConnector = "local.job-process"

	// SQLiteConnector, JobSQLiteConnector and WorkerSQLiteConnector
	// connect a process, a job and a worker to a SQLite file: its sqlite:
	// URL (D64). A worker claims its queue's messages on the file (D53,
	// amended), beside the server that enqueues them, each with a
	// connection of its own that waits for the other's write lock.
	SQLiteConnector       = "local.process-sqlite"
	JobSQLiteConnector    = "local.job-sqlite"
	WorkerSQLiteConnector = "local.worker-sqlite"

	// BucketConnector and JobBucketConnector connect a process and a job
	// to a bucket on the storage emulator (D54).
	BucketConnector    = "local.process-gcs"
	JobBucketConnector = "local.job-gcs"

	// WorkerSQLConnector, WorkerHTTPConnector and WorkerBucketConnector
	// connect a worker, whose edges are its API's, as a job's connectors
	// do.
	WorkerSQLConnector    = "local.worker-postgres"
	WorkerHTTPConnector   = "local.worker-process"
	WorkerBucketConnector = "local.worker-gcs"

	// MemoryStoreConnector, JobMemoryStoreConnector,
	// WorkerMemoryStoreConnector and DeriverMemoryStoreConnector connect a
	// process, a job, a worker and a deriver, in any language, to a memory
	// store on the Valkey container: the field is the same for each (D75).
	MemoryStoreConnector        = "local.process-valkey"
	JobMemoryStoreConnector     = "local.job-valkey"
	WorkerMemoryStoreConnector  = "local.worker-valkey"
	DeriverMemoryStoreConnector = "local.deriver-valkey"

	// DeriverSQLConnector, DeriverSQLiteConnector, DeriverHTTPConnector and
	// DeriverBucketConnector connect a deriver, whose edges are its API's,
	// as a worker's connectors do (D74).
	DeriverSQLConnector    = "local.deriver-postgres"
	DeriverSQLiteConnector = "local.deriver-sqlite"
	DeriverHTTPConnector   = "local.deriver-process"
	DeriverBucketConnector = "local.deriver-gcs"

	// AppSQLConnector, AppSQLiteConnector, AppHTTPConnector and
	// AppBucketConnector connect an app, whose edges are its API's, as a
	// server's connectors do (D78).
	AppSQLConnector    = "local.app-postgres"
	AppSQLiteConnector = "local.app-sqlite"
	AppHTTPConnector   = "local.app-process"
	AppBucketConnector = "local.app-gcs"

	// DirectoryConnector, JobDirectoryConnector, WorkerDirectoryConnector,
	// DeriverDirectoryConnector and AppDirectoryConnector connect a
	// process, a job, a worker, a deriver and an app to a bucket in a
	// directory (#1088): the directory's absolute path, which only the
	// provisioner knows.
	DirectoryConnector        = "local.process-directory"
	JobDirectoryConnector     = "local.job-directory"
	WorkerDirectoryConnector  = "local.worker-directory"
	DeriverDirectoryConnector = "local.deriver-directory"
	AppDirectoryConnector     = "local.app-directory"

	// ProvisionerName is the provisioner the target names.
	ProvisionerName = "local"

	// PolicyNoDomain refuses an environment that sets a domain: a local
	// server is reached on loopback, and no DNS platform writes records
	// for it.
	PolicyNoDomain = "local-no-domain"

	// PolicyNoParameters refuses a parameterized environment: the local
	// target runs one copy of each environment.
	PolicyNoParameters = "local-no-parameters"

	// PolicyDistinctPorts refuses two processes, a process and a
	// container, or two containers, that listen on one port.
	PolicyDistinctPorts = "local-distinct-ports"
)

// The resource types the target's platforms emit: the `local` provider's.
const (
	// TypeContainer is a Docker container: the environment's Postgres, its
	// storage emulator (D54) and its memory store (D75). It may give the image a command and its
	// arguments, and says how the provisioner knows it is ready: a command
	// run inside it, or a path it answers over HTTP.
	TypeContainer = "local:docker/container:Container"

	// TypeDatabase is a database on a Postgres container.
	TypeDatabase = "local:postgres/database:Database"

	// TypeSQLiteDatabase is a SQLite file under the environment's state
	// directory, which the provisioner creates (D64). Its url output is the
	// file's sqlite: URL.
	TypeSQLiteDatabase = "local:sqlite/database:Database"

	// TypeKeyPair is one of an http edge's two Ed25519 key slots (section
	// 9.2). The provisioner generates it into the environment's state
	// directory, never the output root, and replaces it every
	// rotationDays, its first key after firstRotationDays when set. The
	// caller signs its service credential with the younger slot's private
	// key, the one that rotates later. Its public key is an output the
	// callee's callers field references, and when it rotates its rotates
	// output, an RFC 3339 UTC timestamp.
	TypeKeyPair = "local:serviceauth/keyPair:KeyPair"

	// TypeProcess is a process run from its entrypoint: built from its
	// module or its crate, or run by Bun. A server's listens on its port
	// and is ready once its readiness path answers; a worker's and a
	// deriver's have no port and are ready once they start
	// (ReadinessStarted, D53, D74); an app's listens on its port and is
	// ready once the readiness path its `@app` declares answers (#654),
	// or, when it declares none, once it accepts a connection there
	// (ReadinessListening, D78).
	TypeProcess = "local:process/process:Process"

	// TypeJob is a job built from its entrypoint module, which the
	// provisioner runs on its schedule while the environment runs (D52).
	TypeJob = "local:process/job:Job"

	// TypeSite is a site the provisioner builds once and serves from a
	// file server of its own, with the site's config and its single-page
	// fallback (D55), or whose dev server it runs behind a proxy that
	// serves the site and the APIs it calls on one origin (D82).
	TypeSite = "local:site/site:Site"

	// TypeBucket is a bucket on the environment's storage emulator, which
	// the provisioner creates through the emulator's JSON API (D54).
	TypeBucket = "local:storage/bucket:Bucket"

	// TypeDirectory is a bucket's directory under the environment's state
	// directory, which the provisioner creates (#1088). Its root output is
	// the directory's absolute path.
	TypeDirectory = "local:storage/directory:Directory"
)

// The languages of a process, as its node's language property names them:
// a server's API language in lower case.
const (
	// LanguageGo is a Go server, whose module `go build` builds.
	LanguageGo = "go"

	// LanguageTypeScript is a TypeScript server, whose main.ts Bun runs
	// after one `bun install` at the output root, the Bun workspace's root
	// (D51).
	LanguageTypeScript = "typescript"

	// LanguageRust is a Rust server, job or worker, whose crate `cargo
	// build --release` builds into the program directory's Cargo target
	// directory, RustTargetDir, and whose binary, the one its Cargo.toml
	// names, runs from there (D57, D65).
	LanguageRust = "rust"
)

// The TypeScript execution runtimes the local target supports (#1085).
const (
	// RuntimeBun runs TypeScript servers, jobs and workers directly on Bun
	// (`bun main.ts`). It is the default.
	RuntimeBun = "bun"

	// RuntimeWorkerd bundles TypeScript servers, jobs and workers with
	// `bun bundle.ts` and runs them under a local `workerd` process with
	// native D1, R2, MemoryStoreObject SQLite Durable Objects, Assets,
	// Cron Triggers and Workflows (#1085).
	RuntimeWorkerd = "workerd"

	// RuntimeEnv overrides the local TypeScript runtime when --runtime is
	// unset (`bun` or `workerd`).
	RuntimeEnv = "SUPERSCHEMATIC_LOCAL_RUNTIME"

	// WorkerdEnv overrides the `workerd` executable path for local workerd
	// mode.
	WorkerdEnv = workerdconfig.BinaryEnv

	// WorkerdDir is the directory under an environment's state directory
	// that holds local workerd bundles, generated config and persisted
	// D1/R2/DO/Workflows state.
	WorkerdDir = "workerd"
)

// ValidateRuntime normalizes and validates a local TypeScript runtime name.
// Empty defaults to RuntimeBun.
func ValidateRuntime(raw string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(raw)); v {
	case "", RuntimeBun:
		return RuntimeBun, nil
	case RuntimeWorkerd:
		return RuntimeWorkerd, nil
	default:
		return "", fmt.Errorf("local: unknown runtime %q; expected %q or %q", raw, RuntimeBun, RuntimeWorkerd)
	}
}

// RuntimeOf returns the TypeScript runtime configured on env's local values,
// defaulting to RuntimeBun.
func RuntimeOf(env registry.StackEnvironment) string {
	if raw, ok := env.Values["runtime"].(string); ok && strings.TrimSpace(raw) != "" {
		if rt, err := ValidateRuntime(raw); err == nil {
			return rt
		}
	}
	return RuntimeBun
}

// EnvironmentRuntime returns the TypeScript runtime configured on a resolved
// local environment's values, defaulting to RuntimeBun.
func EnvironmentRuntime(env *ir.ResolvedEnvironment) string {
	if env == nil {
		return RuntimeBun
	}
	if raw, ok := env.Values["runtime"].(string); ok && strings.TrimSpace(raw) != "" {
		if rt, err := ValidateRuntime(raw); err == nil {
			return rt
		}
	}
	return RuntimeBun
}

// Register adds the local target, its platforms and connectors,
// the schema of each resource type they emit, and its provisioner. The
// provisioner is a new Provisioner with its defaults.
func Register(r *registry.Registry) error {
	for _, spec := range []registry.PlatformSpec{
		{
			Name:      ServerPlatform,
			Kind:      ir.DeployableServer,
			Languages: []string{registry.APILanguageGo, registry.APILanguageTypeScript, registry.APILanguageRust},
			Settings:  json.RawMessage(serverSettings),
			// A process serves plain HTTP, where a browser drops a Secure
			// cookie: the session cookie of an API over the user model
			// (D50) is session, without Secure.
			IdentityConfig: identityConfig,
			// A suite that runs against the process signs in and registers
			// faster than a person, so its environment may raise the
			// session routes' rate limits or turn them off (#1039).
			RelaxedIdentityRateLimits: true,
			NetworkModes:              []registry.NetworkMode{registry.NetworkModeLocal},
			NameOf:                    processName,
			AddressOf:                 processAddress,
			ServiceAudience:           processAudience,
			// A browser on this machine reaches an exposed server where
			// another server does (D55).
			PublicAddressOf: processAddress,
			Lower:           lowerProcess,
		},
		{
			Name:            SitePlatform,
			Kind:            ir.DeployableSite,
			Settings:        json.RawMessage(serverSettings),
			NameOf:          processName,
			AddressOf:       siteAddress,
			PublicAddressOf: siteAddress,
			// The site's proxy serves its origin's APIs (D91), as it
			// serves a dev server's (D82).
			ServesOrigin: true,
			Lower:        lowerSite,
		},
		{
			Name: JobPlatform,
			Kind: ir.DeployableJob,
			// A job is written in its API's language, as a server is
			// (D52, D65).
			Languages:    []string{registry.APILanguageGo, registry.APILanguageTypeScript, registry.APILanguageRust},
			NetworkModes: []registry.NetworkMode{registry.NetworkModeLocal},
			NameOf:       processName,
			AddressOf:    func(registry.PlatformContext) any { return nil },
			Lower:        lowerJob,
		},
		{
			Name: WorkerPlatform,
			Kind: ir.DeployableWorker,
			// In its API's language, as a job is (D53, D65).
			Languages:    []string{registry.APILanguageGo, registry.APILanguageTypeScript, registry.APILanguageRust},
			NetworkModes: []registry.NetworkMode{registry.NetworkModeLocal},
			NameOf:       processName,
			AddressOf:    func(registry.PlatformContext) any { return nil },
			Lower:        lowerWorker,
		},
		{
			Name: DeriverPlatform,
			Kind: ir.DeployableDeriver,
			// In its API's language, TypeScript or Rust (D74), or Go for a
			// deriver of tables (D146).
			Languages:    []string{registry.APILanguageGo, registry.APILanguageTypeScript, registry.APILanguageRust},
			NetworkModes: []registry.NetworkMode{registry.NetworkModeLocal},
			NameOf:       processName,
			AddressOf:    func(registry.PlatformContext) any { return nil },
			Lower:        lowerDeriver,
		},
		{
			Name: AppPlatform,
			Kind: ir.DeployableApp,
			// An app runs in its API's language: Go, TypeScript or Rust (D78, #654).
			Languages: []string{registry.APILanguageGo, registry.APILanguageTypeScript, registry.APILanguageRust},
			// A port, as a server's.
			Settings: json.RawMessage(serverSettings),
			// The app serves its API's pages over plain HTTP, as the API's
			// server does, so its session cookie goes without Secure.
			IdentityConfig: identityConfig,
			// A suite that runs against the process signs in and registers
			// faster than a person, so its environment may raise the
			// session routes' rate limits or turn them off (#1039).
			RelaxedIdentityRateLimits: true,
			NetworkModes:              []registry.NetworkMode{registry.NetworkModeLocal},
			NameOf:                    processName,
			// An app the environment turns off runs no process, so it has
			// no address.
			AddressOf:       appAddress,
			PublicAddressOf: appAddress,
			Lower:           lowerApp,
		},
		{
			Name:      DatabasePlatform,
			Kind:      ir.DeployableDatabase,
			Dialects:  []string{registry.SQLDialectPostgres},
			NameOf:    databaseDeployableName,
			AddressOf: databaseAddress,
			Lower:     lowerDatabase,
		},
		{
			Name:     SQLitePlatform,
			Kind:     ir.DeployableDatabase,
			Dialects: []string{registry.SQLDialectSQLite},
			NameOf:   databaseDeployableName,
			// A file has no address: each edge derives its file's URL.
			AddressOf: func(registry.PlatformContext) any { return nil },
			Lower:     lowerSQLite,
		},
		{
			Name:      BucketPlatform,
			Kind:      ir.DeployableBucket,
			NameOf:    bucketDeployableName,
			AddressOf: bucketAddress,
			Lower:     lowerBucket,
		},
		{
			Name:   DirectoryPlatform,
			Kind:   ir.DeployableBucket,
			NameOf: bucketDeployableName,
			// A directory has no address: each edge derives its path.
			AddressOf: func(registry.PlatformContext) any { return nil },
			Lower:     lowerDirectory,
		},
		{
			Name:      MemoryStorePlatform,
			Kind:      ir.DeployableMemoryStore,
			NameOf:    memoryStoreDeployableName,
			AddressOf: memoryStoreAddress,
			Lower:     lowerMemoryStore,
		},
	} {
		spec.Provider = Provider
		if err := r.RegisterPlatform(spec); err != nil {
			return err
		}
	}
	for _, spec := range []registry.ConnectorSpec{
		{Name: SQLConnector, Edge: ir.EdgeSQL, From: ServerPlatform, To: DatabasePlatform, Connect: connectSQL},
		{Name: HTTPConnector, Edge: ir.EdgeHTTP, From: ServerPlatform, To: ServerPlatform, Connect: connectHTTP},
		{Name: JobSQLConnector, Edge: ir.EdgeSQL, From: JobPlatform, To: DatabasePlatform, Connect: connectSQL},
		{Name: SQLiteConnector, Edge: ir.EdgeSQL, From: ServerPlatform, To: SQLitePlatform, Connect: connectSQLite},
		{Name: JobSQLiteConnector, Edge: ir.EdgeSQL, From: JobPlatform, To: SQLitePlatform, Connect: connectSQLite},
		{Name: JobHTTPConnector, Edge: ir.EdgeHTTP, From: JobPlatform, To: ServerPlatform, Connect: connectHTTP},
		{Name: SiteConnector, Edge: ir.EdgeSite, From: SitePlatform, To: ServerPlatform, Connect: connectSite},
		{Name: BucketConnector, Edge: ir.EdgeBucket, From: ServerPlatform, To: BucketPlatform, Connect: connectBucket},
		{Name: JobBucketConnector, Edge: ir.EdgeBucket, From: JobPlatform, To: BucketPlatform, Connect: connectBucket},
		{Name: WorkerSQLConnector, Edge: ir.EdgeSQL, From: WorkerPlatform, To: DatabasePlatform, Connect: connectSQL},
		{Name: WorkerSQLiteConnector, Edge: ir.EdgeSQL, From: WorkerPlatform, To: SQLitePlatform, Connect: connectSQLite},
		{Name: WorkerHTTPConnector, Edge: ir.EdgeHTTP, From: WorkerPlatform, To: ServerPlatform, Connect: connectHTTP},
		{Name: WorkerBucketConnector, Edge: ir.EdgeBucket, From: WorkerPlatform, To: BucketPlatform, Connect: connectBucket},
		{Name: DeriverSQLConnector, Edge: ir.EdgeSQL, From: DeriverPlatform, To: DatabasePlatform, Connect: connectSQL},
		{Name: DeriverSQLiteConnector, Edge: ir.EdgeSQL, From: DeriverPlatform, To: SQLitePlatform, Connect: connectSQLite},
		{Name: DeriverHTTPConnector, Edge: ir.EdgeHTTP, From: DeriverPlatform, To: ServerPlatform, Connect: connectHTTP},
		{Name: DeriverBucketConnector, Edge: ir.EdgeBucket, From: DeriverPlatform, To: BucketPlatform, Connect: connectBucket},
		{Name: AppSQLConnector, Edge: ir.EdgeSQL, From: AppPlatform, To: DatabasePlatform, Connect: connectSQL},
		{Name: AppSQLiteConnector, Edge: ir.EdgeSQL, From: AppPlatform, To: SQLitePlatform, Connect: connectSQLite},
		{Name: AppHTTPConnector, Edge: ir.EdgeHTTP, From: AppPlatform, To: ServerPlatform, Connect: connectHTTP},
		{Name: AppBucketConnector, Edge: ir.EdgeBucket, From: AppPlatform, To: BucketPlatform, Connect: connectBucket},
		{Name: DirectoryConnector, Edge: ir.EdgeBucket, From: ServerPlatform, To: DirectoryPlatform, Connect: connectDirectory},
		{Name: JobDirectoryConnector, Edge: ir.EdgeBucket, From: JobPlatform, To: DirectoryPlatform, Connect: connectDirectory},
		{Name: WorkerDirectoryConnector, Edge: ir.EdgeBucket, From: WorkerPlatform, To: DirectoryPlatform, Connect: connectDirectory},
		{Name: DeriverDirectoryConnector, Edge: ir.EdgeBucket, From: DeriverPlatform, To: DirectoryPlatform, Connect: connectDirectory},
		{Name: AppDirectoryConnector, Edge: ir.EdgeBucket, From: AppPlatform, To: DirectoryPlatform, Connect: connectDirectory},
		{Name: MemoryStoreConnector, Edge: ir.EdgeMemoryStore, From: ServerPlatform, To: MemoryStorePlatform, Connect: connectMemoryStore},
		{Name: JobMemoryStoreConnector, Edge: ir.EdgeMemoryStore, From: JobPlatform, To: MemoryStorePlatform, Connect: connectMemoryStore},
		{Name: WorkerMemoryStoreConnector, Edge: ir.EdgeMemoryStore, From: WorkerPlatform, To: MemoryStorePlatform, Connect: connectMemoryStore},
		{Name: DeriverMemoryStoreConnector, Edge: ir.EdgeMemoryStore, From: DeriverPlatform, To: MemoryStorePlatform, Connect: connectMemoryStore},
	} {
		if err := r.RegisterConnector(spec); err != nil {
			return err
		}
	}
	if err := r.RegisterProvisioner(registry.ProvisionerSpec{Name: ProvisionerName, Provisioner: &Provisioner{}}); err != nil {
		return err
	}
	if err := r.RegisterNetworkPlatform(registry.NetworkPlatformSpec{
		Name:   NetworkPlatform,
		Modes:  []registry.NetworkMode{registry.NetworkModeLocal},
		Values: json.RawMessage(localNetworkValues),
		Lower:  func(registry.NetworkContext) (registry.NetworkLowered, error) { return registry.NetworkLowered{}, nil },
	}); err != nil {
		return err
	}
	types := make(map[string]json.RawMessage, len(resourceTypes))
	for typ, schema := range resourceTypes {
		types[typ] = json.RawMessage(schema)
	}
	return r.RegisterTarget(registry.TargetSpec{
		Name: Target,
		Platforms: map[ir.DeployableKind]string{
			ir.DeployableServer:      ServerPlatform,
			ir.DeployableDatabase:    DatabasePlatform,
			ir.DeployableJob:         JobPlatform,
			ir.DeployableSite:        SitePlatform,
			ir.DeployableBucket:      BucketPlatform,
			ir.DeployableMemoryStore: MemoryStorePlatform,
			ir.DeployableWorker:      WorkerPlatform,
			ir.DeployableDeriver:     DeriverPlatform,
			ir.DeployableApp:         AppPlatform,
		},
		DatabasePlatforms: map[string]string{registry.SQLDialectSQLite: SQLitePlatform},
		Values:            json.RawMessage(targetValues),
		Provisioner:       ProvisionerName,
		ResourceTypes:     types,
		Policies: []registry.PolicyRule{
			{Name: PolicyNoDomain, Check: checkNoDomain},
			{Name: PolicyNoParameters, Check: checkNoParameters},
			{Name: PolicyDistinctPorts, Check: checkDistinctPorts},
		},
	})
}

// localNetworkValues is the schema of the core `local` network provider's values:
// optional peer-name -> host/IP overrides (defaulting to 127.0.0.1).
const localNetworkValues = `{
  "type": "object",
  "properties": {
    "peers": {
      "type": "object",
      "additionalProperties": {"type": "string", "minLength": 1}
    }
  },
  "additionalProperties": false
}`

// targetValues is the schema of a local environment's values: the
// Postgres image and the host port its container publishes, the storage
// emulator's (D54), with the request headers its CORS answers beside its
// own (D148), and the memory store's (D75).
const targetValues = `{
  "type": "object",
  "properties": {
    "runtime": {"type": "string", "enum": ["bun", "workerd"]},
    "postgresImage": {"type": "string", "minLength": 1},
    "postgresPort": {"type": "integer", "x-superschematic-scalar": "Network.Port", "minimum": 1, "maximum": 65535},
    "storageImage": {"type": "string", "minLength": 1},
    "storagePort": {"type": "integer", "x-superschematic-scalar": "Network.Port", "minimum": 1, "maximum": 65535},
    "storageCorsHeaders": {"type": "array", "items": {"type": "string", "pattern": "^[A-Za-z0-9!#$%&'*+.^_|~-]+$"}},
    "memoryStoreImage": {"type": "string", "minLength": 1},
    "memoryStorePort": {"type": "integer", "x-superschematic-scalar": "Network.Port", "minimum": 1, "maximum": 65535}
  },
  "additionalProperties": false
}`

// identityConfig is the identity config a process runs each API over the
// user model with unless its environment sets the API's identity config
// field: a session cookie without Secure, since the process serves plain
// HTTP.
const identityConfig = `{"cookie":{"secure":false}}`

// serverSettings is the schema of a server's settings: the port it
// listens on.
const serverSettings = `{
  "type": "object",
  "properties": {
    "port": {"type": "integer", "x-superschematic-scalar": "Network.Port", "minimum": 1, "maximum": 65535}
  },
  "additionalProperties": false
}`

// resourceTypes are the schemas of the local provider's resource types.
// Every object is closed, as a pinned provider schema's are.
var resourceTypes = map[string]string{
	TypeContainer: `{
	  "type": "object",
	  "required": ["name", "image", "ports"],
	  "properties": {
	    "name": {"type": "string", "minLength": 1},
	    "image": {"type": "string", "minLength": 1},
	    "ports": {"type": "array", "items": {
	      "type": "object",
	      "required": ["host", "hostPort", "containerPort"],
	      "properties": {
	        "host": {"type": "string"},
	        "hostPort": {"type": "integer", "x-superschematic-scalar": "Network.Port", "minimum": 1, "maximum": 65535},
	        "containerPort": {"type": "integer", "x-superschematic-scalar": "Network.Port", "minimum": 1, "maximum": 65535}
	      },
	      "additionalProperties": false
	    }},
	    "env": {"type": "array", "items": {
	      "type": "object",
	      "required": ["name", "value"],
	      "properties": {"name": {"type": "string"}, "value": {"type": "string"}},
	      "additionalProperties": false
	    }},
	    "labels": {"type": "object", "additionalProperties": {"type": "string"}},
	    "command": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}},
	    "args": {"type": "array", "items": {"type": "string"}},
	    "readiness": {"oneOf": [
	      {"type": "object", "required": ["exec"], "properties": {"exec": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}}}, "additionalProperties": false},
	      {"type": "object", "required": ["http"], "properties": {"http": {"type": "string", "pattern": "^/"}}, "additionalProperties": false}
	    ]}
	  },
	  "additionalProperties": false
	}`,
	TypeDatabase: `{
	  "type": "object",
	  "required": ["name", "service", "container", "url"],
	  "properties": {
	    "name": {"type": "string", "pattern": "^[a-z_][a-z0-9_]*$", "maxLength": 63},
	    "service": {"type": "string", "minLength": 1},
	    "container": {"type": "string", "minLength": 1},
	    "url": {"type": "string", "minLength": 1}
	  },
	  "additionalProperties": false
	}`,
	TypeSQLiteDatabase: `{
	  "type": "object",
	  "required": ["name", "service", "file"],
	  "properties": {
	    "name": {"type": "string", "pattern": "^[a-z_][a-z0-9_]*$"},
	    "service": {"type": "string", "minLength": 1},
	    "file": {"type": "string", "pattern": "^databases/[a-z_][a-z0-9_]*\\.sqlite$"}
	  },
	  "additionalProperties": false
	}`,
	TypeKeyPair: `{
	  "type": "object",
	  "required": ["caller", "callee", "algorithm", "slot", "rotationDays"],
	  "properties": {
	    "caller": {"type": "string", "minLength": 1},
	    "callee": {"type": "string", "minLength": 1},
	    "algorithm": {"enum": ["Ed25519"]},
	    "slot": {"enum": ["a", "b"]},
	    "rotationDays": {"type": "integer", "minimum": 1},
	    "firstRotationDays": {"type": "integer", "minimum": 1}
	  },
	  "additionalProperties": false
	}`,
	TypeProcess: `{
	  "type": "object",
	  "required": ["name", "module", "language", "readiness"],
	  "properties": {
	    "name": {"type": "string", "minLength": 1},
	    "module": {"type": "string", "minLength": 1},
	    "language": {"enum": ["go", "typescript", "rust"]},
	    "kind": {"enum": ["worker", "deriver", "app"]},
	    "port": {"type": "integer", "x-superschematic-scalar": "Network.Port", "minimum": 1, "maximum": 65535},
	    "readiness": {"type": "string", "pattern": "^(/|started$|listening$)"},
	    "env": {"type": "array", "items": {
	      "type": "object",
	      "required": ["name"],
	      "properties": {"name": {"type": "string", "minLength": 1}, "value": {}, "secret": {"type": "string", "minLength": 1}},
	      "additionalProperties": false
	    }}
	  },
	  "additionalProperties": false
	}`,
	TypeSite: `{
	  "type": "object",
	  "required": ["name", "dir", "build", "output", "port", "config"],
	  "properties": {
	    "name": {"type": "string", "minLength": 1},
	    "dir": {"type": "string", "minLength": 1},
	    "build": {"type": "string", "minLength": 1},
	    "output": {"type": "string", "minLength": 1},
	    "fallback": {"type": "string", "minLength": 1},
	    "port": {"type": "integer", "x-superschematic-scalar": "Network.Port", "minimum": 1, "maximum": 65535},
	    "dev": {
	      "type": "object",
	      "required": ["command", "port"],
	      "properties": {
	        "command": {"type": "string", "pattern": "^[^\\s]+$"},
	        "port": {"type": "integer", "x-superschematic-scalar": "Network.Port", "minimum": 1, "maximum": 65535}
	      },
	      "additionalProperties": false
	    },
	    "config": {
	      "type": "object",
	      "required": ["apis"],
	      "properties": {"apis": {"type": "object", "additionalProperties": {
	        "type": "object",
	        "required": ["url"],
	        "properties": {"url": {"type": "string", "minLength": 1}},
	        "additionalProperties": false
	      }}},
	      "additionalProperties": false
	    },
	    "origin": {"type": "object", "minProperties": 1, "additionalProperties": {"type": "string", "minLength": 1}}
	  },
	  "additionalProperties": false
	}`,
	TypeBucket: `{
	  "type": "object",
	  "required": ["name", "service", "container", "endpoint"],
	  "properties": {
	    "name": {"type": "string", "pattern": "^[a-z0-9][a-z0-9_-]{1,61}[a-z0-9]$"},
	    "service": {"type": "string", "minLength": 1},
	    "container": {"type": "string", "minLength": 1},
	    "endpoint": {"type": "string", "pattern": "^https?://"}
	  },
	  "additionalProperties": false
	}`,
	TypeDirectory: `{
	  "type": "object",
	  "required": ["name", "service", "dir"],
	  "properties": {
	    "name": {"type": "string", "pattern": "^[a-z0-9][a-z0-9_-]{1,61}[a-z0-9]$"},
	    "service": {"type": "string", "minLength": 1},
	    "dir": {"type": "string", "pattern": "^buckets/[a-z0-9][a-z0-9_-]{1,61}[a-z0-9]$"}
	  },
	  "additionalProperties": false
	}`,
	TypeJob: `{
	  "type": "object",
	  "required": ["name", "module", "language", "api", "job", "timeZone", "timeoutSeconds", "retries"],
	  "properties": {
	    "name": {"type": "string", "minLength": 1},
	    "module": {"type": "string", "minLength": 1},
	    "language": {"enum": ["go", "typescript", "rust"]},
	    "api": {"type": "string", "minLength": 1},
	    "job": {"type": "string", "minLength": 1},
	    "schedule": {"type": "string", "minLength": 1},
	    "timeZone": {"type": "string", "minLength": 1},
	    "timeoutSeconds": {"type": "integer", "minimum": 1},
	    "retries": {"type": "integer", "minimum": 0},
	    "env": {"type": "array", "items": {
	      "type": "object",
	      "required": ["name"],
	      "properties": {"name": {"type": "string", "minLength": 1}, "value": {}, "secret": {"type": "string", "minLength": 1}},
	      "additionalProperties": false
	    }}
	  },
	  "additionalProperties": false
	}`,
}
