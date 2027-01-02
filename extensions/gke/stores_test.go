package gke_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/extensions/gcp"
	"github.com/parable-work/superschematic/extensions/gke"
	"github.com/parable-work/superschematic/extensions/kubernetes"
	"github.com/parable-work/superschematic/generator"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
)

type fakeCloud struct {
	gcp.Cloud
	objects map[string][]byte
	gen     map[string]int64
	secrets map[string][]byte
}

func newFakeCloud() *fakeCloud {
	return &fakeCloud{
		objects: map[string][]byte{},
		gen:     map[string]int64{},
		secrets: map[string][]byte{},
	}
}

func (f *fakeCloud) key(bucket, object string) string { return bucket + "/" + object }

func (f *fakeCloud) ReadObject(_ context.Context, bucket, object string) ([]byte, error) {
	b, ok := f.objects[f.key(bucket, object)]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return slices.Clone(b), nil
}

func (f *fakeCloud) WriteObject(_ context.Context, bucket, object string, data []byte) error {
	k := f.key(bucket, object)
	f.objects[k] = slices.Clone(data)
	f.gen[k]++
	return nil
}

func (f *fakeCloud) DeleteObject(_ context.Context, bucket, object string) error {
	k := f.key(bucket, object)
	delete(f.objects, k)
	return nil
}

func (f *fakeCloud) CreateObject(_ context.Context, bucket, object string, data []byte) error {
	k := f.key(bucket, object)
	if _, exists := f.objects[k]; exists {
		return fs.ErrExist
	}
	f.objects[k] = slices.Clone(data)
	f.gen[k]++
	return nil
}

func (f *fakeCloud) ReadObjectGeneration(_ context.Context, bucket, object string) ([]byte, int64, error) {
	k := f.key(bucket, object)
	b, ok := f.objects[k]
	if !ok {
		return nil, 0, fs.ErrNotExist
	}
	return slices.Clone(b), f.gen[k], nil
}

func (f *fakeCloud) DeleteObjectGeneration(_ context.Context, bucket, object string, generation int64) (bool, error) {
	k := f.key(bucket, object)
	if _, ok := f.objects[k]; !ok || f.gen[k] != generation {
		return false, nil
	}
	delete(f.objects, k)
	return true, nil
}

func (f *fakeCloud) SecretHasValue(_ context.Context, project, secret string) (bool, error) {
	_, ok := f.secrets[project+"/"+secret]
	return ok, nil
}

func (f *fakeCloud) AddSecretVersion(_ context.Context, project, secret string, value []byte) error {
	f.secrets[project+"/"+secret] = slices.Clone(value)
	return nil
}

func (f *fakeCloud) AccessSecret(_ context.Context, project, secret string) ([]byte, error) {
	v, ok := f.secrets[project+"/"+secret]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return slices.Clone(v), nil
}

func TestGKEStateStoreAndSecrets(t *testing.T) {
	fc := newFakeCloud()
	reg := gkeStoreRegistry(t, fc)
	target, ok := reg.Target(gke.Target)
	if !ok {
		t.Fatal("missing gke target")
	}
	if target.State == nil || target.Secrets == nil || target.Builder == nil {
		t.Fatalf("expected State, Secrets, Builder registered on gke target")
	}

	ctx := context.Background()
	env := &ir.ResolvedEnvironment{
		Stack:       "demo-stack",
		Environment: "Staging",
		Values: map[string]any{
			"project":     "acme-dev",
			"region":      "us-east1",
			"cluster":     "acme-dev-cluster",
			"namespace":   "demo-ns",
			"stateBucket": "acme-dev-pulumi-state",
			"statePrefix": "/superschematic-e2e/",
			"stateKmsKey": "projects/acme-dev/locations/us-east1/keyRings/pulumi/cryptoKeys/state",
		},
	}

	backend, err := target.State.Backend(ctx, env)
	if err != nil {
		t.Fatalf("Backend: %v", err)
	}
	if backend.URL != "gs://acme-dev-pulumi-state/superschematic-e2e" {
		t.Fatalf("URL = %q, want gs://acme-dev-pulumi-state/superschematic-e2e", backend.URL)
	}
	if backend.SecretsProvider != "gcpkms://projects/acme-dev/locations/us-east1/keyRings/pulumi/cryptoKeys/state" {
		t.Fatalf("SecretsProvider = %q", backend.SecretsProvider)
	}
	if backend.Env["GOOGLE_PROJECT"] != "acme-dev" || backend.Env["GOOGLE_REGION"] != "us-east1" {
		t.Fatalf("Backend.Env = %+v", backend.Env)
	}

	// Default bucket/KMS when overrides are omitted.
	defaultEnv := &ir.ResolvedEnvironment{
		Stack:       "demo-stack",
		Environment: "Prod",
		Values: map[string]any{
			"project":   "acme-prod",
			"region":    "us-east1",
			"cluster":   "acme-prod-cluster",
			"namespace": "demo-ns",
		},
	}
	defBackend, err := target.State.Backend(ctx, defaultEnv)
	if err != nil {
		t.Fatalf("default Backend: %v", err)
	}
	if defBackend.URL != "gs://acme-prod-superschematic-state" {
		t.Fatalf("default URL = %q", defBackend.URL)
	}
	if defBackend.SecretsProvider != "gcpkms://projects/acme-prod/locations/us-east1/keyRings/superschematic/cryptoKeys/pulumi-state" {
		t.Fatalf("default SecretsProvider = %q", defBackend.SecretsProvider)
	}

	// Manifest read/write/delete under statePrefix.
	run := registry.Run{Environment: env}
	if _, err := target.State.ReadManifest(ctx, run); !errors.Is(err, registry.ErrNoManifest) {
		t.Fatalf("ReadManifest before write = %v, want ErrNoManifest", err)
	}
	if err := target.State.WriteManifest(ctx, run, []byte(`{"ok":true}`)); err != nil {
		t.Fatalf("WriteManifest: %v", err)
	}
	got, err := target.State.ReadManifest(ctx, run)
	if err != nil || string(got) != `{"ok":true}` {
		t.Fatalf("ReadManifest = %q, %v", got, err)
	}
	if _, ok := fc.objects["acme-dev-pulumi-state/superschematic-e2e/superschematic/manifests/demo-stack/Staging.json"]; !ok {
		t.Fatalf("expected prefixed manifest object in bucket, got keys: %v", fc.objects)
	}
	if err := target.State.DeleteManifest(ctx, run); err != nil {
		t.Fatalf("DeleteManifest: %v", err)
	}

	// StateLocker lock/contention/unlock.
	locker, ok := target.State.(registry.StateLocker)
	if !ok {
		t.Fatal("gke stateStore must implement registry.StateLocker")
	}
	lock := registry.DeployLock{ID: "lock-1", Run: "staging", Operation: "deploy", Holder: "tester"}
	if err := locker.Lock(ctx, run, lock); err != nil {
		t.Fatalf("Lock: %v", err)
	}
	var heldErr *registry.LockHeldError
	if err := locker.Lock(ctx, run, registry.DeployLock{ID: "lock-2"}); !errors.As(err, &heldErr) || heldErr.Lock.ID != "lock-1" {
		t.Fatalf("expected LockHeldError for lock-1, got %v", err)
	}
	if err := locker.Unlock(ctx, run, "lock-1"); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if held, err := locker.ReadLock(ctx, run); err != nil || held != nil {
		t.Fatalf("ReadLock after unlock = %+v, %v", held, err)
	}

	// SecretStore round-trip.
	if err := target.Secrets.Set(ctx, env, "DNS_TOKEN", []byte("tok-val")); err != nil {
		t.Fatalf("Secrets.Set: %v", err)
	}
	exists, err := target.Secrets.Exists(ctx, env, "DNS_TOKEN")
	if err != nil || !exists {
		t.Fatalf("Secrets.Exists = %v, %v", exists, err)
	}
	val, err := target.Secrets.Get(ctx, env, "DNS_TOKEN")
	if err != nil || string(val) != "tok-val" {
		t.Fatalf("Secrets.Get = %q, %v", val, err)
	}

	// Local file:// stateUrl round-trip (manifests + locks).
	localDir := t.TempDir()
	localEnv := &ir.ResolvedEnvironment{
		Stack:       "demo-stack",
		Environment: "Smoke",
		Values: map[string]any{
			"project":     "acme-dev",
			"region":      "us-east1",
			"cluster":     "acme-dev-cluster",
			"namespace":   "demo-smoke",
			"stateUrl":    "file://" + localDir,
			"stateKmsKey": "passphrase",
		},
	}
	localBackend, err := target.State.Backend(ctx, localEnv)
	if err != nil {
		t.Fatalf("local Backend: %v", err)
	}
	if localBackend.URL != "file://"+localDir || localBackend.SecretsProvider != "passphrase" {
		t.Fatalf("localBackend = %+v", localBackend)
	}
	localRun := registry.Run{Environment: localEnv}
	if err := target.State.WriteManifest(ctx, localRun, []byte(`{"local":true}`)); err != nil {
		t.Fatalf("local WriteManifest: %v", err)
	}
	if data, err := target.State.ReadManifest(ctx, localRun); err != nil || string(data) != `{"local":true}` {
		t.Fatalf("local ReadManifest = %q, %v", data, err)
	}
	if err := locker.Lock(ctx, localRun, lock); err != nil {
		t.Fatalf("local Lock: %v", err)
	}
	if err := locker.Unlock(ctx, localRun, "lock-1"); err != nil {
		t.Fatalf("local Unlock: %v", err)
	}
}

func TestGKEProviderAndCreateNamespace(t *testing.T) {
	reg := assembleGKE(t)
	api := ir.ServiceRef{Name: "collector", Kind: ir.SchemaKindAPI}
	s := &ir.Stack{
		Name:   "collector-stack",
		Deploy: []ir.ServiceRef{api},
		Environments: []*ir.Environment{{
			Name:   "Smoke",
			Target: gke.Target,
			Values: map[string]any{
				"project":         "acme-dev",
				"region":          "us-east1",
				"cluster":         "acme-dev-cluster",
				"namespace":       "smoke-ns",
				"createNamespace": true,
			},
		}},
	}
	services := []stack.Service{
		{Name: "collector", Kind: ir.SchemaKindAPI, Language: registry.APILanguageRust, Operations: []stack.Operation{{Name: "Health.check"}}},
	}
	env, err := stack.Resolve(reg, stack.Input{Stack: s, Services: services, Environment: "Smoke"})
	if err != nil {
		t.Fatalf("Resolve(Smoke): %v", err)
	}
	prov := env.Resources.Resource("gke.provider")
	if prov == nil || prov.Type != gke.TypeK8sProvider {
		t.Fatalf("missing gke.provider resource: %+v", prov)
	}
	if prov.Properties["context"] != "gke_acme-dev_us-east1_acme-dev-cluster" {
		t.Fatalf("provider context = %v", prov.Properties["context"])
	}
	if prov.Properties["namespace"] != "smoke-ns" {
		t.Fatalf("provider namespace = %v, want smoke-ns", prov.Properties["namespace"])
	}
	ns := env.Resources.Resource("gke.namespace")
	if ns == nil || ns.Type != gke.TypeNamespace || ns.Provider != "gke.provider" {
		t.Fatalf("missing or invalid gke.namespace resource: %+v", ns)
	}
	dep := env.Resources.Resource("collector.deployment")
	if dep == nil || dep.Provider != "gke.provider" {
		t.Fatalf("collector.deployment Provider = %q, want gke.provider", dep.Provider)
	}
	if !slices.Contains(dep.DependsOn, "gke.namespace") {
		t.Fatalf("collector.deployment DependsOn = %v, want gke.namespace", dep.DependsOn)
	}
}

func TestGKEStatePrefixDoesNotDoubleSuperschematic(t *testing.T) {
	fc := newFakeCloud()
	reg := gkeStoreRegistry(t, fc)
	target, _ := reg.Target(gke.Target)
	env := &ir.ResolvedEnvironment{
		Stack:       "settings-api-stack",
		Environment: "Staging",
		Target:      gke.Target,
		Values: map[string]any{
			"project":     "acme-staging",
			"region":      "us-east1",
			"cluster":     "acme-staging-cluster",
			"namespace":   "settings-api",
			"stateBucket": "acme-pulumi-state",
			"statePrefix": "superschematic",
		},
	}
	run := registry.Run{Environment: env}
	if err := target.State.WriteManifest(context.Background(), run, []byte(`{"ok":true}`)); err != nil {
		t.Fatalf("WriteManifest: %v", err)
	}
	wantKey := "acme-pulumi-state/superschematic/manifests/settings-api-stack/Staging.json"
	if _, ok := fc.objects[wantKey]; !ok {
		t.Fatalf("manifest written to %v, want key %q (no doubled superschematic/ prefix)", fc.objects, wantKey)
	}
}

func TestGKESecretStoreSkipsCloudWhenProvidedByExistingK8sSecret(t *testing.T) {
	fc := newFakeCloud()
	reg := gkeStoreRegistry(t, fc)
	target, _ := reg.Target(gke.Target)
	env := &ir.ResolvedEnvironment{
		Stack:       "settings-api-stack",
		Environment: "Staging",
		Target:      gke.Target,
		Values: map[string]any{
			"project":   "acme-staging",
			"region":    "us-east1",
			"cluster":   "acme-staging-cluster",
			"namespace": "settings-api",
		},
		Deployables: []*ir.ResolvedDeployable{
			{
				Name: "settings-api",
				Settings: map[string]any{
					"existingSecrets": []any{
						map[string]any{
							"env":  "SETTINGS_API_JWT_PRIVATE_KEY",
							"name": "settings-api-jwt",
							"key":  "private-key",
						},
					},
				},
			},
			{
				Name: "disabled-reader",
				Settings: map[string]any{
					"disabled": true,
				},
			},
		},
		Secrets: []*ir.StackSecret{
			{
				ID:      "SettingsApiConfig.SETTINGS_API_JWT_PRIVATE_KEY",
				Field:   "SETTINGS_API_JWT_PRIVATE_KEY",
				Readers: []string{"settings-api", "disabled-reader"},
			},
			{
				ID:      "SettingsApiConfig.UNBOUND_CLOUD_SECRET",
				Field:   "UNBOUND_CLOUD_SECRET",
				Readers: []string{"settings-api"},
			},
		},
	}

	// K8s existingSecrets-backed secret must report Exists=true without touching GCP Secret Manager.
	ok, err := target.Secrets.Exists(context.Background(), env, "SettingsApiConfig.SETTINGS_API_JWT_PRIVATE_KEY")
	if err != nil || !ok {
		t.Fatalf("Exists(existingSecrets-backed) = %v, %v; want true, nil", ok, err)
	}
	// Unbound secret still falls through to GCP Secret Manager (false when absent).
	ok, err = target.Secrets.Exists(context.Background(), env, "SettingsApiConfig.UNBOUND_CLOUD_SECRET")
	if err != nil || ok {
		t.Fatalf("Exists(unbound) = %v, %v; want false, nil", ok, err)
	}

	// With secretsMode="kubernetes", even unbound optional secrets skip GCP Secret Manager.
	env.Values["secretsMode"] = "kubernetes"
	ok, err = target.Secrets.Exists(context.Background(), env, "SettingsApiConfig.UNBOUND_CLOUD_SECRET")
	if err != nil || !ok {
		t.Fatalf("Exists(secretsMode=kubernetes) = %v, %v; want true, nil", ok, err)
	}
}

func gkeStoreRegistry(t *testing.T, cloud gcp.Cloud) *registry.Registry {
	t.Helper()
	ext := gcp.Extension{Cloud: cloud}
	reg, err := generator.Assemble(registry.DefaultNaming(), ext, kubernetes.Extension{}, gke.Extension{GCP: ext}, pulumiStub{})
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

func TestGKEExternalSecretSync(t *testing.T) {
	cloud := newFakeCloud()
	reg := gkeStoreRegistry(t, cloud)
	target, _ := reg.Target(gke.Target)
	const id = "PaymentsSecrets.API_KEY"
	const k8sName = "shop-paymentssecrets-api-key"
	env := &ir.ResolvedEnvironment{Stack: "Shop", Environment: "Staging", Values: map[string]any{
		"namespace": "shop", "project": "example-shop", "region": "us-east1", "cluster": "example",
	}, Secrets: []*ir.StackSecret{{ID: id}}}
	if err := target.Secrets.Set(t.Context(), env, id, []byte("test-value")); err != nil {
		t.Fatal(err)
	}
	if string(cloud.secrets["example-shop/Shop-PaymentsSecrets-API_KEY"]) != "test-value" {
		t.Fatal("unexpected Secret Manager name")
	}
	if ids, err := target.Secrets.List(t.Context(), env); err != nil || !slices.Equal(ids, []string{id}) {
		t.Fatalf("List: %v, %v", ids, err)
	}
	d := ir.ResolvedDeployable{Name: "ShopAPIServer", Bindings: []*ir.Binding{{Field: "PAYMENT_KEY", Source: ir.BindingSecret, Secret: id}}}
	nodes := lowerResources(t, reg, gke.Deployment, d)
	for _, node := range nodes {
		if node.Type == kubernetes.TypeSecret || node.Type == gcp.TypeSecret {
			t.Errorf("unexpected secret resource %s", node.ID)
		}
	}
	spec := nodes[d.Name+".deployment"].Properties["spec"].(map[string]any)
	pod := spec["template"].(map[string]any)["spec"].(map[string]any)
	container := pod["containers"].([]any)[0].(map[string]any)
	for _, item := range container["env"].([]any) {
		entry := item.(map[string]any)
		if entry["name"] == "PAYMENT_KEY" {
			ref := entry["valueFrom"].(map[string]any)["secretKeyRef"].(map[string]any)
			if ref["name"] != k8sName || ref["key"] != "value" {
				t.Fatalf("unexpected Secret reference %v", ref)
			}
			return
		}
	}
	t.Fatal("missing PAYMENT_KEY binding")
}

type buildCloud struct {
	*fakeCloud
	spec   gcp.BuildSpec
	built  int
	digest string
}

func (c *buildCloud) ImageDigest(_ context.Context, image string) (string, error) {
	if image != c.spec.Image {
		return "", fs.ErrNotExist
	}
	return c.digest, nil
}

func (c *buildCloud) RunBuild(_ context.Context, project, region string, spec gcp.BuildSpec) (*gcp.BuildResult, error) {
	if project != "example-shop" || region != "us-east1" {
		return nil, errors.New("unexpected project or region")
	}
	c.spec = spec
	c.built++
	return &gcp.BuildResult{ID: "example", Digest: c.digest}, nil
}

func TestGKEImageBuild(t *testing.T) {
	cloud := &buildCloud{fakeCloud: newFakeCloud(), digest: "sha256:" + strings.Repeat("a", 64)}
	target, _ := gkeStoreRegistry(t, cloud).Target(gke.Target)
	dep := &ir.ResolvedDeployable{Name: "ShopAPIServer", Kind: ir.DeployableServer, Settings: map[string]any{"image": "registry.example/custom"}}
	env := &ir.ResolvedEnvironment{Stack: "Shop", Environment: "Staging", Values: map[string]any{
		"project": "example-shop", "region": "us-east1", "cluster": "example", "namespace": "shop",
		"stateUrl": "gs://storage-bucket/team/superschematic", "imageRepository": "registry.example/shop",
	}, Deployables: []*ir.ResolvedDeployable{dep}}
	hex := strings.Repeat("b", 64)
	req := registry.BuildRequest{
		Run: registry.Run{Environment: env}, Deployable: dep.Name,
		Context: filepath.Join(t.TempDir(), "context.tar.gz"), ContextDigest: "sha256:" + hex,
		Dockerfile: "dist/Dockerfile", Extend: "local/Dockerfile",
	}
	if err := os.WriteFile(req.Context, []byte("archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		image, err := target.Builder.Build(t.Context(), req)
		if err != nil || image != "registry.example/custom@"+cloud.digest {
			t.Fatalf("Build: %s, %v", image, err)
		}
		req.Context = "missing-on-cache-hit"
	}
	want := gcp.BuildSpec{
		Bucket: "storage-bucket", Object: "team/superschematic/builds/shop/shopapiserver/" + hex + ".tar.gz",
		Image: "registry.example/custom:context-" + hex, Timeout: time.Hour, Dockerfile: req.Dockerfile, Extend: req.Extend,
	}
	if cloud.built != 1 || cloud.spec != want || string(cloud.objects[want.Bucket+"/"+want.Object]) != "archive" {
		t.Fatalf("%d builds: %+v, want one with %+v", cloud.built, cloud.spec, want)
	}
}
