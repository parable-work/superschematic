package servergen

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestAppCratesProbeAlreadyIncludedCratesForTopcoat(t *testing.T) {
	root := t.TempDir()
	mirrors := []*RustMirror{{App: "Desk", Service: "shop", Source: root}}
	rel := func(dir string) (string, bool) {
		name, err := filepath.Rel(root, dir)
		return name, err == nil && filepath.IsLocal(name)
	}
	for dir, cargo := range map[string]string{
		"covered": `[dependencies]
helper = { path = "../extra" }
`,
		"extra": `[build-dependencies]
tc = { package = "topcoat", version = "1" }
`,
		"local": `[dependencies]
cycle = { path = "." }
`,
	} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, dir, RustManifestFile), []byte(cargo), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	plan := RustDocker{Include: []string{"covered"}}
	source := []byte(`[dependencies]
covered = { path = "covered" }
local = { path = "local" }
missing = { path = "missing" }
[dev-dependencies]
outside = { path = ".." }
`)
	if why, err := plan.planAppCrates(source, mirrors, rel); err != nil || why != "" {
		t.Fatalf("plan: %s, %v", why, err)
	}
	if !plan.TopcoatAssets || !slices.Equal(plan.Include, []string{"covered", "local"}) {
		t.Fatalf("assets = %v, includes = %v", plan.TopcoatAssets, plan.Include)
	}
	outside := []byte("[dependencies]\noutside = { path = \"..\" }\n")
	if why, err := plan.planAppCrates(outside, mirrors, rel); err != nil || !strings.Contains(why, "outside the repository root") {
		t.Fatalf("outside dependency: %s, %v", why, err)
	}
}
