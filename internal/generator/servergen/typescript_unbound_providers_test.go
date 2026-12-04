package servergen_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// TestTypeScriptWorkersUnboundProvidersPlanAndDocker (#608, #702):
// PlanTypeScript marks listed providers not bound in any bundle environment
// as UnboundProviders (emitting the unboundProviders stub plugin in bundle.ts),
// and adds the HTTP runtime symlink fallback in Dockerfile for directory-listed
// provider packages.
func TestTypeScriptWorkersUnboundProvidersPlanAndDocker(t *testing.T) {
	repoRoot := t.TempDir()
	outRoot := filepath.Join(repoRoot, "schemas", "dist")
	apiDir := filepath.Join(outRoot, "api", "notes-api")
	implDir := filepath.Join(repoRoot, "typescript", "notes-api")
	serverDir := servergen.ServerDir(outRoot, "notes-stack", "notes-api")
	localSandboxDir := filepath.Join(repoRoot, "providers", "local-sandbox")
	cloudSandboxDir := filepath.Join(repoRoot, "providers", "cloud-sandbox")
	for _, d := range []string{apiDir, implDir, serverDir, localSandboxDir, cloudSandboxDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	output := &tsrestgen.APIOutput{
		SchemaName:   "notes-api",
		PackageName:  "@schemas/notes-api-api",
		HasEnvConfig: true,
		Deps: tsrestgen.DepsInfo{
			Providers: &tsrestgen.DepsProviders{
				Slots: []tsrestgen.DepsProviderSlot{{Slot: "SANDBOX", Interface: ir.RuntimeSandbox}},
				Packages: []tsrestgen.DepsProviderPackage{
					{Name: "cloud-sandbox", Ident: "cloudSandboxProvider", Import: "../../../../providers/cloud-sandbox", Dir: cloudSandboxDir},
					{Name: "local-sandbox", Ident: "localSandboxProvider", Import: "../../../../providers/local-sandbox", Dir: localSandboxDir},
					{Name: "node-npm", Ident: "nodeNpmProvider", Import: "@acme/node-npm", Package: "@acme/node-npm", Spec: "^1.0.0"},
				},
			},
		},
	}

	in := servergen.TypeScriptInput{
		Stack:              "notes-stack",
		Server:             "notes-api",
		Dir:                serverDir,
		OutputRoot:         outRoot,
		RepositoryRoot:     repoRoot,
		ImplementationRoot: repoRoot,
		Paths:              tsFakePaths(repoRoot),
		Workers:            true,
		BoundProviders: map[string][]string{
			"notes-api": {"cloud-sandbox"},
		},
		PackageDirs: map[string]string{
			"@schemas/notes-api-api":            apiDir,
			"@schemas/notes-api-implementation": implDir,
			"provider cloud-sandbox":            cloudSandboxDir,
			"provider local-sandbox":            localSandboxDir,
		},
		ProviderDirs: []string{cloudSandboxDir, localSandboxDir},
		APIs: []servergen.TypeScriptAPIInput{{
			Output:         output,
			Routes:         &apigen.APIOutput{SchemaName: "notes-api"},
			Config:         &envgen.ConfigOutput{SchemaName: "notes-api"},
			Implementation: servergen.TypeScriptImplementation{Dir: implDir, Package: "@schemas/notes-api-implementation"},
		}},
	}

	s, err := servergen.PlanTypeScript(in)
	if err != nil {
		t.Fatalf("PlanTypeScript: %v", err)
	}
	if len(s.UnboundProviders) != 2 {
		t.Fatalf("UnboundProviders = %+v, want 2 (local-sandbox and node-npm)", s.UnboundProviders)
	}
	if s.UnboundProviders[0].Name != "local-sandbox" || s.UnboundProviders[0].RelDir == "" || s.UnboundProviders[0].RelImporter == "" {
		t.Errorf("UnboundProviders[0] = %+v, want local-sandbox with RelDir and RelImporter", s.UnboundProviders[0])
	}
	if s.UnboundProviders[1].Name != "node-npm" || s.UnboundProviders[1].Import != "@acme/node-npm" || s.UnboundProviders[1].RelDir != "" {
		t.Errorf("UnboundProviders[1] = %+v, want node-npm npm provider", s.UnboundProviders[1])
	}

	if err := servergen.WriteTypeScript(s, serverDir); err != nil {
		t.Fatalf("WriteTypeScript: %v", err)
	}
	bundleSrc, err := os.ReadFile(filepath.Join(serverDir, servergen.TypeScriptBundleFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"const UNBOUND_PROVIDER = 'superschematic-unbound-provider';",
		"const UNBOUND_PROVIDER_FILTER = new RegExp(",
		"build.onResolve({ filter: UNBOUND_PROVIDER_FILTER }",
		"name: 'local-sandbox'",
		"name: 'node-npm'",
		"plugins: [unboundProviders],",
	} {
		if !strings.Contains(string(bundleSrc), want) {
			t.Errorf("bundle.ts missing %q:\n%s", want, bundleSrc)
		}
	}
	if strings.Contains(string(bundleSrc), "build.onResolve({ filter: /.*/ }") {
		t.Errorf("bundle.ts must not use a catch-all onResolve filter (triggers Bun sideEffects:false re-export drop):\n%s", bundleSrc)
	}
	if strings.Contains(string(bundleSrc), "name: 'cloud-sandbox'") {
		t.Errorf("bundle.ts must not prune bound provider cloud-sandbox:\n%s", bundleSrc)
	}

	dockerfile, err := os.ReadFile(filepath.Join(serverDir, servergen.DockerFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"if [ ! -e /src/providers/cloud-sandbox/node_modules/@superschematic/http-runtime ]; then",
		"if [ ! -e /src/providers/local-sandbox/node_modules/@superschematic/http-runtime ]; then",
		"COPY --from=build /src/providers/cloud-sandbox /src/providers/cloud-sandbox",
		"COPY --from=build /src/providers/local-sandbox /src/providers/local-sandbox",
	} {
		if !strings.Contains(string(dockerfile), want) {
			t.Errorf("Dockerfile missing %q:\n%s", want, dockerfile)
		}
	}
}

// TestTypeScriptWorkersPrunesUnboundNodeProviderEndToEnd (#608, #702): when an
// API lists the real Node-only local-sandbox provider (which imports
// node:child_process) alongside a Workers-safe cloud-sandbox provider, and the
// Cloudflare environment binds only cloud-sandbox, bundle.ts bundles cleanly
// without nodejs_compat and excludes node:child_process from main.js. Under
// workerd, cloud-sandbox succeeds and binding SANDBOX=local-sandbox fails
// clearly in providersFrom.
func TestTypeScriptWorkersPrunesUnboundNodeProviderEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping bundle and workerd check in -short mode")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths := testpaths.Local(t)
	if _, err := os.Stat(filepath.Join(paths.ScalarTypeScript, "dist", "workerd", "superscalar_wasm_bg.wasm")); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("superscalar's workerd build is not built (scripts/superscalar-dep.sh builds it): %v", err))
	}
	installTypeScriptRuntime(t, bun, paths)

	repoRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outRoot := filepath.Join(repoRoot, "schemas", "dist")
	typesDir := filepath.Join(outRoot, "types", "typescript", "notes-api")
	apiDir := filepath.Join(outRoot, "api", "notes-api")
	implDir := naming.Default().TypeScriptImplementationDir(repoRoot, "notes-api")
	serverDir := servergen.ServerDir(outRoot, "notes-stack", "notes-api")
	localSandboxDir := filepath.Join(repoRoot, "providers", "local-sandbox")
	cloudSandboxDir := filepath.Join(repoRoot, "providers", "cloud-sandbox")
	for _, d := range []string{typesDir, apiDir, implDir, serverDir, filepath.Join(localSandboxDir, "src"), filepath.Join(cloudSandboxDir, "src")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Copy the real local-sandbox provider (which imports node:child_process).
	realLocalSandbox := filepath.Join(testpaths.RepoRoot(t), "examples", "runtime-providers", "providers", "local-sandbox")
	for _, rel := range []string{"package.json", filepath.Join("src", "index.ts")} {
		data, err := os.ReadFile(filepath.Join(realLocalSandbox, rel))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(localSandboxDir, rel), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Create a Workers-safe cloud-sandbox provider that declares
	// @superschematic/http-runtime in its dependencies so the workspace install
	// links it through root overrides.
	if err := os.WriteFile(filepath.Join(cloudSandboxDir, "package.json"), []byte(`{
  "name": "@example/cloud-sandbox",
  "version": "0.0.0",
  "private": true,
  "type": "module",
  "main": "./src/index.ts",
  "dependencies": {
    "@superschematic/http-runtime": "*"
  },
  "superschematic": {
    "provider": {
      "name": "cloud-sandbox",
      "implements": "sandbox"
    }
  }
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloudSandboxDir, "src", "index.ts"), []byte(`import { defineProvider, type SandboxProvider } from '@superschematic/http-runtime/providers';

export default defineProvider({
  name: 'cloud-sandbox',
  implements: 'sandbox',
  create(): SandboxProvider {
    return {
      async start(spec) { return { id: 'cloud-' + spec.runId, startedAt: new Date() }; },
      async cancel() {},
      async status(id) { return { id, state: 'succeeded', exitCode: 0 }; },
      async cost(id) { return { id, wallSeconds: 0, cpuSeconds: 0 }; },
    };
  },
});
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Generate notes-api's types, config, and API package via tsgen, envgen,
	// apigen, and tsrestgen so the router, validators, and providers.ts match
	// real builds.
	notesSchema := &ir.Schema{
		Name: "notes-api",
		Kind: ir.SchemaKindAPI,
		Types: map[string]*ir.TypeDef{
			"Config": {
				Name:          "Config",
				Role:          ir.RoleEmbeddedStruct,
				EnvVars:       true,
				ProviderSlots: map[string]string{"SANDBOX": ir.RuntimeSandbox},
				Fields:        []*ir.FieldDef{{Name: "SANDBOX", TypeRef: ir.TypeRef{Name: "string"}}},
			},
			"PingOut": {
				Name: "PingOut",
				Role: ir.RoleAPIView,
				Fields: []*ir.FieldDef{
					{Name: "ok", Required: true, TypeRef: ir.TypeRef{Name: "bool"}},
					{Name: "sandbox", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
				},
			},
		},
		OperationSets: []*ir.OperationSet{{
			Name: "Health",
			Operations: []*ir.FieldDef{{
				Name:       "ping",
				HTTPMethod: "GET",
				RestPath:   "/ping",
				Public:     true,
				TypeRef:    ir.TypeRef{Name: "PingOut"},
			}},
		}},
	}
	tsTypesOut, err := tsgen.Generate(notesSchema, tsgen.Options{SchemaName: "notes-api", Naming: naming.Default()})
	if err != nil {
		t.Fatal(err)
	}
	if err := tsgen.WriteTypes(tsTypesOut, typesDir); err != nil {
		t.Fatal(err)
	}
	envOut, err := envgen.GenerateWithOptions(notesSchema, envgen.Options{SchemaName: "notes-api", Naming: naming.Default(), Derived: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := envgen.WriteTypeScriptConfig(envOut, typesDir); err != nil {
		t.Fatal(err)
	}
	apigenOut, err := apigen.Generate(notesSchema, apigen.Options{SchemaName: "notes-api", Provider: sessionauth.Provider{}, Naming: naming.Default()})
	if err != nil {
		t.Fatal(err)
	}
	apiOutput, err := tsrestgen.Generate(notesSchema, apigenOut, tsrestgen.Options{SchemaName: "notes-api", Naming: naming.Default()})
	if err != nil {
		t.Fatal(err)
	}
	apiOutput.HasEnvConfig = true
	if err := apiOutput.SetDeps(tsrestgen.DepsInfo{
		Providers: &tsrestgen.DepsProviders{
			Slots: []tsrestgen.DepsProviderSlot{{Slot: "SANDBOX", Interface: ir.RuntimeSandbox}},
			Packages: []tsrestgen.DepsProviderPackage{
				{Name: "cloud-sandbox", Ident: "cloudSandboxProvider", Import: "../../../../providers/cloud-sandbox", Dir: cloudSandboxDir},
				{Name: "local-sandbox", Ident: "localSandboxProvider", Import: "../../../../providers/local-sandbox", Dir: localSandboxDir},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := tsrestgen.WriteAPI(apiOutput, apiDir); err != nil {
		t.Fatal(err)
	}
	if err := envgen.WriteTypeScriptEnvConfig(envOut, apiDir); err != nil {
		t.Fatal(err)
	}

	// Implementation of notes-api that invokes the bound sandbox provider.
	if err := os.WriteFile(filepath.Join(implDir, "package.json"), []byte(`{
  "name": "@schemas/notes-api-implementation",
  "version": "0.0.0",
  "private": true,
  "type": "module",
  "main": "index.ts",
  "dependencies": {
    "@schemas/notes-api-api": "workspace:*",
    "@schemas/notes-api-types": "workspace:*",
    "@superschematic/http-runtime": "*"
  }
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(implDir, "index.ts"), []byte(`import type { Constructor } from '@schemas/notes-api-api';

export const create: Constructor = deps => ({
  health: {
    async ping() {
      const sb = await deps.providers.sandbox('SANDBOX');
      const started = await sb.start({ runId: 'r1', command: ['true'] });
      return { ok: true, sandbox: started.id };
    },
  },
});
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Plan and write the Workers server package with ONLY cloud-sandbox bound
	// on Workers (local-sandbox is unbound and must be pruned from bundle.ts).
	server, err := servergen.PlanTypeScript(servergen.TypeScriptInput{
		Stack:              "notes-stack",
		Server:             "notes-api",
		Dir:                serverDir,
		OutputRoot:         outRoot,
		RepositoryRoot:     repoRoot,
		ImplementationRoot: repoRoot,
		Paths:              paths,
		Workers:            true,
		BoundProviders: map[string][]string{
			"notes-api": {"cloud-sandbox"},
		},
		PackageDirs: map[string]string{
			"@schemas/notes-api-api":            apiDir,
			"@schemas/notes-api-implementation": implDir,
			"provider cloud-sandbox":            cloudSandboxDir,
			"provider local-sandbox":            localSandboxDir,
		},
		ProviderDirs: []string{cloudSandboxDir, localSandboxDir},
		APIs: []servergen.TypeScriptAPIInput{{
			Output:         apiOutput,
			Routes:         apigenOut,
			Config:         envOut,
			Implementation: servergen.TypeScriptImplementation{Dir: implDir, Package: "@schemas/notes-api-implementation"},
		}},
	})
	if err != nil {
		t.Fatalf("PlanTypeScript: %v", err)
	}
	if err := servergen.WriteTypeScript(server, serverDir); err != nil {
		t.Fatalf("WriteTypeScript: %v", err)
	}

	// Write the workspace root: cloud-sandbox and local-sandbox are discovered
	// automatically from api/notes-api/providers.ts and included as workspace members.
	if err := (tsgen.WorkspaceRoot{
		OutputRoot:     outRoot,
		RepositoryRoot: repoRoot,
		Naming:         naming.Default(),
		Paths:          paths,
	}).Write(); err != nil {
		t.Fatal(err)
	}

	run := func(dir, name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s in %s: %v\n%s", name, strings.Join(args, " "), dir, err, output)
		}
		return string(output)
	}

	install := exec.Command(bun, "install")
	install.Dir = outRoot
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, output))
	}

	// Bundle without nodejs_compat: if local-sandbox were not pruned, Bun would
	// pull node:child_process and bundle.ts would refuse it.
	run(serverDir, bun, "bundle.ts", "--check")
	bundleDir := t.TempDir()
	run(serverDir, bun, "bundle.ts", bundleDir)

	mainJS, err := os.ReadFile(filepath.Join(bundleDir, "main.js"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(mainJS, []byte("node:child_process")) || bytes.Contains(mainJS, []byte("child_process")) {
		t.Errorf("main.js bundled node:child_process from unbound local-sandbox")
	}
	if bytes.Contains(mainJS, []byte("local-sandbox")) {
		t.Errorf("main.js contains unbound local-sandbox code")
	}
	if !bytes.Contains(mainJS, []byte("cloud-sandbox")) {
		t.Errorf("main.js missing bound cloud-sandbox provider")
	}

	workerd := filepath.Join(paths.HTTPRuntimeTypeScript, "test", "workerd", "node_modules", ".bin", "workerd")
	if _, err := os.Stat(workerd); err != nil {
		testpaths.RequireOrSkipTS(t, "workerd is not installed: run bun install --frozen-lockfile in runtime/http/typescript/test/workerd")
		return
	}

	const capnp = `using Workerd = import "/workerd/workerd.capnp";

const config :Workerd.Config = (
  services = [
    (name = "good", worker = .goodWorker),
    (name = "bad", worker = .badWorker),
    (name = "tester", worker = .testerWorker),
  ],
);

const goodWorker :Workerd.Worker = (
  modules = [
    (name = "main.js", esModule = embed "main.js"),
    (name = "superscalar_wasm_bg.wasm", wasm = embed "superscalar_wasm_bg.wasm"),
  ],
  bindings = [
    (name = "SANDBOX", text = "cloud-sandbox"),
  ],
  compatibilityDate = "2026-09-15",
  compatibilityFlags = ["nodejs_als"],
);

const badWorker :Workerd.Worker = (
  modules = [
    (name = "main.js", esModule = embed "main.js"),
    (name = "superscalar_wasm_bg.wasm", wasm = embed "superscalar_wasm_bg.wasm"),
  ],
  bindings = [
    (name = "SANDBOX", text = "local-sandbox"),
  ],
  compatibilityDate = "2026-09-15",
  compatibilityFlags = ["nodejs_als"],
);

const testerWorker :Workerd.Worker = (
  modules = [(name = "tester.js", esModule = embed "tester.js")],
  bindings = [
    (name = "GOOD", service = "good"),
    (name = "BAD", service = "bad"),
  ],
  compatibilityDate = "2026-09-15",
);
`
	const testerJS = `export default {
  async test(_ctrl, env) {
    const ok = await env.GOOD.fetch('https://notes-api/api/ping');
    const okBody = await ok.text();
    if (ok.status !== 200 || !okBody.includes('cloud-r1')) {
      throw new Error('good worker failed: ' + ok.status + ' ' + okBody);
    }
    const bad = await env.BAD.fetch('https://notes-api/api/ping');
    if (bad.status !== 503) {
      throw new Error('bad worker should fail startup with 503 when SANDBOX names unbound local-sandbox, got ' + bad.status);
    }
    console.log('unbound provider pruned under workerd: cloud-sandbox ran and local-sandbox was refused at startup');
  },
};
`
	if err := os.WriteFile(filepath.Join(bundleDir, "providers.capnp"), []byte(capnp), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "tester.js"), []byte(testerJS), 0o644); err != nil {
		t.Fatal(err)
	}

	output := run(bundleDir, workerd, "test", "providers.capnp")
	if testing.Verbose() {
		t.Logf("workerd test providers.capnp:\n%s", output)
	}
	for _, want := range []string{
		"unbound provider pruned under workerd: cloud-sandbox ran and local-sandbox was refused at startup",
		"slot SANDBOX names provider local-sandbox, which the server does not link (it links cloud-sandbox)",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("workerd output missing %q:\n%s", want, output)
		}
	}
}

// TestPlanTypeScriptDockerSkipsRuntimeLinkWhenProviderDeclaresIt (#807):
// PlanTypeScript uses tsgen.PathProvidersNeedingRuntimeLink so a directory-listed
// provider whose package.json declares the configured HTTP runtime package does
// not get a redundant Dockerfile symlink, while one omitting it still does.
func TestPlanTypeScriptDockerSkipsRuntimeLinkWhenProviderDeclaresIt(t *testing.T) {
	repoRoot := t.TempDir()
	outRoot := filepath.Join(repoRoot, "schemas", "dist")
	apiDir := filepath.Join(outRoot, "api", "notes-api")
	implDir := filepath.Join(repoRoot, "typescript", "notes-api")
	serverDir := servergen.ServerDir(outRoot, "notes-stack", "notes-api")
	omitsDir := filepath.Join(repoRoot, "providers", "omits-runtime")
	depsDir := filepath.Join(repoRoot, "providers", "declares-deps")
	peerDir := filepath.Join(repoRoot, "providers", "declares-peer")
	for _, d := range []string{apiDir, implDir, serverDir, omitsDir, depsDir, peerDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(omitsDir, "package.json"), []byte(`{"name": "@ex/omits", "version": "0.0.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(depsDir, "package.json"), []byte(`{"name": "@ex/deps", "dependencies": {"@acme/http-runtime": "*"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(peerDir, "package.json"), []byte(`{"name": "@ex/peer", "peerDependencies": {"@acme/http-runtime": "*"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	names := naming.Naming{HTTPRuntimeNpmPackage: "@acme/http-runtime"}
	output := &tsrestgen.APIOutput{
		SchemaName:   "notes-api",
		PackageName:  "@schemas/notes-api-api",
		HasEnvConfig: true,
		Deps: tsrestgen.DepsInfo{
			Providers: &tsrestgen.DepsProviders{
				Slots: []tsrestgen.DepsProviderSlot{{Slot: "FILES", Interface: ir.RuntimeFiles}},
				Packages: []tsrestgen.DepsProviderPackage{
					{Name: "omits-runtime", Ident: "omitsProvider", Import: "../../../../providers/omits-runtime", Dir: omitsDir},
					{Name: "declares-deps", Ident: "depsProvider", Import: "../../../../providers/declares-deps", Dir: depsDir},
					{Name: "declares-peer", Ident: "peerProvider", Import: "../../../../providers/declares-peer", Dir: peerDir},
				},
			},
		},
	}

	s, err := servergen.PlanTypeScript(servergen.TypeScriptInput{
		Stack:              "notes-stack",
		Server:             "notes-api",
		Dir:                serverDir,
		OutputRoot:         outRoot,
		RepositoryRoot:     repoRoot,
		ImplementationRoot: repoRoot,
		Naming:             names,
		Paths:              tsFakePaths(repoRoot),
		PackageDirs: map[string]string{
			"@schemas/notes-api-api":            apiDir,
			"@schemas/notes-api-implementation": implDir,
			"provider omits-runtime":            omitsDir,
			"provider declares-deps":            depsDir,
			"provider declares-peer":            peerDir,
		},
		ProviderDirs: []string{omitsDir, depsDir, peerDir},
		APIs: []servergen.TypeScriptAPIInput{{
			Output:         output,
			Routes:         &apigen.APIOutput{SchemaName: "notes-api"},
			Config:         &envgen.ConfigOutput{SchemaName: "notes-api"},
			Implementation: servergen.TypeScriptImplementation{Dir: implDir, Package: "@schemas/notes-api-implementation"},
		}},
	})
	if err != nil {
		t.Fatalf("PlanTypeScript: %v", err)
	}
	if err := servergen.WriteTypeScript(s, serverDir); err != nil {
		t.Fatalf("WriteTypeScript: %v", err)
	}
	dockerfile, err := os.ReadFile(filepath.Join(serverDir, servergen.DockerFile))
	if err != nil {
		t.Fatal(err)
	}
	wantLink := "if [ ! -e /src/providers/omits-runtime/node_modules/@acme/http-runtime ]; then"
	if !strings.Contains(string(dockerfile), wantLink) {
		t.Errorf("Dockerfile missing link for provider omitting runtime:\n%s", dockerfile)
	}
	for _, skip := range []string{"declares-deps/node_modules/@acme/http-runtime", "declares-peer/node_modules/@acme/http-runtime"} {
		if strings.Contains(string(dockerfile), skip) {
			t.Errorf("Dockerfile unexpectedly linked provider declaring runtime (%s):\n%s", skip, dockerfile)
		}
	}
}
