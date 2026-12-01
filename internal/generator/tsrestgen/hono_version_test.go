package tsrestgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// TestTheNamingFileNamesTheHonoVersion: the API package's package.json and
// README name the Hono the core is checked against, and the naming file's
// typescript.hono_version in its place when it is set.
func TestTheNamingFileNamesTheHonoVersion(t *testing.T) {
	apiSchema, dbSchema := loadFixtureAPI(t)
	files := func(n naming.Naming) (manifest, readme string) {
		t.Helper()
		output, err := Generate(apiSchema, extractEndpoints(t, apiSchema, dbSchema), Options{
			SchemaName:   "fixture-api",
			Dependencies: map[string]*ir.Schema{"fixture-db": dbSchema},
			Naming:       n,
			Clock:        fixedClock,
		})
		if err != nil {
			t.Fatalf("generate: %v", err)
		}
		dir := t.TempDir()
		if err := WriteAPI(output, dir); err != nil {
			t.Fatalf("write api: %v", err)
		}
		read := func(name string) string {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
		return read("package.json"), read("README.md")
	}

	// A peer dependency and a development dependency.
	manifest, readme := files(naming.Naming{})
	if strings.Count(manifest, `"hono": "`+HonoVersion+`"`) != 2 || !strings.Contains(readme, "Hono "+HonoVersion+".") {
		t.Errorf("the package does not name the core's Hono %s:\n%s", HonoVersion, manifest)
	}

	const pinned = "4.99.1"
	manifest, readme = files(naming.Naming{TypeScript: naming.TypeScriptConfig{HonoVersion: pinned}})
	if strings.Count(manifest, `"hono": "`+pinned+`"`) != 2 || strings.Contains(manifest, HonoVersion) {
		t.Errorf("package.json does not name Hono %s alone:\n%s", pinned, manifest)
	}
	if !strings.Contains(readme, "Hono "+pinned+".") || strings.Contains(readme, HonoVersion) {
		t.Errorf("README.md does not name Hono %s alone:\n%s", pinned, readme)
	}
}
