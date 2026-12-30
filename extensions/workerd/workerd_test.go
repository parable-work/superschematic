package workerd_test

import (
	"encoding/json"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/kubernetes"
	"github.com/parable-work/superschematic/extensions/workerd"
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
		Name:        kubernetes.Provisioner,
		Extension:   "pulumi-stub",
		Provisioner: &stacktest.FakeProvisioner{},
		Tools:       []registry.CLITool{{Name: "pulumi", Version: "3.259.0"}},
	})
}

func newRegistry(t *testing.T) *registry.Registry {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), pulumiStub{}, kubernetes.Extension{}, workerd.Extension{})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	return reg
}

func fullTSServices() []stack.Service {
	return []stack.Service{
		{
			Name:     "notes-db",
			Kind:     ir.SchemaKindDB,
			Dialects: []string{registry.SQLDialectSQLite},
			Queues:   []string{"NotifyQueue"},
		},
		{
			Name:     "ledger-db",
			Kind:     ir.SchemaKindDB,
			Dialects: []string{registry.SQLDialectPostgres},
		},
		{
			Name: "uploads",
			Kind: ir.SchemaKindBucket,
		},
		{
			Name: "cache",
			Kind: ir.SchemaKindMemoryStore,
		},
		{
			Name:         "pricing-api",
			Kind:         ir.SchemaKindAPI,
			Language:     registry.APILanguageTypeScript,
			Dependencies: []ir.ServiceRef{{Name: "ledger-db", Kind: ir.SchemaKindDB}},
			Operations: []stack.Operation{{
				Name:           "Quotes.price",
				ServiceCallers: &ir.ServiceCallers{Mode: ir.ServiceCallersRequire, From: []string{"notes-api"}},
			}},
		},
		{
			Name:     "notes-api",
			Kind:     ir.SchemaKindAPI,
			Language: registry.APILanguageTypeScript,
			Dependencies: []ir.ServiceRef{
				{Name: "notes-db", Kind: ir.SchemaKindDB},
			},
			Calls:        []ir.ServiceRef{{Name: "pricing-api", Kind: ir.SchemaKindAPI}},
			Buckets:      []ir.ServiceRef{{Name: "uploads", Kind: ir.SchemaKindBucket}},
			MemoryStores: []ir.ServiceRef{{Name: "cache", Kind: ir.SchemaKindMemoryStore}},
			Config: &stack.Config{
				Type: "NotesConfig",
				Fields: []stack.ConfigField{
					{Name: "API_KEY", Required: true, Secret: true},
				},
			},
			Jobs:    []ir.Job{{Name: "Prune", Schedule: "0 * * * *"}},
			Workers: []ir.Worker{{Name: "Notify", Queue: "NotifyQueue"}},
		},
		{
			Name:  "notes-web",
			Kind:  ir.SchemaKindSite,
			Calls: []ir.ServiceRef{{Name: "notes-api", Kind: ir.SchemaKindAPI}},
			Site:  &ir.ResolvedSite{Dir: "web", Build: "build", Output: "dist", Fallback: "index.html"},
		},
	}
}

func fullStack(env *ir.Environment) *ir.Stack {
	notesAPI := ir.ServiceRef{Name: "notes-api", Kind: ir.SchemaKindAPI}
	return &ir.Stack{
		Name: "acme-stack",
		Deploy: []ir.ServiceRef{
			{Name: "notes-db", Kind: ir.SchemaKindDB},
			{Name: "ledger-db", Kind: ir.SchemaKindDB},
			{Name: "pricing-api", Kind: ir.SchemaKindAPI},
			notesAPI,
			{Name: "notes-web", Kind: ir.SchemaKindSite},
		},
		Expose: []ir.DeployableRef{
			{Service: &notesAPI},
		},
		Environments: []*ir.Environment{env},
	}
}

func TestResolveFullTypeScriptStackSingleMode(t *testing.T) {
	reg := newRegistry(t)
	st := fullStack(&ir.Environment{
		Name:   "SelfHosted",
		Target: workerd.Target,
		Values: map[string]any{
			"mode": workerd.ModeSingle,
			"port": float64(8080),
			"telemetry": map[string]any{
				"endpoint":    "https://otel.example.com/v1/traces",
				"sampleRatio": 0.5,
			},
		},
	})
	env, err := stack.Resolve(reg, stack.Input{Stack: st, Services: fullTSServices(), Environment: "SelfHosted"})
	if err != nil {
		t.Fatalf("Resolve single mode: %v", err)
	}
	if env.Target != workerd.Target {
		t.Fatalf("Target = %q, want %q", env.Target, workerd.Target)
	}

	// Verify deployable platform placement.
	wantPlatforms := map[string]string{
		"notes-db":         workerd.D1,
		"ledger-db":        workerd.Postgres,
		"uploads":          workerd.R2,
		"cache":            workerd.MemoryStore,
		"notes-api":        workerd.Server,
		"pricing-api":      workerd.Server,
		"notes-api-prune":  workerd.Cron,
		"notes-api-notify": workerd.Drainer,
		"notes-web":        workerd.Site,
	}
	for dep, wantPlat := range wantPlatforms {
		d := env.Deployable(dep)
		if d == nil {
			t.Fatalf("missing deployable %q", dep)
		}
		if d.Platform != wantPlat {
			t.Errorf("deployable %s platform = %q, want %q", dep, d.Platform, wantPlat)
		}
	}

	// Verify derived connections on notes-api and pricing-api.
	notesJSON, _ := json.Marshal(env.Deployable("notes-api").Bindings)
	notesStr := string(notesJSON)
	for _, want := range []string{`"d1"`, `"binding"`, `"durableObject"`, `"MemoryStoreObject"`, `"NotesConfig.API_KEY"`} {
		if !strings.Contains(notesStr, want) {
			t.Errorf("notes-api bindings missing %s: %s", want, notesStr)
		}
	}
	pricingJSON, _ := json.Marshal(env.Deployable("pricing-api").Bindings)
	if !strings.Contains(string(pricingJSON), "ledger-db.postgres.ledger-db") {
		t.Errorf("pricing-api should bind direct Postgres URL output, got: %s", string(pricingJSON))
	}
}

func TestResolveKubernetesClusterLowering(t *testing.T) {
	reg := newRegistry(t)
	st := fullStack(&ir.Environment{
		Name:   "Prod",
		Target: workerd.Target,
		Values: map[string]any{
			"mode":                workerd.ModeCluster,
			"experimentalCluster": true,
			"port":                float64(8080),
			"cluster": map[string]any{
				"bucket":    "s3://acme-workerd-state/prod",
				"port":      float64(7000),
				"keySecret": "Cluster.KEY",
			},
			"kubernetes": map[string]any{
				"namespace":       "acme-prod",
				"imageRepository": "ghcr.io/acme",
				"replicas":        float64(3),
				"cpu":             "500m",
				"memory":          "512Mi",
				"serviceAccountAnnotations": map[string]any{
					"eks.amazonaws.com/role-arn": "arn:aws:iam::123456789012:role/workerd",
				},
			},
		},
	})
	env, err := stack.Resolve(reg, stack.Input{Stack: st, Services: fullTSServices(), Environment: "Prod"})
	if err != nil {
		t.Fatalf("Resolve Kubernetes cluster mode: %v", err)
	}

	resByID := map[string]*ir.Resource{}
	for _, r := range env.Resources.Resources {
		resByID[r.ID] = r
	}

	// Check downward-API POD_IP and cluster args on notes-api Deployment.
	dep := resByID["notes-api.deployment"]
	if dep == nil || dep.Type != kubernetes.TypeDeployment {
		t.Fatalf("missing notes-api.deployment (got %+v)", dep)
	}
	depJSON, _ := json.Marshal(dep.Properties)
	depStr := string(depJSON)
	for _, want := range []string{
		`"fieldPath":"status.podIP"`,
		`"--cluster-addr"`,
		`"$(POD_IP):7000"`,
		`"--cluster-advertise"`,
		`"WORKERD_CLUSTER_BUCKET"`,
		`"s3://acme-workerd-state/prod"`,
		`"WORKERD_CLUSTER_KEY"`,
		`"WORKERD_SECRET_NOTESCONFIG_API_KEY"`,
		`"/readyz"`,
		`"/healthz"`,
		`"replicas":3`,
	} {
		if !strings.Contains(depStr, want) {
			t.Errorf("notes-api.deployment missing %s:\n%s", want, depStr)
		}
	}

	// The server that binds the D1 database may be given its admin hook's
	// token, from a Secret the pod starts without, and pricing-api, on
	// Postgres, is not. The environment's secrets, which a deploy checks,
	// leave it out.
	if want := `{"name":"WORKERD_SECRET_WORKERD_MIGRATE_TOKEN","valueFrom":{"secretKeyRef":{"key":"value","name":"acme-stack-workerd-migrate-token","optional":true}}}`; !strings.Contains(depStr, want) {
		t.Errorf("notes-api.deployment missing %s:\n%s", want, depStr)
	}
	if pricing, _ := json.Marshal(resByID["pricing-api.deployment"].Properties); strings.Contains(string(pricing), "MIGRATE_TOKEN") {
		t.Errorf("pricing-api.deployment, which binds no D1 database, takes the migrate token:\n%s", pricing)
	}
	for _, secret := range env.Secrets {
		if strings.Contains(secret.ID, "MIGRATE_TOKEN") {
			t.Errorf("the environment's secrets hold %s", secret.ID)
		}
	}

	// Exposed server gets LoadBalancer; internal pricing-api gets ClusterIP.
	notesSvc := resByID["notes-api.service"]
	if notesSvc == nil || notesSvc.Properties["spec"].(map[string]any)["type"] != "LoadBalancer" {
		t.Errorf("expected exposed notes-api.service to be LoadBalancer, got %+v", notesSvc)
	}
	pricingSvc := resByID["pricing-api.service"]
	if pricingSvc == nil || pricingSvc.Properties["spec"].(map[string]any)["type"] != "ClusterIP" {
		t.Errorf("expected unexposed pricing-api.service to be ClusterIP, got %+v", pricingSvc)
	}

	// Headless cluster Service + strict pod-to-pod cluster NetworkPolicy.
	clusterSvc := resByID["acme-stack-prod-workerd.cluster-service"]
	if clusterSvc == nil || clusterSvc.Properties["spec"].(map[string]any)["clusterIP"] != "None" {
		t.Errorf("expected headless cluster service, got %+v", clusterSvc)
	}
	clusterNP := resByID["acme-stack-prod-workerd.cluster-netpol"]
	if clusterNP == nil || clusterNP.Type != kubernetes.TypeNetworkPolicy {
		t.Errorf("expected strict cluster NetworkPolicy, got %+v", clusterNP)
	}
}

func TestPoliciesAndRefusals(t *testing.T) {
	reg := newRegistry(t)

	t.Run("cluster mode without experimentalCluster opt-in is refused", func(t *testing.T) {
		st := fullStack(&ir.Environment{
			Name:   "Cluster",
			Target: workerd.Target,
			Values: map[string]any{
				"mode":    workerd.ModeCluster,
				"cluster": map[string]any{"bucket": "s3://acme/state"},
			},
		})
		_, err := stack.Resolve(reg, stack.Input{Stack: st, Services: fullTSServices(), Environment: "Cluster"})
		if err == nil || !strings.Contains(err.Error(), "experimentalCluster") {
			t.Fatalf("expected experimentalCluster refusal, got %v", err)
		}
	})

	t.Run("cluster mode with unsupported Azure bucket scheme is refused", func(t *testing.T) {
		st := fullStack(&ir.Environment{
			Name:   "Cluster",
			Target: workerd.Target,
			Values: map[string]any{
				"mode":                workerd.ModeCluster,
				"experimentalCluster": true,
				"cluster":             map[string]any{"bucket": "az://account/container"},
			},
		})
		_, err := stack.Resolve(reg, stack.Input{Stack: st, Services: fullTSServices(), Environment: "Cluster"})
		if err == nil || !strings.Contains(err.Error(), "s3://") {
			t.Fatalf("expected s3:///gs:// bucket refusal, got %v", err)
		}
	})

	t.Run("cluster block on single mode is refused", func(t *testing.T) {
		st := fullStack(&ir.Environment{
			Name:   "Single",
			Target: workerd.Target,
			Values: map[string]any{
				"mode":    workerd.ModeSingle,
				"cluster": map[string]any{"bucket": "s3://acme/state"},
			},
		})
		_, err := stack.Resolve(reg, stack.Input{Stack: st, Services: fullTSServices(), Environment: "Single"})
		if err == nil || !strings.Contains(err.Error(), workerd.PolicyClusterOptIn) {
			t.Fatalf("expected cluster-on-single refusal, got %v", err)
		}
	})

	t.Run("Go server on workerd target is refused", func(t *testing.T) {
		services := []stack.Service{{Name: "go-api", Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo}}
		st := &ir.Stack{
			Name:         "go-stack",
			Deploy:       []ir.ServiceRef{{Name: "go-api", Kind: ir.SchemaKindAPI}},
			Environments: []*ir.Environment{{Name: "Prod", Target: workerd.Target}},
		}
		_, err := stack.Resolve(reg, stack.Input{Stack: st, Services: services, Environment: "Prod"})
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "typescript") {
			t.Fatalf("expected Go-on-workerd language refusal, got %v", err)
		}
	})

	t.Run("second site is refused by workerd-one-site", func(t *testing.T) {
		services := []stack.Service{
			{Name: "api", Kind: ir.SchemaKindAPI, Language: registry.APILanguageTypeScript},
			{Name: "site-a", Kind: ir.SchemaKindSite, Calls: []ir.ServiceRef{{Name: "api", Kind: ir.SchemaKindAPI}}, Site: &ir.ResolvedSite{Dir: "a", Build: "build", Output: "dist"}},
			{Name: "site-b", Kind: ir.SchemaKindSite, Calls: []ir.ServiceRef{{Name: "api", Kind: ir.SchemaKindAPI}}, Site: &ir.ResolvedSite{Dir: "b", Build: "build", Output: "dist"}},
		}
		apiRef := ir.ServiceRef{Name: "api", Kind: ir.SchemaKindAPI}
		st := &ir.Stack{
			Name: "two-sites",
			Deploy: []ir.ServiceRef{
				apiRef,
				{Name: "site-a", Kind: ir.SchemaKindSite},
				{Name: "site-b", Kind: ir.SchemaKindSite},
			},
			Expose:       []ir.DeployableRef{{Service: &apiRef}},
			Environments: []*ir.Environment{{Name: "Prod", Target: workerd.Target}},
		}
		_, err := stack.Resolve(reg, stack.Input{Stack: st, Services: services, Environment: "Prod"})
		if err == nil || !strings.Contains(err.Error(), workerd.PolicyOneSite) {
			t.Fatalf("expected workerd-one-site refusal, got %v", err)
		}
	})

	t.Run("multi-isolate mode works in single mode and is refused in cluster mode", func(t *testing.T) {
		single := fullStack(&ir.Environment{
			Name:   "Isolated",
			Target: workerd.Target,
			Values: map[string]any{
				"mode":        workerd.ModeSingle,
				"isolateMode": workerd.IsolateModeMulti,
			},
		})
		if _, err := stack.Resolve(reg, stack.Input{Stack: single, Services: fullTSServices(), Environment: "Isolated"}); err != nil {
			t.Fatalf("single multi-isolate should resolve: %v", err)
		}

		clustered := fullStack(&ir.Environment{
			Name:   "ClusteredIsolated",
			Target: workerd.Target,
			Values: map[string]any{
				"mode":                workerd.ModeCluster,
				"isolateMode":         workerd.IsolateModeMulti,
				"experimentalCluster": true,
				"cluster":             map[string]any{"bucket": "s3://acme/state"},
			},
		})
		if _, err := stack.Resolve(reg, stack.Input{Stack: clustered, Services: fullTSServices(), Environment: "ClusteredIsolated"}); err == nil || !strings.Contains(err.Error(), "isolateMode") {
			t.Fatalf("expected cluster+multi-isolate refusal, got %v", err)
		}
	})
}

// TestPublicImportsOnly holds the extension to the D10 promise: it imports
// the public packages and the IR, never an internal package of the core.
func TestPublicImportsOnly(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			if strings.HasPrefix(path, "github.com/parable-work/superschematic/internal") {
				t.Errorf("%s imports %s; an extension uses the public packages only", file, path)
			}
		}
	}
}
