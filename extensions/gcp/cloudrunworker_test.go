package gcp_test

import (
	"encoding/base64"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"

	"github.com/parable-work/superschematic/extensions/gcp"
)

// fulfilOrders is shop-orders' worker's deployable (D53).
const fulfilOrders = stacktest.FulfilOrdersWorker

// workerSettings returns the settings element of shop-orders' worker in
// env of s, adding one when env has none.
func workerSettings(s *ir.Stack, env string) *ir.DeployableSettings {
	e := s.Environment(env)
	for _, set := range e.Settings {
		if set.Of.Worker == "FulfilOrders" {
			return set
		}
	}
	set := &ir.DeployableSettings{Of: stacktest.WorkerOf(stacktest.ShopOrders, "FulfilOrders")}
	e.Settings = append(e.Settings, set)
	return set
}

// TestWorkerPlatform checks the Cloud Run worker pool a worker lowers to
// (D53): manual scaling to the worker's instances, its concurrency in
// WORKER_CONCURRENCY, no port and no probe, the worker's own account and
// its API's Cloud SQL volume and egress; and the connectors from the
// worker platform, which name the worker's account and give it a
// database user the migration job grants privileges to.
func TestWorkerPlatform(t *testing.T) {
	env := resolve(t, assemble(t), shop(), stacktest.AcmeShop(), "Staging")
	d := env.Deployable(fulfilOrders)
	if d == nil || d.Kind != ir.DeployableWorker || d.Platform != gcp.CloudRunWorker {
		t.Fatalf("the worker is %+v", d)
	}
	if d.Worker.Instances != 1 || d.Worker.Concurrency != 4 || d.Worker.Queue != "OrderPlaced" {
		t.Errorf("the worker runs %+v", d.Worker)
	}
	if got := strings.Join(ownedBy(env, fulfilOrders), ", "); got != "network, network.nat, network.router, network.subnet, secret.PaymentsSecrets.STRIPE_KEY, "+
		fulfilOrders+".account, "+fulfilOrders+".reads.PaymentsSecrets.STRIPE_KEY, "+fulfilOrders+".worker-pool" {
		t.Errorf("the worker lowers to %s", got)
	}
	for _, e := range env.Edges {
		if e.From == fulfilOrders {
			want := gcp.WorkerHTTPConnector
			if e.Kind == ir.EdgeSQL {
				want = gcp.WorkerSQLConnector
			}
			if e.Connector != want {
				t.Errorf("edge %s is connected by %s, want %s", e.ID, e.Connector, want)
			}
		}
	}

	pool := node(t, env, fulfilOrders+".worker-pool")
	if pool.Type != gcp.TypeWorkerPool || pool.Properties["name"] != fulfilOrders || pool.Properties["deletionProtection"] != false {
		t.Errorf("the worker pool node: %s %v", pool.Type, pool.Properties)
	}
	wantJSON(t, "the pool's scaling", pool.Properties["scaling"], `{"manualInstanceCount":1,"scalingMode":"MANUAL"}`)
	template := pool.Properties["template"].(map[string]any)
	wantJSON(t, "the pool's template", map[string]any{"serviceAccount": template["serviceAccount"], "volumes": template["volumes"], "egress": template["vpcAccess"].(map[string]any)["egress"]},
		`{"egress":"ALL_TRAFFIC","serviceAccount":{"$output":{"resource":"shop-orders-fulfil-orders.account","name":"email"}},`+
			`"volumes":[{"cloudSqlInstance":{"instances":[{"$output":{"resource":"shop-db.instance","name":"connectionName"}}]},"name":"cloudsql"}]}`)
	container := template["containers"].([]any)[0].(map[string]any)
	if container["image"] != "us-east1-docker.pkg.dev/acme-staging/shop/shop-orders-fulfil-orders" {
		t.Errorf("the worker runs %v, want its repository path, which the deploy pins", container["image"])
	}
	for _, key := range []string{"ports", "startupProbe", "livenessProbe"} {
		if _, ok := container[key]; ok {
			t.Errorf("the worker's container has %s", key)
		}
	}
	envs := container["envs"].([]any)
	wantJSON(t, "the worker's last variable", envs[len(envs)-1], `{"name":"WORKER_CONCURRENCY","value":"4"}`)
	wantJSON(t, "the worker's account", node(t, env, fulfilOrders+".account").Properties,
		`{"accountId":"shop-orders-fulfil-orders","displayName":"Shop Staging worker shop-orders-fulfil-orders","project":"acme-staging"}`)
	wantJSON(t, "the worker's database user", node(t, env, fulfilOrders+".database-user.shop-db").Properties["name"], `"shop-orders-fulfil-orders@acme-staging.iam"`)
}

// TestWorkerSettings: instances and concurrency come from the
// environment's settings, cpu and memory are the platform's, a worker the
// environment turns off keeps its pool at zero instances, and a preview
// member's pool and account take its parameter.
func TestWorkerSettings(t *testing.T) {
	reg := assemble(t)
	s := shop()
	three, eight := 3, 8
	set := workerSettings(s, "Production")
	set.Instances, set.Concurrency = &three, &eight
	set.Values = map[string]any{"cpu": "2", "memory": "1Gi"}
	env := resolve(t, reg, s, stacktest.AcmeShop(), "Production")
	pool := node(t, env, fulfilOrders+".worker-pool").Properties
	wantJSON(t, "Production's scaling", pool["scaling"], `{"manualInstanceCount":3,"scalingMode":"MANUAL"}`)
	container := pool["template"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	wantJSON(t, "Production's limits", container["resources"], `{"limits":{"cpu":"2","memory":"1Gi"}}`)
	envs := container["envs"].([]any)
	wantJSON(t, "Production's concurrency", envs[len(envs)-1], `{"name":"WORKER_CONCURRENCY","value":"8"}`)

	s = shop()
	off := false
	workerSettings(s, "Production").Enabled = &off
	env = resolve(t, reg, s, stacktest.AcmeShop(), "Production")
	wantJSON(t, "an off worker's scaling", node(t, env, fulfilOrders+".worker-pool").Properties["scaling"], `{"manualInstanceCount":0,"scalingMode":"MANUAL"}`)

	env = resolve(t, reg, shop(), stacktest.AcmeShop(), "Preview")
	pool = node(t, env, fulfilOrders+".worker-pool").Properties
	wantJSON(t, "the member's pool", map[string]any{"name": pool["name"], "scaling": pool["scaling"]},
		`{"name":{"$concat":["shop-orders-fulfil-orders-pr",{"$parameter":"pr"}]},"scaling":{"manualInstanceCount":1,"scalingMode":"MANUAL"}}`)

	s = shop()
	workerSettings(s, "Staging").Values = map[string]any{"minInstances": float64(1)}
	if _, err := stack.Resolve(reg, stack.Input{Stack: s, Services: stacktest.AcmeShop(), Environment: "Staging"}); err == nil || !strings.Contains(err.Error(), "minInstances") {
		t.Errorf("a server's setting on a worker: err = %v", err)
	}
}

// TestWorkerRefusals: Cloud Run stops a worker pool's instance ten seconds
// after SIGTERM, so a grace of ten seconds or more is refused. A worker
// whose name is too long for its account id is named short (D97).
func TestWorkerRefusals(t *testing.T) {
	reg := assemble(t)
	withWorker := func(w ir.Worker) []stack.Service {
		services := stacktest.AcmeShop()
		for i := range services {
			if services[i].Name == "shop-orders" {
				services[i].Workers = []ir.Worker{w}
			}
		}
		return services
	}
	refused := func(t *testing.T, services []stack.Service, want string) {
		t.Helper()
		_, err := stack.Resolve(reg, stack.Input{Stack: shop(), Services: services, Environment: "Staging"})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to say %q", err, want)
		}
	}
	fulfil := stacktest.FulfilOrders
	fulfil.Grace = "10s"
	refused(t, withWorker(fulfil), "Cloud Run stops a worker pool's instance 10s after SIGTERM; give its @worker a grace under 10s")
	fulfil.Grace = "9s"
	if _, err := stack.Resolve(reg, stack.Input{Stack: shop(), Services: withWorker(fulfil), Environment: "Staging"}); err != nil {
		t.Errorf("a grace of 9s: %v", err)
	}
	long := stacktest.FulfilOrders
	long.Name = "ReconcileWarehouseStock"
	env, err := stack.Resolve(reg, stack.Input{Stack: shop(), Services: withWorker(long), Environment: "Staging"})
	if err != nil {
		t.Fatalf("a long name: %v", err)
	}
	pool := node(t, env, "shop-orders-reconcile-warehouse-stock.worker-pool").Properties
	account := node(t, env, "shop-orders-reconcile-warehouse-stock.account").Properties
	if name, _ := pool["name"].(string); len(name) > 30 || name != account["accountId"] {
		t.Errorf("the worker pool is %v and its account %v, want one name in 30 characters", pool["name"], account["accountId"])
	}
	wantJSON(t, "the worker pool's labels", pool["labels"], `{"superschematic-deployable":"shop-orders-reconcile-warehouse-stock"}`)

	// A range of instances in a parameterized environment is refused: its
	// scaler's scheduler names the pool literally, and each member would
	// run one a minute (D53, amended).
	s := shop()
	five := 5
	workerSettings(s, "Preview").MaxInstances = &five
	if _, err := stack.Resolve(reg, stack.Input{Stack: s, Services: stacktest.AcmeShop(), Environment: "Preview"}); err == nil ||
		!strings.Contains(err.Error(), "may run from 1 to 5 instances in environment Preview, which has a parameter") {
		t.Errorf("a range in a parameterized environment: err = %v", err)
	}
}

// TestWorkerScaler: a worker whose settings give it a range, maxInstances
// over instances, is scaled by the migration job (D53, amended). Its pool
// starts at instances, ignores its count once it exists, and holds its
// scale document in an annotation; the migrator holds the stack's scaler
// role on the pool alone and may run the migration job with overrides;
// and a Cloud Scheduler job runs the job's scale command every minute as
// the migrator. A maximum equal to the instances is a fixed count, with
// none of it.
func TestWorkerScaler(t *testing.T) {
	reg := assemble(t)
	s := shop()
	two, six := 2, 6
	set := workerSettings(s, "Staging")
	set.Instances, set.MaxInstances = &two, &six
	env := resolve(t, reg, s, stacktest.AcmeShop(), "Staging")
	d := env.Deployable(fulfilOrders)
	if !d.Worker.Scales() || strings.Join(d.Worker.Tables, ",") != "order_placed_queue" {
		t.Errorf("the worker runs %+v", d.Worker)
	}
	if got := strings.Join(ownedBy(env, fulfilOrders), ", "); !strings.Contains(got, "scaler.run, ") || !strings.HasSuffix(got, fulfilOrders+".scale, "+fulfilOrders+".scaler, "+fulfilOrders+".worker-pool") {
		t.Errorf("the worker lowers to %s", got)
	}
	pool := node(t, env, fulfilOrders+".worker-pool")
	wantJSON(t, "the pool's scaling", pool.Properties["scaling"], `{"manualInstanceCount":2,"scalingMode":"MANUAL"}`)
	if strings.Join(pool.IgnoreChanges, ",") != "scaling.manualInstanceCount" {
		t.Errorf("the pool ignores %q", pool.IgnoreChanges)
	}
	wantJSON(t, "the pool's scale document", pool.Properties["annotations"],
		`{"superschematic.dev/scale":{"$concat":["{\"version\":1,\"worker\":\"shop-orders-fulfil-orders\",\"instances\":2,\"maxInstances\":6,\"concurrency\":4,\"cloudSql\":{\"instance\":\"",`+
			`{"$output":{"resource":"shop-db.instance","name":"connectionName"}},"\",\"user\":\"shop-migrator@acme-staging.iam\"},\"database\":\"",`+
			`{"$output":{"resource":"shop-db.database.shop-db","name":"name"}},"\",\"tables\":[\"order_placed_queue\"]}"]}}`)
	wantJSON(t, "the migrator's role on the pool", node(t, env, fulfilOrders+".scaler").Properties,
		`{"location":"us-east1","member":"serviceAccount:shop-migrator@acme-staging.iam.gserviceaccount.com","name":{"$output":{"resource":"shop-orders-fulfil-orders.worker-pool","name":"name"}},`+
			`"project":"acme-staging","role":"projects/acme-staging/roles/shop_worker_pool_scaler"}`)
	wantJSON(t, "the migrator's run of its job", node(t, env, "scaler.run").Properties,
		`{"location":"us-east1","member":"serviceAccount:shop-migrator@acme-staging.iam.gserviceaccount.com","name":"shop-migrate","project":"acme-staging","role":"roles/run.jobsExecutorWithOverrides"}`)
	job := node(t, env, fulfilOrders+".scale")
	if job.Type != gcp.TypeSchedulerJob || job.Phase != ir.PhaseRollout || strings.Join(job.DependsOn, ",") != "scaler.run,"+fulfilOrders+".scaler" {
		t.Errorf("the scaler's job: %s %s %v", job.Type, job.Phase, job.DependsOn)
	}
	target := job.Properties["httpTarget"].(map[string]any)
	body, err := base64.StdEncoding.DecodeString(target["body"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != `{"overrides":{"containerOverrides":[{"args":["scale","--worker-pool","projects/acme-staging/locations/us-east1/workerPools/shop-orders-fulfil-orders"],"name":"migrate"}]}}` {
		t.Errorf("the scaler's call runs %s", body)
	}
	delete(target, "body")
	wantJSON(t, "the scaler's job", job.Properties,
		`{"description":"Scales worker shop-orders-fulfil-orders of Shop Staging from 2 to 6 instances with its queue's depth, every minute",`+
			`"httpTarget":{"headers":{"Content-Type":"application/json"},"httpMethod":"POST","oauthToken":{"serviceAccountEmail":"shop-migrator@acme-staging.iam.gserviceaccount.com"},`+
			`"uri":"https://run.googleapis.com/v2/projects/acme-staging/locations/us-east1/jobs/shop-migrate:run"},`+
			`"name":"shop-orders-fulfil-orders-scale","project":"acme-staging","region":"us-east1","schedule":"* * * * *","timeZone":"Etc/UTC"}`)

	// From zero: a pool that runs none while its queue is empty, which
	// the scaler wakes.
	zero := 0
	set.Instances = &zero
	env = resolve(t, reg, s, stacktest.AcmeShop(), "Staging")
	wantJSON(t, "a pool from zero", node(t, env, fulfilOrders+".worker-pool").Properties["scaling"], `{"manualInstanceCount":0,"scalingMode":"MANUAL"}`)
	node(t, env, fulfilOrders+".scale")

	// A fixed count, and a worker turned off, have no scaler.
	set.Instances, set.MaxInstances = &six, &six
	env = resolve(t, reg, s, stacktest.AcmeShop(), "Staging")
	if pool := node(t, env, fulfilOrders+".worker-pool"); len(pool.IgnoreChanges) > 0 || pool.Properties["annotations"] != nil || env.Resources.Resource(fulfilOrders+".scale") != nil || env.Resources.Resource("scaler.run") != nil {
		t.Errorf("a fixed count has a scaler: %+v", pool)
	}
	off := false
	set.Instances, set.MaxInstances, set.Enabled = &two, &six, &off
	env = resolve(t, reg, s, stacktest.AcmeShop(), "Staging")
	if env.Resources.Resource(fulfilOrders+".scale") != nil || env.Deployable(fulfilOrders).Worker.Scales() {
		t.Error("a worker turned off has a scaler")
	}
}

// TestScaledGolden resolves ScaledShop, the shop whose worker FulfilOrders
// runs from one to five instances in Staging (D53, amended), and checks
// the environment.json it writes.
func TestScaledGolden(t *testing.T) {
	s := shop()
	s.Name = "ScaledShop"
	five := 5
	workerSettings(s, "Staging").MaxInstances = &five
	checkGolden(t, assemble(t), s, stacktest.AcmeShop(), "Staging")
}

// TestDeriverPlatform checks the Cloud Run worker pool a deriver lowers to
// (D74): one instance under manual scaling, none when the environment
// turns it off, its concurrency in WORKER_CONCURRENCY, no port and no
// probe, an account of its own with a database user, and its API's edges
// through the deriver platform's connectors.
func TestDeriverPlatform(t *testing.T) {
	services := stacktest.AcmeShop()
	for i := range services {
		switch services[i].Name {
		case "shop-db":
			services[i].DerivedTables = []string{"Ticket"}
		case stacktest.ShopOrders.Name:
			services[i].Language = registry.APILanguageTypeScript
			services[i].Derivers = []ir.Deriver{{Name: "TriageTickets", Concurrency: 3}}
		}
	}
	const deriver = "shop-orders-triage-tickets"
	env := resolve(t, assemble(t), shop(), services, "Staging")
	d := env.Deployable(deriver)
	if d == nil || d.Kind != ir.DeployableDeriver || d.Platform != gcp.CloudRunDeriver || d.Deriver.Instances != 1 || d.Deriver.Concurrency != 3 {
		t.Fatalf("the deriver is %+v", d)
	}
	for _, e := range env.Edges {
		if e.From == deriver {
			want := gcp.DeriverHTTPConnector
			if e.Kind == ir.EdgeSQL {
				want = gcp.DeriverSQLConnector
			}
			if e.Connector != want {
				t.Errorf("edge %s is connected by %s, want %s", e.ID, e.Connector, want)
			}
		}
	}
	pool := node(t, env, deriver+".worker-pool")
	if pool.Type != gcp.TypeWorkerPool || pool.Properties["name"] != deriver {
		t.Errorf("the worker pool node: %s %v", pool.Type, pool.Properties)
	}
	wantJSON(t, "the pool's scaling", pool.Properties["scaling"], `{"manualInstanceCount":1,"scalingMode":"MANUAL"}`)
	container := pool.Properties["template"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	for _, key := range []string{"ports", "startupProbe", "livenessProbe"} {
		if _, ok := container[key]; ok {
			t.Errorf("the deriver's container has %s", key)
		}
	}
	envs := container["envs"].([]any)
	wantJSON(t, "the deriver's last variable", envs[len(envs)-1], `{"name":"WORKER_CONCURRENCY","value":"3"}`)
	wantJSON(t, "the deriver's database user", node(t, env, deriver+".database-user.shop-db").Properties["name"], `"shop-orders-triage-tickets@acme-staging.iam"`)

	off := false
	s := shop()
	s.Environment("Staging").Settings = append(s.Environment("Staging").Settings, &ir.DeployableSettings{Of: stacktest.DeriverOf(stacktest.ShopOrders, "TriageTickets"), Enabled: &off})
	env = resolve(t, assemble(t), s, services, "Staging")
	wantJSON(t, "the scaling of a deriver turned off", node(t, env, deriver+".worker-pool").Properties["scaling"], `{"manualInstanceCount":0,"scalingMode":"MANUAL"}`)

	// Its models and its cost cap (#651) follow its concurrency.
	for i := range services {
		if services[i].Name == "shop-db" {
			services[i].DerivedModels = map[string][]string{"Ticket": {"standard"}}
		}
	}
	capMicros := int64(5_000_000)
	mapped := shop()
	mapped.Environment("Staging").Settings = append(mapped.Environment("Staging").Settings, &ir.DeployableSettings{Of: stacktest.DeriverOf(stacktest.ShopOrders, "TriageTickets"), Models: map[string]string{"standard": "claude-haiku-4-5"}, DailyCostCapMicros: &capMicros})
	env = resolve(t, assemble(t), mapped, services, "Staging")
	container = node(t, env, deriver+".worker-pool").Properties["template"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	envs = container["envs"].([]any)
	wantJSON(t, "the deriver's last variables", envs[len(envs)-3:], `[{"name":"WORKER_CONCURRENCY","value":"3"},{"name":"DERIVER_DAILY_COST_CAP_MICROS","value":"5000000"},{"name":"DERIVER_MODELS","value":"{\"standard\":\"claude-haiku-4-5\"}"}]`)
}

// TestTableDeriverPlatform: a deriver of tables that implement Derived on a
// Go or a Rust API lowers to the Cloud Run worker pool a TypeScript one
// does (D146): placed on the deriver platform in its API's language, one
// instance, its concurrency in WORKER_CONCURRENCY, and a database user of
// its own.
func TestTableDeriverPlatform(t *testing.T) {
	for _, lang := range []string{registry.APILanguageGo, registry.APILanguageRust} {
		t.Run(lang, func(t *testing.T) {
			services := stacktest.AcmeShop()
			for i := range services {
				switch services[i].Name {
				case "shop-db":
					services[i].DerivedTables = []string{"Ticket"}
				case stacktest.ShopOrders.Name:
					services[i].Language = lang
					services[i].Derivers = []ir.Deriver{{Name: "TriageTickets", Concurrency: 3}}
				}
			}
			const deriver = "shop-orders-triage-tickets"
			env := resolve(t, assemble(t), shop(), services, "Staging")
			d := env.Deployable(deriver)
			if d == nil || d.Kind != ir.DeployableDeriver || d.Platform != gcp.CloudRunDeriver || d.Language != lang || d.Deriver.Instances != 1 {
				t.Fatalf("the deriver is %+v", d)
			}
			pool := node(t, env, deriver+".worker-pool")
			wantJSON(t, "the pool's scaling", pool.Properties["scaling"], `{"manualInstanceCount":1,"scalingMode":"MANUAL"}`)
			envs := pool.Properties["template"].(map[string]any)["containers"].([]any)[0].(map[string]any)["envs"].([]any)
			wantJSON(t, "the deriver's last variable", envs[len(envs)-1], `{"name":"WORKER_CONCURRENCY","value":"3"}`)
			wantJSON(t, "the deriver's database user", node(t, env, deriver+".database-user.shop-db").Properties["name"], `"shop-orders-triage-tickets@acme-staging.iam"`)
		})
	}
}
