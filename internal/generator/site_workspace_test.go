package generator

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/sitegen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	ir "github.com/parable-work/superschematic/ir"
)

// TestASiteScaffoldNamesTheDefaultOutputRoot: a site's package is the
// project's, so the workspace its scaffold declares names the packages of
// the project's default output root, and the checkouts [paths] names, from
// the package, also when the build that writes it is into another root
// (#1050). That root's mirror of the site declares none.
func TestASiteScaffoldNamesTheDefaultOutputRoot(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	out := filepath.Join(t.TempDir(), "out")
	schema := ir.NewSchema("shop-web", ir.SchemaKindSite)
	if _, err := Run(schema, &schemaconfig.SchemaConfig{Name: "shop-web", Kind: ir.SchemaKindSite}, Options{
		OutputRoot:     out,
		SchemasRoot:    filepath.Join(repo, "schemas"),
		RepositoryRoot: repo,
		Naming:         naming.Default(),
		Paths:          naming.LocalPaths{ScalarTypeScript: filepath.Join(repo, "vendor", "superscalar")},
	}); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join(repo, "web", "shop-web", "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `  "packageManager": "bun@` + servergen.BunVersion + `",
  "workspaces": [
    "../../schemas/dist/types/typescript/*",
    "../../schemas/dist/sdk/typescript/*",
    "../../schemas/dist/ui/typescript/*"
  ],
  "overrides": {
    "superscalar": "file:../../vendor/superscalar"
  },
`; !strings.Contains(string(manifest), want) {
		t.Errorf("package.json:\n%s\nlacks\n%s", manifest, want)
	}
	mirror, err := os.ReadFile(filepath.Join(servergen.MirrorDir(out, "shop-web"), "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(mirror), "schemas/dist") {
		t.Errorf("the mirror in %s names the default output root:\n%s", out, mirror)
	}
}

// TestTheExampleSitesInstallAsAScaffoldDoes: each example's site has the
// package manager, the workspace, the overrides and the bunfig.toml a
// scaffold of it would have today, so `bun add` and the shadcn CLI work in
// it (#1050). The build does not write those files again, so a change to
// an example's [paths], or to the Bun release tools.env pins, is made here
// by hand.
func TestTheExampleSitesInstallAsAScaffoldDoes(t *testing.T) {
	examples, err := filepath.Abs("../../examples")
	if err != nil {
		t.Fatal(err)
	}
	configs, err := filepath.Glob(filepath.Join(examples, "*", "web", "*", sitegen.ConfigFile))
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) < 4 {
		t.Fatalf("found %d example sites: %q", len(configs), configs)
	}
	read := func(file string) []byte {
		t.Helper()
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	// installs is what a package.json says of how Bun installs in its
	// directory.
	installs := func(file string) string {
		t.Helper()
		var manifest struct {
			PackageManager string            `json:"packageManager"`
			Workspaces     []string          `json:"workspaces"`
			Overrides      map[string]string `json:"overrides"`
		}
		if err := json.Unmarshal(read(file), &manifest); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		out, err := json.MarshalIndent(manifest, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	for _, config := range configs {
		dir := filepath.Dir(config)
		example := filepath.Dir(filepath.Dir(dir))
		t.Run(fmt.Sprintf("%s/%s", filepath.Base(example), filepath.Base(dir)), func(t *testing.T) {
			schemas := filepath.Join(example, "schemas")
			names, err := naming.Load(schemas)
			if err != nil {
				t.Fatal(err)
			}
			site, err := sitegen.Of(&ir.Schema{Name: filepath.Base(dir), Kind: ir.SchemaKindSite}, names, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			ws, err := tsgen.NewSiteWorkspace(dir, tsgen.DefaultOutputRoot(schemas), names, names.LocalPaths(example))
			if err != nil {
				t.Fatal(err)
			}
			site.Workspace = sitegen.Workspace{SiteWorkspace: ws, BunVersion: servergen.BunVersion}
			scaffold := filepath.Join(t.TempDir(), "site")
			if _, err := site.Write(scaffold); err != nil {
				t.Fatal(err)
			}
			if got, want := installs(filepath.Join(dir, "package.json")), installs(filepath.Join(scaffold, "package.json")); got != want {
				t.Errorf("package.json installs as\n%s\na scaffold's as\n%s", got, want)
			}
			if got, want := read(filepath.Join(dir, sitegen.BunConfigFile)), read(filepath.Join(scaffold, sitegen.BunConfigFile)); string(got) != string(want) {
				t.Errorf("%s is\n%s\na scaffold's is\n%s", sitegen.BunConfigFile, got, want)
			}
		})
	}
}
