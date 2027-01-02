package local_test

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/stack/local"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// The directories stack dev --watch watches (sources.go).

// sourcesOf are the directories of f's sources, each with what it is
// copied by, and its files, relative to the fixture's root.
func sourcesOf(t *testing.T, f *fixture, mirrors map[string]local.Mirror) map[string][]string {
	t.Helper()
	root := filepath.Dir(f.schemasRoot)
	f.req.RepositoryRoot = root
	sources, err := f.prov.Sources(f.req, mirrors)
	if err != nil {
		t.Fatal(err)
	}
	rel := func(path string) string {
		r, err := filepath.Rel(root, path)
		if err != nil {
			t.Fatal(err)
		}
		return filepath.ToSlash(r)
	}
	out := map[string][]string{}
	for _, s := range sources {
		name := rel(s.Dir)
		if s.CopiedBy != "" {
			name += " copied by " + s.CopiedBy + " to " + rel(s.CopiedTo)
		}
		out[name] = []string{}
		s.Files(func(path string, _ fs.FileInfo) { out[name] = append(out[name], rel(path)) })
	}
	return out
}

func wantSources(t *testing.T, got, want map[string][]string) {
	t.Helper()
	for dir, files := range want {
		if have, ok := got[dir]; !ok || !slices.Equal(have, files) {
			t.Errorf("source %s holds %v (found %v), want %v", dir, have, ok, files)
		}
	}
	for dir := range got {
		if _, ok := want[dir]; !ok {
			t.Errorf("source %s, which nothing is built from", dir)
		}
	}
}

// TestSourcesOfGoModules: a Go entrypoint's sources are the directories
// its go.mod replaces modules with, wherever they are, without the
// generated modules under the output root; a test, a dependency Go
// does not build from there and another module's files are no source.
func TestSourcesOfGoModules(t *testing.T) {
	f := newFixture(t, "Dev")
	root := filepath.Dir(f.schemasRoot)
	module := filepath.Join(f.req.OutputRoot, local.ModulePath(f.env.Stack, "shop-api"))
	shared := filepath.Join(root, "shared")
	writeSource(t, filepath.Join(module, "go.mod"), fmt.Sprintf(`module server

replace (
	example.com/impl => ../../../../implementations/shop-api
	example.com/shared v0.0.0 => %s
	example.com/generated => ../../../api/shop-api
	example.com/fork => example.com/other v1.0.0
)
`, shared))
	for _, file := range []string{
		"implementations/shop-api/go.mod", "implementations/shop-api/go.sum", "implementations/shop-api/service.go",
		"implementations/shop-api/service_test.go", "implementations/shop-api/store/query.sql", "implementations/shop-api/notes.md",
		"implementations/shop-api/testdata/case.go", "implementations/shop-api/.git/config.go", "implementations/shop-api/nested/go.mod",
		"implementations/shop-api/nested/nested.go", "implementations/shop-api/node_modules/x/x.go", "shared/shared.go", "dist/api/shop-api/api.go",
	} {
		writeSource(t, filepath.Join(root, filepath.FromSlash(file)), "x")
	}
	wantSources(t, sourcesOf(t, f, nil), map[string][]string{
		"implementations/shop-api": {"implementations/shop-api/go.mod", "implementations/shop-api/go.sum", "implementations/shop-api/service.go", "implementations/shop-api/store/query.sql"},
		"shared":                   {"shared/shared.go"},
	})
}

// TestSourcesLeaveOutWhatASiteBuilds: one Go module at the repository's root
// holds the implementations and a site's package, whose pages are files a
// module may embed. The ones the site's build writes are no source of any,
// where its package is built, or a copy of it, or left to its dev server.
func TestSourcesLeaveOutWhatASiteBuilds(t *testing.T) {
	for _, output := range []string{"dist", "build/client"} {
		t.Run(output, func(t *testing.T) {
			services := stacktest.SiteShop()
			services[len(services)-1].Site.Output = output
			f := newFixtureWith(t, stacktest.WithSite(shop()), services, "Dev")
			root := filepath.Dir(f.schemasRoot)
			mirror := filepath.Join(f.req.OutputRoot, "impl", "shop-web")
			writeSource(t, filepath.Join(f.req.OutputRoot, local.ModulePath(f.env.Stack, "shop-api"), "go.mod"), "module server\n\nreplace example.com/shop => ../../../../\n")
			for file, content := range map[string]string{
				"go.mod": "x", "implementations/shop-api/service.go": "x", "emails/welcome.html": "x",
				"web/shop-web/package.json":                `{"name": "shop-web"}`,
				"web/shop-web/index.html":                  "x",
				"web/shop-web/" + output + "/index.html":   "x",
				"dist/impl/shop-web/package.json":          `{"name": "shop-web"}`,
				"dist/impl/shop-web/" + output + "/a.html": "x",
			} {
				writeSource(t, filepath.Join(root, filepath.FromSlash(file)), content)
			}
			module := []string{"emails/welcome.html", "go.mod", "implementations/shop-api/service.go", "web/shop-web/index.html"}
			page := []string{"web/shop-web/index.html", "web/shop-web/package.json"}
			wantSources(t, sourcesOf(t, f, nil), map[string][]string{".": module, "web/shop-web": page})

			f.env.Resources.Resource("shop-web.site").Properties["dev"] = map[string]any{"command": "dev", "port": 1234}
			wantSources(t, sourcesOf(t, f, nil), map[string][]string{".": module})

			writeSource(t, filepath.Join(f.req.OutputRoot, "package.json"), `{"name": "workspace", "workspaces": ["impl/*"]}`)
			wantSources(t, sourcesOf(t, f, map[string]local.Mirror{mirror: {Dir: filepath.Join(root, "web", "shop-web"), Service: "shop-web"}}), map[string][]string{
				".": module,
				"web/shop-web copied by shop-web to dist/impl/shop-web": page,
			})
		})
	}
}

// TestSourcesOfCrates: a Rust entrypoint's sources are the crates it
// depends on by path, and theirs, one a workspace names for its members
// included. The crates of a mirror are its original's, which the mirroring
// service's build copies.
func TestSourcesOfCrates(t *testing.T) {
	f := newFixtureWith(t, rustStack(), rustShop(), "Dev")
	root := filepath.Dir(f.schemasRoot)
	f.writeCrate(t, "shop-api", `[package]
name = "server"
[dependencies]
axum = "0.8"
shop-api-impl = { path = "../../../impl/shop-api" }
generated = { path = "../../../api/shop-api" }
`)
	mirror := filepath.Join(f.req.OutputRoot, "impl", "shop-api")
	writeSource(t, filepath.Join(mirror, "Cargo.toml"), "[package]\nname = \"impl\"\n[dependencies]\nmoney = { path = \"../../../crates/money\" }\n")
	for file, content := range map[string]string{
		"rust/shop-api/Cargo.toml":              "[package]\nname = \"impl\"",
		"rust/shop-api/src/lib.rs":              "x",
		"rust/shop-api/tests/it.rs":             "x",
		"rust/shop-api/target/CACHEDIR.TAG":     "x",
		"rust/shop-api/target/debug/impl.d":     "x",
		"rust/shop-api/assets/app.css":          "x",
		"crates/Cargo.toml":                     "[workspace]\nmembers = [\"*\"]\n[workspace.dependencies]\nround = { path = \"round\" }\nserde = \"1\"\n",
		"crates/money/Cargo.toml":               "[package]\nname = \"money\"\n[target.'cfg(unix)'.dependencies]\nround = { workspace = true }\nserde = { workspace = true }\n[dev-dependencies]\nfixtures = { path = \"../fixtures\" }\n",
		"crates/money/src/lib.rs":               "x",
		"crates/round/Cargo.toml":               "[package]\nname = \"round\"",
		"crates/fixtures/Cargo.toml":            "[package]\nname = \"fixtures\"",
		"dist/api/shop-api/Cargo.toml":          "[package]\nname = \"generated\"",
		"dist/impl/shop-api/src/copied_over.rs": "x",
	} {
		writeSource(t, filepath.Join(root, filepath.FromSlash(file)), content)
	}
	mirrors := map[string]local.Mirror{mirror: {Dir: filepath.Join(root, "rust", "shop-api"), Service: "rust-stack"}}
	wantSources(t, sourcesOf(t, f, mirrors), map[string][]string{
		"rust/shop-api copied by rust-stack to dist/impl/shop-api": {"rust/shop-api/Cargo.toml", "rust/shop-api/assets/app.css", "rust/shop-api/src/lib.rs"},
		"crates/money": {"crates/money/Cargo.toml", "crates/money/src/lib.rs"},
		"crates/round": {"crates/round/Cargo.toml"},
	})
}

// TestSourcesOfPackages: a TypeScript entrypoint's sources, and a built
// site's, are the packages of the output root's workspace it depends on,
// and the ones a package.json or the workspace's overrides name by path. A
// site that runs its dev server is none, unless the output root builds it
// from a mirror.
func TestSourcesOfPackages(t *testing.T) {
	s := stacktest.WithSite(storefront())
	services := stacktest.SiteShop()
	f := newFixtureWith(t, s, services, "Dev")
	root := filepath.Dir(f.schemasRoot)
	for file, content := range map[string]string{
		"dist/package.json": `{"name": "workspace", "workspaces": ["server/*/*", "api/*", "../typescript/*", "../web/*", "!../typescript/left-out"],
  "overrides": {"@acme/rules": "file:../rules"}}`,
		"dist/" + local.ModulePath(f.env.Stack, "shop-storefront") + "/package.json": `{"name": "server", "dependencies": {"@acme/storefront": "workspace:*", "@acme/client": "workspace:*"}}`,
		"dist/api/client/package.json":                      `{"name": "@acme/client", "dependencies": {"@acme/rules": "*"}}`,
		"typescript/shop-storefront/package.json":           `{"name": "@acme/storefront", "dependencies": {"hono": "4", "@acme/left-out": "*", "@acme/near": "file:../../near"}}`,
		"typescript/shop-storefront/src/index.ts":           "x",
		"typescript/shop-storefront/src/index.test.ts":      "x",
		"typescript/shop-storefront/src/__tests__/a.ts":     "x",
		"typescript/shop-storefront/node_modules/hono/a.js": "x",
		"typescript/shop-storefront/dist/index.js":          "x",
		"typescript/shop-storefront/dev.sqlite-wal":         "x",
		"typescript/left-out/package.json":                  `{"name": "@acme/left-out"}`,
		"typescript/unused/package.json":                    `{"name": "@acme/unused"}`,
		"near/package.json":                                 `{"name": "@acme/near"}`,
		"rules/package.json":                                `{"name": "@acme/rules"}`,
		"rules/index.ts":                                    "x",
		"web/shop-web/package.json":                         `{"name": "shop-web", "dependencies": {"@acme/client": "workspace:*"}}`,
		"web/shop-web/index.html":                           "x",
		"web/shop-web/dist/index.html":                      "x",
	} {
		writeSource(t, filepath.Join(root, filepath.FromSlash(file)), content)
	}
	want := map[string][]string{
		"typescript/shop-storefront": {"typescript/shop-storefront/package.json", "typescript/shop-storefront/src/index.ts"},
		"near":                       {"near/package.json"},
		"rules":                      {"rules/index.ts", "rules/package.json"},
		"web/shop-web":               {"web/shop-web/index.html", "web/shop-web/package.json"},
	}
	wantSources(t, sourcesOf(t, f, nil), want)

	for _, res := range f.env.Resources.Resources {
		if res.ID == "shop-web.site" {
			res.Properties["dev"] = map[string]any{"command": "dev", "port": 1234}
		}
	}
	delete(want, "web/shop-web")
	wantSources(t, sourcesOf(t, f, nil), want)

	// An output root that lists its mirrors runs the dev server in one.
	writeSource(t, filepath.Join(f.req.OutputRoot, "package.json"), `{"name": "workspace", "workspaces": ["server/*/*", "api/*", "impl/*"], "overrides": {"@acme/rules": "file:../rules"}}`)
	mirrors := map[string]local.Mirror{}
	for dir, service := range map[string]string{"typescript/shop-storefront": "storefront-stack", "web/shop-web": "shop-web"} {
		mirror := filepath.Join(f.req.OutputRoot, "impl", service)
		mirrors[mirror] = local.Mirror{Dir: filepath.Join(root, filepath.FromSlash(dir)), Service: service}
		name := strings.ReplaceAll(filepath.Base(dir), "shop-storefront", "@acme/storefront")
		writeSource(t, filepath.Join(mirror, "package.json"), `{"name": "`+name+`"}`)
	}
	wantSources(t, sourcesOf(t, f, mirrors), map[string][]string{
		"typescript/shop-storefront copied by storefront-stack to dist/impl/storefront-stack": want["typescript/shop-storefront"],
		"web/shop-web copied by shop-web to dist/impl/shop-web":                               {"web/shop-web/index.html", "web/shop-web/package.json"},
		"rules": want["rules"],
	})
}
