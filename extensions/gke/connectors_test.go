package gke_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/gcp"
	"github.com/parable-work/superschematic/extensions/gke"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"
)

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestCallsToAnotherStack resolves a stack whose every kind of workload
// calls another stack's API for an audience (#1409). Each sends a Google ID
// token, the source the runtimes read from the pod's environment, as the
// Google service account its Kubernetes one is bound to through Workload
// Identity: one the stack creates, or one it adopts.
func TestCallsToAnotherStack(t *testing.T) {
	const (
		audience   = "//run.googleapis.com/projects/acme-shop/locations/us-east1/services/shop-stock"
		address    = `{"$output":{"resource":"external.shop.shop-stock","name":"address"}}`
		credential = `{"credential":{"audience":"` + audience + `","headers":["Service-Authorization","X-Serverless-Authorization"],"source":"google-id-token"},"url":` + address + `}`
		variables  = `{"SHOP_STOCK_SERVICE_CREDENTIAL_AUDIENCE":"` + audience + `","SHOP_STOCK_SERVICE_CREDENTIAL_HEADERS":"Service-Authorization,X-Serverless-Authorization","SHOP_STOCK_SERVICE_CREDENTIAL_SOURCE":"google-id-token","SHOP_STOCK_SERVICE_URL":` + address + `}`
		adopted    = "crm@acme-crm.iam.gserviceaccount.com"
	)
	var (
		stock = ir.ServiceRef{Name: "shop-stock", Kind: ir.SchemaKindAPI, Import: "shop"}
		sync  = ir.ServiceRef{Name: "crm-sync", Kind: ir.SchemaKindAPI}
		db    = ir.ServiceRef{Name: "crm-db", Kind: ir.SchemaKindDB}
	)
	services := []stack.Service{
		{Name: stock.Name, Import: stock.Import, Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo, Operations: []stack.Operation{{Name: "Stock.get"}}},
		{Name: db.Name, Kind: ir.SchemaKindDB, Dialects: []string{registry.SQLDialectPostgres}, Queues: []string{"DealWon"}, DerivedTables: []string{"Deal"}},
		{
			Name: sync.Name, Kind: ir.SchemaKindAPI, Language: registry.APILanguageTypeScript,
			Dependencies: []ir.ServiceRef{db},
			Calls:        []ir.ServiceRef{stock},
			Operations:   []stack.Operation{{Name: "Deals.get"}},
			Jobs:         []ir.Job{{Name: "Export", Schedule: "0 * * * *"}},
			Workers:      []ir.Worker{{Name: "Reserve", Queue: "DealWon"}},
			Derivers:     []ir.Deriver{{Name: "Score"}},
			Apps:         []ir.App{{Name: "Desk"}},
		},
	}
	// Each workload, its platform, the node of its pods, and the account the
	// stack creates for it.
	workloads := map[string]struct {
		of             ir.DeployableRef
		platform, node string
		account        string
	}{
		"crm-sync":         {stacktest.Of(sync), gke.Deployment, "deployment", "crm-crm-sync"},
		"crm-sync-desk":    {stacktest.AppOf(sync, "Desk"), gke.App, "deployment", "crm-crm-sync-desk"},
		"crm-sync-reserve": {stacktest.WorkerOf(sync, "Reserve"), gke.Worker, "deployment", "crm-crm-sync-reserve"},
		"crm-sync-export":  {stacktest.JobOf(sync, "Export"), gke.CronJob, "cronjob", "crm-crm-sync-export"},
		"crm-sync-score":   {stacktest.DeriverOf(sync, "Score"), gke.Deriver, "deployment", "crm-crm-sync-score"},
	}
	names := slices.Sorted(maps.Keys(workloads))

	for _, adopts := range []bool{false, true} {
		var settings []*ir.DeployableSettings
		if adopts {
			for _, name := range names {
				settings = append(settings, &ir.DeployableSettings{Of: workloads[name].of, Values: map[string]any{"existingGsaEmail": adopted}})
			}
		}
		env, err := stack.Resolve(assembleGKE(t), stack.Input{
			Stack: &ir.Stack{
				Name:   "Crm",
				Deploy: []ir.ServiceRef{sync},
				Environments: []*ir.Environment{{
					Name: "Production", Target: gke.Target,
					Values: map[string]any{"project": "acme-crm", "region": "us-east1", "cluster": "acme-crm-gke", "namespace": "crm"},
					Uses: map[string]*ir.StackUse{"shop": {
						Stack: "Shop", Environment: "Production", Audience: audience, Services: []ir.ServiceRef{stock},
					}},
					Settings: settings,
				}},
			},
			Services:    services,
			Environment: "Production",
		})
		if err != nil {
			t.Fatalf("Resolve (adopted account: %v): %v", adopts, err)
		}
		properties := func(t *testing.T, id string) map[string]any {
			t.Helper()
			res := env.Resources.Resource(id)
			if res == nil {
				t.Fatalf("no resource %s", id)
			}
			return res.Properties
		}

		for _, name := range names {
			w := workloads[name]
			t.Run(fmt.Sprintf("%s, adopted account %v", name, adopts), func(t *testing.T) {
				d := env.Deployable(name)
				if d == nil || d.Platform != w.platform {
					t.Fatalf("%s is %+v, want it on %s", name, d, w.platform)
				}
				var value any
				for _, b := range d.Bindings {
					if b.Field == "SHOP_STOCK_SERVICE" {
						value = b.Value
					}
				}
				if got := mustJSON(t, value); got != credential {
					t.Errorf("SHOP_STOCK_SERVICE =\n  %s\nwant\n  %s", got, credential)
				}

				// The pod runs as a Kubernetes service account that may act as
				// the Google one, which the metadata server's token names.
				identity := mustJSON(t, properties(t, name+".account")["metadata"].(map[string]any)["annotations"])
				bound := name + ".workload-identity"
				if adopts {
					bound = adopted + ".workload-identity." + name
				}
				binding := properties(t, bound)
				if binding["role"] != "roles/iam.workloadIdentityUser" || binding["member"] != "serviceAccount:acme-crm.svc.id.goog[crm/"+name+"]" {
					t.Errorf("the Workload Identity binding is %s", mustJSON(t, binding))
				}
				if adopts {
					if want := `{"iam.gke.io/gcp-service-account":"` + adopted + `"}`; identity != want {
						t.Errorf("the pod's identity is %s, want %s", identity, want)
					}
					if binding["serviceAccountId"] != "projects/acme-crm/serviceAccounts/"+adopted {
						t.Errorf("the binding is on %v, want the adopted account", binding["serviceAccountId"])
					}
					if env.Resources.Resource(name+".gsa") != nil {
						t.Error("the stack creates an account beside the adopted one")
					}
				} else {
					if want := `{"iam.gke.io/gcp-service-account":{"$output":{"resource":"` + name + `.gsa","name":"email"}}}`; identity != want {
						t.Errorf("the pod's identity is %s, want %s", identity, want)
					}
					// The email the other stack's externalCallers names.
					if account := properties(t, name+".gsa"); account["accountId"] != w.account || account["project"] != "acme-crm" {
						t.Errorf("the account is %s, want %s in acme-crm", mustJSON(t, account), w.account)
					}
				}

				spec := properties(t, name+"."+w.node)["spec"].(map[string]any)
				if w.node == "cronjob" {
					spec = spec["jobTemplate"].(map[string]any)["spec"].(map[string]any)
				}
				pod := spec["template"].(map[string]any)["spec"].(map[string]any)
				vars := map[string]any{}
				for _, e := range pod["containers"].([]any)[0].(map[string]any)["env"].([]any) {
					if m := e.(map[string]any); strings.HasPrefix(m["name"].(string), "SHOP_STOCK_SERVICE") {
						vars[m["name"].(string)] = m["value"]
					}
				}
				if got := mustJSON(t, vars); got != variables {
					t.Errorf("the pod's variables =\n  %s\nwant\n  %s", got, variables)
				}
				if volumes := mustJSON(t, pod["volumes"]); strings.Contains(volumes, "call-token-") {
					t.Errorf("the pod mounts a cluster token for a callee outside the cluster: %s", volumes)
				}
				// With no egressRules, the workload's policy leaves the way to
				// the metadata server and to the callee open.
				if policy := env.Resources.Resource(name + ".ingress"); policy != nil {
					if types := mustJSON(t, policy.Properties["spec"].(map[string]any)["policyTypes"]); types != `["Ingress"]` {
						t.Errorf("the workload's NetworkPolicy governs %s, want ingress alone", types)
					}
				}
			})
		}
	}
}

// TestCallsOfWorkloadsTurnedOff: a workload with `disabled: true` makes no
// call and takes none, so the API it calls, whose operation has a service
// clause, does not have it as a caller, and nothing of it is in the cluster.
// The calls between the others are as they are with every workload on.
func TestCallsOfWorkloadsTurnedOff(t *testing.T) {
	var (
		orders  = ir.ServiceRef{Name: "orders", Kind: ir.SchemaKindAPI}
		returns = ir.ServiceRef{Name: "returns", Kind: ir.SchemaKindAPI}
		stock   = ir.ServiceRef{Name: "stock", Kind: ir.SchemaKindAPI}
		off     = map[string]any{"disabled": true}
	)
	const clusterIssuer = "https://container.googleapis.com/v1/projects/acme-shop/locations/us-east1/clusters/acme-shop-gke"
	resolve := func(t *testing.T, callers []ir.ServiceRef, settings ...*ir.DeployableSettings) *ir.ResolvedEnvironment {
		t.Helper()
		services := []stack.Service{{
			Name: stock.Name, Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo,
			Operations: []stack.Operation{{Name: "Items.get", ServiceCallers: &ir.ServiceCallers{
				Mode: ir.ServiceCallersRequire, From: []string{orders.Name, returns.Name},
			}}},
		}}
		for _, name := range []string{orders.Name, returns.Name} {
			svc := stack.Service{
				Name: name, Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo,
				Operations: []stack.Operation{{Name: "Items.get"}},
			}
			if slices.ContainsFunc(callers, func(ref ir.ServiceRef) bool { return ref.Name == name }) {
				svc.Calls = []ir.ServiceRef{stock}
			}
			services = append(services, svc)
		}
		env, err := stack.Resolve(assembleGKE(t), stack.Input{
			Stack: &ir.Stack{
				Name: "Shop", Deploy: []ir.ServiceRef{orders, returns, stock},
				Environments: []*ir.Environment{{
					Name: "Staging", Target: gke.Target,
					Values:   map[string]any{"project": "acme-shop", "region": "us-east1", "cluster": "acme-shop-gke", "namespace": "shop"},
					Settings: settings,
				}},
			},
			Services:    services,
			Environment: "Staging",
		})
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		return env
	}
	set := func(ref ir.ServiceRef, values map[string]any) *ir.DeployableSettings {
		return &ir.DeployableSettings{Of: stacktest.Of(ref), Values: values}
	}
	// value is what a workload's config field holds.
	value := func(t *testing.T, env *ir.ResolvedEnvironment, name, field string) string {
		t.Helper()
		for _, b := range env.Deployable(name).Bindings {
			if b.Field == field {
				return mustJSON(t, b.Value)
			}
		}
		t.Fatalf("%s has no %s", name, field)
		return ""
	}
	// admitted are the callers stock verifies, each its issuer, deployable
	// and subject.
	admitted := func(t *testing.T, env *ir.ResolvedEnvironment) []string {
		t.Helper()
		var field struct {
			Issuers []ir.ServiceAuthIssuer `json:"issuers"`
		}
		if err := json.Unmarshal([]byte(value(t, env, stock.Name, "STOCK_CALLERS")), &field); err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, issuer := range field.Issuers {
			for _, c := range issuer.Callers {
				out = append(out, fmt.Sprintf("%v %s %v", issuer.Issuer, c.Deployable, c.Subject))
			}
		}
		return out
	}
	// nodes are the environment's nodes that name has: its workload's, those
	// of its calls and those of the calls to it.
	nodes := func(env *ir.ResolvedEnvironment, name string) map[string]*ir.Resource {
		out := map[string]*ir.Resource{}
		for _, r := range env.Resources.Resources {
			if strings.HasPrefix(r.ID, name+".") || strings.HasSuffix(r.ID, ".calls."+name) {
				out[r.ID] = r
			}
		}
		return out
	}
	container := func(t *testing.T, env *ir.ResolvedEnvironment, name string) string {
		t.Helper()
		return mustJSON(t, env.Resources.Resource(name + ".deployment").Properties["spec"])
	}
	const (
		ordersCaller  = clusterIssuer + " orders system:serviceaccount:shop:orders"
		returnsCaller = clusterIssuer + " returns system:serviceaccount:shop:returns"
	)

	t.Run("the only caller", func(t *testing.T) {
		on := resolve(t, []ir.ServiceRef{orders})
		if got, want := admitted(t, on), []string{ordersCaller}; !slices.Equal(got, want) {
			t.Fatalf("with orders on, stock admits %q, want %q", got, want)
		}
		env := resolve(t, []ir.ServiceRef{orders}, set(orders, off))
		// No issuers: the server starts, and refuses every service credential.
		if got := value(t, env, stock.Name, "STOCK_CALLERS"); got != `{"issuers":[]}` {
			t.Errorf("STOCK_CALLERS = %s, want no issuers", got)
		}
		if got := container(t, env, stock.Name); !strings.Contains(got, `{"name":"STOCK_CALLERS_ISSUERS","value":"0"}`) {
			t.Errorf("stock's pod does not say it has no issuers: %s", got)
		}
		if left := nodes(env, orders.Name); len(left) > 0 {
			t.Errorf("orders is off and has the nodes %v", slices.Sorted(maps.Keys(left)))
		}
	})

	t.Run("one of two callers", func(t *testing.T) {
		callers := []ir.ServiceRef{orders, returns}
		on, env := resolve(t, callers), resolve(t, callers, set(orders, off))
		if got, want := admitted(t, on), []string{ordersCaller, returnsCaller}; !slices.Equal(got, want) {
			t.Fatalf("with both on, stock admits %q, want %q", got, want)
		}
		if got, want := admitted(t, env), []string{returnsCaller}; !slices.Equal(got, want) {
			t.Errorf("stock admits %q, want %q", got, want)
		}
		if left := nodes(env, orders.Name); len(left) > 0 {
			t.Errorf("orders is off and has the nodes %v", slices.Sorted(maps.Keys(left)))
		}
		if got, want := mustJSON(t, nodes(env, returns.Name)), mustJSON(t, nodes(on, returns.Name)); got != want {
			t.Errorf("returns's nodes are\n  %s\nwant them as with orders on\n  %s", got, want)
		}
		if env.Resources.Resource("returns.calls.stock") == nil {
			t.Error("no NetworkPolicy admits returns's pods to stock")
		}
	})

	t.Run("a caller whose account another one runs as", func(t *testing.T) {
		shared := map[string]any{"serviceAccountName": "shop-runner", "existingServiceAccount": true}
		sharedOff := maps.Clone(shared)
		maps.Copy(sharedOff, off)
		env := resolve(t, []ir.ServiceRef{orders, returns}, set(orders, sharedOff), set(returns, shared))
		if got, want := admitted(t, env), []string{clusterIssuer + " returns system:serviceaccount:shop:shop-runner"}; !slices.Equal(got, want) {
			t.Errorf("stock admits %q, want %q", got, want)
		}
	})

	t.Run("the callee", func(t *testing.T) {
		env := resolve(t, []ir.ServiceRef{orders, returns}, set(stock, off))
		if got := value(t, env, stock.Name, "STOCK_CALLERS"); got != `{"issuers":[]}` {
			t.Errorf("STOCK_CALLERS = %s, want no issuers", got)
		}
		if left := nodes(env, stock.Name); len(left) > 0 {
			t.Errorf("stock is off and has the nodes %v", slices.Sorted(maps.Keys(left)))
		}
		for _, name := range []string{orders.Name, returns.Name} {
			if got, want := value(t, env, name, "STOCK_SERVICE"), `{"url":"http://stock.shop.svc.cluster.local"}`; got != want {
				t.Errorf("%s's STOCK_SERVICE = %s, want %s", name, got, want)
			}
			if got := container(t, env, name); strings.Contains(got, "call-token-") {
				t.Errorf("%s's pod mounts a token for stock, which is off: %s", name, got)
			}
		}
	})
}

// TestEveryWorkloadPlatformMakesAnExternalCredential: each platform of the
// extension that runs code makes the credential, so none refuses a `uses`
// entry's audience.
func TestEveryWorkloadPlatformMakesAnExternalCredential(t *testing.T) {
	reg := assembleGKE(t)
	for _, name := range reg.Platforms() {
		spec, _ := reg.Platform(name)
		if makes := spec.ExternalCredential != nil; spec.Extension == gke.Name && makes != spec.Kind.RunsCode() {
			t.Errorf("%s, a %s platform, makes an external credential: %v", name, spec.Kind, makes)
		}
	}
}

// TestMemoryStoreConnectionUsesManagedServerCasOutput verifies that GKE's
// Memorystore connector reads managedServerCas[0].caCerts[0].certificates[0],
// matching the Pulumi gcp:memorystore/instance:Instance output property name.
func TestMemoryStoreConnectionUsesManagedServerCasOutput(t *testing.T) {
	cache := ir.ServiceRef{Name: "shop-cache", Kind: ir.SchemaKindMemoryStore}
	api := ir.ServiceRef{Name: "shop-api", Kind: ir.SchemaKindAPI}
	env, err := stack.Resolve(assembleGKE(t), stack.Input{
		Stack: &ir.Stack{
			Name:   "Shop",
			Deploy: []ir.ServiceRef{api},
			Environments: []*ir.Environment{{
				Name:   "Staging",
				Target: gke.Target,
				Values: map[string]any{
					"project":         "acme-shop",
					"region":          "us-east1",
					"cluster":         "shop-cluster",
					"namespace":       "shop",
					"imageRepository": "us-east1-docker.pkg.dev/acme-shop/shop",
				},
			}},
		},
		Services: []stack.Service{
			{Name: cache.Name, Kind: ir.SchemaKindMemoryStore},
			{Name: api.Name, Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo, MemoryStores: []ir.ServiceRef{cache}},
		},
		Environment: "Staging",
	})
	if err != nil {
		t.Fatal(err)
	}
	d := env.Deployable(api.Name)
	if d == nil {
		t.Fatalf("missing deployable %s", api.Name)
	}
	var got string
	for _, b := range d.Bindings {
		if b.Field == "SHOP_CACHE_MEMORY_STORE" {
			got = mustJSON(t, b.Value)
		}
	}
	if !strings.Contains(got, `"managedServerCas[0].caCerts[0].certificates[0]"`) {
		t.Fatalf("SHOP_CACHE_MEMORY_STORE = %s, want managedServerCas[0].caCerts[0].certificates[0]", got)
	}
}

// TestMemoryStoreAdoptionSkipsInstanceAndNetwork verifies that setting
// existingInstance + existingUrl on a GKE memoryStore adopts the external
// instance without emitting VPC, PSC, Memorystore, or duplicate IAM resources.
func TestMemoryStoreAdoptionSkipsInstanceAndNetwork(t *testing.T) {
	cache := ir.ServiceRef{Name: "shop-cache", Kind: ir.SchemaKindMemoryStore}
	api := ir.ServiceRef{Name: "shop-api", Kind: ir.SchemaKindAPI}
	env, err := stack.Resolve(assembleGKE(t), stack.Input{
		Stack: &ir.Stack{
			Name:   "Shop",
			Deploy: []ir.ServiceRef{api},
			Environments: []*ir.Environment{{
				Name:   "Staging",
				Target: gke.Target,
				Values: map[string]any{
					"project":         "acme-shop",
					"region":          "us-east1",
					"cluster":         "shop-cluster",
					"namespace":       "shop",
					"imageRepository": "us-east1-docker.pkg.dev/acme-shop/shop",
				},
				Settings: []*ir.DeployableSettings{
					{
						Of: ir.DeployableRef{Service: &cache},
						Values: map[string]any{
							"existingInstance": "acme-shop:us-east1:acme-shared-redis",
							"existingUrl":      "redis://10.10.0.5:6379",
						},
					},
					{
						Of: ir.DeployableRef{Service: &api},
						Values: map[string]any{
							"serviceAccountName":       "shop-api",
							"existingServiceAccount":   true,
							"existingGsaEmail":         "shop-api@acme-shop.iam.gserviceaccount.com",
							"existingWorkloadIdentity": true,
						},
					},
				},
			}},
		},
		Services: []stack.Service{
			{Name: cache.Name, Kind: ir.SchemaKindMemoryStore},
			{Name: api.Name, Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo, MemoryStores: []ir.ServiceRef{cache}},
		},
		Environment: "Staging",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, res := range env.Resources.Resources {
		if strings.HasPrefix(res.Type, "gcp:memorystore/") ||
			strings.HasPrefix(res.Type, "gcp:compute/") ||
			strings.HasPrefix(res.Type, "gcp:networkconnectivity/") ||
			res.Type == gcp.TypeProjectIAMMember {
			t.Errorf("unexpected resource emitted for adopted Memorystore: %s (%s)", res.ID, res.Type)
		}
	}
	d := env.Deployable(api.Name)
	if d == nil {
		t.Fatalf("missing deployable %s", api.Name)
	}
	var got string
	for _, b := range d.Bindings {
		if b.Field == "SHOP_CACHE_MEMORY_STORE" {
			got = mustJSON(t, b.Value)
		}
	}
	if !strings.Contains(got, `"url":"redis://10.10.0.5:6379"`) || !strings.Contains(got, `"auth":"none"`) {
		t.Fatalf("SHOP_CACHE_MEMORY_STORE = %s, want redis://10.10.0.5:6379 with auth=none", got)
	}
	if strings.Contains(got, "managedServerCas") {
		t.Fatalf("SHOP_CACHE_MEMORY_STORE = %s, unexpected managedServerCas output ref on adopted instance", got)
	}
}

// TestMemoryStoreAdoptionRequiresExistingUrl verifies that existingInstance
// without existingUrl fails resolution clearly.
func TestMemoryStoreAdoptionRequiresExistingUrl(t *testing.T) {
	cache := ir.ServiceRef{Name: "shop-cache", Kind: ir.SchemaKindMemoryStore}
	api := ir.ServiceRef{Name: "shop-api", Kind: ir.SchemaKindAPI}
	_, err := stack.Resolve(assembleGKE(t), stack.Input{
		Stack: &ir.Stack{
			Name:   "Shop",
			Deploy: []ir.ServiceRef{api},
			Environments: []*ir.Environment{{
				Name:   "Staging",
				Target: gke.Target,
				Values: map[string]any{
					"project":         "acme-shop",
					"region":          "us-east1",
					"cluster":         "shop-cluster",
					"namespace":       "shop",
					"imageRepository": "us-east1-docker.pkg.dev/acme-shop/shop",
				},
				Settings: []*ir.DeployableSettings{
					{
						Of: ir.DeployableRef{Service: &cache},
						Values: map[string]any{
							"existingInstance": "acme-shop:us-east1:acme-shared-redis",
						},
					},
				},
			}},
		},
		Services: []stack.Service{
			{Name: cache.Name, Kind: ir.SchemaKindMemoryStore},
			{Name: api.Name, Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo, MemoryStores: []ir.ServiceRef{cache}},
		},
		Environment: "Staging",
	})
	if err == nil || !strings.Contains(err.Error(), "existingUrl") {
		t.Fatalf("err = %v, want error mentioning existingUrl", err)
	}
}
