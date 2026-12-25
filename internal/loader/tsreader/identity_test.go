package tsreader

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPackageIndexIgnoresBundledLibsEvenWhenCwdHasPackageJSON(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"@acme/schemas-workspace"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	idx := newPackageIndex()
	if got := idx.nameForFile("bundled:///libs/lib.es5.d.ts"); got != "" {
		t.Fatalf("nameForFile(bundled:///libs/lib.es5.d.ts) = %q, want empty string", got)
	}
	realFile := filepath.Join(dir, "src", "types.schema.ts")
	if got := idx.nameForFile(realFile); got != "@acme/schemas-workspace" {
		t.Fatalf("nameForFile(%q) = %q, want @acme/schemas-workspace", realFile, got)
	}
}
