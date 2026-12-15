package cloudflare_test

import (
	"reflect"
	"slices"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"

	"github.com/parable-work/superschematic/extensions/cloudflare"
)

// The Hyperdrive and drainer platforms (D92), over ledger-stack, a
// finance-like stack: finances-api, a TypeScript API on Workers with a job
// and two workers, over finances-db, a database that lists postgres alone,
// with a vector column and two keyed queues, on a Postgres outside
// Cloudflare that each reaches through a Hyperdrive config.

// The Hyperdrive configs a person made for finances-db in each environment.
const (
	stagingHyperdrive    = "a76a99bc342644deb02c38d66082262a"
	productionHyperdrive = "0f1e2d3c4b5a69788796a5b4c3d2e1f0"
	reportingHyperdrive  = "11223344556677889900aabbccddeeff"
	embedHyperdrive      = "fedcba98765432100123456789abcdef"
	coreHyperdrive       = "00112233445566778899aabbccddeeff"
)

var (
	financesAPI = ir.ServiceRef{Name: "finances-api", Kind: ir.SchemaKindAPI}
	financesDB  = ir.ServiceRef{Name: "finances-db", Kind: ir.SchemaKindDB}
)

// ledgerServices are the fixture's services: finances-db, Postgres alone,
// with the queues EmbedLineItem, which a trigger feeds and replaces, and
// PlaidSyncRequested, keyed and serialized, and a vector column;
// finances-api, a TypeScript API over it, with a secret in its config, a
// job every six hours and a worker of each queue.
func ledgerServices() []stack.Service {
	return []stack.Service{
		{
			Name: "finances-db", Kind: ir.SchemaKindDB,
			Queues:    []string{"EmbedLineItem", "PlaidSyncRequested"},
			QueueKeys: map[string][]string{"EmbedLineItem": {"line_item_id"}, "PlaidSyncRequested": {"plaid_item_id"}},
			Vectors:   true,
		},
		{
			Name: "finances-api", Kind: ir.SchemaKindAPI, Language: registry.APILanguageTypeScript,
			Dependencies: []ir.ServiceRef{financesDB},
			Operations:   []stack.Operation{{Name: "LineItems.listLineItems"}},
			Config:       &stack.Config{Type: "FinancesConfig", Fields: []stack.ConfigField{{Name: "PLAID_SECRET", Required: true, Secret: true}}},
			Jobs:         []ir.Job{{Name: "SyncAllPlaidItems", Schedule: "0 */6 * * *", Timeout: "10m"}},
			Workers: []ir.Worker{
				{Name: "SyncPlaidItem", Queue: "PlaidSyncRequested", Concurrency: 2},
				{Name: "EmbedLineItems", Queue: "EmbedLineItem", Concurrency: 4},
			},
		},
	}
}

// withMembers makes finances-api an API over the user model in
// finances-db, as the finances app's members sign in (D50, D81).
func withMembers(services []stack.Service) []stack.Service {
	for i := range services {
		if services[i].Name == financesAPI.Name {
			db := financesDB
			services[i].Identity = true
			services[i].AuthDB = &db
		}
	}
	return services
}

// TestWorkersServeTheUserModelOverHyperdrive: finances-api, an API over the
// user model in finances-db, resolves on Workers while finances-db is on
// Hyperdrive, where its identity store runs (D92); its identity config
// field is unbound, so it runs with the runtime's defaults, a Secure
// cookie, which a Worker's HTTPS takes.
func TestWorkersServeTheUserModelOverHyperdrive(t *testing.T) {
	reg := assemble(t)
	for _, name := range []string{"Staging", "Production"} {
		env, errs := resolveOver(t, reg, ledgerStack(), withMembers(ledgerServices()), name)
		if errs != nil {
			t.Fatalf("%s: %v", name, errs)
		}
		server := env.Deployable("finances-api")
		if server == nil || server.Platform != cloudflare.Workers {
			t.Fatalf("%s: finances-api = %+v, want it on Workers", name, server)
		}
		for _, b := range server.Bindings {
			if b.IdentityOf != "" {
				t.Errorf("%s: finances-api binds its identity config %+v, want it unbound", name, b)
			}
		}
	}
}

// worker names a worker of finances-api in a settings element.
func worker(name string) ir.DeployableRef {
	api := financesAPI
	return ir.DeployableRef{Service: &api, Worker: name}
}

// ledgerStack deploys finances-api, exposed at workers.dev, and
// finances-db on the cloudflare target: Staging's finances-db is on the
// Hyperdrive config its settings name, and its embedding worker claims for
// 40 seconds a firing, within the 60 s of CPU time its settings give one;
// Production's config may cache reads, its server's
// compatibility date is one before Node's modules came with no flag, and
// its sync worker handles one item at a time on each of three instances,
// whose firings start two runs of its Workflow beside their own claim loop
// (#670); Preview extends Staging with a parameter.
func ledgerStack() *ir.Stack {
	db := financesDB
	values := map[string]any{"accountId": accountID, "workersSubdomain": "acme", "secretsStoreId": storeID}
	one, three := 1, 3
	return &ir.Stack{
		Name:   "ledger-stack",
		Deploy: []ir.ServiceRef{financesAPI, financesDB},
		Expose: []ir.DeployableRef{stacktest.Of(financesAPI)},
		Environments: []*ir.Environment{
			{
				Name: "Staging", Target: cloudflare.Target, Values: values,
				Settings: []*ir.DeployableSettings{
					{Of: ir.DeployableRef{Service: &db}, Values: map[string]any{"hyperdrive": stagingHyperdrive}},
					{Of: worker("EmbedLineItems"), Values: map[string]any{"drainSeconds": float64(40), "cpuMs": float64(60000)}},
				},
			},
			{
				Name: "Production", Target: cloudflare.Target, Values: values,
				Settings: []*ir.DeployableSettings{
					{Of: ir.DeployableRef{Service: &db}, Values: map[string]any{"hyperdrive": productionHyperdrive, "caching": true}},
					{Of: stacktest.Of(financesAPI), Values: map[string]any{"compatibilityDate": "2026-06-01"}},
					{Of: worker("SyncPlaidItem"), Concurrency: &one, Instances: &three},
				},
			},
			{Name: "Preview", Extends: "Staging", Parameters: []string{"pr"}},
		},
	}
}

// TestHyperdriveGolden resolves the ledger fixture in Staging and
// Production and checks each environment.json against its golden file,
// every node against its pinned type: finances-db is on
// cloudflare.hyperdrive in postgres, with no node of its own; the server,
// the job and each worker are Workers whose versions bind its Hyperdrive
// config; each worker's Worker fires every minute.
func TestHyperdriveGolden(t *testing.T) {
	reg := assemble(t)
	for _, name := range []string{"Staging", "Production"} {
		t.Run(name, func(t *testing.T) {
			env, errs := resolveOver(t, reg, ledgerStack(), ledgerServices(), name)
			if errs != nil {
				t.Fatal(errs)
			}
			checkEnvironmentGolden(t, reg, env)
			for _, d := range env.Deployables {
				want := map[ir.DeployableKind]string{
					ir.DeployableServer:   cloudflare.Workers,
					ir.DeployableDatabase: cloudflare.HyperdrivePlatform,
					ir.DeployableJob:      cloudflare.Cron,
					ir.DeployableWorker:   cloudflare.Drainer,
				}[d.Kind]
				if d.Platform != want {
					t.Errorf("%s %s is on %s, want %s", d.Kind, d.Name, d.Platform, want)
				}
				if d.Kind == ir.DeployableDatabase && d.Dialect != registry.SQLDialectPostgres {
					t.Errorf("database %s is in %s, want postgres", d.Name, d.Dialect)
				}
			}
			for _, res := range env.Resources.Resources {
				if slices.Contains(res.Owners, "finances-db") {
					t.Errorf("finances-db has the node %s; its origin is the person's", res.ID)
				}
			}
		})
	}
}

// versionBindings are the bindings of a version, by name.
func versionBindings(t *testing.T, version *ir.Resource) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	bindings, _ := version.Properties["bindings"].([]any)
	for _, b := range bindings {
		m := b.(map[string]any)
		out[m["name"].(string)] = m
	}
	return out
}

// TestWorkersBindTheirHyperdriveConfig: each sql edge to finances-db goes
// through the Hyperdrive connector of its caller's platform, which derives
// `hyperdrive: {binding, config}`, the binding named after the field and
// the config the database's settings name; each version holds a
// hyperdrive binding of that name and id, and the variables loadDatabase
// reads as plain text. A worker's version also holds WORKER_CONCURRENCY and
// WORKER_DRAIN_SECONDS, its Worker has workers.dev off, and its Cron
// Trigger fires every minute once its deployment is there. A version whose
// compatibility date is before Node's modules came with no flag names
// nodejs_compat beside nodejs_als.
func TestWorkersBindTheirHyperdriveConfig(t *testing.T) {
	reg := assemble(t)
	env, errs := resolveOver(t, reg, ledgerStack(), ledgerServices(), "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	connectors := map[string]string{
		"finances-api":                      cloudflare.HyperdriveConnector,
		"finances-api-sync-all-plaid-items": cloudflare.CronHyperdriveConnector,
		"finances-api-sync-plaid-item":      cloudflare.DrainerHyperdriveConnector,
		"finances-api-embed-line-items":     cloudflare.DrainerHyperdriveConnector,
	}
	for from, connector := range connectors {
		var edge *ir.Edge
		for _, e := range env.Edges {
			if e.ID == ir.EdgeID(ir.EdgeSQL, from, "finances-db") {
				edge = e
			}
		}
		if edge == nil || edge.Connector != connector || edge.Field != "FINANCES_DB_DATABASE" {
			t.Errorf("the sql edge of %s = %+v, want it through %s filling FINANCES_DB_DATABASE", from, edge, connector)
			continue
		}
		bindings := versionBindings(t, node(t, env, from+".version"))
		for name, want := range map[string]map[string]any{
			"FINANCES_DB_DATABASE":                    {"type": "hyperdrive", "name": "FINANCES_DB_DATABASE", "id": stagingHyperdrive},
			"FINANCES_DB_DATABASE_HYPERDRIVE_BINDING": {"type": "plain_text", "name": "FINANCES_DB_DATABASE_HYPERDRIVE_BINDING", "text": "FINANCES_DB_DATABASE"},
			"FINANCES_DB_DATABASE_HYPERDRIVE_CONFIG":  {"type": "plain_text", "name": "FINANCES_DB_DATABASE_HYPERDRIVE_CONFIG", "text": stagingHyperdrive},
		} {
			if !reflect.DeepEqual(bindings[name], want) {
				t.Errorf("%s's binding %s = %v, want %v", from, name, bindings[name], want)
			}
		}
		if flags := node(t, env, from+".version").Properties["compatibilityFlags"]; !reflect.DeepEqual(flags, []any{"nodejs_als", "global_fetch_strictly_public"}) && !reflect.DeepEqual(flags, []string{"nodejs_als", "global_fetch_strictly_public"}) {
			t.Errorf("%s's version names %v, want %v at %s", from, flags, cloudflare.WorkersCompatibilityFlags, cloudflare.CompatibilityDate)
		}
	}
	for worker, want := range map[string][2]string{
		"finances-api-sync-plaid-item":  {"2", "22"},
		"finances-api-embed-line-items": {"4", "40"},
	} {
		bindings := versionBindings(t, node(t, env, worker+".version"))
		if bindings[ir.WorkerConcurrencyVariable]["text"] != want[0] || bindings[ir.WorkerDrainSecondsVariable]["text"] != want[1] {
			t.Errorf("%s's version binds concurrency %v and window %v, want %s and %s", worker, bindings[ir.WorkerConcurrencyVariable], bindings[ir.WorkerDrainSecondsVariable], want[0], want[1])
		}
		if sub := node(t, env, worker+".worker").Properties["subdomain"].(map[string]any); sub["enabled"] != false {
			t.Errorf("%s's Worker turns workers.dev on: %v", worker, sub)
		}
		schedule := node(t, env, worker+".schedule")
		if schedule.Type != cloudflare.TypeWorkersCronTrigger || !reflect.DeepEqual(schedule.Properties["schedules"], []any{map[string]any{"cron": cloudflare.DrainSchedule}}) ||
			!slices.Contains(schedule.DependsOn, worker+".deployment") {
			t.Errorf("%s's Cron Trigger = %+v", worker, schedule)
		}
	}

	production, errs := resolveOver(t, reg, ledgerStack(), ledgerServices(), "Production")
	if errs != nil {
		t.Fatal(errs)
	}
	version := node(t, production, "finances-api.version")
	if got := version.Properties["compatibilityFlags"]; !reflect.DeepEqual(got, []any{"nodejs_als", "global_fetch_strictly_public", "nodejs_compat"}) && !reflect.DeepEqual(got, []string{"nodejs_als", "global_fetch_strictly_public", "nodejs_compat"}) {
		t.Errorf("Production's server, at compatibility date 2026-06-01, names %v, want WorkersCompatibilityFlags and nodejs_compat", got)
	}
	if got := versionBindings(t, version)["FINANCES_DB_DATABASE"]["id"]; got != productionHyperdrive {
		t.Errorf("Production's server binds Hyperdrive config %v, want %s", got, productionHyperdrive)
	}
	if got := versionBindings(t, node(t, production, "finances-api-sync-plaid-item.version"))[ir.WorkerConcurrencyVariable]["text"]; got != "1" {
		t.Errorf("Production's sync worker handles %v at a time, want 1", got)
	}
}

// TestHyperdriveRefusals: a database on Hyperdrive whose settings name no
// config, one in a parameterized environment, whose members would share
// its origin's database, and one that hosts two DB services are refused,
// saying why; a worker on the drainer with more than one instance, with an
// instance range, or whose window and grace outlast a Cron Trigger's run is
// refused; a worker whose queue is on D1 is refused, saying it claims on
// Postgres through Hyperdrive; and a setting Hyperdrive takes no value of is
// refused by the settings' schema.
func TestHyperdriveRefusals(t *testing.T) {
	reg := assemble(t)
	two, many := 2, cloudflare.MaxDrainerInstances+1
	for name, tc := range map[string]struct {
		env      string
		edit     func(*ir.Stack, []stack.Service) []stack.Service
		code     stack.Code
		want     string
		services []stack.Service
	}{
		"no config": {
			env: "Staging",
			edit: func(s *ir.Stack, services []stack.Service) []stack.Service {
				s.Environments[0].Settings[0].Values = map[string]any{}
				return services
			},
			code: stack.CodeLowering,
			want: "database finances-db is on cloudflare.hyperdrive, a Postgres outside Cloudflare that Workers reach through a Hyperdrive config, and environment Staging's settings of it name none: create one for the origin's database, with caching off, in the dashboard (Storage & databases, Hyperdrive) or with `wrangler hyperdrive create ledger-stack-staging-finances-db --connection-string=\"$HYPERDRIVE_ORIGIN_FINANCES_DB\" --caching-disabled`, and set its id in the settings, hyperdrive: \"<id>\"",
		},
		"a parameterized environment": {
			env:  "Preview",
			edit: func(_ *ir.Stack, services []stack.Service) []stack.Service { return services },
			code: stack.CodeUnrealizable,
			want: "database finances-db is on cloudflare.hyperdrive in environment Preview, whose members, one per value of pr, would share its origin's database and each migrate it",
		},
		"two DB services": {
			env: "Staging",
			edit: func(s *ir.Stack, services []stack.Service) []stack.Service {
				s.Deployables = append(s.Deployables, &ir.DeployableDecl{Name: "Ledger", Kind: ir.DeployableDatabase, Hosts: []ir.ServiceRef{financesDB, {Name: "audit-db", Kind: ir.SchemaKindDB}}})
				s.Deploy = append(s.Deploy, ir.ServiceRef{Name: "audit-db", Kind: ir.SchemaKindDB})
				s.Environments[0].Settings[0].Of = ir.DeployableRef{Deployable: "Ledger"}
				return append(services, stack.Service{Name: "audit-db", Kind: ir.SchemaKindDB})
			},
			code: stack.CodeUnrealizable,
			want: "database Ledger hosts audit-db, finances-db, and a Hyperdrive config reaches one database of its origin; give each DB service a database of its own",
		},
		"too many instances": {
			env: "Staging",
			edit: func(s *ir.Stack, services []stack.Service) []stack.Service {
				s.Environments[0].Settings = append(s.Environments[0].Settings, &ir.DeployableSettings{Of: worker("SyncPlaidItem"), Instances: &many})
				return services
			},
			code: stack.CodeUnrealizable,
			want: "worker finances-api-sync-plaid-item runs 26 instances in environment Staging, and on Workers each firing of its Cron Trigger starts a claim loop per instance, 25 at most (MaxDrainerInstances), each holding up to 4 connections to its database; raise its concurrency, 2, which each claim loop handles at a time, and set instances to 25 or fewer",
		},
		"an instance range": {
			env: "Staging",
			edit: func(s *ir.Stack, services []stack.Service) []stack.Service {
				s.Environments[0].Settings = append(s.Environments[0].Settings, &ir.DeployableSettings{Of: worker("SyncPlaidItem"), MaxInstances: &two})
				return services
			},
			code: stack.CodeUnrealizable,
			want: "worker finances-api-sync-plaid-item may run up to 2 instances (maxInstances) in environment Staging, over its 1 (instances), and a drainer scales with no queue's depth: each firing starts its instances' claim loops, which exit once the queue is empty, so instances is already the most it runs (D53, amended); leave maxInstances out and set instances to the most it should run",
		},
		"a window past its CPU time": {
			env: "Staging",
			edit: func(s *ir.Stack, services []stack.Service) []stack.Service {
				s.Environments[0].Settings[1].Values["drainSeconds"] = float64(900)
				return services
			},
			code: stack.CodeUnrealizable,
			want: "worker finances-api-embed-line-items claims for 15m and lets its handlers finish for 8s at each firing, and a firing on Workers may take 60000ms of CPU time (cpuMs), which the two must fit within so the firing ends before Cloudflare stops it; shorten drainSeconds to 52 or raise cpuMs (D151)",
		},
		"an unknown setting": {
			env: "Staging",
			edit: func(s *ir.Stack, services []stack.Service) []stack.Service {
				s.Environments[0].Settings[0].Values["origin"] = "postgres://db.example.com/finances"
				return services
			},
			code: stack.CodeInvalidSettings,
			want: "settings of finances-db on platform cloudflare.hyperdrive",
		},
		"invalid hyperdriveByAPI id": {
			env: "Staging",
			edit: func(s *ir.Stack, services []stack.Service) []stack.Service {
				s.Environments[0].Settings[0].Values["hyperdriveByAPI"] = map[string]any{"finances-api": "not-32-hex"}
				return services
			},
			code: stack.CodeInvalidSettings,
			want: "settings of finances-db on platform cloudflare.hyperdrive",
		},
		"empty hyperdriveByAPI key": {
			env: "Staging",
			edit: func(s *ir.Stack, services []stack.Service) []stack.Service {
				s.Environments[0].Settings[0].Values["hyperdriveByAPI"] = map[string]any{"": reportingHyperdrive}
				return services
			},
			code: stack.CodeInvalidSettings,
			want: "settings of finances-db on platform cloudflare.hyperdrive",
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := ledgerStack()
			services := tc.edit(s, ledgerServices())
			_, errs := resolveOver(t, reg, s, services, tc.env)
			refusedWith(t, errs, tc.code, tc.want)
		})
	}
}

// TestWorkersDrainAQueueOnD1 (#702): a worker on Workers over a database
// that lists sqlite first, placed on D1, claims there: each drainer's sql
// edge goes through cloudflare.drainer-d1 to the d1 binding its drain.ts
// claims over, and each keeps its Cron Trigger and its Workflow.
func TestWorkersDrainAQueueOnD1(t *testing.T) {
	reg := assemble(t)
	s := ledgerStack()
	services := ledgerServices()
	services[0].Dialects = []string{registry.SQLDialectSQLite, registry.SQLDialectPostgres}
	services[0].Vectors = false
	s.Environments[0].Settings = s.Environments[0].Settings[1:]
	env, errs := resolveOver(t, reg, s, services, "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	for _, from := range []string{"finances-api-sync-plaid-item", "finances-api-embed-line-items"} {
		var edge *ir.Edge
		for _, e := range env.Edges {
			if e.ID == ir.EdgeID(ir.EdgeSQL, from, "finances-db") {
				edge = e
			}
		}
		if edge == nil || edge.Connector != cloudflare.DrainerD1Connector || edge.Field != "FINANCES_DB_DATABASE" {
			t.Errorf("the sql edge of %s = %+v, want it through %s filling FINANCES_DB_DATABASE", from, edge, cloudflare.DrainerD1Connector)
			continue
		}
		bindings := versionBindings(t, node(t, env, from+".version"))
		if b := bindings["FINANCES_DB_DATABASE"]; b == nil || b["type"] != "d1" {
			t.Errorf("%s binds FINANCES_DB_DATABASE as %v, want a d1 binding", from, b)
		}
		node(t, env, from+".schedule")
		node(t, env, from+".workflow")
	}
}

// TestWorkersServeTheUserModelOverD1 (D92, #670): a server on Workers over an
// authDb placed on D1 resolves cleanly, leaves its identity config unbound,
// binds the D1 database, keeps WorkersCompatibilityFlags alone at
// CompatibilityDate, and adds nodejs_compat when compatibilityDate predates
// NodeModulesDate (while a non-identity D1 Worker does not).
func TestWorkersServeTheUserModelOverD1(t *testing.T) {
	reg := assemble(t)
	d1Stack := func(compatDate string) (*ir.Stack, []stack.Service) {
		s := ledgerStack()
		services := withMembers(ledgerServices())
		services[0].Dialects = []string{registry.SQLDialectSQLite, registry.SQLDialectPostgres}
		services[0].Vectors = false
		s.Environments[0].Settings = s.Environments[0].Settings[1:]
		if compatDate != "" {
			s.Environments[0].Settings = append(s.Environments[0].Settings, &ir.DeployableSettings{
				Of:     stacktest.Of(financesAPI),
				Values: map[string]any{"compatibilityDate": compatDate},
			})
		}
		return s, services
	}

	s, services := d1Stack("")
	env, errs := resolveOver(t, reg, s, services, "Staging")
	if errs != nil {
		t.Fatalf("D1 identity at default date: %v", errs)
	}
	server := env.Deployable("finances-api")
	db := env.Deployable("finances-db")
	if server == nil || server.Platform != cloudflare.Workers || db == nil || db.Platform != cloudflare.D1Platform {
		t.Fatalf("finances-api = %+v, finances-db = %+v, want Workers over D1", server, db)
	}
	for _, b := range server.Bindings {
		if b.IdentityOf != "" {
			t.Errorf("finances-api binds its identity config %+v, want it unbound", b)
		}
	}
	version := node(t, env, "finances-api.version")
	if b := versionBindings(t, version)["FINANCES_DB_DATABASE"]; b == nil || b["type"] != "d1" {
		t.Errorf("finances-api binds FINANCES_DB_DATABASE as %v, want a d1 binding", b)
	}
	if flags := version.Properties["compatibilityFlags"]; !reflect.DeepEqual(flags, []any{"nodejs_als", "global_fetch_strictly_public"}) && !reflect.DeepEqual(flags, []string{"nodejs_als", "global_fetch_strictly_public"}) {
		t.Errorf("D1 identity at %s names %v, want %v", cloudflare.CompatibilityDate, flags, cloudflare.WorkersCompatibilityFlags)
	}

	// Earlier than NodeModulesDate, the identity runtime needs nodejs_compat.
	sOld, servicesOld := d1Stack("2026-06-01")
	envOld, errs := resolveOver(t, reg, sOld, servicesOld, "Staging")
	if errs != nil {
		t.Fatalf("D1 identity at 2026-06-01: %v", errs)
	}
	if flags := node(t, envOld, "finances-api.version").Properties["compatibilityFlags"]; !reflect.DeepEqual(flags, []any{"nodejs_als", "global_fetch_strictly_public", "nodejs_compat"}) && !reflect.DeepEqual(flags, []string{"nodejs_als", "global_fetch_strictly_public", "nodejs_compat"}) {
		t.Errorf("D1 identity at 2026-06-01 names %v, want WorkersCompatibilityFlags and nodejs_compat", flags)
	}

	// Without identity, a D1 Worker at 2026-06-01 does not add nodejs_compat.
	sPlain, _ := d1Stack("2026-06-01")
	plainServices := ledgerServices()
	plainServices[0].Dialects = []string{registry.SQLDialectSQLite, registry.SQLDialectPostgres}
	plainServices[0].Vectors = false
	envPlain, errs := resolveOver(t, reg, sPlain, plainServices, "Staging")
	if errs != nil {
		t.Fatalf("plain D1 at 2026-06-01: %v", errs)
	}
	if flags := node(t, envPlain, "finances-api.version").Properties["compatibilityFlags"]; !reflect.DeepEqual(flags, []any{"nodejs_als", "global_fetch_strictly_public"}) && !reflect.DeepEqual(flags, []string{"nodejs_als", "global_fetch_strictly_public"}) {
		t.Errorf("plain D1 Worker at 2026-06-01 names %v, want %v", flags, cloudflare.WorkersCompatibilityFlags)
	}
}

// TestHyperdrivePerAPIConfigs (D92, #670): hyperdriveByAPI lets each API or
// deployable bind its own least-privilege Hyperdrive config, falling back to
// hyperdrive, letting jobs and workers inherit their API's config or override
// by deployable name, and refusing conflicting configs on a multi-API server
// unless the server itself is mapped.
func TestHyperdrivePerAPIConfigs(t *testing.T) {
	reg := assemble(t)
	reportingAPI := ir.ServiceRef{Name: "reporting-api", Kind: ir.SchemaKindAPI}
	twoAPIServices := func() []stack.Service {
		return append(ledgerServices(), stack.Service{
			Name:         reportingAPI.Name,
			Kind:         ir.SchemaKindAPI,
			Language:     registry.APILanguageTypeScript,
			Dependencies: []ir.ServiceRef{financesDB},
			Operations:   []stack.Operation{{Name: "Reports.summary"}},
		})
	}
	twoAPIStack := func(dbSettings map[string]any, multiServer bool) *ir.Stack {
		s := ledgerStack()
		s.Deploy = append(s.Deploy, reportingAPI)
		s.Environments[0].Settings[0].Values = dbSettings
		if multiServer {
			s.Deployables = []*ir.DeployableDecl{{
				Name:   "Core",
				Kind:   ir.DeployableServer,
				Serves: []ir.ServiceRef{financesAPI, reportingAPI},
			}}
			s.Expose = []ir.DeployableRef{{Deployable: "Core"}}
		}
		return s
	}

	// Default fallback + per-API override + per-worker deployable override.
	env, errs := resolveOver(t, reg, twoAPIStack(map[string]any{
		"hyperdrive": stagingHyperdrive,
		"hyperdriveByAPI": map[string]any{
			"reporting-api":                 reportingHyperdrive,
			"finances-api-embed-line-items": embedHyperdrive,
		},
	}, false), twoAPIServices(), "Staging")
	if errs != nil {
		t.Fatalf("per-API configs with default fallback: %v", errs)
	}
	for deployable, wantID := range map[string]string{
		"finances-api":                      stagingHyperdrive,
		"finances-api-sync-all-plaid-items": stagingHyperdrive,
		"finances-api-sync-plaid-item":      stagingHyperdrive,
		"finances-api-embed-line-items":     embedHyperdrive,
		"reporting-api":                     reportingHyperdrive,
	} {
		bindings := versionBindings(t, node(t, env, deployable+".version"))
		if got := bindings["FINANCES_DB_DATABASE"]["id"]; got != wantID {
			t.Errorf("%s bound hyperdrive id %v, want %s", deployable, got, wantID)
		}
		if got := bindings["FINANCES_DB_DATABASE_HYPERDRIVE_CONFIG"]["text"]; got != wantID {
			t.Errorf("%s bound FINANCES_DB_DATABASE_HYPERDRIVE_CONFIG %v, want %s", deployable, got, wantID)
		}
	}

	// No default hyperdrive: jobs and workers inherit their API's config from hyperdriveByAPI.
	envNoDefault, errs := resolveOver(t, reg, twoAPIStack(map[string]any{
		"hyperdriveByAPI": map[string]any{
			"finances-api":  stagingHyperdrive,
			"reporting-api": reportingHyperdrive,
		},
	}, false), twoAPIServices(), "Staging")
	if errs != nil {
		t.Fatalf("hyperdriveByAPI without default: %v", errs)
	}
	for deployable, wantID := range map[string]string{
		"finances-api":                      stagingHyperdrive,
		"finances-api-sync-all-plaid-items": stagingHyperdrive,
		"finances-api-sync-plaid-item":      stagingHyperdrive,
		"finances-api-embed-line-items":     stagingHyperdrive,
		"reporting-api":                     reportingHyperdrive,
	} {
		if got := versionBindings(t, node(t, envNoDefault, deployable+".version"))["FINANCES_DB_DATABASE"]["id"]; got != wantID {
			t.Errorf("no-default %s bound %v, want %s", deployable, got, wantID)
		}
	}

	// Missing caller when hyperdrive default is omitted is refused.
	_, errs = resolveOver(t, reg, twoAPIStack(map[string]any{
		"hyperdriveByAPI": map[string]any{"finances-api": stagingHyperdrive},
	}, false), twoAPIServices(), "Staging")
	refusedWith(t, errs, stack.CodeLowering, "hyperdriveByAPI does not name it and hyperdrive is unset")

	// Multi-API server with conflicting per-API configs is refused unless the server is mapped.
	_, errs = resolveOver(t, reg, twoAPIStack(map[string]any{
		"hyperdrive": stagingHyperdrive,
		"hyperdriveByAPI": map[string]any{
			"reporting-api": reportingHyperdrive,
		},
	}, true), twoAPIServices(), "Staging")
	refusedWith(t, errs, stack.CodeLowering, "conflicting Hyperdrive configs for server Core")

	// Mapping the multi-API server explicitly in hyperdriveByAPI resolves cleanly.
	envCore, errs := resolveOver(t, reg, twoAPIStack(map[string]any{
		"hyperdrive": stagingHyperdrive,
		"hyperdriveByAPI": map[string]any{
			"reporting-api": reportingHyperdrive,
			"Core":          coreHyperdrive,
		},
	}, true), twoAPIServices(), "Staging")
	if errs != nil {
		t.Fatalf("multi-API server override: %v", errs)
	}
	if got := versionBindings(t, node(t, envCore, "Core.version"))["FINANCES_DB_DATABASE"]["id"]; got != coreHyperdrive {
		t.Errorf("Core bound %v, want %s", got, coreHyperdrive)
	}
}
