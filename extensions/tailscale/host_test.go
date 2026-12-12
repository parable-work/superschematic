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

	"github.com/parable-work/superschematic/generator"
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
	reg, err := generator.Assemble(registry.DefaultNaming(), Extension{}, sidecarTargetExtension{})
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
		{
			name:    "installDir with a line break refused",
			st:      makeStack(true, "linux", false, map[string]any{"host": "macMini", "os": "linux", "installDir": "/opt/app\nExecStartPre=/bin/evil"}),
			wantSub: "holds a control character",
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
	reg, err := generator.Assemble(registry.DefaultNaming(), Extension{HostTransport: tr})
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
	peerReg, err := generator.Assemble(registry.DefaultNaming(), Extension{Client: client})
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

func TestDefaultSidecarImageDigestPinning(t *testing.T) {
	orig := sidecarImageDigest
	t.Cleanup(func() { sidecarImageDigest = orig })

	sidecarImageDigest = ""
	if got := DefaultSidecarImageRef(); got != DefaultSidecarImage {
		t.Fatalf("unpinned = %q, want %q", got, DefaultSidecarImage)
	}
	validDigest := "sha256:" + strings.Repeat("a", 64)
	sidecarImageDigest = validDigest
	want := DefaultSidecarImage + "@" + validDigest
	if got := DefaultSidecarImageRef(); got != want {
		t.Fatalf("pinned = %q, want %q", got, want)
	}
	sidecarImageDigest = "sha256:not-a-valid-digest"
	if got := DefaultSidecarImageRef(); got != DefaultSidecarImage {
		t.Fatalf("invalid digest fell back to %q, want %q", got, DefaultSidecarImage)
	}
}

func TestHostArtifactAutoBuildGoTypeScriptRust(t *testing.T) {
	// 1. Target mappings and Cargo.toml parser.
	for _, tc := range []struct {
		os, arch, wantBun, wantRust string
	}{
		{"macos", "arm64", "bun-darwin-arm64", "aarch64-apple-darwin"},
		{"macos", "amd64", "bun-darwin-x64", "x86_64-apple-darwin"},
		{"linux", "arm64", "bun-linux-arm64", "aarch64-unknown-linux-gnu"},
		{"linux", "amd64", "bun-linux-x64", "x86_64-unknown-linux-gnu"},
	} {
		bunT, err := BunCompileTarget(tc.os, tc.arch)
		if err != nil || bunT != tc.wantBun {
			t.Fatalf("BunCompileTarget(%s, %s) = %q, %v; want %q", tc.os, tc.arch, bunT, err, tc.wantBun)
		}
		rustT, err := RustTargetTriple(tc.os, tc.arch)
		if err != nil || rustT != tc.wantRust {
			t.Fatalf("RustTargetTriple(%s, %s) = %q, %v; want %q", tc.os, tc.arch, rustT, err, tc.wantRust)
		}
	}
	if _, err := BunCompileTarget("windows", "amd64"); err == nil {
		t.Fatal("expected unsupported Bun target error")
	}
	if _, err := RustTargetTriple("windows", "amd64"); err == nil {
		t.Fatal("expected unsupported Rust target error")
	}

	binName, err := cargoBinaryName("[package]\nname = \"my-pkg\"\nversion = \"0.1.0\"\n")
	if err != nil || binName != "my-pkg" {
		t.Fatalf("cargoBinaryName(package) = %q, %v", binName, err)
	}
	binName, err = cargoBinaryName("[package]\nname = \"my-pkg\"\n[[bin]]\nname = \"imsg-srv\"\npath = \"src/main.rs\"\n")
	if err != nil || binName != "imsg-srv" {
		t.Fatalf("cargoBinaryName(bin) = %q, %v", binName, err)
	}

	type localCall struct {
		dir  string
		env  []string
		name string
		args []string
	}

	runAutoBuildCase := func(t *testing.T, lang, hostOS, arch string, setup func(outRoot, srcDir string), onExec func(c localCall) error) []localCall {
		t.Helper()
		outRoot := t.TempDir()
		srcDir := filepath.Join(outRoot, "server", "App", "imessage-api")
		if err := os.MkdirAll(srcDir, 0o755); err != nil {
			t.Fatal(err)
		}
		setup(outRoot, srcDir)

		var calls []localCall
		tr := &fakeHostTransport{}
		reg, err := generator.Assemble(registry.DefaultNaming(), Extension{
			HostTransport: tr,
			LocalExec: func(_ context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
				c := localCall{dir: dir, env: append([]string(nil), env...), name: name, args: append([]string(nil), args...)}
				calls = append(calls, c)
				if err := onExec(c); err != nil {
					return []byte(err.Error()), err
				}
				return []byte("ok"), nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		spec, _ := reg.Platform(HostServer)
		svcMgr := "launchd"
		installDir := "/usr/local/var/superschematic"
		if hostOS == "linux" {
			svcMgr = "systemd"
			installDir = "/opt/superschematic"
		}
		host := ir.ResolvedHost{
			Network:        "DeviceMesh",
			Host:           "macMini",
			Hostname:       "mac-mini",
			OS:             hostOS,
			Arch:           arch,
			Port:           8090,
			ServiceManager: svcMgr,
			User:           "bridge",
			InstallDir:     installDir,
			UnitName:       "com.superschematic.app.prod.imessage-api",
		}
		dep := ir.ResolvedDeployable{
			Name:     "imessage-api",
			Kind:     ir.DeployableServer,
			Platform: HostServer,
			Artifact: ir.ArtifactHost,
			Language: lang,
			Host:     &host,
		}
		res, err := spec.HostDeployer.DeployHost(context.Background(), registry.HostDeployRequest{
			Run:        registry.Run{Environment: &ir.ResolvedEnvironment{Stack: "App", Environment: "Prod"}},
			Deployable: dep,
			Host:       host,
			Env:        map[string]string{"PORT": "8090"},
			OutputRoot: outRoot,
		})
		if err != nil {
			t.Fatalf("DeployHost (%s %s/%s): %v", lang, hostOS, arch, err)
		}
		if !strings.HasPrefix(res.Release, "sha256:") {
			t.Fatalf("unexpected release: %q", res.Release)
		}
		if len(tr.uploads) != 4 || string(tr.uploads[0].data) != "compiled-"+strings.ToLower(lang) {
			t.Fatalf("expected uploaded binary for %s, got %q (%d uploads)", lang, string(tr.uploads[0].data), len(tr.uploads))
		}
		return calls
	}

	// 2. Go cross-compile for macOS arm64.
	goCalls := runAutoBuildCase(t, registry.APILanguageGo, "macos", "arm64",
		func(_, _ string) {},
		func(c localCall) error {
			for i, a := range c.args {
				if a == "-o" && i+1 < len(c.args) {
					return os.WriteFile(c.args[i+1], []byte("compiled-go"), 0o755)
				}
			}
			return errors.New("missing -o flag")
		},
	)
	if len(goCalls) != 1 || goCalls[0].name != "go" || !strings.Contains(strings.Join(goCalls[0].env, ","), "GOOS=darwin,GOARCH=arm64") {
		t.Fatalf("unexpected go build call: %+v", goCalls)
	}

	// 3. TypeScript `bun install --frozen-lockfile` + `bun build --compile --target=bun-darwin-arm64`.
	tsCalls := runAutoBuildCase(t, registry.APILanguageTypeScript, "macos", "arm64",
		func(outRoot, srcDir string) {
			_ = os.WriteFile(filepath.Join(outRoot, "package.json"), []byte(`{"name":"ws"}`), 0o644)
			_ = os.WriteFile(filepath.Join(outRoot, "bun.lock"), []byte("{}"), 0o644)
			_ = os.WriteFile(filepath.Join(srcDir, "main.ts"), []byte("console.log('hi')"), 0o644)
		},
		func(c localCall) error {
			if c.args[0] == "install" {
				return nil
			}
			for _, a := range c.args {
				if outPath, ok := strings.CutPrefix(a, "--outfile="); ok {
					return os.WriteFile(outPath, []byte("compiled-typescript"), 0o755)
				}
			}
			return errors.New("missing --outfile flag")
		},
	)
	if len(tsCalls) != 2 || tsCalls[0].name != "bun" || tsCalls[0].args[0] != "install" || tsCalls[0].args[1] != "--frozen-lockfile" {
		t.Fatalf("expected bun install --frozen-lockfile first, got: %+v", tsCalls)
	}
	if tsCalls[1].name != "bun" || !strings.Contains(strings.Join(tsCalls[1].args, " "), "build --compile --target=bun-darwin-arm64") {
		t.Fatalf("unexpected bun compile call: %+v", tsCalls[1])
	}

	// 4. Rust `cargo build --release --target aarch64-unknown-linux-gnu --locked`.
	rustCalls := runAutoBuildCase(t, registry.APILanguageRust, "linux", "arm64",
		func(outRoot, srcDir string) {
			_ = os.WriteFile(filepath.Join(outRoot, "Cargo.toml"), []byte("[workspace]\nmembers = [\"server/App/imessage-api\"]\n"), 0o644)
			_ = os.WriteFile(filepath.Join(outRoot, "Cargo.lock"), []byte("# lock\n"), 0o644)
			_ = os.WriteFile(filepath.Join(srcDir, "Cargo.toml"), []byte("[package]\nname = \"imsg-crate\"\n[[bin]]\nname = \"imsg-srv\"\n"), 0o644)
		},
		func(c localCall) error {
			for i, a := range c.args {
				if a == "--target-dir" && i+1 < len(c.args) {
					bin := filepath.Join(c.args[i+1], "aarch64-unknown-linux-gnu", "release", "imsg-srv")
					if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
						return err
					}
					return os.WriteFile(bin, []byte("compiled-rust"), 0o755)
				}
			}
			return errors.New("missing --target-dir")
		},
	)
	if len(rustCalls) != 1 || rustCalls[0].name != "cargo" {
		t.Fatalf("unexpected cargo calls: %+v", rustCalls)
	}
	joinedRust := strings.Join(rustCalls[0].args, " ")
	for _, want := range []string{"build --release", "--target aarch64-unknown-linux-gnu", "--locked"} {
		if !strings.Contains(joinedRust, want) {
			t.Fatalf("cargo args missing %q: %s", want, joinedRust)
		}
	}
}

type wifTargetExtension struct{}

func (wifTargetExtension) Name() string { return "test-wif-target" }

func (wifTargetExtension) Register(r *registry.Registry) error {
	if err := r.RegisterPlatform(registry.PlatformSpec{
		Name:         "wif.run",
		Extension:    "test-wif-target",
		Provider:     "gcp",
		Kind:         ir.DeployableServer,
		Languages:    []string{registry.APILanguageGo},
		Settings:     json.RawMessage(`{"type":"object","properties":{"minInstances":{"type":"integer","minimum":0}},"additionalProperties":false}`),
		NetworkModes: []registry.NetworkMode{registry.NetworkModeSidecar},
		WorkloadIdentity: func(ctx registry.PlatformContext) *registry.OIDCIdentity {
			return &registry.OIDCIdentity{
				Provider: "gcp",
				Issuer:   "https://accounts.google.com",
				Subject:  ir.Output{Resource: ctx.Deployable.Name + ".account", Name: "uniqueId"},
			}
		},
		NameOf:    func(ctx registry.PlatformContext) any { return ctx.Deployable.Name },
		AddressOf: func(ctx registry.PlatformContext) any { return "https://" + ctx.Deployable.Name + ".run.app" },
		Lower: func(ctx registry.PlatformContext) (registry.Lowered, error) {
			return registry.Lowered{
				Resources: []*ir.Resource{
					{
						ID:         ctx.Deployable.Name + ".account",
						Type:       "wif:iam:Account",
						Phase:      ir.PhaseInfrastructure,
						Properties: map[string]any{"name": ctx.Deployable.ResourceName},
					},
					{
						ID:         ctx.Deployable.Name + ".service",
						Type:       "wif:run:Service",
						Properties: map[string]any{"name": ctx.Deployable.ResourceName},
					},
				},
			}, nil
		},
	}); err != nil {
		return err
	}
	return r.RegisterTarget(registry.TargetSpec{
		Name:      "wifcloud",
		Extension: "test-wif-target",
		Platforms: map[ir.DeployableKind]string{ir.DeployableServer: "wif.run"},
		ResourceTypes: map[string]json.RawMessage{
			"wif:iam:Account": json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}},"additionalProperties":false}`),
			"wif:run:Service": json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}},"additionalProperties":false}`),
		},
	})
}

func TestGCPWIFFederatedIdentityLowering(t *testing.T) {
	reg, err := generator.Assemble(registry.DefaultNaming(), Extension{}, wifTargetExtension{}, sidecarTargetExtension{})
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	apiRef := ir.ServiceRef{Name: "main-api", Kind: ir.SchemaKindAPI}
	services := []stack.Service{{
		Name:     "main-api",
		Kind:     ir.SchemaKindAPI,
		Language: registry.APILanguageGo,
	}}

	makeStack := func(target, authMode string) *ir.Stack {
		vals := map[string]any{"tailnetId": "T777CNTRL"}
		if authMode != "" {
			vals["authMode"] = authMode
		}
		return &ir.Stack{
			Name:   "App",
			Deploy: []ir.ServiceRef{apiRef},
			Networks: []*ir.Network{{
				Name:    "DeviceMesh",
				Members: []ir.DeployableRef{{Service: &apiRef}},
				Peers: map[string]*ir.NetworkPeer{
					"macMini": {OS: "macos", Ports: map[string]*ir.NetworkPort{"imsg": {Port: 8090, Protocol: ir.NetworkProtocolHTTP}}},
				},
			}},
			Environments: []*ir.Environment{{
				Name:   "Prod",
				Target: target,
				Networks: []*ir.NetworkPlacement{{
					Of:       "DeviceMesh",
					Provider: Platform,
					Values:   vals,
				}},
			}},
		}
	}

	// 1. Default (auto) on WIF-capable GCP platform lowers to FederatedIdentity with zero static secrets.
	env, err := stack.Resolve(reg, stack.Input{Stack: makeStack("wifcloud", ""), Services: services, Environment: "Prod"})
	if err != nil {
		t.Fatalf("resolve WIF auto: %v", err)
	}
	var wifRes *ir.Resource
	for _, res := range env.Resources.Resources {
		if res.Type == TypeOAuthClient {
			t.Fatalf("WIF mode must not emit OauthClient, found %s", res.ID)
		}
		if res.Type == TypeFederatedIdentity {
			wifRes = res
		}
	}
	if wifRes == nil {
		t.Fatal("expected tailscale:index/federatedIdentity:FederatedIdentity resource")
	}
	if wifRes.Properties["issuer"] != "https://accounts.google.com" || wifRes.Properties["audience"] != "https://api.tailscale.com" {
		t.Fatalf("unexpected FederatedIdentity properties: %+v", wifRes.Properties)
	}
	subj, ok := wifRes.Properties["subject"].(ir.Output)
	if !ok || subj.Resource != "main-api.account" || subj.Name != "uniqueId" {
		t.Fatalf("unexpected FederatedIdentity subject: %#v", wifRes.Properties["subject"])
	}
	rt := env.Deployable("main-api").Networks[0].Runtime
	if len(rt.Secrets) != 0 {
		t.Fatalf("expected zero static secrets in WIF mode, got: %+v", rt.Secrets)
	}
	cfgJSON, _ := rt.Env["SUPERSCHEMATIC_NET_CONFIG"].(string)
	if !strings.Contains(cfgJSON, `"authMode":"gcp-wif"`) || !strings.Contains(cfgJSON, `"tailnet":"T777CNTRL"`) {
		t.Fatalf("unexpected WIF runtime config: %s", cfgJSON)
	}
	cidOut, ok := rt.Env["SUPERSCHEMATIC_TS_WIF_CLIENT_ID"].(ir.Output)
	if !ok || cidOut.Resource != wifRes.ID || cidOut.Name != "id" {
		t.Fatalf("unexpected SUPERSCHEMATIC_TS_WIF_CLIENT_ID: %#v", rt.Env["SUPERSCHEMATIC_TS_WIF_CLIENT_ID"])
	}

	// 2. Explicit authMode: "oauth" falls back to OauthClient + secret even on WIF-capable platform.
	oauthEnv, err := stack.Resolve(reg, stack.Input{Stack: makeStack("wifcloud", "oauth"), Services: services, Environment: "Prod"})
	if err != nil {
		t.Fatalf("resolve explicit oauth: %v", err)
	}
	var sawOAuth bool
	for _, res := range oauthEnv.Resources.Resources {
		if res.Type == TypeFederatedIdentity {
			t.Fatalf("explicit oauth mode must not emit FederatedIdentity")
		}
		if res.Type == TypeOAuthClient {
			sawOAuth = true
		}
	}
	if !sawOAuth || len(oauthEnv.Deployable("main-api").Networks[0].Runtime.Secrets) != 1 {
		t.Fatalf("expected OauthClient and 1 secret ref in explicit oauth mode")
	}

	// 3. Explicit authMode: "wif" on a platform without WorkloadIdentity fails cleanly.
	_, err = stack.Resolve(reg, stack.Input{Stack: makeStack("testcloud", "wif"), Services: services, Environment: "Prod"})
	if err == nil || !strings.Contains(err.Error(), "no GCP workload OIDC identity") {
		t.Fatalf("expected WIF refusal on non-WIF platform, got: %v", err)
	}
}

// TestSystemdUnitEscapesItsSettings: a % in a setting systemd expands
// specifiers in is doubled, and an ExecStart path with a space, a quote, a
// $ or a % is one double-quoted, escaped word (#1223).
func TestSystemdUnitEscapesItsSettings(t *testing.T) {
	host := ir.ResolvedHost{OS: "linux", ServiceManager: "systemd", InstallDir: "/opt/100% app", UnitName: "superschematic-app-prod-api.service"}
	unit := RenderSystemdUnit(host, "api", `/opt/100% app/bin/run "$HOME"\x`)
	for _, want := range []string{
		"WorkingDirectory=/opt/100%% app\n",
		`ExecStart="/opt/100%% app/bin/run \"$$HOME\"\\x"` + "\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("the unit lacks %q:\n%s", want, unit)
		}
	}
	if got := systemdExecArg("/opt/superschematic/bin/api-run"); got != "/opt/superschematic/bin/api-run" {
		t.Errorf("a plain ExecStart path is written %s", got)
	}
}
