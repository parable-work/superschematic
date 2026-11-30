package generator

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// TestTypeScriptNpmProvidersEmitPackageImportAndDependencies (#608, #702):
// npm-named runtime providers import by package name in providers.ts and add
// their dependency spec to api/<svc>/package.json (rewriting relative file:
// specs against the API package directory, preserving workspace: and registry
// ranges, and refusing missing or unsupported specs). Directory-listed
// providers keep relative imports and add no extra package.json dependency.
func TestTypeScriptNpmProvidersEmitPackageImportAndDependencies(t *testing.T) {
	root := t.TempDir()
	schemasDir := filepath.Join(root, "schemas")
	outRoot := filepath.Join(schemasDir, "dist")
	fileProvDir := filepath.Join(root, "providers", "file-relay")
	dirProvDir := filepath.Join(root, "providers", "dir-channel")
	wsProvDir := filepath.Join(root, "providers", "ws-sandbox")
	nmWsLink := filepath.Join(schemasDir, "node_modules", "@acme", "ws-sandbox")
	for _, d := range []string{fileProvDir, dirProvDir, wsProvDir, filepath.Dir(nmWsLink)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(wsProvDir, nmWsLink); err != nil {
		t.Fatal(err)
	}

	makeRun := func(providers []*ir.RuntimeProvider) run {
		schema := &ir.Schema{
			Name: "notes-api",
			Kind: ir.SchemaKindAPI,
			Types: map[string]*ir.TypeDef{
				"Config": {
					Name:          "Config",
					EnvVars:       true,
					ProviderSlots: map[string]string{"SMS": ir.RuntimeChannel},
					Fields:        []*ir.FieldDef{{Name: "SMS", TypeRef: ir.TypeRef{Name: "string"}}},
				},
			},
			Providers: providers,
		}
		cfg := &schemaconfig.SchemaConfig{Name: "notes-api", Kind: ir.SchemaKindAPI}
		return run{
			GenerateContext: registry.GenerateContext{
				Schema: schema,
				Config: cfg,
				Options: registry.Options{
					OutputRoot: outRoot,
					Naming:     naming.Default(),
				},
			},
		}
	}

	r := makeRun([]*ir.RuntimeProvider{
		{
			Name:       "reg-relay",
			Implements: ir.RuntimeChannel,
			Package:    "@acme/reg-relay",
			Npm:        "@acme/reg-relay",
			NpmSpec:    "^2.1.0",
			NpmSpecDir: schemasDir,
		},
		{
			Name:       "file-relay",
			Implements: ir.RuntimeChannel,
			Package:    "@acme/file-relay",
			Npm:        "@acme/file-relay",
			NpmSpec:    "file:../providers/file-relay",
			NpmSpecDir: schemasDir,
		},
		{
			Name:       "ws-sandbox",
			Implements: ir.RuntimeSandbox,
			Package:    "@acme/ws-sandbox",
			Npm:        "@acme/ws-sandbox",
			NpmSpec:    "workspace:*",
			NpmSpecDir: schemasDir,
			Dir:        nmWsLink,
		},
		{
			Name:       "dir-channel",
			Implements: ir.RuntimeChannel,
			Package:    "@acme/dir-channel",
			Dir:        dirProvDir,
		},
	})

	depsProviders, err := r.typeScriptProviders()
	if err != nil {
		t.Fatalf("typeScriptProviders: %v", err)
	}

	apiDir := APIDir(outRoot, "notes-api")
	output := &tsrestgen.APIOutput{
		SchemaName:     "notes-api",
		PackageName:    "@schemas/notes-api-api",
		TypesPackage:   "@schemas/notes-api-types",
		RuntimePackage: naming.Default().HTTPRuntimeNpmPackage,
		ScalarPackage:  naming.Default().ScalarNpmPackage,
		HonoVersion:    tsrestgen.HonoVersion,
		TSVersion:      tsrestgen.TypeScriptVersion,
		HasEnvConfig:   true,
	}
	if err := output.SetDeps(tsrestgen.DepsInfo{Providers: depsProviders}); err != nil {
		t.Fatal(err)
	}
	if err := tsrestgen.WriteAPI(output, apiDir); err != nil {
		t.Fatal(err)
	}

	providersSrc, err := os.ReadFile(filepath.Join(apiDir, tsrestgen.ProvidersFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"import regRelayProvider from '@acme/reg-relay';",
		"import fileRelayProvider from '@acme/file-relay';",
		"import wsSandboxProvider from '@acme/ws-sandbox';",
		"import dirChannelProvider from '../../../../providers/dir-channel';",
	} {
		if !strings.Contains(string(providersSrc), want) {
			t.Errorf("providers.ts missing %q:\n%s", want, providersSrc)
		}
	}

	pkgData, err := os.ReadFile(filepath.Join(apiDir, "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pkg struct {
		Dependencies map[string]string `json:"dependencies"`
	}
	if err := json.Unmarshal(pkgData, &pkg); err != nil {
		t.Fatalf("package.json parse: %v\n%s", err, pkgData)
	}
	if got := pkg.Dependencies["@acme/reg-relay"]; got != "^2.1.0" {
		t.Errorf("reg-relay dep = %q, want ^2.1.0", got)
	}
	if got := pkg.Dependencies["@acme/file-relay"]; got != "file:../../../../providers/file-relay" {
		t.Errorf("file-relay dep = %q, want file:../../../../providers/file-relay", got)
	}
	if got := pkg.Dependencies["@acme/ws-sandbox"]; got != "workspace:*" {
		t.Errorf("ws-sandbox dep = %q, want workspace:*", got)
	}
	if _, ok := pkg.Dependencies["@acme/dir-channel"]; ok {
		t.Errorf("directory-listed provider must not be added to package.json dependencies: %v", pkg.Dependencies)
	}

	// Verify workspace: symlink target was resolved outside node_modules for Docker/workspace wiring.
	var wsPkg *tsrestgen.DepsProviderPackage
	for i := range depsProviders.Packages {
		if depsProviders.Packages[i].Name == "ws-sandbox" {
			wsPkg = &depsProviders.Packages[i]
		}
	}
	wantReal, _ := filepath.EvalSymlinks(wsProvDir)
	if wsPkg == nil || wsPkg.Dir != wantReal {
		t.Errorf("ws-sandbox resolved Dir = %+v, want %q", wsPkg, wantReal)
	}

	// Refusals: missing spec, unsupported protocols, and missing file: target.
	for name, tc := range map[string]struct {
		provider *ir.RuntimeProvider
		want     string
	}{
		"missing spec": {
			&ir.RuntimeProvider{Name: "p", Implements: ir.RuntimeChannel, Package: "@acme/p", Npm: "@acme/p"},
			"no enclosing package.json declares in dependencies",
		},
		"link protocol": {
			&ir.RuntimeProvider{Name: "p", Implements: ir.RuntimeChannel, Package: "@acme/p", Npm: "@acme/p", NpmSpec: "link:../p", NpmSpecDir: schemasDir},
			"cannot be resolved in the generated API package's workspace",
		},
		"catalog protocol": {
			&ir.RuntimeProvider{Name: "p", Implements: ir.RuntimeChannel, Package: "@acme/p", Npm: "@acme/p", NpmSpec: "catalog:", NpmSpecDir: schemasDir},
			"cannot be resolved in the generated API package's workspace",
		},
		"missing file target": {
			&ir.RuntimeProvider{Name: "p", Implements: ir.RuntimeChannel, Package: "@acme/p", Npm: "@acme/p", NpmSpec: "file:../providers/absent", NpmSpecDir: schemasDir},
			"cannot be read",
		},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := makeRun([]*ir.RuntimeProvider{tc.provider}).typeScriptProviders(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("typeScriptProviders() = %v, want error containing %q", err, tc.want)
			}
		})
	}
}
