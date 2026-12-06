package stackdeploy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/stack"
	"github.com/parable-work/superschematic/internal/stackdeploy"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

type fakeHostDeployer struct {
	deployed    []registry.HostDeployRequest
	uninstalled []string
	restarted   []string
	logsOut     string
	statusOut   *registry.HostServiceStatus
	events      *[]string
}

func (f *fakeHostDeployer) DeployHost(_ context.Context, req registry.HostDeployRequest) (*registry.HostDeployResult, error) {
	f.deployed = append(f.deployed, req)
	if f.events != nil {
		*f.events = append(*f.events, "host:deploy:"+req.Deployable.Name)
	}
	return &registry.HostDeployResult{Release: "sha256:deadbeef12345678"}, nil
}

func (f *fakeHostDeployer) HostStatus(_ context.Context, _ registry.Run, d ir.ResolvedDeployable) (*registry.HostServiceStatus, error) {
	if f.statusOut != nil {
		return f.statusOut, nil
	}
	return &registry.HostServiceStatus{
		Deployable: d.Name,
		Host:       d.Host.Host,
		Hostname:   d.Host.Hostname,
		UnitName:   d.Host.UnitName,
		Release:    "deadbeef12345678",
		Active:     true,
		Healthy:    true,
	}, nil
}

func (f *fakeHostDeployer) HostLogs(_ context.Context, _ registry.Run, _ ir.ResolvedDeployable, _ int) (string, error) {
	return f.logsOut, nil
}

func (f *fakeHostDeployer) RestartHost(_ context.Context, _ registry.Run, d ir.ResolvedDeployable) error {
	f.restarted = append(f.restarted, d.Name)
	return nil
}

func (f *fakeHostDeployer) UninstallHost(_ context.Context, _ registry.Run, d ir.ResolvedDeployable) error {
	f.uninstalled = append(f.uninstalled, d.Name)
	if f.events != nil {
		*f.events = append(*f.events, "host:uninstall:"+d.Name)
	}
	return nil
}

type hostTestExt struct {
	prov     registry.Provisioner
	state    registry.StateStore
	secrets  registry.SecretStore
	deployer *fakeHostDeployer
}

func (e *hostTestExt) Name() string { return "host-deploy-test" }

func (e *hostTestExt) Register(r *registry.Registry) error {
	if err := r.RegisterProvisioner(registry.ProvisionerSpec{
		Name:        "fakeprov",
		Extension:   e.Name(),
		Provisioner: e.prov,
	}); err != nil {
		return err
	}
	if err := r.RegisterNetworkPlatform(registry.NetworkPlatformSpec{
		Name:      "mesh",
		Extension: e.Name(),
		Modes:     []ir.NetworkMode{ir.NetworkModeSidecar, ir.NetworkModeHost},
		ResourceTypes: map[string]json.RawMessage{
			"mesh:index:Policy": json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}},"additionalProperties":false}`),
		},
		Lower: func(ctx registry.NetworkContext) (registry.NetworkLowered, error) {
			return registry.NetworkLowered{
				Resources: []*ir.Resource{{
					ID:         "net.mesh.policy",
					Type:       "mesh:index:Policy",
					Phase:      ir.PhaseInfrastructure,
					Properties: map[string]any{"name": ctx.Network.Name},
				}},
			}, nil
		},
	}); err != nil {
		return err
	}
	if err := r.RegisterPlatform(registry.PlatformSpec{
		Name:         "cloud.run",
		Extension:    e.Name(),
		Provider:     "cloud",
		Kind:         ir.DeployableServer,
		Languages:    []string{registry.APILanguageGo},
		Artifact:     ir.ArtifactImage,
		NetworkModes: []ir.NetworkMode{ir.NetworkModeSidecar},
		Settings:     json.RawMessage(`{"type":"object","properties":{"minInstances":{"type":"integer"}},"additionalProperties":false}`),
		NameOf:       func(ctx registry.PlatformContext) any { return ctx.Deployable.Name },
		AddressOf:    func(ctx registry.PlatformContext) any { return "https://" + ctx.Deployable.Name + ".cloud" },
		Lower: func(ctx registry.PlatformContext) (registry.Lowered, error) {
			return registry.Lowered{
				Resources: []*ir.Resource{{
					ID:         ctx.Deployable.Name + ".service",
					Type:       "cloud:run:Service",
					Phase:      ir.PhaseRollout,
					Properties: map[string]any{"name": ctx.Deployable.ResourceName, "image": "example.invalid/" + ctx.Deployable.Name},
				}},
			}, nil
		},
	}); err != nil {
		return err
	}
	if err := r.RegisterPlatform(registry.PlatformSpec{
		Name:         "mesh.host",
		Extension:    e.Name(),
		Provider:     "mesh",
		Kind:         ir.DeployableServer,
		Languages:    []string{registry.APILanguageGo},
		Artifact:     ir.ArtifactHost,
		NetworkModes: []ir.NetworkMode{ir.NetworkModeHost},
		Settings:     json.RawMessage(`{"type":"object","required":["host"],"properties":{"host":{"type":"string"},"port":{"type":"integer"}},"additionalProperties":false}`),
		NameOf:       func(ctx registry.PlatformContext) any { return ctx.Deployable.Name },
		AddressOf:    func(ctx registry.PlatformContext) any { return "http://mac-mini:8090" },
		PrivateEndpoint: func(ctx registry.PlatformContext) (string, int) {
			return "mac-mini", 8090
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
					User:           "bridge",
					InstallDir:     "/usr/local/var/superschematic",
					UnitName:       "com.superschematic.app.prod.imessage-api",
				},
			}, nil
		},
		HostDeployer: e.deployer,
	}); err != nil {
		return err
	}
	return r.RegisterTarget(registry.TargetSpec{
		Name:        "cloud",
		Extension:   e.Name(),
		Provisioner: "fakeprov",
		Platforms:   map[ir.DeployableKind]string{ir.DeployableServer: "cloud.run"},
		ResourceTypes: map[string]json.RawMessage{
			"cloud:run:Service": json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"},"image":{"type":"string"}},"additionalProperties":false}`),
		},
		State:   e.state,
		Secrets: e.secrets,
	})
}

type secretCapableProvisioner struct {
	events       *[]string
	outputs      map[string]map[string]any
	secretValues map[string]string
}

func (p *secretCapableProvisioner) Render(*ir.ResolvedEnvironment, string) error { return nil }
func (p *secretCapableProvisioner) Plan(context.Context, registry.ProvisionRequest) ([]registry.PlannedChange, error) {
	return nil, nil
}
func (p *secretCapableProvisioner) Apply(_ context.Context, _ registry.ProvisionRequest, step ir.DeployStep) error {
	*p.events = append(*p.events, "prov:apply:"+string(step.Step)+":"+strings.Join(step.Resources, ","))
	return nil
}
func (p *secretCapableProvisioner) Destroy(context.Context, registry.ProvisionRequest) error {
	*p.events = append(*p.events, "prov:destroy")
	return nil
}
func (p *secretCapableProvisioner) Outputs(context.Context, registry.ProvisionRequest) (map[string]map[string]any, error) {
	return p.outputs, nil
}
func (p *secretCapableProvisioner) SecretOutput(_ context.Context, _ registry.ProvisionRequest, out ir.Output) (string, error) {
	k := out.Resource + "." + out.Name
	if v, ok := p.secretValues[k]; ok {
		return v, nil
	}
	return "", nil
}

type memState struct {
	data []byte
}

func (m *memState) Backend(context.Context, *ir.ResolvedEnvironment) (registry.StateBackend, error) {
	return registry.StateBackend{URL: "file:///tmp"}, nil
}
func (m *memState) ReadManifest(context.Context, registry.Run) ([]byte, error) {
	if m.data == nil {
		return nil, registry.ErrNoManifest
	}
	return m.data, nil
}
func (m *memState) WriteManifest(_ context.Context, _ registry.Run, data []byte) error {
	m.data = append([]byte(nil), data...)
	return nil
}
func (m *memState) DeleteManifest(context.Context, registry.Run) error {
	m.data = nil
	return nil
}

type memSecrets struct {
	vals map[string][]byte
}

func (m *memSecrets) Exists(_ context.Context, _ *ir.ResolvedEnvironment, id string) (bool, error) {
	_, ok := m.vals[id]
	return ok, nil
}
func (m *memSecrets) List(context.Context, *ir.ResolvedEnvironment) ([]string, error) {
	var keys []string
	for k := range m.vals {
		keys = append(keys, k)
	}
	return keys, nil
}
func (m *memSecrets) Set(_ context.Context, _ *ir.ResolvedEnvironment, id string, v []byte) error {
	m.vals[id] = append([]byte(nil), v...)
	return nil
}
func (m *memSecrets) Get(_ context.Context, _ *ir.ResolvedEnvironment, id string) ([]byte, error) {
	return m.vals[id], nil
}

func TestStackDeployMixedHostRolloutAndOperations(t *testing.T) {
	var events []string
	prov := &secretCapableProvisioner{
		events: &events,
		outputs: map[string]map[string]any{
			// Each edge's two rotating key slots (section 9.2).
			"imessage-api.calls.events-api.key.a": {
				"publicKeyPem": "-----BEGIN PUBLIC KEY-----\nPUBKEY\n-----END PUBLIC KEY-----\n",
			},
			"imessage-api.calls.events-api.key.b": {
				"publicKeyPem": "-----BEGIN PUBLIC KEY-----\nPUBKEYB\n-----END PUBLIC KEY-----\n",
			},
			"imessage-api.calls.events-api.key.a.rotation": {"rotationRfc3339": "2027-06-30T12:00:00Z"},
			"imessage-api.calls.events-api.key.b.rotation": {"rotationRfc3339": "2027-03-31T12:00:00Z"},
			"main-api.calls.imessage-api.key.a": {
				"publicKeyPem": "-----BEGIN PUBLIC KEY-----\nMAINPUB\n-----END PUBLIC KEY-----\n",
			},
			"main-api.calls.imessage-api.key.b": {
				"publicKeyPem": "-----BEGIN PUBLIC KEY-----\nMAINPUBB\n-----END PUBLIC KEY-----\n",
			},
			"main-api.calls.imessage-api.key.a.rotation": {"rotationRfc3339": "2027-06-30T12:00:00Z"},
			"main-api.calls.imessage-api.key.b.rotation": {"rotationRfc3339": "2027-03-31T12:00:00Z"},
		},
		secretValues: map[string]string{
			"imessage-api.calls.events-api.key.a.privateKeyPemPkcs8": "-----BEGIN PRIVATE KEY-----\nED25519SECRET\n-----END PRIVATE KEY-----\n",
			"imessage-api.calls.events-api.key.b.privateKeyPemPkcs8": "-----BEGIN PRIVATE KEY-----\nED25519SECRETB\n-----END PRIVATE KEY-----\n",
		},
	}
	state := &memState{}
	secrets := &memSecrets{vals: map[string][]byte{
		"ImsgConfig.APPLE_TOKEN": []byte("super-secret-apple-token"),
	}}
	deployer := &fakeHostDeployer{
		events:  &events,
		logsOut: "imessage bridge ready\n",
	}

	reg, err := generator.Assemble(registry.DefaultNaming(), &hostTestExt{
		prov:     prov,
		state:    state,
		secrets:  secrets,
		deployer: deployer,
	})
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}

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
			Name:     "imessage-api",
			Kind:     ir.SchemaKindAPI,
			Language: registry.APILanguageGo,
			Config: &stack.Config{Type: "ImsgConfig", Fields: []stack.ConfigField{
				{Name: "APPLE_TOKEN", Required: true, Secret: true},
				{Name: "BRIDGE_MODE", Required: true},
			}},
			Calls:      []ir.ServiceRef{eventsRef},
			Operations: []stack.Operation{{Name: "Imsg.send", ServiceCallers: &ir.ServiceCallers{}}},
		},
		{
			Name:       "events-api",
			Kind:       ir.SchemaKindAPI,
			Language:   registry.APILanguageGo,
			Operations: []stack.Operation{{Name: "Events.ingest", ServiceCallers: &ir.ServiceCallers{}}},
		},
	}

	st := &ir.Stack{
		Name:   "App",
		Deploy: []ir.ServiceRef{mainRef, imsgRef, eventsRef},
		Networks: []*ir.Network{{
			Name:    "DeviceMesh",
			Members: []ir.DeployableRef{{Service: &mainRef}, {Service: &imsgRef}, {Service: &eventsRef}},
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
			}},
			Settings: []*ir.DeployableSettings{
				{
					Of:     ir.DeployableRef{Service: &eventsRef},
					Values: map[string]any{"minInstances": float64(1)},
				},
				{
					Of:       ir.DeployableRef{Service: &imsgRef},
					Platform: "mesh.host",
					Values:   map[string]any{"host": "macMini", "port": float64(8090)},
					Env:      map[string]ir.EnvValue{"BRIDGE_MODE": {Value: "live"}},
				},
			},
		}},
	}

	env, err := stack.Resolve(reg, stack.Input{Stack: st, Services: services, Environment: "Prod"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}

	baseOpts := stackdeploy.Options{
		Registry: reg,
		Run:      registry.Run{Environment: env},
		Dir:      t.TempDir(),
	}
	manifest, err := stackdeploy.Deploy(context.Background(), stackdeploy.DeployOptions{
		Options: baseOpts,
		Images: map[string]string{
			"main-api":   "example.invalid/main-api@sha256:" + strings.Repeat("a", 64),
			"events-api": "example.invalid/events-api@sha256:" + strings.Repeat("b", 64),
		},
	})
	if err != nil {
		t.Fatalf("Deploy failed: %v", err)
	}

	if manifest.Hosts["imessage-api"] != "sha256:deadbeef12345678" {
		t.Fatalf("manifest.Hosts = %+v, want imessage-api release digest", manifest.Hosts)
	}
	if len(deployer.deployed) != 1 {
		t.Fatalf("expected 1 host deploy call, got %d", len(deployer.deployed))
	}
	gotEnv := deployer.deployed[0].Env
	if gotEnv["PORT"] != "8090" {
		t.Fatalf("PORT = %q, want 8090", gotEnv["PORT"])
	}
	if gotEnv["BRIDGE_MODE"] != "live" {
		t.Fatalf("BRIDGE_MODE = %q, want live", gotEnv["BRIDGE_MODE"])
	}
	if gotEnv["APPLE_TOKEN"] != "super-secret-apple-token" {
		t.Fatalf("APPLE_TOKEN = %q, want resolved secret", gotEnv["APPLE_TOKEN"])
	}
	// Verify Ed25519 private key from SecretOutputReader AND caller public key reached the host env!
	var foundKey, foundCallerPub bool
	for k, v := range gotEnv {
		if strings.HasSuffix(k, "_CREDENTIAL_SLOTS_A_KEY") && strings.Contains(v, "ED25519SECRET") {
			foundKey = true
		}
		if strings.Contains(k, "IMESSAGE_API_CALLERS") && strings.Contains(v, "MAINPUB") {
			foundCallerPub = true
		}
	}
	if !foundKey || !foundCallerPub {
		t.Fatalf("expected Ed25519 private key (found=%v) and caller public key (found=%v) in host env: %+v", foundKey, foundCallerPub, gotEnv)
	}
	// Verify exact topological rollout order:
	//   0: prov:apply:infrastructure:...
	//   1: prov:apply:rollout:events-api.service
	//   2: host:deploy:imessage-api (zero Pulumi apply for wave 2!)
	//   3: prov:apply:rollout:main-api.service
	if len(events) != 4 ||
		!strings.HasPrefix(events[0], "prov:apply:infrastructure:") ||
		events[1] != "prov:apply:rollout:events-api.service" ||
		events[2] != "host:deploy:imessage-api" ||
		events[3] != "prov:apply:rollout:main-api.service" {
		t.Fatalf("unexpected topological deploy event sequence: %v", events)
	}

	// Host control operations: status, logs, restart, uninstall.
	statuses, err := stackdeploy.HostStatus(context.Background(), stackdeploy.HostOptions{Options: baseOpts})
	if err != nil || len(statuses) != 1 || !statuses[0].Active || statuses[0].Deployable != "imessage-api" {
		t.Fatalf("HostStatus = %+v, %v", statuses, err)
	}
	var logOut bytes.Buffer
	if err := stackdeploy.HostLogs(context.Background(), stackdeploy.HostLogsOptions{
		HostOptions: stackdeploy.HostOptions{Options: baseOpts, Deployable: "imessage-api"},
		Lines:       25,
		Output:      &logOut,
	}); err != nil || !strings.Contains(logOut.String(), "imessage bridge ready") {
		t.Fatalf("HostLogs = %q, %v", logOut.String(), err)
	}
	if err := stackdeploy.RestartHost(context.Background(), stackdeploy.HostOptions{Options: baseOpts, Deployable: "imessage-api"}); err != nil {
		t.Fatalf("RestartHost: %v", err)
	}
	if len(deployer.restarted) != 1 || deployer.restarted[0] != "imessage-api" {
		t.Fatalf("restarted = %v", deployer.restarted)
	}

	// Destroy uninstalls managed host services BEFORE tearing down network/ACLs via provisioner.
	events = nil
	if err := stackdeploy.Destroy(context.Background(), baseOpts); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if len(events) != 2 || events[0] != "host:uninstall:imessage-api" || events[1] != "prov:destroy" {
		t.Fatalf("Destroy event order = %v, want [host:uninstall:imessage-api prov:destroy]", events)
	}
}
