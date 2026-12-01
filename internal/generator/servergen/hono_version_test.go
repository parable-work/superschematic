package servergen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
)

// TestATypeScriptServerNamesTheNamingFilesHono: a TypeScript server's
// package.json depends on the Hono the core is checked against, and on the
// naming file's typescript.hono_version in its place when it is set, the
// version its API package names.
func TestATypeScriptServerNamesTheNamingFilesHono(t *testing.T) {
	repoRoot := t.TempDir()
	out := filepath.Join(repoRoot, "schemas", "dist")
	manifest := func(n naming.Naming) (dependency, file string) {
		t.Helper()
		in := tsMirrorInput(repoRoot, out, filepath.Join(repoRoot, "ts", "svc"))
		in.Naming = n
		s, err := servergen.PlanTypeScript(in)
		if err != nil {
			t.Fatalf("PlanTypeScript: %v", err)
		}
		for _, dep := range s.Dependencies {
			if dep.Name == "hono" {
				dependency = dep.Spec
			}
		}
		dir := t.TempDir()
		if err := servergen.WriteTypeScript(s, dir); err != nil {
			t.Fatalf("WriteTypeScript: %v", err)
		}
		data, err := os.ReadFile(filepath.Join(dir, servergen.TypeScriptPackageFile))
		if err != nil {
			t.Fatal(err)
		}
		return dependency, string(data)
	}

	dependency, file := manifest(naming.Default())
	if dependency != tsrestgen.HonoVersion || !strings.Contains(file, `"hono": "`+tsrestgen.HonoVersion+`"`) {
		t.Errorf("the server depends on Hono %q, want the core's %s:\n%s", dependency, tsrestgen.HonoVersion, file)
	}

	const pinned = "4.99.1"
	n := naming.Default()
	n.TypeScript.HonoVersion = pinned
	dependency, file = manifest(n)
	if dependency != pinned || !strings.Contains(file, `"hono": "`+pinned+`"`) || strings.Contains(file, tsrestgen.HonoVersion) {
		t.Errorf("the server depends on Hono %q, want %s alone:\n%s", dependency, pinned, file)
	}
}
