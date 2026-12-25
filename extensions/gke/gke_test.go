package gke_test

import (
	"fmt"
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

func TestGKEPodsTopology(t *testing.T) {
	reg := assembleGKE(t)

	podsDB := ir.ServiceRef{Name: "pods-db", Kind: ir.SchemaKindDB, Import: "pods"}
	podsBucket := ir.ServiceRef{Name: "pods-snapshots", Kind: ir.SchemaKindBucket, Import: "pods"}
	podsAPI := ir.ServiceRef{Name: "pods-api", Kind: ir.SchemaKindAPI, Import: "pods"}
	nonHTTP := false

	apiImage := "us-east1-docker.pkg.dev/acme-org/pods/pods-api@sha256:" + strings.Repeat("a", 64)
	gwImage := "us-east1-docker.pkg.dev/acme-org/pods/pods-gateway@sha256:" + strings.Repeat("b", 64)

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
			Domain: "acme.example",
			Values: map[string]any{
				"project":    "acme-prod",
				"region":     "us-east1",
				"cluster":    "acme-prod-gke",
				"namespace":  "acme-pods",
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
						"hostname":         "pods.acme.example",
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
						"hostname": "pods-gw.acme.example",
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
				"project":   "acme-dev",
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

func TestGKEAdoptedPlatformWorkload(t *testing.T) {
	reg := assembleGKE(t)
	api := ir.ServiceRef{Name: "slack-gateway", Kind: ir.SchemaKindAPI}
	s := &ir.Stack{
		Name:   "slack-gateway-stack",
		Deploy: []ir.ServiceRef{api},
		Expose: []ir.DeployableRef{{Service: &api}},
		Environments: []*ir.Environment{{
			Name:   "Staging",
			Target: gke.Target,
			Values: map[string]any{
				"project":   "acme-staging",
				"region":    "us-east1",
				"cluster":   "acme-staging-platform-cluster-1",
				"namespace": "acme-apps",
				"gateway": map[string]any{
					"name":      "acme-apps-gateway",
					"namespace": "acme-apps",
				},
			},
			Settings: []*ir.DeployableSettings{{
				Of: ir.DeployableRef{Service: &api},
				Values: map[string]any{
					"replicas":                      2,
					"maxUnavailable":                1,
					"port":                          8099,
					"hostname":                      "slack.staging.acme.example",
					"pathPrefixes":                  []any{"/api/slack"},
					"securityPolicy":                "acme-staging-slack-security-policy",
					"existingGsaEmail":              "sa-acme-apps@acme-staging.iam.gserviceaccount.com",
					"existingWorkloadIdentity":      true,
					"terminationGracePeriodSeconds": 120,
					"podAnnotations":                map[string]any{"ad.datadoghq.com/slack-gateway.logs": "[]"},
					"extraPorts":                    []any{map[string]any{"name": "staff", "containerPort": 8100}},
					"existingSecrets": []any{
						map[string]any{"env": "MEMORY_STORE_URL", "name": "web-memory-store", "key": "url", "optional": true},
						map[string]any{"env": "SLACK_SIGNING_SECRET", "name": "acme-apps-config-secrets", "key": "slack-signing-secret", "optional": true},
					},
					"existingConfigMaps": []any{
						map[string]any{"env": "SERVICE_JWT_PUBLIC_KEY", "name": "service-jwt-public", "key": "public-key"},
					},
					"cloudSqlConnections": []any{
						map[string]any{"instance": "acme-staging:us-east1:acme-staging-web-db", "port": 5432},
						map[string]any{"instance": "acme-staging:us-east1:acme-staging-web-db-reader-1", "port": 5433},
					},
				},
			}},
		}},
	}
	services := []stack.Service{
		{Name: "slack-gateway", Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo, Operations: []stack.Operation{{Name: "Slack.events"}}},
	}
	env, err := stack.Resolve(reg, stack.Input{Stack: s, Services: services, Environment: "Staging"})
	if err != nil {
		t.Fatalf("resolve adopted GKE workload: %v", err)
	}
	// Adopted GSA + WI: must NOT create gsa or workload-identity resources.
	if env.Resources.Resource("slack-gateway.gsa") != nil {
		t.Fatal("existingGsaEmail must not create a new gcp ServiceAccount")
	}
	if env.Resources.Resource("slack-gateway.workload-identity") != nil {
		t.Fatal("existingWorkloadIdentity=true must not create a duplicate IAM binding")
	}
	// KSA must be annotated with existingGsaEmail.
	ksa := env.Resources.Resource("slack-gateway.account")
	if ksa == nil {
		t.Fatal("missing slack-gateway.account KSA")
	}
	ksaAnn := ksa.Properties["metadata"].(map[string]any)["annotations"].(map[string]any)
	if ksaAnn["iam.gke.io/gcp-service-account"] != "sa-acme-apps@acme-staging.iam.gserviceaccount.com" {
		t.Fatalf("KSA annotation = %v", ksaAnn["iam.gke.io/gcp-service-account"])
	}
	// Cloud Armor GCPBackendPolicy + pathPrefix /api/slack on HTTPRoute (via ConfigGroup).
	bp := env.Resources.Resource("slack-gateway.backendpolicy")
	if bp == nil || bp.Type != gke.TypeConfigGroup {
		t.Fatalf("expected ConfigGroup GCPBackendPolicy resource, got %+v", bp)
	}
	bpObj := bp.Properties["objs"].([]any)[0].(map[string]any)
	if bpObj["kind"] != "GCPBackendPolicy" {
		t.Fatalf("backendpolicy kind = %v, want GCPBackendPolicy", bpObj["kind"])
	}
	route := env.Resources.Resource("slack-gateway.httproute")
	if route == nil || route.Type != gke.TypeConfigGroup {
		t.Fatal("missing slack-gateway.httproute ConfigGroup")
	}
	routeObj := route.Properties["objs"].([]any)[0].(map[string]any)
	matches := routeObj["spec"].(map[string]any)["rules"].([]any)[0].(map[string]any)["matches"].([]any)
	gotPrefix := matches[0].(map[string]any)["path"].(map[string]any)["value"]
	if gotPrefix != "/api/slack" {
		t.Fatalf("HTTPRoute pathPrefix = %v, want /api/slack", gotPrefix)
	}
	// PDB uses maxUnavailable: 1.
	pdb := env.Resources.Resource("slack-gateway.pdb")
	if pdb == nil {
		t.Fatal("missing slack-gateway.pdb")
	}
	if fmt.Sprint(pdb.Properties["spec"].(map[string]any)["maxUnavailable"]) != "1" {
		t.Fatalf("PDB maxUnavailable = %v, want 1", pdb.Properties["spec"].(map[string]any)["maxUnavailable"])
	}
	// Deployment has cloud-sql-proxy sidecar with both TCP instance ports, terminationGracePeriodSeconds, podAnnotations, and existing secret/configmap envs.
	dep := env.Resources.Resource("slack-gateway.deployment")
	tpl := dep.Properties["spec"].(map[string]any)["template"].(map[string]any)
	podSpec := tpl["spec"].(map[string]any)
	if fmt.Sprint(podSpec["terminationGracePeriodSeconds"]) != "120" {
		t.Fatalf("terminationGracePeriodSeconds = %v, want 120", podSpec["terminationGracePeriodSeconds"])
	}
	containers := podSpec["containers"].([]any)
	if len(containers) != 2 || containers[1].(map[string]any)["name"] != "cloud-sql-proxy" {
		t.Fatalf("expected app + cloud-sql-proxy sidecar, got %d containers", len(containers))
	}
	proxyArgs := containers[1].(map[string]any)["args"].([]any)
	joinedArgs := fmt.Sprint(proxyArgs)
	if !strings.Contains(joinedArgs, "acme-staging-web-db?port=5432") || !strings.Contains(joinedArgs, "acme-staging-web-db-reader-1?port=5433") {
		t.Fatalf("cloud-sql-proxy args = %v, want both TCP port instances", proxyArgs)
	}
}

func TestGKEAdoptedDatabaseAndWorkloadExtras(t *testing.T) {
	reg := assembleGKE(t)
	webDB := ir.ServiceRef{Name: "web-db", Kind: ir.SchemaKindDB}
	webAPI := ir.ServiceRef{Name: "web-api", Kind: ir.SchemaKindAPI}
	s := &ir.Stack{
		Name:   "web-platform-stack",
		Deploy: []ir.ServiceRef{webAPI},
		Expose: []ir.DeployableRef{{Service: &webAPI}},
		Environments: []*ir.Environment{{
			Name:   "Staging",
			Target: gke.Target,
			Values: map[string]any{
				"project":   "acme-staging",
				"region":    "us-east1",
				"cluster":   "acme-staging-platform-cluster-1",
				"namespace": "acme-apps",
				"gateway": map[string]any{
					"name":      "acme-apps-gateway",
					"namespace": "acme-apps",
				},
			},
			Settings: []*ir.DeployableSettings{
				{
					Of: ir.DeployableRef{Service: &webDB},
					Values: map[string]any{
						"existingInstance": "acme-staging:us-east1:acme-staging-web-db",
						"existingDatabase": "web_db",
					},
				},
				{
					Of: ir.DeployableRef{Service: &webAPI},
					Values: map[string]any{
						"replicas":                 2,
						"cpu":                      "1000m",
						"memory":                   "1Gi",
						"ephemeralStorage":         "1Gi",
						"ephemeralStorageLimit":    "2Gi",
						"hostname":                 "staging.acme.example",
						"existingGsaEmail":         "sa-web-api@acme-staging.iam.gserviceaccount.com",
						"existingWorkloadIdentity": true,
						"podNameEnv":               "POD_NAME",
						"emptyDirVolumes": []any{
							map[string]any{"name": "tmp", "mountPath": "/tmp", "sizeLimit": "512Mi"},
						},
						"cloudSqlConnections": []any{
							map[string]any{"instance": "acme-staging:us-east1:acme-staging-web-db", "port": 5432},
							map[string]any{"instance": "acme-staging:us-east1:acme-staging-web-db-reader-1", "port": 5433},
						},
					},
				},
			},
		}},
	}
	services := []stack.Service{
		{Name: "web-db", Kind: ir.SchemaKindDB, Dialects: []string{registry.SQLDialectPostgres}},
		{
			Name:       "web-api",
			Kind:       ir.SchemaKindAPI,
			Language:   registry.APILanguageGo,
			AuthDB:     &webDB,
			Operations: []stack.Operation{{Name: "Health.check"}},
		},
	}
	env, err := stack.Resolve(reg, stack.Input{Stack: s, Services: services, Environment: "Staging"})
	if err != nil {
		t.Fatalf("Resolve(Staging): %v", err)
	}
	// Adopted Cloud SQL + adopted WI must emit zero Cloud SQL / GSA / IAM resources.
	for _, forbidden := range []string{
		"web-db.instance",
		"web-db.migrator",
		"web-db.database.web-db",
		"web-api.gsa",
		"web-api.workload-identity",
		"web-api.cloudsql-client.web-db",
		"web-api.database-user.web-db",
	} {
		if env.Resources.Resource(forbidden) != nil {
			t.Errorf("adopted DB+WI must not emit resource %s", forbidden)
		}
	}
	dep := env.Resources.Resource("web-api.deployment")
	if dep == nil {
		t.Fatal("missing web-api.deployment")
	}
	podSpec := dep.Properties["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	containers := podSpec["containers"].([]any)
	if len(containers) != 2 {
		t.Fatalf("expected 2 containers (web-api + cloud-sql-proxy), got %d", len(containers))
	}
	app := containers[0].(map[string]any)
	res := app["resources"].(map[string]any)
	if res["requests"].(map[string]any)["ephemeral-storage"] != "1Gi" {
		t.Fatalf("ephemeral-storage request = %v, want 1Gi", res["requests"].(map[string]any)["ephemeral-storage"])
	}
	if res["limits"].(map[string]any)["ephemeral-storage"] != "2Gi" {
		t.Fatalf("ephemeral-storage limit = %v, want 2Gi", res["limits"].(map[string]any)["ephemeral-storage"])
	}
	// Verify emptyDir volume + mount.
	vols := podSpec["volumes"].([]any)
	foundVol := false
	for _, raw := range vols {
		v := raw.(map[string]any)
		if v["name"] == "tmp" && v["emptyDir"].(map[string]any)["sizeLimit"] == "512Mi" {
			foundVol = true
		}
	}
	if !foundVol {
		t.Fatalf("expected emptyDir volume tmp (512Mi), got %v", vols)
	}
	// Verify podNameEnv downward API env var.
	foundPodName := false
	for _, raw := range app["env"].([]any) {
		e := raw.(map[string]any)
		if e["name"] == "POD_NAME" {
			if vf, ok := e["valueFrom"].(map[string]any); ok {
				if fr, ok := vf["fieldRef"].(map[string]any); ok && fr["fieldPath"] == "metadata.name" {
					foundPodName = true
				}
			}
		}
	}
	if !foundPodName {
		t.Fatalf("expected POD_NAME downward API fieldRef env var")
	}
	// Verify cloud-sql-proxy deduplicated acme-staging-web-db (appears once with ?port=5432, no duplicate unix socket).
	proxyArgs := containers[1].(map[string]any)["args"].([]any)
	joined := fmt.Sprint(proxyArgs)
	if strings.Count(joined, "acme-staging-web-db?") != 1 || strings.Contains(joined, "--unix-socket") {
		t.Fatalf("cloud-sql-proxy args should deduplicate TCP-bound adopted DB without unix socket, got: %v", proxyArgs)
	}
}
