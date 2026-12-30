package ir

import (
	"encoding/json"
	"fmt"
)

// ResolvedEnvironmentVersion is the version of the environment.json format
// ResolvedEnvironment encodes to.
const ResolvedEnvironmentVersion = 1

// ResolvedEnvironment is one environment of a stack with every need wired
// to something that provides it (docs/stack-model.md, section 5.1). It is
// what `<output-root>/stack/<stack>/<environment>/environment.json`
// holds, and the only input renderers and provisioners read: none of them
// recomputes an address or a name.
type ResolvedEnvironment struct {
	// Version is ResolvedEnvironmentVersion.
	Version int `json:"version"`

	// Stack and Environment name what was resolved.
	Stack       string `json:"stack"`
	Environment string `json:"environment"`

	// Extends names the parent environment, whose infrastructure the
	// members of a parameterized environment share.
	Extends string `json:"extends,omitempty"`

	// Target is the environment's target; Provisioner is the provisioner
	// the target names, if any.
	Target      string `json:"target"`
	Provisioner string `json:"provisioner,omitempty"`

	// Values are the target's environment values, with the parent's
	// merged in.
	Values map[string]any `json:"values,omitempty"`

	// Parameters are the environment's parameters, the parent's first.
	Parameters []string `json:"parameters,omitempty"`

	// Domain is where exposed servers are reached; DNS holds its records.
	Domain string       `json:"domain,omitempty"`
	DNS    *ResolvedDNS `json:"dns,omitempty"`

	// Search is the database that holds the environment's search index
	// (#740), by its deployable's name: the database that hosts the
	// stack's search database. Empty when the stack names none, and each
	// database keeps its own index.
	Search string `json:"search,omitempty"`

	// Networks are the enabled private overlay networks of the environment,
	// sorted by name.
	Networks []*ResolvedNetwork `json:"networks,omitempty"`

	// Guests are the providers other than the target's own that the
	// environment places a deployable on through a settings platform,
	// sorted by provider (D63, issue #643): Workers beside Cloud Run. One
	// program deploys every provider's nodes under the target's state; a
	// guest's target serves its deployables' builds, secrets, migrations
	// and policy rules, and its credentials reach the run. Empty for an
	// environment whose deployables are all on its target's provider.
	Guests []*GuestProvider `json:"guests,omitempty"`

	// Deployables are sorted by name.
	Deployables []*ResolvedDeployable `json:"deployables"`

	// Disabled are the deployables the environment's settings turn off
	// and so places nowhere, sorted by name: a memory store with `enabled:
	// false`, which no platform realizes and no edge reaches, so the field
	// of every workload that lists it is unset and each opens it disabled
	// (D75).
	Disabled []*DisabledDeployable `json:"disabled,omitempty"`

	// Edges are sorted by ID.
	Edges []*Edge `json:"edges,omitempty"`

	// Secrets are the secrets the servers read, sorted by ID. Their values
	// are entered with `stack secrets set` and never written to a file.
	Secrets []*StackSecret `json:"secrets,omitempty"`

	// Resources is the graph the platforms, connectors and DNS platform
	// lowered the environment to.
	Resources *ResourceGraph `json:"resources"`

	// ExternalStacks lists external stacks referenced via `@environment({ uses })`,
	// sorted by alias.
	ExternalStacks []*ResolvedExternalStack `json:"externalStacks,omitempty"`

	// DeployOrder is the order the steps run in (section 5.3).
	DeployOrder []*DeployStep `json:"deployOrder"`
}

// ResolvedExternalStack records one cross-stack binding consumed by this
// environment.
type ResolvedExternalStack struct {
	Alias       string       `json:"alias"`
	Stack       string       `json:"stack,omitempty"`
	Environment string       `json:"environment,omitempty"`
	Services    []ServiceRef `json:"services,omitempty"`
	URL         string       `json:"url,omitempty"`
	Audience    string       `json:"audience,omitempty"`
}

// Deployable returns the deployable named name, or nil.
func (e *ResolvedEnvironment) Deployable(name string) *ResolvedDeployable {
	for _, d := range e.Deployables {
		if d.Name == name {
			return d
		}
	}
	return nil
}

// Guest returns the guest provider named provider, or nil.
func (e *ResolvedEnvironment) Guest(provider string) *GuestProvider {
	for _, g := range e.Guests {
		if g != nil && g.Provider == provider {
			return g
		}
	}
	return nil
}

// GuestProvider is a provider other than the environment's target's own
// that the environment places deployables on (D63, issue #643).
type GuestProvider struct {
	// Provider is the provider (registry.PlatformSpec.Provider).
	Provider string `json:"provider"`

	// Target is the registered target whose provider it is, whose deploy
	// seams serve the guest's deployables: its secret store holds the
	// secrets they read, its builder or bundle store their artifacts, its
	// migration runner their databases, its job runner their jobs, and its
	// policy rules judge their nodes. Empty when no linked target has the
	// provider, which a deploy refuses.
	Target string `json:"target,omitempty"`

	// Deployables are the deployables placed on the provider's platforms,
	// sorted.
	Deployables []string `json:"deployables"`

	// Credentials are the secrets the provider reads when it deploys, as
	// its platforms name them (registry.PlatformSpec.Credentials), each
	// secret once, sorted by secret. Their values live in the environment
	// target's secret store, beside the DNS platform's, and reach the
	// provisioner and the guest target's seams as environment variables.
	Credentials []*PlatformCredential `json:"credentials,omitempty"`
}

// Network returns the resolved network named name, or nil.
func (e *ResolvedEnvironment) Network(name string) *ResolvedNetwork {
	for _, n := range e.Networks {
		if n != nil && n.Name == name {
			return n
		}
	}
	return nil
}

// NetworkMode is how a compute platform attaches a deployable to a private
// overlay network.
type NetworkMode string

const (
	// NetworkModeSidecar runs the network agent as a sibling container in the
	// same pod/revision sharing the loopback interface (e.g., GCP Cloud Run).
	NetworkModeSidecar NetworkMode = "sidecar"

	// NetworkModeInContainer runs the network agent as a PID 1 wrapper inside
	// a single container (e.g., Cloudflare Containers).
	NetworkModeInContainer NetworkMode = "in-container"

	// NetworkModeLocal connects directly over loopback or LAN during `stack dev`.
	NetworkModeLocal NetworkMode = "local"

	// NetworkModeHost runs the deployable directly on a managed BYO host that is
	// natively joined to the private overlay network (e.g., a Mac Mini or Linux
	// machine managed over Tailscale SSH via launchd/systemd).
	NetworkModeHost NetworkMode = "host"
)

// Valid reports whether m is a network attachment mode v1 knows.
func (m NetworkMode) Valid() bool {
	return m == NetworkModeSidecar || m == NetworkModeInContainer || m == NetworkModeLocal || m == NetworkModeHost
}

// ResolvedNetwork is a private overlay network resolved for an environment.
type ResolvedNetwork struct {
	// Name is the declaring `@network` class name.
	Name string `json:"name"`

	// Provider is the registered network platform name (`tailscale`, `local`, ...).
	Provider string `json:"provider"`

	// Values are the provider-specific values, merged over the extends chain.
	Values map[string]any `json:"values,omitempty"`

	// Members are the resolved deployable names attached to this network, sorted.
	Members []string `json:"members"`

	// Peers are the external peers declared on this network, sorted by name.
	Peers []*ResolvedPeer `json:"peers,omitempty"`

	// Credentials are the secrets the network platform's provider reads during
	// plan/apply/destroy, stored in the target's secret store.
	Credentials []*PlatformCredential `json:"credentials,omitempty"`
}

// ResolvedPeer is one external peer declared on a resolved network.
type ResolvedPeer struct {
	Name        string              `json:"name"`
	Description string              `json:"description,omitempty"`
	OS          string              `json:"os,omitempty"`
	SSH         bool                `json:"ssh,omitempty"`
	Ports       []*ResolvedPeerPort `json:"ports,omitempty"`
	Calls       []string            `json:"calls,omitempty"`
}

// ResolvedPeerPort is one port exposed by an external peer.
type ResolvedPeerPort struct {
	Alias    string `json:"alias"`
	Port     int    `json:"port"`
	Protocol string `json:"protocol"`
}

// ResolvedNetworkAttachment is one private network attached to a deployable.
type ResolvedNetworkAttachment struct {
	// Network is the declared `@network` class name.
	Network string `json:"network"`

	// Provider is the network platform name (`tailscale`, `local`, ...).
	Provider string `json:"provider"`

	// Mode is the negotiated attachment mode between the compute platform and
	// the network provider.
	Mode NetworkMode `json:"mode"`

	// Host names the declared peer host this deployable runs on when Mode is
	// NetworkModeHost (e.g., "macMini"). Empty for cloud/local attachments.
	Host string `json:"host,omitempty"`

	// HealthPort is the localhost port the sidecar/agent serves `/readyz` on
	// (0 for local or host mode).
	HealthPort int `json:"healthPort,omitempty"`

	// Forwards are the deterministic TCP forwards from this deployable to
	// external peer ports or other managed members on this network.
	Forwards []ResolvedPortForward `json:"forwards,omitempty"`

	// Inbound describes private inbound traffic accepted from external peers or
	// other managed members on this network.
	Inbound *ResolvedInbound `json:"inbound,omitempty"`

	// Runtime is the provider-lowered runtime specification handed to the
	// compute platform (sidecar image, non-secret env vars, secret refs).
	// Nil for providers or modes that need no runtime companion (`local`, `host`).
	Runtime *NetworkRuntimeSpec `json:"runtime,omitempty"`
}

// ResolvedPortForward is one deterministic forward to an external peer port or
// another managed member over a private network.
type ResolvedPortForward struct {
	Peer       string `json:"peer,omitempty"`
	PortAlias  string `json:"portAlias,omitempty"`
	Member     string `json:"member,omitempty"`
	TargetHost string `json:"targetHost,omitempty"`
	Protocol   string `json:"protocol"`
	LocalPort  int    `json:"localPort"`
	RemotePort int    `json:"remotePort"`
	Address    string `json:"address"`
}

// ResolvedInbound describes inbound access from external peers or other managed
// members to a managed deployable over a private network.
type ResolvedInbound struct {
	Service     string   `json:"service"`
	FromPeers   []string `json:"fromPeers,omitempty"`
	FromMembers []string `json:"fromMembers,omitempty"`
}

// ResolvedHost describes a deployable deployed directly onto a managed BYO
// host over a private overlay network (such as a Mac Mini or Linux box managed
// via launchd/systemd over Tailscale SSH). Secrets are never recorded here.
type ResolvedHost struct {
	Network        string               `json:"network"`
	Host           string               `json:"host"`
	Hostname       string               `json:"hostname"`
	OS             string               `json:"os"`
	Arch           string               `json:"arch"`
	Port           int                  `json:"port,omitempty"`
	ServiceManager string               `json:"serviceManager"`
	User           string               `json:"user"`
	InstallDir     string               `json:"installDir"`
	UnitName       string               `json:"unitName"`
	TailscaleServe bool                 `json:"tailscaleServe,omitempty"`
	Runtime        string               `json:"runtime,omitempty"`
	Workerd        *ResolvedHostWorkerd `json:"workerd,omitempty"`
}

// ResolvedHostWorkerd carries standalone or Tailscale-mesh clustered `workerd`
// runtime settings for a managed BYO host (`tailscale.host` with
// `runtime: "workerd"`).
type ResolvedHostWorkerd struct {
	Experimental  bool   `json:"experimental,omitempty"`
	DataDir       string `json:"dataDir,omitempty"`
	WorkerdBin    string `json:"workerdBin,omitempty"`
	ClusterBucket string `json:"clusterBucket,omitempty"`
	ClusterPort   int    `json:"clusterPort,omitempty"`
}

// NetworkRuntimeSpec is the provider-lowered companion runtime configuration
// that a compute platform attaches as a sidecar or in-container wrapper.
// Literal secrets must never be placed in Env; pass secrets via Secrets using
// resource output references.
type NetworkRuntimeSpec struct {
	// Image is the companion container image (pinned by digest or tag).
	Image string `json:"image"`

	// Env holds non-secret environment variables for the companion process
	// (such as SUPERSCHEMATIC_NET_CONFIG). Values may contain references.
	Env map[string]any `json:"env,omitempty"`

	// Secrets holds sensitive environment variables backed by resource outputs
	// (such as an OAuth client secret). Compute platforms materialize these
	// through their secret mechanism (Secret Manager / Secrets Store) rather
	// than plain env vars.
	Secrets []NetworkSecretRef `json:"secrets,omitempty"`
}

// NetworkSecretRef binds one secret environment variable of a network companion
// to a resource output in the environment's resource graph.
type NetworkSecretRef struct {
	Env   string `json:"env"`
	Value any    `json:"value"`
}

// ResolvedDeployable is a deployable placed on a platform.
type ResolvedDeployable struct {
	// Name is the declared deployable's name, or for a default deployable
	// the name of the service it hosts or serves.
	Name string `json:"name"`

	// Kind is the deployable's kind.
	Kind DeployableKind `json:"kind"`

	// Declared is true for a declared deployable and false for a default.
	Declared bool `json:"declared,omitempty"`

	// Platform is the registered platform the deployable is placed on.
	Platform string `json:"platform"`

	// Services are the DB services a database hosts or the API services a
	// server serves, sorted by name. A job's or a worker's is its API,
	// which it serves in a callee's callers field (D52, D53).
	Services []ServiceRef `json:"services"`

	// Calls are the API services a server calls: the union of the `calls`
	// of the APIs it serves, sorted by name. A job's or a worker's are its
	// API's.
	Calls []ServiceRef `json:"calls,omitempty"`

	// Buckets are the Bucket services a server reaches: the union of the
	// `buckets` of the APIs it serves, sorted by name. A job's are its
	// API's (D54).
	Buckets []ServiceRef `json:"buckets,omitempty"`

	// MemoryStores are the MemoryStore services a server, a job or a
	// worker reaches: the union of the `memoryStores` of the APIs it
	// serves, a rateLimitStore among them, sorted by name, less those the
	// environment turns off (D75).
	MemoryStores []ServiceRef `json:"memoryStores,omitempty"`

	// Language is a server's, a job's or a worker's language; Dialect is the SQL
	// dialect a database runs, the first of its platform's dialects every
	// hosted schema supports.
	Language string `json:"language,omitempty"`
	Dialect  string `json:"dialect,omitempty"`

	// Rules is true when a deployable that runs code connects to a database
	// whose tables compose behaviors (D103, #600): its Workers bundle carries
	// the behaviors' core's WebAssembly module alongside superscalar's.
	Rules bool `json:"rules,omitempty"`

	// VersionGraph is true when a deployable that runs code connects to a
	// database that declares a version graph (D138, #592): its Workers bundle
	// carries the version graph core's WebAssembly module alongside
	// superscalar's.
	VersionGraph bool `json:"versionGraph,omitempty"`

	// Formulas is true when a deployable that runs code connects to a
	// database one of whose tables gives a Formulas field its source
	// (#1314): its Workers bundle carries the formula evaluator's engine, a
	// WebAssembly module, alongside superscalar's.
	Formulas bool `json:"formulas,omitempty"`

	// Subscribable is true when a server serves at least one API with
	// @subscribable read operations (#696), and MaxSubscriptionLifetimeSeconds
	// is the maximum effective maxLifetimeSeconds across those operations.
	Subscribable                   bool `json:"subscribable,omitempty"`
	MaxSubscriptionLifetimeSeconds int  `json:"maxSubscriptionLifetimeSeconds,omitempty"`

	// Artifact is what a deploy builds, pins and records for a server, a
	// job or a worker, as its platform says: an image, or a bundle of files
	// (D64). Empty for every other kind.
	Artifact Artifact `json:"artifact,omitempty"`

	// Image is what the stack adds to the deployable's image (D144): the
	// packages its final stage installs and the Dockerfile that extends
	// it. Nil when the stack names none. It is the same in every
	// environment, since one image serves them all.
	Image *ResolvedImage `json:"image,omitempty"`

	// Prebuilt records a digest-pinned upstream container image (and optional
	// command/args override) supplied by an imported schema bundle. When set,
	// deploys use this image directly instead of building a local Dockerfile.
	Prebuilt *PrebuiltImage `json:"prebuilt,omitempty"`

	// Job is what a job runs and when; nil for every other kind.
	Job *ResolvedJob `json:"job,omitempty"`

	// Site is what a site builds and serves; nil for every other kind
	// (D55).
	Site *ResolvedSite `json:"site,omitempty"`

	// Worker is what a worker handles and how many of it run; nil for
	// every other kind (D53).
	Worker *ResolvedWorker `json:"worker,omitempty"`

	// Deriver is what a deriver fills and how many of it run; nil for
	// every other kind (D74).
	Deriver *ResolvedDeriver `json:"deriver,omitempty"`

	// App is the app an API declares and whether it runs; nil for every
	// other kind (D78).
	App *ResolvedApp `json:"app,omitempty"`

	// Wakes are the workers in drain mode whose queues a server, a job, a
	// worker or an app may enqueue to (D145), sorted by worker: each
	// drains a queue of a database the deployable connects to, so an
	// enqueue of its may leave that worker a message while nothing of it
	// runs.
	Wakes []ResolvedWake `json:"wakes,omitempty"`

	// WokenBy are, on a worker in drain mode, the deployables that hold it
	// among their Wakes, sorted by name: its platform gives each the right
	// to start it.
	WokenBy []ResolvedWaker `json:"wokenBy,omitempty"`

	// Exposed is true for a server or an app reachable from outside the
	// environment, and for every site.
	Exposed bool `json:"exposed,omitempty"`

	// Origins names, for a server, the sites whose origin serves an API of
	// it under SiteDevAPIPath(service) (D91), sorted: a browser reaches the
	// server there, through the site's platform, whether it is exposed or
	// not. A server that is not exposed has no public address of its own,
	// and its platform admits only what the site's origin forwards.
	Origins []string `json:"origins,omitempty"`

	// Settings are the platform settings, the parent environment's merged
	// under the environment's own.
	Settings map[string]any `json:"settings,omitempty"`

	// ResourceName is the deployable's name in the environment, as its
	// platform names it. Under a parameter it references the parameter.
	ResourceName any `json:"resourceName"`

	// Address is how an edge reaches the deployable, as its platform
	// addresses it.
	Address any `json:"address,omitempty"`

	// PublicAddress is where a browser reaches an exposed deployable from
	// outside the environment, as its platform's PublicAddressOf gives it:
	// the base URL a site edge to a server derives, and a site's origin,
	// which the CORS field of each API it calls lists (D55). Empty for a
	// deployable that is not exposed, or whose platform gives none.
	PublicAddress any `json:"publicAddress,omitempty"`

	// Bindings bind every config field of a server or a job, sorted by
	// field. An optional field with no value and no default has none.
	Bindings []*Binding `json:"bindings,omitempty"`

	// Providers are the runtime providers a deployable that runs code uses
	// in the environment (D159), one per provider slot of the configs it
	// reads whose binding names one, sorted by slot. A slot left unset has
	// none.
	Providers []ResolvedProvider `json:"providers,omitempty"`

	// Networks are the private overlay networks this deployable attaches to,
	// sorted by network name.
	Networks []*ResolvedNetworkAttachment `json:"networks,omitempty"`

	// Host describes the managed BYO host placement when this deployable runs
	// on a host platform (ArtifactHost, e.g., `tailscale.host`).
	Host *ResolvedHost `json:"host,omitempty"`
}

// ResolvedImage is what a stack adds to one deployable's image (D144).
type ResolvedImage struct {
	// Packages are the Debian packages the image's final stage installs,
	// sorted, each once.
	Packages []string `json:"packages,omitempty"`

	// Extend is the Dockerfile that extends the generated image, a
	// slash-separated path relative to the repository root, or empty.
	Extend string `json:"extend,omitempty"`
}

// PrebuiltImage is a digest-pinned upstream container image (and optional
// entrypoint/args override) exported by an imported schema bundle.
type PrebuiltImage struct {
	// Image is the digest-pinned image reference (`<repo>@sha256:...`).
	Image string `json:"image"`

	// Command overrides the container entrypoint/command when non-empty.
	Command []string `json:"command,omitempty"`

	// Args overrides the container arguments when non-empty.
	Args []string `json:"args,omitempty"`
}

// HasImage reports whether a deploy builds, pins and records an image for
// d: a server, a job or a worker whose artifact is an image (neither a bundle,
// embedded binary, nor managed host artifact).
func (d *ResolvedDeployable) HasImage() bool {
	return d.Kind.RunsCode() && d.Artifact != ArtifactBundle && d.Artifact != ArtifactBinary && d.Artifact != ArtifactHost
}

// InBinary reports whether d runs inside its environment's one binary: a
// server or a worker whose platform builds none of its own (D116).
func (d *ResolvedDeployable) InBinary() bool {
	return d.Kind.RunsCode() && d.Artifact == ArtifactBinary
}

// HasBundle reports whether a deploy builds, pins and records a bundle for
// d: a server, a job or a worker whose platform builds one (D64).
func (d *ResolvedDeployable) HasBundle() bool {
	return d.Kind.RunsCode() && d.Artifact == ArtifactBundle
}

// HasHost reports whether a deploy rolls d out directly onto a managed BYO
// host via its platform's HostDeployer (e.g., `tailscale.host`).
func (d *ResolvedDeployable) HasHost() bool {
	return d.Kind.RunsCode() && d.Artifact == ArtifactHost
}

// Artifact is what a deploy builds from a server's, a job's or a worker's
// code, pins in its nodes and records in the deploy manifest (D64).
type Artifact string

const (
	// ArtifactImage is a container image, which the target's ImageBuilder
	// builds from the Dockerfile the stack's build writes, and which the
	// deploy pins by digest (D46). The default.
	ArtifactImage Artifact = "image"

	// ArtifactBundle is a directory of files that `bun bundle.ts <dir>`
	// writes in the deployable's package, which the target's
	// BundlePublisher keeps under their digest, and which the deploy pins
	// with BundleDigestToken and BundleFileToken and places beside the
	// provisioner's program (D64).
	ArtifactBundle Artifact = "bundle"

	// ArtifactBinary is the environment's one binary (D116): every server
	// and worker on a platform of this artifact is linked into the crate
	// the stack's build writes at EmbeddedDir, which `stack build` builds
	// with cargo. A deploy builds, pins and records nothing for it, and
	// rolls nothing out.
	ArtifactBinary Artifact = "binary"

	// ArtifactHost is a standalone binary or bundle deployed directly onto a
	// managed BYO host (such as a Mac Mini or Linux machine over Tailscale SSH)
	// via its platform's HostDeployer.
	ArtifactHost Artifact = "host"
)

// Valid reports whether a is an artifact v1 knows.
func (a Artifact) Valid() bool {
	return a == ArtifactImage || a == ArtifactBundle || a == ArtifactBinary || a == ArtifactHost
}

// IsBinary reports whether env builds as one binary (D116): a server or a
// worker of it runs inside the environment's binary.
func (env *ResolvedEnvironment) IsBinary() bool {
	if env == nil {
		return false
	}
	for _, d := range env.Deployables {
		if d != nil && d.InBinary() {
			return true
		}
	}
	return false
}

// ResolvedJob is a job's run in one environment (D52): the method of its
// API's Jobs interface it calls, and the schedule, time zone, timeout and
// retries that apply, each the decorator's unless the environment's
// settings change it.
type ResolvedJob struct {
	// API is the API service that declares the job; Name is its `@job`
	// class's name.
	API  string `json:"api"`
	Name string `json:"name"`

	// Schedule is the five-field cron the job runs on in this environment,
	// in TimeZone. Empty runs it only on demand: it declares none, or the
	// environment turns it off, or the environment is parameterized and
	// turns none on.
	Schedule string `json:"schedule,omitempty"`
	TimeZone string `json:"timeZone"`

	// TimeoutSeconds bounds one run; Retries is how many times a failed
	// run is run again.
	TimeoutSeconds int `json:"timeoutSeconds"`
	Retries        int `json:"retries,omitempty"`

	// OnDeploy runs the job once on every deploy, in the deploy order's
	// jobs step, after the last rollout wave and before the contract phase
	// (D52, amended). A deploy waits for the run, its retries included,
	// and fails when its last try fails.
	OnDeploy bool `json:"onDeploy,omitempty"`
}

// ResolvedWorker is a worker's run in one environment (D53): the method of
// its API's Workers interface that handles a message, the queue it claims
// from, and how many instances run, each handling how many messages at a
// time.
type ResolvedWorker struct {
	// API is the API service that declares the worker; Name is its
	// `@worker` class's name.
	API  string `json:"api"`
	Name string `json:"name"`

	// Queue is the `@queue` class whose messages the worker handles, and
	// Database the DB service that declares it: the database its API
	// connects to.
	Queue    string `json:"queue"`
	Database string `json:"database"`

	// Queues are a behavior worker's queues, its table's deadline, change
	// and event queues, each the database holds, Queue first (D103, D151);
	// empty for a @worker, whose one queue is Queue.
	Queues []string `json:"queues,omitempty"`

	// Instances is how many instances the environment runs: zero when its
	// settings turn the worker off. Concurrency is how many messages each
	// handles at a time.
	Instances   int `json:"instances"`
	Concurrency int `json:"concurrency"`

	// MaxInstances is the most instances its settings let a target run as
	// the queue's depth grows, Instances the fewest; zero when they set
	// none, a fixed count (D53, amended). Scales reports a range; gcp's
	// worker pools scale with their queues' depth, and every other target
	// refuses a range or runs Instances.
	MaxInstances int `json:"maxInstances,omitempty"`

	// Tables are the tables of the worker's queues, AllQueues' each,
	// unquoted, whose messages a scaler counts: set when the worker
	// Scales, and empty otherwise.
	Tables []string `json:"tables,omitempty"`

	// GraceSeconds is how long a stopping instance lets its running
	// handlers finish before it gives their messages back.
	GraceSeconds int `json:"graceSeconds"`

	// Mode is WorkerModeDrain for a worker that runs as a job, which
	// empties its queue and exits (D145), and empty for one whose
	// instances keep running. IdleSeconds is then how long it waits with no
	// message ready or held before it exits, and Instances how many of it
	// may run at once. TickSeconds is how often the platform's fallback
	// schedule runs the worker when settings set `tick`; zero takes the
	// platform's default (5m on gcp in drain mode, 1m on cloudflare.drainer).
	Mode        string `json:"mode,omitempty"`
	IdleSeconds int    `json:"idleSeconds,omitempty"`
	TickSeconds int    `json:"tickSeconds,omitempty"`
}

// Drains reports whether the worker runs in drain mode (D145).
func (w *ResolvedWorker) Drains() bool {
	return w != nil && w.Mode == WorkerModeDrain
}

// Scales reports whether the worker's settings give it a range of
// instances, MaxInstances over Instances, which a scaler moves its count
// within with its queues' depth (D53, amended).
func (w *ResolvedWorker) Scales() bool {
	return w != nil && w.MaxInstances > w.Instances
}

// AllQueues returns every queue the worker claims from: a behavior
// worker's Queues, or its one Queue (D151).
func (w *ResolvedWorker) AllQueues() []string {
	if w == nil {
		return nil
	}
	if len(w.Queues) > 0 {
		return w.Queues
	}
	if w.Queue == "" {
		return nil
	}
	return []string{w.Queue}
}

// ResolvedWaker is one deployable whose enqueue may start a worker in
// drain mode (D145), and the platform it runs on, by which the worker's
// platform knows whether it can name the deployable's identity.
type ResolvedWaker struct {
	Deployable string `json:"deployable"`
	Platform   string `json:"platform"`
}

// ResolvedWake is one worker in drain mode, or on a platform that drains
// at a schedule's firings (registry.PlatformSpec.WakesWorkers, D151), that
// a deployable's enqueue may start: the worker's deployable, and a queue
// it drains, by its `@queue` class, which keys the wake in
// QueueWakesVariable; a behavior worker is a wake per queue. Whether an
// environment's platform provides a wake is the platform's to say: one
// that does gives the deployable the wake and the right to use it.
type ResolvedWake struct {
	// Worker is the worker's deployable, and Queue the `@queue` class
	// whose messages it handles, of Database, a DB service the deployable
	// connects to.
	Worker   string `json:"worker"`
	Queue    string `json:"queue"`
	Database string `json:"database"`

	// Platform is the worker's platform, and ResourceName the name that
	// platform gave it, a string or a value with parameter references: a
	// platform's lowering sees its own deployable alone, so the wake
	// carries what names the worker's job and its explicit tick interval
	// (when set), so the waker's wake horizon matches the worker's fallback
	// schedule.
	Platform     string `json:"platform"`
	ResourceName any    `json:"resourceName,omitempty"`
	TickSeconds  int    `json:"tickSeconds,omitempty"`
}

// ResolvedDeriver is a deriver's run in one environment (D146): the member
// of its API's Derivers that answers its fields, the tables whose Derived
// fields it fills, and whether it runs.
type ResolvedDeriver struct {
	// API is the API service that declares the deriver; Name is its
	// `@deriver` class's name.
	API  string `json:"api"`
	Name string `json:"name"`

	// Database is the database its API connects to, and Schemas the tables
	// of it whose Derived fields it fills, as the decorator names them, or
	// every table that implements Derived when it names none.
	Database string   `json:"database"`
	Schemas  []string `json:"schemas,omitempty"`

	// Instances is how many instances the environment runs: one, or zero
	// when its settings turn the deriver off. Concurrency is how many
	// answers it runs at a time, and BatchSize how many stale fields a
	// pull asks for.
	Instances   int `json:"instances"`
	Concurrency int `json:"concurrency"`
	BatchSize   int `json:"batchSize"`

	// Models maps each model label its tables' Derived configs name to the
	// provider's model the environment's settings give it (#651), or is
	// empty when no setting of the environment maps one, and the project
	// maps the labels itself. It reaches the deriver's process as
	// DeriverModelsVariable.
	Models map[string]string `json:"models,omitempty"`

	// DailyCostCapMicros is the most the deriver's answers may cost in a
	// UTC day, in millionths of the unit their usage's costMicros counts,
	// or zero for no cap (#651). It reaches the deriver's process as
	// DeriverDailyCostCapVariable.
	DailyCostCapMicros int64 `json:"dailyCostCapMicros,omitempty"`
}

// DisabledDeployable is a deployable an environment's settings turn off,
// which no platform places (D75): a memory store with `enabled: false`.
type DisabledDeployable struct {
	// Name is the deployable's name: the MemoryStore service's.
	Name string `json:"name"`

	// Kind is the deployable's kind, memoryStore.
	Kind DeployableKind `json:"kind"`

	// Services are the services it would host: the MemoryStore service.
	Services []ServiceRef `json:"services"`

	// From names the environment of the chain whose settings turned it
	// off.
	From string `json:"from"`
}

// ResolvedApp is an app's run in one environment (D78): the API that
// declares it, its `@app` class, the extensions its build needs, and
// whether it runs.
type ResolvedApp struct {
	// API is the API service that declares the app; Name is its `@app`
	// class's name.
	API  string `json:"api"`
	Name string `json:"name"`

	// Extensions name the extensions the app's build needs, as the
	// decorator names them. A binary that links none of them refuses to
	// build the app, and resolves it as usual.
	Extensions []string `json:"extensions,omitempty"`

	// Readiness is the path the app's program answers with 200 once it is
	// ready, as `@app` declares it (ir.App.Readiness), or empty when it
	// declares none and the app is ready once its port accepts a
	// connection.
	Readiness string `json:"readiness,omitempty"`

	// Enabled is false when the environment's settings turn the app off:
	// it is in the environment, with its edges, and its target runs
	// nothing for it.
	Enabled bool `json:"enabled"`

	// HTTP reports whether this app serves HTTP traffic (nil means true).
	// When false, targets deploy it as a non-HTTP companion daemon/controller
	// with no Service or HTTP probes.
	HTTP *bool `json:"http,omitempty"`
}

// IsHTTP reports whether the resolved app serves HTTP traffic (true unless
// HTTP is explicitly false).
func (a *ResolvedApp) IsHTTP() bool {
	return a == nil || a.HTTP == nil || *a.HTTP
}

// UnmarshalJSON decodes a deployable and turns the references in its name
// and address back into Output, Parameter and Concat values.
func (d *ResolvedDeployable) UnmarshalJSON(data []byte) error {
	type plain ResolvedDeployable
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	var err error
	if p.ResourceName, err = DecodeValue(p.ResourceName); err != nil {
		return fmt.Errorf("deployable %s: resourceName: %w", p.Name, err)
	}
	if p.Address, err = DecodeValue(p.Address); err != nil {
		return fmt.Errorf("deployable %s: address: %w", p.Name, err)
	}
	if p.PublicAddress, err = DecodeValue(p.PublicAddress); err != nil {
		return fmt.Errorf("deployable %s: publicAddress: %w", p.Name, err)
	}
	for _, att := range p.Networks {
		if att == nil || att.Runtime == nil {
			continue
		}
		if att.Runtime.Env != nil {
			decoded, err := DecodeValue(map[string]any(att.Runtime.Env))
			if err != nil {
				return fmt.Errorf("deployable %s: network %s runtime env: %w", p.Name, att.Network, err)
			}
			envMap, ok := decoded.(map[string]any)
			if !ok {
				return fmt.Errorf("deployable %s: network %s runtime env must be an object", p.Name, att.Network)
			}
			att.Runtime.Env = envMap
		}
		for i := range att.Runtime.Secrets {
			decoded, err := DecodeValue(att.Runtime.Secrets[i].Value)
			if err != nil {
				return fmt.Errorf("deployable %s: network %s runtime secret %s: %w", p.Name, att.Network, att.Runtime.Secrets[i].Env, err)
			}
			att.Runtime.Secrets[i].Value = decoded
		}
	}
	*d = ResolvedDeployable(p)
	return nil
}

// Edge is a need of one deployable met by another (section 3.3).
type Edge struct {
	// ID is `<kind>:<from>-><service>`, unique in the environment.
	ID string `json:"id"`

	// Kind is sql, http, site, bucket or memoryStore.
	Kind EdgeKind `json:"kind"`

	// From is the server, job or site with the need; To is the deployable
	// that meets it.
	From string `json:"from"`
	To   string `json:"to"`

	// Service is the DB service the sql edge connects to, the API service
	// the http or site edge calls, the Bucket service the bucket edge
	// reaches, or the MemoryStore service the memoryStore edge reaches.
	Service ServiceRef `json:"service"`

	// Connector is the registered connector that realizes the edge.
	Connector string `json:"connector"`

	// Network names the shared private overlay network this edge routes over
	// when realized by a private-network connector (`network.http`).
	Network string `json:"network,omitempty"`

	// Field is the config field of From the edge's derived binding fills.
	// A site edge's is the API service's name, the key of the API in the
	// site's config (SiteConfigPath, D55).
	Field string `json:"field"`
}

// EdgeID returns the ID of the edge of kind from a deployable to a
// service.
func EdgeID(kind EdgeKind, from, service string) string {
	return string(kind) + ":" + from + "->" + service
}

// BindingSource is where a config field's value comes from (section 5.1).
type BindingSource string

const (
	// BindingLiteral is a value the environment sets, or the field's
	// default.
	BindingLiteral BindingSource = "literal"

	// BindingSecret is a secret the platform stores and a person enters.
	BindingSecret BindingSource = "secret"

	// BindingDerived is the value an edge's connector derives, or for an
	// API's callers field the value the connectors of the http edges to
	// the API derive together.
	BindingDerived BindingSource = "derived"

	// BindingParameter is one of the environment's parameters, which the
	// deploy run supplies.
	BindingParameter BindingSource = "parameter"

	// BindingPeer is an endpoint address resolved from a port on an external
	// peer declared on a private network.
	BindingPeer BindingSource = "peer"
)

// Binding binds one config field of a server.
type Binding struct {
	// Field is the config field's name.
	Field string `json:"field"`

	// Source is where the value comes from.
	Source BindingSource `json:"source"`

	// Value is a literal's, peer's or derived binding's value, which may
	// hold references.
	Value any `json:"value,omitempty"`

	// Default marks a literal taken from the field's default.
	Default bool `json:"default,omitempty"`

	// Secret is a secret binding's StackSecret ID.
	Secret string `json:"secret,omitempty"`

	// Edge is a derived binding's edge ID.
	Edge string `json:"edge,omitempty"`

	// CallersOf is the API service a callers field belongs to: a derived
	// binding, an ir.ServiceAuth, that the server of an API with a service
	// clause verifies its callers against (CallersField).
	CallersOf string `json:"callersOf,omitempty"`

	// CORSOf is the API service a CORS field belongs to: a derived
	// binding, an ir.CORSPolicy, that lists the origins of the sites that
	// call the API, which its server answers CORS for (CORSField, D55).
	CORSOf string `json:"corsOf,omitempty"`

	// Edges are the edges a callers field's value comes from: the http
	// edges to CallersOf from other servers, sorted. None means no server
	// calls the API, and the field's value has no issuers. A CORS field's
	// are the site edges to CORSOf, sorted.
	Edges []string `json:"edges,omitempty"`

	// ExternalCallers are the callers from outside the stack that a
	// callers field's value lists beside its edges' (#1409), sorted by
	// name.
	ExternalCallers []*ResolvedExternalCaller `json:"externalCallers,omitempty"`

	// IdentityOf is the API service an identity config field belongs to
	// (IdentityConfigField, D50): a literal, the environment's env setting
	// or else the platform's identity config, or a parameter.
	IdentityOf string `json:"identityOf,omitempty"`

	// Parameter is a parameter binding's parameter.
	Parameter string `json:"parameter,omitempty"`

	// Peer is a peer binding's network, peer and port reference.
	Peer *PeerRef `json:"peer,omitempty"`
}

// ResolvedExternalCaller is a caller from outside the stack that a server
// admits (ExternalCaller), as the environment resolves it.
type ResolvedExternalCaller struct {
	// Name is the caller's name in the stack.
	Name string `json:"name"`

	// Issuer and Subject are the credential's, and Audience the audience
	// it carries, a string or a reference.
	Issuer   string `json:"issuer"`
	Subject  string `json:"subject"`
	Audience any    `json:"audience,omitempty"`

	// Serves are the APIs an operation's `from` admits the caller by.
	Serves []string `json:"serves,omitempty"`
}

// UnmarshalJSON decodes a binding and turns the references in its value
// back into Output, Parameter and Concat values.
func (b *Binding) UnmarshalJSON(data []byte) error {
	type plain Binding
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	var err error
	if p.Value, err = DecodeValue(p.Value); err != nil {
		return fmt.Errorf("binding %s: value: %w", p.Field, err)
	}
	for _, c := range p.ExternalCallers {
		if c.Audience, err = DecodeValue(c.Audience); err != nil {
			return fmt.Errorf("binding %s: external caller %s: audience: %w", p.Field, c.Name, err)
		}
	}
	*b = Binding(p)
	return nil
}

// StackSecret is one secret of an environment. It is identified by the
// type that declares the `Secret<T>` field and the field's name, not by the
// server that reads it, so servers that include the same declared field
// share it (section 4.2).
type StackSecret struct {
	// ID is `<Type>.<Field>`.
	ID string `json:"id"`

	// Type declares the field; Field is its name.
	Type  string `json:"type"`
	Field string `json:"field"`

	// Readers are the servers and jobs whose config includes the field,
	// sorted.
	Readers []string `json:"readers"`
}

// SecretID returns the ID of the secret field declares on typeName.
func SecretID(typeName, field string) string {
	return typeName + "." + field
}

// ManualDNS is the DNS platform of an environment whose domain no
// registered DNS platform holds: `stack plan` prints the records to
// create, and nothing writes them (section 6.9).
const ManualDNS = "manual"

// ResolvedDNS is where an environment's domain records go.
type ResolvedDNS struct {
	// Platform is the DNS platform, or ManualDNS.
	Platform string `json:"platform"`

	// Values are the DNS platform's values (a zone).
	Values map[string]any `json:"values,omitempty"`

	// Credentials are the secrets the DNS platform's provider reads when
	// the provisioner writes the records, in the order the platform names
	// them.
	Credentials []*DNSCredential `json:"credentials,omitempty"`

	// Records are the records exposure needs, in the neutral shape the
	// DNS platform lowers, sorted by deployable and then as produced.
	Records []*DNSRecord `json:"records,omitempty"`
}

// PlatformCredential is a secret a DNS or network platform's provider reads
// when the provisioner runs, such as an API token or OAuth client credential.
type PlatformCredential = DNSCredential

// DNSCredential is a secret a DNS or network platform's provider reads when the
// provisioner runs, such as an API token scoped to the zone (section 6.9).
// The target's bootstrap asks the engineer for it (or creates it automatically)
// and stores it in the target's secret store under Secret, readable by the
// accounts that plan and deploy. A run reads it there and hands its value to
// the provisioner in the environment variable Env (and, when Config is set, as
// an encrypted provisioner config key for multi-instance providers), so the
// value never reaches the resource graph or a file.
type DNSCredential struct {
	// Secret is the secret's name in the target's secret store.
	Secret string `json:"secret"`

	// Env is the environment variable the provider reads it from.
	Env string `json:"env"`

	// Config is an optional secret provisioner config key bound to this
	// credential's value (referenced via ir.Config in an explicit provider
	// resource so multiple instances of one provider can coexist cleanly).
	Config string `json:"config,omitempty"`

	// Description says what the engineer enters, for bootstrap's prompt.
	Description string `json:"description"`
}

// DNSRecord is one record in a neutral shape (section 6.9).
type DNSRecord struct {
	// Name is the record's name, which may reference a parameter.
	Name any `json:"name"`

	// Type is the record type: A, AAAA, CNAME, TXT.
	Type string `json:"type"`

	// Value is the record's value, which may reference an output.
	Value any `json:"value"`

	// Deployable is the exposed server the record is for. Resolution
	// sets it.
	Deployable string `json:"deployable,omitempty"`
}

// UnmarshalJSON decodes a record and turns the references in its name and
// value back into Output, Parameter and Concat values.
func (r *DNSRecord) UnmarshalJSON(data []byte) error {
	type plain DNSRecord
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	var err error
	if p.Name, err = DecodeValue(p.Name); err != nil {
		return fmt.Errorf("dns record: name: %w", err)
	}
	if p.Value, err = DecodeValue(p.Value); err != nil {
		return fmt.Errorf("dns record: value: %w", err)
	}
	*r = DNSRecord(p)
	return nil
}

// DeployStepKind is one step of the deploy order (section 5.3).
type DeployStepKind string

const (
	// StepInfrastructure applies the infrastructure resources.
	StepInfrastructure DeployStepKind = "infrastructure"

	// StepMigrate runs one migration phase on the databases.
	StepMigrate DeployStepKind = "migrate"

	// StepRollout applies one wave of servers and jobs: the callees of
	// each roll out in an earlier wave.
	StepRollout DeployStepKind = "rollout"

	// StepJobs runs, once each, the jobs that run on every deploy, after
	// the last rollout wave, so every server of the new version runs, and
	// before the contract phase, so a job may still read what the contract
	// drops (D52, amended). It holds no resources: the deploy runs each
	// job through its target's job runner, and stack dev runs it itself.
	StepJobs DeployStepKind = "jobs"

	// StepExposure applies the exposure resources.
	StepExposure DeployStepKind = "exposure"
)

// MigrationPhase is the half of a migration a migrate step runs.
type MigrationPhase string

const (
	// MigrationExpand runs before the rollout; the running servers
	// survive it.
	MigrationExpand MigrationPhase = "expand"

	// MigrationContract runs after the rollout, once no server of the
	// previous version runs.
	MigrationContract MigrationPhase = "contract"
)

// DeployStep is one step of the deploy order. The provisioner applies a
// step's resources; a migrate step names the databases whose migration
// phase runs there and holds no resources, and a jobs step the jobs that
// run there.
type DeployStep struct {
	// Step is the step's kind.
	Step DeployStepKind `json:"step"`

	// Migration is a migrate step's phase.
	Migration MigrationPhase `json:"migration,omitempty"`

	// Wave numbers a rollout step's wave from 1.
	Wave int `json:"wave,omitempty"`

	// Deployables are the databases a migrate step migrates, the servers
	// and jobs a rollout wave rolls out, or the jobs a jobs step runs,
	// sorted.
	Deployables []string `json:"deployables,omitempty"`

	// Resources are the IDs of the resources the step applies, sorted.
	Resources []string `json:"resources,omitempty"`
}

// ResolvedProvider is the runtime provider one provider slot of a
// deployable's config names in an environment (D159).
type ResolvedProvider struct {
	// Slot is the config field that names the provider.
	Slot string `json:"slot"`
	// Interface is the runtime interface the slot takes.
	Interface string `json:"interface"`
	// Provider is the provider's name, the slot's value.
	Provider string `json:"provider"`
	// Package is the provider's package.
	Package string `json:"package"`
	// Service is the API whose config declares the slot.
	Service string `json:"service"`
}
