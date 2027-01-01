package workerd_test

import (
	"encoding/json"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"slices"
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

	// The process makes the key notes-api signs its calls with, so no node
	// holds it: pricing-api reads its public half from the bundle, and
	// notes-api's endpoint names the audience it signs for.
	for binding, want := range map[string]string{
		notesStr:            `{"binding":{"name":"PRICING_API_SERVICE","worker":"pricing-api"},"url":"http://127.0.0.1:8080"}`,
		string(pricingJSON): `"issuer":"notes-api","jwksUrl":"http://service-keys.workerd.internal/keys/notes-api","maxLifetimeSeconds":300`,
	} {
		if !strings.Contains(binding, want) {
			t.Errorf("the bindings of a call in the bundle lack %s: %s", want, binding)
		}
	}
	if resources, _ := json.Marshal(env.Resources); strings.Contains(string(resources), "Ed25519") {
		t.Errorf("a node holds a service key: %s", resources)
	}

	// The connection string is a secret's value: pricing-api's Worker binds
	// that secret, and it alone reads it.
	const urlSecret = "Database.LEDGER_DB_URL"
	bound := map[string]bool{}
	for _, r := range env.Resources.Resources {
		data, err := json.Marshal(r.Properties["bindings"])
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), `{"name":"LEDGER_DB_DATABASE_URL","secret":"`+urlSecret+`","type":"secrets_store_secret"}`) {
			for _, owner := range r.Owners {
				bound[owner] = true
			}
		} else if strings.Contains(string(data), "LEDGER_DB_DATABASE_URL") {
			t.Errorf("%s binds the connection string as no secret: %s", r.ID, data)
		}
	}
	if len(bound) != 1 || !bound["pricing-api"] {
		t.Errorf("the Workers of %v bind %s, want pricing-api's", bound, urlSecret)
	}
	for _, secret := range env.Secrets {
		if reads := slices.Contains(secret.Readers, "pricing-api"); secret.ID == urlSecret && !reads || slices.Contains(secret.Readers, "notes-api") && secret.ID == urlSecret {
			t.Errorf("the readers of %s are %v", urlSecret, secret.Readers)
		}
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

	// One image runs the whole bundle, so the environment has one
	// Deployment, which every deployable of the bundle owns.
	const name = "acme-stack-prod-workerd"
	bundled := []string{"notes-api", "notes-api-notify", "notes-api-prune", "notes-web", "pricing-api"}
	for _, r := range env.Resources.Resources {
		if r.Type == kubernetes.TypeDeployment && r.ID != name+".deployment" {
			t.Errorf("the environment has a second Deployment, %s", r.ID)
		}
		if r.Type == kubernetes.TypeVolumeClaim {
			t.Errorf("a cluster keeps its state in its bucket, and has the volume %s", r.ID)
		}
		if strings.HasPrefix(r.Type, "kubernetes:") && !slices.Equal(r.Owners, bundled) {
			t.Errorf("%s is of %v, want %v", r.ID, r.Owners, bundled)
		}
	}
	dep := resByID[name+".deployment"]
	if dep == nil || dep.Type != kubernetes.TypeDeployment || dep.Phase != ir.PhaseRollout {
		t.Fatalf("missing %s.deployment, of the rollout (got %+v)", name, dep)
	}
	depJSON, _ := json.Marshal(dep.Properties)
	depStr := string(depJSON)
	for _, want := range []string{
		`"fieldPath":"status.podIP"`,
		// Options after the image's own command, which starts workerd.
		`"args":["--cluster-addr","$(POD_IP):7000","--cluster-advertise","$(POD_IP):7000"]`,
		`"WORKERD_CLUSTER_BUCKET"`,
		`"s3://acme-workerd-state/prod"`,
		`"WORKERD_CLUSTER_KEY"`,
		`"WORKERD_SECRET_NOTESCONFIG_API_KEY"`,
		`"/readyz"`,
		`"/healthz"`,
		`"replicas":3`,
	} {
		if !strings.Contains(depStr, want) {
			t.Errorf("%s.deployment missing %s:\n%s", name, want, depStr)
		}
	}

	// The pod may be given the D1 admin hook's token, from a Secret it
	// starts without. The environment's secrets, which a deploy checks,
	// leave it out.
	if want := `{"name":"WORKERD_SECRET_WORKERD_MIGRATE_TOKEN","valueFrom":{"secretKeyRef":{"key":"value","name":"acme-stack-workerd-migrate-token","optional":true}}}`; !strings.Contains(depStr, want) {
		t.Errorf("%s.deployment missing %s:\n%s", name, want, depStr)
	}
	for _, secret := range env.Secrets {
		if strings.Contains(secret.ID, "MIGRATE_TOKEN") {
			t.Errorf("the environment's secrets hold %s", secret.ID)
		}
		// Only the deployable that reads a secret is its reader, though the
		// pod they share takes it.
		if secret.ID == "NotesConfig.API_KEY" && slices.Contains(secret.Readers, "pricing-api") {
			t.Errorf("pricing-api is a reader of %s", secret.ID)
		}
	}

	// notes-api is exposed, so the environment's Service, at the address
	// the servers are given, is a LoadBalancer.
	svc := resByID[name+".service"]
	if svc == nil || svc.Properties["spec"].(map[string]any)["type"] != "LoadBalancer" {
		t.Errorf("expected %s.service to be a LoadBalancer, got %+v", name, svc)
	}
	if got, want := env.Deployable("pricing-api").Address, "http://"+name+".acme-prod.svc.cluster.local"; got != want {
		t.Errorf("pricing-api's address = %v, want %s", got, want)
	}

	// Headless cluster Service + strict pod-to-pod cluster NetworkPolicy.
	clusterSvc := resByID[name+".cluster-service"]
	if clusterSvc == nil || clusterSvc.Properties["spec"].(map[string]any)["clusterIP"] != "None" {
		t.Errorf("expected headless cluster service, got %+v", clusterSvc)
	}
	clusterNP := resByID[name+".cluster-netpol"]
	if clusterNP == nil || clusterNP.Type != kubernetes.TypeNetworkPolicy {
		t.Errorf("expected strict cluster NetworkPolicy, got %+v", clusterNP)
	}
}

// TestResolveKubernetesSingleLowering: a single-mode environment on
// Kubernetes is one pod, which starts by its image's own command and keeps
// its data on a volume, mounted where the image of its isolateMode keeps it;
// one that keeps no state has no volume, and may have replicas.
func TestResolveKubernetesSingleLowering(t *testing.T) {
	reg := newRegistry(t)
	resolve := func(t *testing.T, services []stack.Service, st *ir.Stack) (*ir.ResolvedEnvironment, error) {
		t.Helper()
		return stack.Resolve(reg, stack.Input{Stack: st, Services: services, Environment: "Prod"})
	}
	environment := func(isolateMode string, k8s map[string]any) *ir.Environment {
		values := map[string]any{"namespace": "acme-prod", "imageRepository": "ghcr.io/acme"}
		maps.Copy(values, k8s)
		return &ir.Environment{Name: "Prod", Target: workerd.Target, Values: map[string]any{"isolateMode": isolateMode, "kubernetes": values}}
	}
	property := func(t *testing.T, env *ir.ResolvedEnvironment, typ string) string {
		t.Helper()
		for _, r := range env.Resources.Resources {
			if r.Type == typ {
				data, err := json.Marshal(r.Properties["spec"])
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
		}
		return ""
	}

	// The same stack with no Postgres database, nor the API that has it.
	withoutPostgres := func() ([]stack.Service, func(*ir.Environment) *ir.Stack) {
		gone := []string{"ledger-db", "pricing-api"}
		services := slices.DeleteFunc(fullTSServices(), func(s stack.Service) bool { return slices.Contains(gone, s.Name) })
		for i := range services {
			services[i].Calls = slices.DeleteFunc(services[i].Calls, func(ref ir.ServiceRef) bool { return slices.Contains(gone, ref.Name) })
		}
		return services, func(env *ir.Environment) *ir.Stack {
			st := fullStack(env)
			st.Deploy = slices.DeleteFunc(st.Deploy, func(ref ir.ServiceRef) bool { return slices.Contains(gone, ref.Name) })
			return st
		}
	}
	const isolateMounts = `[{"mountPath":"/app/data/d1","name":"data","subPath":"d1"},{"mountPath":"/app/data/do","name":"data","subPath":"do"},{"mountPath":"/app/data/r2","name":"data","subPath":"r2"}]`
	for _, tc := range []struct {
		name, isolateMode string
		postgres          bool
		mounts            string
	}{
		{"composed", workerd.IsolateModeComposed, false, `[{"mountPath":"/data","name":"data"}]`},
		// The volume's own layout is the same: a database added later finds
		// what the environment kept without one.
		{"composed with Postgres", workerd.IsolateModeComposed, true, `[{"mountPath":"/app/data","name":"data"},{"mountPath":"/app/data/cache","name":"data","subPath":"cache"},{"mountPath":"/app/data/cron","name":"data","subPath":"cron"},{"mountPath":"/app/data/d1","name":"data","subPath":"d1"},{"mountPath":"/app/data/do","name":"data","subPath":"do"},{"mountPath":"/app/data/workflows","name":"data","subPath":"workflows"}]`},
		{"multi-isolate", workerd.IsolateModeMulti, false, isolateMounts},
		{"multi-isolate with Postgres", workerd.IsolateModeMulti, true, isolateMounts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			services, stackOf := fullTSServices(), fullStack
			if !tc.postgres {
				services, stackOf = withoutPostgres()
			}
			env, err := resolve(t, services, stackOf(environment(tc.isolateMode, map[string]any{"storage": "20Gi", "storageClass": "fast"})))
			if err != nil {
				t.Fatal(err)
			}
			if got, want := property(t, env, kubernetes.TypeVolumeClaim), `{"accessModes":["ReadWriteOnce"],"resources":{"requests":{"storage":"20Gi"}},"storageClassName":"fast"}`; got != want {
				t.Errorf("the volume claim = %s, want %s", got, want)
			}
			deployment := property(t, env, kubernetes.TypeDeployment)
			for _, want := range []string{
				`"replicas":1`,
				`"strategy":{"type":"Recreate"}`,
				`"securityContext":{"fsGroup":65532}`,
				`"volumes":[{"name":"data","persistentVolumeClaim":{"claimName":"acme-stack-prod-workerd-data"}}]`,
				`"volumeMounts":` + tc.mounts,
			} {
				if !strings.Contains(deployment, want) {
					t.Errorf("the Deployment has no %s:\n%s", want, deployment)
				}
			}
			// The pod takes the connection string from the Secret that holds
			// it, which it does not start without.
			const url = `{"name":"WORKERD_SECRET_DATABASE_LEDGER_DB_URL","valueFrom":{"secretKeyRef":{"key":"value","name":"acme-stack-database-ledger-db-url"}}}`
			if got := strings.Contains(deployment, url); got != tc.postgres {
				t.Errorf("the Deployment has the connection string's Secret: %t, want %t:\n%s", got, tc.postgres, deployment)
			}
			for _, refuse := range []string{`"args"`, `"command"`, "CLUSTER"} {
				if strings.Contains(deployment, refuse) {
					t.Errorf("the Deployment has %s:\n%s", refuse, deployment)
				}
			}
		})
	}

	// A browser is outside the cluster: it is given the environment's domain,
	// and the environment's own servers the Service's name.
	t.Run("a domain is the public address", func(t *testing.T) {
		for domain, public := range map[string]string{
			"acme.example": "https://acme.example",
			"":             "http://acme-stack-prod-workerd.acme-prod.svc.cluster.local",
		} {
			prod := environment(workerd.IsolateModeComposed, nil)
			prod.Domain = domain
			env, err := resolve(t, fullTSServices(), fullStack(prod))
			if err != nil {
				t.Fatal(err)
			}
			seen := map[ir.DeployableKind]bool{}
			for _, d := range env.Deployables {
				if d.Kind != ir.DeployableServer && d.Kind != ir.DeployableSite || d.Kind == ir.DeployableServer && !d.Exposed {
					continue
				}
				seen[d.Kind] = true
				if want := "http://acme-stack-prod-workerd.acme-prod.svc.cluster.local"; d.Address != want {
					t.Errorf("domain %q: %s's address = %v, want %s", domain, d.Name, d.Address, want)
				}
				if d.PublicAddress != public {
					t.Errorf("domain %q: %s's public address = %v, want %s", domain, d.Name, d.PublicAddress, public)
				}
			}
			if !seen[ir.DeployableServer] || !seen[ir.DeployableSite] {
				t.Fatalf("the stack has no exposed server or no site: %v", seen)
			}
		}
	})

	// Whoever calls an exposed server from outside the bundle goes through
	// its routePrefix, and a server of the bundle does not.
	t.Run("a route prefix is in the public address", func(t *testing.T) {
		for prefix, path := range map[string]string{"/notes": "/notes", "/notes/v2/": "/notes/v2", "/": ""} {
			prod := environment(workerd.IsolateModeComposed, nil)
			prod.Domain = "acme.example"
			for _, api := range []string{"notes-api", "pricing-api"} {
				prod.Settings = append(prod.Settings, &ir.DeployableSettings{
					Of:     ir.DeployableRef{Service: &ir.ServiceRef{Name: api, Kind: ir.SchemaKindAPI}},
					Values: map[string]any{"routePrefix": prefix},
				})
			}
			env, err := resolve(t, fullTSServices(), fullStack(prod))
			if err != nil {
				t.Fatal(err)
			}
			notes := env.Deployable("notes-api")
			if want := "https://acme.example" + path; notes.PublicAddress != want {
				t.Errorf("prefix %s: the public address is %v, want %s", prefix, notes.PublicAddress, want)
			}
			for _, name := range []string{"notes-api", "pricing-api"} {
				if want := "http://acme-stack-prod-workerd.acme-prod.svc.cluster.local"; env.Deployable(name).Address != want {
					t.Errorf("prefix %s: %s's address is %v, want %s", prefix, name, env.Deployable(name).Address, want)
				}
			}
			if address := env.Deployable("pricing-api").PublicAddress; address != nil {
				t.Errorf("prefix %s: pricing-api, which is not exposed, has the public address %v", prefix, address)
			}
			site, err := json.Marshal(env.Deployable("notes-web").Bindings)
			if err != nil {
				t.Fatal(err)
			}
			if want := `"url":"https://acme.example` + path + `"`; !strings.Contains(string(site), want) {
				t.Errorf("prefix %s: the site is not given %s: %s", prefix, want, site)
			}
		}
	})

	t.Run("replicas do not share a disk", func(t *testing.T) {
		_, err := resolve(t, fullTSServices(), fullStack(environment(workerd.IsolateModeComposed, map[string]any{"replicas": float64(2)})))
		if err == nil || !strings.Contains(err.Error(), workerd.PolicySingleReplica) {
			t.Fatalf("expected a %s refusal, got %v", workerd.PolicySingleReplica, err)
		}
	})

	t.Run("without state", func(t *testing.T) {
		api := ir.ServiceRef{Name: "quotes-api", Kind: ir.SchemaKindAPI}
		services := []stack.Service{{Name: api.Name, Kind: api.Kind, Language: registry.APILanguageTypeScript}}
		env, err := resolve(t, services, &ir.Stack{Name: "acme-stack", Deploy: []ir.ServiceRef{api}, Environments: []*ir.Environment{environment(workerd.IsolateModeComposed, map[string]any{"replicas": float64(2)})}})
		if err != nil {
			t.Fatal(err)
		}
		if claim := property(t, env, kubernetes.TypeVolumeClaim); claim != "" {
			t.Errorf("an environment that keeps nothing has the volume claim %s", claim)
		}
		if deployment := property(t, env, kubernetes.TypeDeployment); !strings.Contains(deployment, `"replicas":2`) || strings.Contains(deployment, "volume") || strings.Contains(deployment, "Recreate") {
			t.Errorf("the Deployment = %s", deployment)
		}
		if service := property(t, env, kubernetes.TypeService); !strings.Contains(service, `"ClusterIP"`) {
			t.Errorf("no server is exposed, and the Service = %s", service)
		}
	})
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
