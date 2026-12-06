package gcp_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/generator"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"

	"github.com/parable-work/superschematic/extensions/gcp"
)

// fakeSidecarNetwork registers a minimal sidecar-only private network provider
// so extensions/gcp tests stay decoupled from extensions/tailscale while
// exercising the full Cloud Run sidecar lowering, Secret Manager plumbing,
// schema validation, policy checks, and image pinning.
type fakeSidecarNetwork struct{}

func (fakeSidecarNetwork) Name() string { return "fake-sidecar-net" }

func (fakeSidecarNetwork) Register(r *registry.Registry) error {
	return r.RegisterNetworkPlatform(registry.NetworkPlatformSpec{
		Name:      "fake-net",
		Extension: "fake-sidecar-net",
		Modes:     []registry.NetworkMode{registry.NetworkModeSidecar},
		Values:    json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"tailnet":{"type":"string"}}}`),
		ResourceTypes: map[string]json.RawMessage{
			"fakenet:index/client:Client": json.RawMessage(`{
				"token": "fakenet:index/client:Client",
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
				healthPort := 19000
				for _, att := range m.Networks {
					if att.Network == ctx.Network.Name {
						healthPort = att.HealthPort
						break
					}
				}
				runtimes[m.Name] = &ir.NetworkRuntimeSpec{
					Image: "ghcr.io/parable-work/superschematic-net-tailscale:v0.1.0",
					Env: map[string]any{
						"TS_HOSTNAME":    ctx.Environment.Stack + "-" + m.Name,
						"TS_HEALTH_PORT": healthPort,
						"TS_CLIENT_ID":   ir.Output{Resource: oauthID, Name: "id"},
					},
					Secrets: []ir.NetworkSecretRef{
						{
							Env:   "TS_CLIENT_SECRET",
							Value: ir.Output{Resource: oauthID, Name: "key"},
						},
					},
				}
			}
			return registry.NetworkLowered{
				Resources: []*ir.Resource{{
					ID:            oauthID,
					Type:          "fakenet:index/client:Client",
					Phase:         ir.PhaseInfrastructure,
					SecretOutputs: []string{"key"},
					Properties:    map[string]any{"network": ctx.Network.Name},
				}},
				MemberRuntimes: runtimes,
			}, nil
		},
	})
}

func assembleWithNetwork(t *testing.T) *registry.Registry {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), gcp.Extension{}, pulumiStub{}, fakeSidecarNetwork{})
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	return reg
}

func TestCloudRunSidecarSingleAndDualNetworks(t *testing.T) {
	reg := assembleWithNetwork(t)
	s := &ir.Stack{
		Name:   "Shop",
		Deploy: []ir.ServiceRef{stacktest.ShopAPI, stacktest.ShopOrders},
		Expose: []ir.DeployableRef{stacktest.Of(stacktest.ShopAPI)},
		Deployables: []*ir.DeployableDecl{{
			Name:   "Orders",
			Kind:   ir.DeployableServer,
			Serves: []ir.ServiceRef{stacktest.ShopOrders},
		}},
		Networks: []*ir.Network{
			{
				Name: "DeviceMesh",
				Members: []ir.DeployableRef{
					{Deployable: "Orders"},
					stacktest.JobOf(stacktest.ShopOrders, "ShipOrders"),
					stacktest.WorkerOf(stacktest.ShopOrders, "FulfilOrders"),
				},
				Peers: map[string]*ir.NetworkPeer{
					"macMini": {
						OS: "macos",
						Ports: map[string]*ir.NetworkPort{
							"imessage": {
								Port:     8090,
								Protocol: ir.NetworkProtocolHTTP,
							},
						},
					},
				},
			},
			{
				Name:    "PartnerMesh",
				Members: []ir.DeployableRef{{Deployable: "Orders"}},
				Peers: map[string]*ir.NetworkPeer{
					"partnerBox": {
						Ports: map[string]*ir.NetworkPort{
							"sync": {
								Port:     9000,
								Protocol: ir.NetworkProtocolTCP,
							},
						},
					},
				},
			},
		},
		Environments: []*ir.Environment{{
			Name:   "Staging",
			Target: gcp.Target,
			Values: map[string]any{"project": "acme-staging", "region": "us-east1"},
			Settings: []*ir.DeployableSettings{{
				Of: ir.DeployableRef{Deployable: "Orders"},
				Env: map[string]ir.EnvValue{
					"FULFILLMENT_REGION": {Peer: &ir.PeerRef{Network: "DeviceMesh", Peer: "macMini", Port: "imessage"}},
				},
			}},
			Networks: []*ir.NetworkPlacement{
				{Of: "DeviceMesh", Provider: "fake-net", Values: map[string]any{"tailnet": "dev.ts.net"}},
				{Of: "PartnerMesh", Provider: "fake-net", Values: map[string]any{"tailnet": "partner.ts.net"}},
			},
		}},
	}

	env, err := stack.Resolve(reg, stack.Input{Stack: s, Environment: "Staging", Services: stacktest.AcmeShop()})
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}

	// 1. Orders Cloud Run service has app container + 2 distinct network sidecars.
	svc := node(t, env, "Orders.service")
	tmpl := svc.Properties["template"].(map[string]any)
	containers := tmpl["containers"].([]any)
	if len(containers) != 3 {
		t.Fatalf("Orders.service containers = %d, want 3 (app + 2 sidecars)", len(containers))
	}
	app := containers[0].(map[string]any)
	if app["name"] != "app" {
		t.Fatalf("app container name = %v, want app", app["name"])
	}
	deps := app["dependsOns"].([]any)
	if len(deps) != 2 || deps[0] != "net-device-mesh" || deps[1] != "net-partner-mesh" {
		t.Fatalf("app dependsOns = %v, want [net-device-mesh net-partner-mesh]", deps)
	}
	// Check Peer binding landed as loopback URL in app env.
	foundPeerEnv := false
	for _, item := range app["envs"].([]any) {
		e := item.(map[string]any)
		if e["name"] == "FULFILLMENT_REGION" {
			foundPeerEnv = true
			if val, _ := e["value"].(string); !strings.HasPrefix(val, "http://127.0.0.1:1800") {
				t.Fatalf("peer env value = %q, want loopback http://127.0.0.1:1800x", val)
			}
		}
	}
	if !foundPeerEnv {
		t.Fatal("missing peer env FULFILLMENT_REGION on Orders app container")
	}

	// Verify both sidecars have startupProbes, cpuIdle, no ports, and distinct Secret Manager secrets.
	for i, wantName := range []string{"net-device-mesh", "net-partner-mesh"} {
		sc := containers[i+1].(map[string]any)
		if sc["name"] != wantName {
			t.Fatalf("sidecar[%d] name = %v, want %s", i, sc["name"], wantName)
		}
		if _, hasPorts := sc["ports"]; hasPorts {
			t.Fatalf("sidecar %s must not declare ingress ports", wantName)
		}
		probe, ok := sc["startupProbe"].(map[string]any)
		if !ok {
			t.Fatalf("sidecar %s missing startupProbe", wantName)
		}
		httpGet := probe["httpGet"].(map[string]any)
		if httpGet["path"] != "/readyz" {
			t.Fatalf("sidecar %s startupProbe path = %v, want /readyz", wantName, httpGet["path"])
		}
		resMap := sc["resources"].(map[string]any)
		if resMap["cpuIdle"] != true {
			t.Fatalf("sidecar %s cpuIdle = %v, want true on default request-billed service", wantName, resMap["cpuIdle"])
		}
	}

	// Distinct Secret Manager secrets + versions + IAM accessors for each network on Orders.
	for _, netName := range []string{"DeviceMesh", "PartnerMesh"} {
		sec := node(t, env, "Orders.net-secret."+netName+".TS_CLIENT_SECRET")
		ver := node(t, env, "Orders.net-secret-version."+netName+".TS_CLIENT_SECRET")
		iam := node(t, env, "Orders.reads-net."+netName+".TS_CLIENT_SECRET")
		if sec.Type != gcp.TypeSecret || ver.Type != gcp.TypeSecretVersion || iam.Type != gcp.TypeSecretIAMMember {
			t.Fatalf("unexpected secret resource types for %s", netName)
		}
	}

	// 2. Cloud Run Job and Worker Pool also get sidecars without cpuIdle.
	job := node(t, env, "shop-orders-ship-orders.job")
	jobContainers := job.Properties["template"].(map[string]any)["template"].(map[string]any)["containers"].([]any)
	if len(jobContainers) != 2 {
		t.Fatalf("job containers = %d, want 2", len(jobContainers))
	}
	if _, hasIdle := jobContainers[1].(map[string]any)["resources"].(map[string]any)["cpuIdle"]; hasIdle {
		t.Fatal("Cloud Run Job sidecar must not set cpuIdle")
	}

	wp := node(t, env, "shop-orders-fulfil-orders.worker-pool")
	wpContainers := wp.Properties["template"].(map[string]any)["containers"].([]any)
	if len(wpContainers) != 2 {
		t.Fatalf("worker pool containers = %d, want 2", len(wpContainers))
	}

	// 3. PinImages pins only the app container image and leaves sidecar images untouched.
	repo := "us-east1-docker.pkg.dev/acme-staging/shop/orders"
	digest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	pinned, err := stack.PinImages(env, map[string]string{"Orders": repo + "@" + digest})
	if err != nil {
		t.Fatalf("PinImages: %v", err)
	}
	pinnedContainers := pinned.Resources.Resource("Orders.service").Properties["template"].(map[string]any)["containers"].([]any)
	if got := pinnedContainers[0].(map[string]any)["image"]; got != repo+"@"+digest {
		t.Fatalf("pinned app image = %v, want %s@%s", got, repo, digest)
	}
	if got := pinnedContainers[1].(map[string]any)["image"]; got != "ghcr.io/parable-work/superschematic-net-tailscale:v0.1.0" {
		t.Fatalf("sidecar image was mutated by PinImages: %v", got)
	}
}

func TestPolicyRefusesSidecarIngressPorts(t *testing.T) {
	reg := assembleWithNetwork(t)
	s := &ir.Stack{
		Name:   "Shop",
		Deploy: []ir.ServiceRef{stacktest.ShopAPI},
		Expose: []ir.DeployableRef{stacktest.Of(stacktest.ShopAPI)},
		Networks: []*ir.Network{{
			Name:    "DeviceMesh",
			Members: []ir.DeployableRef{stacktest.Of(stacktest.ShopAPI)},
		}},
		Environments: []*ir.Environment{{
			Name:   "Staging",
			Target: gcp.Target,
			Values: map[string]any{"project": "acme-staging", "region": "us-east1"},
			Networks: []*ir.NetworkPlacement{{
				Of:       "DeviceMesh",
				Provider: "fake-net",
			}},
		}},
	}
	env, err := stack.Resolve(reg, stack.Input{Stack: s, Environment: "Staging", Services: stacktest.AcmeShop()})
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}

	// Simulate a sidecar mistakenly opening an ingress port; policy must reject it.
	svc := env.Resources.Resource("shop-api.service")
	sc := svc.Properties["template"].(map[string]any)["containers"].([]any)[1].(map[string]any)
	sc["ports"] = map[string]any{"containerPort": 8081}

	target, ok := reg.Target(gcp.Target)
	if !ok {
		t.Fatal("gcp target not registered")
	}
	var findings []string
	for _, p := range target.Policies {
		if p.Name == gcp.PolicyNothingPublic {
			findings = append(findings, p.Check(env)...)
		}
	}
	if len(findings) == 0 || !strings.Contains(findings[0], "sidecar container net-device-mesh opens ingress ports") {
		t.Fatalf("PolicyNothingPublic findings = %v, want sidecar ingress port violation", findings)
	}
}
