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

func TestGKECronJobNativeSidecarAndSettings(t *testing.T) {
	reg := assembleGKE(t)
	maint := ir.ServiceRef{Name: "ingestion-maintenance", Kind: ir.SchemaKindAPI}
	s := &ir.Stack{
		Name:   "ingestion-maintenance-stack",
		Deploy: []ir.ServiceRef{maint},
		Environments: []*ir.Environment{{
			Name:   "Staging",
			Target: gke.Target,
			Values: map[string]any{
				"project":   "acme-staging",
				"region":    "us-east1",
				"cluster":   "acme-staging-cluster",
				"namespace": "acme-ingestion",
			},
			Settings: []*ir.DeployableSettings{
				{
					// Job-only API: disable the empty server Deployment.
					Of:     ir.DeployableRef{Service: &maint},
					Values: map[string]any{"disabled": true},
				},
				{
					Of: ir.DeployableRef{Service: &maint, Job: "IngestionLedgerSweep"},
					Values: map[string]any{
						"command":                    []any{"/usr/local/bin/acme-ingestion", "converge-plans"},
						"args":                       []any{"--retention-days", "90"},
						"concurrencyPolicy":          "Forbid",
						"activeDeadlineSeconds":      900,
						"backoffLimit":               1,
						"successfulJobsHistoryLimit": 3,
						"failedJobsHistoryLimit":     3,
						"existingGsaEmail":           "sa-ingestion-maintenance@acme-staging.iam.gserviceaccount.com",
						"existingWorkloadIdentity":   true,
						"cloudSqlConnections": []any{
							map[string]any{"instance": "acme-staging:us-east1:acme-staging-orch-db", "port": 5432},
						},
					},
				},
				{
					Of: ir.DeployableRef{Service: &maint, Job: "IngestionCoverageSweep"},
					Values: map[string]any{
						"disabled": true,
					},
				},
			},
		}},
	}
	services := []stack.Service{{
		Name:     "ingestion-maintenance",
		Kind:     ir.SchemaKindAPI,
		Language: registry.APILanguageGo,
		Jobs: []ir.Job{
			{Name: "IngestionLedgerSweep", Schedule: "* * * * *"},
			{Name: "IngestionCoverageSweep", Schedule: "*/30 * * * *"},
		},
	}}

	env, err := stack.Resolve(reg, stack.Input{Stack: s, Services: services, Environment: "Staging"})
	if err != nil {
		t.Fatalf("Resolve(Staging): %v", err)
	}

	// Disabled server and disabled job must emit zero resources.
	for _, forbidden := range []string{
		"ingestion-maintenance.deployment",
		"ingestion-maintenance.service",
		"ingestion-maintenance.account",
		"ingestion-maintenance.ingress",
		"ingestion-maintenance-ingestion-coverage-sweep.cronjob",
		"ingestion-maintenance-ingestion-coverage-sweep.account",
	} {
		if env.Resources.Resource(forbidden) != nil {
			t.Errorf("disabled deployable must not emit resource %s", forbidden)
		}
	}

	cj := env.Resources.Resource("ingestion-maintenance-ingestion-ledger-sweep.cronjob")
	if cj == nil {
		t.Fatal("missing ledger-sweep cronjob resource")
	}
	spec := cj.Properties["spec"].(map[string]any)
	if spec["schedule"] != "* * * * *" || spec["suspend"] != false {
		t.Fatalf("schedule/suspend = %v/%v, want '* * * * *'/false", spec["schedule"], spec["suspend"])
	}
	if spec["concurrencyPolicy"] != "Forbid" {
		t.Fatalf("concurrencyPolicy = %v, want Forbid", spec["concurrencyPolicy"])
	}
	if fmt.Sprint(spec["successfulJobsHistoryLimit"]) != "3" || fmt.Sprint(spec["failedJobsHistoryLimit"]) != "3" {
		t.Fatalf("history limits = %v/%v, want 3/3", spec["successfulJobsHistoryLimit"], spec["failedJobsHistoryLimit"])
	}
	jobSpec := spec["jobTemplate"].(map[string]any)["spec"].(map[string]any)
	if fmt.Sprint(jobSpec["activeDeadlineSeconds"]) != "900" || fmt.Sprint(jobSpec["backoffLimit"]) != "1" {
		t.Fatalf("activeDeadlineSeconds/backoffLimit = %v/%v, want 900/1", jobSpec["activeDeadlineSeconds"], jobSpec["backoffLimit"])
	}
	podSpec := jobSpec["template"].(map[string]any)["spec"].(map[string]any)

	// Main container carries command and args overrides, and NO regular cloud-sql-proxy sidecar.
	containers := podSpec["containers"].([]any)
	if len(containers) != 1 {
		t.Fatalf("CronJob containers len = %d, want 1 (cloud-sql-proxy must be native initContainer sidecar)", len(containers))
	}
	mainC := containers[0].(map[string]any)
	if fmt.Sprint(mainC["command"]) != "[/usr/local/bin/acme-ingestion converge-plans]" {
		t.Fatalf("command = %v", mainC["command"])
	}
	if fmt.Sprint(mainC["args"]) != "[--retention-days 90]" {
		t.Fatalf("args = %v", mainC["args"])
	}

	// Native sidecar initContainer with restartPolicy: Always.
	inits, ok := podSpec["initContainers"].([]any)
	if !ok || len(inits) != 1 {
		t.Fatalf("expected 1 native sidecar initContainer, got %v", podSpec["initContainers"])
	}
	proxy := inits[0].(map[string]any)
	if proxy["name"] != "cloud-sql-proxy" || proxy["restartPolicy"] != "Always" {
		t.Fatalf("initContainer = %+v, want cloud-sql-proxy with restartPolicy=Always", proxy)
	}
}

func TestGKEDisabledWorkloadSuppressesResourcesAndConnectors(t *testing.T) {
	reg := assembleGKE(t)
	db := ir.ServiceRef{Name: "app-db", Kind: ir.SchemaKindDB}
	bucket := ir.ServiceRef{Name: "app-files", Kind: ir.SchemaKindBucket}
	apiA := ir.ServiceRef{Name: "api-a", Kind: ir.SchemaKindAPI}
	apiB := ir.ServiceRef{Name: "api-b", Kind: ir.SchemaKindAPI}

	s := &ir.Stack{
		Name:   "gating-stack",
		Deploy: []ir.ServiceRef{apiA, apiB},
		Environments: []*ir.Environment{{
			Name:   "Prod",
			Target: gke.Target,
			Values: map[string]any{
				"project":   "acme-prod",
				"region":    "us-east1",
				"cluster":   "acme-prod-cluster",
				"namespace": "acme-apps",
			},
			Settings: []*ir.DeployableSettings{
				{Of: ir.DeployableRef{Service: &apiA}, Values: map[string]any{"disabled": true}},
			},
		}},
	}
	services := []stack.Service{
		{Name: "app-db", Kind: ir.SchemaKindDB, Dialects: []string{registry.SQLDialectPostgres}},
		{Name: "app-files", Kind: ir.SchemaKindBucket},
		{
			Name:         "api-a",
			Kind:         ir.SchemaKindAPI,
			Language:     registry.APILanguageGo,
			Dependencies: []ir.ServiceRef{db},
			Buckets:      []ir.ServiceRef{bucket},
			Calls:        []ir.ServiceRef{apiB},
			Operations:   []stack.Operation{{Name: "A.get"}},
		},
		{
			Name:       "api-b",
			Kind:       ir.SchemaKindAPI,
			Language:   registry.APILanguageGo,
			Operations: []stack.Operation{{Name: "B.get"}},
		},
	}

	env, err := stack.Resolve(reg, stack.Input{Stack: s, Services: services, Environment: "Prod"})
	if err != nil {
		t.Fatalf("Resolve(Prod): %v", err)
	}
	for _, r := range env.Resources.Resources {
		if strings.HasPrefix(r.ID, "api-a.") {
			t.Errorf("disabled api-a must not emit resource or connector %s", r.ID)
		}
	}
	if env.Resources.Resource("api-b.deployment") == nil {
		t.Fatal("enabled api-b must still emit api-b.deployment")
	}
}

func TestGKEInClusterProviderAndExactPathTimeout(t *testing.T) {
	reg := assembleGKE(t)
	api := ir.ServiceRef{Name: "web-api", Kind: ir.SchemaKindAPI}
	s := &ir.Stack{
		Name:   "web-stack",
		Deploy: []ir.ServiceRef{api},
		Expose: []ir.DeployableRef{{Service: &api}},
		Environments: []*ir.Environment{{
			Name:   "Staging",
			Target: gke.Target,
			Values: map[string]any{
				"project":   "acme-staging",
				"region":    "us-east1",
				"cluster":   "acme-staging-cluster",
				"namespace": "acme-apps",
				"inCluster": true,
				"gateway":   map[string]any{"name": "acme-gw", "namespace": "acme-apps"},
			},
			Settings: []*ir.DeployableSettings{{
				Of: ir.DeployableRef{Service: &api},
				Values: map[string]any{
					"hostname":          "app.staging.acme.example",
					"exactPaths":        []any{"/api/auth/login", "/api/acme/realtime"},
					"pathPrefixes":      []any{"/api/v1"},
					"backendTimeoutSec": 3600,
				},
			}},
		}},
	}
	services := []stack.Service{{
		Name:       "web-api",
		Kind:       ir.SchemaKindAPI,
		Language:   registry.APILanguageGo,
		Operations: []stack.Operation{{Name: "Health.check"}},
	}}

	env, err := stack.Resolve(reg, stack.Input{Stack: s, Services: services, Environment: "Staging"})
	if err != nil {
		t.Fatalf("Resolve(Staging): %v", err)
	}

	// inCluster: true omits kubeContext and sets namespace on gke.provider.
	prov := env.Resources.Resource("gke.provider")
	if prov == nil {
		t.Fatal("missing gke.provider")
	}
	if _, hasContext := prov.Properties["context"]; hasContext {
		t.Fatalf("inCluster=true must omit provider context, got %v", prov.Properties["context"])
	}
	if prov.Properties["namespace"] != "acme-apps" {
		t.Fatalf("provider namespace = %v, want acme-apps", prov.Properties["namespace"])
	}

	// HTTPRoute includes both Exact and PathPrefix matches.
	route := env.Resources.Resource("web-api.httproute")
	routeObj := route.Properties["objs"].([]any)[0].(map[string]any)
	matches := routeObj["spec"].(map[string]any)["rules"].([]any)[0].(map[string]any)["matches"].([]any)
	if len(matches) != 3 {
		t.Fatalf("matches len = %d, want 3 (2 Exact + 1 PathPrefix): %v", len(matches), matches)
	}
	m0 := matches[0].(map[string]any)["path"].(map[string]any)
	m1 := matches[1].(map[string]any)["path"].(map[string]any)
	m2 := matches[2].(map[string]any)["path"].(map[string]any)
	if m0["type"] != "Exact" || m0["value"] != "/api/auth/login" ||
		m1["type"] != "Exact" || m1["value"] != "/api/acme/realtime" ||
		m2["type"] != "PathPrefix" || m2["value"] != "/api/v1" {
		t.Fatalf("unexpected matches: %v", matches)
	}

	// GCPBackendPolicy is emitted with timeoutSec even when securityPolicy is omitted.
	bp := env.Resources.Resource("web-api.backendpolicy")
	if bp == nil {
		t.Fatal("expected web-api.backendpolicy for backendTimeoutSec")
	}
	bpObj := bp.Properties["objs"].([]any)[0].(map[string]any)
	bpDef := bpObj["spec"].(map[string]any)["default"].(map[string]any)
	if fmt.Sprint(bpDef["timeoutSec"]) != "3600" {
		t.Fatalf("timeoutSec = %v, want 3600", bpDef["timeoutSec"])
	}
	if _, hasSec := bpDef["securityPolicy"]; hasSec {
		t.Fatalf("unexpected securityPolicy in %v", bpDef)
	}
}

func TestGKESidecarsProbesServicePortStrategyAndIngressRules(t *testing.T) {
	reg := assembleGKE(t)
	api := ir.ServiceRef{Name: "settings-api", Kind: ir.SchemaKindAPI}
	s := &ir.Stack{
		Name:   "settings-api-stack",
		Deploy: []ir.ServiceRef{api},
		Environments: []*ir.Environment{{
			Name:   "Staging",
			Target: gke.Target,
			Values: map[string]any{
				"project":   "acme-staging",
				"region":    "us-east1",
				"cluster":   "acme-staging-cluster",
				"namespace": "settings-api",
			},
			Settings: []*ir.DeployableSettings{{
				Of: ir.DeployableRef{Service: &api},
				Values: map[string]any{
					"strategy":      "Recreate",
					"replicas":      1,
					"port":          8098,
					"servicePort":   8098,
					"readinessPath": "/api/ready",
					"livenessPath":  "/api/health",
					"emptyDirVolumes": []any{
						map[string]any{"name": "tmp", "mountPath": "/tmp"},
						map[string]any{"name": "tls-proxy-cache"},
					},
					"configMapVolumes": []any{
						map[string]any{"name": "settings-secrets", "configMapName": "settings-api-secrets", "mountPath": "/etc/settings-api/secrets"},
						map[string]any{"name": "oauth2-proxy-config", "configMapName": "settings-api-oauth2-proxy-config"},
						map[string]any{"name": "tls-proxy-config", "configMapName": "settings-api-tls-proxy-config"},
					},
					"secretVolumes": []any{
						map[string]any{"name": "tls-certs", "secretName": "settings-api-tls"},
					},
					"extraContainers": []any{
						map[string]any{
							"name":  "oauth2-proxy",
							"image": "quay.io/oauth2-proxy/oauth2-proxy:v7.6.0",
							"args":  []any{"--config=/etc/oauth2-proxy/oauth2-proxy.cfg"},
							"ports": []any{map[string]any{"name": "staff", "containerPort": 4180}},
							"cpu":   "10m", "cpuLimit": "100m", "memory": "32Mi", "memoryLimit": "64Mi",
							"existingSecrets": []any{
								map[string]any{"env": "OAUTH2_PROXY_CLIENT_ID", "name": "settings-api-oauth2-proxy", "key": "client-id"},
							},
							"volumeMounts": []any{
								map[string]any{"name": "oauth2-proxy-config", "mountPath": "/etc/oauth2-proxy", "readOnly": true},
							},
							"readinessPath": "/ping",
							"livenessPath":  "/ping",
						},
						map[string]any{
							"name":  "tls-proxy",
							"image": "nginxinc/nginx-unprivileged:1.25-alpine",
							"ports": []any{map[string]any{"name": "https", "containerPort": 8443, "servicePort": 443}},
							"volumeMounts": []any{
								map[string]any{"name": "tls-certs", "mountPath": "/etc/nginx/ssl", "readOnly": true},
								map[string]any{"name": "tls-proxy-config", "mountPath": "/etc/nginx/nginx.conf", "subPath": "nginx.conf", "readOnly": true},
								map[string]any{"name": "tls-proxy-cache", "mountPath": "/var/cache/nginx"},
							},
							"tcpProbePort": "https",
						},
					},
					"ingressRules": []any{
						map[string]any{
							"from":  []any{map[string]any{"namespace": "acme-apps", "podNames": []any{"web-api", "query-layer"}}},
							"ports": []any{8098},
						},
						map[string]any{
							"from":  []any{map[string]any{"namespace": "vpn-gateway"}},
							"ports": []any{8098, 8443},
						},
						map[string]any{
							"from": []any{map[string]any{"namespace": "kube-system", "podLabels": map[string]any{"k8s-app": "kube-dns"}}},
						},
					},
				},
			}},
		}},
	}
	services := []stack.Service{
		{Name: "settings-api", Kind: ir.SchemaKindAPI, Language: registry.APILanguageTypeScript, Operations: []stack.Operation{{Name: "Settings.get"}}},
	}
	env, err := stack.Resolve(reg, stack.Input{Stack: s, Services: services, Environment: "Staging"})
	if err != nil {
		t.Fatalf("Resolve(Staging): %v", err)
	}

	// Deployment strategy, probes, volumes, and 3 containers.
	dep := env.Resources.Resource("settings-api.deployment")
	if dep == nil {
		t.Fatal("missing settings-api.deployment")
	}
	dspec := dep.Properties["spec"].(map[string]any)
	if strat, ok := dspec["strategy"].(map[string]any); !ok || strat["type"] != "Recreate" {
		t.Fatalf("strategy = %v, want Recreate", dspec["strategy"])
	}
	pspec := dspec["template"].(map[string]any)["spec"].(map[string]any)
	containers := pspec["containers"].([]any)
	if len(containers) != 3 {
		t.Fatalf("containers len = %d, want 3 (main + oauth2-proxy + tls-proxy)", len(containers))
	}
	mainC := containers[0].(map[string]any)
	if mainC["readinessProbe"].(map[string]any)["httpGet"].(map[string]any)["path"] != "/api/ready" {
		t.Fatalf("readinessProbe = %v", mainC["readinessProbe"])
	}
	if mainC["livenessProbe"].(map[string]any)["httpGet"].(map[string]any)["path"] != "/api/health" {
		t.Fatalf("livenessProbe = %v", mainC["livenessProbe"])
	}
	mainMounts := mainC["volumeMounts"].([]any)
	if len(mainMounts) != 2 {
		t.Fatalf("main volumeMounts len = %d, want 2 (/tmp + /etc/settings-api/secrets): %v", len(mainMounts), mainMounts)
	}
	vols := pspec["volumes"].([]any)
	if len(vols) != 6 {
		t.Fatalf("pod volumes len = %d, want 6: %v", len(vols), vols)
	}
	tlsC := containers[2].(map[string]any)
	if tlsC["name"] != "tls-proxy" || tlsC["readinessProbe"].(map[string]any)["tcpSocket"].(map[string]any)["port"] != "https" {
		t.Fatalf("tls-proxy container = %+v", tlsC)
	}

	// Service exposes explicit primary port 8098 and sidecar port 443 -> https.
	svc := env.Resources.Resource("settings-api.service")
	ports := svc.Properties["spec"].(map[string]any)["ports"].([]any)
	if len(ports) != 2 {
		t.Fatalf("service ports len = %d, want 2 (8098 + 443): %v", len(ports), ports)
	}
	if fmt.Sprint(ports[0].(map[string]any)["port"]) != "8098" || fmt.Sprint(ports[1].(map[string]any)["port"]) != "443" {
		t.Fatalf("service ports = %v", ports)
	}
	if gotAddr := env.Deployable("settings-api").Address; gotAddr != "http://settings-api.settings-api.svc.cluster.local:8098" {
		t.Fatalf("service address = %v, want :8098", gotAddr)
	}

	// NetworkPolicy includes all 3 cross-namespace ingress rules.
	np := env.Resources.Resource("settings-api.ingress")
	rules := np.Properties["spec"].(map[string]any)["ingress"].([]any)
	if len(rules) != 3 {
		t.Fatalf("ingress rules len = %d, want 3: %v", len(rules), rules)
	}
}

func TestGKEWorkloadDeduplicatesEnvAndExistingSecretsOverrideBindingSecret(t *testing.T) {
	reg := assembleGKE(t)
	api := ir.ServiceRef{Name: "settings-api", Kind: ir.SchemaKindAPI}
	s := &ir.Stack{
		Name:   "settings-api-stack",
		Deploy: []ir.ServiceRef{api},
		Environments: []*ir.Environment{{
			Name:   "Staging",
			Target: gke.Target,
			Values: map[string]any{
				"project":   "acme-staging",
				"region":    "us-east1",
				"cluster":   "acme-staging-cluster",
				"namespace": "settings-api",
			},
			Settings: []*ir.DeployableSettings{{
				Of: ir.DeployableRef{Service: &api},
				Env: map[string]ir.EnvValue{
					"PORT": {Value: 8098},
				},
				Values: map[string]any{
					"port": 8098,
					"existingSecrets": []any{
						map[string]any{
							"env":      "JWT_PRIVATE_KEY",
							"name":     "settings-api-jwt",
							"key":      "private-key",
							"optional": true,
						},
					},
				},
			}},
		}},
	}
	services := []stack.Service{{
		Name:       "settings-api",
		Kind:       ir.SchemaKindAPI,
		Language:   registry.APILanguageTypeScript,
		Operations: []stack.Operation{{Name: "Health.check"}},
		Config: &stack.Config{
			Type: "SettingsApiConfig",
			Fields: []stack.ConfigField{
				{Name: "PORT"},
				{Name: "JWT_PRIVATE_KEY", Secret: true},
			},
		},
	}}
	env, err := stack.Resolve(reg, stack.Input{Stack: s, Services: services, Environment: "Staging"})
	if err != nil {
		t.Fatalf("Resolve(Staging): %v", err)
	}
	dep := env.Resources.Resource("settings-api.deployment")
	mainC := dep.Properties["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	envs := mainC["env"].([]any)
	seen := map[string]map[string]any{}
	for _, raw := range envs {
		m := raw.(map[string]any)
		name := m["name"].(string)
		if _, dup := seen[name]; dup {
			t.Fatalf("duplicate env var %q in container env: %v", name, envs)
		}
		seen[name] = m
	}
	jwtEnv, ok := seen["JWT_PRIVATE_KEY"]
	if !ok {
		t.Fatalf("missing JWT_PRIVATE_KEY env var: %v", envs)
	}
	ref := jwtEnv["valueFrom"].(map[string]any)["secretKeyRef"].(map[string]any)
	if ref["name"] != "settings-api-jwt" || ref["key"] != "private-key" {
		t.Fatalf("JWT_PRIVATE_KEY secretKeyRef = %v, want settings-api-jwt/private-key", ref)
	}
}

func TestGKEConfigMapsHostAliasesEgressSidecarUserAndKubernetesSecretsMode(t *testing.T) {
	reg := assembleGKE(t)
	api := ir.ServiceRef{Name: "catalog-api", Kind: ir.SchemaKindAPI}
	makeStack := func(tlsCfg string) *ir.Stack {
		return &ir.Stack{
			Name:   "catalog-stack",
			Deploy: []ir.ServiceRef{api},
			Environments: []*ir.Environment{{
				Name:   "Staging",
				Target: gke.Target,
				Values: map[string]any{
					"project":     "acme-staging",
					"region":      "us-east1",
					"cluster":     "acme-staging-cluster",
					"namespace":   "acme-apps",
					"secretsMode": "kubernetes",
				},
				Settings: []*ir.DeployableSettings{{
					Of: ir.DeployableRef{Service: &api},
					Values: map[string]any{
						"port": 8080,
						"extraEnv": map[string]any{
							"APP_DB_URL": "postgres://sa-app@127.0.0.1:5432/app_db?sslmode=disable",
						},
						"existingSecrets": []any{
							map[string]any{
								"env":  "JWT_PRIVATE_KEY",
								"name": "catalog-api-jwt",
								"key":  "private-key",
							},
						},
						"configMaps": []any{
							map[string]any{
								"name": "catalog-api-tls-config",
								"data": map[string]any{
									"proxy.conf": tlsCfg,
								},
							},
							map[string]any{
								"name":   "catalog-api-auth-config",
								"labels": map[string]any{"app.kubernetes.io/component": "auth-proxy"},
								"data": map[string]any{
									"auth.cfg": "provider = \"oidc\"\n",
								},
							},
						},
						"extraContainers": []any{
							map[string]any{
								"name":       "tls-proxy",
								"image":      "nginxinc/nginx-unprivileged:1.25-alpine",
								"runAsUser":  101,
								"runAsGroup": 101,
							},
						},
						"hostAliases": []any{
							map[string]any{
								"ip":        "199.36.153.8",
								"hostnames": []any{"storage.googleapis.com", "secretmanager.googleapis.com"},
							},
						},
						"egressRules": []any{
							map[string]any{
								"to": []any{
									map[string]any{"cidr": "169.254.169.254/32"},
								},
								"ports": []any{
									map[string]any{"port": 80, "protocol": "TCP"},
								},
							},
							map[string]any{
								"to": []any{
									map[string]any{"namespace": "telemetry-system", "podLabels": map[string]any{"app.kubernetes.io/name": "otel-collector"}},
								},
								"ports": []any{
									map[string]any{"port": 4318},
								},
							},
							map[string]any{
								"ports": []any{
									map[string]any{"port": 53, "protocol": "UDP"},
									map[string]any{"port": 53, "protocol": "TCP"},
								},
							},
						},
					},
				}},
			}},
		}
	}
	services := []stack.Service{{
		Name:       "catalog-api",
		Kind:       ir.SchemaKindAPI,
		Language:   registry.APILanguageTypeScript,
		Operations: []stack.Operation{{Name: "Health.check"}},
		Config: &stack.Config{
			Type: "CatalogApiConfig",
			Fields: []stack.ConfigField{
				{Name: "JWT_PRIVATE_KEY", Secret: true},
				{Name: "OPTIONAL_UNBOUND_SECRET", Secret: true},
				{Name: "APP_DB_URL", Secret: true},
			},
		},
	}}

	env1, err := stack.Resolve(reg, stack.Input{Stack: makeStack(":443 { respond 200 }"), Services: services, Environment: "Staging"})
	if err != nil {
		t.Fatalf("Resolve(env1): %v", err)
	}
	env2, err := stack.Resolve(reg, stack.Input{Stack: makeStack(":443 { respond 204 }"), Services: services, Environment: "Staging"})
	if err != nil {
		t.Fatalf("Resolve(env2): %v", err)
	}

	// Inline ConfigMaps emitted with exact names, data, and merged labels.
	cmTLS := env1.Resources.Resource("catalog-api.configmap.catalog-api-tls-config")
	cmAuth := env1.Resources.Resource("catalog-api.configmap.catalog-api-auth-config")
	if cmTLS == nil || cmTLS.Type != gke.TypeConfigMap {
		t.Fatalf("missing inline TLS ConfigMap: %+v", cmTLS)
	}
	if cmAuth == nil || cmAuth.Type != gke.TypeConfigMap {
		t.Fatalf("missing inline auth ConfigMap: %+v", cmAuth)
	}
	if cmAuth.Properties["metadata"].(map[string]any)["labels"].(map[string]any)["app.kubernetes.io/component"] != "auth-proxy" {
		t.Fatalf("expected custom label on inline ConfigMap: %+v", cmAuth.Properties["metadata"])
	}

	// Deployment depends on inline ConfigMaps and carries deterministic checksum annotation that changes when data changes.
	dep1 := env1.Resources.Resource("catalog-api.deployment")
	dep2 := env2.Resources.Resource("catalog-api.deployment")
	if !strings.Contains(fmt.Sprint(dep1.DependsOn), "catalog-api.configmap.catalog-api-tls-config") {
		t.Fatalf("deployment DependsOn = %v, want inline ConfigMap dependency", dep1.DependsOn)
	}
	tpl1 := dep1.Properties["spec"].(map[string]any)["template"].(map[string]any)
	tpl2 := dep2.Properties["spec"].(map[string]any)["template"].(map[string]any)
	sum1, _ := tpl1["metadata"].(map[string]any)["annotations"].(map[string]any)["superschematic.dev/configmap-checksum"].(string)
	sum2, _ := tpl2["metadata"].(map[string]any)["annotations"].(map[string]any)["superschematic.dev/configmap-checksum"].(string)
	if len(sum1) != 64 || len(sum2) != 64 || sum1 == sum2 {
		t.Fatalf("configmap checksums = %q vs %q, want distinct 64-hex SHA-256 values", sum1, sum2)
	}

	// hostAliases present on pod spec.
	pspec := tpl1["spec"].(map[string]any)
	aliases, ok := pspec["hostAliases"].([]any)
	if !ok || len(aliases) != 1 || aliases[0].(map[string]any)["ip"] != "199.36.153.8" {
		t.Fatalf("hostAliases = %v, want 199.36.153.8", pspec["hostAliases"])
	}

	// Sidecar runAsUser/runAsGroup override preserved on container securityContext.
	scSec := pspec["containers"].([]any)[1].(map[string]any)["securityContext"].(map[string]any)
	if fmt.Sprint(scSec["runAsUser"]) != "101" || fmt.Sprint(scSec["runAsGroup"]) != "101" {
		t.Fatalf("sidecar securityContext = %v, want runAsUser=101 runAsGroup=101", scSec)
	}

	// secretsMode: "kubernetes" skips unbound BindingSecret, keeps existingSecrets and extraEnv.
	mainC := pspec["containers"].([]any)[0].(map[string]any)
	envByName := map[string]map[string]any{}
	for _, raw := range mainC["env"].([]any) {
		m := raw.(map[string]any)
		envByName[m["name"].(string)] = m
	}
	if _, leaked := envByName["OPTIONAL_UNBOUND_SECRET"]; leaked {
		t.Fatalf("secretsMode=kubernetes must skip unbound secret OPTIONAL_UNBOUND_SECRET, got %v", envByName["OPTIONAL_UNBOUND_SECRET"])
	}
	if got := envByName["APP_DB_URL"]["value"]; got != "postgres://sa-app@127.0.0.1:5432/app_db?sslmode=disable" {
		t.Fatalf("extraEnv APP_DB_URL = %v", got)
	}
	if got := envByName["JWT_PRIVATE_KEY"]["valueFrom"].(map[string]any)["secretKeyRef"].(map[string]any)["name"]; got != "catalog-api-jwt" {
		t.Fatalf("existingSecrets JWT_PRIVATE_KEY = %v", got)
	}

	// NetworkPolicy includes Egress policyType and all 3 egress rules.
	np := env1.Resources.Resource("catalog-api.ingress")
	npSpec := np.Properties["spec"].(map[string]any)
	if fmt.Sprint(npSpec["policyTypes"]) != "[Ingress Egress]" {
		t.Fatalf("policyTypes = %v, want [Ingress Egress]", npSpec["policyTypes"])
	}
	egress := npSpec["egress"].([]any)
	if len(egress) != 3 {
		t.Fatalf("egress rules len = %d, want 3: %v", len(egress), egress)
	}
	r0 := egress[0].(map[string]any)
	if r0["to"].([]any)[0].(map[string]any)["ipBlock"].(map[string]any)["cidr"] != "169.254.169.254/32" {
		t.Fatalf("egress[0] = %v", r0)
	}
	r2 := egress[2].(map[string]any)
	if _, hasTo := r2["to"]; hasTo || len(r2["ports"].([]any)) != 2 {
		t.Fatalf("egress[2] (DNS) = %v", r2)
	}
}

func TestGKEWorkloadImageAndResourceNameOverrides(t *testing.T) {
	reg := assembleGKE(t)
	api := ir.ServiceRef{Name: "billing-worker", Kind: ir.SchemaKindAPI}
	s := &ir.Stack{
		Name:   "workers-stack",
		Deploy: []ir.ServiceRef{api},
		Expose: []ir.DeployableRef{{Service: &api}},
		Environments: []*ir.Environment{{
			Name:   "Staging",
			Target: gke.Target,
			Values: map[string]any{
				"project":         "acme-staging",
				"region":          "us-east1",
				"cluster":         "acme-staging-cluster",
				"namespace":       "acme-apps",
				"imageRepository": "gcr.io/acme-registry",
				"gateway": map[string]any{
					"name":      "acme-gateway",
					"namespace": "acme-apps",
				},
			},
			Settings: []*ir.DeployableSettings{
				{
					Of: ir.DeployableRef{Service: &api},
					Values: map[string]any{
						"image":        "gcr.io/acme-registry/shared-api",
						"resourceName": "acme-apps-billing-worker",
						"port":         8090,
						"servicePort":  8090,
						"hostname":     "billing.staging.acme.example",
					},
				},
				{
					Of: ir.DeployableRef{Service: &api, Job: "ReconcileSweep"},
					Values: map[string]any{
						"image":        "us-east1-docker.pkg.dev/acme-registry/jobs/staging",
						"resourceName": "acme-reconcile-sweep",
						"schedule":     "*/15 * * * *",
					},
				},
			},
		}},
	}
	services := []stack.Service{{
		Name:       "billing-worker",
		Kind:       ir.SchemaKindAPI,
		Language:   registry.APILanguageGo,
		Operations: []stack.Operation{{Name: "Billing.ping"}},
		Jobs:       []ir.Job{{Name: "ReconcileSweep", Schedule: "0 * * * *"}},
	}}

	env, err := stack.Resolve(reg, stack.Input{Stack: s, Services: services, Environment: "Staging"})
	if err != nil {
		t.Fatalf("Resolve(Staging): %v", err)
	}

	// Deployment, Service, ServiceAccount, HTTPRoute, and serviceAddress use resourceName override.
	dep := env.Resources.Resource("billing-worker.deployment")
	if dep == nil {
		t.Fatal("missing billing-worker.deployment")
	}
	if got := dep.Properties["metadata"].(map[string]any)["name"]; got != "acme-apps-billing-worker" {
		t.Fatalf("deployment metadata.name = %v, want acme-apps-billing-worker", got)
	}
	c0 := dep.Properties["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	if got := c0["image"]; got != "gcr.io/acme-registry/shared-api" {
		t.Fatalf("deployment container image = %v, want gcr.io/acme-registry/shared-api", got)
	}

	svc := env.Resources.Resource("billing-worker.service")
	if got := svc.Properties["metadata"].(map[string]any)["name"]; got != "acme-apps-billing-worker" {
		t.Fatalf("service metadata.name = %v, want acme-apps-billing-worker", got)
	}
	if got := env.Deployable("billing-worker").Address; got != "http://acme-apps-billing-worker.acme-apps.svc.cluster.local:8090" {
		t.Fatalf("serviceAddress = %v, want acme-apps-billing-worker:8090", got)
	}

	route := env.Resources.Resource("billing-worker.httproute")
	routeObj := route.Properties["objs"].([]any)[0].(map[string]any)
	if got := routeObj["metadata"].(map[string]any)["name"]; got != "acme-apps-billing-worker-route" {
		t.Fatalf("HTTPRoute name = %v, want acme-apps-billing-worker-route", got)
	}

	// CronJob uses both image and resourceName overrides.
	cj := env.Resources.Resource("billing-worker-reconcile-sweep.cronjob")
	if cj == nil {
		t.Fatal("missing billing-worker-reconcile-sweep.cronjob")
	}
	if got := cj.Properties["metadata"].(map[string]any)["name"]; got != "acme-reconcile-sweep" {
		t.Fatalf("cronjob metadata.name = %v, want acme-reconcile-sweep", got)
	}
	cjC0 := cj.Properties["spec"].(map[string]any)["jobTemplate"].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	if got := cjC0["image"]; got != "us-east1-docker.pkg.dev/acme-registry/jobs/staging" {
		t.Fatalf("cronjob container image = %v, want us-east1-docker.pkg.dev/acme-registry/jobs/staging", got)
	}
}

func TestGKEAppNameServiceAccountAndNetworkPolicyOverrides(t *testing.T) {
	reg := assembleGKE(t)
	svcRef := ir.ServiceRef{Name: "billing-api", Kind: ir.SchemaKindAPI}
	st := &ir.Stack{
		Name:   "billing-stack",
		Deploy: []ir.ServiceRef{svcRef},
		Expose: []ir.DeployableRef{{Service: &svcRef}},
		Environments: []*ir.Environment{{
			Name:   "Staging",
			Target: gke.Target,
			Values: map[string]any{
				"project":           "acme-staging",
				"region":            "us-east1",
				"cluster":           "acme-staging-cluster",
				"namespace":         "acme-apps",
				"imageRepository":   "gcr.io/acme-registry",
				"cloudSqlMode":      "proxy",
				"cloudSqlPrivateIp": true,
				"secretsMode":       "kubernetes",
				"gateway":           map[string]any{"name": "acme-gateway", "namespace": "acme-apps"},
			},
			Settings: []*ir.DeployableSettings{
				{
					Of: ir.DeployableRef{Service: &svcRef},
					Values: map[string]any{
						"resourceName":             "acme-apps-billing-api",
						"appName":                  "billing-api",
						"serviceAccountName":       "billing-api",
						"existingGsaEmail":         "sa-billing@acme-staging.iam.gserviceaccount.com",
						"existingWorkloadIdentity": true,
						"port":                     8093,
						"servicePort":              8093,
						"hostname":                 "billing.staging.example.com",
						"cloudSqlConnections":      []any{map[string]any{"instance": "acme-staging:us-east1:acme-db", "port": 5432}},
						"ingressRules": []any{
							map[string]any{
								"from": []any{
									map[string]any{"cidr": "130.211.0.0/22"},
									map[string]any{"cidr": "35.191.0.0/16"},
								},
								"ports": []any{8093},
							},
						},
					},
				},
				{
					Of: ir.DeployableRef{Service: &svcRef, Job: "CleanupSweep"},
					Values: map[string]any{
						"resourceName":             "acme-cleanup-sweep",
						"appName":                  "cleanup-sweep",
						"serviceAccountName":       "shared-jobs",
						"existingServiceAccount":   true,
						"existingGsaEmail":         "sa-jobs@acme-staging.iam.gserviceaccount.com",
						"existingWorkloadIdentity": true,
						"cloudSqlConnections":      []any{map[string]any{"instance": "acme-staging:us-east1:acme-db", "port": 5433}},
						"ingressRules": []any{
							map[string]any{
								"from": []any{
									map[string]any{"namespace": "kube-system", "podLabels": map[string]any{"k8s-app": "kube-dns"}},
								},
							},
						},
					},
				},
			},
		}},
	}
	services := []stack.Service{{
		Name:       "billing-api",
		Kind:       ir.SchemaKindAPI,
		Language:   registry.APILanguageGo,
		Operations: []stack.Operation{{Name: "Billing.ping"}},
		Jobs:       []ir.Job{{Name: "CleanupSweep", Schedule: "*/30 * * * *"}},
	}}

	env, err := stack.Resolve(reg, stack.Input{Stack: st, Services: services, Environment: "Staging"})
	if err != nil {
		t.Fatalf("stack.Resolve: %v", err)
	}

	// Deployment uses resourceName for metadata.name, appName for app.kubernetes.io/name label/selector, and serviceAccountName for KSA.
	dep := env.Resources.Resource("billing-api.deployment")
	if dep == nil {
		t.Fatal("missing billing-api.deployment")
	}
	if got := dep.Properties["metadata"].(map[string]any)["name"]; got != "acme-apps-billing-api" {
		t.Fatalf("deployment metadata.name = %v, want acme-apps-billing-api", got)
	}
	sel := dep.Properties["spec"].(map[string]any)["selector"].(map[string]any)["matchLabels"].(map[string]any)
	if got := sel["app.kubernetes.io/name"]; got != "billing-api" {
		t.Fatalf("deployment selector app.kubernetes.io/name = %v, want billing-api", got)
	}
	ksa := env.Resources.Resource("billing-api.account")
	if ksa == nil || ksa.Properties["metadata"].(map[string]any)["name"] != "billing-api" {
		t.Fatalf("expected KSA named billing-api, got %+v", ksa)
	}
	// cloudSqlPrivateIp passes --private-ip to cloud-sql-proxy.
	containers := dep.Properties["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
	proxyArgs := fmt.Sprint(containers[1].(map[string]any)["args"])
	if !strings.Contains(proxyArgs, "--private-ip") {
		t.Fatalf("deployment cloud-sql-proxy args = %s, want --private-ip", proxyArgs)
	}
	// Exposed deployment with explicit ingressRules replaces allow-all {} and supports CIDR ipBlock.
	np := env.Resources.Resource("billing-api.ingress")
	ingressList := np.Properties["spec"].(map[string]any)["ingress"].([]any)
	if len(ingressList) != 1 {
		t.Fatalf("expected 1 explicit ingress rule (no allow-all {}), got %d: %+v", len(ingressList), ingressList)
	}
	fromPeers := ingressList[0].(map[string]any)["from"].([]any)
	if got := fromPeers[0].(map[string]any)["ipBlock"].(map[string]any)["cidr"]; got != "130.211.0.0/22" {
		t.Fatalf("ingress peer cidr = %v, want 130.211.0.0/22", got)
	}

	// CronJob with existingServiceAccount omits ServiceAccount creation, references shared-jobs directly, emits native sidecar with --private-ip + startupProbe, and emits NetworkPolicy.
	if sa := env.Resources.Resource("billing-api-cleanup-sweep.account"); sa != nil {
		t.Fatalf("existingServiceAccount=true must not emit ServiceAccount resource, got %+v", sa)
	}
	cj := env.Resources.Resource("billing-api-cleanup-sweep.cronjob")
	if cj == nil {
		t.Fatal("missing billing-api-cleanup-sweep.cronjob")
	}
	cjPodSpec := cj.Properties["spec"].(map[string]any)["jobTemplate"].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	if got := cjPodSpec["serviceAccountName"]; got != "shared-jobs" {
		t.Fatalf("cronjob serviceAccountName = %v, want shared-jobs", got)
	}
	cjInit := cjPodSpec["initContainers"].([]any)[0].(map[string]any)
	if !strings.Contains(fmt.Sprint(cjInit["args"]), "--private-ip") || !strings.Contains(fmt.Sprint(cjInit["args"]), "--health-check") {
		t.Fatalf("cronjob cloud-sql-proxy args = %v, want --private-ip and --health-check", cjInit["args"])
	}
	if cjInit["startupProbe"] == nil {
		t.Fatal("cronjob native sidecar cloud-sql-proxy missing startupProbe")
	}
	cjNP := env.Resources.Resource("billing-api-cleanup-sweep.ingress")
	if cjNP == nil {
		t.Fatal("expected NetworkPolicy for CronJob with ingressRules")
	}
	if got := cjNP.Properties["spec"].(map[string]any)["podSelector"].(map[string]any)["matchLabels"].(map[string]any)["app.kubernetes.io/name"]; got != "cleanup-sweep" {
		t.Fatalf("cronjob NetworkPolicy podSelector = %v, want cleanup-sweep", got)
	}
}

func TestGKEEnvIntegerFormattingAndGatewaySectionName(t *testing.T) {
	reg := assembleGKE(t)
	api := ir.ServiceRef{Name: "billing-api", Kind: ir.SchemaKindAPI}
	s := &ir.Stack{
		Name:   "billing-stack",
		Deploy: []ir.ServiceRef{api},
		Expose: []ir.DeployableRef{{Service: &api}},
		Environments: []*ir.Environment{{
			Name:   "Staging",
			Target: gke.Target,
			Values: map[string]any{
				"project":   "acme-staging",
				"region":    "us-east1",
				"cluster":   "acme-staging-cluster",
				"namespace": "acme-apps",
				"gateway": map[string]any{
					"name":        "acme-gateway",
					"namespace":   "acme-apps",
					"sectionName": "https",
				},
			},
			Settings: []*ir.DeployableSettings{{
				Of: ir.DeployableRef{Service: &api},
				Values: map[string]any{
					"hostname": "billing.staging.example.com",
				},
				Env: map[string]ir.EnvValue{
					"DAILY_LIMIT":     {Value: float64(10000000)},
					"PER_RUN_LIMIT":   {Value: float64(3000000)},
					"FEATURE_ENABLED": {Value: true},
				},
			}},
		}},
	}
	services := []stack.Service{{
		Name:       "billing-api",
		Kind:       ir.SchemaKindAPI,
		Language:   registry.APILanguageGo,
		Operations: []stack.Operation{{Name: "Billing.ping"}},
		Config: &stack.Config{
			Type: "BillingApiConfig",
			Fields: []stack.ConfigField{
				{Name: "DAILY_LIMIT"},
				{Name: "PER_RUN_LIMIT"},
				{Name: "FEATURE_ENABLED"},
			},
		},
	}}
	env, err := stack.Resolve(reg, stack.Input{Stack: s, Services: services, Environment: "Staging"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	dep := env.Resources.Resource("billing-api.deployment")
	if dep == nil {
		t.Fatal("missing billing-api.deployment")
	}
	containers := dep.Properties["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
	envList := containers[0].(map[string]any)["env"].([]any)
	gotEnv := map[string]any{}
	for _, raw := range envList {
		m := raw.(map[string]any)
		gotEnv[m["name"].(string)] = m["value"]
	}
	if gotEnv["DAILY_LIMIT"] != "10000000" {
		t.Fatalf("DAILY_LIMIT = %q, want 10000000 (not scientific notation)", gotEnv["DAILY_LIMIT"])
	}
	if gotEnv["PER_RUN_LIMIT"] != "3000000" {
		t.Fatalf("PER_RUN_LIMIT = %q, want 3000000 (not scientific notation)", gotEnv["PER_RUN_LIMIT"])
	}
	if gotEnv["FEATURE_ENABLED"] != "true" {
		t.Fatalf("FEATURE_ENABLED = %q, want true", gotEnv["FEATURE_ENABLED"])
	}
	route := env.Resources.Resource("billing-api.httproute")
	if route == nil {
		t.Fatal("missing billing-api.httproute")
	}
	objs := route.Properties["objs"].([]any)
	routeObj := objs[0].(map[string]any)
	parentRef := routeObj["spec"].(map[string]any)["parentRefs"].([]any)[0].(map[string]any)
	if parentRef["sectionName"] != "https" {
		t.Fatalf("HTTPRoute parentRefs[0].sectionName = %v, want https", parentRef["sectionName"])
	}
}
