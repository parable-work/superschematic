package servergen

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestTypeScriptWorkspaceProviderSnapshot(t *testing.T) {
	in := TypeScriptInput{OutputRoot: t.TempDir()}
	var current, next TypeScriptWorkspace
	if err := current.inspect(in); err != nil {
		t.Fatal(err)
	}

	api := filepath.Join(in.OutputRoot, "api", "app")
	provider := filepath.Join(api, "provider")
	if err := os.MkdirAll(provider, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(provider, TypeScriptPackageFile), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(api, "providers.ts"), []byte("import provider from './provider';\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := current.inspect(in); err != nil {
		t.Fatal(err)
	}
	if len(current.providers) != 0 {
		t.Fatal("re-scanned providers while planning a stack")
	}
	if err := next.inspect(in); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(next.providers, []string{provider}) {
		t.Fatalf("next build found providers %q, want %q", next.providers, provider)
	}
}
