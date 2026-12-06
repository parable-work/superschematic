package stack_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/stack"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

type networkTestExtension struct {
	observedRuntimes map[string][]*ir.NetworkRuntimeSpec
}

func (e *networkTestExtension) Name() string { return "network-test" }

func (e *networkTestExtension) Register(reg *registry.Registry) error {
	serverSettings := json.RawMessage(`{"type":"object","properties":{"minInstances":{"type":"integer","minimum":0}},"additionalProperties":false}`)
	lowerSvc := func(ctx registry.PlatformContext) (registry.Lowered, error) {
		if e.observedRuntimes != nil {
			for _, att := range ctx.Deployable.Networks {
				if att.Runtime != nil {
					e.observedRuntimes[ctx.Deployable.Name] = append(e.observedRuntimes[ctx.Deployable.Name], att.Runtime)
				}
			}
		}
		return registry.Lowered{
			Resources: []*ir.Resource{{
				ID:         ctx.Deployable.Name + ".service",
				Type:       "cloud:run:Service",
				Properties: map[string]any{"name": ctx.Deployable.ResourceName},
			}},
		}, nil
	}
	for _, spec := range []registry.PlatformSpec{
		{
			Name:         "cloud.sidecar",
			Extension:    e.Name(),
			Provider:     "cloud",
			Kind:         ir.DeployableServer,
			Languages:    []string{registry.APILanguageGo, registry.APILanguageTypeScript},
			Settings:     serverSettings,
			NetworkModes: []registry.NetworkMode{registry.NetworkModeSidecar},
			NameOf:       func(ctx registry.PlatformContext) any { return ctx.Deployable.Name },
			AddressOf:    func(ctx registry.PlatformContext) any { return "https://" + ctx.Deployable.Name + ".internal" },
			Lower:        lowerSvc,
		},
		{
			Name:         "cloud.incontainer",
			Extension:    e.Name(),
			Provider:     "edge",
			Kind:         ir.DeployableServer,
			Languages:    []string{registry.APILanguageGo, registry.APILanguageTypeScript},
			Settings:     serverSettings,
			NetworkModes: []registry.NetworkMode{registry.NetworkModeInContainer},
			NameOf:       func(ctx registry.PlatformContext) any { return ctx.Deployable.Name },
			AddressOf:    func(ctx registry.PlatformContext) any { return "https://" + ctx.Deployable.Name + ".edge" },
			Lower:        lowerSvc,
		},
		{
			Name:         "host.server",
			Extension:    e.Name(),
			Provider:     "mesh",
			Kind:         ir.DeployableServer,
			Languages:    []string{registry.APILanguageGo, registry.APILanguageTypeScript},
			Artifact:     ir.ArtifactHost,
			Settings:     json.RawMessage(`{"type":"object","required":["host"],"properties":{"host":{"type":"string"},"port":{"type":"integer"}},"additionalProperties":false}`),
			NetworkModes: []registry.NetworkMode{registry.NetworkModeHost},
			NameOf:       func(ctx registry.PlatformContext) any { return ctx.Deployable.Name },
			AddressOf:    func(ctx registry.PlatformContext) any { return "http://mac-mini:8090" },
			PrivateEndpoint: func(ctx registry.PlatformContext) (string, int) {
				port := 8090
				if p, ok := ctx.Deployable.Settings["port"].(float64); ok && p > 0 {
					port = int(p)
				}
				return "mac-mini", port
			},
			Lower: func(ctx registry.PlatformContext) (registry.Lowered, error) {
				return registry.Lowered{
					Host: &ir.ResolvedHost{
						Network:        "DeviceMesh",
						Host:           "macMini",
						Hostname:       "mac-mini",
						OS:             "macos",
						Arch:           "arm64",
						Port:           8090,
						ServiceManager: "launchd",
						User:           "superschematic",
						InstallDir:     "/usr/local/var/superschematic",
						UnitName:       "com.superschematic.app.prod." + ctx.Deployable.Name,
					},
				}, nil
			},
		},
		{
			Name:      "cloud.isolate",
			Extension: e.Name(),
			Provider:  "cloud",
			Kind:      ir.DeployableServer,
			Languages: []string{registry.APILanguageTypeScript},
			NameOf:    func(ctx registry.PlatformContext) any { return ctx.Deployable.Name },
			AddressOf: func(ctx registry.PlatformContext) any { return "https://" + ctx.Deployable.Name + ".workers" },
			Lower:     lowerSvc,
		},
	} {
		if err := reg.RegisterPlatform(spec); err != nil {
			return err
		}
	}
	if err := reg.RegisterTarget(registry.TargetSpec{
		Name:      "cloud",
		Extension: e.Name(),
		Platforms: map[ir.DeployableKind]string{ir.DeployableServer: "cloud.sidecar"},
		ResourceTypes: map[string]json.RawMessage{
			"cloud:run:Service": json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}},"additionalProperties":false}`),
		},
	}); err != nil {
		return err
	}
	if err := reg.RegisterTarget(registry.TargetSpec{
		Name:      "edge",
		Extension: e.Name(),
		Platforms: map[ir.DeployableKind]string{ir.DeployableServer: "cloud.isolate"},
		ResourceTypes: map[string]json.RawMessage{
			"cloud:run:Service": json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}},"additionalProperties":false}`),
		},
	}); err != nil {
		return err
	}
	if err := reg.RegisterConnector(registry.ConnectorSpec{
		Name:      "cloud.http",
		Extension: e.Name(),
		Edge:      ir.EdgeHTTP,
		From:      "cloud.sidecar",
		To:        "cloud.sidecar",
		Connect: func(ctx registry.ConnectorContext) (registry.Connected, error) {
			return registry.Connected{
				Value: ir.ServiceEndpoint{URL: ctx.To.Address},
			}, nil
		},
	}); err != nil {
		return err
	}
	return reg.RegisterNetworkPlatform(registry.NetworkPlatformSpec{
		Name:      "mesh",
		Extension: e.Name(),
		Modes:     []registry.NetworkMode{registry.NetworkModeSidecar, registry.NetworkModeInContainer, registry.NetworkModeHost},
		Values:    json.RawMessage(`{"type":"object","properties":{"netId":{"type":"string"}},"additionalProperties":false}`),
		ResourceTypes: map[string]json.RawMessage{
			"pulumi:providers:mesh": json.RawMessage(`{"type":"object","properties":{"netId":{"type":"string"},"token":{"type":"string"}},"additionalProperties":false}`),
			"mesh:index:Policy":     json.RawMessage(`{"type":"object","properties":{"members":{"type":"array","items":{"type":"string"}}},"additionalProperties":false}`),
			"mesh:index:Client":     json.RawMessage(`{"type":"object","properties":{"tag":{"type":"string"}},"additionalProperties":false}`),
		},
		Credentials: func(ctx registry.NetworkContext) []ir.PlatformCredential {
			slug := strings.ToLower(ctx.Network.Name)
			return []ir.PlatformCredential{{
				Secret:      ctx.Environment.Stack + "-" + ctx.Environment.Name + "-" + slug + "-token",
				Env:         "MESH_" + strings.ToUpper(slug) + "_TOKEN",
				Config:      "mesh_" + slug + "_token",
				Description: "mesh token",
			}}
		},
		Lower: func(ctx registry.NetworkContext) (registry.NetworkLowered, error) {
			slug := strings.ToLower(ctx.Network.Name)
			provID := "net." + slug + ".provider"
			netID, _ := ctx.Network.Values["netId"].(string)
			resources := []*ir.Resource{
				{
					ID:   provID,
					Type: "pulumi:providers:mesh",
					Properties: map[string]any{
						"netId": netID,
						"token": ir.Config("mesh_" + slug + "_token"),
					},
				},
				{
					ID:         "net." + slug + ".policy",
					Type:       "mesh:index:Policy",
					Provider:   provID,
					Properties: map[string]any{"members": ctx.Network.Members},
				},
			}
			runtimes := map[string]*ir.NetworkRuntimeSpec{}
			for _, m := range ctx.Members {
				clientID := "net." + slug + ".client." + m.Name
				resources = append(resources, &ir.Resource{
					ID:            clientID,
					Type:          "mesh:index:Client",
					Provider:      provID,
					SecretOutputs: []string{"secret"},
					Properties:    map[string]any{"tag": "tag:" + m.Name},
				})
				runtimes[m.Name] = &ir.NetworkRuntimeSpec{
					Image: "ghcr.io/example/net-mesh:v1",
					Env:   map[string]any{"NET_NAME": ctx.Network.Name},
					Secrets: []ir.NetworkSecretRef{{
						Env:   "NET_SECRET",
						Value: ir.Output{Resource: clientID, Name: "secret"},
					}},
				}
			}
			return registry.NetworkLowered{Resources: resources, MemberRuntimes: runtimes}, nil
		},
	})
}

func networkTestRegistry(t *testing.T, observedRuntimes map[string][]*ir.NetworkRuntimeSpec) *registry.Registry {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), &networkTestExtension{observedRuntimes: observedRuntimes})
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

func meshAPI(name string, withProvider bool) stack.Service {
	fields := []stack.ConfigField{
		{Name: "IMESSAGE_URL", Required: true},
		{Name: "BACKUP_ADDR", Required: false},
		{Name: "API_SECRET", Required: true, Secret: true},
	}
	svc := stack.Service{
		Name:     name,
		Kind:     ir.SchemaKindAPI,
		Language: registry.APILanguageTypeScript,
		Config:   &stack.Config{Type: "MainConfig", Fields: fields},
	}
	if withProvider {
		svc.Config.Fields = append(svc.Config.Fields, stack.ConfigField{Name: "IMESSAGE", Required: true})
		svc.ProviderSlots = map[string]string{"IMESSAGE": ir.RuntimeChannel}
		svc.Providers = []*ir.RuntimeProvider{{
			Name:       "imessage-bridge",
			Implements: ir.RuntimeChannel,
			Package:    "@example/imessage-bridge",
			Config:     []ir.ProviderConfigKey{{Key: "URL"}},
		}}
	}
	return svc
}

func TestResolveNetworksLocalAndPeerBindings(t *testing.T) {
	reg := networkTestRegistry(t, nil)
	apiRef := ir.ServiceRef{Name: "main-api", Kind: ir.SchemaKindAPI}
	st := &ir.Stack{
		Name:   "App",
		Deploy: []ir.ServiceRef{apiRef},
		Networks: []*ir.Network{{
			Name:    "DeviceMesh",
			Members: []ir.DeployableRef{{Service: &apiRef}},
			Peers: map[string]*ir.NetworkPeer{
				"macMini": {
					OS: "macos",
					Ports: map[string]*ir.NetworkPort{
						"imessage": {Port: 8090, Protocol: ir.NetworkProtocolHTTP},
						"raw":      {Port: 9000, Protocol: ir.NetworkProtocolTCP},
					},
				},
			},
		}},
		Environments: []*ir.Environment{{
			Name:   "Dev",
			Target: "local",
			Networks: []*ir.NetworkPlacement{{
				Of:       "DeviceMesh",
				Provider: "local",
				Values:   map[string]any{"peers": map[string]any{"macMini": "192.168.1.42"}},
			}},
			Settings: []*ir.DeployableSettings{{
				Of: ir.DeployableRef{Service: &apiRef},
				Env: map[string]ir.EnvValue{
					"IMESSAGE":     {Value: "imessage-bridge"},
					"IMESSAGE_URL": {Peer: &ir.PeerRef{Network: "DeviceMesh", Peer: "macMini", Port: "imessage"}},
					"BACKUP_ADDR":  {Peer: &ir.PeerRef{Network: "DeviceMesh", Peer: "macMini", Port: "raw"}},
				},
			}},
		}},
	}
	env, err := stack.Resolve(reg, stack.Input{
		Stack:       st,
		Services:    []stack.Service{meshAPI("main-api", true)},
		Environment: "Dev",
	})
	if err != nil {
		t.Fatalf("resolve Dev: %v", err)
	}
	d := env.Deployable("main-api")
	if len(d.Networks) != 1 || d.Networks[0].Mode != ir.NetworkModeLocal {
		t.Fatalf("expected 1 local network attachment, got %+v", d.Networks)
	}
	got := map[string]*ir.Binding{}
	for _, b := range d.Bindings {
		got[b.Field] = b
	}
	if got["IMESSAGE_URL"].Source != ir.BindingPeer || got["IMESSAGE_URL"].Value != "http://192.168.1.42:8090" {
		t.Fatalf("IMESSAGE_URL binding = %+v", got["IMESSAGE_URL"])
	}
	if got["BACKUP_ADDR"].Source != ir.BindingPeer || got["BACKUP_ADDR"].Value != "192.168.1.42:9000" {
		t.Fatalf("BACKUP_ADDR binding = %+v", got["BACKUP_ADDR"])
	}
	// @providers slot must resolve with IMESSAGE_URL satisfied by BindingPeer.
	if len(d.Providers) != 1 || d.Providers[0].Provider != "imessage-bridge" {
		t.Fatalf("expected resolved imessage-bridge provider, got %+v", d.Providers)
	}
}

func TestResolveNetworksIncompatiblePlatformRefused(t *testing.T) {
	reg := networkTestRegistry(t, nil)
	apiRef := ir.ServiceRef{Name: "main-api", Kind: ir.SchemaKindAPI}
	st := &ir.Stack{
		Name:   "App",
		Deploy: []ir.ServiceRef{apiRef},
		Networks: []*ir.Network{{
			Name:    "DeviceMesh",
			Members: []ir.DeployableRef{{Service: &apiRef}},
			Peers: map[string]*ir.NetworkPeer{
				"macMini": {Ports: map[string]*ir.NetworkPort{"imessage": {Port: 8090, Protocol: ir.NetworkProtocolHTTP}}},
			},
		}},
		Environments: []*ir.Environment{{
			Name:     "Edge",
			Target:   "edge", // places server on cloud.isolate (NetworkModes: nil)
			Networks: []*ir.NetworkPlacement{{Of: "DeviceMesh", Provider: "mesh", Values: map[string]any{"netId": "T1"}}},
			Settings: []*ir.DeployableSettings{{
				Of:  ir.DeployableRef{Service: &apiRef},
				Env: map[string]ir.EnvValue{"IMESSAGE_URL": {Peer: &ir.PeerRef{Network: "DeviceMesh", Peer: "macMini", Port: "imessage"}}},
			}},
		}},
	}
	_, err := stack.Resolve(reg, stack.Input{
		Stack:       st,
		Services:    []stack.Service{meshAPI("main-api", false)},
		Environment: "Edge",
	})
	var errs *stack.Errors
	if !errors.As(err, &errs) || !errs.Has(stack.CodeUnrealizable) {
		t.Fatalf("expected CodeUnrealizable, got %v", err)
	}
	if !strings.Contains(err.Error(), "cloud.isolate") || !strings.Contains(err.Error(), "cloud.sidecar") {
		t.Fatalf("expected actionable error naming cloud.isolate and compatible platform, got:\n%v", err)
	}
}

func TestResolveNetworksMultiNetworkDeterministicPortsAndLoweringOrder(t *testing.T) {
	observed := map[string][]*ir.NetworkRuntimeSpec{}
	reg := networkTestRegistry(t, observed)
	apiRef := ir.ServiceRef{Name: "main-api", Kind: ir.SchemaKindAPI}
	st := &ir.Stack{
		Name:   "App",
		Deploy: []ir.ServiceRef{apiRef},
		Networks: []*ir.Network{
			{
				Name:    "AlphaMesh",
				Members: []ir.DeployableRef{{Service: &apiRef}},
				Peers: map[string]*ir.NetworkPeer{
					"macMini": {Ports: map[string]*ir.NetworkPort{"imessage": {Port: 8090, Protocol: ir.NetworkProtocolHTTP}}},
				},
			},
			{
				Name:    "BetaMesh",
				Members: []ir.DeployableRef{{Service: &apiRef}},
				Peers: map[string]*ir.NetworkPeer{
					"printer": {Ports: map[string]*ir.NetworkPort{"ipp": {Port: 631, Protocol: ir.NetworkProtocolTCP}}},
				},
			},
		},
		Environments: []*ir.Environment{{
			Name:   "Prod",
			Target: "cloud",
			Networks: []*ir.NetworkPlacement{
				{Of: "BetaMesh", Provider: "mesh", Values: map[string]any{"netId": "T2"}},
				{Of: "AlphaMesh", Provider: "mesh", Values: map[string]any{"netId": "T1"}},
			},
			Settings: []*ir.DeployableSettings{{
				Of: ir.DeployableRef{Service: &apiRef},
				Env: map[string]ir.EnvValue{
					"IMESSAGE_URL": {Peer: &ir.PeerRef{Network: "AlphaMesh", Peer: "macMini", Port: "imessage"}},
					"BACKUP_ADDR":  {Peer: &ir.PeerRef{Network: "BetaMesh", Peer: "printer", Port: "ipp"}},
				},
			}},
		}},
	}
	env, err := stack.Resolve(reg, stack.Input{
		Stack:       st,
		Services:    []stack.Service{meshAPI("main-api", false)},
		Environment: "Prod",
	})
	if err != nil {
		t.Fatalf("resolve Prod: %v", err)
	}
	if len(env.Networks) != 2 || env.Networks[0].Name != "AlphaMesh" || env.Networks[1].Name != "BetaMesh" {
		t.Fatalf("expected sorted [AlphaMesh, BetaMesh], got %+v", env.Networks)
	}
	d := env.Deployable("main-api")
	if len(d.Networks) != 2 {
		t.Fatalf("expected 2 attachments, got %d", len(d.Networks))
	}
	if d.Networks[0].HealthPort != 19000 || d.Networks[1].HealthPort != 19001 {
		t.Fatalf("health ports = %d, %d; want 19000, 19001", d.Networks[0].HealthPort, d.Networks[1].HealthPort)
	}
	if d.Networks[0].Forwards[0].LocalPort != 18000 || d.Networks[1].Forwards[0].LocalPort != 18001 {
		t.Fatalf("forward ports = %d, %d; want 18000, 18001", d.Networks[0].Forwards[0].LocalPort, d.Networks[1].Forwards[0].LocalPort)
	}
	// Compute platform Lower must have received both network RuntimeSpecs.
	if len(observed["main-api"]) != 2 {
		t.Fatalf("compute platform saw %d network runtimes, want 2", len(observed["main-api"]))
	}
	// Round-trip through JSON to verify UnmarshalJSON decodes Runtime secret refs.
	raw, err := stack.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := stack.Unmarshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	secVal := decoded.Deployable("main-api").Networks[0].Runtime.Secrets[0].Value
	if out, ok := secVal.(ir.Output); !ok || out.Resource != "net.alphamesh.client.main-api" || out.Name != "secret" {
		t.Fatalf("decoded runtime secret = %#v", secVal)
	}
}

func TestResolveNetworksExtendsDisableAndInboundGuardrail(t *testing.T) {
	reg := networkTestRegistry(t, nil)
	apiRef := ir.ServiceRef{Name: "main-api", Kind: ir.SchemaKindAPI}
	falseVal := false
	st := &ir.Stack{
		Name:   "App",
		Deploy: []ir.ServiceRef{apiRef},
		Networks: []*ir.Network{{
			Name:    "DeviceMesh",
			Members: []ir.DeployableRef{{Service: &apiRef}},
			Peers: map[string]*ir.NetworkPeer{
				"macMini": {
					Ports: map[string]*ir.NetworkPort{"imessage": {Port: 8090, Protocol: ir.NetworkProtocolHTTP}},
					Calls: []ir.DeployableRef{{Service: &apiRef}},
				},
			},
		}},
		Environments: []*ir.Environment{
			{
				Name:     "Staging",
				Target:   "cloud",
				Networks: []*ir.NetworkPlacement{{Of: "DeviceMesh", Provider: "mesh", Values: map[string]any{"netId": "T1"}}},
				Settings: []*ir.DeployableSettings{{
					Of:     ir.DeployableRef{Service: &apiRef},
					Values: map[string]any{"minInstances": 1},
					Env:    map[string]ir.EnvValue{"IMESSAGE_URL": {Peer: &ir.PeerRef{Network: "DeviceMesh", Peer: "macMini", Port: "imessage"}}},
				}},
			},
			{
				Name:    "StagingScaleZero",
				Extends: "Staging",
				Settings: []*ir.DeployableSettings{{
					Of:     ir.DeployableRef{Service: &apiRef},
					Values: map[string]any{"minInstances": 0},
				}},
			},
			{
				Name:     "PreviewDisabled",
				Extends:  "Staging",
				Networks: []*ir.NetworkPlacement{{Of: "DeviceMesh", Enabled: &falseVal}},
			},
			{
				Name:     "PreviewOverridden",
				Extends:  "Staging",
				Networks: []*ir.NetworkPlacement{{Of: "DeviceMesh", Enabled: &falseVal}},
				Settings: []*ir.DeployableSettings{{
					Of:  ir.DeployableRef{Service: &apiRef},
					Env: map[string]ir.EnvValue{"IMESSAGE_URL": {Value: "http://stub.internal"}},
				}},
			},
		},
	}

	// Staging succeeds with minInstances: 1 and Inbound populated.
	env, err := stack.Resolve(reg, stack.Input{Stack: st, Services: []stack.Service{meshAPI("main-api", false)}, Environment: "Staging"})
	if err != nil {
		t.Fatalf("resolve Staging: %v", err)
	}
	if env.Deployable("main-api").Networks[0].Inbound == nil {
		t.Fatalf("expected Inbound on main-api attachment")
	}

	// StagingScaleZero fails inbound guardrail with CodeUnrealizable.
	_, err = stack.Resolve(reg, stack.Input{Stack: st, Services: []stack.Service{meshAPI("main-api", false)}, Environment: "StagingScaleZero"})
	var errs *stack.Errors
	if !errors.As(err, &errs) || !errs.Has(stack.CodeUnrealizable) || !strings.Contains(err.Error(), "minInstances >= 1") {
		t.Fatalf("expected minInstances >= 1 guardrail error, got %v", err)
	}

	// PreviewDisabled fails because inherited IMESSAGE_URL still references disabled DeviceMesh.
	_, err = stack.Resolve(reg, stack.Input{Stack: st, Services: []stack.Service{meshAPI("main-api", false)}, Environment: "PreviewDisabled"})
	if !errors.As(err, &errs) || !errs.Has(stack.CodeInvalidSettings) || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("expected disabled network binding error, got %v", err)
	}

	// PreviewOverridden succeeds with zero networks.
	env, err = stack.Resolve(reg, stack.Input{Stack: st, Services: []stack.Service{meshAPI("main-api", false)}, Environment: "PreviewOverridden"})
	if err != nil {
		t.Fatalf("resolve PreviewOverridden: %v", err)
	}
	if len(env.Networks) != 0 || len(env.Deployable("main-api").Networks) != 0 {
		t.Fatalf("expected zero networks in PreviewOverridden, got %+v", env.Networks)
	}
}

func TestPrivateNetworkCrossProviderHTTP(t *testing.T) {
	reg := networkTestRegistry(t, nil)
	cloudA := ir.ServiceRef{Name: "cloud-a", Kind: ir.SchemaKindAPI}
	cloudB := ir.ServiceRef{Name: "cloud-b", Kind: ir.SchemaKindAPI}
	edgeRef := ir.ServiceRef{Name: "edge-api", Kind: ir.SchemaKindAPI}
	hostRef := ir.ServiceRef{Name: "mac-api", Kind: ir.SchemaKindAPI}

	// Acyclic cross-provider call DAG:
	//   cloud-a -> cloud-b (same provider: native connector)
	//   cloud-a -> mac-api (cloud -> managed BYO host: network.http)
	//   mac-api -> edge-api (managed BYO host -> edge container: network.http)
	//   cloud-a -> edge-api (cloud -> edge container: network.http)
	services := []stack.Service{
		{
			Name:       "cloud-a",
			Kind:       ir.SchemaKindAPI,
			Language:   registry.APILanguageGo,
			Calls:      []ir.ServiceRef{cloudB, edgeRef, hostRef},
			Operations: []stack.Operation{{Name: "CloudA.ping", ServiceCallers: &ir.ServiceCallers{}}},
		},
		{
			Name:       "cloud-b",
			Kind:       ir.SchemaKindAPI,
			Language:   registry.APILanguageGo,
			Operations: []stack.Operation{{Name: "CloudB.ping"}},
		},
		{
			Name:       "edge-api",
			Kind:       ir.SchemaKindAPI,
			Language:   registry.APILanguageGo,
			Operations: []stack.Operation{{Name: "Edge.ping", ServiceCallers: &ir.ServiceCallers{}}},
		},
		{
			Name:       "mac-api",
			Kind:       ir.SchemaKindAPI,
			Language:   registry.APILanguageGo,
			Calls:      []ir.ServiceRef{edgeRef},
			Operations: []stack.Operation{{Name: "Mac.send", ServiceCallers: &ir.ServiceCallers{}}},
		},
	}

	makeEnv := func(edgeMinInstances float64) *ir.Stack {
		edgeSettings := map[string]any{}
		if edgeMinInstances > 0 {
			edgeSettings["minInstances"] = edgeMinInstances
		}
		return &ir.Stack{
			Name:   "App",
			Deploy: []ir.ServiceRef{cloudA, cloudB, edgeRef, hostRef},
			// Note: NONE of cloud-b, edge-api, or mac-api are exposed!
			Networks: []*ir.Network{{
				Name: "DeviceMesh",
				Members: []ir.DeployableRef{
					{Service: &cloudA},
					{Service: &cloudB},
					{Service: &edgeRef},
					{Service: &hostRef},
				},
				Peers: map[string]*ir.NetworkPeer{
					"macMini": {OS: "macos", SSH: true},
				},
			}},
			Environments: []*ir.Environment{{
				Name:   "Prod",
				Target: "cloud",
				Networks: []*ir.NetworkPlacement{{
					Of:       "DeviceMesh",
					Provider: "mesh",
					Values:   map[string]any{"netId": "net-1"},
				}},
				Settings: []*ir.DeployableSettings{
					{
						Of:       ir.DeployableRef{Service: &edgeRef},
						Platform: "cloud.incontainer",
						Values:   edgeSettings,
					},
					{
						Of:       ir.DeployableRef{Service: &hostRef},
						Platform: "host.server",
						Values:   map[string]any{"host": "macMini", "port": float64(8090)},
					},
				},
			}},
		}
	}

	// 1. Cross-provider private EdgeHTTP to serverless edge-api fails if edge-api has no minInstances >= 1.
	_, err := stack.Resolve(reg, stack.Input{Stack: makeEnv(0), Services: services, Environment: "Prod"})
	var errs *stack.Errors
	if !errors.As(err, &errs) || !errs.Has(stack.CodeUnrealizable) || !strings.Contains(err.Error(), "minInstances >= 1") {
		t.Fatalf("expected minInstances >= 1 guardrail on private EdgeHTTP to serverless callee, got: %v", err)
	}

	// 2. With minInstances: 1 on edge-api (and none needed on host.server mac-api), all private edges resolve cleanly!
	env, err := stack.Resolve(reg, stack.Input{Stack: makeEnv(1), Services: services, Environment: "Prod"})
	if err != nil {
		t.Fatalf("resolve Prod with private cross-provider edges: %v", err)
	}

	edgesByID := map[string]*ir.Edge{}
	for _, e := range env.Edges {
		edgesByID[e.ID] = e
	}

	// Same-provider native connector MUST still win over network.http!
	sameProv := edgesByID[ir.EdgeID(ir.EdgeHTTP, "cloud-a", "cloud-b")]
	if sameProv == nil || sameProv.Connector != "cloud.http" || sameProv.Network != "" {
		t.Fatalf("same-provider edge should keep native connector, got: %+v", sameProv)
	}

	// Cross-provider edges over shared DeviceMesh MUST use network.http without public exposure!
	for _, id := range []string{
		ir.EdgeID(ir.EdgeHTTP, "cloud-a", "edge-api"),
		ir.EdgeID(ir.EdgeHTTP, "cloud-a", "mac-api"),
		ir.EdgeID(ir.EdgeHTTP, "mac-api", "edge-api"),
	} {
		e := edgesByID[id]
		if e == nil || e.Connector != "network.http" || e.Network != "DeviceMesh" {
			t.Fatalf("edge %s = %+v, want connector network.http on DeviceMesh", id, e)
		}
	}

	// Host-mode caller mac-api gets direct overlay URL (not 127.0.0.1 forward).
	macDep := env.Deployable("mac-api")
	if macDep == nil || macDep.Host == nil {
		t.Fatalf("expected mac-api Host metadata")
	}
	var sawDirectEdgeFwd bool
	for _, fwd := range macDep.Networks[0].Forwards {
		if fwd.Member == "edge-api" && strings.HasPrefix(fwd.Address, "http://app-prod-edge-api:80") {
			sawDirectEdgeFwd = true
		}
	}
	if !sawDirectEdgeFwd {
		t.Fatalf("expected mac-api host forward to edge-api MagicDNS host, got: %+v", macDep.Networks[0].Forwards)
	}

	// Edge-api records inbound member callers cloud-a and mac-api.
	edgeDep := env.Deployable("edge-api")
	if edgeDep.Networks[0].Inbound == nil || len(edgeDep.Networks[0].Inbound.FromMembers) != 2 {
		t.Fatalf("expected edge-api Inbound.FromMembers=[cloud-a mac-api], got: %+v", edgeDep.Networks[0].Inbound)
	}
}
