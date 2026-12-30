package ir

import (
	"maps"
	"slices"
	"sort"
)

// The Stack IR: what a stack declares (docs/stack-model.md, sections 3
// and 4). A stack names its entry points, the deployables that differ from
// the defaults, and its environments. The resolver
// (internal/stack) turns one environment of it into a ResolvedEnvironment.
//
// The Stack kind's decorators, `@stack`, `@server`, `@database` and
// `@environment` from `@superschematic/stack`, each write a declaration on
// its class's TypeDef (StackDecl, ServerDecl, DatabaseDecl and
// EnvironmentDecl), and StackOf assembles a schema's declarations into its
// Stack. A service handle is a ServiceRef, a declared deployable's class is
// its name, and the keys of one `settings` element other than `of`, `job`,
// `worker`, `deriver`, `app`, `platform`, `env`, `schedule`, `timeZone`,
// `enabled`, `instances` and `concurrency` are the platform settings.

// DeployableKind is the kind of a deployable: what runs (section 3.1).
type DeployableKind string

const (
	// DeployableDatabase hosts one or more DB schemas and provides a SQL
	// connection per hosted schema.
	DeployableDatabase DeployableKind = "database"

	// DeployableServer serves one or more API schemas, needs a connection
	// to each served API's database and the address of each service it
	// calls.
	DeployableServer DeployableKind = "server"

	// DeployableJob runs one `@job` of an API schema to completion, on a
	// schedule or on demand. Its needs are its API's: the connection to
	// the API's database and the address of each service the API calls
	// (D52).
	DeployableJob DeployableKind = "job"

	// DeployableSite serves one Site service's built files over HTTPS,
	// with a config per environment, and is always exposed. Its needs are
	// the public address of each API it calls (D55).
	DeployableSite DeployableKind = "site"

	// DeployableBucket is one Bucket service: private object storage, which
	// needs nothing. The server and jobs of each API that lists it reach it
	// over a bucket edge (D54).
	DeployableBucket DeployableKind = "bucket"

	// DeployableWorker runs one `@worker` of an API schema until it is
	// stopped: it claims the messages of a queue of the API's database and
	// handles each. Its needs are its API's, as a job's are (D53).
	DeployableWorker DeployableKind = "worker"

	// DeployableDeriver runs one `@deriver` of an API schema until it is
	// stopped: it fills the Derived fields of tables of the API's database
	// that implement Derived, calling the project's model for each stale
	// field (D146). Its needs are its API's, as a worker's are; it claims
	// from no queue.
	DeployableDeriver DeployableKind = "deriver"

	// DeployableMemoryStore is one MemoryStore service: a Redis or Valkey
	// server, which needs nothing. The server, jobs and workers of each API
	// that lists it reach it over a memoryStore edge (D75). An environment
	// whose settings turn it off (`enabled: false`) places no deployable
	// for it, and lists it in ResolvedEnvironment.Disabled.
	DeployableMemoryStore DeployableKind = "memoryStore"

	// DeployableApp runs one `@app` of an API schema: the project's own
	// HTTP program over the API's Deps, implementations and identity, which
	// serves requests as a server does (D78). Its needs are
	// its API's, as a job's are, and it is exposed as a server is.
	DeployableApp DeployableKind = "app"
)

// Valid reports whether k is a deployable kind v1 knows.
func (k DeployableKind) Valid() bool {
	return k == DeployableDatabase || k == DeployableServer || k == DeployableJob || k == DeployableSite || k == DeployableBucket || k == DeployableWorker || k == DeployableDeriver || k == DeployableMemoryStore || k == DeployableApp
}

// RunsCode reports whether a deployable of kind k runs code the stack's
// build writes an entrypoint for, with a config and edges of its APIs: a
// server, a job (D52), a worker (D53), a deriver (D146) or an app (D78).
// Each has an artifact a deploy builds, pins and records, an image unless
// its platform builds a bundle (ResolvedDeployable.Artifact, D64).
func (k DeployableKind) RunsCode() bool {
	return k == DeployableServer || k == DeployableJob || k == DeployableWorker || k == DeployableDeriver || k == DeployableApp
}

// RollsOut reports whether a deployable of kind k rolls out in the deploy
// order's waves, after the servers it calls: a server, a job, or a site,
// whose files a deploy publishes once the APIs it calls are up (D55).
func (k DeployableKind) RollsOut() bool {
	return k.RunsCode() || k == DeployableSite
}

// DeployableKinds returns the deployable kinds, in a fixed order.
func DeployableKinds() []DeployableKind {
	return []DeployableKind{DeployableDatabase, DeployableServer, DeployableJob, DeployableSite, DeployableBucket, DeployableWorker, DeployableDeriver, DeployableMemoryStore, DeployableApp}
}

// EdgeKind is the kind of an edge: a need met by something that provides
// it (section 3.3).
type EdgeKind string

const (
	// EdgeSQL runs from a server to the database that hosts a served API's
	// database schema, and from a job or a worker to its API's.
	EdgeSQL EdgeKind = "sql"

	// EdgeHTTP runs from a server to the server that serves an API it
	// calls, and from a job or a worker to the server of each API its API
	// calls.
	EdgeHTTP EdgeKind = "http"

	// EdgeSite runs from a site to the server of each API it calls, which
	// is exposed: the browser reaches the API at its public address (D55).
	EdgeSite EdgeKind = "site"

	// EdgeBucket runs from a server, and from a job, to each bucket an API
	// it serves lists in its config's buckets (D54).
	EdgeBucket EdgeKind = "bucket"

	// EdgeMemoryStore runs from a server, a job and a worker to each
	// memory store an API it serves lists in its config's memoryStores, or
	// names its rateLimitStore (D75).
	EdgeMemoryStore EdgeKind = "memoryStore"
)

// Valid reports whether k is an edge kind v1 knows.
func (k EdgeKind) Valid() bool {
	return k == EdgeSQL || k == EdgeHTTP || k == EdgeSite || k == EdgeBucket || k == EdgeMemoryStore
}

// A service handle is a ServiceRef (ir/schema.go), written `{name, kind}`
// in the data forms. Resolution checks its kind against the service it
// names.

// DeployableRef names a deployable: by a service handle, which means the
// deployable that hosts or serves that service, or by the name of a
// declared deployable's class. Exactly one is set. With Job beside an API
// service's handle, it names that job of the API (D52), with Worker that
// worker (D53), with Deriver that deriver (D74), and with App that app
// (D78).
type DeployableRef struct {
	// Service is a handle to a service the deployable hosts or serves.
	Service *ServiceRef `json:"service,omitempty" yaml:"service,omitempty"`

	// Deployable is the name of a declared deployable.
	Deployable string `json:"deployable,omitempty" yaml:"deployable,omitempty"`

	// Job names a job of the API service Service names: the name of its
	// `@job` class (`{of: ShopOrders, job: "ExpireCarts"}`).
	Job string `json:"job,omitempty" yaml:"job,omitempty"`

	// Worker names a worker of the API service Service names: the name of
	// its `@worker` class (`{of: ShopOrders, worker: "FulfilOrders"}`).
	Worker string `json:"worker,omitempty" yaml:"worker,omitempty"`

	// Deriver names a deriver of the API service Service names: the name
	// of its `@deriver` class (`{of: ShopCart, deriver: "TriageTickets"}`).
	Deriver string `json:"deriver,omitempty" yaml:"deriver,omitempty"`

	// App names an app of the API service Service names: the name of its
	// `@app` class (`{of: ShopStock, app: "Backoffice"}`, D78).
	App string `json:"app,omitempty" yaml:"app,omitempty"`
}

// String renders the reference the way resolution errors quote it.
func (r DeployableRef) String() string {
	if r.Service != nil {
		if r.Job != "" {
			return r.Service.Name + " job " + r.Job
		}
		if r.Worker != "" {
			return r.Service.Name + " worker " + r.Worker
		}
		if r.Deriver != "" {
			return r.Service.Name + " deriver " + r.Deriver
		}
		if r.App != "" {
			return r.Service.Name + " app " + r.App
		}
		return r.Service.Name
	}
	return r.Deployable
}

// Stack is a stack's declarations (section 4.1).
type Stack struct {
	// Name is the stack's name: its service's name. It is the `<stack>`
	// segment of `stack/<stack>/<environment>/environment.json`.
	Name string `json:"name" yaml:"name"`

	// Deploy names the entry points. Every service they reach through
	// `authDb`, DB dependencies and `calls` joins the stack.
	Deploy []ServiceRef `json:"deploy,omitempty" yaml:"deploy,omitempty"`

	// Expose names what is reachable from outside the environment. Each
	// must be a server, a site or an app (D78); a site is exposed whether it
	// is named here or not (D55).
	Expose []DeployableRef `json:"expose,omitempty" yaml:"expose,omitempty"`

	// Origins put a site and APIs it calls on one origin in every
	// environment (D91): each API under SiteDevAPIPath(service) on the
	// site's own origin, as `stack dev`'s proxy serves it (D82).
	Origins []*Origin `json:"origins,omitempty" yaml:"origins,omitempty"`

	// Images are what the stack adds to the images of its deployables
	// (D144): system packages, and a Dockerfile of the project's that
	// extends the generated image. An image serves every environment, so
	// the stack names its additions once, here, and no environment's
	// settings change them.
	Images []*DeployableImage `json:"images,omitempty" yaml:"images,omitempty"`

	// Search names the search database (#740): the DB service whose
	// environment index (outputs.sql.search.environmentIndex) every
	// environment's search across its databases reads. Nil keeps each
	// database's own index.
	Search *ServiceRef `json:"search,omitempty" yaml:"search,omitempty"`

	// Deployables are the declared deployables: those that differ from the
	// defaults of section 3.2. StackOf gives them in name order.
	Deployables []*DeployableDecl `json:"deployables,omitempty" yaml:"deployables,omitempty"`

	// Networks are the declared private overlay networks (@network classes).
	// StackOf gives them in name order.
	Networks []*Network `json:"networks,omitempty" yaml:"networks,omitempty"`

	// Environments are the stack's environments. StackOf gives them in the
	// order they are declared (EnvironmentDecl.Order), the order the
	// generated CI deploys them in (D47).
	Environments []*Environment `json:"environments,omitempty" yaml:"environments,omitempty"`
}

// Network returns the network named name, or nil.
func (s *Stack) Network(name string) *Network {
	for _, n := range s.Networks {
		if n != nil && n.Name == name {
			return n
		}
	}
	return nil
}

// NetworkProtocol constants for external peer ports.
const (
	NetworkProtocolHTTP  = "http"
	NetworkProtocolHTTPS = "https"
	NetworkProtocolTCP   = "tcp"
)

// NetworkPort is a single port exposed by an external peer on a private network.
type NetworkPort struct {
	// Port is the TCP port on the peer (1..65535).
	Port int `json:"port" yaml:"port" jsonschema:"minimum=1,maximum=65535"`

	// Protocol is http, https or tcp.
	Protocol string `json:"protocol" yaml:"protocol" jsonschema:"enum=http,enum=https,enum=tcp"`
}

// NetworkPeer is an unmanaged external host participating in a private network.
type NetworkPeer struct {
	// Description is a human-readable description shown by onboarding CLI commands.
	Description string `json:"description,omitempty" yaml:"description,omitempty"`

	// OS is an optional hint ("macos", "linux", "windows") for onboarding instructions.
	OS string `json:"os,omitempty" yaml:"os,omitempty" jsonschema:"enum=macos,enum=linux,enum=windows"`

	// SSH enables Tailscale SSH (or provider-equivalent remote management) for
	// deploying and managing services on this host (e.g., `platform: "tailscale.host"`).
	SSH bool `json:"ssh,omitempty" yaml:"ssh,omitempty"`

	// Ports maps port alias names to ports exposed by this peer.
	Ports map[string]*NetworkPort `json:"ports,omitempty" yaml:"ports,omitempty"`

	// Calls lists managed members of the network that this peer initiates
	// inbound requests to over the private network.
	Calls []DeployableRef `json:"calls,omitempty" yaml:"calls,omitempty"`
}

// Network is a declared private overlay network in a stack.
type Network struct {
	// Name is the declaring @network class's name.
	Name string `json:"name" yaml:"name"`

	// Members are the managed deployables attached to this network.
	Members []DeployableRef `json:"members" yaml:"members"`

	// Peers are unmanaged external hosts that join this network.
	Peers map[string]*NetworkPeer `json:"peers,omitempty" yaml:"peers,omitempty"`
}

// NetworkDecl is the declaration of an `@network` class.
type NetworkDecl struct {
	// Members are the managed deployables attached to this network.
	Members []DeployableRef `json:"members" yaml:"members"`

	// Peers are unmanaged external hosts that join this network.
	Peers map[string]*NetworkPeer `json:"peers,omitempty" yaml:"peers,omitempty"`
}

// NetworkPlacement binds a declared `@network` class to a network provider in
// an environment, or disables it (`enabled: false`).
type NetworkPlacement struct {
	// Of is the declared `@network` class name.
	Of string `json:"of" yaml:"of"`

	// Provider names the registered network platform (`tailscale`, `local`, ...).
	// May be omitted when extending an environment to override values or disable.
	Provider string `json:"provider,omitempty" yaml:"provider,omitempty"`

	// Enabled turns the network on or off in this environment (on unless false).
	Enabled *bool `json:"enabled,omitempty" yaml:"enabled,omitempty"`

	// Values are the provider-specific settings (`tailscale: { tailnetId }`),
	// checked against the schema the network platform registers.
	Values map[string]any `json:"values,omitempty" yaml:"values,omitempty"`
}

// PeerRef binds an `@envVars` field to a port exposed by an external peer on a
// declared private network.
type PeerRef struct {
	// Network is the declared `@network` class name.
	Network string `json:"network" yaml:"network"`

	// Peer is the peer key in the network's `peers` map.
	Peer string `json:"peer" yaml:"peer"`

	// Port is the port alias in the peer's `ports` map.
	Port string `json:"port" yaml:"port"`
}

// Environment returns the environment named name, or nil.
func (s *Stack) Environment(name string) *Environment {
	for _, env := range s.Environments {
		if env != nil && env.Name == name {
			return env
		}
	}
	return nil
}

// Origin is one element of `@stack`'s origins (D91): a site that serves
// APIs it calls on its own origin, each under SiteDevAPIPath(service), so
// the page calls them with no CORS, and a cookie session needs no trusted
// origin and no shared domain.
type Origin struct {
	// Site is the Site service whose origin it is.
	Site ServiceRef `json:"site" yaml:"site"`

	// APIs are the API services the origin serves, each one the site
	// calls. Empty is every API the site calls.
	APIs []ServiceRef `json:"apis,omitempty" yaml:"apis,omitempty"`
}

// DeployableImage is one element of `@stack`'s images (D144): what the
// stack adds to the image of one deployable that runs code, a server, a
// job, a worker, a deriver or an app. At least one of Packages and Extend
// is set.
type DeployableImage struct {
	// Of names the deployable, as a settings element's `of` does: a
	// service's handle or a declared server's class, with a job, a worker,
	// a deriver or an app beside the handle.
	Of DeployableRef `json:"of" yaml:"of"`

	// Packages are Debian packages the image's final stage installs with
	// `apt-get install --no-install-recommends`: a headless browser, a PDF
	// tool, fonts. Each is a package's name, with no version.
	Packages []string `json:"packages,omitempty" yaml:"packages,omitempty"`

	// Extend is the path of a Dockerfile the project owns, slash-separated
	// and relative to the repository root, the parent of the schemas root,
	// as the naming file's implementation paths are. A deploy builds the
	// generated image, then builds this file with the build argument BASE
	// set to that image, and deploys the result. The directory that holds
	// the file is in the build context, so it copies what lies beside it.
	Extend string `json:"extend,omitempty" yaml:"extend,omitempty"`
}

// DeployableDecl is a declared deployable, such as an `@server` class. It
// is declared only to change a default: to run several APIs in one
// process, or to host several DB schemas on one database. It only groups:
// a server's edges are the union of its APIs' edges, from their `authDb`
// and `calls` (section 3.3).
type DeployableDecl struct {
	// Name is the declaring class's name.
	Name string `json:"name" yaml:"name"`

	// Kind is the deployable's kind.
	Kind DeployableKind `json:"kind" yaml:"kind"`

	// Serves lists the API services a server serves.
	Serves []ServiceRef `json:"serves,omitempty" yaml:"serves,omitempty"`

	// Hosts lists the DB services a database hosts.
	Hosts []ServiceRef `json:"hosts,omitempty" yaml:"hosts,omitempty"`
}

// Environment places the stack's deployables on a target and sets the
// values only a person can decide (sections 4.1 and 5.4).
type Environment struct {
	// Name is the environment's name: the declaring class's name.
	Name string `json:"name" yaml:"name"`

	// Extends names the environment this one inherits its values from.
	Extends string `json:"extends,omitempty" yaml:"extends,omitempty"`

	// Target names the target that places every deployable no setting
	// places elsewhere. An environment that extends another may leave it
	// empty to inherit it.
	Target string `json:"target,omitempty" yaml:"target,omitempty"`

	// Values are the target's environment values (`gcp: {project,
	// region}`), checked against the schema the target registers. An
	// extending environment's values are merged key by key over its
	// parent's.
	Values map[string]any `json:"values,omitempty" yaml:"values,omitempty"`

	// Domain is where exposed servers are reached.
	Domain string `json:"domain,omitempty" yaml:"domain,omitempty"`

	// DNS places the domain's records on a DNS platform. Nil takes the
	// target's default.
	DNS *DNSPlacement `json:"dns,omitempty" yaml:"dns,omitempty"`

	// Networks bind declared `@network` classes to network providers in
	// this environment, or turn them off (`enabled: false`).
	Networks []*NetworkPlacement `json:"networks,omitempty" yaml:"networks,omitempty"`

	// Settings set values per deployable.
	Settings []*DeployableSettings `json:"settings,omitempty" yaml:"settings,omitempty"`

	// Uses binds external services provided by other deployed stacks (or direct
	// URLs in local dev) instead of deploying them inside this stack.
	Uses map[string]*StackUse `json:"uses,omitempty" yaml:"uses,omitempty"`

	// Parameters make the environment a family, one member per value
	// (section 5.4). A value is never written into a generated file.
	Parameters []string `json:"parameters,omitempty" yaml:"parameters,omitempty"`
}

// StackUse binds one external stack (or direct URL) whose deployed services
// this environment calls without deploying them locally.
type StackUse struct {
	// Stack names the external stack (whose Pulumi project is derived from it).
	Stack string `json:"stack,omitempty" yaml:"stack,omitempty"`

	// Environment names the external stack's environment (e.g. "Production").
	Environment string `json:"environment,omitempty" yaml:"environment,omitempty"`

	// Services lists the API services provided by this external stack.
	Services []ServiceRef `json:"services,omitempty" yaml:"services,omitempty"`

	// URL optionally supplies a static base URL (e.g. for local dev) instead
	// of reading the address from a cross-stack reference.
	URL string `json:"url,omitempty" yaml:"url,omitempty"`

	// Audience is the `aud` of the service credential the environment's
	// servers, jobs, workers, derivers and apps send the services: the one
	// the external stack's servers accept of a caller outside it
	// (ExternalCaller). The caller's platform makes the credential
	// (registry.PlatformSpec.ExternalCredential), and resolution refuses an
	// audience on a platform that makes none. Unset, the calls carry no
	// service credential, whether URL is set or not.
	Audience string `json:"audience,omitempty" yaml:"audience,omitempty"`
}

// DNSPlacement names the DNS platform that holds an environment's records
// and the values it needs (`dns: { cloudflare: { zone, zoneId } }`).
type DNSPlacement struct {
	// Platform is the registered DNS platform's name.
	Platform string `json:"platform" yaml:"platform"`

	// Values are checked against the schema the DNS platform registers.
	Values map[string]any `json:"values,omitempty" yaml:"values,omitempty"`
}

// DeployableSettings is one `settings` element of an environment.
type DeployableSettings struct {
	// Of names the deployable the element sets.
	Of DeployableRef `json:"of" yaml:"of"`

	// Platform places the deployable on a platform other than the one its
	// environment's target names for its kind.
	Platform string `json:"platform,omitempty" yaml:"platform,omitempty"`

	// Dialect selects the SQL dialect for a DB deployable when its schema
	// declares multiple dialects (such as ["sqlite", "postgres"]).
	Dialect string `json:"dialect,omitempty" yaml:"dialect,omitempty"`

	// Values are the platform settings (`minInstances`, `tier`), checked
	// against the schema of the platform the deployable lands on.
	Values map[string]any `json:"values,omitempty" yaml:"values,omitempty"`

	// Env binds fields of a server's `@envVars` type, keyed by field name.
	// A job's fields are its API's: it takes the env its API's server is
	// given, with its own over that.
	Env map[string]EnvValue `json:"env,omitempty" yaml:"env,omitempty"`

	// Schedule replaces a job's schedule, a five-field cron, and TimeZone
	// the IANA time zone it is read in. Only an element whose `of` names a
	// job sets them (D52).
	Schedule string `json:"schedule,omitempty" yaml:"schedule,omitempty"`
	TimeZone string `json:"timeZone,omitempty" yaml:"timeZone,omitempty"`

	// Enabled turns a job's schedule on or off. Unset, a schedule runs,
	// except in a parameterized environment, whose members run none unless
	// their settings turn it on. A job whose schedule is off runs only on
	// demand. A worker's turns it on or off: one that is off runs no
	// instance, and its queue's messages wait (D53). A deriver's turns it
	// on or off too: one that is off runs no instance,
	// and its fields stay stale until it is on again (D74). An app's turns
	// it on or off: one that is off is in the environment, with its edges,
	// and its target runs nothing for it (D78).
	Enabled *bool `json:"enabled,omitempty" yaml:"enabled,omitempty"`

	// OnDeploy runs a job once on every deploy of the environment, after
	// the last rollout wave and before the contract phase, whether or not
	// it has a schedule: a backfill the new servers' data needs before the
	// contract drops what it reads, say. Unset, a job runs on no deploy; a
	// later environment of the chain turns off what an earlier one turned
	// on with false. Only an element whose `of` names a job sets it (D52,
	// amended).
	OnDeploy *bool `json:"onDeploy,omitempty" yaml:"onDeploy,omitempty"`

	// Instances is how many instances of a worker the environment runs,
	// one unless set, and Concurrency how many messages each handles at a
	// time, its `@worker` concurrency unless set. Only an element whose
	// `of` names a worker sets them (D53), or a deriver, which runs zero
	// instances or one, and whose concurrency is how many answers it runs
	// at a time, its `@deriver` concurrency unless set (D74).
	Instances   *int `json:"instances,omitempty" yaml:"instances,omitempty"`
	Concurrency *int `json:"concurrency,omitempty" yaml:"concurrency,omitempty"`

	// MaxInstances is the most instances of a worker a target may run as
	// its queue's depth grows, Instances then the fewest: a range a
	// scaler moves the instance count within (D53, amended). gcp's worker
	// pools scale, a Cloud Scheduler job running the migration job's
	// scale command every minute; local runs one process, and cloudflare
	// refuses a range. Only an element whose `of` names a worker sets it.
	MaxInstances *int `json:"maxInstances,omitempty" yaml:"maxInstances,omitempty"`

	// Mode is how a worker runs (D145): WorkerModePool, the default, keeps
	// its instances running, and WorkerModeDrain runs it as a job that
	// empties its queue and exits. Idle is how long a worker in drain mode
	// waits with no message ready or held before it exits, a duration of
	// whole seconds, DefaultWorkerIdleSeconds when unset. Tick is how often
	// a platform's fallback schedule runs a worker that drains on a tick (a
	// worker in drain mode on gcp, or a drainer on cloudflare): a duration
	// of evenly spaced whole minutes up to an hour ("1m", "2m", "3m", "4m",
	// "5m", "6m", "10m", "12m", "15m", "20m", "30m" or "1h"); empty takes
	// the platform's default. Only an element whose `of` names a worker sets
	// them.
	Mode string `json:"mode,omitempty" yaml:"mode,omitempty"`
	Idle string `json:"idle,omitempty" yaml:"idle,omitempty"`
	Tick string `json:"tick,omitempty" yaml:"tick,omitempty"`

	// Models maps a deriver's model labels, the `model` of each field of
	// its tables' Derived configs, to the provider's model each stands for
	// in the environment (#651): `{ standard: "claude-haiku-4-5" }`. An
	// environment's map merges over its parent's, label by label. Once any
	// environment of the stack maps a label of a deriver, every
	// environment that runs it maps each of its labels. Only an element
	// whose `of` names a deriver sets it.
	Models map[string]string `json:"models,omitempty" yaml:"models,omitempty"`

	// DailyCostCapMicros caps what a deriver's answers cost in a UTC day,
	// in millionths of the unit their usage's costMicros counts (#651):
	// once they reach it, the deriver calls no method until the next day.
	// It is one or more. Only an element whose `of` names a deriver sets
	// it.
	DailyCostCapMicros *int64 `json:"dailyCostCapMicros,omitempty" yaml:"dailyCostCapMicros,omitempty"`

	// ExternalCallers are callers from outside the stack that a server
	// admits to its APIs' operations with a service clause (#1409): a
	// service of another stack or of another cloud project, whose
	// credential the server verifies as it does that of a caller an edge
	// gives it. An environment's list merges over its parent's, caller by
	// caller by name. Only an element whose `of` names a server sets it.
	ExternalCallers []*ExternalCaller `json:"externalCallers,omitempty" yaml:"externalCallers,omitempty"`
}

// ExternalCaller is one caller from outside the stack: the identity its
// service credential names, and the issuer that vouches for it. Google's
// issuer (GoogleIssuer) needs nothing more, and another names where it
// publishes its keys.
type ExternalCaller struct {
	// Name names the caller in the stack, its plan and the server's logs,
	// where it is ExternalCallerDeployable(Name).
	Name string `json:"name" yaml:"name"`

	// To is the API the caller calls: one the server serves whose
	// operations have a service clause. Unset, it is the only such API.
	To *ServiceRef `json:"to,omitempty" yaml:"to,omitempty"`

	// Issuer is the `iss` of the caller's credentials.
	Issuer string `json:"issuer" yaml:"issuer"`

	// Subject is the identity the credential names: a Google service
	// account's email, or the SubjectClaim's value of another issuer.
	Subject string `json:"subject" yaml:"subject"`

	// Audience is the credential's `aud`. Unset, it is the audience the
	// server's platform gives it (registry.PlatformSpec.ServiceAudience).
	Audience string `json:"audience,omitempty" yaml:"audience,omitempty"`

	// Serves are the APIs the caller counts as a server of, which an
	// operation's `from` is checked against. Unset, it serves none, so it
	// reaches only the operations whose clause names no `from`.
	Serves []ServiceRef `json:"serves,omitempty" yaml:"serves,omitempty"`

	// JWKSURL is where an issuer other than Google publishes its keys.
	JWKSURL string `json:"jwksUrl,omitempty" yaml:"jwksUrl,omitempty"`

	// Algorithms are the signing algorithms accepted of an issuer other
	// than Google; RS256 unless set.
	Algorithms []string `json:"algorithms,omitempty" yaml:"algorithms,omitempty"`

	// SubjectClaim is the claim of an issuer other than Google that names
	// the caller; `sub` unless set.
	SubjectClaim string `json:"subjectClaim,omitempty" yaml:"subjectClaim,omitempty"`
}

// EnvValue is the value an environment gives one config field: a literal,
// one of the environment's parameters, or a port exposed by an external peer
// on a declared private network. Exactly one is set.
type EnvValue struct {
	// Value is a literal: a string, a number or a boolean.
	Value any `json:"value,omitempty" yaml:"value,omitempty" jsonschema:"oneof_type=string;number;boolean"`

	// Parameter names one of the environment's parameters.
	Parameter string `json:"parameter,omitempty" yaml:"parameter,omitempty"`

	// Peer binds the field to a port exposed by an external peer on a
	// declared `@network` class.
	Peer *PeerRef `json:"peer,omitempty" yaml:"peer,omitempty"`
}

// StackDecl is the declaration of a stack's `@stack` class: Stack's
// Deploy, Expose, Origins and Images.
type StackDecl struct {
	// Deploy names the entry points.
	Deploy []ServiceRef `json:"deploy,omitempty" yaml:"deploy,omitempty"`

	// Expose names what is reachable from outside the environment.
	Expose []DeployableRef `json:"expose,omitempty" yaml:"expose,omitempty"`

	// Origins put a site and APIs it calls on one origin (D91).
	Origins []*Origin `json:"origins,omitempty" yaml:"origins,omitempty"`

	// Images are what the stack adds to its deployables' images (D144).
	Images []*DeployableImage `json:"images,omitempty" yaml:"images,omitempty"`

	// Search names the search database (#740).
	Search *ServiceRef `json:"search,omitempty" yaml:"search,omitempty"`
}

// ServerDecl is the declaration of an `@server` class: a declared server
// that serves several APIs in one process.
type ServerDecl struct {
	// Serves lists the API services the server serves.
	Serves []ServiceRef `json:"serves" yaml:"serves"`
}

// DatabaseDecl is the declaration of an `@database` class: a declared
// database that hosts several DB schemas.
type DatabaseDecl struct {
	// Hosts lists the DB services the database hosts.
	Hosts []ServiceRef `json:"hosts" yaml:"hosts"`
}

// EnvironmentDecl is the declaration of an `@environment` class: an
// Environment without the name and the parent, which are the class's name
// and the class it extends, and with its place among the stack's
// environments. Its other fields are Environment's.
type EnvironmentDecl struct {
	Target     string                `json:"target,omitempty" yaml:"target,omitempty"`
	Values     map[string]any        `json:"values,omitempty" yaml:"values,omitempty"`
	Domain     string                `json:"domain,omitempty" yaml:"domain,omitempty"`
	DNS        *DNSPlacement         `json:"dns,omitempty" yaml:"dns,omitempty"`
	Networks   []*NetworkPlacement   `json:"networks,omitempty" yaml:"networks,omitempty"`
	Settings   []*DeployableSettings `json:"settings,omitempty" yaml:"settings,omitempty"`
	Uses       map[string]*StackUse  `json:"uses,omitempty" yaml:"uses,omitempty"`
	Parameters []string              `json:"parameters,omitempty" yaml:"parameters,omitempty"`

	// Order is the environment's place in declaration order, from 1. The
	// TypeScript reader numbers the `@environment` classes: the schema
	// files in path order, and the classes of a file in source order. A
	// data form writes it; zero is none, and such an environment comes
	// after those with one (D47).
	Order int `json:"order,omitempty" yaml:"order,omitempty"`
}

// StackOf assembles the stack a Stack schema declares from its types'
// declarations. The stack takes the schema's name, the `@stack` class gives
// its entry points and what it exposes, each `@server` and `@database`
// class is a declared deployable, each `@network` class is a declared
// private overlay network, and each `@environment` class is an
// environment that extends the class it extends, in declaration order
// (EnvironmentNames). It returns nil when no type declares `@stack`, and
// reads the first by name when several do. It checks nothing: the Stack
// kind's verification does, and resolution checks the rest.
func StackOf(schema *Schema) *Stack {
	if schema == nil {
		return nil
	}
	names := slices.Sorted(maps.Keys(schema.Types))
	var stack *Stack
	var deployables []*DeployableDecl
	var networks []*Network
	for _, name := range names {
		td := schema.Types[name]
		if td == nil {
			continue
		}
		if td.Stack != nil && stack == nil {
			stack = &Stack{
				Name:    schema.Name,
				Deploy:  td.Stack.Deploy,
				Expose:  td.Stack.Expose,
				Origins: td.Stack.Origins,
				Images:  td.Stack.Images,
				Search:  td.Stack.Search,
			}
		}
		if td.Server != nil {
			deployables = append(deployables, &DeployableDecl{Name: td.Name, Kind: DeployableServer, Serves: td.Server.Serves})
		}
		if td.Database != nil {
			deployables = append(deployables, &DeployableDecl{Name: td.Name, Kind: DeployableDatabase, Hosts: td.Database.Hosts})
		}
		if td.Network != nil {
			networks = append(networks, &Network{Name: td.Name, Members: td.Network.Members, Peers: td.Network.Peers})
		}
	}
	if stack == nil {
		return nil
	}
	stack.Deployables = deployables
	stack.Networks = networks
	for _, name := range EnvironmentNames(schema.Types) {
		td := schema.Types[name]
		e := td.Environment
		stack.Environments = append(stack.Environments, &Environment{
			Name:       td.Name,
			Extends:    td.Extends,
			Target:     e.Target,
			Values:     e.Values,
			Domain:     e.Domain,
			DNS:        e.DNS,
			Networks:   e.Networks,
			Settings:   e.Settings,
			Uses:       e.Uses,
			Parameters: e.Parameters,
		})
	}
	return stack
}

// EnvironmentNames returns the names of the types that declare an
// `@environment`, in declaration order: by EnvironmentDecl.Order, then
// those without one by name. Equal orders, which the Stack kind's
// verification refuses, keep name order, so the result is the same on
// every call.
func EnvironmentNames(types map[string]*TypeDef) []string {
	var names []string
	for name, td := range types {
		if td != nil && td.Environment != nil {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	order := func(name string) int { return max(types[name].Environment.Order, 0) }
	sort.SliceStable(names, func(i, j int) bool {
		a, b := order(names[i]), order(names[j])
		if (a == 0) != (b == 0) {
			return b == 0
		}
		return a < b
	})
	return names
}

// StackReferences returns every service handle the declarations of a Stack
// schema's classes hold: `@stack`'s deploy, its exposed handles and its
// origins' sites and APIs (D91), `@server`'s serves, `@database`'s hosts
// and each settings element's `of`,
// in declaration order and with repeats. They are the schema's references
// (Schema.References, D41). The TypeScript form records them from the
// decorators' arguments; the data forms write the declarations as these
// typed fields, so the loader adds them from here in every form.
func StackReferences(schema *Schema) []ServiceRef {
	if schema == nil {
		return nil
	}
	names := slices.Sorted(maps.Keys(schema.Types))
	var refs []ServiceRef
	deployable := func(ref DeployableRef) {
		if ref.Service != nil {
			refs = append(refs, *ref.Service)
		}
	}
	for _, name := range names {
		td := schema.Types[name]
		if td == nil {
			continue
		}
		if td.Stack != nil {
			refs = append(refs, td.Stack.Deploy...)
			for _, exposed := range td.Stack.Expose {
				deployable(exposed)
			}
			for _, origin := range td.Stack.Origins {
				if origin != nil {
					refs = append(refs, origin.Site)
					refs = append(refs, origin.APIs...)
				}
			}
		}
		if td.Server != nil {
			refs = append(refs, td.Server.Serves...)
		}
		if td.Database != nil {
			refs = append(refs, td.Database.Hosts...)
		}
		if td.Network != nil {
			for _, member := range td.Network.Members {
				deployable(member)
			}
			peerNames := slices.Sorted(maps.Keys(td.Network.Peers))
			for _, peerName := range peerNames {
				if peer := td.Network.Peers[peerName]; peer != nil {
					for _, called := range peer.Calls {
						deployable(called)
					}
				}
			}
		}
		if td.Environment != nil {
			for _, settings := range td.Environment.Settings {
				if settings != nil {
					deployable(settings.Of)
				}
			}
		}
	}
	return refs
}
