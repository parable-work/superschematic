package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/cloudflare"
	"github.com/parable-work/superschematic/extensions/gcp"
	"github.com/parable-work/superschematic/extensions/pulumi"
	"github.com/parable-work/superschematic/extensions/tailscale"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"
)

func TestPrivateNetworksEndToEndAcrossOfficialExtensions(t *testing.T) {
	reg, err := registry.Assemble(registry.DefaultNaming(), extensions()...)
	if err != nil {
		t.Fatalf("assemble official extensions: %v", err)
	}

	bridgeRef := ir.ServiceRef{Name: "device-bridge", Kind: ir.SchemaKindAPI}
	services := []stack.Service{{
		Name:     "device-bridge",
		Kind:     ir.SchemaKindAPI,
		Language: registry.APILanguageGo,
		Config: &stack.Config{Type: "BridgeConfig", Fields: []stack.ConfigField{
			{Name: "IMESSAGE_URL", Required: true},
		}},
		Operations: []stack.Operation{{Name: "Bridge.send"}},
	}}
	tsServices := []stack.Service{{
		Name:     "device-bridge",
		Kind:     ir.SchemaKindAPI,
		Language: registry.APILanguageTypeScript,
		Config: &stack.Config{Type: "BridgeConfig", Fields: []stack.ConfigField{
			{Name: "IMESSAGE_URL", Required: true},
		}},
		Operations: []stack.Operation{{Name: "Bridge.send"}},
	}}

	makeStack := func(env *ir.Environment) *ir.Stack {
		return &ir.Stack{
			Name:   "BridgeStack",
			Deploy: []ir.ServiceRef{bridgeRef},
			Expose: []ir.DeployableRef{stacktest.Of(bridgeRef)},
			Networks: []*ir.Network{{
				Name:    "DeviceMesh",
				Members: []ir.DeployableRef{stacktest.Of(bridgeRef)},
				Peers: map[string]*ir.NetworkPeer{
					"macMini": {
						Description: "Office Mac Mini running iMessage bridge",
						OS:          "macos",
						Ports: map[string]*ir.NetworkPort{
							"imessage": {Port: 8090, Protocol: ir.NetworkProtocolHTTP},
						},
						Calls: []ir.DeployableRef{stacktest.Of(bridgeRef)},
					},
				},
			}},
			Environments: []*ir.Environment{env},
		}
	}

	// 1. Local Dev environment resolves with `local` network provider.
	devStack := makeStack(&ir.Environment{
		Name:   "Dev",
		Target: "local",
		Settings: []*ir.DeployableSettings{{
			Of: stacktest.Of(bridgeRef),
			Env: map[string]ir.EnvValue{
				"IMESSAGE_URL": {Peer: &ir.PeerRef{Network: "DeviceMesh", Peer: "macMini", Port: "imessage"}},
			},
		}},
		Networks: []*ir.NetworkPlacement{{
			Of:       "DeviceMesh",
			Provider: "local",
			Values:   map[string]any{"peers": map[string]any{"macMini": "127.0.0.1"}},
		}},
	})
	devEnv, err := stack.Resolve(reg, stack.Input{Stack: devStack, Environment: "Dev", Services: services})
	if err != nil {
		t.Fatalf("Dev resolve failed: %v", err)
	}
	if len(devEnv.Networks) != 1 || devEnv.Networks[0].Provider != "local" {
		t.Fatalf("unexpected Dev networks: %+v", devEnv.Networks)
	}

	// 2. GCP Cloud Run + real Tailscale extension resolves, validates all pinned
	//    gcp + tailscale schemas, and renders clean Pulumi.yaml with explicit
	//    pulumi:providers:tailscale and secret config bindings.
	gcpStack := makeStack(&ir.Environment{
		Name:   "Staging",
		Target: gcp.Target,
		Values: map[string]any{"project": "acme-staging", "region": "us-east1"},
		Settings: []*ir.DeployableSettings{{
			Of:     stacktest.Of(bridgeRef),
			Values: map[string]any{"minInstances": float64(1)},
			Env: map[string]ir.EnvValue{
				"IMESSAGE_URL": {Peer: &ir.PeerRef{Network: "DeviceMesh", Peer: "macMini", Port: "imessage"}},
			},
		}},
		Networks: []*ir.NetworkPlacement{{
			Of:       "DeviceMesh",
			Provider: tailscale.Platform,
			Values:   map[string]any{"tailnetId": "T999CNTRL", "displayName": "staging-mesh"},
		}},
	})
	gcpEnv, err := stack.Resolve(reg, stack.Input{Stack: gcpStack, Environment: "Staging", Services: services})
	if err != nil {
		t.Fatalf("GCP + Tailscale resolve failed: %v", err)
	}
	gcpDir := t.TempDir()
	provSpec, ok := reg.Provisioner(pulumi.Name)
	if !ok {
		t.Fatal("pulumi provisioner not registered")
	}
	prov := provSpec.Provisioner
	if err := prov.Render(gcpEnv, gcpDir); err != nil {
		t.Fatalf("pulumi Render (GCP + Tailscale): %v", err)
	}
	gcpYAMLBytes, err := os.ReadFile(filepath.Join(gcpDir, "Pulumi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	gcpYAML := string(gcpYAMLBytes)
	for _, want := range []string{
		"pulumi:providers:tailscale",
		"tailscale:index/acl:Acl",
		"tailscale:index/oauthClient:OauthClient",
		"gcp:cloudrunv2/service:Service",
		"gcp:secretmanager/secretVersion:SecretVersion",
		"net-device-mesh",
	} {
		if !strings.Contains(gcpYAML, want) {
			t.Fatalf("GCP+Tailscale Pulumi.yaml missing %q", want)
		}
	}

	// 3. Cloudflare Workers + real Tailscale extension is refused offline and
	//    recommends cloudflare.container.
	cfWorkersStack := makeStack(&ir.Environment{
		Name:   "WorkersProd",
		Target: cloudflare.Target,
		Values: map[string]any{"accountId": "0123456789abcdef0123456789abcdef", "workersSubdomain": "acme"},
		Settings: []*ir.DeployableSettings{{
			Of: stacktest.Of(bridgeRef),
			Env: map[string]ir.EnvValue{
				"IMESSAGE_URL": {Peer: &ir.PeerRef{Network: "DeviceMesh", Peer: "macMini", Port: "imessage"}},
			},
		}},
		Networks: []*ir.NetworkPlacement{{
			Of:       "DeviceMesh",
			Provider: tailscale.Platform,
			Values:   map[string]any{"tailnetId": "T999CNTRL"},
		}},
	})
	_, err = stack.Resolve(reg, stack.Input{Stack: cfWorkersStack, Environment: "WorkersProd", Services: tsServices})
	if err == nil || !strings.Contains(err.Error(), cloudflare.Workers) || !strings.Contains(err.Error(), cloudflare.Container) {
		t.Fatalf("expected cloudflare.workers + tailscale refusal recommending cloudflare.container, got: %v", err)
	}

	// 4. Cloudflare Containers + real Tailscale extension resolves, validates
	//    all pinned cloudflare + tailscale schemas, and renders Pulumi.yaml.
	cfContainerStack := makeStack(&ir.Environment{
		Name:   "EdgeProd",
		Target: cloudflare.Target,
		Values: map[string]any{"accountId": "0123456789abcdef0123456789abcdef", "workersSubdomain": "acme"},
		Settings: []*ir.DeployableSettings{{
			Of:       stacktest.Of(bridgeRef),
			Platform: cloudflare.Container,
			Values:   map[string]any{"instanceType": "standard-1", "minInstances": float64(1)},
			Env: map[string]ir.EnvValue{
				"IMESSAGE_URL": {Peer: &ir.PeerRef{Network: "DeviceMesh", Peer: "macMini", Port: "imessage"}},
			},
		}},
		Networks: []*ir.NetworkPlacement{{
			Of:       "DeviceMesh",
			Provider: tailscale.Platform,
			Values:   map[string]any{"tailnetId": "T999CNTRL"},
		}},
	})
	cfEnv, err := stack.Resolve(reg, stack.Input{Stack: cfContainerStack, Environment: "EdgeProd", Services: services})
	if err != nil {
		t.Fatalf("Cloudflare Container + Tailscale resolve failed: %v", err)
	}
	cfDir := t.TempDir()
	if err := prov.Render(cfEnv, cfDir); err != nil {
		t.Fatalf("pulumi Render (Cloudflare Container + Tailscale): %v", err)
	}
	cfYAMLBytes, err := os.ReadFile(filepath.Join(cfDir, "Pulumi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfYAML := string(cfYAMLBytes)
	for _, want := range []string{
		"pulumi:providers:tailscale",
		"cloudflare:index/workerVersion:WorkerVersion",
		"AppContainer",
		"SUPERSCHEMATIC_NET_CONFIG",
		"SUPERSCHEMATIC_TS_AUTHKEY",
	} {
		if !strings.Contains(cfYAML, want) {
			t.Fatalf("Cloudflare Container+Tailscale Pulumi.yaml missing %q", want)
		}
	}

	// 5. CLI `stack network --help` is wired in the shipping binary.
	out, stderr, err := execute("stack", "network", "--help")
	if err != nil {
		t.Fatalf("stack network --help failed: %v\n%s", err, stderr)
	}
	for _, sub := range []string{"join", "status", "revoke"} {
		if !strings.Contains(out, sub) {
			t.Fatalf("stack network --help missing subcommand %q:\n%s", sub, out)
		}
	}
}
