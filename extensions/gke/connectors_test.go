package gke_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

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
				binding := properties(t, name+".workload-identity")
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
