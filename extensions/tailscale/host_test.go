package tailscale

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"
)

type fakeHostTransport struct {
	uploads []recordedUpload
	runs    []recordedRun
	onRun   func(target HostTarget, script string) (string, string, error)
}

type recordedUpload struct {
	target HostTarget
	path   string
	data   []byte
	mode   fs.FileMode
}

type recordedRun struct {
	target HostTarget
	script string
}

func (f *fakeHostTransport) Upload(_ context.Context, target HostTarget, remotePath string, data []byte, mode fs.FileMode) error {
	f.uploads = append(f.uploads, recordedUpload{
		target: target,
		path:   remotePath,
		data:   append([]byte(nil), data...),
		mode:   mode,
	})
	return nil
}

func (f *fakeHostTransport) Run(_ context.Context, target HostTarget, script string) (string, string, error) {
	f.runs = append(f.runs, recordedRun{target: target, script: script})
	if f.onRun != nil {
		return f.onRun(target, script)
	}
	return "", "", nil
}

func TestTailscaleHostPlatformResolutionACLAndValidation(t *testing.T) {
	reg, err := registry.Assemble(registry.DefaultNaming(), Extension{}, sidecarTargetExtension{})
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

	makeStack := func(peerSSH bool, peerOS string, exposeHost bool, hostSettings map[string]any) *ir.Stack {
		expose := []ir.DeployableRef{{Service: &mainRef}}
		if exposeHost {
			expose = append(expose, ir.DeployableRef{Service: &imsgRef})
		}
		return &ir.Stack{
			Name:   "App",
			Deploy: []ir.ServiceRef{mainRef, imsgRef, eventsRef},
			Expose: expose,
			Networks: []*ir.Network{{
				Name: "DeviceMesh",
				Members: []ir.DeployableRef{
					{Service: &mainRef},
					{Service: &imsgRef},
					{Service: &eventsRef},
				},
				Peers: map[string]*ir.NetworkPeer{
					"macMini": {
						Description: "Office Mac Mini",
						OS:          peerOS,
						SSH:         peerSSH,
					},
				},
			}},
			Environments: []*ir.Environment{{
				Name:   "Prod",
				Target: "testcloud",
				Networks: []*ir.NetworkPlacement{{
					Of:       "DeviceMesh",
					Provider: Platform,
					Values:   map[string]any{"tailnetId": "T123CNTRL"},
				}},
				Settings: []*ir.DeployableSettings{
					{
						Of:     ir.DeployableRef{Service: &eventsRef},
						Values: map[string]any{"minInstances": float64(1)},
					},
					{
						Of:       ir.DeployableRef{Service: &imsgRef},
						Platform: HostServer,
						Values:   hostSettings,
					},
				},
			}},
		}
	}

	// 1. Valid bidirectional private EdgeHTTP between cloud server and Mac Mini managed host.
	st := makeStack(true, "macos", false, map[string]any{
		"host": "macMini",
		"os":   "macos",
		"port": float64(8090),
		"user": "bridge",
	})
	env, err := stack.Resolve(reg, stack.Input{Stack: st, Services: services, Environment: "Prod"})
	if err != nil {
		t.Fatalf("resolve Prod: %v", err)
	}

	imsgDep := env.Deployable("imessage-api")
	if imsgDep == nil || !imsgDep.HasHost() || imsgDep.HasImage() || imsgDep.InBinary() {
		t.Fatalf("unexpected imessage-api deployable artifact state: %+v", imsgDep)
	}
	if imsgDep.Host == nil {
		t.Fatal("expected imessage-api.Host to be populated")
	}
	if imsgDep.Host.Hostname != "mac-mini" || imsgDep.Host.Arch != "arm64" || imsgDep.Host.ServiceManager != "launchd" || imsgDep.Host.Port != 8090 || imsgDep.Host.User != "bridge" {
		t.Fatalf("unexpected ResolvedHost: %+v", imsgDep.Host)
	}
	if imsgDep.Host.UnitName != "com.superschematic.app.prod.imessage-api" {
		t.Fatalf("unexpected UnitName: %q", imsgDep.Host.UnitName)
	}

	// Verify both EdgeHTTP edges route privately via network.http over DeviceMesh.
	if len(env.Edges) != 2 {
		t.Fatalf("expected 2 private edges, got %d: %+v", len(env.Edges), env.Edges)
	}
	for _, edge := range env.Edges {
		if edge.Connector != stack.GenericNetworkHTTPConnector || edge.Network != "DeviceMesh" {
			t.Fatalf("edge %s = connector %q network %q, want %q / DeviceMesh", edge.ID, edge.Connector, edge.Network, stack.GenericNetworkHTTPConnector)
		}
	}

	// Verify zero OAuth client minted for host-mode member, while main-api gets one.
	var aclJSON string
	for _, res := range env.Resources.Resources {
		if res.ID == "net.device-mesh.oauth.imessage-api" {
			t.Fatal("host-mode deployable must not mint a per-member Tailscale OAuth client")
		}
		if res.Type == TypeACL {
			aclJSON, _ = res.Properties["acl"].(string)
		}
	}
	if aclJSON == "" {
		t.Fatal("missing ACL resource")
	}

	var parsedACL struct {
		TagOwners map[string][]string `json:"tagOwners"`
		Grants    []struct {
			Src []string `json:"src"`
			Dst []string `json:"dst"`
			IP  []string `json:"ip"`
		} `json:"grants"`
		SSH []struct {
			Action string   `json:"action"`
			Src    []string `json:"src"`
			Dst    []string `json:"dst"`
			Users  []string `json:"users"`
		} `json:"ssh"`
	}
	if err := json.Unmarshal([]byte(aclJSON), &parsedACL); err != nil {
		t.Fatalf("parse ACL JSON: %v\n%s", err, aclJSON)
	}
	if _, hasHostMemberTag := parsedACL.TagOwners["tag:ss-imessage-api"]; hasHostMemberTag {
		t.Fatalf("host-mode member should inherit peer tag rather than minting tag:ss-imessage-api:\n%s", aclJSON)
	}
	if _, ok := parsedACL.TagOwners["tag:peer-mac-mini"]; !ok {
		t.Fatalf("missing tag:peer-mac-mini in tagOwners:\n%s", aclJSON)
	}
	if len(parsedACL.SSH) != 1 || parsedACL.SSH[0].Action != "accept" || parsedACL.SSH[0].Dst[0] != "tag:peer-mac-mini" {
		t.Fatalf("unexpected SSH rules in ACL:\n%s", aclJSON)
	}
	if !strings.Contains(strings.Join(parsedACL.SSH[0].Users, ","), "bridge") {
		t.Fatalf("expected SSH rule to include custom user 'bridge': %+v", parsedACL.SSH[0].Users)
	}

	var sawMainToMac, sawMacToEvents bool
	for _, g := range parsedACL.Grants {
		if len(g.Src) == 1 && len(g.Dst) == 1 {
			if g.Src[0] == "tag:ss-main-api" && g.Dst[0] == "tag:peer-mac-mini" && strings.Contains(strings.Join(g.IP, ","), "tcp:8090") {
				sawMainToMac = true
			}
			if g.Src[0] == "tag:peer-mac-mini" && g.Dst[0] == "tag:ss-events-api" && strings.Contains(strings.Join(g.IP, ","), "tcp:80") {
				sawMacToEvents = true
			}
		}
	}
	if !sawMainToMac || !sawMacToEvents {
		t.Fatalf("expected grants in both directions (main->mac:8090=%v, mac->events:80=%v):\n%s", sawMainToMac, sawMacToEvents, aclJSON)
	}

	// Verify main-api's tsnet companion config includes forward to mac-mini:8090,
	// and events-api's tsnet companion enables inbound listener.
	mainDep := env.Deployable("main-api")
	if len(mainDep.Networks) != 1 || mainDep.Networks[0].Runtime == nil {
		t.Fatalf("expected main-api tsnet runtime, got %+v", mainDep.Networks)
	}
	mainCfg, _ := mainDep.Networks[0].Runtime.Env["SUPERSCHEMATIC_NET_CONFIG"].(string)
	if !strings.Contains(mainCfg, `"target":"mac-mini:8090"`) {
		t.Fatalf("expected main-api tsnet config with mac-mini:8090 forward, got: %s", mainCfg)
	}
	eventsDep := env.Deployable("events-api")
	if len(eventsDep.Networks) != 1 || eventsDep.Networks[0].Runtime == nil {
		t.Fatalf("expected events-api tsnet runtime, got %+v", eventsDep.Networks)
	}
	eventsCfg, _ := eventsDep.Networks[0].Runtime.Env["SUPERSCHEMATIC_NET_CONFIG"].(string)
	if !strings.Contains(eventsCfg, `"inbound":{`) {
		t.Fatalf("expected events-api tsnet config with inbound listener, got: %s", eventsCfg)
	}

	// 2. Refusal cases:
	cases := []struct {
		name    string
		st      *ir.Stack
		wantSub string
	}{
		{
			name:    "exposed host refused",
			st:      makeStack(true, "macos", true, map[string]any{"host": "macMini", "os": "macos"}),
			wantSub: "cannot be exposed publicly",
		},
		{
			name:    "peer without ssh refused",
			st:      makeStack(false, "macos", false, map[string]any{"host": "macMini", "os": "macos"}),
			wantSub: "ssh: true",
		},
		{
			name:    "macos with systemd refused",
			st:      makeStack(true, "macos", false, map[string]any{"host": "macMini", "os": "macos", "serviceManager": "systemd"}),
			wantSub: `requires serviceManager "launchd"`,
		},
		{
			name:    "unknown host peer refused",
			st:      makeStack(true, "macos", false, map[string]any{"host": "missingBox", "os": "macos"}),
			wantSub: "not a declared peer",
		},
		{
			name:    "mismatched peer os refused",
			st:      makeStack(true, "linux", false, map[string]any{"host": "macMini", "os": "macos"}),
			wantSub: "declared peer os",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := stack.Resolve(reg, stack.Input{Stack: tc.st, Services: services, Environment: "Prod"})
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("Resolve = %v, want error containing %q", err, tc.wantSub)
			}
		})
	}
}

func TestHostUnitRenderingAndShellEnvRoundTrip(t *testing.T) {
	pemKey := "-----BEGIN PRIVATE KEY-----\nMC4CAQAwBQYDK2VwBCIEIO'test$key\n-----END PRIVATE KEY-----\n"
	envMap := map[string]string{
		"PORT":            "8090",
		"SERVICE_KEY":     pemKey,
		"JSON_CONFIG":     `{"url":"http://127.0.0.1:18000","note":"a 'quoted' $val"}`,
		"NORMAL_VARIABLE": "hello world",
	}
	renderedEnv := RenderEnvFile(envMap)
	wrapper := RenderWrapperScript("/tmp/test.env", "/tmp/bin/app")
	if !strings.Contains(wrapper, "exec '/tmp/bin/app' \"$@\"") {
		t.Fatalf("unexpected wrapper script:\n%s", wrapper)
	}

	// Execute rendered env file under real /bin/sh to verify multi-line PEM and
	// special characters round-trip byte-for-byte with zero shell expansion.
	dir := t.TempDir()
	envPath := filepath.Join(dir, "app.env")
	if err := os.WriteFile(envPath, []byte(renderedEnv), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", `. "$1"; printf '%s' "$SERVICE_KEY"`, "--", envPath)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("sh source env file failed: %v", err)
	}
	if string(out) != pemKey {
		t.Fatalf("PEM round-trip mismatch:\ngot:  %q\nwant: %q", string(out), pemKey)
	}

	// Verify macOS launchd plist is valid XML and contains no secrets.
	macHost := ir.ResolvedHost{
		Network:        "DeviceMesh",
		Host:           "macMini",
		Hostname:       "mac-mini",
		OS:             "macos",
		Arch:           "arm64",
		Port:           8090,
		ServiceManager: "launchd",
		User:           "superschematic",
		InstallDir:     "/usr/local/var/superschematic",
		UnitName:       "com.superschematic.app.prod.imessage-api",
	}
	plist := RenderLaunchdPlist(macHost, "/usr/local/var/superschematic/bin/imessage-api-run", "/tmp/out.log", "/tmp/err.log")
	var doc any
	if err := xml.Unmarshal([]byte(plist), &doc); err != nil {
		t.Fatalf("launchd plist is not valid XML: %v\n%s", err, plist)
	}
	if strings.Contains(plist, "PRIVATE KEY") {
		t.Fatalf("plist must never contain secrets:\n%s", plist)
	}

	// Verify Linux systemd unit renders cleanly for non-root and root users.
	linuxHost := macHost
	linuxHost.OS = "linux"
	linuxHost.ServiceManager = "systemd"
	linuxHost.InstallDir = "/opt/superschematic"
	linuxHost.UnitName = "superschematic-app-prod-imessage-api.service"
	unit := RenderSystemdUnit(linuxHost, "imessage-api", "/opt/superschematic/bin/imessage-api-run")
	if !strings.Contains(unit, "ExecStart=/opt/superschematic/bin/imessage-api-run") || !strings.Contains(unit, "WantedBy=default.target") {
		t.Fatalf("unexpected non-root systemd unit:\n%s", unit)
	}
	linuxHost.User = "root"
	rootUnit := RenderSystemdUnit(linuxHost, "imessage-api", "/opt/superschematic/bin/imessage-api-run")
	if !strings.Contains(rootUnit, "User=root") || !strings.Contains(rootUnit, "WantedBy=multi-user.target") {
		t.Fatalf("unexpected root systemd unit:\n%s", rootUnit)
	}
}

func TestHostDeployerLifecycleAndAutomaticRollback(t *testing.T) {
	tr := &fakeHostTransport{}
	reg, err := registry.Assemble(registry.DefaultNaming(), Extension{HostTransport: tr})
	if err != nil {
		t.Fatal(err)
	}
	spec, ok := reg.Platform(HostServer)
	if !ok || spec.HostDeployer == nil {
		t.Fatal("tailscale.host platform or HostDeployer missing")
	}

	binPath := filepath.Join(t.TempDir(), "imessage-api")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	host := ir.ResolvedHost{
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
	}
	dep := ir.ResolvedDeployable{
		Name:     "imessage-api",
		Kind:     ir.DeployableServer,
		Platform: HostServer,
		Artifact: ir.ArtifactHost,
		Language: registry.APILanguageGo,
		Host:     &host,
	}
	run := registry.Run{Environment: &ir.ResolvedEnvironment{Stack: "App", Environment: "Prod"}}

	// 1. Successful macOS launchd rollout.
	var logBuf bytes.Buffer
	tr.onRun = func(_ HostTarget, script string) (string, string, error) {
		if strings.Contains(script, "readlink") {
			return "/usr/local/var/superschematic/releases/prevrelease12345/imessage-api\n", "", nil
		}
		return "ok\n", "", nil
	}
	res, err := spec.HostDeployer.DeployHost(context.Background(), registry.HostDeployRequest{
		Run:          run,
		Deployable:   dep,
		Host:         host,
		Env:          map[string]string{"PORT": "8090", "TOP_SECRET": "shh-value"},
		ArtifactPath: binPath,
		Log:          &logBuf,
	})
	if err != nil {
		t.Fatalf("DeployHost failed: %v", err)
	}
	if !strings.HasPrefix(res.Release, "sha256:") {
		t.Fatalf("unexpected release digest: %q", res.Release)
	}
	if strings.Contains(logBuf.String(), "shh-value") {
		t.Fatalf("secret leaked into deploy log: %s", logBuf.String())
	}

	// Verify file modes: binary 0755, env 0600, wrapper 0700, plist 0644.
	if len(tr.uploads) != 4 {
		t.Fatalf("expected 4 uploads, got %d", len(tr.uploads))
	}
	if tr.uploads[0].mode != 0o755 || tr.uploads[1].mode != 0o600 || tr.uploads[2].mode != 0o700 || tr.uploads[3].mode != 0o644 {
		t.Fatalf("unexpected upload modes: %v, %v, %v, %v", tr.uploads[0].mode, tr.uploads[1].mode, tr.uploads[2].mode, tr.uploads[3].mode)
	}
	if !strings.Contains(string(tr.uploads[1].data), "TOP_SECRET='shh-value'") {
		t.Fatalf("env file missing secret: %s", string(tr.uploads[1].data))
	}
	if strings.Contains(string(tr.uploads[3].data), "shh-value") {
		t.Fatalf("plist must not contain secrets: %s", string(tr.uploads[3].data))
	}

	// 2. Failed /healthz triggers automatic rollback to previous symlink.
	tr.uploads = nil
	tr.runs = nil
	rolledBack := false
	tr.onRun = func(_ HostTarget, script string) (string, string, error) {
		switch {
		case strings.Contains(script, "readlink"):
			return "/usr/local/var/superschematic/releases/oldgood123456789/imessage-api\n", "", nil
		case strings.Contains(script, "/healthz"):
			return "", "connection refused", errors.New("exit status 1")
		case strings.Contains(script, "oldgood123456789"):
			rolledBack = true
			return "", "", nil
		default:
			return "", "", nil
		}
	}
	_, err = spec.HostDeployer.DeployHost(context.Background(), registry.HostDeployRequest{
		Run:          run,
		Deployable:   dep,
		Host:         host,
		Env:          map[string]string{"PORT": "8090"},
		ArtifactPath: binPath,
	})
	if err == nil || !strings.Contains(err.Error(), "rolled back") || !rolledBack {
		t.Fatalf("expected automatic rollback on healthz failure (rolledBack=%v), got err=%v", rolledBack, err)
	}

	// 3. HostStatus, HostLogs, RestartHost, UninstallHost.
	tr.runs = nil
	tr.onRun = func(_ HostTarget, script string) (string, string, error) {
		switch {
		case strings.Contains(script, "launchctl print"):
			return "REL=/usr/local/var/superschematic/releases/abcdef1234567890/imessage-api\nstate = running\n", "", nil
		case strings.Contains(script, "/healthz"):
			return "ok\n", "", nil
		case strings.Contains(script, "tail -n 50"):
			return "2026-11-28 ready\n", "", nil
		default:
			return "", "", nil
		}
	}
	st, err := spec.HostDeployer.HostStatus(context.Background(), run, dep)
	if err != nil {
		t.Fatalf("HostStatus: %v", err)
	}
	if !st.Active || !st.Healthy || st.Release != "abcdef1234567890" {
		t.Fatalf("unexpected HostStatus: %+v", st)
	}
	logs, err := spec.HostDeployer.HostLogs(context.Background(), run, dep, 50)
	if err != nil || !strings.Contains(logs, "ready") {
		t.Fatalf("HostLogs = %q, %v", logs, err)
	}
	if err := spec.HostDeployer.RestartHost(context.Background(), run, dep); err != nil {
		t.Fatalf("RestartHost: %v", err)
	}
	if err := spec.HostDeployer.UninstallHost(context.Background(), run, dep); err != nil {
		t.Fatalf("UninstallHost: %v", err)
	}

	// 4. TailscaleSSHTransport command shape test (no live tailscale CLI invoked).
	var gotName string
	var gotArgs []string
	var gotStdin []byte
	sshTr := &TailscaleSSHTransport{
		TailscaleBin: "tailscale",
		Exec: func(_ context.Context, name string, args []string, stdin []byte) (string, string, error) {
			gotName = name
			gotArgs = append([]string(nil), args...)
			gotStdin = append([]byte(nil), stdin...)
			return "ok", "", nil
		},
	}
	if err := sshTr.Upload(context.Background(), HostTarget{Hostname: "mac-mini", User: "bridge"}, "/tmp/a.env", []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatalf("SSH Upload: %v", err)
	}
	if gotName != "tailscale" || len(gotArgs) < 5 || gotArgs[0] != "ssh" || gotArgs[1] != "bridge@mac-mini" {
		t.Fatalf("unexpected tailscale ssh argv: %s %v", gotName, gotArgs)
	}
	if !strings.Contains(gotArgs[5], "umask 077") || !strings.Contains(gotArgs[5], "chmod 0600") {
		t.Fatalf("upload command missing umask 077 / chmod 0600: %s", gotArgs[5])
	}
	if string(gotStdin) != "SECRET=1\n" {
		t.Fatalf("unexpected upload stdin: %q", string(gotStdin))
	}

	// 5. JoinPeer appends --ssh when peer.SSH is true.
	client := &fakeClient{}
	peerReg, err := registry.Assemble(registry.DefaultNaming(), Extension{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	netSpec, _ := peerReg.NetworkPlatform(Platform)
	secrets := &stacktest.FakeSecrets{}
	env := &ir.ResolvedEnvironment{Stack: "App", Environment: "Prod", Target: "testcloud"}
	_ = secrets.Set(context.Background(), env, "app-prod-device-mesh-tailscale-oauth-id", []byte("cid"))
	_ = secrets.Set(context.Background(), env, "app-prod-device-mesh-tailscale-oauth-secret", []byte("csec"))
	joinRes, err := netSpec.Peers.JoinPeer(context.Background(), registry.PeerJoinRequest{
		Environment: env,
		Network:     &ir.ResolvedNetwork{Name: "DeviceMesh", Provider: Platform, Values: map[string]any{"tailnetId": "T123"}},
		Peer:        &ir.ResolvedPeer{Name: "macMini", OS: "macos", SSH: true},
		Secrets:     secrets,
	})
	if err != nil {
		t.Fatalf("JoinPeer: %v", err)
	}
	if !strings.Contains(joinRes.JoinCmd, "--ssh") {
		t.Fatalf("expected --ssh flag in join command for ssh-enabled peer, got: %s", joinRes.JoinCmd)
	}
}
