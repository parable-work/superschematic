package gke_test

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/gcp"
	"github.com/parable-work/superschematic/extensions/gke"
	"github.com/parable-work/superschematic/extensions/kubernetes"
	"github.com/parable-work/superschematic/generator"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"
)

type pulumiStub struct{}

func (pulumiStub) Name() string { return "pulumi-stub" }
func (pulumiStub) Register(r *registry.Registry) error {
	return r.RegisterProvisioner(registry.ProvisionerSpec{
		Name:        gke.Provisioner,
		Extension:   "pulumi-stub",
		Provisioner: &stacktest.FakeProvisioner{},
	})
}

func assembleGKE(t *testing.T) *registry.Registry {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), gcp.Extension{}, kubernetes.Extension{}, gke.Extension{}, pulumiStub{})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	return reg
}

func TestGKEParablePodsTopology(t *testing.T) {
	reg := assembleGKE(t)

	podsDB := ir.ServiceRef{Name: "pods-db", Kind: ir.SchemaKindDB, Import: "pods"}
	podsBucket := ir.ServiceRef{Name: "pods-snapshots", Kind: ir.SchemaKindBucket, Import: "pods"}
	podsAPI := ir.ServiceRef{Name: "pods-api", Kind: ir.SchemaKindAPI, Import: "pods"}
	nonHTTP := false

	apiImage := "us-east1-docker.pkg.dev/parable-work/pods/pods-api@sha256:" + strings.Repeat("a", 64)
	gwImage := "us-east1-docker.pkg.dev/parable-work/pods/pods-gateway@sha256:" + strings.Repeat("b", 64)

	s := &ir.Stack{
		Name:   "pods-stack",
		Deploy: []ir.ServiceRef{podsAPI},
		Expose: []ir.DeployableRef{
			{Service: &podsAPI},
			{Service: &podsAPI, App: "PodsGateway"},
		},
		Environments: []*ir.Environment{{
			Name:   "Production",
			Target: gke.Target,
			Domain: "parable.work",
			Values: map[string]any{
				"project":    "parable-prod",
				"region":     "us-east1",
				"cluster":    "parable-prod-gke",
				"namespace":  "parable-pods",
				"production": true,
				"gateway": map[string]any{
					"name":             "pods-internal-gateway",
					"gatewayClassName": "gke-l7-rilb",
				},
			},
			Settings: []*ir.DeployableSettings{
				{
					Of: ir.DeployableRef{Service: &podsDB},
					Values: map[string]any{
						"tier":             "db-custom-2-7680",
						"highAvailability": true,
					},
				},
				{
					Of: ir.DeployableRef{Service: &podsAPI},
					Values: map[string]any{
						"minReplicas":      2,
						"maxReplicas":      10,
						"minAvailable":     1,
						"cpu":              "500m",
						"memory":           "512Mi",
						"hostname":         "pods.parable.work",
						"runtimeClassName": "gvisor",
						"rbac": []any{
							map[string]any{
								"apiGroups": []any{""},
								"resources": []any{"pods"},
								"verbs":     []any{"get", "list", "watch", "create", "delete"},
							},
						},
						"clusterRbac": []any{
							map[string]any{
								"apiGroups": []any{""},
								"resources": []any{"nodes"},
								"verbs":     []any{"get", "list"},
							},
						},
					},
				},
				{
					Of: ir.DeployableRef{Service: &podsAPI, App: "PodsGateway"},
					Values: map[string]any{
						"port":     8081,
						"hostname": "pods-gw.parable.work",
					},
				},
				{
					Of: ir.DeployableRef{Service: &podsAPI, App: "PodsFleetController"},
					Values: map[string]any{
						"rbac": []any{
							map[string]any{
								"apiGroups": []any{""},
								"resources": []any{"pods"},
								"verbs":     []any{"get", "list", "watch", "create", "delete"},
							},
						},
					},
				},
			},
		}},
	}

	services := []stack.Service{
		{Name: "pods-db", Import: "pods", Kind: ir.SchemaKindDB, Dialects: []string{registry.SQLDialectPostgres}, Queues: []string{"PodLifecycleRequested"}},
		{Name: "pods-snapshots", Import: "pods", Kind: ir.SchemaKindBucket},
		{
			Name:         "pods-api",
			Import:       "pods",
			Kind:         ir.SchemaKindAPI,
			Language:     registry.APILanguageRust,
			Dependencies: []ir.ServiceRef{podsDB},
			Buckets:      []ir.ServiceRef{podsBucket},
			Operations:   []stack.Operation{{Name: "Pods.create"}},
			Workers:      []ir.Worker{{Name: "PodLifecycleWorker", Queue: "PodLifecycleRequested", Concurrency: 16}},
			Apps: []ir.App{
				{Name: "PodsGateway", Readiness: "/readyz"},
				{Name: "PodsFleetController", HTTP: &nonHTTP},
			},
			Artifacts: map[string]ir.PrebuiltImage{
				"server":                    {Image: apiImage, Command: []string{"/usr/local/bin/pods-api"}},
				"worker:PodLifecycleWorker": {Image: apiImage, Command: []string{"/usr/local/bin/pods-lifecycle-worker"}},
				"app:PodsGateway":           {Image: gwImage},
				"app:PodsFleetController":   {Image: apiImage, Command: []string{"/usr/local/bin/pods-fleet-controller"}},
			},
		},
	}

	env, err := stack.Resolve(reg, stack.Input{
		Stack:       s,
		Services:    services,
		Environment: "Production",
	})
	if err != nil {
		t.Fatalf("Resolve(Production): %v", err)
	}

	// Verify Workload Identity (GSA + IAMMember + KSA) on pods-api.
	if env.Resources.Resource("pods-api.gsa") == nil {
		t.Fatal("missing pods-api.gsa")
	}
	if env.Resources.Resource("pods-api.workload-identity") == nil {
		t.Fatal("missing pods-api.workload-identity")
	}
	// Verify Cloud SQL Auth Proxy sidecar + gVisor runtimeClassName on pods-api.deployment.
	dep := env.Resources.Resource("pods-api.deployment")
	if dep == nil {
		t.Fatal("missing pods-api.deployment")
	}
	podSpec := dep.Properties["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	if podSpec["runtimeClassName"] != "gvisor" {
		t.Fatalf("runtimeClassName = %v, want gvisor", podSpec["runtimeClassName"])
	}
	containers := podSpec["containers"].([]any)
	if len(containers) != 2 {
		t.Fatalf("expected 2 containers (pods-api + cloud-sql-proxy), got %d", len(containers))
	}
	if containers[0].(map[string]any)["image"] != apiImage {
		t.Fatalf("pods-api container image = %v, want %s", containers[0].(map[string]any)["image"], apiImage)
	}
	if containers[1].(map[string]any)["name"] != "cloud-sql-proxy" {
		t.Fatalf("second container = %v, want cloud-sql-proxy", containers[1].(map[string]any)["name"])
	}
	// Verify HPA, PDB, Role, RoleBinding, ClusterRole, ClusterRoleBinding, HTTPRoute, HealthCheckPolicy.
	for _, id := range []string{
		"pods-api.hpa",
		"pods-api.pdb",
		"pods-api.role",
		"pods-api.rolebinding",
		"pods-api.clusterrole",
		"pods-api.clusterrolebinding",
		"pods-api.httproute",
		"pods-api.healthcheck",
		"pods-api.cloudsql-client.pods-db",
		"pods-api.storage.pods-snapshots",
		"pods-api-pods-gateway.httproute",
		"pods-api-pods-gateway.service",
		"pods-api-pods-fleet-controller.deployment",
		"pods-api-pods-fleet-controller.role",
		"pods-api-pod-lifecycle-worker.deployment",
	} {
		if env.Resources.Resource(id) == nil {
			t.Errorf("expected resource %s in resolved GKE graph", id)
		}
	}
	// Verify non-HTTP PodsFleetController has NO Service and NO HTTPRoute.
	if env.Resources.Resource("pods-api-pods-fleet-controller.service") != nil {
		t.Fatal("non-HTTP app PodsFleetController must not create a Kubernetes Service")
	}
	if env.Resources.Resource("pods-api-pods-fleet-controller.httproute") != nil {
		t.Fatal("non-HTTP app PodsFleetController must not create an HTTPRoute")
	}
}

func TestGKEPolicyRefusesWildcardRBAC(t *testing.T) {
	reg := assembleGKE(t)
	api := ir.ServiceRef{Name: "pods-api", Kind: ir.SchemaKindAPI}
	s := &ir.Stack{
		Name:   "pods-stack",
		Deploy: []ir.ServiceRef{api},
		Environments: []*ir.Environment{{
			Name:   "Dev",
			Target: gke.Target,
			Values: map[string]any{
				"project":   "parable-dev",
				"region":    "us-east1",
				"cluster":   "dev-gke",
				"namespace": "pods",
			},
			Settings: []*ir.DeployableSettings{{
				Of: ir.DeployableRef{Service: &api},
				Values: map[string]any{
					"rbac": []any{
						map[string]any{
							"apiGroups": []any{""},
							"resources": []any{"pods"},
							"verbs":     []any{"*"},
						},
					},
				},
			}},
		}},
	}
	services := []stack.Service{
		{Name: "pods-api", Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo, Operations: []stack.Operation{{Name: "Pods.list"}}},
	}
	_, err := stack.Resolve(reg, stack.Input{Stack: s, Services: services, Environment: "Dev"})
	if err == nil || !strings.Contains(err.Error(), "wildcard") {
		t.Fatalf("expected wildcard RBAC policy refusal, got: %v", err)
	}
}
