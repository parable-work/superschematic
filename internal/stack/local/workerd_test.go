package local

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

type workerdBundleRunner struct {
	execRunner
	bundle Command
}

func (r *workerdBundleRunner) Run(_ context.Context, cmd Command) ([]byte, error) {
	r.bundle = cmd
	out := cmd.Args[1]
	if err := os.MkdirAll(out, 0o755); err != nil {
		return nil, err
	}
	return nil, os.WriteFile(filepath.Join(out, workerdMainFile), []byte("export default {}"), 0o644)
}

func TestWorkerdBundleUsesBuildEnvironment(t *testing.T) {
	t.Setenv("CLOUDFLARE_API_TOKEN", "test-credential")
	t.Setenv("SUPERSCHEMATIC_CHILD_ENV", "")
	req := registry.ProvisionRequest{OutputRoot: t.TempDir()}
	script := filepath.Join(req.OutputRoot, workerdBundleScript)
	if err := os.WriteFile(script, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	runner := &workerdBundleRunner{}
	p := Provisioner{Runner: runner}
	if _, _, err := p.bundleWorkerdDeployable(t.Context(), req, "bun", "example", ".", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	env := runner.bundle.Env
	if !slices.Contains(env, "PATH="+os.Getenv("PATH")) {
		t.Error("bundle cannot find its tools")
	}
	if slices.Contains(env, "CLOUDFLARE_API_TOKEN=test-credential") {
		t.Error("the workerd bundle inherited a deployment credential")
	}
	if slices.Contains(env, "HOME="+os.Getenv("HOME")) {
		t.Error("the workerd bundle inherited the caller's home")
	}
}

func TestValidateRuntime(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", RuntimeBun, false},
		{"bun", RuntimeBun, false},
		{"  BUN ", RuntimeBun, false},
		{"workerd", RuntimeWorkerd, false},
		{"Workerd", RuntimeWorkerd, false},
		{"deno", "", true},
		{"node", "", true},
	}
	for _, tc := range tests {
		got, err := ValidateRuntime(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ValidateRuntime(%q) = %q, nil; want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ValidateRuntime(%q) error = %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("ValidateRuntime(%q) = %q; want %q", tc.in, got, tc.want)
		}
	}
}

func TestWorkerdBinaryFindsProjectAndOutputDependencies(t *testing.T) {
	t.Setenv(workerdconfig.BinaryEnv, "")
	t.Setenv("PATH", "")
	repo, output := t.TempDir(), t.TempDir()
	stack := filepath.Join(repo, "schemas", "services", "notes")
	p := &Provisioner{}
	p.SetWorkerdProjectDir(stack)
	check := func(want string) {
		t.Helper()
		got, err := p.workerdBinary(repo, output)
		if err != nil || got != want {
			t.Fatalf("workerdBinary = %q, %v, want %q", got, err, want)
		}
	}
	for _, root := range []string{output, repo, stack} {
		file := filepath.Join(root, "node_modules", ".bin", "workerd")
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, nil, 0o755); err != nil {
			t.Fatal(err)
		}
		check(file)
	}
	t.Setenv(workerdconfig.BinaryEnv, "missing")
	p.Workerd = "/explicit/workerd"
	check(p.Workerd)
}

func TestWorkerdContainerSkipping(t *testing.T) {
	tsOnlyEnv := &ir.ResolvedEnvironment{
		Stack:       "shop",
		Environment: "Dev",
		Target:      Target,
		Values:      map[string]any{"runtime": RuntimeWorkerd},
		Deployables: []*ir.ResolvedDeployable{
			{Name: "shop-api", Kind: ir.DeployableServer, Language: registry.APILanguageTypeScript},
			{Name: "shop-job", Kind: ir.DeployableJob, Language: registry.APILanguageTypeScript},
			{Name: "shop-worker", Kind: ir.DeployableWorker, Language: registry.APILanguageTypeScript},
			{Name: "uploads", Kind: ir.DeployableBucket},
			{Name: "cache", Kind: ir.DeployableMemoryStore},
		},
		Edges: []*ir.Edge{
			{ID: "e1", Kind: ir.EdgeBucket, From: "shop-api", To: "uploads", Service: ir.ServiceRef{Name: "uploads"}},
			{ID: "e2", Kind: ir.EdgeMemoryStore, From: "shop-api", To: "cache", Service: ir.ServiceRef{Name: "cache"}},
		},
	}
	if EnvironmentRuntime(tsOnlyEnv) != RuntimeWorkerd {
		t.Fatalf("EnvironmentRuntime = %q; want %q", EnvironmentRuntime(tsOnlyEnv), RuntimeWorkerd)
	}
	if needsStorageContainer(tsOnlyEnv, RuntimeWorkerd) {
		t.Error("expected TS-only workerd env to skip storage container")
	}
	if needsMemoryStoreContainer(tsOnlyEnv, RuntimeWorkerd) {
		t.Error("expected TS-only workerd env to skip memory store container")
	}
	if !skipContainer(tsOnlyEnv, RuntimeWorkerd, StorageContainer) {
		t.Error("expected skipContainer(StorageContainer) == true")
	}
	if !skipContainer(tsOnlyEnv, RuntimeWorkerd, MemoryStoreContainer) {
		t.Error("expected skipContainer(MemoryStoreContainer) == true")
	}
	if skipContainer(tsOnlyEnv, RuntimeWorkerd, PostgresContainer) {
		t.Error("expected PostgresContainer never to be skipped")
	}
	// Under Bun mode, containers are never skipped.
	if skipContainer(tsOnlyEnv, RuntimeBun, StorageContainer) || skipContainer(tsOnlyEnv, RuntimeBun, MemoryStoreContainer) {
		t.Error("expected Bun mode to keep storage and memory store containers")
	}

	// Mixed-language stack: Go server consuming bucket keeps fake-gcs-server,
	// while TS-only memory store still skips Valkey.
	mixedEnv := &ir.ResolvedEnvironment{
		Stack:       "shop",
		Environment: "Dev",
		Target:      Target,
		Values:      map[string]any{"runtime": RuntimeWorkerd},
		Deployables: []*ir.ResolvedDeployable{
			{Name: "shop-api", Kind: ir.DeployableServer, Language: registry.APILanguageTypeScript},
			{Name: "billing-api", Kind: ir.DeployableServer, Language: registry.APILanguageGo},
			{Name: "uploads", Kind: ir.DeployableBucket},
			{Name: "cache", Kind: ir.DeployableMemoryStore},
		},
		Edges: []*ir.Edge{
			{ID: "e1", Kind: ir.EdgeBucket, From: "billing-api", To: "uploads", Service: ir.ServiceRef{Name: "uploads"}},
			{ID: "e2", Kind: ir.EdgeMemoryStore, From: "shop-api", To: "cache", Service: ir.ServiceRef{Name: "cache"}},
		},
	}
	if !needsStorageContainer(mixedEnv, RuntimeWorkerd) {
		t.Error("expected mixed env with Go bucket consumer to keep storage container")
	}
	if needsMemoryStoreContainer(mixedEnv, RuntimeWorkerd) {
		t.Error("expected mixed env with TS-only memory store consumer to skip memory store container")
	}
}

func TestBuildAndRenderWorkerdSpecDeterministicAndNoSecretsOnDisk(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
	t.Setenv("OTEL_SERVICE_NAME", "should-be-ignored")

	env := &ir.ResolvedEnvironment{
		Stack:       "acme",
		Environment: "Dev",
		Target:      Target,
		Values:      map[string]any{"runtime": RuntimeWorkerd},
		Deployables: []*ir.ResolvedDeployable{
			{
				Name:     "notes-api",
				Kind:     ir.DeployableServer,
				Language: registry.APILanguageTypeScript,
				Services: []ir.ServiceRef{{Name: "notes-api"}},
				Bindings: []*ir.Binding{
					{Field: "NOTES_DB_DATABASE", Source: ir.BindingDerived, Edge: "edge-d1"},
					{Field: "LEDGER_DB_DATABASE", Source: ir.BindingDerived, Edge: "edge-pg"},
					{Field: "UPLOADS_BUCKET", Source: ir.BindingDerived, Edge: "edge-r2"},
					{Field: "CACHE_MEMORY_STORE", Source: ir.BindingDerived, Edge: "edge-ms"},
					{Field: "BILLING_SERVICE", Source: ir.BindingDerived, Edge: "edge-go"},
					{Field: "API_SECRET", Source: ir.BindingSecret, Secret: "NotesConfig.API_SECRET"},
				},
			},
			{
				Name:     "billing-api",
				Kind:     ir.DeployableServer,
				Language: registry.APILanguageGo,
				Services: []ir.ServiceRef{{Name: "billing-api"}},
			},
			{
				Name:     "notes-worker",
				Kind:     ir.DeployableWorker,
				Language: registry.APILanguageTypeScript,
				Worker:   &ir.ResolvedWorker{API: "notes-api", Name: "Notify", Database: "notes-db", Queue: "NotifyQueue", Instances: 1, Concurrency: 4},
				Bindings: []*ir.Binding{
					{Field: "NOTES_DB_DATABASE", Source: ir.BindingDerived, Edge: "edge-d1-w"},
				},
			},
			{
				Name:     "notes-cleanup",
				Kind:     ir.DeployableJob,
				Language: registry.APILanguageTypeScript,
				Job:      &ir.ResolvedJob{API: "notes-api", Name: "Cleanup", TimeoutSeconds: 60},
				Bindings: []*ir.Binding{
					{Field: "NOTES_DB_DATABASE", Source: ir.BindingDerived, Edge: "edge-d1-j"},
				},
			},
			{Name: "notes-db", Kind: ir.DeployableDatabase, Platform: SQLitePlatform, Services: []ir.ServiceRef{{Name: "notes-db"}}},
			{Name: "ledger-db", Kind: ir.DeployableDatabase, Platform: DatabasePlatform, Services: []ir.ServiceRef{{Name: "ledger-db"}}},
			{Name: "uploads", Kind: ir.DeployableBucket, Services: []ir.ServiceRef{{Name: "uploads"}}},
			{Name: "cache", Kind: ir.DeployableMemoryStore, Services: []ir.ServiceRef{{Name: "cache"}}},
		},
		Edges: []*ir.Edge{
			{ID: "edge-d1", Kind: ir.EdgeSQL, From: "notes-api", To: "notes-db", Service: ir.ServiceRef{Name: "notes-db"}},
			{ID: "edge-d1-w", Kind: ir.EdgeSQL, From: "notes-worker", To: "notes-db", Service: ir.ServiceRef{Name: "notes-db"}},
			{ID: "edge-d1-j", Kind: ir.EdgeSQL, From: "notes-cleanup", To: "notes-db", Service: ir.ServiceRef{Name: "notes-db"}},
			{ID: "edge-pg", Kind: ir.EdgeSQL, From: "notes-api", To: "ledger-db", Service: ir.ServiceRef{Name: "ledger-db"}},
			{ID: "edge-r2", Kind: ir.EdgeBucket, From: "notes-api", To: "uploads", Service: ir.ServiceRef{Name: "uploads"}},
			{ID: "edge-ms", Kind: ir.EdgeMemoryStore, From: "notes-api", To: "cache", Service: ir.ServiceRef{Name: "cache"}},
			{ID: "edge-go", Kind: ir.EdgeHTTP, From: "notes-api", To: "billing-api", Service: ir.ServiceRef{Name: "billing-api"}},
		},
	}

	notesServer := &Server{
		ID:         "notes-api.process",
		Deployable: "notes-api",
		Language:   LanguageTypeScript,
		Port:       20101,
		URL:        "http://127.0.0.1:20101",
		Readiness:  ReadinessPath,
		Env: []EnvVar{
			{Name: "NOTES_DB_DATABASE_URL", Value: "sqlite:/tmp/notes.sqlite"},
			{Name: "LEDGER_DB_DATABASE_URL", Value: "postgres://postgres@127.0.0.1:30100/ledger_db?sslmode=disable"},
			{Name: "UPLOADS_BUCKET_NAME", Value: "uploads"},
			{Name: "UPLOADS_BUCKET_ENDPOINT", Value: "http://127.0.0.1:23100"},
			{Name: "CACHE_MEMORY_STORE_STORE", Value: "cache"},
			{Name: "CACHE_MEMORY_STORE_URL", Value: "redis://127.0.0.1:26100/0"},
			{Name: "CACHE_MEMORY_STORE_AUTH", Value: "none"},
			{Name: "BILLING_SERVICE_URL", Value: "http://127.0.0.1:20102"},
			{Name: "API_SECRET", Secret: "NotesConfig.API_SECRET"},
		},
	}
	billingServer := &Server{
		ID:         "billing-api.process",
		Deployable: "billing-api",
		Language:   LanguageGo,
		Port:       20102,
		URL:        "http://127.0.0.1:20102",
		Readiness:  ReadinessPath,
	}
	workerServer := &Server{
		ID:         "notes-worker.process",
		Deployable: "notes-worker",
		Kind:       "worker",
		Language:   LanguageTypeScript,
		Readiness:  ReadinessStarted,
		Env: []EnvVar{
			{Name: "NOTES_DB_DATABASE_URL", Value: "sqlite:/tmp/notes.sqlite"},
			{Name: WorkerConcurrencyVariable, Value: "4"},
		},
	}
	cleanupJob := &Job{
		ID:         "notes-cleanup.job",
		Deployable: "notes-cleanup",
		Language:   LanguageTypeScript,
		Env: []EnvVar{
			{Name: "NOTES_DB_DATABASE_URL", Value: "sqlite:/tmp/notes.sqlite"},
		},
	}
	site := &Site{
		ID:         "notes-web.site",
		Deployable: "notes-web",
		Port:       20103,
		URL:        "http://127.0.0.1:20103",
		Fallback:   "index.html",
		Config:     map[string]any{"apis": map[string]any{"notes-api": map[string]any{"url": "http://127.0.0.1:20103/__superschematic/api/notes-api"}}},
		Origin:     map[string]string{"notes-api": "http://127.0.0.1:20101", "billing-api": "http://127.0.0.1:20102"},
	}

	prog := &Program{
		Stack:       "acme",
		Environment: "Dev",
		Servers:     []*Server{notesServer, billingServer, workerServer},
		Jobs:        []*Job{cleanupJob},
		Sites:       []*Site{site},
	}

	secretVal := "super-secret-never-on-disk-value-999"
	mods := map[string][]workerdModule{
		"notes-api":     {{Name: "main.js", Path: "bundles/notes-api/main.js"}, {Name: "superscalar_wasm_bg.wasm", Path: "bundles/notes-api/superscalar_wasm_bg.wasm", Wasm: true}},
		"notes-worker":  {{Name: "main.js", Path: "bundles/notes-worker/main.js"}},
		"notes-cleanup": {{Name: "main.js", Path: "bundles/notes-cleanup/main.js"}},
	}

	req := registry.ProvisionRequest{Environment: env}
	spec1, secretEnv1, err := buildWorkerdSpec(req, prog, "/tmp/work", "/tmp/work/data", 29999, "tok123",
		[]*Server{notesServer, workerServer}, []*Job{cleanupJob}, []workerdBuiltSite{{site: site, root: "/tmp/site/dist"}},
		mods, map[string]string{"NotesConfig.API_SECRET": secretVal}, nil)
	if err != nil {
		t.Fatalf("buildWorkerdSpec: %v", err)
	}
	capnp1, err := renderWorkerdCapnp(spec1)
	if err != nil {
		t.Fatalf("renderWorkerdCapnp: %v", err)
	}
	spec2, _, err := buildWorkerdSpec(req, prog, "/tmp/work", "/tmp/work/data", 29999, "tok123",
		[]*Server{notesServer, workerServer}, []*Job{cleanupJob}, []workerdBuiltSite{{site: site, root: "/tmp/site/dist"}},
		mods, map[string]string{"NotesConfig.API_SECRET": secretVal}, nil)
	if err != nil {
		t.Fatalf("buildWorkerdSpec (2): %v", err)
	}
	capnp2, err := renderWorkerdCapnp(spec2)
	if err != nil {
		t.Fatalf("renderWorkerdCapnp (2): %v", err)
	}
	if capnp1 != capnp2 {
		t.Fatal("renderWorkerdCapnp output is not deterministic")
	}
	// Workers, sites and the control Worker use the deployed application's
	// default. The six backing services keep their independent date.
	for date, want := range map[string]int{
		workerdconfig.DefaultCompatibilityDate:  len(spec1.Workers) + len(spec1.Sites) + 1,
		workerdconfig.InternalCompatibilityDate: 6,
	} {
		if got := strings.Count(capnp1, `compatibilityDate = "`+date+`"`); got != want {
			t.Errorf("got %d Workers using %s, want %d", got, date, want)
		}
	}

	// Secret value MUST NEVER appear in config.capnp, only in secretEnv.
	if strings.Contains(capnp1, secretVal) {
		t.Fatal("secret value leaked into config.capnp")
	}
	joinedSecretEnv := strings.Join(secretEnv1, "\n")
	if !strings.Contains(joinedSecretEnv, "WORKERD_SECRET_NOTESCONFIG_API_SECRET="+secretVal) {
		t.Fatalf("expected WORKERD_SECRET_NOTESCONFIG_API_SECRET in secretEnv, got %v", secretEnv1)
	}

	// Verify key sections in capnp1.
	for _, want := range []string{
		`bundled = "/workerd/d1.js"`,
		`bundled = "/workerd/r2.js"`,
		`bundled = "/workerd/workflows.js"`,
		`bundled = "/workerd/cron.js"`,
		`bundled = "/workerd/secrets-store.js"`,
		`esModule = embed "memorystore-object.js"`,
		`esModule = embed "site.js"`,
		`(name = "ext-billing-api", external = (address = "127.0.0.1:20102", http = ()))`,
		`(name = "NOTES_DB_DATABASE_D1_BINDING", text = "NOTES_DB_DATABASE")`,
		`(name = "LEDGER_DB_DATABASE_URL", text = "postgres://postgres@127.0.0.1:30100/ledger_db?sslmode=disable")`,
		`(name = "UPLOADS_BUCKET_BINDING", text = "UPLOADS_BUCKET")`,
		`(name = "CACHE_MEMORY_STORE_DURABLE_OBJECT_BINDING", text = "CACHE_MEMORY_STORE")`,
		`(name = "BILLING_SERVICE_BINDING_NAME", text = "BILLING_SERVICE")`,
		`(name = "OTEL_EXPORTER_OTLP_ENDPOINT", text = "http://127.0.0.1:4318")`,
		`(name = "QUEUE_WAKES"`,
		`className = "QueueWake"`,
		`className = "JobRun"`,
		`wasm = embed "bundles/notes-api/superscalar_wasm_bg.wasm"`,
		`address = "127.0.0.1:20101"`,
		`address = "127.0.0.1:20103"`,
	} {
		if !strings.Contains(capnp1, want) {
			t.Errorf("generated config.capnp missing %q\n--- config.capnp ---\n%s", want, capnp1)
		}
	}
	for _, forbid := range []string{
		`NOTES_DB_DATABASE_URL`,
		`UPLOADS_BUCKET_ENDPOINT`,
		`CACHE_MEMORY_STORE_URL`,
		`CACHE_MEMORY_STORE_AUTH`,
		`OTEL_SERVICE_NAME`,
	} {
		if strings.Contains(capnp1, forbid) {
			t.Errorf("generated config.capnp should not contain %q", forbid)
		}
	}

	// Verify site origin JSON has binding for TS notes-api and url for Go billing-api.
	if len(spec1.Sites) != 1 {
		t.Fatalf("expected 1 site, got %d", len(spec1.Sites))
	}
	var origin []map[string]string
	if err := json.Unmarshal([]byte(spec1.Sites[0].OriginJSON), &origin); err != nil {
		t.Fatalf("unmarshal SITE_ORIGIN: %v", err)
	}
	if len(origin) != 2 {
		t.Fatalf("expected 2 origin entries, got %v", origin)
	}
	byPath := map[string]map[string]string{}
	for _, entry := range origin {
		byPath[entry["path"]] = entry
	}
	if byPath[ir.SiteDevAPIPrefix+"notes-api"]["binding"] == "" {
		t.Errorf("expected TS origin notes-api to use native service binding, got %v", byPath[ir.SiteDevAPIPrefix+"notes-api"])
	}
	if byPath[ir.SiteDevAPIPrefix+"billing-api"]["url"] != "http://127.0.0.1:20102" {
		t.Errorf("expected Go origin billing-api to use loopback URL, got %v", byPath[ir.SiteDevAPIPrefix+"billing-api"])
	}
}

func TestWorkerdPurgeRemovesWorkerdDirWithoutDocker(t *testing.T) {
	stateDir := t.TempDir()
	workDir := filepath.Join(stateDir, WorkerdDir)
	if err := os.MkdirAll(filepath.Join(workDir, "data", "d1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "data", "d1", "state.sqlite"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := &ir.ResolvedEnvironment{
		Stack:       "shop",
		Environment: "Dev",
		Target:      Target,
		Values:      map[string]any{"runtime": RuntimeWorkerd},
		Deployables: []*ir.ResolvedDeployable{
			{Name: "shop-api", Kind: ir.DeployableServer, Language: registry.APILanguageTypeScript},
			{Name: "uploads", Kind: ir.DeployableBucket},
			{Name: "cache", Kind: ir.DeployableMemoryStore},
		},
		Edges: []*ir.Edge{
			{ID: "e1", Kind: ir.EdgeBucket, From: "shop-api", To: "uploads", Service: ir.ServiceRef{Name: "uploads"}},
			{ID: "e2", Kind: ir.EdgeMemoryStore, From: "shop-api", To: "cache", Service: ir.ServiceRef{Name: "cache"}},
		},
		Resources: &ir.ResourceGraph{
			Resources: []*ir.Resource{
				{ID: StorageContainer, Type: TypeContainer, Properties: map[string]any{
					"name": "storage", "image": DefaultStorageImage,
					"ports": []any{map[string]any{"host": Loopback, "hostPort": 23001, "containerPort": storagePort}},
				}},
				{ID: MemoryStoreContainer, Type: TypeContainer, Properties: map[string]any{
					"name": "ms", "image": DefaultMemoryStoreImage,
					"ports": []any{map[string]any{"host": Loopback, "hostPort": 26001, "containerPort": memoryStorePort}},
				}},
			},
		},
	}

	// Runner that fails if docker is ever looked up or executed.
	noDocker := &noDockerRunner{t: t}
	var out bytes.Buffer
	p := &Provisioner{Runner: noDocker, Out: &out, Runtime: RuntimeWorkerd}
	req := registry.ProvisionRequest{
		Environment: env,
		Backend:     StateBackend(stateDir),
	}

	// Destroy keeps <stateDir>/workerd/data and never touches docker.
	if err := p.Destroy(context.Background(), req); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if _, err := os.Stat(workDir); err != nil {
		t.Fatalf("Destroy should preserve %s: %v", workDir, err)
	}

	// Purge removes <stateDir>/workerd completely and never touches docker.
	if err := p.Purge(context.Background(), req); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	if _, err := os.Stat(workDir); !os.IsNotExist(err) {
		t.Fatalf("Purge should remove %s, stat err = %v", workDir, err)
	}
}

type noDockerRunner struct {
	t *testing.T
	execRunner
}

func (r *noDockerRunner) LookPath(name string) (string, error) {
	if name == "docker" {
		r.t.Fatalf("unexpected docker LookPath call in zero-Docker workerd mode")
	}
	return r.execRunner.LookPath(name)
}
