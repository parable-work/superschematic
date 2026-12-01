package tsgen

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
)

func TestPathProvidersNeedingRuntimeLink(t *testing.T) {
	root := t.TempDir()
	noManifest := filepath.Join(root, "no-manifest")
	if err := os.MkdirAll(noManifest, 0o755); err != nil {
		t.Fatal(err)
	}
	omits := filepath.Join(root, "omits")
	writePackageJSON(t, omits, `{"name": "@ex/omits", "version": "0.0.0"}`)
	badJSON := filepath.Join(root, "bad-json")
	writePackageJSON(t, badJSON, `{not json`)
	inDeps := filepath.Join(root, "in-deps")
	writePackageJSON(t, inDeps, `{"name": "@ex/in-deps", "dependencies": {"@superschematic/http-runtime": "*"}}`)
	inDev := filepath.Join(root, "in-dev")
	writePackageJSON(t, inDev, `{"name": "@ex/in-dev", "devDependencies": {"@superschematic/http-runtime": "*"}}`)
	inPeer := filepath.Join(root, "in-peer")
	writePackageJSON(t, inPeer, `{"name": "@ex/in-peer", "peerDependencies": {"@superschematic/http-runtime": "*"}}`)
	inOpt := filepath.Join(root, "in-opt")
	writePackageJSON(t, inOpt, `{"name": "@ex/in-opt", "optionalDependencies": {"@superschematic/http-runtime": "*"}}`)
	customDecl := filepath.Join(root, "custom-decl")
	writePackageJSON(t, customDecl, `{"name": "@ex/custom-decl", "peerDependencies": {"@acme/http-runtime": "*"}}`)

	alias := filepath.Join(root, "omits-alias")
	if err := os.Symlink(omits, alias); err != nil {
		t.Fatal(err)
	}

	got, err := PathProvidersNeedingRuntimeLink([]string{
		noManifest, omits, alias, badJSON, inDeps, inDev, inPeer, inOpt, customDecl,
	}, "")
	if err != nil {
		t.Fatalf("PathProvidersNeedingRuntimeLink: %v", err)
	}
	want := []string{noManifest, omits, badJSON, customDecl}
	if !slices.Equal(got, want) {
		t.Fatalf("default runtime: got %v, want %v", got, want)
	}

	gotCustom, err := PathProvidersNeedingRuntimeLink([]string{omits, inDeps, customDecl}, "@acme/http-runtime")
	if err != nil {
		t.Fatalf("PathProvidersNeedingRuntimeLink custom: %v", err)
	}
	wantCustom := []string{omits, inDeps}
	if !slices.Equal(gotCustom, wantCustom) {
		t.Fatalf("custom runtime: got %v, want %v", gotCustom, wantCustom)
	}
}

func TestWorkspaceHTTPRuntimePackage(t *testing.T) {
	t.Run("default when absent", func(t *testing.T) {
		got, err := WorkspaceHTTPRuntimePackage(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if got != naming.Default().HTTPRuntimeNpmPackage {
			t.Fatalf("got %q, want %q", got, naming.Default().HTTPRuntimeNpmPackage)
		}
	})

	t.Run("custom single-line import", func(t *testing.T) {
		out := t.TempDir()
		apiDir := filepath.Join(out, "api", "notes-api")
		if err := os.MkdirAll(apiDir, 0o755); err != nil {
			t.Fatal(err)
		}
		src := "import { providersFrom } from '@acme/http-runtime/providers';\n"
		if err := os.WriteFile(filepath.Join(apiDir, "providers.ts"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := WorkspaceHTTPRuntimePackage(out)
		if err != nil {
			t.Fatal(err)
		}
		if got != "@acme/http-runtime" {
			t.Fatalf("got %q, want @acme/http-runtime", got)
		}
	})

	t.Run("custom multi-line caller-keys import", func(t *testing.T) {
		out := t.TempDir()
		apiDir := filepath.Join(out, "api", "notes-api")
		if err := os.MkdirAll(apiDir, 0o755); err != nil {
			t.Fatal(err)
		}
		src := "import {\n  extensionAuthenticator,\n  providersFrom,\n} from 'acme-runtime/providers';\n"
		if err := os.WriteFile(filepath.Join(apiDir, "providers.ts"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := WorkspaceHTTPRuntimePackage(out)
		if err != nil {
			t.Fatal(err)
		}
		if got != "acme-runtime" {
			t.Fatalf("got %q, want acme-runtime", got)
		}
	})
}

func TestLinkWorkspaceProviderRuntime(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(root, "project", "schemas", "dist")
	apiDir := filepath.Join(out, "api", "notes-api")
	serverDir := filepath.Join(out, "server", "notes-stack", "notes-api")
	installedRuntime := filepath.Join(out, "node_modules", ".bun", "runtime", "node_modules", "@acme", "http-runtime")
	for _, d := range []string{apiDir, serverDir, installedRuntime} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Simulate Bun's isolated symlink from server node_modules to the workspace copy.
	serverScope := filepath.Join(serverDir, "node_modules", "@acme")
	if err := os.MkdirAll(serverScope, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(installedRuntime, filepath.Join(serverScope, "http-runtime")); err != nil {
		t.Fatal(err)
	}

	// External path providers outside project/.
	providersRoot := filepath.Join(root, "external-providers")
	unlinked := filepath.Join(providersRoot, "text-preview")
	stale := filepath.Join(providersRoot, "stale-provider")
	realDir := filepath.Join(providersRoot, "real-dir-provider")
	declared := filepath.Join(providersRoot, "declared-provider")

	writePackageJSON(t, unlinked, `{"name": "@ex/text-preview", "version": "0.0.0"}`)
	writePackageJSON(t, stale, `{"name": "@ex/stale-provider", "version": "0.0.0"}`)
	writePackageJSON(t, realDir, `{"name": "@ex/real-dir-provider", "version": "0.0.0"}`)
	writePackageJSON(t, declared, `{"name": "@ex/declared-provider", "version": "0.0.0", "peerDependencies": {"@acme/http-runtime": "*"}}`)

	// Broken symlink in stale-provider must be replaced cleanly.
	staleDest := filepath.Join(stale, "node_modules", "@acme", "http-runtime")
	if err := os.MkdirAll(filepath.Dir(staleDest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "does-not-exist"), staleDest); err != nil {
		t.Fatal(err)
	}

	// Real installed directory in real-dir-provider must not be clobbered.
	realDest := filepath.Join(realDir, "node_modules", "@acme", "http-runtime")
	if err := os.MkdirAll(realDest, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(realDest, "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	rel := func(dir string) string {
		r, err := filepath.Rel(apiDir, dir)
		if err != nil {
			t.Fatal(err)
		}
		return filepath.ToSlash(r)
	}
	providersTS := strings.Join([]string{
		"import { providersFrom } from '@acme/http-runtime/providers';",
		"import textPreviewProvider from '" + rel(unlinked) + "';",
		"import staleProvider from '" + rel(stale) + "';",
		"import realDirProvider from '" + rel(realDir) + "';",
		"import declaredProvider from '" + rel(declared) + "';",
		"export { providersFrom, textPreviewProvider, staleProvider, realDirProvider, declaredProvider };",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(apiDir, "providers.ts"), []byte(providersTS), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := LinkWorkspaceProviderRuntime(out); err != nil {
		t.Fatalf("LinkWorkspaceProviderRuntime: %v", err)
	}

	for _, dir := range []string{unlinked, stale} {
		dest := filepath.Join(dir, "node_modules", "@acme", "http-runtime")
		info, err := os.Lstat(dest)
		if err != nil {
			t.Fatalf("%s: Lstat: %v", dir, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s: %s is not a symlink", dir, dest)
		}
		resolved, err := filepath.EvalSymlinks(dest)
		if err != nil {
			t.Fatalf("%s: EvalSymlinks: %v", dir, err)
		}
		if naming.PhysicalPath(resolved) != naming.PhysicalPath(installedRuntime) {
			t.Errorf("%s: symlink resolved to %s, want %s", dir, resolved, installedRuntime)
		}
	}

	// Real directory was preserved without clobbering.
	info, err := os.Lstat(realDest)
	if err != nil {
		t.Fatalf("realDest Lstat: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		t.Errorf("realDest became %v, want untouched real directory", info.Mode())
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "keep" {
		t.Errorf("realDest sentinel = %q (%v), want keep", data, err)
	}

	// Provider that declares @acme/http-runtime was skipped.
	declaredDest := filepath.Join(declared, "node_modules", "@acme", "http-runtime")
	if _, err := os.Lstat(declaredDest); err == nil {
		t.Errorf("declared provider unexpectedly got fallback symlink at %s", declaredDest)
	}

	// Calling again is idempotent.
	if err := LinkWorkspaceProviderRuntime(out); err != nil {
		t.Fatalf("second LinkWorkspaceProviderRuntime: %v", err)
	}
}

func TestLinkWorkspaceProviderRuntimeErrorsWhenRuntimeMissing(t *testing.T) {
	root := t.TempDir()
	out := filepath.Join(root, "dist")
	apiDir := filepath.Join(out, "api", "notes-api")
	providerDir := filepath.Join(root, "providers", "text-preview")
	if err := os.MkdirAll(apiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writePackageJSON(t, providerDir, `{"name": "@ex/text-preview", "version": "0.0.0"}`)
	rel, err := filepath.Rel(apiDir, providerDir)
	if err != nil {
		t.Fatal(err)
	}
	providersTS := "import { providersFrom } from '@superschematic/http-runtime/providers';\nimport p from '" + filepath.ToSlash(rel) + "';\nexport { providersFrom, p };\n"
	if err := os.WriteFile(filepath.Join(apiDir, "providers.ts"), []byte(providersTS), 0o644); err != nil {
		t.Fatal(err)
	}
	err = LinkWorkspaceProviderRuntime(out)
	if err == nil || !strings.Contains(err.Error(), "installed @superschematic/http-runtime not found") {
		t.Fatalf("got %v, want missing installed runtime error", err)
	}
}
