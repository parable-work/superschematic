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
	"github.com/parable-work/superschematic/generator"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"
)

func TestPrivateNetworksEndToEndAcrossOfficialExtensions(t *testing.T) {
	reg, err := generator.Assemble(registry.DefaultNaming(), extensions()...)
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
		"tailscale:index/federatedIdentity:FederatedIdentity",
		"https://accounts.google.com",
		"uniqueId",
		"SUPERSCHEMATIC_TS_WIF_CLIENT_ID",
		"gcp-wif",
		"gcp:cloudrunv2/service:Service",
		"net-device-mesh",
	} {
		if !strings.Contains(gcpYAML, want) {
			t.Fatalf("GCP+Tailscale (WIF) Pulumi.yaml missing %q", want)
		}
	}
	for _, unwanted := range []string{
		"tailscale:index/oauthClient:OauthClient",
		"gcp:secretmanager/secretVersion:SecretVersion",
	} {
		if strings.Contains(gcpYAML, unwanted) {
			t.Fatalf("GCP+Tailscale (WIF) Pulumi.yaml should not emit static secret resource %q", unwanted)
		}
	}

	// 2b. GCP Cloud Run + Tailscale with explicit authMode: "oauth" still supports OAuth fallback.
	gcpOAuthStack := makeStack(&ir.Environment{
		Name:   "StagingOAuth",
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
			Values:   map[string]any{"tailnetId": "T999CNTRL", "authMode": "oauth"},
		}},
	})
	gcpOAuthEnv, err := stack.Resolve(reg, stack.Input{Stack: gcpOAuthStack, Environment: "StagingOAuth", Services: services})
	if err != nil {
		t.Fatalf("GCP + Tailscale (oauth) resolve failed: %v", err)
	}
	gcpOAuthDir := t.TempDir()
	if err := prov.Render(gcpOAuthEnv, gcpOAuthDir); err != nil {
		t.Fatalf("pulumi Render (GCP + Tailscale oauth): %v", err)
	}
	gcpOAuthYAMLBytes, err := os.ReadFile(filepath.Join(gcpOAuthDir, "Pulumi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"tailscale:index/oauthClient:OauthClient",
		"gcp:secretmanager/secretVersion:SecretVersion",
	} {
		if !strings.Contains(string(gcpOAuthYAMLBytes), want) {
			t.Fatalf("GCP+Tailscale (oauth) Pulumi.yaml missing %q", want)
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

	// 4b. Explicit authMode: "wif" on Cloudflare Containers is refused offline.
	cfWIFStack := makeStack(&ir.Environment{
		Name:   "EdgeWIF",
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
			Values:   map[string]any{"tailnetId": "T999CNTRL", "authMode": "wif"},
		}},
	})
	if _, err := stack.Resolve(reg, stack.Input{Stack: cfWIFStack, Environment: "EdgeWIF", Services: services}); err == nil || !strings.Contains(err.Error(), "no GCP workload OIDC identity") {
		t.Fatalf("expected Cloudflare Container + authMode=wif refusal, got: %v", err)
	}

	// 5. CLI `stack network --help` and `stack host --help` are wired in the shipping binary.
	out, stderr, err := execute("stack", "network", "--help")
	if err != nil {
		t.Fatalf("stack network --help failed: %v\n%s", err, stderr)
	}
	for _, sub := range []string{"join", "status", "revoke"} {
		if !strings.Contains(out, sub) {
			t.Fatalf("stack network --help missing subcommand %q:\n%s", sub, out)
		}
	}
	hostOut, hostErr, err := execute("stack", "host", "--help")
	if err != nil {
		t.Fatalf("stack host --help failed: %v\n%s", err, hostErr)
	}
	for _, sub := range []string{"status", "logs", "restart", "uninstall"} {
		if !strings.Contains(hostOut, sub) {
			t.Fatalf("stack host --help missing subcommand %q:\n%s", sub, hostOut)
		}
	}
}

func TestManagedBYOHostAndPrivateHTTPEndToEnd(t *testing.T) {
	reg, err := generator.Assemble(registry.DefaultNaming(), extensions()...)
	if err != nil {
		t.Fatalf("assemble official extensions: %v", err)
	}
	provSpec, ok := reg.Provisioner(pulumi.Name)
	if !ok {
		t.Fatal("pulumi provisioner not registered")
	}
	prov := provSpec.Provisioner

	mainRef := ir.ServiceRef{Name: "main-api", Kind: ir.SchemaKindAPI}
	imsgRef := ir.ServiceRef{Name: "imessage-api", Kind: ir.SchemaKindAPI}
	eventsRef := ir.ServiceRef{Name: "events-api", Kind: ir.SchemaKindAPI}
	services := []stack.Service{
		{
			Name:       "main-api",
			Kind:       ir.SchemaKindAPI,
			Language:   registry.APILanguageGo,
			Calls:      []ir.ServiceRef{imsgRef},
			Operations: []stack.Operation{{Name: "Main.dispatch", ServiceCallers: &ir.ServiceCallers{}}},
		},
		{
			Name:       "imessage-api",
			Kind:       ir.SchemaKindAPI,
			Language:   registry.APILanguageGo,
			Calls:      []ir.ServiceRef{eventsRef},
			Operations: []stack.Operation{{Name: "Imessage.send", ServiceCallers: &ir.ServiceCallers{}}},
		},
		{
			Name:       "events-api",
			Kind:       ir.SchemaKindAPI,
			Language:   registry.APILanguageGo,
			Operations: []stack.Operation{{Name: "Events.ingest", ServiceCallers: &ir.ServiceCallers{}}},
		},
	}

	makeHybridStack := func(env *ir.Environment) *ir.Stack {
		return &ir.Stack{
			Name:   "Bridge",
			Deploy: []ir.ServiceRef{mainRef, imsgRef, eventsRef},
			// Expose only main-api; imessage-api and events-api stay strictly private!
			Expose: []ir.DeployableRef{stacktest.Of(mainRef)},
			Networks: []*ir.Network{{
				Name: "DeviceMesh",
				Members: []ir.DeployableRef{
					stacktest.Of(mainRef),
					stacktest.Of(imsgRef),
					stacktest.Of(eventsRef),
				},
				Peers: map[string]*ir.NetworkPeer{
					"macMini": {
						Description: "Office Mac Mini running managed iMessage service",
						OS:          "macos",
						SSH:         true,
					},
				},
			}},
			Environments: []*ir.Environment{env},
		}
	}

	// 1. Cloudflare Containers (main-api, events-api) <-> Mac Mini tailscale.host (imessage-api).
	cfHybrid := makeHybridStack(&ir.Environment{
		Name:   "EdgeProd",
		Target: cloudflare.Target,
		Values: map[string]any{"accountId": "0123456789abcdef0123456789abcdef", "workersSubdomain": "acme"},
		Networks: []*ir.NetworkPlacement{{
			Of:       "DeviceMesh",
			Provider: tailscale.Platform,
			Values:   map[string]any{"tailnetId": "T999CNTRL"},
		}},
		Settings: []*ir.DeployableSettings{
			{
				Of:       stacktest.Of(mainRef),
				Platform: cloudflare.Container,
				Values:   map[string]any{"instanceType": "standard-1"},
			},
			{
				Of:       stacktest.Of(eventsRef),
				Platform: cloudflare.Container,
				Values:   map[string]any{"instanceType": "standard-1", "minInstances": float64(1)},
			},
			{
				Of:       stacktest.Of(imsgRef),
				Platform: tailscale.HostServer,
				Values:   map[string]any{"host": "macMini", "os": "macos", "port": float64(8090)},
			},
		},
	})
	cfEnv, err := stack.Resolve(reg, stack.Input{Stack: cfHybrid, Environment: "EdgeProd", Services: services})
	if err != nil {
		t.Fatalf("Cloudflare Container + tailscale.host resolve failed: %v", err)
	}
	cfDir := t.TempDir()
	if err := prov.Render(cfEnv, cfDir); err != nil {
		t.Fatalf("pulumi Render (Cloudflare + Mac Mini): %v", err)
	}
	cfYAMLBytes, err := os.ReadFile(filepath.Join(cfDir, "Pulumi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfYAML := string(cfYAMLBytes)
	for _, want := range []string{
		"pulumi:providers:tailscale",
		"tailscale:index/acl:Acl",
		"tls:index/privateKey:PrivateKey",
		"cloudflare:index/workerVersion:WorkerVersion",
		"tag:peer-mac-mini",
		"tag:ss-main-api",
		"tag:ss-events-api",
		"tcp:8090",
		"autogroup:nonroot",
		"mac-mini:8090",
	} {
		if !strings.Contains(cfYAML, want) {
			t.Fatalf("Cloudflare+MacMini Pulumi.yaml missing %q", want)
		}
	}
	if strings.Contains(cfYAML, "net.device-mesh.oauth.imessage-api") {
		t.Fatal("host-mode imessage-api should not emit an OAuthClient resource")
	}

	// 2. GCP Cloud Run (main-api, events-api) <-> Mac Mini tailscale.host (imessage-api).
	gcpHybrid := makeHybridStack(&ir.Environment{
		Name:   "GCPProd",
		Target: gcp.Target,
		Values: map[string]any{"project": "acme-prod", "region": "us-east1"},
		Networks: []*ir.NetworkPlacement{{
			Of:       "DeviceMesh",
			Provider: tailscale.Platform,
			Values:   map[string]any{"tailnetId": "T999CNTRL"},
		}},
		Settings: []*ir.DeployableSettings{
			{
				Of:     stacktest.Of(eventsRef),
				Values: map[string]any{"minInstances": float64(1)},
			},
			{
				Of:       stacktest.Of(imsgRef),
				Platform: tailscale.HostServer,
				Values:   map[string]any{"host": "macMini", "os": "macos", "port": float64(8090)},
			},
		},
	})
	gcpEnv, err := stack.Resolve(reg, stack.Input{Stack: gcpHybrid, Environment: "GCPProd", Services: services})
	if err != nil {
		t.Fatalf("GCP Cloud Run + tailscale.host resolve failed: %v", err)
	}
	gcpDir := t.TempDir()
	if err := prov.Render(gcpEnv, gcpDir); err != nil {
		t.Fatalf("pulumi Render (GCP + Mac Mini): %v", err)
	}
	gcpYAMLBytes, err := os.ReadFile(filepath.Join(gcpDir, "Pulumi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	gcpYAML := string(gcpYAMLBytes)
	for _, want := range []string{
		"gcp:cloudrunv2/service:Service",
		"tls:index/privateKey:PrivateKey",
		"tailscale:index/acl:Acl",
		"tag:peer-mac-mini",
		"mac-mini:8090",
	} {
		if !strings.Contains(gcpYAML, want) {
			t.Fatalf("GCP+MacMini Pulumi.yaml missing %q", want)
		}
	}
}
