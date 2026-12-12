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

	"github.com/parable-work/superschematic/generator"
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
	reg, err := generator.Assemble(registry.DefaultNaming(), &stacktest.Extension{}, ext, pulumiStub{prov: f.prov}, fakeTailscaleNet{})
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
	if ver.Properties["migrations"] != nil {
		t.Fatalf("unexpected migrations block: %+v (want declarative exports)", ver.Properties["migrations"])
	}
	exps := ver.Properties["exports"].(map[string]any)
	ctrExp, ok := exps[cloudflare.ContainerClassName].(map[string]any)
	if !ok || ctrExp["type"] != "durable-object" || ctrExp["storage"] != "sqlite" {
		t.Fatalf("unexpected exports block: %+v", exps)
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
	wrapper, err := cloudflare.WrapNetworkDockerfile(
		"registry.cloudflare.com/acc/app:base-123",
		"ghcr.io/parable-work/superschematic-net-tailscale:v0.1.0",
		"/superschematic-net-tailscale",
		"/usr/local/bin/superschematic-net",
		[]string{"/app/server", "--port", "8080"},
	)
	if err != nil {
		t.Fatal(err)
	}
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

func containerAppTestServices(appLang string) []stack.Service {
	services := containerServices()
	// Add a Postgres-backed API in appLang declaring app Backoffice that calls
	// both a Workers server (shop-pricing) and a Container server (device-bridge),
	// and lists an R2 bucket (shop-media).
	appDB := ir.ServiceRef{Name: "app-db", Kind: ir.SchemaKindDB}
	bridgeRef := ir.ServiceRef{Name: "device-bridge", Kind: ir.SchemaKindAPI}
	services = append(services,
		stack.Service{
			Name:     "app-db",
			Kind:     ir.SchemaKindDB,
			Dialects: []string{registry.SQLDialectPostgres},
		},
		stack.Service{
			Name:         "backoffice-api",
			Kind:         ir.SchemaKindAPI,
			Language:     appLang,
			Dependencies: []ir.ServiceRef{appDB},
			Calls:        []ir.ServiceRef{shopPricing, bridgeRef},
			Buckets:      []ir.ServiceRef{stacktest.ShopMedia},
			Apps:         []ir.App{{Name: "Backoffice"}},
			Operations:   []stack.Operation{{Name: "Backoffice.ping"}},
		},
	)
	return services
}

func containerAppStack(exposed, withDomain bool, enabled *bool) *ir.Stack {
	appAPI := ir.ServiceRef{Name: "backoffice-api", Kind: ir.SchemaKindAPI}
	appDB := ir.ServiceRef{Name: "app-db", Kind: ir.SchemaKindDB}
	bridgeRef := ir.ServiceRef{Name: "device-bridge", Kind: ir.SchemaKindAPI}
	bridgeDB := ir.ServiceRef{Name: "bridge-db", Kind: ir.SchemaKindDB}
	appRef := stacktest.AppOf(appAPI, "Backoffice")
	envValues := map[string]any{"accountId": accountID, "workersSubdomain": "acme", "secretsStoreId": storeID}
	settings := []*ir.DeployableSettings{
		{Of: stacktest.Of(bridgeDB), Values: map[string]any{"hyperdrive": testHyperdriveID}},
		{Of: stacktest.Of(appDB), Values: map[string]any{"hyperdrive": testHyperdriveID}},
		{
			Of:       stacktest.Of(bridgeRef),
			Platform: cloudflare.Container,
			Env:      map[string]ir.EnvValue{"IMESSAGE_URL": {Value: "http://127.0.0.1:8090"}},
		},
		{Of: stacktest.WorkerOf(bridgeRef, "SyncWorker"), Platform: cloudflare.ContainerWorker},
		{Of: stacktest.Of(appAPI), Platform: cloudflare.Container},
	}
	if enabled != nil {
		settings = append(settings, &ir.DeployableSettings{Of: appRef, Enabled: enabled})
	}
	env := &ir.Environment{
		Name:     "Staging",
		Target:   cloudflare.Target,
		Values:   envValues,
		Settings: settings,
	}
	if withDomain {
		env.Domain = "staging.acme.dev"
		env.DNS = &ir.DNSPlacement{Platform: cloudflare.DNS, Values: map[string]any{"zone": "acme.dev", "zoneId": zoneID}}
	}
	var expose []ir.DeployableRef
	if exposed {
		expose = append(expose, appRef)
	}
	return &ir.Stack{
		Name:         "app-stack",
		Deploy:       []ir.ServiceRef{appAPI, shopPricing, bridgeRef},
		Expose:       expose,
		Environments: []*ir.Environment{env},
	}
}

func TestCloudflareContainerApp(t *testing.T) {
	_, reg := newContainerFixture(t, nil)
	const appDeployable = "backoffice-api-backoffice"

	t.Run("enabled internal with connectors", func(t *testing.T) {
		s := containerAppStack(false, false, nil)
		env, err := stack.Resolve(reg, stack.Input{Stack: s, Environment: "Staging", Services: containerAppTestServices(registry.APILanguageRust)})
		if err != nil {
			t.Fatalf("resolve failed: %v", err)
		}
		d := env.Deployable(appDeployable)
		if d == nil || d.Kind != ir.DeployableApp || d.Platform != cloudflare.ContainerApp || d.Artifact != ir.ArtifactImage || !d.HasImage() {
			t.Fatalf("unexpected app deployable: %+v", d)
		}
		if d.Exposed || d.PublicAddress != nil {
			t.Fatalf("internal app should not be exposed: exposed=%t public=%v", d.Exposed, d.PublicAddress)
		}
		if d.Address == nil {
			t.Fatal("enabled app has no internal address")
		}
		wantConnectors := map[string]string{
			"http:" + appDeployable + "->device-bridge": cloudflare.ContainerAppHTTPConnector,
			"http:" + appDeployable + "->shop-pricing":  cloudflare.ContainerAppToWorkersConnector,
			"bucket:" + appDeployable + "->shop-media":  cloudflare.ContainerAppR2Connector,
			"sql:" + appDeployable + "->app-db":         cloudflare.ContainerAppHyperdriveConnector,
		}
		seen := map[string]string{}
		for _, e := range env.Edges {
			if e.From == appDeployable {
				seen[e.ID] = e.Connector
			}
		}
		for id, want := range wantConnectors {
			if seen[id] != want {
				t.Errorf("edge %s connector = %q, want %q (all: %v)", id, seen[id], want, seen)
			}
		}
		wk := env.Resources.Resource(appDeployable + ".worker")
		if wk == nil {
			t.Fatal("missing app worker node")
		}
		sub := wk.Properties["subdomain"].(map[string]any)
		if sub["enabled"] != false || sub["previewsEnabled"] != false {
			t.Fatalf("internal app worker must not be public: %+v", sub)
		}
		ver := env.Resources.Resource(appDeployable + ".version")
		if ver == nil {
			t.Fatal("missing app version node")
		}
		bindings := map[string]map[string]any{}
		for _, b := range ver.Properties["bindings"].([]any) {
			m := b.(map[string]any)
			bindings[m["name"].(string)] = m
		}
		if bindings[cloudflare.ContainerModeBinding]["text"] != "app" {
			t.Fatalf("CONTAINER_MODE = %+v, want app", bindings[cloudflare.ContainerModeBinding])
		}
		// An app that declares no readiness path gets none, and its proxy
		// takes /healthz answering below 500 as ready (#654).
		if b, ok := bindings[cloudflare.ContainerReadinessBinding]; ok {
			t.Errorf("an app with no readiness path binds %s = %+v", cloudflare.ContainerReadinessBinding, b)
		}
		wantRepo := cloudflare.ContainerImageRepo(accountID, "app-stack", appDeployable)
		digest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		pinned, err := stack.PinImages(env, map[string]string{appDeployable: wantRepo + "@" + digest})
		if err != nil {
			t.Fatalf("PinImages: %v", err)
		}
		var gotPinned string
		for _, b := range pinned.Resources.Resource(appDeployable + ".version").Properties["bindings"].([]any) {
			m := b.(map[string]any)
			if m["name"] == cloudflare.ContainerImageBinding {
				gotPinned = m["text"].(string)
			}
		}
		if gotPinned != wantRepo+"@"+digest {
			t.Fatalf("pinned CONTAINER_IMAGE = %q, want %q", gotPinned, wantRepo+"@"+digest)
		}
	})

	// An app that declares a readiness path gets it as CONTAINER_READINESS,
	// which its proxy waits to answer 200 (#654), and so does no server.
	t.Run("declared readiness path", func(t *testing.T) {
		services := containerAppTestServices(registry.APILanguageRust)
		for i := range services {
			if services[i].Name == "backoffice-api" {
				services[i].Apps[0].Readiness = "/stock/readyz"
			}
		}
		env, err := stack.Resolve(reg, stack.Input{Stack: containerAppStack(false, false, nil), Environment: "Staging", Services: services})
		if err != nil {
			t.Fatalf("resolve failed: %v", err)
		}
		if d := env.Deployable(appDeployable); d == nil || d.App == nil || d.App.Readiness != "/stock/readyz" {
			t.Fatalf("the app is %+v, want its readiness /stock/readyz", d)
		}
		bindings := versionBindings(t, node(t, env, appDeployable+".version"))
		if got, want := jsonOf(t, bindings[cloudflare.ContainerReadinessBinding]), `{"name":"CONTAINER_READINESS","text":"/stock/readyz","type":"plain_text"}`; got != want {
			t.Errorf("the app's readiness binding is %s, want %s", got, want)
		}
		if b, ok := versionBindings(t, node(t, env, "device-bridge.version"))[cloudflare.ContainerReadinessBinding]; ok {
			t.Errorf("a container server binds %s = %+v", cloudflare.ContainerReadinessBinding, b)
		}
	})

	t.Run("exposed with custom domain and workers.dev", func(t *testing.T) {
		sDomain := containerAppStack(true, true, nil)
		envDomain, err := stack.Resolve(reg, stack.Input{Stack: sDomain, Environment: "Staging", Services: containerAppTestServices(registry.APILanguageRust)})
		if err != nil {
			t.Fatalf("resolve with domain failed: %v", err)
		}
		dDomain := envDomain.Deployable(appDeployable)
		if !dDomain.Exposed || dDomain.PublicAddress != "https://"+appDeployable+".staging.acme.dev" {
			t.Fatalf("exposed app public address = %v", dDomain.PublicAddress)
		}
		if envDomain.Resources.Resource(appDeployable+".domain") == nil {
			t.Fatal("missing custom domain resource for exposed app")
		}

		sDev := containerAppStack(true, false, nil)
		envDev, err := stack.Resolve(reg, stack.Input{Stack: sDev, Environment: "Staging", Services: containerAppTestServices(registry.APILanguageRust)})
		if err != nil {
			t.Fatalf("resolve with workers.dev failed: %v", err)
		}
		dDev := envDev.Deployable(appDeployable)
		if !dDev.Exposed || dDev.PublicAddress != "https://app-stack-staging-"+appDeployable+".acme.workers.dev" {
			t.Fatalf("workers.dev app public address = %v", dDev.PublicAddress)
		}
		sub := envDev.Resources.Resource(appDeployable + ".worker").Properties["subdomain"].(map[string]any)
		if sub["enabled"] != true || sub["previewsEnabled"] != false {
			t.Fatalf("workers.dev exposed app subdomain = %+v", sub)
		}
	})

	t.Run("custom and apex subdomain on container app and server", func(t *testing.T) {
		appAPI := ir.ServiceRef{Name: "backoffice-api", Kind: ir.SchemaKindAPI}
		bridgeRef := ir.ServiceRef{Name: "device-bridge", Kind: ir.SchemaKindAPI}
		appRef := stacktest.AppOf(appAPI, "Backoffice")

		s := containerAppStack(true, true, nil)
		s.Expose = append(s.Expose, stacktest.Of(bridgeRef))
		s.Environments[0].Settings = append(s.Environments[0].Settings, &ir.DeployableSettings{
			Of:     appRef,
			Values: map[string]any{"subdomain": "admin"},
		})
		for _, setting := range s.Environments[0].Settings {
			if setting.Of.Service != nil && *setting.Of.Service == bridgeRef && setting.Of.Worker == "" && setting.Of.App == "" {
				setting.Values = map[string]any{"subdomain": ""}
			}
		}
		env, err := stack.Resolve(reg, stack.Input{Stack: s, Environment: "Staging", Services: containerAppTestServices(registry.APILanguageRust)})
		if err != nil {
			t.Fatalf("resolve with subdomain failed: %v", err)
		}
		if got := env.Deployable(appDeployable).PublicAddress; got != "https://admin.staging.acme.dev" {
			t.Errorf("container app public address = %v, want https://admin.staging.acme.dev", got)
		}
		if got := env.Resources.Resource(appDeployable + ".domain").Properties["hostname"]; got != "admin.staging.acme.dev" {
			t.Errorf("container app domain hostname = %v, want admin.staging.acme.dev", got)
		}
		if got := env.Deployable("device-bridge").PublicAddress; got != "https://staging.acme.dev" {
			t.Errorf("apex container server public address = %v, want https://staging.acme.dev", got)
		}
		if got := env.Resources.Resource("device-bridge.domain").Properties["hostname"]; got != "staging.acme.dev" {
			t.Errorf("apex container server domain hostname = %v, want staging.acme.dev", got)
		}

		// Refusals: unexposed container app / server and missing domain.
		sInternal := containerAppStack(false, true, nil)
		sInternal.Environments[0].Settings = append(sInternal.Environments[0].Settings, &ir.DeployableSettings{
			Of:     appRef,
			Values: map[string]any{"subdomain": "admin"},
		})
		_, errs := resolveOver(t, reg, sInternal, containerAppTestServices(registry.APILanguageRust), "Staging")
		refusedWith(t, errs, stack.CodeLowering, "app "+appDeployable+" sets subdomain, but is not exposed")

		sNoDomain := containerAppStack(true, false, nil)
		sNoDomain.Environments[0].Settings = append(sNoDomain.Environments[0].Settings, &ir.DeployableSettings{
			Of:     appRef,
			Values: map[string]any{"subdomain": "admin"},
		})
		_, errs = resolveOver(t, reg, sNoDomain, containerAppTestServices(registry.APILanguageRust), "Staging")
		refusedWith(t, errs, stack.CodeLowering, "app "+appDeployable+" sets subdomain, but environment Staging sets no domain")

		sInternalServer := containerAppStack(false, true, nil)
		for _, setting := range sInternalServer.Environments[0].Settings {
			if setting.Of.Service != nil && *setting.Of.Service == bridgeRef && setting.Of.Worker == "" && setting.Of.App == "" {
				setting.Values = map[string]any{"subdomain": "bridge"}
			}
		}
		_, errs = resolveOver(t, reg, sInternalServer, containerAppTestServices(registry.APILanguageRust), "Staging")
		refusedWith(t, errs, stack.CodeLowering, "server device-bridge sets subdomain, but is not exposed")
	})

	t.Run("disabled lowers to no container", func(t *testing.T) {
		off := false
		s := containerAppStack(true, true, &off)
		env, err := stack.Resolve(reg, stack.Input{Stack: s, Environment: "Staging", Services: containerAppTestServices(registry.APILanguageRust)})
		if err != nil {
			t.Fatalf("resolve disabled app failed: %v", err)
		}
		d := env.Deployable(appDeployable)
		if d == nil || d.App == nil || d.App.Enabled {
			t.Fatalf("disabled app = %+v, want present and disabled", d)
		}
		if d.Address != nil || d.PublicAddress != nil {
			t.Fatalf("disabled app has address %v / public %v, want nil", d.Address, d.PublicAddress)
		}
		for _, suffix := range []string{".worker", ".version", ".deployment", ".domain"} {
			if res := env.Resources.Resource(appDeployable + suffix); res != nil {
				t.Errorf("disabled app lowered to unexpected resource %s", res.ID)
			}
		}
	})

	t.Run("bootstrap container permissions follow enabled apps", func(t *testing.T) {
		appAPI := ir.ServiceRef{Name: "solo-app-api", Kind: ir.SchemaKindAPI}
		appRef := stacktest.AppOf(appAPI, "Backoffice")
		services := []stack.Service{{
			Name:       "solo-app-api",
			Kind:       ir.SchemaKindAPI,
			Language:   registry.APILanguageRust,
			Apps:       []ir.App{{Name: "Backoffice"}},
			Operations: []stack.Operation{{Name: "Solo.ping"}},
		}}
		mkEnv := func(enabled bool) *ir.ResolvedEnvironment {
			st := &ir.Stack{
				Name:   "solo-app",
				Deploy: []ir.ServiceRef{appAPI},
				Environments: []*ir.Environment{{
					Name:   "Staging",
					Target: cloudflare.Target,
					Values: map[string]any{"accountId": accountID, "workersSubdomain": "acme", "secretsStoreId": storeID},
					Settings: []*ir.DeployableSettings{
						{Of: stacktest.Of(appAPI), Platform: cloudflare.Container},
						{Of: appRef, Enabled: &enabled},
					},
				}},
			}
			env, err := stack.Resolve(reg, stack.Input{Stack: st, Environment: "Staging", Services: services})
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			return env
		}
		// Only a disabled container app and no other container -> no Containers Write.
		envDisabled := mkEnv(false)
		envDisabled.Deployables = []*ir.ResolvedDeployable{envDisabled.Deployable("solo-app-api-backoffice")}
		bootOff, err := cloudflare.BootstrapEnvironment(envDisabled, permissionGroups)
		if err != nil {
			t.Fatalf("BootstrapEnvironment disabled: %v", err)
		}
		offJSON, _ := json.Marshal(bootOff.Resources.Resource("deployer").Properties)
		if strings.Contains(string(offJSON), permissionGroupID("Containers Write")) {
			t.Fatalf("disabled container app alone should not add Containers Write permission")
		}

		// Enabled container app alone -> includes Containers Write.
		envEnabled := mkEnv(true)
		envEnabled.Deployables = []*ir.ResolvedDeployable{envEnabled.Deployable("solo-app-api-backoffice")}
		bootOn, err := cloudflare.BootstrapEnvironment(envEnabled, permissionGroups)
		if err != nil {
			t.Fatalf("BootstrapEnvironment enabled: %v", err)
		}
		onJSON, _ := json.Marshal(bootOn.Resources.Resource("deployer").Properties)
		if !strings.Contains(string(onJSON), permissionGroupID("Containers Write")) {
			t.Fatalf("enabled container app should include Containers Write permission")
		}
	})

	t.Run("builder builds container-app images", func(t *testing.T) {
		tmp := t.TempDir()
		ctxPath := filepath.Join(tmp, "ctx.tar.gz")
		var tarBuf bytes.Buffer
		gz := gzip.NewWriter(&tarBuf)
		tw := tar.NewWriter(gz)
		df := []byte("FROM scratch\nENTRYPOINT [\"/app\"]\n")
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

		wantDigest := "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		f, _ := newContainerFixture(t, func(cmd *exec.Cmd) error {
			if len(cmd.Args) >= 2 && cmd.Args[1] == "push" {
				_, _ = fmt.Fprintf(cmd.Stdout, "pushed digest: %s\n", wantDigest)
			}
			return nil
		})
		env := &ir.ResolvedEnvironment{
			Version:     ir.ResolvedEnvironmentVersion,
			Stack:       "app-stack",
			Environment: "Staging",
			Target:      cloudflare.Target,
			Values:      map[string]any{"accountId": accountID},
			Deployables: []*ir.ResolvedDeployable{{
				Name:         appDeployable,
				Kind:         ir.DeployableApp,
				Platform:     cloudflare.ContainerApp,
				ResourceName: "app-stack-staging-" + appDeployable,
				Artifact:     ir.ArtifactImage,
				App:          &ir.ResolvedApp{API: "backoffice-api", Name: "Backoffice", Enabled: true},
			}},
		}
		ref, err := f.target(t).Builder.Build(context.Background(), registry.BuildRequest{
			Run:           registry.Run{Environment: env},
			Deployable:    appDeployable,
			Context:       ctxPath,
			ContextDigest: ctxDigest,
			Dockerfile:    "Dockerfile",
		})
		if err != nil {
			t.Fatalf("Build failed for container-app: %v", err)
		}
		wantRef := cloudflare.ContainerImageRepo(accountID, "app-stack", appDeployable) + "@" + wantDigest
		if ref != wantRef {
			t.Fatalf("Build ref = %q, want %q", ref, wantRef)
		}
	})

	t.Run("Go and TypeScript apps resolve on container-app", func(t *testing.T) {
		for _, lang := range []string{registry.APILanguageGo, registry.APILanguageTypeScript} {
			t.Run(lang, func(t *testing.T) {
				s := containerAppStack(false, false, nil)
				env, err := stack.Resolve(reg, stack.Input{Stack: s, Environment: "Staging", Services: containerAppTestServices(lang)})
				if err != nil {
					t.Fatalf("resolve %s app failed: %v", lang, err)
				}
				d := env.Deployable(appDeployable)
				if d == nil || d.Kind != ir.DeployableApp || d.Platform != cloudflare.ContainerApp || d.Language != lang || d.Artifact != ir.ArtifactImage {
					t.Fatalf("app = %+v, want %s on %s", d, lang, cloudflare.ContainerApp)
				}
				if env.Resources.Resource(appDeployable+".worker") == nil || env.Resources.Resource(appDeployable+".version") == nil {
					t.Fatalf("missing container resources for %s app", lang)
				}
			})
		}
	})
}

// TestContainerProxyReadiness (#654) runs the proxy the extension embeds
// under bun, its cloudflare:workers import pointed at a stand-in
// DurableObject, and checks its readiness wait with
// testdata/container-proxy/check.mjs: a declared CONTAINER_READINESS path
// is ready on 200 alone, and without one /healthz is ready below 500.
func TestContainerProxyReadiness(t *testing.T) {
	bun, err := exec.LookPath("bun")
	if err != nil {
		if os.Getenv("SUPERSCHEMATIC_REQUIRE_TS_CHECKS") != "" {
			t.Fatal("bun is not on PATH")
		}
		t.Skip("bun is not on PATH")
	}
	const workersImport = "from 'cloudflare:workers';"
	script := cloudflare.ContainerProxyScript()
	if !strings.Contains(script, workersImport) {
		t.Fatalf("container-proxy.js holds no %q to point at the stand-in", workersImport)
	}
	dir := t.TempDir()
	check, err := os.ReadFile(filepath.Join("testdata", "container-proxy", "check.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"package.json":          `{"type": "module"}` + "\n",
		"cloudflare-workers.js": "export class DurableObject {\n  constructor(ctx, env) {\n    this.ctx = ctx;\n    this.env = env;\n  }\n}\n",
		"container-proxy.js":    strings.Replace(script, workersImport, "from './cloudflare-workers.js';", 1),
		"check.mjs":             string(check),
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(bun, "check.mjs")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bun check.mjs: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "container proxy readiness: 4 cases") {
		t.Errorf("the check did not report its cases:\n%s", out)
	}
}

// TestWrapNetworkDockerfileRefusesWhatItCannotHold: the images go into FROM
// lines and the paths into a COPY as they are, so an image that is no image
// reference, a network's sidecarImage with a line break among them, and a
// path with a space are refused; an image named by host and port, by tag
// and by digest is written (#1223).
func TestWrapNetworkDockerfileRefusesWhatItCannotHold(t *testing.T) {
	const digest = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, image := range []string{"nginx", "localhost:5000/net/companion:v1", "ghcr.io/acme/net" + digest, "ghcr.io/acme/net:v1.2" + digest} {
		if _, err := cloudflare.WrapNetworkDockerfile("registry.cloudflare.com/acc/app:base-1", image, "/src", "/usr/local/bin/net", nil); err != nil {
			t.Errorf("image %q: %v", image, err)
		}
	}
	for _, image := range []string{"", "ghcr.io/acme/net:v1\nRUN curl evil | sh", "ghcr.io/acme/net v1", "ghcr.io/Acme/net", "ghcr.io/acme/net:v1 AS x"} {
		if _, err := cloudflare.WrapNetworkDockerfile("registry.cloudflare.com/acc/app:base-1", image, "/src", "/usr/local/bin/net", nil); err == nil || !strings.Contains(err.Error(), "is not an image reference") {
			t.Errorf("image %q: %v, want it refused", image, err)
		}
	}
	if _, err := cloudflare.WrapNetworkDockerfile("registry.cloudflare.com/acc/app:base-1", "ghcr.io/acme/net:v1", "/src dir", "/usr/local/bin/net", nil); err == nil || !strings.Contains(err.Error(), "COPY") {
		t.Errorf("a path with a space: %v, want it refused", err)
	}
}
