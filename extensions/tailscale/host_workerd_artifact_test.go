package tailscale

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/parable-work/superschematic/generator"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// doorImplementation answers getBadge with the id it was asked for, as the
// router read it.
const doorImplementation = `import type { Constructor } from '@schemas/door-api-api';

export const create: Constructor = () => ({
  badges: {
    async getBadge({ id }) {
      return { id };
    },
  },
});
`

// TestTailscaleHostWorkerdArtifactServes: a TypeScript server on
// tailscale.host with runtime: "workerd", in an environment whose target is
// not workerd and so has no composed bundle, deploys an archive that
// answers requests. The test builds testdata/services with the generator,
// packs the server as a deploy does, unpacks it and runs the wrapper script
// the host runs over the pinned workerd.
func TestTailscaleHostWorkerdArtifactServes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the workerd host artifact in -short mode")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths := testpaths.Local(t)
	workerd := filepath.Join(paths.HTTPRuntimeTypeScript, "test", "workerd", "node_modules", ".bin", "workerd")
	if _, err := os.Stat(workerd); err != nil {
		testpaths.RequireOrSkipTS(t, "workerd is not installed: run bun install --frozen-lockfile in runtime/http/typescript/test/workerd")
	}
	testpaths.BuildHTTPRuntime(t, bun, paths)

	repoRoot := testpaths.TempDir(t)
	outputRoot := filepath.Join(repoRoot, "schemas", "dist")
	env := buildDoorStack(t, repoRoot, registry.Options{OutputRoot: outputRoot, Paths: paths})
	if _, err := os.Stat(filepath.Join(outputRoot, "workerd")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat workerd/: %v; want no composed bundle for a target other than workerd", err)
	}
	implementation := filepath.Join(repoRoot, "typescript", "door-api", "index.ts")
	if err := os.WriteFile(implementation, []byte(doorImplementation), 0o644); err != nil {
		t.Fatal(err)
	}
	install := exec.Command(bun, "install")
	install.Dir = outputRoot
	if out, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, out))
	}

	dep := env.Deployable("door-api")
	if dep == nil || dep.Host == nil || dep.Host.Runtime != HostRuntimeWorkerd {
		t.Fatalf("door-api = %+v, want it on a host in workerd", dep)
	}
	archive, cleanup, err := hostDeployer{}.buildHostArtifact(context.Background(), registry.HostDeployRequest{
		Run:        registry.Run{Environment: env},
		Deployable: *dep,
		Host:       *dep.Host,
		OutputRoot: outputRoot,
	})
	if err != nil {
		t.Fatalf("buildHostArtifact: %v", err)
	}
	t.Cleanup(cleanup)

	bundle := filepath.Join(repoRoot, "host", "bundle")
	files := unpackTarGz(t, archive, bundle)
	want := []string{"dist/main.js", "dist/main.js.map", "dist/superscalar_wasm_bg.wasm", "wrangler.jsonc"}
	if !slices.Equal(files, want) {
		t.Errorf("the archive holds %v, want %v", files, want)
	}

	base := serveWorkerdHost(t, bundle, workerd, *dep.Host)
	for _, tc := range []struct {
		path   string
		status int
		body   string
	}{
		{"/healthz", http.StatusOK, `"ok"`},
		// superscalar's module reads the id into its canonical form, base62,
		// which has no hyphen.
		{"/api/badges/018F6B1E-7C3A-7D21-9A54-3B0C2D4E5F60", http.StatusOK, `"id":"2wX9WCGTvvdCi2qY135lo"`},
		{"/api/badges/not-an-id", http.StatusBadRequest, "expected a UUID"},
	} {
		resp, err := http.Get(base + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		if resp.StatusCode != tc.status || !strings.Contains(string(body), tc.body) {
			t.Errorf("GET %s = %d %s, want %d with %s", tc.path, resp.StatusCode, body, tc.status, tc.body)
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

// buildDoorStack builds testdata/services into repoRoot and returns the
// stack's environment as the build resolved it.
func buildDoorStack(t *testing.T, repoRoot string, opts registry.Options) *ir.ResolvedEnvironment {
	t.Helper()
	opts.Naming = registry.DefaultNaming()
	opts.RepositoryRoot = repoRoot
	reg, err := generator.Assemble(opts.Naming, Extension{}, sidecarTargetExtension{})
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	opts.Registry = reg
	order := []string{"door-api", "door-stack"}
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
	data, err := os.ReadFile(filepath.Join(opts.OutputRoot, "stack", "door-stack", "Production", "environment.json"))
	if err != nil {
		t.Fatal(err)
	}
	env := &ir.ResolvedEnvironment{}
	if err := json.Unmarshal(data, env); err != nil {
		t.Fatalf("read environment.json: %v", err)
	}
	return env
}

// unpackTarGz unpacks a .tar.gz of files into dir, and returns their names
// in order.
func unpackTarGz(t *testing.T, archive, dir string) []string {
	t.Helper()
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for tr := tar.NewReader(gz); ; {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names
		}
		if err != nil {
			t.Fatal(err)
		}
		if !filepath.IsLocal(header.Name) {
			t.Fatalf("the archive holds %q, outside its directory", header.Name)
		}
		content, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, filepath.FromSlash(header.Name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, content, 0o644); err != nil {
			t.Fatal(err)
		}
		names = append(names, header.Name)
	}
}

// serveWorkerdHost runs the wrapper script a deploy writes for host over
// the unpacked bundle, on a loopback port of its own until the test ends,
// and returns its address once /healthz answers as the deploy asks it to.
func serveWorkerdHost(t *testing.T, bundle, workerd string, host ir.ResolvedHost) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	host.Port = listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	// Tailscale Serve's hosts listen on loopback alone.
	host.TailscaleServe = true
	settings := *host.Workerd
	settings.WorkerdBin = workerd
	settings.DataDir = filepath.Join(t.TempDir(), "data")
	host.Workerd = &settings

	dir := t.TempDir()
	envFile, wrapper := filepath.Join(dir, "door-api.env"), filepath.Join(dir, "door-api-run")
	if err := os.WriteFile(envFile, []byte(RenderEnvFile(map[string]string{"PORT": fmt.Sprint(host.Port)})), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wrapper, []byte(RenderWorkerdWrapperScript(envFile, bundle, host)), 0o700); err != nil {
		t.Fatal(err)
	}
	logFile, err := os.Create(filepath.Join(dir, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	serverLog := func() string {
		data, _ := os.ReadFile(logFile.Name())
		return string(data)
	}
	cmd := exec.Command("sh", wrapper)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
		}
		if t.Failed() {
			t.Logf("workerd wrote:\n%s", serverLog())
		}
	})
	base := fmt.Sprintf("http://127.0.0.1:%d", host.Port)
	client := &http.Client{Timeout: 2 * time.Second}
	last := "no answer"
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		select {
		case err := <-exited:
			exited <- err
			t.Fatalf("workerd exited: %v\n%s", err, serverLog())
		default:
		}
		resp, err := client.Get(base + "/healthz")
		if err != nil {
			last = err.Error()
			continue
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return base
		}
		last = resp.Status
	}
	t.Fatalf("workerd did not answer /healthz: %s\n%s", last, serverLog())
	return ""
}
