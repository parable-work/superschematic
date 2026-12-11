package stacktest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
)

// The names GuestExtension registers: a second fake provider, as
// Cloudflare is beside gcp, whose platforms a fake environment places
// deployables on through settings platforms (D63, issue #643).
const (
	GuestName     = "fake-guest"
	GuestTarget   = "fake-guest"
	GuestProvider = "fake-guest"

	// GuestServerPlatform runs TypeScript servers as bundles, as Workers
	// do; GuestDatabasePlatform keeps SQLite databases, as D1 does;
	// GuestSitePlatform serves sites' files, as Workers static assets do;
	// and GuestSQLConnector connects a server to a database with a binding.
	GuestServerPlatform   = "fake-guest.bundle"
	GuestDatabasePlatform = "fake-guest.lite"
	GuestSitePlatform     = "fake-guest.pages"
	GuestSQLConnector     = "fake-guest.bundle-lite"

	// GuestTokenEnv is the variable the guest provider reads its API token
	// from, which each guest platform names as a credential.
	GuestTokenEnv = "FAKE_GUEST_API_TOKEN"

	// PolicyGuestExposed refuses a guest server that is not exposed, and
	// PolicyGuestOwnNodes any deployable or node of another provider that
	// the guest target's view holds, which a view scoped to the provider
	// never does.
	PolicyGuestExposed  = "guest-servers-exposed"
	PolicyGuestOwnNodes = "guest-own-nodes"
)

// GuestTokenSecret is the secret that holds the guest provider's API token
// for env, in the environment's target's secret store.
func GuestTokenSecret(env registry.StackEnvironment) string {
	return env.Stack + "-" + GuestProvider + "-api-token"
}

// GuestExtension is the second fake provider and its target, whose deploy
// seams keep their own call log, Log, and record the guest's API token
// each call saw in Tokens. It registers resource types of its own, so it
// is assembled beside Extension, whose node types its platforms lower to
// and whose provisioner it names, as the cloudflare target names the
// Pulumi provisioner gcp's does.
// Register creates each seam that is nil.
type GuestExtension struct {
	Log        *FakeProvisioner
	Secrets    *FakeSecrets
	Migrations *FakeMigrations
	Bundles    *FakeBundles
	Jobs       *FakeJobs
	Sites      *FakeSites
	Queues     *FakeQueues
	PreDestroy *FakePreDestroy

	mu     sync.Mutex
	tokens []string
}

// Name is the extension's name.
func (*GuestExtension) Name() string { return GuestName }

// Tokens returns, in order, `<call>: <token>` for each call of a seam of
// the guest's target, with the value of GuestTokenEnv in the run it was
// handed, or `<none>`.
func (e *GuestExtension) Tokens() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.tokens)
}

func (e *GuestExtension) saw(call string, run registry.Run) {
	token, ok := run.Env[GuestTokenEnv]
	if !ok {
		token = "<none>"
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.tokens = append(e.tokens, call+": "+token)
}

// Register adds the guest's platforms, its connector and its target.
func (e *GuestExtension) Register(r *registry.Registry) error {
	if e.Log == nil {
		e.Log = &FakeProvisioner{}
	}
	if e.Secrets == nil {
		e.Secrets = &FakeSecrets{}
	}
	if e.Migrations == nil {
		e.Migrations = &FakeMigrations{}
	}
	if e.Bundles == nil {
		e.Bundles = &FakeBundles{}
	}
	if e.Jobs == nil {
		e.Jobs = &FakeJobs{}
	}
	if e.Sites == nil {
		e.Sites = &FakeSites{}
	}
	if e.Queues == nil {
		e.Queues = &FakeQueues{}
	}
	if e.PreDestroy == nil {
		e.PreDestroy = &FakePreDestroy{}
	}
	e.Migrations.log = e.Log
	e.Bundles.log = e.Log
	e.Jobs.log = e.Log
	e.Sites.log = e.Log
	e.Queues.log = e.Log
	e.PreDestroy.log = e.Log
	credentials := func(ctx registry.PlatformContext) []ir.PlatformCredential {
		return []ir.PlatformCredential{{
			Secret:      GuestTokenSecret(ctx.Environment),
			Env:         GuestTokenEnv,
			Description: "An API token of the fake guest provider's account",
		}}
	}
	for _, spec := range []registry.PlatformSpec{
		{
			Name:      GuestServerPlatform,
			Kind:      ir.DeployableServer,
			Languages: []string{registry.APILanguageTypeScript},
			Artifact:  ir.ArtifactBundle,
			NameOf:    serverName,
			AddressOf: func(ctx registry.PlatformContext) any {
				return ir.Output{Resource: ctx.Deployable.Name + ".script", Name: "url"}
			},
			PublicAddressOf: func(ctx registry.PlatformContext) any {
				return publicAddress(ctx, ctx.Deployable.Name+".script")
			},
			Lower: lowerBundle,
		},
		{
			Name:     GuestDatabasePlatform,
			Kind:     ir.DeployableDatabase,
			Dialects: []string{registry.SQLDialectSQLite},
			NameOf: func(ctx registry.PlatformContext) any {
				return ir.Kebab(ctx.Deployable.Name)
			},
			AddressOf: func(ctx registry.PlatformContext) any {
				return ir.Output{Resource: ctx.Deployable.Name + ".instance", Name: "connectionName"}
			},
			Lower: lowerDatabase,
		},
		{
			Name:      GuestSitePlatform,
			Kind:      ir.DeployableSite,
			NameOf:    serverName,
			AddressOf: func(registry.PlatformContext) any { return nil },
			PublicAddressOf: func(ctx registry.PlatformContext) any {
				return publicAddress(ctx, ctx.Deployable.Name+".site")
			},
			Lower: lowerSite,
		},
	} {
		spec.Extension, spec.Provider, spec.Credentials = GuestName, GuestProvider, credentials
		if err := r.RegisterPlatform(spec); err != nil {
			return err
		}
	}
	if err := r.RegisterConnector(registry.ConnectorSpec{
		Name: GuestSQLConnector, Extension: GuestName, Edge: ir.EdgeSQL,
		From: GuestServerPlatform, To: GuestDatabasePlatform, Connect: connectD1,
	}); err != nil {
		return err
	}
	return r.RegisterTarget(registry.TargetSpec{
		Name:      GuestTarget,
		Extension: GuestName,
		Platforms: map[ir.DeployableKind]string{
			ir.DeployableServer:   GuestServerPlatform,
			ir.DeployableDatabase: GuestDatabasePlatform,
			ir.DeployableSite:     GuestSitePlatform,
		},
		Values:      json.RawMessage(`{"type": "object"}`),
		Provisioner: Provisioner,
		Policies: []registry.PolicyRule{
			{Name: PolicyGuestExposed, Check: checkGuestExposed},
			{Name: PolicyGuestOwnNodes, Check: checkGuestOwnNodes},
		},
		// Its own state, as a target that deploys environments of its
		// own keeps; a mixed environment's lives in its target's state.
		State:      &FakeState{},
		Secrets:    e.Secrets,
		Migrations: guestMigrations{e},
		Bundles:    guestBundles{e},
		Jobs:       guestJobs{e},
		Sites:      guestSites{e},
		Queues:     guestQueues{e},
		PreDestroy: guestPreDestroy{e},
	})
}

// checkGuestExposed refuses a server on the guest's platform that is not
// exposed.
func checkGuestExposed(env *ir.ResolvedEnvironment) []string {
	var out []string
	for _, d := range env.Deployables {
		if d.Platform == GuestServerPlatform && !d.Exposed {
			out = append(out, fmt.Sprintf("server %s is not exposed", d.Name))
		}
	}
	return out
}

// checkGuestOwnNodes refuses each deployable of another provider, and each
// node no guest deployable owns, that its view holds.
func checkGuestOwnNodes(env *ir.ResolvedEnvironment) []string {
	guest := func(name string) bool {
		d := env.Deployable(name)
		return d != nil && strings.HasPrefix(d.Platform, GuestName+".")
	}
	var out []string
	for _, d := range env.Deployables {
		if !guest(d.Name) {
			out = append(out, fmt.Sprintf("deployable %s on %s is another provider's", d.Name, d.Platform))
		}
	}
	for _, res := range env.Resources.Resources {
		if !slices.ContainsFunc(res.Owners, guest) {
			out = append(out, fmt.Sprintf("node %s of %s is another provider's", res.ID, strings.Join(res.Owners, ", ")))
		}
	}
	return out
}

// guestMigrations is the guest's migration runner: the fake runner, which
// records each phase in the guest's log, and the token each call saw.
type guestMigrations struct{ e *GuestExtension }

var (
	_ registry.MigrationRunner   = guestMigrations{}
	_ registry.MigrationPreparer = guestMigrations{}
)

func (m guestMigrations) PrepareMigrations(ctx context.Context, run registry.Run, log io.Writer) error {
	m.e.saw("prepare migrations", run)
	return m.e.Migrations.PrepareMigrations(ctx, run, log)
}

func (m guestMigrations) Migrate(ctx context.Context, req registry.MigrationRequest) error {
	m.e.saw(fmt.Sprintf("migrate %s %s", req.Phase, req.Database), req.Run)
	return m.e.Migrations.Migrate(ctx, req)
}

// guestBundles is the guest's bundle store: the fake store, and the token
// each call saw.
type guestBundles struct{ e *GuestExtension }

var (
	_ registry.BundlePublisher = guestBundles{}
	_ registry.ArtifactFetcher = guestBundles{}
)

func (b guestBundles) Publish(ctx context.Context, run registry.Run, deployable, dir, digest string) error {
	b.e.saw("publish bundle "+deployable, run)
	return b.e.Bundles.Publish(ctx, run, deployable, dir, digest)
}

func (b guestBundles) Fetch(ctx context.Context, run registry.Run, deployable, digest, dest string) error {
	b.e.saw("fetch bundle "+deployable, run)
	return b.e.Bundles.Fetch(ctx, run, deployable, digest, dest)
}

// guestJobs is the guest's job runner: the fake runner, and the token each
// call saw.
type guestJobs struct{ e *GuestExtension }

var _ registry.JobRunner = guestJobs{}

func (j guestJobs) RunJob(ctx context.Context, req registry.JobRunRequest) error {
	j.e.saw("run job "+req.Job, req.Run)
	return j.e.Jobs.RunJob(ctx, req)
}

// guestSites is the guest's site publisher: the fake publisher, and the
// token each call saw.
type guestSites struct{ e *GuestExtension }

var (
	_ registry.SitePublisher   = guestSites{}
	_ registry.ArtifactFetcher = guestSites{}
)

func (s guestSites) Publish(ctx context.Context, req registry.SitePublishRequest) error {
	s.e.saw("publish site "+req.Site, req.Run)
	return s.e.Sites.Publish(ctx, req)
}

func (s guestSites) Fetch(ctx context.Context, run registry.Run, site, digest, dest string) error {
	s.e.saw("fetch site "+site, run)
	return s.e.Sites.Fetch(ctx, run, site, digest, dest)
}

// guestQueues is the guest's queue runner: the fake runner, and the token
// each call saw.
type guestQueues struct{ e *GuestExtension }

var _ registry.QueueRunner = guestQueues{}

func (q guestQueues) RunQueue(ctx context.Context, req registry.QueueRequest) ([]byte, error) {
	q.e.saw("queue "+req.Database, req.Run)
	return q.e.Queues.RunQueue(ctx, req)
}

// guestPreDestroy is the guest's destroy preparer: the fake preparer, and
// the token each call saw.
type guestPreDestroy struct{ e *GuestExtension }

var _ registry.DestroyPreparer = guestPreDestroy{}

func (p guestPreDestroy) PrepareDestroy(ctx context.Context, run registry.Run, log io.Writer) error {
	p.e.saw("prepare destroy", run)
	return p.e.PreDestroy.PrepareDestroy(ctx, run, log)
}

// PricingDB is the SQLite DB service of GuestShop's shop-pricing.
var PricingDB = ir.ServiceRef{Name: "pricing-db", Kind: ir.SchemaKindDB}

// GuestShop is MixedShop's shape on the fake target (D63, issue #643):
// Shop with EdgeShop's shop-storefront and shop-pricing placed on the guest
// provider's bundle platform, and shop-pricing's SQLite database,
// pricing-db, on its database platform. Orders and shop-orders' job, on
// the fake target, call shop-pricing, and shop-storefront calls shop-api,
// each through the generic connector; shop-pricing reads PaymentsSecrets'
// STRIPE_KEY, as shop-api and Orders do. It is without shop-orders'
// worker.
func GuestShop() (*ir.Stack, []stack.Service) {
	s := WithEdge(WithoutWorkerSettings(Shop()), GuestServerPlatform)
	s.Name = "GuestShop"
	for _, env := range s.Environments {
		if env.Extends != "" {
			continue
		}
		env.Settings = append(env.Settings, &ir.DeployableSettings{Of: Of(PricingDB), Platform: GuestDatabasePlatform})
	}
	services := WithoutWorkers(EdgeShop())
	for i := range services {
		if services[i].Name == "shop-pricing" {
			services[i].Dependencies = append(services[i].Dependencies, PricingDB)
			services[i].Config = &stack.Config{
				Type:   "PricingConfig",
				Fields: []stack.ConfigField{{Name: "STRIPE_KEY", Required: true, Secret: true, InheritedFrom: "PaymentsSecrets"}},
			}
		}
	}
	services = append(services, stack.Service{
		Name:     PricingDB.Name,
		Kind:     ir.SchemaKindDB,
		Dialects: []string{registry.SQLDialectSQLite},
	})
	return s, services
}

// GuestSiteShop is GuestShop with SiteShop's site shop-web placed on the
// guest provider's site platform (D63, issue #643): the guest target
// publishes its files, and the generic site connector gives it shop-api's
// public address on the fake target.
func GuestSiteShop() (*ir.Stack, []stack.Service) {
	s, services := GuestShop()
	s.Name = "GuestSiteShop"
	s = WithSite(s)
	for _, env := range s.Environments {
		if env.Extends != "" {
			continue
		}
		env.Settings = append(env.Settings, &ir.DeployableSettings{Of: Of(ShopWeb), Platform: GuestSitePlatform})
	}
	for _, svc := range SiteShop() {
		if svc.Name == ShopWeb.Name {
			services = append(services, svc)
		}
	}
	return s, services
}
