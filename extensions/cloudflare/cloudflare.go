// Package cloudflare is the Cloudflare extension of the stack model
// (docs/stack-model.md, sections 6.9 and 18, D64). It registers the DNS
// platform `cloudflare`, which writes an environment's domain records into
// a Cloudflare zone beside whatever target runs its compute, and the target
// `cloudflare`, which runs an environment on one Cloudflare account: its
// state in an R2 bucket, its secrets in the account's Secrets Store, a
// bootstrap that makes both and the CI's account tokens, the generated
// CI's sign-in with those tokens, TypeScript servers as Workers that call
// each other through service bindings, the R2 store of the bundles they
// run, buckets on R2, databases on D1 and on a Postgres outside Cloudflare
// through Hyperdrive, with their migrations from the deploying machine and
// `stack queue` on a Hyperdrive database's origin from there too,
// TypeScript jobs as Workers under Cron Triggers, TypeScript queue workers
// as Workers that drain their queues at each firing of a Cron Trigger, and
// sites as Workers with static assets, whose files it keeps in R2.
//
// It registers through the public registry package alone, as any
// extension does (D10), in a Go module of its own (D1). Its platforms are
// pure functions to resource graph nodes typed by the Pulumi `cloudflare`
// provider, whose schemas the extension pins and registers (package
// schemas), so resolution checks every node offline. The provisioner that
// applies them is `pulumi`, another extension, given ProviderVersion for
// the `cloudflare` package. What it calls on Cloudflare directly, outside
// the provisioner, goes through Cloud, over the REST API and R2's S3 API.
package cloudflare

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"

	"github.com/parable-work/superschematic/extensions/cloudflare/schemas"
)

// The names the extension registers.
const (
	// Name is the extension's name.
	Name = "cloudflare"

	// DNS writes an environment's records into a Cloudflare zone. It is
	// the target's default DNS platform.
	DNS = "cloudflare"

	// Target is the target's name.
	Target = "cloudflare"

	// Provider is the provider each platform of the target runs on (D63).
	Provider = "cloudflare"

	// Provisioner is the provisioner the target names. The pulumi
	// extension registers it.
	Provisioner = "pulumi"

	// PolicyDomainOnCloudflare refuses an environment whose domain is not
	// on the cloudflare DNS platform: Cloudflare writes a custom domain's
	// record and certificate only in a zone of the account (section 18.11).
	PolicyDomainOnCloudflare = "domain-on-cloudflare"

	// PolicyNothingPublic refuses a Worker reached from the internet, at
	// workers.dev, a custom domain or a route, on behalf of a deployable
	// that is not exposed (section 18.14).
	PolicyNothingPublic = "nothing-public-unless-exposed"
)

// Package is the Pulumi package the extension's resource types belong to,
// the key of ProviderVersion in the pulumi provisioner's ProviderVersions.
const Package = "cloudflare"

// ProviderVersion is the pulumi-cloudflare release the resource types are
// pinned at (schemas/pulumi-cloudflare.json). The provisioner installs the
// provider at this version, so what resolution validated is what applies.
const ProviderVersion = "6.25.0"

// Extension is the Cloudflare extension. Its zero value is the one a
// distribution links; tests set its fields.
type Extension struct {
	// Cloud is what the target's bootstrap, state store and secret store
	// call on Cloudflare. Nil uses NewCloud's, over the REST and S3 APIs,
	// with the token in CLOUDFLARE_API_TOKEN; tests pass a fake.
	Cloud Cloud

	// GitHub sets the generated CI's secrets for bootstrap's --github.
	// Nil runs the gh CLI; tests pass a fake.
	GitHub GitHub

	// Getenv reads the shell's environment: TokenEnv and PassphraseEnv.
	// Nil is os.Getenv. A seam handed a run reads the run's Env first
	// (forRun).
	Getenv func(string) string

	// Now is the clock a manifest's history copy is named by; nil is
	// time.Now. Rand is where a passphrase's and a check's random bytes come
	// from; nil is crypto/rand.
	Now  func() time.Time
	Rand io.Reader

	// Exec runs the migration runner, superschematic-migrate, on the
	// deploying machine (migrations.go). Nil runs the command; tests pass
	// a fake.
	Exec func(cmd *exec.Cmd) error
}

// Name is the extension's name.
func (Extension) Name() string { return Name }

// Register adds the Cloudflare DNS platform and the cloudflare target,
// its platforms and connectors, with the pinned schema of every type they
// and bootstrap emit, and the target's deploy seams: the state in R2, the
// Secrets Store, bootstrap, the bundles in R2, the emptying of a member's
// buckets before its destroy, D1's migration runner, the job runner over
// each job's Workflow, and the generated CI's sign-in with an account token
// (D64); and the queue runner on a Hyperdrive database's origin (D96).
func (e Extension) Register(r *registry.Registry) error {
	types, err := schemas.ResourceTypes(ProviderVersion)
	if err != nil {
		return fmt.Errorf("cloudflare: %w", err)
	}
	if err := r.RegisterDNSPlatform(registry.DNSPlatformSpec{
		Name:          DNS,
		Extension:     Name,
		Values:        json.RawMessage(dnsValues),
		Lower:         lowerRecords,
		ResourceTypes: types,
		Credentials:   credentials,
	}); err != nil {
		return err
	}
	platforms := map[ir.DeployableKind]string{}
	for _, spec := range e.platforms() {
		spec.Extension = Name
		spec.Provider = Provider
		if err := r.RegisterPlatform(spec); err != nil {
			return err
		}
		if spec.Name != HyperdrivePlatform && spec.Name != Container && spec.Name != ContainerWorker {
			platforms[spec.Kind] = spec.Name
		}
	}
	for _, spec := range connectors() {
		spec.Extension = Name
		if err := r.RegisterConnector(spec); err != nil {
			return err
		}
	}
	return r.RegisterTarget(registry.TargetSpec{
		Name:          Target,
		Extension:     Name,
		Platforms:     platforms,
		Unplaced:      map[ir.DeployableKind]string{ir.DeployableDeriver: noDerivers},
		Values:        json.RawMessage(targetValues),
		DNS:           DNS,
		Provisioner:   Provisioner,
		ResourceTypes: types,
		// A database whose DB services list postgres first is on a Postgres
		// outside Cloudflare, through Hyperdrive (D92); every other on D1.
		DatabasePlatforms: map[string]string{registry.SQLDialectPostgres: HyperdrivePlatform},
		Policies: []registry.PolicyRule{
			{Name: PolicyDomainOnCloudflare, Check: checkDomainOnCloudflare},
			{Name: PolicyNothingPublic, Check: checkNothingPublic},
			{Name: PolicyBucketsNeverPublic, Check: checkBucketsNeverPublic},
		},
		State:      stateStore{ext: e},
		Secrets:    secretStore{ext: e},
		Bootstrap:  bootstrapper{ext: e},
		Builder:    containerBuilder{ext: e},
		Bundles:    bundleStore{ext: e},
		Sites:      siteStore{ext: e},
		PreDestroy: destroyPreparer{ext: e},
		Migrations: migrationRunner{ext: e},
		Jobs:       jobRunner{ext: e},
		Queues:     migrationRunner{ext: e},
		CI:         ciIdentities{},
	})
}

// noDerivers is why the target places no deriver (D74), which resolution
// says when it refuses one.
const noDerivers = "a deriver fills Derived fields in a loop that lasts as long as its process, through its API's repositories, and a Worker runs only per request or per firing; " +
	"run the stack's derivers in an environment on the gcp target, whose gcp.cloudrunderiver runs them, or under stack dev on the local target"

// platforms are the target's platforms, one per deployable kind it
// places; the target names each for its kind. Each gets the extension
// and the provider when it registers: Workers for servers (workers.go),
// Cloudflare Containers for apps (containers.go), R2 for buckets (r2.go),
// D1 for databases (d1.go), Cron for jobs (cron.go), sites (sites.go)
// (section 18.2), and the drainer for queue workers (drainer.go, D92).
// Hyperdrive places a database whose DB services list postgres first
// (hyperdrive.go, D92), which the target names by its dialect.
func (e Extension) platforms() []registry.PlatformSpec {
	return []registry.PlatformSpec{
		workersPlatform(),
		containerPlatform(),
		containerWorkerPlatform(),
		containerAppPlatform(),
		r2Platform(),
		d1Platform(),
		cronPlatform(),
		sitesPlatform(),
		drainerPlatform(),
		hyperdrivePlatform(),
		memoryStorePlatform(),
	}
}

// connectors are the target's connectors, each between two of its
// platforms; each gets the extension when it registers: a Worker's calls
// to another Worker (calls.go), its edges to a bucket (r2.go) and its sql
// edges to a D1 database (d1.go) or a database on Hyperdrive
// (hyperdrive.go), a job's the same from Cron and a worker's from the
// drainer, whose connectors read nothing of the caller's platform
// (cron.go, drainer.go), a container's calls to Workers, containers, and R2
// (containers.go), and a site's edge to a server on Workers or Containers
// (sites.go).
func connectors() []registry.ConnectorSpec {
	return []registry.ConnectorSpec{
		{Name: WorkersHTTPConnector, Edge: ir.EdgeHTTP, From: Workers, To: Workers, Connect: connectWorkers},
		{Name: WorkersR2Connector, Edge: ir.EdgeBucket, From: Workers, To: R2, Connect: connectR2},
		{Name: D1Connector, Edge: ir.EdgeSQL, From: Workers, To: D1Platform, Connect: connectD1},
		{Name: CronHTTPConnector, Edge: ir.EdgeHTTP, From: Cron, To: Workers, Connect: connectWorkers},
		{Name: CronR2Connector, Edge: ir.EdgeBucket, From: Cron, To: R2, Connect: connectR2},
		{Name: CronD1Connector, Edge: ir.EdgeSQL, From: Cron, To: D1Platform, Connect: connectD1},
		{Name: SiteConnector, Edge: ir.EdgeSite, From: Sites, To: Workers, Connect: connectSite},
		{Name: HyperdriveConnector, Edge: ir.EdgeSQL, From: Workers, To: HyperdrivePlatform, Connect: connectHyperdrive},
		{Name: CronHyperdriveConnector, Edge: ir.EdgeSQL, From: Cron, To: HyperdrivePlatform, Connect: connectHyperdrive},
		{Name: DrainerHyperdriveConnector, Edge: ir.EdgeSQL, From: Drainer, To: HyperdrivePlatform, Connect: connectHyperdrive},
		{Name: DrainerHTTPConnector, Edge: ir.EdgeHTTP, From: Drainer, To: Workers, Connect: connectWorkers},
		{Name: DrainerR2Connector, Edge: ir.EdgeBucket, From: Drainer, To: R2, Connect: connectR2},
		{Name: DrainerD1Connector, Edge: ir.EdgeSQL, From: Drainer, To: D1Platform, Connect: connectD1},
		{Name: WorkersMemoryStoreConnector, Edge: ir.EdgeMemoryStore, From: Workers, To: MemoryStorePlatform, Connect: connectMemoryStore},
		{Name: CronMemoryStoreConnector, Edge: ir.EdgeMemoryStore, From: Cron, To: MemoryStorePlatform, Connect: connectMemoryStore},
		{Name: DrainerMemoryStoreConnector, Edge: ir.EdgeMemoryStore, From: Drainer, To: MemoryStorePlatform, Connect: connectMemoryStore},
		{Name: ContainerHTTPConnector, Edge: ir.EdgeHTTP, From: Container, To: Container, Connect: connectWorkers},
		{Name: ContainerToWorkersConnector, Edge: ir.EdgeHTTP, From: Container, To: Workers, Connect: connectWorkers},
		{Name: WorkersToContainerConnector, Edge: ir.EdgeHTTP, From: Workers, To: Container, Connect: connectWorkers},
		{Name: CronToContainerConnector, Edge: ir.EdgeHTTP, From: Cron, To: Container, Connect: connectWorkers},
		{Name: DrainerToContainerConnector, Edge: ir.EdgeHTTP, From: Drainer, To: Container, Connect: connectWorkers},
		{Name: SiteContainerConnector, Edge: ir.EdgeSite, From: Sites, To: Container, Connect: connectSite},
		{Name: ContainerR2Connector, Edge: ir.EdgeBucket, From: Container, To: R2, Connect: connectR2},
		{Name: ContainerHyperdriveConnector, Edge: ir.EdgeSQL, From: Container, To: HyperdrivePlatform, Connect: connectHyperdrive},
		{Name: ContainerWorkerHTTPConnector, Edge: ir.EdgeHTTP, From: ContainerWorker, To: Container, Connect: connectWorkers},
		{Name: ContainerWorkerToWorkersConnector, Edge: ir.EdgeHTTP, From: ContainerWorker, To: Workers, Connect: connectWorkers},
		{Name: ContainerWorkerR2Connector, Edge: ir.EdgeBucket, From: ContainerWorker, To: R2, Connect: connectR2},
		{Name: ContainerWorkerHyperdriveConnector, Edge: ir.EdgeSQL, From: ContainerWorker, To: HyperdrivePlatform, Connect: connectHyperdrive},
		{Name: ContainerAppHTTPConnector, Edge: ir.EdgeHTTP, From: ContainerApp, To: Container, Connect: connectWorkers},
		{Name: ContainerAppToWorkersConnector, Edge: ir.EdgeHTTP, From: ContainerApp, To: Workers, Connect: connectWorkers},
		{Name: ContainerAppR2Connector, Edge: ir.EdgeBucket, From: ContainerApp, To: R2, Connect: connectR2},
		{Name: ContainerAppHyperdriveConnector, Edge: ir.EdgeSQL, From: ContainerApp, To: HyperdrivePlatform, Connect: connectHyperdrive},
	}
}

// getenv reads the shell's environment.
func (e Extension) getenv(key string) string {
	if e.Getenv != nil {
		return e.Getenv(key)
	}
	return os.Getenv(key)
}

// forRun returns the extension a seam called with run reads its variables
// through: run.Env first, then the shell's environment (registry.Run.Env,
// D63, issue #643). When the cloudflare target serves a guest of an
// environment whose target is another provider's, the core hands its
// provider's credentials, such as CLOUDFLARE_API_TOKEN, in run.Env, since
// the shell signs in to the environment's target. A run of the target's
// own environment carries none, and reads the shell alone.
func (e Extension) forRun(run registry.Run) Extension {
	if len(run.Env) == 0 {
		return e
	}
	shell := e.getenv
	e.Getenv = func(key string) string {
		if value, ok := run.Env[key]; ok {
			return value
		}
		return shell(key)
	}
	return e
}

// now is the extension's clock.
func (e Extension) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// random fills b with random bytes.
func (e Extension) random(b []byte) error {
	src := e.Rand
	if src == nil {
		src = rand.Reader
	}
	_, err := io.ReadFull(src, b)
	return err
}
