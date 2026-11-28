package cloudflare_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"

	"github.com/parable-work/superschematic/extensions/cloudflare"
)

// fakeTailscaleNet registers an overlay network provider supporting sidecar
// and in-container modes so Cloudflare Containers and Workers refusal can be
// tested cleanly without importing extensions/tailscale.
type fakeTailscaleNet struct{}

func (fakeTailscaleNet) Name() string { return "fake-tailscale-net" }

func (fakeTailscaleNet) Register(r *registry.Registry) error {
	return r.RegisterNetworkPlatform(registry.NetworkPlatformSpec{
		Name:      "fake-tailscale",
		Extension: "fake-tailscale-net",
		Modes:     []registry.NetworkMode{registry.NetworkModeSidecar, registry.NetworkModeInContainer},
		Values:    json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"tailnetId":{"type":"string"}}}`),
		ResourceTypes: map[string]json.RawMessage{
			"fakenet:index/oauth:Oauth": json.RawMessage(`{
				"token": "fakenet:index/oauth:Oauth",
				"inputProperties": {
					"network": {"type": "string"}
				},
				"requiredInputs": ["network"]
			}`),
		},
		Lower: func(ctx registry.NetworkContext) (registry.NetworkLowered, error) {
			oauthID := "net." + ctx.Network.Name + ".oauth"
			runtimes := make(map[string]*ir.NetworkRuntimeSpec, len(ctx.Members))
			for _, m := range ctx.Members {
				runtimes[m.Name] = &ir.NetworkRuntimeSpec{
					Image: "ghcr.io/parable-work/superschematic-net-tailscale:v0.1.0",
					Env: map[string]any{
						"SUPERSCHEMATIC_NET_CONFIG": `{"network":"` + ctx.Network.Name + `"}`,
						"TS_CLIENT_ID":              ir.Output{Resource: oauthID, Name: "id"},
					},
					Secrets: []ir.NetworkSecretRef{{
						Env:   "TS_CLIENT_SECRET",
						Value: ir.Output{Resource: oauthID, Name: "key"},
					}},
				}
			}
			return registry.NetworkLowered{
				Resources: []*ir.Resource{{
					ID:            oauthID,
					Type:          "fakenet:index/oauth:Oauth",
					Phase:         ir.PhaseInfrastructure,
					SecretOutputs: []string{"key"},
					Properties:    map[string]any{"network": ctx.Network.Name},
				}},
				MemberRuntimes: runtimes,
			}, nil
		},
	})
}

func newContainerFixture(t *testing.T, execFn func(*exec.Cmd) error) (*fixture, *registry.Registry) {
	t.Helper()
	f := &fixture{
		cloud:  newFakeCloud(),
		gh:     newFakeGitHub(),
		prov:   &fakeProvisioner{},
		shell:  shell{cloudflare.TokenEnv: engineerToken},
		random: strings.NewReader(strings.Repeat("\x01", 256)),
	}
	ext := cloudflare.Extension{
		Cloud:  f.cloud,
		GitHub: f.gh,
		Getenv: f.shell.getenv,
		Rand:   f.random,
		Exec:   execFn,
	}
	reg, err := registry.Assemble(registry.DefaultNaming(), &stacktest.Extension{}, ext, pulumiStub{prov: f.prov}, fakeTailscaleNet{})
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	f.reg = reg
	return f, reg
}

func TestWorkersRefusesPrivateOverlayNetworkAndSuggestsContainer(t *testing.T) {
	_, reg := newContainerFixture(t, nil)
	s := workersStack()
	s.Networks = []*ir.Network{{
		Name:    "DeviceMesh",
		Members: []ir.DeployableRef{stacktest.Of(stacktest.ShopStorefront)},
		Peers: map[string]*ir.NetworkPeer{
			"macMini": {
				OS: "macos",
				Ports: map[string]*ir.NetworkPort{
					"imessage": {Port: 8090, Protocol: ir.NetworkProtocolHTTP},
				},
			},
		},
	}}
	s.Environments[0].Networks = []*ir.NetworkPlacement{{
		Of:       "DeviceMesh",
		Provider: "fake-tailscale",
		Values:   map[string]any{"tailnetId": "T123"},
	}}

	_, err := stack.Resolve(reg, stack.Input{Stack: s, Environment: "Staging", Services: workersServices()})
	if err == nil {
		t.Fatal("expected cloudflare.workers + private network to fail offline")
	}
	var resErr *stack.Errors
	if !errors.As(err, &resErr) {
		t.Fatalf("expected *stack.Errors, got %T: %v", err, err)
	}
	refusedWith(t, resErr, stack.CodeUnrealizable, cloudflare.Container)
	msg := err.Error()
	if !strings.Contains(msg, cloudflare.Workers) || !strings.Contains(msg, cloudflare.Container) {
		t.Fatalf("error should name %s and suggest %s, got:\n%s", cloudflare.Workers, cloudflare.Container, msg)
	}
}

const testHyperdriveID = "0123456789abcdef0123456789abcdef"

func containerServices() []stack.Service {
	services := workersServices()
	bridgeRef := ir.ServiceRef{Name: "device-bridge", Kind: ir.SchemaKindAPI}
	bridgeDB := ir.ServiceRef{Name: "bridge-db", Kind: ir.SchemaKindDB}
	services = append(services,
		stack.Service{
			Name:     "bridge-db",
			Kind:     ir.SchemaKindDB,
			Dialects: []string{registry.SQLDialectPostgres},
			Queues:   []string{"SyncEvents"},
		},
		stack.Service{
			Name:         "device-bridge",
			Kind:         ir.SchemaKindAPI,
			Language:     registry.APILanguageGo,
			Dependencies: []ir.ServiceRef{bridgeDB},
			Config: &stack.Config{Type: "BridgeConfig", Fields: []stack.ConfigField{
				{Name: "IMESSAGE_URL", Required: true},
				{Name: "API_SECRET", Required: true, Secret: true},
			}},
			Calls:      []ir.ServiceRef{shopPricing},
			Buckets:    []ir.ServiceRef{stacktest.ShopMedia},
			Workers:    []ir.Worker{{Name: "SyncWorker", Queue: "SyncEvents", Concurrency: 4}},
			Operations: []stack.Operation{{Name: "Bridge.send"}},
		},
	)
	for i := range services {
		if services[i].Name == "shop-storefront" {
			services[i].Calls = append(services[i].Calls, bridgeRef)
		}
	}
	return services
}

func TestCloudflareContainerWithPrivateNetworkAndMixedWorkers(t *testing.T) {
	_, reg := newContainerFixture(t, nil)

	// Mix TypeScript Workers (shop-storefront, shop-pricing) and a Go Cloudflare
	// Container (device-bridge) + Go container worker (SyncWorker) + R2 bucket +
	// Hyperdrive DB in the same environment, with device-bridge attached to
	// DeviceMesh and reading a { peer } loopback URL plus R2 and calling shop-pricing.
	bridgeRef := ir.ServiceRef{Name: "device-bridge", Kind: ir.SchemaKindAPI}
	bridgeDB := ir.ServiceRef{Name: "bridge-db", Kind: ir.SchemaKindDB}
	envValues := map[string]any{"accountId": accountID, "workersSubdomain": "acme", "secretsStoreId": storeID}
	s := &ir.Stack{
		Name:   "hybrid-stack",
		Deploy: []ir.ServiceRef{stacktest.ShopStorefront, shopPricing, bridgeRef},
		Expose: []ir.DeployableRef{stacktest.Of(stacktest.ShopStorefront), stacktest.Of(bridgeRef)},
		Networks: []*ir.Network{{
			Name: "DeviceMesh",
			Members: []ir.DeployableRef{
				stacktest.Of(bridgeRef),
				stacktest.WorkerOf(bridgeRef, "SyncWorker"),
			},
			Peers: map[string]*ir.NetworkPeer{
				"macMini": {
					OS: "macos",
					Ports: map[string]*ir.NetworkPort{
						"imessage": {Port: 8090, Protocol: ir.NetworkProtocolHTTP},
					},
					Calls: []ir.DeployableRef{stacktest.Of(bridgeRef)},
				},
			},
		}},
		Environments: []*ir.Environment{{
			Name:   "Staging",
			Target: cloudflare.Target,
			Values: envValues,
			Settings: []*ir.DeployableSettings{
				{
					Of:     stacktest.Of(bridgeDB),
					Values: map[string]any{"hyperdrive": testHyperdriveID},
				},
				{
					Of:       stacktest.Of(bridgeRef),
					Platform: cloudflare.Container,
					Values:   map[string]any{"instanceType": "standard-1", "minInstances": float64(1), "maxInstances": float64(4)},
					Env: map[string]ir.EnvValue{
						"IMESSAGE_URL": {Peer: &ir.PeerRef{Network: "DeviceMesh", Peer: "macMini", Port: "imessage"}},
					},
				},
				{
					Of:       stacktest.WorkerOf(bridgeRef, "SyncWorker"),
					Platform: cloudflare.ContainerWorker,
				},
			},
			Networks: []*ir.NetworkPlacement{{
				Of:       "DeviceMesh",
				Provider: "fake-tailscale",
				Values:   map[string]any{"tailnetId": "T123"},
			}},
		}},
	}

	env, err := stack.Resolve(reg, stack.Input{Stack: s, Environment: "Staging", Services: containerServices()})
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}

	// Verify device-bridge is a Cloudflare Container with ArtifactImage and in-container mode.
	api := env.Deployable("device-bridge")
	if api == nil || api.Platform != cloudflare.Container || api.Artifact != ir.ArtifactImage || !api.HasImage() {
		t.Fatalf("unexpected device-bridge deployable: %+v", api)
	}
	if len(api.Networks) != 1 || api.Networks[0].Mode != ir.NetworkModeInContainer || api.Networks[0].Inbound == nil {
		t.Fatalf("unexpected device-bridge networks: %+v", api.Networks)
	}

	// Verify WorkerVersion schema-validated properties on device-bridge.version.
	ver := env.Resources.Resource("device-bridge.version")
	if ver == nil {
		t.Fatal("missing device-bridge.version")
	}
	if ver.Properties["mainModule"] != cloudflare.ContainerModule {
		t.Fatalf("mainModule = %v, want %s", ver.Properties["mainModule"], cloudflare.ContainerModule)
	}
	ctrs := ver.Properties["containers"].([]any)
	if len(ctrs) != 1 || ctrs[0].(map[string]any)["className"] != cloudflare.ContainerClassName {
		t.Fatalf("unexpected containers block: %+v", ctrs)
	}
	migs := ver.Properties["migrations"].(map[string]any)
	if migs["newTag"] != "v1" {
		t.Fatalf("unexpected migrations block: %+v", migs)
	}

	bindings := map[string]map[string]any{}
	for _, b := range ver.Properties["bindings"].([]any) {
		m := b.(map[string]any)
		bindings[m["name"].(string)] = m
	}
	if bindings[cloudflare.ContainerBindingName]["type"] != "durable_object_namespace" {
		t.Fatalf("APP_CONTAINER binding = %+v", bindings[cloudflare.ContainerBindingName])
	}
	if bindings["IMESSAGE_URL"]["type"] != "plain_text" || !strings.HasPrefix(bindings["IMESSAGE_URL"]["text"].(string), "http://127.0.0.1:1800") {
		t.Fatalf("IMESSAGE_URL binding = %+v", bindings["IMESSAGE_URL"])
	}
	if bindings["TS_CLIENT_SECRET"]["type"] != "secret_text" {
		t.Fatalf("TS_CLIENT_SECRET binding = %+v, want secret_text", bindings["TS_CLIENT_SECRET"])
	}
	if bindings["SHOP_PRICING_SERVICE"]["type"] != "service" {
		t.Fatalf("SHOP_PRICING_SERVICE binding = %+v, want service", bindings["SHOP_PRICING_SERVICE"])
	}
	if bindings["SHOP_MEDIA_BUCKET"]["type"] != "r2_bucket" {
		t.Fatalf("SHOP_MEDIA_BUCKET binding = %+v, want r2_bucket", bindings["SHOP_MEDIA_BUCKET"])
	}
	if bindings[cloudflare.ContainerKeepAliveBind]["text"] != "true" {
		t.Fatalf("CONTAINER_KEEP_ALIVE = %+v, want true for inbound peer", bindings[cloudflare.ContainerKeepAliveBind])
	}
	if bindings[cloudflare.ContainerSleepBinding]["text"] != "0s" {
		t.Fatalf("CONTAINER_SLEEP_AFTER = %+v, want 0s for inbound peer", bindings[cloudflare.ContainerSleepBinding])
	}

	// Verify CONTAINER_IMAGE gets pinned by stack.PinImages.
	wantRepo := cloudflare.ContainerImageRepo(accountID, "hybrid-stack", "device-bridge")
	digest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	pinned, err := stack.PinImages(env, map[string]string{"device-bridge": wantRepo + "@" + digest})
	if err != nil {
		t.Fatalf("PinImages: %v", err)
	}
	var gotPinned string
	for _, b := range pinned.Resources.Resource("device-bridge.version").Properties["bindings"].([]any) {
		m := b.(map[string]any)
		if m["name"] == cloudflare.ContainerImageBinding {
			gotPinned = m["text"].(string)
		}
	}
	if gotPinned != wantRepo+"@"+digest {
		t.Fatalf("pinned CONTAINER_IMAGE = %q, want %q", gotPinned, wantRepo+"@"+digest)
	}

	// Verify container-worker is non-public (workers.dev disabled).
	wk := env.Resources.Resource("device-bridge-sync-worker.worker")
	if wk == nil {
		t.Fatal("missing container-worker worker node")
	}
	sub := wk.Properties["subdomain"].(map[string]any)
	if sub["enabled"] != false || sub["previewsEnabled"] != false {
		t.Fatalf("container-worker must not be public: %+v", sub)
	}

	// Verify BootstrapEnvironment includes Containers Write/Read for container envs.
	bootEnv, err := cloudflare.BootstrapEnvironment(env, permissionGroups)
	if err != nil {
		t.Fatalf("BootstrapEnvironment: %v", err)
	}
	deployerJSON, _ := json.Marshal(bootEnv.Resources.Resource("deployer").Properties)
	if !strings.Contains(string(deployerJSON), permissionGroupID("Containers Write")) {
		t.Fatalf("expected deployer token to include Containers Write group ID")
	}
}

func permissionGroupID(name string) string {
	for _, g := range permissionGroups {
		if g.Name == name {
			return g.ID
		}
	}
	return ""
}

func TestCloudflareContainerRefusesMultipleNetworks(t *testing.T) {
	_, reg := newContainerFixture(t, nil)
	envValues := map[string]any{"accountId": accountID, "workersSubdomain": "acme", "secretsStoreId": storeID}
	s := &ir.Stack{
		Name:   "dual-net",
		Deploy: []ir.ServiceRef{shopPricing},
		Networks: []*ir.Network{
			{Name: "MeshA", Members: []ir.DeployableRef{stacktest.Of(shopPricing)}},
			{Name: "MeshB", Members: []ir.DeployableRef{stacktest.Of(shopPricing)}},
		},
		Environments: []*ir.Environment{{
			Name:   "Staging",
			Target: cloudflare.Target,
			Values: envValues,
			Settings: []*ir.DeployableSettings{{
				Of:       stacktest.Of(shopPricing),
				Platform: cloudflare.Container,
			}},
			Networks: []*ir.NetworkPlacement{
				{Of: "MeshA", Provider: "fake-tailscale"},
				{Of: "MeshB", Provider: "fake-tailscale"},
			},
		}},
	}
	_, err := stack.Resolve(reg, stack.Input{Stack: s, Environment: "Staging", Services: workersServices()})
	if err == nil || !strings.Contains(err.Error(), "one in-container network companion") {
		t.Fatalf("expected multi-network refusal on cloudflare.container, got: %v", err)
	}
}

func TestContainerBuilderWrapsNetworkAndPushes(t *testing.T) {
	// Verify deterministic wrapper Dockerfile format directly.
	wrapper := cloudflare.WrapNetworkDockerfile(
		"registry.cloudflare.com/acc/app:base-123",
		"ghcr.io/parable-work/superschematic-net-tailscale:v0.1.0",
		"/superschematic-net-tailscale",
		"/usr/local/bin/superschematic-net",
		[]string{"/app/server", "--port", "8080"},
	)
	for _, want := range []string{
		"FROM ghcr.io/parable-work/superschematic-net-tailscale:v0.1.0 AS superschematic_net",
		"FROM registry.cloudflare.com/acc/app:base-123",
		"COPY --from=superschematic_net /superschematic-net-tailscale /usr/local/bin/superschematic-net",
		`ENTRYPOINT ["/usr/local/bin/superschematic-net","--exec","--"]`,
		`CMD ["/app/server","--port","8080"]`,
	} {
		if !strings.Contains(wrapper, want) {
			t.Fatalf("wrapper Dockerfile missing %q:\n%s", want, wrapper)
		}
	}

	// Build a minimal tar.gz context with a Dockerfile.
	tmp := t.TempDir()
	ctxPath := filepath.Join(tmp, "ctx.tar.gz")
	var tarBuf bytes.Buffer
	gz := gzip.NewWriter(&tarBuf)
	tw := tar.NewWriter(gz)
	df := []byte("FROM scratch\nENTRYPOINT [\"/server\"]\n")
	if err := tw.WriteHeader(&tar.Header{Name: "Dockerfile", Mode: 0o644, Size: int64(len(df))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(df); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gz.Close()
	if err := os.WriteFile(ctxPath, tarBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(tarBuf.Bytes())
	ctxDigest := "sha256:" + hex.EncodeToString(sum[:])

	wantDigest := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var cmds [][]string
	var loginStdin string
	f, _ := newContainerFixture(t, func(cmd *exec.Cmd) error {
		cmds = append(cmds, append([]string{}, cmd.Args...))
		if len(cmd.Args) >= 2 {
			switch cmd.Args[1] {
			case "inspect":
				_, _ = fmt.Fprint(cmd.Stdout, `{"Entrypoint":["/server"],"Cmd":["--serve"]}`)
			case "login":
				if cmd.Stdin != nil {
					var b bytes.Buffer
					_, _ = b.ReadFrom(cmd.Stdin)
					loginStdin = b.String()
				}
			case "push":
				_, _ = fmt.Fprintf(cmd.Stdout, "pushed digest: %s\n", wantDigest)
			}
		}
		return nil
	})

	env := &ir.ResolvedEnvironment{
		Version:     ir.ResolvedEnvironmentVersion,
		Stack:       "hybrid-stack",
		Environment: "Staging",
		Target:      cloudflare.Target,
		Values:      map[string]any{"accountId": accountID},
		Deployables: []*ir.ResolvedDeployable{{
			Name:         "shop-api",
			Kind:         ir.DeployableServer,
			Platform:     cloudflare.Container,
			ResourceName: "hybrid-stack-staging-shop-api",
			Artifact:     ir.ArtifactImage,
			Settings:     map[string]any{"instanceType": "standard-1", "maxInstances": float64(2)},
			Networks: []*ir.ResolvedNetworkAttachment{{
				Network:  "DeviceMesh",
				Provider: "fake-tailscale",
				Mode:     ir.NetworkModeInContainer,
				Runtime: &ir.NetworkRuntimeSpec{
					Image: "ghcr.io/parable-work/superschematic-net-tailscale:v0.1.0",
				},
			}},
		}},
	}

	target := f.target(t)
	if target.Builder == nil {
		t.Fatal("expected cloudflare target to register ImageBuilder")
	}
	ref, err := target.Builder.Build(context.Background(), registry.BuildRequest{
		Run:           registry.Run{Environment: env},
		Deployable:    "shop-api",
		Context:       ctxPath,
		ContextDigest: ctxDigest,
		Dockerfile:    "Dockerfile",
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	wantRef := cloudflare.ContainerImageRepo(accountID, "hybrid-stack", "shop-api") + "@" + wantDigest
	if ref != wantRef {
		t.Fatalf("Build ref = %q, want %q", ref, wantRef)
	}
	if loginStdin != "fake-registry-password" {
		t.Fatalf("docker login stdin = %q, want fake-registry-password", loginStdin)
	}
	// Expect: docker build (base), docker inspect, docker build (wrapper), docker login, docker push.
	if len(cmds) != 5 {
		t.Fatalf("expected 5 docker invocations, got %d: %+v", len(cmds), cmds)
	}
	if app := f.cloud.containers["hybrid-stack-staging-shop-api"]; app == nil || app.Image != wantRef {
		t.Fatalf("ContainerApplication not synced in fakeCloud: %+v", app)
	}
}
