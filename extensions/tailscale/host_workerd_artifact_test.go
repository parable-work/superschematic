package tailscale

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parable-work/superschematic/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// The implementations of testdata/services' two APIs. door-api answers
// getBadge with the id it was asked for, as the router read it, getDoor with
// its config, and getDoorLock with what lock-api answers it.
const (
	doorImplementation = `import type { Constructor } from '@schemas/door-api-api';

export const create: Constructor = ({ config, lockApi }) => ({
  badges: {
    async getBadge({ id }) {
      return { id };
    },
  },
  doors: {
    async getDoor() {
      return { name: config.DOOR_NAME, site: config.DOOR_SITE, camera: config.CAMERA_URL, key: config.DOOR_KEY.reveal() };
    },
    async getDoorLock() {
      return lockApi.locks.getLock(config.DOOR_NAME);
    },
  },
});
`
	lockImplementation = `import type { Constructor } from '@schemas/lock-api-api';

export const create: Constructor = () => ({
  locks: {
    async getLock({ door }) {
      return { door, state: 'locked' };
    },
  },
});
`
)

// doorKey is door-api's Secret<T> value: two lines, with every character
// the env file's quoting has to keep.
const doorKey = "door-key-line-1\ndoor-key-line-2 'q' \"d\" $HOME %y \\z"

// TestTailscaleHostWorkerdArtifactServes: a TypeScript server on
// tailscale.host with runtime: "workerd" starts and answers whatever its
// config requires: a literal, a parameter, a peer's address, a Secret<T>,
// and what an http edge derives for its caller and its callee. It does in
// an environment of any target, the workerd target's among them, which has
// no composed bundle when its servers are all on hosts.
//
// The test builds testdata/services with the generator and deploys both
// servers with DeployHost, each to a host that is a directory of this
// machine (localHost), over the pinned workerd. No secret is in what a
// deploy uploads but the mode-0600 env file, in a script it runs, or in a
// log.
func TestTailscaleHostWorkerdArtifactServes(t *testing.T) {
	bun, workerd, paths := requireWorkerd(t)
	testpaths.BuildHTTPRuntime(t, bun, paths)

	repoRoot := testpaths.TempDir(t)
	outputRoot := filepath.Join(repoRoot, "schemas", "dist")
	envs := buildDoorStack(t, repoRoot, registry.Options{OutputRoot: outputRoot, Paths: paths}, "Production", "SelfHosted")
	for server, implementation := range map[string]string{"door-api": doorImplementation, "lock-api": lockImplementation} {
		if err := os.WriteFile(filepath.Join(repoRoot, "typescript", server, "index.ts"), []byte(implementation), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	install := exec.Command(bun, "install")
	install.Dir = outputRoot
	if out, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, out))
	}

	for _, env := range envs {
		t.Run(env.Environment, func(t *testing.T) {
			if _, err := os.Stat(filepath.Join(outputRoot, "workerd", "door-stack", env.Environment)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a composed bundle of an environment of target %s that runs nothing in one: %v", env.Target, err)
			}
			values, secrets := doorValues(t, env)
			lock, door := newLocalHost(t, workerd), newLocalHost(t, workerd)
			// No MagicDNS answers for the host lock-api is on.
			values["door-api"]["LOCK_API_SERVICE_URL"] = lock.base()
			for server, host := range map[string]*localHost{"lock-api": lock, "door-api": door} {
				dep := *env.Deployable(server)
				if _, err := host.deploy(registry.HostDeployRequest{
					Run: registry.Run{Environment: env}, Deployable: dep, Host: *dep.Host, Env: values[server], OutputRoot: outputRoot,
				}); err != nil {
					t.Fatalf("deploy %s: %v", server, err)
				}
			}
			want := []string{"dist/main.js", "dist/main.js.map", "dist/superscalar_wasm_bg.wasm", "secrets.js", "workerd.capnp"}
			if files := door.archived(); !slices.Equal(files, want) {
				t.Errorf("door-api's archive holds %v, want %v", files, want)
			}

			door.wantGET("/healthz", http.StatusOK, `"ok"`)
			// superscalar's module reads the id into its canonical form,
			// base62, which has no hyphen.
			door.wantGET("/api/badges/018F6B1E-7C3A-7D21-9A54-3B0C2D4E5F60", http.StatusOK, `"id":"2wX9WCGTvvdCi2qY135lo"`)
			door.wantGET("/api/badges/not-an-id", http.StatusBadRequest, "expected a UUID")
			key, err := json.Marshal(doorKey)
			if err != nil {
				t.Fatal(err)
			}
			door.wantGET("/api/door", http.StatusOK, `"name":"front"`, `"site":"hq-7"`, `"camera":"http://camera:8554"`, `"key":`+string(key))
			// lock-api answers door-api, whose token it verifies, and no
			// caller without one.
			door.wantGET("/api/door/lock", http.StatusOK, `"door":"front"`, `"state":"locked"`)
			lock.wantGET("/api/locks/front", http.StatusUnauthorized, "")

			for name, host := range map[string]*localHost{"lock-api": lock, "door-api": door} {
				host.wantNowhereButEnvFile(name, append(slices.Clone(secrets), "hq-7"))
			}
		})
	}
}

// TestTailscaleHostWorkerdConfig: the config binds each value by its name
// alone, a called API through a service of its own, and what an environment
// of the workerd target gives every Worker of it. The tests above run one in
// workerd.
func TestTailscaleHostWorkerdConfig(t *testing.T) {
	env := &ir.ResolvedEnvironment{
		Target: "workerd",
		Values: map[string]any{
			"compatibilityDate": "2026-10-01",
			"telemetry":         map[string]any{"endpoint": "https://otel.example", "sampleRatio": 0.25},
		},
		Edges: []*ir.Edge{{ID: "http:door-api->lock-api", Kind: ir.EdgeHTTP, From: "door-api", To: "lock-api"}},
	}
	dep := ir.ResolvedDeployable{Name: "door-api", Bindings: []*ir.Binding{
		{Field: "CAMERA_URL", Source: ir.BindingPeer, Value: "http://camera:8554"},
		{Field: "DOOR_API_CALLERS", Source: ir.BindingDerived, CallersOf: "door-api", Value: map[string]any{"issuers": []any{}}},
		{Field: "DOOR_KEY", Source: ir.BindingSecret, Secret: "DoorConfig.DOOR_KEY"},
		{Field: "LOCK_API_SERVICE", Source: ir.BindingDerived, Edge: "http:door-api->lock-api", Value: map[string]any{"url": "http://vault:8090"}},
	}}
	got, err := hostWorkerdConfig(dep, env, []string{"superscalar_wasm_bg.wasm"}, "/opt/superschematic/data/door-api")
	if err != nil {
		t.Fatal(err)
	}
	want := `# Code generated by superschematic. DO NOT EDIT.
using Workerd = import "/workerd/workerd.capnp";

const config :Workerd.Config = (
  services = [
    (name = "srv-door-api", worker = (
      modules = [
        (name = "main.js", esModule = embed "dist/main.js"),
        (name = "superscalar_wasm_bg.wasm", wasm = embed "dist/superscalar_wasm_bg.wasm"),
      ],
      compatibilityDate = "2026-10-01",
      compatibilityFlags = ["nodejs_compat"],
      bindings = [
        (name = "CAMERA_URL", fromEnvironment = "CAMERA_URL"),
        (name = "DOOR_API_CALLERS_ISSUERS", fromEnvironment = "DOOR_API_CALLERS_ISSUERS"),
        (name = "DOOR_KEY", service = (name = "secrets", entrypoint = "Secret", props = (json = "{\"name\":\"DOOR_KEY\"}"))),
        (name = "LOCK_API_SERVICE_URL", fromEnvironment = "LOCK_API_SERVICE_URL"),
        (name = "LOCK_API_SERVICE_BINDING_NAME", text = "LOCK_API_SERVICE_BINDING"),
        (name = "LOCK_API_SERVICE_BINDING_WORKER", text = "lock-api"),
        (name = "LOCK_API_SERVICE_BINDING", service = "callees"),
        (name = "OTEL_EXPORTER_OTLP_ENDPOINT", text = "https://otel.example"),
        (name = "OTEL_TRACES_SAMPLER_ARG", text = "0.25"),
      ],
    )),
    (name = "secrets", worker = (
      modules = [(name = "secrets.js", esModule = embed "secrets.js")],
      compatibilityDate = "2026-09-15",
      bindings = [
        (name = "DOOR_KEY", fromEnvironment = "DOOR_KEY"),
      ],
    )),
    (name = "callees", network = (allow = ["public", "private"], tlsOptions = (trustBrowserCas = true))),
    (name = "internet", network = (allow = ["public", "100.64.0.0/10", "fd7a:115c:a1e0::/48"], tlsOptions = (trustBrowserCas = true))),
    (name = "do-storage", disk = (path = "/opt/superschematic/data/door-api/do", writable = true)),
  ],
  sockets = [(name = "http", http = (), service = "srv-door-api")],
);
`
	if got != want {
		t.Errorf("workerd.capnp is\n%s\nwant\n%s", got, want)
	}

	// Without one of them the config has no service it does not use, and an
	// environment of another target gives the server none of its settings.
	env.Target, dep.Bindings = "testcloud", nil
	got, err = hostWorkerdConfig(dep, env, nil, "/data")
	if err != nil {
		t.Fatal(err)
	}
	for _, unwanted := range []string{`"secrets"`, `"callees"`, `"internet"`, "OTEL_", "2026-10-01"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("workerd.capnp of a server with no binding holds %s:\n%s", unwanted, got)
		}
	}
}

// TestTailscaleHostWorkerdRollback: a deploy whose server does not become
// healthy, here one the host has no value of a Secret<T> for, rolls back to
// the release before it, though that one was deployed when a bundle held a
// wrangler.jsonc.
func TestTailscaleHostWorkerdRollback(t *testing.T) {
	_, workerd, _ := requireWorkerd(t)
	host := newLocalHost(t, workerd)
	request := func(artifact string, env map[string]string) registry.HostDeployRequest {
		return registry.HostDeployRequest{Deployable: ir.ResolvedDeployable{Name: "door-api"}, ArtifactPath: artifact, Env: env}
	}
	old := packBundle(t, map[string]string{
		"wrangler.jsonc": `{"name": "door-api", "main": "./dist/main.js", "no_bundle": true, "compatibility_date": "2026-09-15"}`,
		"dist/main.js":   `export default { fetch() { return new Response('the old release'); } };`,
	})
	if _, err := host.deploy(request(old, nil)); err != nil {
		t.Fatalf("deploy the old release: %v", err)
	}
	host.wantGET("/", http.StatusOK, "the old release")

	next := packBundle(t, secretBundle(t, "door-api", host))
	if _, err := host.deploy(request(next, nil)); err == nil || !strings.Contains(err.Error(), "rolled back to previous release") {
		t.Fatalf("deploy without the secret = %v, want it rolled back", err)
	}
	// A rollback does not wait for the server it starts.
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if resp, err := http.Get(host.base()); err == nil {
			resp.Body.Close()
			break
		}
	}
	host.wantGET("/", http.StatusOK, "the old release")
	if want := "the environment has no DOOR_KEY"; !strings.Contains(host.serverLog(), want) {
		t.Errorf("workerd wrote no %q:\n%s", want, host.serverLog())
	}

	if _, err := host.deploy(request(next, map[string]string{"DOOR_KEY": doorKey})); err != nil {
		t.Fatalf("deploy with the secret: %v", err)
	}
	host.wantGET("/", http.StatusOK, doorKey)
}

// TestTailscaleHostWorkerdClusterStarts: hosts with one clusterBucket join
// the cluster from the configs their deploys write, each its own server's,
// at the address `tailscale ip` gives.
func TestTailscaleHostWorkerdClusterStarts(t *testing.T) {
	_, workerd, _ := requireWorkerd(t)
	bucket := httptest.NewServer(&memoryS3{objects: map[string][]byte{}})
	t.Cleanup(bucket.Close)
	var hosts []*localHost
	for _, server := range []string{"door-api", "lock-api"} {
		host := newLocalHost(t, workerd)
		hosts = append(hosts, host)
		host.settings.Experimental = true
		host.settings.ClusterBucket = "s3://doors/state"
		host.settings.ClusterPort = freePort(t)
		if _, err := host.deploy(registry.HostDeployRequest{
			Deployable:   ir.ResolvedDeployable{Name: server},
			ArtifactPath: packBundle(t, secretBundle(t, server, host)),
			Env: map[string]string{
				"DOOR_KEY":              server + "'s key",
				"WORKERD_CLUSTER_KEY":   strings.Repeat("0123456789abcdef", 4),
				"AWS_ENDPOINT_URL":      bucket.URL,
				"AWS_REGION":            "us-east-1",
				"AWS_ACCESS_KEY_ID":     "test",
				"AWS_SECRET_ACCESS_KEY": "test",
			},
		}); err != nil {
			t.Fatalf("deploy %s: %v", server, err)
		}
	}
	for i, server := range []string{"door-api", "lock-api"} {
		hosts[i].wantGET("/", http.StatusOK, server+"'s key")
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/ready", hosts[i].settings.ClusterPort))
		if err != nil {
			t.Fatalf("%s's cluster port: %v", server, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET /ready on %s's cluster port = %s", server, resp.Status)
		}
	}
}

// TestTailscaleHostWorkerdArtifactNeedsTheServersBundle: a server whose
// package the stack's build wrote no Workers entrypoint in is refused, not
// packed from main.ts, which serves on Bun's own server.
func TestTailscaleHostWorkerdArtifactNeedsTheServersBundle(t *testing.T) {
	outputRoot := t.TempDir()
	dir := filepath.Join(outputRoot, "server", "door-stack", "door-api")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.ts"), []byte("Bun.serve({});\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ext := Extension{LocalExec: func(_ context.Context, _ string, _ []string, name string, args ...string) ([]byte, error) {
		t.Errorf("ran %s %s", name, strings.Join(args, " "))
		return nil, nil
	}}
	_, _, err := hostDeployer{ext: ext}.buildHostArtifact(context.Background(), registry.HostDeployRequest{
		Run:        registry.Run{Environment: &ir.ResolvedEnvironment{Stack: "door-stack", Environment: "Production"}},
		Deployable: ir.ResolvedDeployable{Name: "door-api", Language: registry.APILanguageTypeScript},
		Host:       ir.ResolvedHost{Runtime: HostRuntimeWorkerd},
		OutputRoot: outputRoot,
	})
	if err == nil || !strings.Contains(err.Error(), "door-api has no fetch.ts") || !strings.Contains(err.Error(), "build the stack again") {
		t.Fatalf("buildHostArtifact = %v, want it to name fetch.ts and the stack's build", err)
	}
}

// workerdTargetExtension registers a target named workerd, the one the stack's
// build writes a composed bundle for when something runs in it.
type workerdTargetExtension struct{}

func (workerdTargetExtension) Name() string { return "test-workerd-target" }

func (workerdTargetExtension) Register(r *registry.Registry) error {
	return r.RegisterTarget(registry.TargetSpec{
		Name:      "workerd",
		Extension: "test-workerd-target",
		Platforms: map[ir.DeployableKind]string{ir.DeployableServer: "test.run"},
		ResourceTypes: map[string]json.RawMessage{
			"test:run:Service": json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}},"additionalProperties":false}`),
		},
	})
}

// buildDoorStack builds testdata/services into repoRoot and returns the
// stack's environments named, as the build resolved them.
func buildDoorStack(t *testing.T, repoRoot string, opts registry.Options, names ...string) []*ir.ResolvedEnvironment {
	t.Helper()
	opts.Naming = registry.DefaultNaming()
	opts.RepositoryRoot = repoRoot
	reg, err := generator.Assemble(opts.Naming, Extension{}, sidecarTargetExtension{}, workerdTargetExtension{})
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	opts.Registry = reg
	order := []string{"lock-api", "door-api", "door-stack"}
	schemas := map[string]*ir.Schema{}
	configs := map[string]*schemaconfig.SchemaConfig{}
	for _, name := range order {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join("testdata", "services", name), loader.WithRegistry(reg), loader.WithNaming(opts.Naming))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		schemas[name], configs[name] = schema, cfg
	}
	opts.LoadDependency = func(name string) (*ir.Schema, error) {
		if schema, ok := schemas[name]; ok {
			return schema, nil
		}
		return nil, fmt.Errorf("no fixture %s", name)
	}
	opts.DependencyConfig = func(name string) (*schemaconfig.SchemaConfig, bool) {
		cfg, ok := configs[name]
		return cfg, ok
	}
	opts.LoadDependencyConfig = func(name string) (*schemaconfig.SchemaConfig, error) {
		if cfg, ok := configs[name]; ok {
			return cfg, nil
		}
		return nil, fmt.Errorf("no fixture %s", name)
	}
	for _, name := range order {
		if _, err := generator.Run(schemas[name], configs[name], opts); err != nil {
			t.Fatalf("build %s: %v", name, err)
		}
	}
	var envs []*ir.ResolvedEnvironment
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(opts.OutputRoot, "stack", "door-stack", name, "environment.json"))
		if err != nil {
			t.Fatal(err)
		}
		env := &ir.ResolvedEnvironment{}
		if err := json.Unmarshal(data, env); err != nil {
			t.Fatalf("read %s's environment.json: %v", name, err)
		}
		envs = append(envs, env)
	}
	return envs
}

// requireWorkerd returns bun, the pinned workerd and the runtime's paths, or
// skips the test without them.
func requireWorkerd(t *testing.T) (bun, workerd string, paths naming.LocalPaths) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping a workerd host in -short mode")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths = testpaths.Local(t)
	workerd = filepath.Join(paths.HTTPRuntimeTypeScript, "test", "workerd", "node_modules", ".bin", "workerd")
	if _, err := os.Stat(workerd); err != nil {
		testpaths.RequireOrSkipTS(t, "workerd is not installed: run bun install --frozen-lockfile in runtime/http/typescript/test/workerd")
	}
	return bun, workerd, paths
}

// doorValues are the environment variables a deploy of env gives each
// server, as stackdeploy resolves them, and the secrets among them: a new
// key pair for each key node, and the parameter site as hq-7.
func doorValues(t *testing.T, env *ir.ResolvedEnvironment) (values map[string]map[string]string, secrets []string) {
	t.Helper()
	pairs := map[string]map[string]string{}
	output := func(o ir.Output) string {
		if strings.HasSuffix(o.Resource, ".rotation") {
			return "2027-06-03T12:00:00Z"
		}
		if pairs[o.Resource] == nil {
			public, private, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatal(err)
			}
			privateDER, err := x509.MarshalPKCS8PrivateKey(private)
			if err != nil {
				t.Fatal(err)
			}
			publicDER, err := x509.MarshalPKIXPublicKey(public)
			if err != nil {
				t.Fatal(err)
			}
			pairs[o.Resource] = map[string]string{
				"privateKeyPemPkcs8": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDER})),
				"publicKeyPem":       string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER})),
			}
			secrets = append(secrets, strings.Split(pairs[o.Resource]["privateKeyPemPkcs8"], "\n")[1])
		}
		value, ok := pairs[o.Resource][o.Name]
		if !ok {
			t.Fatalf("no output %s of %s", o.Name, o.Resource)
		}
		return value
	}
	var resolve func(v any) string
	resolve = func(v any) string {
		switch v := v.(type) {
		case ir.Parameter:
			return "hq-7"
		case ir.Output:
			return output(v)
		case ir.Concat:
			var b strings.Builder
			for _, part := range v {
				b.WriteString(resolve(part))
			}
			return b.String()
		default:
			return fmt.Sprint(v)
		}
	}
	values = map[string]map[string]string{}
	for _, dep := range env.Deployables {
		of := map[string]string{}
		for _, b := range dep.Bindings {
			switch b.Source {
			case ir.BindingSecret:
				of[b.Field] = doorKey
			case ir.BindingParameter:
				of[b.Field] = resolve(ir.Parameter(b.Parameter))
			case ir.BindingDerived:
				variables, err := ir.DerivedVariables(b.Field, b.Value)
				if err != nil {
					t.Fatal(err)
				}
				for _, v := range variables {
					of[v.Name] = resolve(v.Value)
				}
			default:
				of[b.Field] = resolve(b.Value)
			}
		}
		values[dep.Name] = of
	}
	return values, append(secrets, strings.Split(doorKey, "\n")...)
}

// secretBundle is the bundle of a server named name whose one binding is the
// secret DOOR_KEY, which it answers every request with, and 503 without it.
func secretBundle(t *testing.T, name string, host *localHost) map[string]string {
	t.Helper()
	dep := ir.ResolvedDeployable{Name: name, Bindings: []*ir.Binding{{Field: "DOOR_KEY", Source: ir.BindingSecret, Secret: "DoorConfig.DOOR_KEY"}}}
	config, err := hostWorkerdConfig(dep, &ir.ResolvedEnvironment{Target: "testcloud"}, nil, host.settings.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"workerd.capnp": config,
		"secrets.js":    hostSecretsScript,
		"dist/main.js": `export default {
  async fetch(_request, env) {
    try {
      return new Response(await env.DOOR_KEY.get());
    } catch (error) {
      console.error(error.message);
      return new Response('unavailable', { status: 503 });
    }
  },
};
`,
	}
}

// packBundle packs files as a deploy's archive, and returns its path.
func packBundle(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	bundle := filepath.Join(dir, "bundle")
	for name, content := range files {
		file := filepath.Join(bundle, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	archive := filepath.Join(dir, "bundle.tar.gz")
	if err := packDeterministicTarGz(bundle, archive); err != nil {
		t.Fatal(err)
	}
	return archive
}

// localHost is a Linux host that is a directory of this machine, and the
// HostTransport to it. It runs a deploy's scripts, with a systemctl that
// asks it to start the unit's program, a tailscale whose address is the
// loopback one, and a sleep that takes a tenth of the time.
type localHost struct {
	t        *testing.T
	dir      string
	port     int
	settings ir.ResolvedHostWorkerd

	uploads []recordedUpload
	scripts []string
	log     bytes.Buffer
	server  *exec.Cmd
}

func newLocalHost(t *testing.T, workerd string) *localHost {
	t.Helper()
	dir := t.TempDir()
	h := &localHost{t: t, dir: dir, port: freePort(t), settings: ir.ResolvedHostWorkerd{WorkerdBin: workerd, DataDir: filepath.Join(dir, "data")}}
	for name, script := range map[string]string{
		"systemctl": `echo "$*" >>"$HOME/systemctl"`,
		"tailscale": `[ "$1" != ip ] || echo 127.0.0.1`,
		"sleep":     `exec /bin/sleep 0.1`,
	} {
		if err := os.MkdirAll(filepath.Join(dir, "path"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "path", name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		h.stop()
		if t.Failed() {
			t.Logf("workerd wrote:\n%s", h.serverLog())
		}
	})
	return h
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

// deploy deploys req to the host, with req.Host's settings but where it is.
func (h *localHost) deploy(req registry.HostDeployRequest) (*registry.HostDeployResult, error) {
	host := req.Host
	host.Hostname, host.OS, host.ServiceManager, host.UnitName = "box", "linux", "systemd", "superschematic-door.service"
	host.User, host.InstallDir, host.Port = defaultHostUser, h.dir, h.port
	host.Runtime, host.Workerd = HostRuntimeWorkerd, &h.settings
	// Tailscale Serve's hosts listen on loopback alone.
	host.TailscaleServe = true
	req.Host, req.Log = host, &h.log
	return Extension{HostTransport: h}.hostDeployer().DeployHost(context.Background(), req)
}

func (h *localHost) Upload(_ context.Context, target HostTarget, path string, data []byte, mode fs.FileMode) error {
	h.uploads = append(h.uploads, recordedUpload{target: target, path: path, data: slices.Clone(data), mode: mode})
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}

func (h *localHost) Run(ctx context.Context, _ HostTarget, script string) (string, string, error) {
	h.scripts = append(h.scripts, script)
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "/bin/sh", "-s")
	cmd.Env = h.environ()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(script), &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), stderr.String(), err
	}
	return stdout.String(), stderr.String(), h.systemd()
}

func (h *localHost) environ() []string {
	return append(os.Environ(), "HOME="+h.dir, "PATH="+filepath.Join(h.dir, "path")+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// systemd restarts the program of the unit the last script told systemctl
// to, if it did.
func (h *localHost) systemd() error {
	calls := filepath.Join(h.dir, "systemctl")
	data, err := os.ReadFile(calls)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := os.Remove(calls); err != nil {
		return err
	}
	for call := range strings.Lines(string(data)) {
		unit, ok := strings.CutPrefix(strings.TrimSpace(call), "--user restart ")
		if !ok {
			continue
		}
		file, err := os.ReadFile(filepath.Join(h.dir, ".config", "systemd", "user", unit))
		if err != nil {
			return err
		}
		_, rest, _ := strings.Cut(string(file), "\nExecStart=")
		program, _, _ := strings.Cut(rest, "\n")
		h.stop()
		log, err := os.OpenFile(filepath.Join(h.dir, "log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		h.server = exec.Command(program)
		h.server.Env, h.server.Stdout, h.server.Stderr = h.environ(), log, log
		err = h.server.Start()
		log.Close()
		if err != nil {
			h.server = nil
			return err
		}
	}
	return nil
}

func (h *localHost) stop() {
	if h.server != nil {
		_ = h.server.Process.Kill()
		_ = h.server.Wait()
		h.server = nil
	}
}

func (h *localHost) serverLog() string {
	data, _ := os.ReadFile(filepath.Join(h.dir, "log"))
	return string(data)
}

func (h *localHost) base() string { return fmt.Sprintf("http://127.0.0.1:%d", h.port) }

// wantGET checks that path answers with status and a body that holds each
// of want.
func (h *localHost) wantGET(path string, status int, want ...string) {
	h.t.Helper()
	resp, err := http.Get(h.base() + path)
	if err != nil {
		h.t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatalf("GET %s: %v", path, err)
	}
	for _, w := range want {
		if resp.StatusCode != status || !strings.Contains(string(body), w) {
			h.t.Errorf("GET %s = %d %s, want %d with %s", path, resp.StatusCode, body, status, w)
		}
	}
}

// archived are the files of the archive the host was last sent.
func (h *localHost) archived() []string {
	h.t.Helper()
	for _, up := range slices.Backward(h.uploads) {
		if strings.HasSuffix(up.path, ".tar.gz") {
			names, _ := readTarGz(h.t, up.data)
			return names
		}
	}
	h.t.Fatal("the deploy uploaded no archive")
	return nil
}

// wantNowhereButEnvFile checks that the host's env file holds the secrets
// name's server has, at mode 0600, and that nothing else a deploy sent or
// wrote holds one.
func (h *localHost) wantNowhereButEnvFile(name string, secrets []string) {
	h.t.Helper()
	places := map[string]string{"the deploy's log": h.log.String(), "workerd's log": h.serverLog(), "a script": strings.Join(h.scripts, "\n")}
	for _, up := range h.uploads {
		if strings.HasSuffix(up.path, ".env") {
			if up.mode != 0o600 {
				h.t.Errorf("%s: %s was sent at mode %o", name, up.path, up.mode)
			}
			continue
		}
		places[up.path] = string(up.data)
		if strings.HasSuffix(up.path, ".tar.gz") {
			_, places[up.path] = readTarGz(h.t, up.data)
		}
	}
	for place, content := range places {
		for _, secret := range secrets {
			if strings.Contains(content, secret) {
				h.t.Errorf("%s: %s holds %.12q...", name, place, secret)
			}
		}
	}
}

// readTarGz returns the names of a .tar.gz's files, in order, and all they
// hold.
func readTarGz(t *testing.T, data []byte) (names []string, content string) {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for tr := tar.NewReader(gz); ; {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names, b.String()
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, header.Name)
		if _, err := io.Copy(&b, tr); err != nil {
			t.Fatal(err)
		}
	}
}

// memoryS3 is as much of S3, over path-style addresses, as a cluster of
// one instance needs: objects written on conditions, read, listed and
// deleted.
type memoryS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (s *memoryS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	etag := func(object []byte) string { return fmt.Sprintf(`"%x"`, sha256.Sum256(object)) }
	_, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	object, held := s.objects[key]
	if match := r.Header.Get("If-Match"); (match != "" && (!held || match != etag(object))) || (r.Header.Get("If-None-Match") == "*" && held) {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	switch {
	case key == "":
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprint(w, `<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><IsTruncated>false</IsTruncated>`)
		for name, object := range s.objects {
			if strings.HasPrefix(name, r.URL.Query().Get("prefix")) {
				fmt.Fprintf(w, `<Contents><Key>%s</Key><LastModified>%s</LastModified><ETag>%s</ETag><Size>%d</Size></Contents>`,
					name, time.Now().UTC().Format(time.RFC3339), etag(object), len(object))
			}
		}
		fmt.Fprint(w, `</ListBucketResult>`)
	case r.Method == http.MethodPut:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.objects[key] = body
		w.Header().Set("ETag", etag(body))
	case r.Method == http.MethodDelete:
		delete(s.objects, key)
		w.WriteHeader(http.StatusNoContent)
	case !held:
		w.WriteHeader(http.StatusNotFound)
	default:
		w.Header().Set("ETag", etag(object))
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		_, _ = w.Write(object)
	}
}
