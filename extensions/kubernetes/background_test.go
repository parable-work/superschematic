package kubernetes_test

import (
	"encoding/json"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"

	"github.com/parable-work/superschematic/extensions/kubernetes"
)

// testPostgres is a database platform on the kubernetes provider that only
// these tests register, with a sql connector from each of the target's
// platforms: the target places no database yet (section 21.5), and a
// worker's queue and a deriver's tables are its API's database's, so a
// worker or a deriver resolves only beside one. It lowers to nothing, and
// its connection is a literal URL.
type testPostgres struct{}

const (
	testPostgresPlatform = "k8stest.postgres"
	testPostgresURL      = "postgres://orders-db.test:5432/orders_db"
)

func (testPostgres) Name() string { return "k8stest" }

func (testPostgres) Register(r *registry.Registry) error {
	if err := r.RegisterPlatform(registry.PlatformSpec{
		Name: testPostgresPlatform, Extension: "k8stest", Provider: kubernetes.Provider,
		Kind: ir.DeployableDatabase, Dialects: []string{registry.SQLDialectPostgres},
		NameOf:    func(ctx registry.PlatformContext) any { return ctx.Deployable.Name },
		AddressOf: func(registry.PlatformContext) any { return "orders-db.test:5432" },
		Lower:     func(registry.PlatformContext) (registry.Lowered, error) { return registry.Lowered{}, nil },
	}); err != nil {
		return err
	}
	connect := func(registry.ConnectorContext) (registry.Connected, error) {
		return registry.Connected{Value: ir.DatabaseConnection{URL: testPostgresURL}}, nil
	}
	for _, from := range []string{kubernetes.Deployment, kubernetes.App, kubernetes.CronJob, kubernetes.Worker, kubernetes.Deriver} {
		if err := r.RegisterConnector(registry.ConnectorSpec{
			Name: "k8stest." + strings.TrimPrefix(from, "kubernetes.") + "-postgres", Extension: "k8stest",
			Edge: ir.EdgeSQL, From: from, To: testPostgresPlatform, Connect: connect,
		}); err != nil {
			return err
		}
	}
	return nil
}

// The services of the background stack: catalog-api (Go), whose reindex
// only orders-api may call with no end user, and orders-api (TypeScript),
// which calls it, reads a secret and a literal field, connects to
// orders-db, and declares two jobs, a worker of orders-db's OrderPlaced
// queue and a deriver of its Order table. ShipOrders runs every fifteen
// minutes in New York's time, in five minutes at most with one retry;
// Reindex runs on demand.
var ordersDB = ir.ServiceRef{Name: "orders-db", Kind: ir.SchemaKindDB}

const (
	shipOrdersJob   = "orders-api-ship-orders"
	reindexJob      = "orders-api-reindex"
	fulfilWorker    = "orders-api-fulfil-orders"
	triageDeriver   = "orders-api-triage-orders"
	fulfilGrace     = 8
	fulfilReleaseIn = 10
)

func backgroundServices() []stack.Service {
	def := func(v string) *string { return &v }
	return []stack.Service{
		{
			Name: catalogAPI.Name, Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo,
			Operations: []stack.Operation{
				{Name: "CatalogQueries.listProducts"},
				{Name: "CatalogMutations.reindex", ServiceCallers: &ir.ServiceCallers{Mode: ir.ServiceCallersRequire, From: []string{ordersAPI.Name}}},
			},
		},
		{Name: ordersDB.Name, Kind: ir.SchemaKindDB, Queues: []string{"OrderPlaced"}, DerivedTables: []string{"Order"}},
		{
			Name: ordersAPI.Name, Kind: ir.SchemaKindAPI, Language: registry.APILanguageTypeScript,
			Dependencies: []ir.ServiceRef{ordersDB},
			Calls:        []ir.ServiceRef{catalogAPI},
			Config: &stack.Config{
				Type: "OrdersConfig",
				Fields: []stack.ConfigField{
					{Name: "STRIPE_KEY", Required: true, Secret: true, InheritedFrom: "PaymentsSecrets"},
					{Name: "LOG_LEVEL", Required: true, Default: def("info")},
				},
			},
			Operations: []stack.Operation{{Name: "OrderQueries.getOrder", UserClause: true}},
			Jobs: []ir.Job{
				{Name: "ShipOrders", Schedule: "*/15 * * * *", TimeZone: "America/New_York", Timeout: "5m", Retries: 1},
				{Name: "Reindex"},
			},
			Workers:  []ir.Worker{{Name: "FulfilOrders", Queue: "OrderPlaced", Concurrency: 4}},
			Derivers: []ir.Deriver{{Name: "TriageOrders", Concurrency: 3}},
		},
	}
}

// background is the stack: both APIs, orders-api's database on the test
// platform. Staging runs everything as declared; Preview extends it with
// a parameter, so ShipOrders runs on no schedule there; Production runs
// three instances of the worker with a gigabyte each, binds the job's
// ServiceAccount to a Google service account, and caps the deriver's
// daily cost.
func background() *ir.Stack {
	three := 3
	cap := int64(5_000_000)
	onDB := &ir.DeployableSettings{Of: stacktest.Of(ordersDB), Platform: testPostgresPlatform}
	return &ir.Stack{
		Name:   "Background",
		Deploy: []ir.ServiceRef{catalogAPI, ordersAPI},
		Environments: []*ir.Environment{
			{
				Name:   "Staging",
				Target: kubernetes.Target,
				Values: map[string]any{
					"namespace":            "background-staging",
					"imageRepository":      "ghcr.io/acme",
					"serviceAccountIssuer": "https://kubernetes.default.svc.cluster.local",
				},
				Settings: []*ir.DeployableSettings{onDB},
			},
			{
				Name:       "Preview",
				Extends:    "Staging",
				Parameters: []string{"pr"},
			},
			{
				Name:   "Production",
				Target: kubernetes.Target,
				Values: map[string]any{
					"namespace":            "background",
					"imageRepository":      "ghcr.io/acme",
					"serviceAccountIssuer": "https://kubernetes.default.svc.cluster.local",
				},
				Settings: []*ir.DeployableSettings{
					onDB,
					{Of: stacktest.JobOf(ordersAPI, "ShipOrders"), Values: map[string]any{
						"cpu":                       "2",
						"serviceAccountAnnotations": map[string]any{"iam.gke.io/gcp-service-account": "ship@acme-prod.iam.gserviceaccount.com"},
					}},
					{Of: stacktest.WorkerOf(ordersAPI, "FulfilOrders"), Instances: &three, Values: map[string]any{"memory": "1Gi"}},
					{Of: stacktest.DeriverOf(ordersAPI, "TriageOrders"), DailyCostCapMicros: &cap},
				},
			},
		},
	}
}

func assembleBackground(t *testing.T) *registry.Registry {
	t.Helper()
	return assemble(t, testPostgres{})
}

// TestBackgroundGolden resolves the background stack in each environment
// and checks its environment.json against the golden file. Resolution
// validated every node against the pinned schema of its type, CronJob
// included.
func TestBackgroundGolden(t *testing.T) {
	reg := assembleBackground(t)
	s := background()
	for _, env := range s.Environments {
		t.Run(env.Name, func(t *testing.T) {
			checkGolden(t, reg, s, backgroundServices(), env.Name)
		})
	}
}

// same reports whether got and want have one JSON form: a resolved
// graph's numbers are float64s.
func same(t *testing.T, got, want any) bool {
	t.Helper()
	return jsonOf(t, got) == jsonOf(t, want)
}

// path walks a node's properties by keys and indexes.
func path(t *testing.T, v any, keys ...any) any {
	t.Helper()
	for _, key := range keys {
		switch key := key.(type) {
		case string:
			m, ok := v.(map[string]any)
			if !ok {
				t.Fatalf("%v is no object at %q", v, key)
			}
			v = m[key]
		case int:
			l, ok := v.([]any)
			if !ok || key >= len(l) {
				t.Fatalf("%v is no list of more than %d", v, key)
			}
			v = l[key]
		}
	}
	return v
}

// TestJobsAreCronJobs: a scheduled job is a CronJob on its schedule and in
// its time zone, a job with none a suspended CronJob that never fires,
// each run a Job whose retries are its backoffLimit and whose pods never
// restart in place and are bounded by the job's timeout. Its pods run as
// its own ServiceAccount, with its API's config and a projected token for
// the server it calls; it has no Service, and its NetworkPolicy admits no
// peer.
func TestJobsAreCronJobs(t *testing.T) {
	env := resolve(t, assembleBackground(t), background(), backgroundServices(), "Staging")
	if d := env.Deployable(shipOrdersJob); d == nil || d.Platform != kubernetes.CronJob {
		t.Fatalf("%s is %+v, want it on %s", shipOrdersJob, d, kubernetes.CronJob)
	}
	ship := node(t, env, shipOrdersJob+".cronjob").Properties["spec"]
	for key, want := range map[string]any{"schedule": "*/15 * * * *", "timeZone": "America/New_York", "suspend": false, "concurrencyPolicy": "Allow"} {
		if got := path(t, ship, key); !same(t, got, want) {
			t.Errorf("ship-orders' %s = %v, want %v", key, got, want)
		}
	}
	if got := path(t, ship, "jobTemplate", "spec", "backoffLimit"); !same(t, got, 1) {
		t.Errorf("ship-orders' backoffLimit = %v, want its one retry", got)
	}
	pod := path(t, ship, "jobTemplate", "spec", "template", "spec").(map[string]any)
	if pod["restartPolicy"] != "Never" || !same(t, pod["activeDeadlineSeconds"], 300) {
		t.Errorf("ship-orders' pods restart %v within %v seconds, want Never and its five-minute timeout", pod["restartPolicy"], pod["activeDeadlineSeconds"])
	}
	if got := jsonOf(t, pod["serviceAccountName"]); !strings.Contains(got, shipOrdersJob+".account") {
		t.Errorf("ship-orders' pods run as %s, want its own ServiceAccount", got)
	}
	container := jsonOf(t, path(t, pod, "containers", 0))
	for _, want := range []string{
		`"image":"ghcr.io/acme/background/orders-api-ship-orders"`,
		`"name":"job"`,
		`{"name":"LOG_LEVEL","value":"info"}`,
		`{"name":"STRIPE_KEY","valueFrom":{"secretKeyRef":{"key":"value","name":"background-payments-secrets-stripe-key"}}}`,
		`{"name":"ORDERS_DB_DATABASE_URL","value":"` + testPostgresURL + `"}`,
		`"mountPath":"/var/run/secrets/superschematic.dev/calls/catalog-api"`,
	} {
		if !strings.Contains(container, want) {
			t.Errorf("ship-orders' container lacks %s:\n%s", want, container)
		}
	}
	if strings.Contains(container, `"ports"`) || strings.Contains(container, "Probe") || strings.Contains(container, `"PORT"`) {
		t.Errorf("ship-orders' container listens or is probed: %s", container)
	}
	if got := jsonOf(t, path(t, pod, "volumes")); !strings.Contains(got, `"audience":"http://catalog-api.background-staging.svc.cluster.local"`) {
		t.Errorf("ship-orders' volumes %s lack the token for catalog-api", got)
	}
	if got := jsonOf(t, node(t, env, shipOrdersJob+".ingress").Properties["spec"]); got != `{"podSelector":{"matchLabels":{"app.kubernetes.io/name":"orders-api-ship-orders"}},"policyTypes":["Ingress"]}` {
		t.Errorf("ship-orders' policy = %s, want one that admits no peer", got)
	}

	reindex := node(t, env, reindexJob+".cronjob").Properties["spec"]
	if !same(t, path(t, reindex, "suspend"), true) || path(t, reindex, "schedule") != "0 0 31 2 *" {
		t.Errorf("reindex, a job on demand, is %s; want a suspended CronJob that never fires", jsonOf(t, reindex))
	}
	if got := path(t, reindex, "jobTemplate", "spec", "template", "spec", "activeDeadlineSeconds"); !same(t, got, ir.DefaultJobTimeoutSeconds) {
		t.Errorf("reindex's pods are bounded by %v seconds, want the default %d", got, ir.DefaultJobTimeoutSeconds)
	}
	if got := path(t, reindex, "jobTemplate", "spec", "backoffLimit"); !same(t, got, 0) {
		t.Errorf("reindex's backoffLimit = %v, want 0, its retries", got)
	}

	// A parameterized environment's members run no schedule they do not
	// turn on (D52), so its CronJob is suspended there.
	preview := resolve(t, assembleBackground(t), background(), backgroundServices(), "Preview")
	if spec := node(t, preview, shipOrdersJob+".cronjob").Properties["spec"]; !same(t, path(t, spec, "suspend"), true) {
		t.Errorf("ship-orders in Preview is %s; want it suspended", jsonOf(t, spec))
	}
}

// TestWorkersAndDeriversAreDeploymentsWithoutAService: a worker is a
// Deployment of its instances, with its concurrency in WORKER_CONCURRENCY
// and its grace and ten seconds more to stop in, and a deriver one of its
// one instance; neither has a Service, a port or a probe, and each one's
// NetworkPolicy admits no peer.
func TestWorkersAndDeriversAreDeploymentsWithoutAService(t *testing.T) {
	staging := resolve(t, assembleBackground(t), background(), backgroundServices(), "Staging")
	production := resolve(t, assembleBackground(t), background(), backgroundServices(), "Production")
	for _, tc := range []struct {
		env        *ir.ResolvedEnvironment
		deployable string
		platform   string
		replicas   int
		vars       []string
		grace      any
	}{
		{staging, fulfilWorker, kubernetes.Worker, 1, []string{`{"name":"WORKER_CONCURRENCY","value":"4"}`}, float64(fulfilGrace + fulfilReleaseIn)},
		{production, fulfilWorker, kubernetes.Worker, 3, []string{`{"name":"WORKER_CONCURRENCY","value":"4"}`, `"limits":{"memory":"1Gi"}`}, float64(fulfilGrace + fulfilReleaseIn)},
		{staging, triageDeriver, kubernetes.Deriver, 1, []string{`{"name":"WORKER_CONCURRENCY","value":"3"}`}, nil},
		{production, triageDeriver, kubernetes.Deriver, 1, []string{`{"name":"DERIVER_DAILY_COST_CAP_MICROS","value":"5000000"}`}, nil},
	} {
		t.Run(tc.deployable, func(t *testing.T) {
			if d := tc.env.Deployable(tc.deployable); d == nil || d.Platform != tc.platform {
				t.Fatalf("%s is %+v, want it on %s", tc.deployable, d, tc.platform)
			}
			for _, res := range tc.env.Resources.Resources {
				if res.Type == kubernetes.TypeService && strings.HasPrefix(res.ID, tc.deployable+".") {
					t.Errorf("%s has a Service, %s", tc.deployable, res.ID)
				}
			}
			spec := node(t, tc.env, tc.deployable+".deployment").Properties["spec"]
			if got := path(t, spec, "replicas"); !same(t, got, tc.replicas) {
				t.Errorf("%s runs %v replicas, want %d", tc.deployable, got, tc.replicas)
			}
			// Through JSON, as the graph is written, so a number is a float.
			var pod map[string]any
			if err := json.Unmarshal([]byte(jsonOf(t, path(t, spec, "template", "spec"))), &pod); err != nil {
				t.Fatal(err)
			}
			if got := pod["terminationGracePeriodSeconds"]; got != tc.grace {
				t.Errorf("%s's pods stop within %v seconds, want %v", tc.deployable, got, tc.grace)
			}
			container := jsonOf(t, path(t, pod, "containers", 0))
			for _, want := range append(tc.vars, `"name":"`+string(tc.env.Deployable(tc.deployable).Kind)+`"`, `"mountPath":"/var/run/secrets/superschematic.dev/calls/catalog-api"`) {
				if !strings.Contains(container, want) {
					t.Errorf("%s's container lacks %s:\n%s", tc.deployable, want, container)
				}
			}
			if strings.Contains(container, `"ports"`) || strings.Contains(container, "Probe") || strings.Contains(container, `"PORT"`) {
				t.Errorf("%s's container listens or is probed: %s", tc.deployable, container)
			}
			if got := path(t, node(t, tc.env, tc.deployable+".ingress").Properties["spec"], "ingress"); got != nil {
				t.Errorf("%s's policy admits %v, want no peer", tc.deployable, got)
			}
		})
	}
}

// TestBackgroundCallsServers: each job, worker and deriver calls what its
// API calls through its platform's http connector, with a NetworkPolicy
// that admits its pods to the callee's and a projected token; the
// callee's callers field admits each by its ServiceAccount.
func TestBackgroundCallsServers(t *testing.T) {
	env := resolve(t, assembleBackground(t), background(), backgroundServices(), "Staging")
	connectors := map[string]string{
		ordersAPI.Name: kubernetes.HTTPConnector,
		shipOrdersJob:  kubernetes.JobHTTPConnector,
		reindexJob:     kubernetes.JobHTTPConnector,
		fulfilWorker:   kubernetes.WorkerHTTPConnector,
		triageDeriver:  kubernetes.DeriverHTTPConnector,
	}
	for _, e := range env.Edges {
		if e.Kind != ir.EdgeHTTP {
			continue
		}
		want, ok := connectors[e.From]
		if !ok || e.To != catalogAPI.Name {
			t.Errorf("unexpected http edge %s from %s to %s", e.ID, e.From, e.To)
			continue
		}
		if e.Connector != want {
			t.Errorf("edge %s is connected by %s, want %s", e.ID, e.Connector, want)
		}
		delete(connectors, e.From)
		policy := jsonOf(t, node(t, env, e.From+".calls."+catalogAPI.Name).Properties["spec"])
		if want := `"from":[{"podSelector":{"matchLabels":{"app.kubernetes.io/name":"` + e.From + `"}}}]`; !strings.Contains(policy, want) {
			t.Errorf("the policy of %s's call admits %s, want its pods", e.From, policy)
		}
	}
	if len(connectors) > 0 {
		t.Errorf("no http edge from %v", connectors)
	}
	callers := jsonOf(t, binding(t, env, catalogAPI.Name, "CATALOG_API_CALLERS").Value)
	for _, from := range []string{ordersAPI.Name, shipOrdersJob, reindexJob, fulfilWorker, triageDeriver} {
		if want := `"subject":"system:serviceaccount:background-staging:` + from + `"`; !strings.Contains(callers, want) {
			t.Errorf("catalog-api's callers field lacks %s: %s", from, callers)
		}
	}
}

// TestCallsToAnotherStackCarryNoCredential: the target gives a pod no
// identity another stack could admit by name, so an audience on a `uses`
// entry is refused for each kind of workload that calls its API, and an
// entry with none resolves.
func TestCallsToAnotherStackCarryNoCredential(t *testing.T) {
	services := backgroundServices()
	services[2].Apps = []ir.App{{Name: "Backoffice"}}
	uses := func(audience string) stack.Input {
		s := background()
		s.Deploy = []ir.ServiceRef{ordersAPI}
		s.Environments[0].Uses = map[string]*ir.StackUse{"catalog": {
			URL: "https://catalog.acme.example", Audience: audience, Services: []ir.ServiceRef{catalogAPI},
		}}
		return stack.Input{Stack: s, Services: services, Environment: "Staging"}
	}
	_, err := stack.Resolve(assembleBackground(t), uses("catalog-prod"))
	if err == nil {
		t.Fatal("the audience resolves, want it refused")
	}
	for caller, platform := range map[string]string{
		"server orders-api":         kubernetes.Deployment,
		"job " + shipOrdersJob:      kubernetes.CronJob,
		"worker " + fulfilWorker:    kubernetes.Worker,
		"deriver " + triageDeriver:  kubernetes.Deriver,
		"app orders-api-backoffice": kubernetes.App,
	} {
		if want := "for the calls " + caller + " makes to catalog-api, but platform " + platform + " makes no service credential"; !strings.Contains(err.Error(), want) {
			t.Errorf("Resolve = %v\nwant an error containing %q", err, want)
		}
	}
	env, err := stack.Resolve(assembleBackground(t), uses(""))
	if err != nil {
		t.Fatalf("Resolve with no audience: %v", err)
	}
	if got, want := jsonOf(t, binding(t, env, ordersAPI.Name, "CATALOG_API_SERVICE").Value), `{"url":"https://catalog.acme.example"}`; got != want {
		t.Errorf("CATALOG_API_SERVICE = %s, want %s", got, want)
	}
}

// TestBackgroundRefusals: what the background platforms do not realize
// yet is refused with its reason.
func TestBackgroundRefusals(t *testing.T) {
	reg := assembleBackground(t)
	worker := func(edit func(*ir.DeployableSettings)) func(*ir.Stack, []stack.Service) {
		return func(s *ir.Stack, _ []stack.Service) {
			setting := &ir.DeployableSettings{Of: stacktest.WorkerOf(ordersAPI, "FulfilOrders")}
			edit(setting)
			s.Environments[0].Settings = append(s.Environments[0].Settings, setting)
		}
	}
	two, four := 2, 4
	for _, tc := range []struct {
		name string
		edit func(*ir.Stack, []stack.Service)
		want string
	}{
		{"a drain worker", worker(func(s *ir.DeployableSettings) { s.Mode = ir.WorkerModeDrain }), "runs in drain mode"},
		{"a scaled worker", worker(func(s *ir.DeployableSettings) { s.Instances, s.MaxInstances = &two, &four }), "may run from 2 to 4 instances"},
		{"a long job name", func(_ *ir.Stack, services []stack.Service) {
			services[2].Jobs[1].Name = "ReindexEveryProductOfTheCatalogAtOnce"
		}, "a CronJob's name is at most 52"},
		{"a database on the target", func(s *ir.Stack, _ []stack.Service) {
			s.Environments[0].Settings = nil
		}, "places servers, apps, jobs, workers and derivers only so far"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, services := background(), backgroundServices()
			tc.edit(s, services)
			_, err := stack.Resolve(reg, stack.Input{Stack: s, Services: services, Environment: "Staging"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Resolve = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}
