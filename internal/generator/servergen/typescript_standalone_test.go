package servergen_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/servergen"
)

// TestTypeScriptServerImageHoldsTheStandalonePackages: an API with
// outputs.api.standalone (#1098) adds its standalone package to the output
// root's workspace, so the image of a TypeScript server of that root reads
// the package's manifest with the other members', and its install finds
// the workspace its lockfile pins. A root with no standalone package has
// the context it had, which the server's golden pins.
func TestTypeScriptServerImageHoldsTheStandalonePackages(t *testing.T) {
	const member = "!schemas/dist/standalone/*/package.json"
	context := func(standalone bool) []string {
		repoRoot := t.TempDir()
		f := loadTypeScriptBehaviorsFixture(t)
		if standalone {
			f.configs[tsBehaviorsServer].Outputs["api"].(map[string]any)["standalone"] = true
		}
		f.build(t, repoRoot, tsBehaviorsFakePaths(repoRoot), tsBehaviorsOrder...)
		out := filepath.Join(repoRoot, "schemas", "dist")
		if _, err := os.Stat(filepath.Join(out, "standalone", tsBehaviorsServer, "package.json")); (err == nil) != standalone {
			t.Fatalf("the standalone package with standalone %v: %v", standalone, err)
		}
		data, err := os.ReadFile(filepath.Join(servergen.ServerDir(out, tsBehaviorsStack, tsBehaviorsServer), servergen.DockerIgnoreFile))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(string(data), "\n")
	}
	if ignore := context(true); !slices.Contains(ignore, member) {
		t.Errorf("the build context has no %s:\n%s", member, strings.Join(ignore, "\n"))
	}
	if ignore := context(false); slices.Contains(ignore, member) {
		t.Errorf("the build context of a root with no standalone package has %s:\n%s", member, strings.Join(ignore, "\n"))
	}
}
