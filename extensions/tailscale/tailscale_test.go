package tailscale

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/generator"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"
)

type fakeClient struct {
	createdTailnet CreatedTailnet
	createdKeys    []CreateAuthKeyRequest
	devices        []Device
	deleted        []string
	createCalls    int
}

func (f *fakeClient) CreateTailnet(_ context.Context, _ OAuthCredentials, displayName string) (CreatedTailnet, error) {
	f.createCalls++
	out := f.createdTailnet
	if out.DisplayName == "" {
		out.DisplayName = displayName
	}
	return out, nil
}

func (f *fakeClient) CreateAuthKey(_ context.Context, _ OAuthCredentials, _ string, req CreateAuthKeyRequest) (CreatedAuthKey, error) {
	f.createdKeys = append(f.createdKeys, req)
	return CreatedAuthKey{
		ID:        "key-1",
		Key:       "tskey-auth-single-use-123",
		ExpiresAt: time.Date(2026, 11, 28, 23, 0, 0, 0, time.UTC),
	}, nil
}

func (f *fakeClient) ListDevices(_ context.Context, _ OAuthCredentials, _ string) ([]Device, error) {
	return f.devices, nil
}

func (f *fakeClient) DeleteDevice(_ context.Context, _ OAuthCredentials, deviceID string) error {
	f.deleted = append(f.deleted, deviceID)
	return nil
}

// sidecarTargetExtension registers a minimal sidecar-capable compute platform
// so tailscale tests remain completely independent of extensions/gcp.
type sidecarTargetExtension struct{}

func (sidecarTargetExtension) Name() string { return "test-sidecar-target" }

func (sidecarTargetExtension) Register(r *registry.Registry) error {
	if err := r.RegisterPlatform(registry.PlatformSpec{
		Name:         "test.run",
		Extension:    "test-sidecar-target",
		Provider:     "test",
		Kind:         ir.DeployableServer,
		Languages:    []string{registry.APILanguageGo, registry.APILanguageTypeScript},
		Settings:     json.RawMessage(`{"type":"object","properties":{"minInstances":{"type":"integer","minimum":0}},"additionalProperties":false}`),
		NetworkModes: []registry.NetworkMode{registry.NetworkModeSidecar},
		NameOf:       func(ctx registry.PlatformContext) any { return ctx.Deployable.Name },
		AddressOf:    func(ctx registry.PlatformContext) any { return "https://" + ctx.Deployable.Name + ".internal" },
		Lower: func(ctx registry.PlatformContext) (registry.Lowered, error) {
			return registry.Lowered{
				Resources: []*ir.Resource{{
					ID:         ctx.Deployable.Name + ".service",
					Type:       "test:run:Service",
					Properties: map[string]any{"name": ctx.Deployable.ResourceName},
				}},
			}, nil
		},
	}); err != nil {
		return err
	}
	return r.RegisterTarget(registry.TargetSpec{
		Name:      "testcloud",
		Extension: "test-sidecar-target",
		Platforms: map[ir.DeployableKind]string{ir.DeployableServer: "test.run"},
		ResourceTypes: map[string]json.RawMessage{
			"test:run:Service": json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}},"additionalProperties":false}`),
		},
	})
}

func TestTailscaleResolveSingleAndDualNetworks(t *testing.T) {
	reg, err := generator.Assemble(registry.DefaultNaming(), sidecarTargetExtension{}, Extension{
		SidecarImage: "ghcr.io/parable-work/superschematic-net-tailscale@sha256:deadbeef",
	})
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}

	apiRef := ir.ServiceRef{Name: "main-api", Kind: ir.SchemaKindAPI}
	st := &ir.Stack{
		Name:   "Shop",
		Deploy: []ir.ServiceRef{apiRef},
		Networks: []*ir.Network{
			{
				Name:    "DeviceMesh",
				Members: []ir.DeployableRef{{Service: &apiRef}},
				Peers: map[string]*ir.NetworkPeer{
					"macMini": {
						Description: "Office Mac Mini",
						OS:          "macos",
						Ports: map[string]*ir.NetworkPort{
							"imessage": {Port: 8090, Protocol: ir.NetworkProtocolHTTP},
						},
						Calls: []ir.DeployableRef{{Service: &apiRef}},
					},
				},
			},
			{
				Name:    "PartnerMesh",
				Members: []ir.DeployableRef{{Service: &apiRef}},
				Peers: map[string]*ir.NetworkPeer{
					"erpBox": {
						OS: "linux",
						Ports: map[string]*ir.NetworkPort{
							"sync": {Port: 9443, Protocol: ir.NetworkProtocolHTTPS},
						},
					},
				},
			},
		},
		Environments: []*ir.Environment{{
			Name:   "Production",
			Target: "testcloud",
			Networks: []*ir.NetworkPlacement{
				{Of: "DeviceMesh", Provider: Platform, Values: map[string]any{"tailnetId": "T111CNTRL"}},
				{Of: "PartnerMesh", Provider: Platform, Values: map[string]any{"tailnetId": "T222CNTRL"}},
			},
			Settings: []*ir.DeployableSettings{{
				Of:     ir.DeployableRef{Service: &apiRef},
				Values: map[string]any{"minInstances": 1},
				Env: map[string]ir.EnvValue{
					"IMESSAGE_URL": {Peer: &ir.PeerRef{Network: "DeviceMesh", Peer: "macMini", Port: "imessage"}},
					"ERP_URL":      {Peer: &ir.PeerRef{Network: "PartnerMesh", Peer: "erpBox", Port: "sync"}},
				},
			}},
		}},
	}
	svc := stack.Service{
		Name:     "main-api",
		Kind:     ir.SchemaKindAPI,
		Language: registry.APILanguageGo,
		Config: &stack.Config{
			Type: "MainConfig",
			Fields: []stack.ConfigField{
				{Name: "IMESSAGE_URL", Required: true},
				{Name: "ERP_URL", Required: true},
			},
		},
	}

	env, err := stack.Resolve(reg, stack.Input{
		Stack:       st,
		Services:    []stack.Service{svc},
		Environment: "Production",
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	if len(env.Networks) != 2 {
		t.Fatalf("expected 2 resolved networks, got %d", len(env.Networks))
	}
	// Verify distinct explicit provider nodes and per-network credentials.
	for _, netName := range []string{"device-mesh", "partner-mesh"} {
		prov := env.Resources.Resource("net." + netName + ".provider")
		if prov == nil || prov.Type != TypeProvider {
			t.Fatalf("missing provider resource for %s", netName)
		}
		acl := env.Resources.Resource("net." + netName + ".acl")
		if acl == nil || acl.Provider != prov.ID {
			t.Fatalf("ACL for %s not bound to provider %s: %+v", netName, prov.ID, acl)
		}
		oauth := env.Resources.Resource("net." + netName + ".oauth.main-api")
		if oauth == nil || oauth.Provider != prov.ID || len(oauth.SecretOutputs) != 1 || oauth.SecretOutputs[0] != "key" {
			t.Fatalf("OAuth client for %s = %+v", netName, oauth)
		}
	}

	// Verify ACL grants for DeviceMesh include both egress tcp:8090 and inbound tcp:80/443.
	aclText, _ := env.Resources.Resource("net.device-mesh.acl").Properties["acl"].(string)
	for _, want := range []string{`"tag:ss-main-api"`, `"tag:peer-mac-mini"`, `"tcp:8090"`, `"tcp:443"`} {
		if !strings.Contains(aclText, want) {
			t.Errorf("DeviceMesh ACL missing %s:\n%s", want, aclText)
		}
	}

	// Verify member runtime specs & deterministic localhost forwards.
	d := env.Deployable("main-api")
	if len(d.Networks) != 2 {
		t.Fatalf("main-api attachments = %d, want 2", len(d.Networks))
	}
	att := d.Networks[0]
	if att.Runtime == nil || att.Runtime.Image != "ghcr.io/parable-work/superschematic-net-tailscale@sha256:deadbeef" {
		t.Fatalf("runtime spec = %+v", att.Runtime)
	}
	cfgRaw, _ := att.Runtime.Env["SUPERSCHEMATIC_NET_CONFIG"].(string)
	var cfg netRuntimeConfig
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		t.Fatalf("unmarshal SUPERSCHEMATIC_NET_CONFIG: %v", err)
	}
	if cfg.Hostname != "shop-production-main-api" || cfg.HealthAddr != "127.0.0.1:19000" {
		t.Fatalf("runtime config = %+v", cfg)
	}
	if len(cfg.Forwards) != 1 || cfg.Forwards[0].Listen != "127.0.0.1:18000" || cfg.Forwards[0].Target != "mac-mini:8090" {
		t.Fatalf("forwards = %+v", cfg.Forwards)
	}
	if cfg.Inbound == nil || cfg.Inbound.Backend != "127.0.0.1:8080" {
		t.Fatalf("inbound = %+v", cfg.Inbound)
	}
}

func TestBootstrapAndPeerLifecycleWithFakeClient(t *testing.T) {
	fake := &fakeClient{
		createdTailnet: CreatedTailnet{
			ID:                "T999CNTRL",
			OAuthClientID:     "cid-scoped-1",
			OAuthClientSecret: "tskey-client-scoped-secret",
		},
		devices: []Device{
			{
				ID:        "dev-mac-1",
				Name:      "mac-mini.tail999.ts.net",
				Hostname:  "mac-mini",
				Addresses: []string{"100.64.0.10"},
				OS:        "macos",
				Tags:      []string{"tag:peer-mac-mini"},
				Connected: true,
				LastSeen:  time.Date(2026, 11, 28, 22, 0, 0, 0, time.UTC),
			},
		},
	}
	envMap := map[string]string{
		EnvOrgClientID:     "org-client-id",
		EnvOrgClientSecret: "org-client-secret",
	}
	ext := Extension{
		Client: fake,
		Getenv: func(k string) string { return envMap[k] },
	}

	secrets := &stacktest.FakeSecrets{}
	env := &ir.ResolvedEnvironment{
		Stack:       "Shop",
		Environment: "Production",
		Target:      "gcp",
	}
	net := &ir.ResolvedNetwork{
		Name:     "DeviceMesh",
		Provider: Platform,
		Members:  []string{"main-api"},
		Peers: []*ir.ResolvedPeer{{
			Name:        "macMini",
			Description: "Office Mac Mini",
			OS:          "macos",
			Ports:       []*ir.ResolvedPeerPort{{Alias: "imessage", Port: 8090, Protocol: "http"}},
		}},
	}
	idCred, secretCred := credentialIDs(env.Stack, env.Environment, net.Name)

	// 1. Fresh bootstrap creates isolated tailnet and stores scoped OAuth creds.
	var logBuf bytes.Buffer
	res, err := ext.bootstrapper().BootstrapNetwork(context.Background(), registry.NetworkBootstrapRequest{
		Environment: env,
		Network:     net,
		Secrets:     secrets,
		Log:         &logBuf,
	})
	if err != nil {
		t.Fatalf("BootstrapNetwork: %v", err)
	}
	if fake.createCalls != 1 || len(res.Values) != 1 || res.Values[0].Key != "tailnetId" || res.Values[0].Value != "T999CNTRL" {
		t.Fatalf("unexpected bootstrap result: calls=%d values=%+v", fake.createCalls, res.Values)
	}
	gotID, err := secrets.Get(context.Background(), env, idCred.Secret)
	if err != nil || string(gotID) != "cid-scoped-1" {
		t.Fatalf("stored oauth id = %q, %v", gotID, err)
	}
	gotSec, err := secrets.Get(context.Background(), env, secretCred.Secret)
	if err != nil || string(gotSec) != "tskey-client-scoped-secret" {
		t.Fatalf("stored oauth secret = %q, %v", gotSec, err)
	}

	// 2. Second bootstrap with tailnetId set is idempotent (no second CreateTailnet call).
	net.Values = map[string]any{"tailnetId": "T999CNTRL"}
	_, err = ext.bootstrapper().BootstrapNetwork(context.Background(), registry.NetworkBootstrapRequest{
		Environment: env,
		Network:     net,
		Secrets:     secrets,
	})
	if err != nil || fake.createCalls != 1 {
		t.Fatalf("idempotent bootstrap failed: err=%v calls=%d", err, fake.createCalls)
	}

	// 3. JoinPeer mints single-use pre-authorized key with macOS instructions.
	joinRes, err := ext.peerManager().JoinPeer(context.Background(), registry.PeerJoinRequest{
		Environment: env,
		Network:     net,
		Peer:        net.Peers[0],
		Secrets:     secrets,
		TTL:         30 * time.Minute,
	})
	if err != nil {
		t.Fatalf("JoinPeer: %v", err)
	}
	if joinRes.Tag != "tag:peer-mac-mini" || joinRes.Hostname != "mac-mini" || !strings.Contains(joinRes.InstallCmd, "brew install") || !strings.Contains(joinRes.JoinCmd, "tskey-auth-single-use-123") {
		t.Fatalf("JoinPeer result = %+v", joinRes)
	}
	if len(fake.createdKeys) != 1 || fake.createdKeys[0].Reusable || fake.createdKeys[0].Ephemeral || !fake.createdKeys[0].Preauthorized || fake.createdKeys[0].ExpirySeconds != 1800 {
		t.Fatalf("CreateAuthKey req = %+v", fake.createdKeys)
	}

	// 4. ListStatus reports online macMini peer and offline main-api member.
	statuses, err := ext.peerManager().ListStatus(context.Background(), env, net, secrets)
	if err != nil {
		t.Fatalf("ListStatus: %v", err)
	}
	if len(statuses) != 2 {
		t.Fatalf("expected 2 status rows, got %+v", statuses)
	}
	if statuses[0].Kind != "member" || statuses[0].Online || statuses[1].Kind != "peer" || !statuses[1].Online || statuses[1].Addresses[0] != "100.64.0.10" {
		t.Fatalf("statuses = %+v", statuses)
	}

	// 5. RevokePeer deletes matching tagged device.
	removed, err := ext.peerManager().RevokePeer(context.Background(), env, net, net.Peers[0], secrets, &logBuf)
	if err != nil || removed != 1 || len(fake.deleted) != 1 || fake.deleted[0] != "dev-mac-1" {
		t.Fatalf("RevokePeer: removed=%d deleted=%v err=%v", removed, fake.deleted, err)
	}
}

func TestHTTPClientEndpoints(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/oauth/token":
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "tok-1"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/organizations/-/tailnets":
			if r.Header.Get("Authorization") != "Bearer tok-1" {
				http.Error(w, "unauth", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "T555",
				"displayName": "shop-prod",
				"oauthClient": map[string]string{"id": "cid", "secret": "csec"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/tailnet/T555/keys":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "k1", "key": "tskey-auth-1"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/tailnet/T555/devices":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"devices": []map[string]any{{"id": "d1", "hostname": "mac-mini", "connectedToControl": true, "tags": []string{"tag:peer-mac-mini"}}},
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v2/device/d1":
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := &httpClient{baseURL: srv.URL, http: srv.Client()}
	creds := OAuthCredentials{ClientID: "id", ClientSecret: "sec"}
	ctx := context.Background()

	tn, err := c.CreateTailnet(ctx, creds, "shop-prod")
	if err != nil || tn.ID != "T555" || tn.OAuthClientSecret != "csec" {
		t.Fatalf("CreateTailnet: %+v, %v", tn, err)
	}
	ak, err := c.CreateAuthKey(ctx, creds, "T555", CreateAuthKeyRequest{Tags: []string{"tag:peer-mac-mini"}, Preauthorized: true, ExpirySeconds: 3600})
	if err != nil || ak.Key != "tskey-auth-1" {
		t.Fatalf("CreateAuthKey: %+v, %v", ak, err)
	}
	devs, err := c.ListDevices(ctx, creds, "T555")
	if err != nil || len(devs) != 1 || devs[0].ID != "d1" || !devs[0].Connected {
		t.Fatalf("ListDevices: %+v, %v", devs, err)
	}
	if err := c.DeleteDevice(ctx, creds, "d1"); err != nil {
		t.Fatalf("DeleteDevice: %v", err)
	}
}
