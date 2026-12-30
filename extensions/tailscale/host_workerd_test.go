package tailscale

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/generator"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
)

func TestTailscaleHostWorkerdWrapperAndClusterACL(t *testing.T) {
	// 1. Single-node workerd wrapper on Linux systemd.
	singleHost := ir.ResolvedHost{
		Network:        "mesh",
		Host:           "box-a",
		Hostname:       "box-a",
		OS:             "linux",
		Arch:           "amd64",
		Port:           8090,
		ServiceManager: "systemd",
		User:           "superschematic",
		InstallDir:     "/opt/superschematic",
		UnitName:       "superschematic-demo-prod-api.service",
		Runtime:        HostRuntimeWorkerd,
		Workerd: &ir.ResolvedHostWorkerd{
			Experimental: true,
			DataDir:      "/opt/superschematic/data/api",
			WorkerdBin:   "/usr/local/bin/workerd",
		},
	}
	singleScript := RenderWorkerdWrapperScript("/opt/superschematic/env/api.env", "/opt/superschematic/bin/api", singleHost)
	for _, want := range []string{
		". '/opt/superschematic/env/api.env'",
		"mkdir -p '/opt/superschematic/data/api/do'",
		"if [ -f '/opt/superschematic/bin/api/workerd.capnp' ]; then\n  exec '/usr/local/bin/workerd' serve --experimental --socket-addr 'http=0.0.0.0:8090' '/opt/superschematic/bin/api/workerd.capnp' \"$@\"\nfi\n",
		"exec '/usr/local/bin/workerd' serve --experimental --socket-addr 'http=0.0.0.0:8090' --data-dir '/opt/superschematic/data/api' '/opt/superschematic/bin/api/wrangler.jsonc'",
	} {
		if !strings.Contains(singleScript, want) {
			t.Errorf("single workerd wrapper missing %q:\n%s", want, singleScript)
		}
	}

	// 2. Multi-host Tailscale mesh cluster wrapper resolves private Tailscale IPv4.
	clusterHost := singleHost
	clusterHost.TailscaleServe = true
	clusterHost.Workerd = &ir.ResolvedHostWorkerd{
		Experimental:  true,
		DataDir:       "/opt/superschematic/data/api",
		WorkerdBin:    "workerd",
		ClusterBucket: "s3://acme-mesh/workerd",
		ClusterPort:   7000,
	}
	clusterScript := RenderWorkerdWrapperScript("/opt/superschematic/env/api.env", "/opt/superschematic/bin/api", clusterHost)
	for _, want := range []string{
		"export WORKERD_CLUSTER_BUCKET='s3://acme-mesh/workerd'",
		`TS_IP="$(tailscale ip -4 | head -n1)"`,
		`--socket-addr 'http=127.0.0.1:8090'`,
		`--cluster-addr "${TS_IP}:7000"`,
		`--cluster-advertise "${TS_IP}:7000"`,
	} {
		if !strings.Contains(clusterScript, want) {
			t.Errorf("cluster workerd wrapper missing %q:\n%s", want, clusterScript)
		}
	}

	// 3. BuildACL emits bidirectional port 7000 grants strictly between peers sharing a clusterBucket.
	aclJSON, err := BuildACL(registry.NetworkContext{
		Network: ir.ResolvedNetwork{
			Name:    "mesh",
			Members: []string{"api-a", "api-b", "unrelated"},
			Peers: []*ir.ResolvedPeer{
				{Name: "box-a"},
				{Name: "box-b"},
				{Name: "box-c"},
			},
		},
		Members: []ir.ResolvedDeployable{
			{
				Name: "api-a",
				Networks: []*ir.ResolvedNetworkAttachment{{
					Network: "mesh", Mode: ir.NetworkModeHost, Host: "box-a",
				}},
				Host: &ir.ResolvedHost{
					Runtime: HostRuntimeWorkerd,
					Workerd: &ir.ResolvedHostWorkerd{ClusterBucket: "s3://acme-mesh/workerd", ClusterPort: 7000},
				},
			},
			{
				Name: "api-b",
				Networks: []*ir.ResolvedNetworkAttachment{{
					Network: "mesh", Mode: ir.NetworkModeHost, Host: "box-b",
				}},
				Host: &ir.ResolvedHost{
					Runtime: HostRuntimeWorkerd,
					Workerd: &ir.ResolvedHostWorkerd{ClusterBucket: "s3://acme-mesh/workerd", ClusterPort: 7000},
				},
			},
			{
				Name: "unrelated",
				Networks: []*ir.ResolvedNetworkAttachment{{
					Network: "mesh", Mode: ir.NetworkModeHost, Host: "box-c",
				}},
				Host: &ir.ResolvedHost{Runtime: HostRuntimeBun},
			},
		},
	})
	if err != nil {
		t.Fatalf("BuildACL: %v", err)
	}
	var doc aclDocument
	if err := json.Unmarshal([]byte(aclJSON), &doc); err != nil {
		t.Fatalf("unmarshal ACL: %v", err)
	}
	hasGrant := func(src, dst, ip string) bool {
		for _, g := range doc.Grants {
			if len(g.Src) == 1 && g.Src[0] == src && len(g.Dst) == 1 && g.Dst[0] == dst {
				for _, p := range g.IP {
					if p == ip {
						return true
					}
				}
			}
		}
		return false
	}
	if !hasGrant("tag:peer-box-a", "tag:peer-box-b", "tcp:7000") || !hasGrant("tag:peer-box-b", "tag:peer-box-a", "tcp:7000") {
		t.Fatalf("expected bidirectional tcp:7000 mesh grants between box-a and box-b:\n%s", aclJSON)
	}
	if hasGrant("tag:peer-box-c", "tag:peer-box-a", "tcp:7000") {
		t.Fatalf("unrelated peer box-c must not receive cluster port 7000 grant:\n%s", aclJSON)
	}
}

func TestTailscaleHostWorkerdResolutionAndRefusals(t *testing.T) {
	reg, err := generator.Assemble(registry.DefaultNaming(), Extension{}, sidecarTargetExtension{})
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}

	tsAPI := ir.ServiceRef{Name: "edge-api", Kind: ir.SchemaKindAPI}
	goAPI := ir.ServiceRef{Name: "go-api", Kind: ir.SchemaKindAPI}
	services := []stack.Service{
		{Name: "edge-api", Kind: ir.SchemaKindAPI, Language: registry.APILanguageTypeScript},
		{Name: "go-api", Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo},
	}

	makeStack := func(svc ir.ServiceRef, settings map[string]any) *ir.Stack {
		peerOS := "macos"
		if o, ok := settings["os"].(string); ok && o != "" {
			peerOS = o
		}
		return &ir.Stack{
			Name:   "mesh-stack",
			Deploy: []ir.ServiceRef{svc},
			Networks: []*ir.Network{{
				Name:    "mesh",
				Members: []ir.DeployableRef{{Service: &svc}},
				Peers: map[string]*ir.NetworkPeer{
					"mac-mini": {OS: peerOS, SSH: true},
				},
			}},
			Environments: []*ir.Environment{{
				Name:   "Prod",
				Target: "testcloud",
				Networks: []*ir.NetworkPlacement{{
					Of:       "mesh",
					Provider: Platform,
					Values:   map[string]any{"tailnetId": "T123CNTRL"},
				}},
				Settings: []*ir.DeployableSettings{{
					Of:       ir.DeployableRef{Service: &svc},
					Platform: HostServer,
					Values:   settings,
				}},
			}},
		}
	}

	// Valid TypeScript server with runtime: "workerd" + mesh clusterBucket resolves cleanly.
	env, err := stack.Resolve(reg, stack.Input{
		Stack: makeStack(tsAPI, map[string]any{
			"host":    "mac-mini",
			"os":      "macos",
			"runtime": HostRuntimeWorkerd,
			"workerd": map[string]any{
				"clusterBucket": "s3://acme-mesh/prod",
				"clusterPort":   float64(7001),
			},
		}),
		Services:    services,
		Environment: "Prod",
	})
	if err != nil {
		t.Fatalf("Resolve valid workerd tailscale.host: %v", err)
	}
	dep := env.Deployable("edge-api")
	if dep == nil || dep.Host == nil || dep.Host.Runtime != HostRuntimeWorkerd || dep.Host.Workerd == nil {
		t.Fatalf("expected ResolvedHost.Workerd, got %+v", dep)
	}
	if dep.Host.Workerd.ClusterBucket != "s3://acme-mesh/prod" || dep.Host.Workerd.ClusterPort != 7001 || !dep.Host.Workerd.Experimental {
		t.Errorf("unexpected Workerd host config: %+v", dep.Host.Workerd)
	}

	// Refusal: runtime: "workerd" on Go server.
	if _, err := stack.Resolve(reg, stack.Input{
		Stack: makeStack(goAPI, map[string]any{
			"host":    "mac-mini",
			"os":      "linux",
			"runtime": HostRuntimeWorkerd,
		}),
		Services:    services,
		Environment: "Prod",
	}); err == nil || !strings.Contains(err.Error(), "TypeScript") {
		t.Fatalf("expected Go server refusal for runtime: workerd, got %v", err)
	}

	// Refusal: unsupported Azure clusterBucket scheme.
	if _, err := stack.Resolve(reg, stack.Input{
		Stack: makeStack(tsAPI, map[string]any{
			"host":    "mac-mini",
			"os":      "linux",
			"runtime": HostRuntimeWorkerd,
			"workerd": map[string]any{"clusterBucket": "az://acct/container"},
		}),
		Services:    services,
		Environment: "Prod",
	}); err == nil || !strings.Contains(err.Error(), "s3://") {
		t.Fatalf("expected s3:///gs:// refusal, got %v", err)
	}
}

func TestTailscaleHostWorkerdDeployAndRollback(t *testing.T) {
	// Create a valid workerd tarball artifact.
	tmp := t.TempDir()
	bundleDir := filepath.Join(tmp, "bundle")
	if err := os.MkdirAll(filepath.Join(bundleDir, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "wrangler.jsonc"), []byte(`{"name":"edge-api","main":"./dist/main.js","no_bundle":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "dist", "main.js"), []byte(`export default { fetch() { return new Response("ok"); } };`), 0o644); err != nil {
		t.Fatal(err)
	}
	tarPath := filepath.Join(tmp, "edge-api-workerd.tar.gz")
	if err := packDeterministicTarGz(bundleDir, tarPath); err != nil {
		t.Fatalf("packDeterministicTarGz: %v", err)
	}

	// Verify tarball contains deterministic entries.
	rawTar, err := os.ReadFile(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(rawTar))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	var names []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, hdr.Name)
	}
	_ = gz.Close()
	if strings.Join(names, ",") != "dist/main.js,wrangler.jsonc" {
		t.Fatalf("unexpected deterministic tarball entries: %v", names)
	}

	// Successful DeployHost over fakeHostTransport.
	ft := &fakeHostTransport{}
	ext := Extension{HostTransport: ft}
	deployer := ext.hostDeployer()

	host := ir.ResolvedHost{
		Network:        "mesh",
		Host:           "box-a",
		Hostname:       "box-a",
		OS:             "linux",
		Arch:           "amd64",
		Port:           8090,
		ServiceManager: "systemd",
		User:           "superschematic",
		InstallDir:     "/opt/superschematic",
		UnitName:       "superschematic-demo-prod-edge-api.service",
		Runtime:        HostRuntimeWorkerd,
		Workerd: &ir.ResolvedHostWorkerd{
			Experimental:  true,
			DataDir:       "/opt/superschematic/data/edge-api",
			WorkerdBin:    "workerd",
			ClusterBucket: "s3://acme-mesh/prod",
			ClusterPort:   7000,
		},
	}
	var logBuf bytes.Buffer
	res, err := deployer.DeployHost(context.Background(), registry.HostDeployRequest{
		Deployable:   ir.ResolvedDeployable{Name: "edge-api", Language: registry.APILanguageTypeScript},
		Host:         host,
		ArtifactPath: tarPath,
		Env:          map[string]string{"WORKERD_CLUSTER_KEY": "super-secret-cluster-key-32-bytes"},
		Log:          &logBuf,
	})
	if err != nil {
		t.Fatalf("DeployHost workerd: %v", err)
	}
	if !strings.HasPrefix(res.Release, "sha256:") {
		t.Errorf("unexpected release digest: %q", res.Release)
	}

	// Verify tarball uploaded, extracted, wrapper uses workerd serve + tailscale ip -4, and symlink points to bundle/.
	var sawTarUpload, sawWrapper bool
	for _, up := range ft.uploads {
		if strings.HasSuffix(up.path, ".tar.gz") {
			sawTarUpload = true
		}
		if strings.HasSuffix(up.path, "/edge-api-run") {
			sawWrapper = true
			body := string(up.data)
			if !strings.Contains(body, "workerd") || !strings.Contains(body, "tailscale ip -4") || !strings.Contains(body, "wrangler.jsonc") {
				t.Errorf("unexpected uploaded workerd wrapper:\n%s", body)
			}
		}
	}
	if !sawTarUpload || !sawWrapper {
		t.Fatalf("expected tarball upload (%v) and workerd wrapper upload (%v)", sawTarUpload, sawWrapper)
	}
	var sawExtract, sawSymlink bool
	for _, run := range ft.runs {
		if strings.Contains(run.script, "tar -xzf") {
			sawExtract = true
		}
		if strings.Contains(run.script, "/bundle' '/opt/superschematic/bin/edge-api'") {
			sawSymlink = true
		}
	}
	if !sawExtract || !sawSymlink {
		t.Fatalf("expected tar extraction (%v) and bundle symlink activation (%v)", sawExtract, sawSymlink)
	}

	// Verify automatic rollback when /healthz fails.
	ftFail := &fakeHostTransport{
		onRun: func(_ HostTarget, script string) (string, string, error) {
			if strings.HasPrefix(script, "readlink ") {
				return "/opt/superschematic/releases/prevdigest/bundle\n", "", nil
			}
			if strings.Contains(script, "/healthz") {
				return "", "connection refused", errors.New("exit status 1")
			}
			return "", "", nil
		},
	}
	deployerFail := (Extension{HostTransport: ftFail}).hostDeployer()
	_, err = deployerFail.DeployHost(context.Background(), registry.HostDeployRequest{
		Deployable:   ir.ResolvedDeployable{Name: "edge-api", Language: registry.APILanguageTypeScript},
		Host:         host,
		ArtifactPath: tarPath,
		Env:          map[string]string{},
	})
	if err == nil || !strings.Contains(err.Error(), "rolled back to previous release") {
		t.Fatalf("expected automatic rollback on /healthz failure, got %v", err)
	}
}
