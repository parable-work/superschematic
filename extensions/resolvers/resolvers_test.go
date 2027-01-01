package resolvers_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/generator"

	"github.com/parable-work/superschematic/registry"

	"github.com/parable-work/superschematic/extensions/resolvers"
)

// commit is a commit's tracked files in memory, as a resolver reads one.
// It counts what is read, and refuses a file over its limit as a tree
// over git does.
type commit struct {
	files   map[string]string
	entries []registry.TaskTreeEntry
	read    []string
}

func newCommit(files map[string]string) *commit {
	c := &commit{files: files}
	for name := range files {
		c.entries = append(c.entries, registry.TaskTreeEntry{Path: name, Mode: "100644", ID: name})
	}
	sort.Slice(c.entries, func(i, j int) bool { return c.entries[i].Path < c.entries[j].Path })
	return c
}

func (c *commit) Entries() []registry.TaskTreeEntry { return c.entries }

func (c *commit) Entry(name string) (registry.TaskTreeEntry, bool) {
	if _, ok := c.files[name]; !ok {
		return registry.TaskTreeEntry{}, false
	}
	return registry.TaskTreeEntry{Path: name, Mode: "100644", ID: name}, true
}

func (c *commit) Read(name string) ([]byte, error) {
	data, ok := c.files[name]
	if !ok {
		return nil, fmt.Errorf("%s is not a tracked file of the commit", name)
	}
	c.read = append(c.read, name)
	return []byte(data), nil
}

// resolve runs the registered resolver of a kind on a commit, the spec
// held to the resolver's schema first, as the plan holds it.
func resolve(t *testing.T, files map[string]string, kind, spec string) (registry.TaskResolution, error) {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), resolvers.Extension{})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	resolver, ok := reg.TaskResolver(kind)
	if !ok || resolver.Extension != resolvers.Name {
		t.Fatalf("resolver %s: %+v, %v", kind, resolver, ok)
	}
	if err := reg.CheckTaskInput(kind, json.RawMessage(spec)); err != nil {
		return registry.TaskResolution{}, err
	}
	res, err := resolver.Resolve(registry.TaskResolveRequest{Tree: newCommit(files), Task: "task", Spec: json.RawMessage(spec)})
	sort.Strings(res.Paths)
	return res, err
}

func mustResolve(t *testing.T, files map[string]string, kind, spec string) registry.TaskResolution {
	t.Helper()
	res, err := resolve(t, files, kind, spec)
	if err != nil {
		t.Fatalf("%s %s: %v", kind, spec, err)
	}
	return res
}

func wantPaths(t *testing.T, res registry.TaskResolution, want ...string) {
	t.Helper()
	sort.Strings(want)
	if !reflect.DeepEqual(res.Paths, want) {
		t.Fatalf("paths:\n got  %v\n want %v", res.Paths, want)
	}
}

func wantGenerated(t *testing.T, res registry.TaskResolution, want ...registry.TaskGeneratedPath) {
	t.Helper()
	if len(res.Generated) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(res.Generated, want) {
		t.Fatalf("generated:\n got  %v\n want %v", res.Generated, want)
	}
}

func wantError(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("want an error holding %q, got %v", want, err)
	}
}

func TestTheExtensionRegistersItsFourKinds(t *testing.T) {
	reg, err := generator.Assemble(registry.DefaultNaming(), resolvers.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	// The core's two, and the extension's four.
	if got := strings.Join(reg.TaskResolvers(), ","); got != "go-module,image,js-package,path,rust-crate,schema" {
		t.Fatalf("resolvers = %s", got)
	}
	unitResolvers := reg.TaskUnitResolvers()
	for _, kind := range []string{resolvers.GoModule, resolvers.RustCrate, resolvers.JSPackage, resolvers.Image} {
		if !contains(unitResolvers, kind) {
			t.Errorf("TaskUnitResolvers() = %v, missing %s", unitResolvers, kind)
		}
	}
	for kind, spec := range map[string]string{
		resolvers.GoModule:  `{"dir":"go","tags":["x"]}`,
		resolvers.RustCrate: `{}`,
		resolvers.JSPackage: `{"dir":""}`,
		resolvers.Image:     `{"context":"."}`,
	} {
		if err := reg.CheckTaskInput(kind, json.RawMessage(spec)); err == nil {
			t.Errorf("%s takes the spec %s", kind, spec)
		}
	}
	// UnitsSpec accepts valid over.spec values and refuses invalid ones.
	for _, tc := range []struct {
		kind string
		spec string
	}{
		{resolvers.GoModule, ""},
		{resolvers.GoModule, "null"},
		{resolvers.GoModule, `{}`},
		{resolvers.GoModule, `{"dir":"go"}`},
		{resolvers.RustCrate, ""},
		{resolvers.RustCrate, `{}`},
		{resolvers.RustCrate, `{"dir":"crates"}`},
		{resolvers.JSPackage, ""},
		{resolvers.JSPackage, `{}`},
		{resolvers.JSPackage, `{"dir":"web"}`},
		{resolvers.JSPackage, `{"workspace":"schemas/dist"}`},
		{resolvers.JSPackage, `{"dir":"typescript","workspace":"schemas/dist"}`},
		{resolvers.Image, `{"paths":["docker/*.Dockerfile"]}`},
		{resolvers.Image, `{"paths":["**/Dockerfile"],"context":"."}`},
	} {
		if err := reg.CheckTaskUnits(tc.kind, json.RawMessage(tc.spec)); err != nil {
			t.Errorf("CheckTaskUnits(%s, %q) = %v, want nil", tc.kind, tc.spec, err)
		}
	}
	for _, tc := range []struct {
		kind string
		spec string
	}{
		{resolvers.GoModule, `{"dir":""}`},
		{resolvers.GoModule, `{"dir":"go","extra":true}`},
		{resolvers.RustCrate, `{"dir":""}`},
		{resolvers.RustCrate, `{"root":"crates"}`},
		{resolvers.JSPackage, `{"dir":""}`},
		{resolvers.JSPackage, `{"workspace":""}`},
		{resolvers.JSPackage, `{"dir":"web","extra":true}`},
		{resolvers.Image, ""},
		{resolvers.Image, `{}`},
		{resolvers.Image, `{"paths":[]}`},
		{resolvers.Image, `{"paths":[""]}`},
		{resolvers.Image, `{"context":"."}`},
		{resolvers.Image, `{"paths":["docker/*.Dockerfile"],"context":""}`},
		{resolvers.Image, `{"paths":["docker/*.Dockerfile"],"extra":true}`},
	} {
		if err := reg.CheckTaskUnits(tc.kind, json.RawMessage(tc.spec)); err == nil {
			t.Errorf("CheckTaskUnits(%s, %q) = nil, want error", tc.kind, tc.spec)
		}
	}
}

func goFiles() map[string]string {
	return map[string]string{
		"go.work":     "go 1.27\n\nuse (\n\t./go/api\n\t./go/lib\n\t./go/tools\n\t./schemas/dist/types/go/shop-db\n)\n",
		"go.work.sum": "sum\n",
		"README.md":   "# shop\n",
		"go/api/go.mod": `module example.com/shop/api

go 1.27

require (
	example.com/shop/lib v0.0.0
	example.com/shop/orm v0.0.0
	github.com/google/uuid v1.6.0
)

replace example.com/shop/orm => ../../schemas/dist/orm/shop-db
replace github.com/google/uuid => github.com/google/uuid v1.5.0
`,
		"go/api/go.sum":               "sums\n",
		"go/api/main.go":              "package main\n",
		"go/api/internal/h/h.go":      "package h\n",
		"go/api/testdata/golden.json": "{}\n",
		"go/api/tools/go.mod":         "module example.com/shop/api/tools\n",
		"go/api/tools/gen.go":         "package main\n",
		"go/lib/go.mod":               "module example.com/shop/lib\n\ngo 1.27\n\nrequire example.com/shop/base v0.0.0\n\nreplace example.com/shop/base => ../base\n",
		"go/lib/lib.go":               "package lib\n",
		"go/base/go.mod":              "module example.com/shop/base\n",
		"go/base/base.go":             "package base\n",
		"go/tools/go.mod":             "module example.com/shop/tools\n",
		"go/tools/tool.go":            "package main\n",
	}
}

// TestGoModule: a module is its own files without the modules nested in
// it, the modules its replaces point at, and the modules of its workspace
// it requires. What the commit does not hold is generated.
func TestGoModule(t *testing.T) {
	res := mustResolve(t, goFiles(), resolvers.GoModule, `{"dir":"go/api"}`)
	wantPaths(t, res,
		"go.work", "go.work.sum",
		"go/api/go.mod", "go/api/go.sum", "go/api/main.go", "go/api/internal/h/h.go", "go/api/testdata/golden.json",
		// The workspace uses go/lib, which go/api requires, and go/lib's
		// replace points at go/base.
		"go/lib/go.mod", "go/lib/lib.go",
		"go/base/go.mod", "go/base/base.go",
	)
	wantGenerated(t, res,
		// The ORM module a replace points at, and the types module the
		// workspace uses, are a build's.
		registry.TaskGeneratedPath{Path: "schemas/dist/orm/shop-db", From: "go/api/go.mod"},
		registry.TaskGeneratedPath{Path: "schemas/dist/types/go/shop-db", From: "go.work"},
	)

	// A module the workspace uses and nothing requires is not the
	// module's, and neither is a nested module's parent.
	res = mustResolve(t, goFiles(), resolvers.GoModule, `{"dir":"go/api/tools"}`)
	wantPaths(t, res, "go.work", "go.work.sum", "go/api/tools/go.mod", "go/api/tools/gen.go")

	// With no workspace, a module is itself and what it replaces.
	files := goFiles()
	delete(files, "go.work")
	delete(files, "go.work.sum")
	res = mustResolve(t, files, resolvers.GoModule, `{"dir":"go/lib"}`)
	wantPaths(t, res, "go/lib/go.mod", "go/lib/lib.go", "go/base/go.mod", "go/base/base.go")
	wantGenerated(t, res)

	// The repository's root is a module's directory too.
	res = mustResolve(t, map[string]string{"go.mod": "module example.com/root\n", "main.go": "package main\n", "sub/go.mod": "module example.com/root/sub\n", "sub/x.go": "package sub\n"}, resolvers.GoModule, `{"dir":"."}`)
	wantPaths(t, res, "go.mod", "main.go")

	_, err := resolve(t, goFiles(), resolvers.GoModule, `{"dir":"go"}`)
	wantError(t, err, "the commit holds no Go module at go: no tracked go/go.mod")
	_, err = resolve(t, goFiles(), resolvers.GoModule, `{"dir":"../other"}`)
	wantError(t, err, `"../other" is outside the repository`)
	files = goFiles()
	files["go/lib/go.mod"] = "module example.com/shop/lib\n\nreplace example.com/x => ../../../x\n"
	_, err = resolve(t, files, resolvers.GoModule, `{"dir":"go/lib"}`)
	wantError(t, err, `go/lib/go.mod names "../../../x", which is outside the repository`)
	files["go/lib/go.mod"] = "module example.com/shop/lib\n\nrequire (\n"
	_, err = resolve(t, files, resolvers.GoModule, `{"dir":"go/lib"}`)
	wantError(t, err, "go/lib/go.mod:")
}

func cargoFiles() map[string]string {
	return map[string]string{
		"Cargo.toml": `[workspace]
members = ["crates/*", "tools/gen", "schemas/dist/rust/*"]
exclude = ["crates/scratch"]

[workspace.dependencies]
shop-model = { path = "crates/model" }
serde = "1"

[patch.crates-io]
tokio = { path = "vendor/tokio" }
`,
		"Cargo.lock":          "lock\n",
		".cargo/config.toml":  "[build]\n",
		"rust-toolchain.toml": "[toolchain]\n",
		"crates/api/Cargo.toml": `[package]
name = "shop-api"

[dependencies]
shop-model = { workspace = true }
serde = { workspace = true }
shop-types = { path = "../../schemas/dist/rust/shop-types" }

[dev-dependencies]
shop-testkit = { path = "../testkit" }

[target.'cfg(unix)'.dependencies]
shop-unix = { path = "../unix" }
`,
		"crates/api/src/lib.rs":         "\n",
		"crates/api/.cargo/config.toml": "[env]\n",
		"crates/api/fuzz/Cargo.toml":    "[package]\nname = \"fuzz\"\n",
		"crates/api/fuzz/src/main.rs":   "\n",
		"crates/model/Cargo.toml":       "[package]\nname = \"shop-model\"\n\n[build-dependencies]\nshop-build = { path = \"../build\" }\n",
		"crates/model/src/lib.rs":       "\n",
		"crates/build/Cargo.toml":       "[package]\nname = \"shop-build\"\n",
		"crates/build/src/lib.rs":       "\n",
		"crates/testkit/Cargo.toml":     "[package]\nname = \"shop-testkit\"\n",
		"crates/testkit/src/lib.rs":     "\n",
		"crates/unix/Cargo.toml":        "[package]\nname = \"shop-unix\"\n",
		"crates/unix/src/lib.rs":        "\n",
		"crates/unrelated/Cargo.toml":   "[package]\nname = \"unrelated\"\n",
		"crates/unrelated/src/lib.rs":   "\n",
		"crates/scratch/Cargo.toml":     "[package]\nname = \"scratch\"\n",
		"vendor/tokio/Cargo.toml":       "[package]\nname = \"tokio\"\n",
		"vendor/tokio/src/lib.rs":       "\n",
		"standalone/Cargo.toml":         "[package]\nname = \"standalone\"\nworkspace = \"../missing\"\n",
		"standalone/src/main.rs":        "\n",
	}
}

// TestRustCrate: a crate is its own files without the crates nested in
// it, each crate its dependency tables name by a path, its workspace's
// manifest, lockfile, patches, and sibling member manifests (without sibling
// source files), and the cargo configuration above it.
func TestRustCrate(t *testing.T) {
	res := mustResolve(t, cargoFiles(), resolvers.RustCrate, `{"dir":"crates/api"}`)
	wantPaths(t, res,
		"Cargo.toml", "Cargo.lock", ".cargo/config.toml", "rust-toolchain.toml",
		"crates/api/Cargo.toml", "crates/api/src/lib.rs", "crates/api/.cargo/config.toml",
		// workspace = true reads the workspace's path; model's build
		// dependency follows.
		"crates/model/Cargo.toml", "crates/model/src/lib.rs",
		"crates/build/Cargo.toml", "crates/build/src/lib.rs",
		"crates/testkit/Cargo.toml", "crates/testkit/src/lib.rs",
		"crates/unix/Cargo.toml", "crates/unix/src/lib.rs",
		// Sibling workspace members' manifests are read by Cargo when
		// loading the workspace, without their source trees.
		"crates/unrelated/Cargo.toml",
		// The workspace patches tokio for every member.
		"vendor/tokio/Cargo.toml", "vendor/tokio/src/lib.rs",
	)
	wantGenerated(t, res,
		registry.TaskGeneratedPath{Path: "schemas/dist/rust/shop-types", From: "crates/api/Cargo.toml"},
		registry.TaskGeneratedPath{Path: "tools/gen", From: "Cargo.toml", Access: registry.TaskCargoManifest},
	)

	// The workspace itself is every member, without what it excludes,
	// and the directory of a member pattern that names no tracked crate.
	res = mustResolve(t, cargoFiles(), resolvers.RustCrate, `{"dir":"."}`)
	for _, want := range []string{"crates/unrelated/src/lib.rs", "crates/api/src/lib.rs", "vendor/tokio/src/lib.rs", "Cargo.lock"} {
		if !contains(res.Paths, want) {
			t.Errorf("the workspace lacks %s", want)
		}
	}
	for _, not := range []string{"crates/scratch/Cargo.toml", "crates/api/fuzz/src/main.rs", "standalone/src/main.rs"} {
		if contains(res.Paths, not) {
			t.Errorf("the workspace holds %s", not)
		}
	}
	wantGenerated(t, res,
		registry.TaskGeneratedPath{Path: "schemas/dist/rust", From: "Cargo.toml"},
		registry.TaskGeneratedPath{Path: "schemas/dist/rust/shop-types", From: "crates/api/Cargo.toml"},
		registry.TaskGeneratedPath{Path: "tools/gen", From: "Cargo.toml"},
	)

	// A member may sit beside the workspace's directory, not under it.
	res = mustResolve(t, map[string]string{
		"engine/rust/Cargo.toml":         "[workspace]\nmembers = [\"core\", \"../../commerce/rust\"]\n",
		"engine/rust/core/Cargo.toml":    "[package]\nname = \"core\"\n",
		"engine/rust/core/src/lib.rs":    "\n",
		"commerce/rust/Cargo.toml":       "[package]\nname = \"commerce\"\n",
		"commerce/rust/src/lib.rs":       "\n",
		"commerce/rust/tests/it.rs":      "\n",
		"commerce/typescript/index.ts":   "\n",
		"engine/typescript/package.json": "{}\n",
	}, resolvers.RustCrate, `{"dir":"engine/rust"}`)
	wantPaths(t, res, "engine/rust/Cargo.toml", "engine/rust/core/Cargo.toml", "engine/rust/core/src/lib.rs", "commerce/rust/Cargo.toml", "commerce/rust/src/lib.rs", "commerce/rust/tests/it.rs")
	wantGenerated(t, res)

	// A crate whose workspace the commit does not hold says so.
	res = mustResolve(t, cargoFiles(), resolvers.RustCrate, `{"dir":"standalone"}`)
	wantGenerated(t, res, registry.TaskGeneratedPath{Path: "missing", From: "standalone/Cargo.toml"})

	_, err := resolve(t, cargoFiles(), resolvers.RustCrate, `{"dir":"crates"}`)
	wantError(t, err, "the commit holds no Rust crate at crates: no tracked crates/Cargo.toml")
	files := cargoFiles()
	files["crates/unix/Cargo.toml"] = "[package\n"
	_, err = resolve(t, files, resolvers.RustCrate, `{"dir":"crates/api"}`)
	wantError(t, err, "crates/unix/Cargo.toml:")
}

func jsFiles() map[string]string {
	return map[string]string{
		"package.json":       `{"name": "shop", "private": true, "workspaces": ["web/*", "packages/**", "schemas/dist/types/typescript/*", "!web/legacy"]}`,
		"bun.lock":           "{}\n",
		".npmrc":             "registry=https://registry.npmjs.org\n",
		"tsconfig.base.json": "{\n  // the base every package extends\n  \"compilerOptions\": { \"strict\": true, },\n}\n",
		"web/shop/package.json": `{
  "name": "@acme/web-shop",
  "dependencies": {"@acme/ui": "workspace:*", "@acme/shop-api-types": "*", "react": "^19.0.0", "@acme/icons": "file:../../vendor/icons"},
  "devDependencies": {"@acme/eslint-config": "workspace:^", "@acme/tarball": "file:../../vendor/tarball.tgz"}
}`,
		"web/shop/tsconfig.json":              `{"extends": ["../../tsconfig.base.json", "@tsconfig/vite"], /* app */ "include": ["src"]}`,
		"web/shop/src/app.ts":                 "\n",
		"web/shop/fixtures/pkg/package.json":  `{"name": "fixture"}`,
		"web/legacy/package.json":             `{"name": "@acme/legacy"}`,
		"packages/ui/package.json":            `{"name": "@acme/ui", "dependencies": {"@acme/tokens": "workspace:*"}}`,
		"packages/ui/src/button.ts":           "\n",
		"packages/ui/tokens/package.json":     `{"name": "@acme/tokens"}`,
		"packages/ui/tokens/tokens.ts":        "\n",
		"packages/eslint-config/package.json": `{"name": "@acme/eslint-config"}`,
		"packages/eslint-config/index.js":     "\n",
		"packages/unrelated/package.json":     `{"name": "@acme/unrelated"}`,
		"vendor/icons/package.json":           `{"name": "@acme/icons"}`,
		"vendor/icons/index.js":               "\n",
		"vendor/tarball.tgz":                  "bytes\n",
		"standalone/package.json":             `{"name": "standalone", "dependencies": {"left-pad": "*", "@acme/gen": "file:../gen/pkg"}}`,
		"standalone/index.js":                 "\n",
	}
}

// TestJSPackage: a package is its own files without the workspace
// members nested in it, the members it depends on by name, the packages
// it names by a path, the workspace root's manifests and lockfiles, and
// the tsconfigs it extends.
func TestJSPackage(t *testing.T) {
	res := mustResolve(t, jsFiles(), resolvers.JSPackage, `{"dir":"web/shop"}`)
	wantPaths(t, res,
		"package.json", "bun.lock", ".npmrc", "tsconfig.base.json",
		// A fixture's package.json is no member, so it is the package's.
		"web/shop/package.json", "web/shop/tsconfig.json", "web/shop/src/app.ts", "web/shop/fixtures/pkg/package.json",
		// @acme/ui by name, without the member nested in it, which it
		// depends on by name too.
		"packages/ui/package.json", "packages/ui/src/button.ts",
		"packages/ui/tokens/package.json", "packages/ui/tokens/tokens.ts",
		"packages/eslint-config/package.json", "packages/eslint-config/index.js",
		"vendor/icons/package.json", "vendor/icons/index.js",
		"vendor/tarball.tgz",
	)
	// @acme/shop-api-types is no tracked member and its version is one a
	// workspace answers: the member pattern that names no tracked package
	// is where it would be.
	wantGenerated(t, res, registry.TaskGeneratedPath{Path: "schemas/dist/types/typescript", From: "package.json"})

	// A package in no workspace: its own files, and a path the commit
	// does not hold. A `*` with no workspace is the registry's.
	files := jsFiles()
	delete(files, "package.json")
	res = mustResolve(t, files, resolvers.JSPackage, `{"dir":"standalone"}`)
	wantPaths(t, res, "standalone/package.json", "standalone/index.js")
	wantGenerated(t, res, registry.TaskGeneratedPath{Path: "gen/pkg", From: "standalone/package.json"})

	// A pnpm workspace is declared in its own file.
	files = map[string]string{
		"pnpm-workspace.yaml":   "packages:\n  - 'apps/*'\n  - 'libs/*'\n",
		"pnpm-lock.yaml":        "lock\n",
		"package.json":          `{"name": "root"}`,
		"apps/web/package.json": `{"name": "web", "dependencies": {"lib": "workspace:*"}}`,
		"libs/lib/package.json": `{"name": "lib"}`,
		"libs/lib/index.ts":     "\n",
	}
	res = mustResolve(t, files, resolvers.JSPackage, `{"dir":"apps/web"}`)
	wantPaths(t, res, "pnpm-workspace.yaml", "pnpm-lock.yaml", "package.json", "apps/web/package.json", "libs/lib/package.json", "libs/lib/index.ts")

	// A workspace dependency no member has, in a workspace whose every
	// pattern names tracked packages, is a slip.
	files["apps/web/package.json"] = `{"name": "web", "dependencies": {"libb": "workspace:*"}}`
	_, err := resolve(t, files, resolvers.JSPackage, `{"dir":"apps/web"}`)
	wantError(t, err, `apps/web/package.json depends on libb by "workspace:*", and no package of the workspace at . has that name`)

	// A workspace dependency of a package in no tracked workspace: the
	// workspace's root is a file a build writes, and the error says so.
	files = jsFiles()
	delete(files, "package.json")
	_, err = resolve(t, files, resolvers.JSPackage, `{"dir":"web/shop"}`)
	wantError(t, err, `web/shop/package.json depends on @acme/eslint-config by "workspace:^", and the commit holds no workspace above it`)

	// The workspace root is a package too, without its members.
	res = mustResolve(t, jsFiles(), resolvers.JSPackage, `{"dir":"."}`)
	if contains(res.Paths, "packages/unrelated/package.json") || contains(res.Paths, "web/shop/src/app.ts") {
		t.Errorf("the root package holds a member: %v", res.Paths)
	}
	if !contains(res.Paths, "web/legacy/package.json") || !contains(res.Paths, "vendor/icons/index.js") {
		t.Errorf("the root package lacks what is no member: %v", res.Paths)
	}

	_, err = resolve(t, jsFiles(), resolvers.JSPackage, `{"dir":"web"}`)
	wantError(t, err, "the commit holds no JS package at web: no tracked web/package.json")
	files = jsFiles()
	files["web/shop/tsconfig.json"] = `{"extends": "../../tsconfig.build.json"}`
	res = mustResolve(t, files, resolvers.JSPackage, `{"dir":"web/shop"}`)
	if !contains(generatedPaths(res), "tsconfig.build.json") {
		t.Errorf("a tsconfig the commit does not hold is generated: %v", res.Generated)
	}
}

func imageFiles() map[string]string {
	return map[string]string{
		"docker/api.Dockerfile": `# syntax=docker/dockerfile:1
# The API's image.
FROM golang:1.27@sha256:aaaa AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY --chown=app:app go/api \
     go/lib \
     ./
COPY ["scripts/entry point.sh", "/entry.sh"]
RUN --mount=type=cache,target=/root/.cache --mount=type=bind,source=configs,target=/configs go build ./...
RUN <<EOF
COPY this/is/a/script /not/an/instruction
EOF
ADD https://example.com/tool.tgz /tmp/
ADD assets/*.png /assets/

FROM gcr.io/distroless/static@sha256:bbbb
COPY --from=build /src/api /api
COPY bin/migrate /migrate
`,
		"docker/api.Dockerfile.dockerignore": "**/*.md\n",
		".dockerignore":                      "node_modules\n",
		"go.mod":                             "module x\n",
		"go.sum":                             "\n",
		"go/api/main.go":                     "package main\n",
		"go/api/README.md":                   "# api\n",
		"go/lib/lib.go":                      "package lib\n",
		"go/other/other.go":                  "package other\n",
		"scripts/entry point.sh":             "#!/bin/sh\n",
		"scripts/other.sh":                   "#!/bin/sh\n",
		"configs/app.yaml":                   "a: 1\n",
		"assets/logo.png":                    "png\n",
		"assets/logo.svg":                    "svg\n",
		"assets/icons/small.png":             "png\n",
		"web/Dockerfile":                     "FROM node@sha256:cccc\nCOPY . .\n",
		"web/package.json":                   "{}\n",
		"web/src/app.ts":                     "\n",
		"var/Dockerfile":                     "FROM scratch\nARG DIR\nCOPY ${DIR} /app\n",
		"var/a.txt":                          "a\n",
	}
}

// TestImage: an image is its Dockerfile, its ignore files and each file
// of the context a COPY, an ADD or a bind mount names, less what the
// ignore file in effect leaves out. A source the commit does not hold is
// generated.
func TestImage(t *testing.T) {
	res := mustResolve(t, imageFiles(), resolvers.Image, `{"dockerfile":"docker/api.Dockerfile","context":"."}`)
	wantPaths(t, res,
		"docker/api.Dockerfile", "docker/api.Dockerfile.dockerignore", ".dockerignore",
		"go.mod", "go.sum",
		// The Dockerfile's own ignore file is the one in effect, and it
		// leaves the README out.
		"go/api/main.go", "go/lib/lib.go",
		"scripts/entry point.sh",
		"configs/app.yaml",
		// A pattern matches within one directory.
		"assets/logo.png",
	)
	// The migrate binary is no tracked file: a task builds it. The copy
	// from the build stage and the URL are not the context's.
	wantGenerated(t, res, registry.TaskGeneratedPath{Path: "bin/migrate", From: "docker/api.Dockerfile"})

	// The context is the Dockerfile's directory unless the spec names
	// one, and `COPY . .` takes all of it.
	res = mustResolve(t, imageFiles(), resolvers.Image, `{"dockerfile":"web/Dockerfile"}`)
	wantPaths(t, res, "web/Dockerfile", "web/package.json", "web/src/app.ts")

	// A source that holds a variable takes the whole context.
	res = mustResolve(t, imageFiles(), resolvers.Image, `{"dockerfile":"var/Dockerfile"}`)
	wantPaths(t, res, "var/Dockerfile", "var/a.txt")

	// With no ignore file of the Dockerfile's own, the context's is the
	// one in effect: the README is back.
	files := imageFiles()
	delete(files, "docker/api.Dockerfile.dockerignore")
	res = mustResolve(t, files, resolvers.Image, `{"dockerfile":"docker/api.Dockerfile","context":"."}`)
	if !contains(res.Paths, "go/api/README.md") || contains(res.Paths, "docker/api.Dockerfile.dockerignore") {
		t.Errorf("the context's ignore file is not the one in effect: %v", res.Paths)
	}

	_, err := resolve(t, imageFiles(), resolvers.Image, `{"dockerfile":"docker/web.Dockerfile"}`)
	wantError(t, err, "the commit holds no Dockerfile at docker/web.Dockerfile")
	files = imageFiles()
	files["var/Dockerfile"] = "FROM scratch\nCOPY ../outside /app\n"
	_, err = resolve(t, files, resolvers.Image, `{"dockerfile":"var/Dockerfile","context":"."}`)
	wantError(t, err, `var/Dockerfile names "../outside", which is outside the repository`)
}

// TestImageIgnoreFile: the ignore file's lines are read as Docker reads
// them. A pattern is from the context's root, a matched directory leaves
// out all under it, `**` crosses directories, `!` takes files back in
// and the last matching line decides.
func TestImageIgnoreFile(t *testing.T) {
	files := map[string]string{
		"app/Dockerfile": "FROM scratch\nCOPY . /app\n",
		"app/.dockerignore": strings.Join([]string{
			"# what the image never reads",
			"",
			"node_modules",
			"/dist/",
			"**/*.log",
			"docs/*",
			"!docs/keep.md",
			"*.tmp",
			"secrets/**",
			"!secrets/public/key.pem",
			"Dockerfile",
			".dockerignore",
		}, "\n") + "\n",
		"app/main.go":                  "\n",
		"app/node_modules/a/index.js":  "\n",
		"app/src/node_modules/b.js":    "\n",
		"app/dist/out.js":              "\n",
		"app/src/dist/kept.js":         "\n",
		"app/run.log":                  "\n",
		"app/src/deep/run.log":         "\n",
		"app/docs/guide.md":            "\n",
		"app/docs/keep.md":             "\n",
		"app/docs/deep/nested.md":      "\n",
		"app/scratch.tmp":              "\n",
		"app/src/scratch.tmp":          "\n",
		"app/secrets/private/key.pem":  "\n",
		"app/secrets/public/key.pem":   "\n",
		"outside/of/the/context.go":    "\n",
		"app/src/with space/readme.md": "\n",
	}
	res := mustResolve(t, files, resolvers.Image, `{"dockerfile":"app/Dockerfile"}`)
	wantPaths(t, res,
		// The Dockerfile and the ignore file are the image's whatever the
		// ignore file says of them.
		"app/Dockerfile", "app/.dockerignore",
		"app/main.go",
		// A pattern with no slash is from the root, as any other.
		"app/src/node_modules/b.js", "app/src/dist/kept.js", "app/src/scratch.tmp",
		// `docs/*` leaves out the directory under docs with all in it.
		"app/docs/keep.md",
		"app/secrets/public/key.pem",
		"app/src/with space/readme.md",
	)

	// A named source goes through the same lines.
	files["app/Dockerfile"] = "FROM scratch\nCOPY docs src/deep /app/\n"
	res = mustResolve(t, files, resolvers.Image, `{"dockerfile":"app/Dockerfile"}`)
	wantPaths(t, res, "app/Dockerfile", "app/.dockerignore", "app/docs/keep.md")

	// A pattern Docker cannot read fails the resolution.
	files["app/.dockerignore"] = "src/[\n"
	_, err := resolve(t, files, resolvers.Image, `{"dockerfile":"app/Dockerfile"}`)
	wantError(t, err, `app/.dockerignore: pattern "src/["`)
}

// TestJSPackageFollowsProjectReferences: a tsconfig's references are the
// package's too. A referenced package comes with what it depends on, a
// referenced project that is no package with the files under it, and a
// reference the commit does not hold is generated.
func TestJSPackageFollowsProjectReferences(t *testing.T) {
	files := jsFiles()
	files["web/shop/tsconfig.json"] = `{
  "extends": "../../tsconfig.base.json",
  "references": [
    {"path": "../../packages/unrelated"},
    {"path": "../../tools/codegen"},
    {"path": "../../tools/lint/tsconfig.lint.json"},
    {"path": "../../schemas/dist/types"},
  ],
}`
	files["packages/unrelated/tsconfig.json"] = `{"references": [{"path": "../../web/shop"}]}`
	files["packages/unrelated/index.ts"] = "\n"
	files["tools/codegen/tsconfig.json"] = `{"extends": "./tsconfig.shared.json"}`
	files["tools/codegen/tsconfig.shared.json"] = `{}`
	files["tools/codegen/gen.ts"] = "\n"
	files["tools/lint/tsconfig.lint.json"] = `{}`
	files["tools/lint/rules.ts"] = "\n"
	files["tools/other/x.ts"] = "\n"
	res := mustResolve(t, files, resolvers.JSPackage, `{"dir":"web/shop"}`)
	for _, want := range []string{
		"packages/unrelated/package.json", "packages/unrelated/tsconfig.json", "packages/unrelated/index.ts",
		"tools/codegen/tsconfig.json", "tools/codegen/tsconfig.shared.json", "tools/codegen/gen.ts",
		"tools/lint/tsconfig.lint.json", "tools/lint/rules.ts",
	} {
		if !contains(res.Paths, want) {
			t.Errorf("a referenced project's %s is missing: %v", want, res.Paths)
		}
	}
	if contains(res.Paths, "tools/other/x.ts") {
		t.Errorf("a project no tsconfig references is in the set: %v", res.Paths)
	}
	if !contains(generatedPaths(res), "schemas/dist/types") {
		t.Errorf("a referenced project the commit does not hold is generated: %v", res.Generated)
	}
}

// TestJSPackageReadsTheLockfile: a dependency a workspace answers and no
// tracked member has is where the lockfile resolved it. A directory the
// commit does not hold is generated, one it holds is taken, and a name
// the registry answers is neither.
func TestJSPackageReadsTheLockfile(t *testing.T) {
	// bun's text lockfile, with its trailing commas.
	files := jsFiles()
	files["web/shop/package.json"] = `{"name": "@acme/web-shop", "dependencies": {"@acme/shop-api-types": "*", "left-pad": "*", "@acme/stray": "workspace:*"}}`
	files["bun.lock"] = `{
  "lockfileVersion": 1,
  "workspaces": {
    "": { "name": "shop", },
    "schemas/dist/types/typescript/shop-api": { "name": "@acme/shop-api-types", },
    "vendor/icons": { "name": "@acme/stray", },
  },
  "packages": {
    "@acme/shop-api-types": ["@acme/shop-api-types@workspace:schemas/dist/types/typescript/shop-api"],
    "left-pad": ["left-pad@1.3.0", "", {}, "sha512-abc"],
  }
}
`
	res := mustResolve(t, files, resolvers.JSPackage, `{"dir":"web/shop"}`)
	// The exact directory, and not the pattern's: the lockfile names it.
	wantGenerated(t, res, registry.TaskGeneratedPath{Path: "schemas/dist/types/typescript/shop-api", From: "bun.lock"})
	// A member the lockfile names and the patterns do not is taken.
	if !contains(res.Paths, "vendor/icons/index.js") {
		t.Errorf("a member the lockfile resolved is missing: %v", res.Paths)
	}

	// The registry's `*` reports nothing, where the wider rule would
	// report the pattern.
	files["web/shop/package.json"] = `{"name": "@acme/web-shop", "dependencies": {"left-pad": "*"}}`
	res = mustResolve(t, files, resolvers.JSPackage, `{"dir":"web/shop"}`)
	wantGenerated(t, res)
	// A name the lockfile does not resolve falls back to the wider rule.
	files["web/shop/package.json"] = `{"name": "@acme/web-shop", "dependencies": {"right-pad": "*"}}`
	res = mustResolve(t, files, resolvers.JSPackage, `{"dir":"web/shop"}`)
	wantGenerated(t, res, registry.TaskGeneratedPath{Path: "schemas/dist/types/typescript", From: "package.json"})

	// npm links a member under node_modules.
	files = map[string]string{
		"package.json": `{"name": "root", "workspaces": ["apps/*", "gen/*"]}`,
		"package-lock.json": `{"lockfileVersion": 3, "packages": {
  "": {"name": "root"},
  "node_modules/@acme/gen-types": {"resolved": "gen/types", "link": true},
  "node_modules/left-pad": {"version": "1.3.0", "resolved": "https://registry.npmjs.org/left-pad/-/left-pad-1.3.0.tgz"},
  "node_modules/a/node_modules/left-pad": {"version": "1.0.0"}
}}`,
		"apps/web/package.json": `{"name": "web", "dependencies": {"@acme/gen-types": "*", "left-pad": "*"}}`,
	}
	res = mustResolve(t, files, resolvers.JSPackage, `{"dir":"apps/web"}`)
	wantGenerated(t, res, registry.TaskGeneratedPath{Path: "gen/types", From: "package-lock.json"})

	// pnpm resolves each importer's dependencies, a link from the
	// importer.
	files = map[string]string{
		"pnpm-workspace.yaml": "packages:\n  - 'apps/*'\n  - 'gen/*'\n",
		"pnpm-lock.yaml": `lockfileVersion: '9.0'
importers:
  .: {}
  apps/web:
    dependencies:
      '@acme/gen-types':
        specifier: workspace:*
        version: link:../../gen/types
      left-pad:
        specifier: '*'
        version: 1.3.0
`,
		"package.json":          `{"name": "root"}`,
		"apps/web/package.json": `{"name": "web", "dependencies": {"@acme/gen-types": "workspace:*", "left-pad": "*"}}`,
	}
	res = mustResolve(t, files, resolvers.JSPackage, `{"dir":"apps/web"}`)
	wantGenerated(t, res, registry.TaskGeneratedPath{Path: "gen/types", From: "pnpm-lock.yaml"})

	// A lockfile the resolver cannot read says nothing, and the wider
	// rule holds.
	files["pnpm-lock.yaml"] = "\tnot: [yaml\n"
	res = mustResolve(t, files, resolvers.JSPackage, `{"dir":"apps/web"}`)
	wantGenerated(t, res, registry.TaskGeneratedPath{Path: "gen", From: "pnpm-workspace.yaml"})

	// Yarn 2 and later resolve a member to its directory from the root,
	// under one or several descriptors, and a scoped name keeps its scope.
	files = map[string]string{
		"package.json": `{"name": "root", "workspaces": ["apps/*", "gen/*"]}`,
		"yarn.lock": `# This file is generated by running "yarn install" inside your project.

__metadata:
  version: 8
  cacheKey: 10

"@acme/gen-types@workspace:*, @acme/gen-types@workspace:gen/types":
  version: 0.0.0-use.local
  resolution: "@acme/gen-types@workspace:gen/types"
  languageName: unknown
  linkType: soft

"left-pad@npm:*":
  version: 1.3.0
  resolution: "left-pad@npm:1.3.0"
  languageName: node
  linkType: hard

"root@workspace:.":
  version: 0.0.0-use.local
  resolution: "root@workspace:."
  languageName: unknown
  linkType: soft
`,
		"apps/web/package.json": `{"name": "web", "dependencies": {"@acme/gen-types": "workspace:*", "left-pad": "*"}}`,
	}
	res = mustResolve(t, files, resolvers.JSPackage, `{"dir":"apps/web"}`)
	wantGenerated(t, res, registry.TaskGeneratedPath{Path: "gen/types", From: "yarn.lock"})

	// Yarn 1 holds no member: a name it resolves is the registry's, and
	// a name it lacks is left to the wider rule.
	files["yarn.lock"] = `# THIS IS AN AUTOGENERATED FILE. DO NOT EDIT THIS FILE DIRECTLY.
# yarn lockfile v1


"@babel/core@^7.0.0", "@babel/core@^7.1.0":
  version "7.26.0"
  resolved "https://registry.yarnpkg.com/@babel/core/-/core-7.26.0.tgz"

left-pad@*, left-pad@^1.3.0:
  version "1.3.0"
  resolved "https://registry.yarnpkg.com/left-pad/-/left-pad-1.3.0.tgz"
`
	files["apps/web/package.json"] = `{"name": "web", "dependencies": {"left-pad": "*", "@babel/core": "*"}}`
	res = mustResolve(t, files, resolvers.JSPackage, `{"dir":"apps/web"}`)
	wantGenerated(t, res)
	files["apps/web/package.json"] = `{"name": "web", "dependencies": {"left-pad": "*", "@acme/gen-types": "*"}}`
	res = mustResolve(t, files, resolvers.JSPackage, `{"dir":"apps/web"}`)
	wantGenerated(t, res, registry.TaskGeneratedPath{Path: "gen", From: "package.json"})

	// bun's binary lockfile is not read, so the wider rule holds.
	delete(files, "yarn.lock")
	files["bun.lockb"] = "#!/usr/bin/env bun\nbun-lockfile-format-v0\n\x02\x00"
	res = mustResolve(t, files, resolvers.JSPackage, `{"dir":"apps/web"}`)
	wantGenerated(t, res, registry.TaskGeneratedPath{Path: "gen", From: "package.json"})
	if !contains(res.Paths, "bun.lockb") {
		t.Errorf("the binary lockfile is the workspace's and missing: %v", res.Paths)
	}
}

// generatedRootFiles is a workspace as a generator that owns an output
// root lays it out: the root's package.json is in the output root, which
// the commit does not hold, the project's own packages are its members
// from outside it, and the project commits the lockfile.
func generatedRootFiles() map[string]string {
	return map[string]string{
		"schemas/dist/bun.lock": `{
  "lockfileVersion": 1,
  "workspaces": {
    "": { "name": "@acme/workspace", },
    "../../typescript/shop-cart": { "name": "@acme/shop-cart-implementation", },
    "../../typescript/shared": { "name": "@acme/shared", },
    "../../typescript/shared/inner": { "name": "@acme/inner", },
    "api/shop-cart": { "name": "@acme/shop-cart-api", },
    "types/typescript/shop-db": { "name": "@acme/shop-db-types", },
  },
  "packages": {
    "@acme/shop-cart-api": ["@acme/shop-cart-api@workspace:api/shop-cart"],
    "@acme/shop-cart-implementation": ["@acme/shop-cart-implementation@workspace:../../typescript/shop-cart"],
    "@acme/shop-db-types": ["@acme/shop-db-types@workspace:types/typescript/shop-db"],
    "@acme/shared": ["@acme/shared@workspace:../../typescript/shared"],
    "@acme/inner": ["@acme/inner@workspace:../../typescript/shared/inner"],
    "zod": ["zod@4.1.0", "", {}, "sha512-abc"],
  }
}
`,
		"typescript/shop-cart/package.json": `{
  "name": "@acme/shop-cart-implementation",
  "dependencies": {"@acme/shop-cart-api": "workspace:*", "@acme/shop-db-types": "workspace:*", "@acme/shared": "workspace:*", "zod": "*"}
}`,
		"typescript/shop-cart/index.ts":          "\n",
		"typescript/shared/package.json":         `{"name": "@acme/shared"}`,
		"typescript/shared/index.ts":             "\n",
		"typescript/shared/inner/package.json":   `{"name": "@acme/inner"}`,
		"typescript/shared/inner/index.ts":       "\n",
		"typescript/unrelated/package.json":      `{"name": "@acme/unrelated"}`,
		"schemas/services/shop/schema.config.ts": "\n",
	}
}

// TestJSPackageInAWorkspaceABuildWrites: the spec names the root of a
// workspace the commit does not hold. Its manifest is reported as
// generated, and its lockfile gives the members: one the commit holds is
// taken as a package, and one it does not hold is reported at its
// directory.
func TestJSPackageInAWorkspaceABuildWrites(t *testing.T) {
	spec := `{"dir":"typescript/shop-cart","workspace":"schemas/dist"}`
	res := mustResolve(t, generatedRootFiles(), resolvers.JSPackage, spec)
	wantPaths(t, res,
		"schemas/dist/bun.lock",
		"typescript/shared/index.ts", "typescript/shared/package.json",
		"typescript/shop-cart/index.ts", "typescript/shop-cart/package.json",
	)
	wantGenerated(t, res,
		registry.TaskGeneratedPath{Path: "schemas/dist/api/shop-cart", From: "schemas/dist/bun.lock"},
		registry.TaskGeneratedPath{Path: "schemas/dist/package.json", From: "the js-package input's `workspace`"},
		registry.TaskGeneratedPath{Path: "schemas/dist/types/typescript/shop-db", From: "schemas/dist/bun.lock"},
	)

	// With no `workspace`, nothing above the package declares one.
	_, err := resolve(t, generatedRootFiles(), resolvers.JSPackage, `{"dir":"typescript/shop-cart"}`)
	wantError(t, err, "Name the directory of the workspace's root in the input's `workspace`")

	// A name the lockfile does not resolve is no place to look.
	files := generatedRootFiles()
	files["typescript/shop-cart/package.json"] = `{"name": "@acme/shop-cart-implementation", "dependencies": {"@acme/new-api": "workspace:*"}}`
	_, err = resolve(t, files, resolvers.JSPackage, spec)
	wantError(t, err, "schemas/dist/bun.lock, the lockfile of the workspace at schemas/dist, resolves no member of that name")

	// A root a build writes with no lockfile says nothing of its members.
	files = generatedRootFiles()
	delete(files, "schemas/dist/bun.lock")
	_, err = resolve(t, files, resolvers.JSPackage, spec)
	wantError(t, err, "holds no lockfile of it the resolver reads (bun.lock, package-lock.json, npm-shrinkwrap.json, pnpm-lock.yaml, yarn.lock)")
	// A package with no dependency a workspace answers needs none.
	files["typescript/shop-cart/package.json"] = `{"name": "@acme/shop-cart-implementation", "dependencies": {"zod": "^4.0.0"}}`
	res = mustResolve(t, files, resolvers.JSPackage, spec)
	wantGenerated(t, res, registry.TaskGeneratedPath{Path: "schemas/dist/package.json", From: "the js-package input's `workspace`"})

	// A lockfile that does not parse is named with why.
	files = generatedRootFiles()
	files["schemas/dist/bun.lock"] = "{ not json"
	_, err = resolve(t, files, resolvers.JSPackage, spec)
	wantError(t, err, "that lockfile says nothing: schemas/dist/bun.lock:")

	// A root the commit holds is read as one found above the package,
	// wherever it sits.
	files = generatedRootFiles()
	files["schemas/dist/package.json"] = `{"name": "@acme/workspace", "workspaces": ["api/*", "types/typescript/*", "../../typescript/*"]}`
	files["schemas/dist/api/shop-cart/package.json"] = `{"name": "@acme/shop-cart-api"}`
	res = mustResolve(t, files, resolvers.JSPackage, spec)
	wantGenerated(t, res, registry.TaskGeneratedPath{Path: "schemas/dist/types/typescript/shop-db", From: "schemas/dist/bun.lock"})
	if !contains(res.Paths, "schemas/dist/package.json") || !contains(res.Paths, "schemas/dist/api/shop-cart/package.json") {
		t.Errorf("the tracked root and its member are missing: %v", res.Paths)
	}

	// A directory that declares no workspace is refused.
	files["schemas/dist/package.json"] = `{"name": "@acme/workspace"}`
	_, err = resolve(t, files, resolvers.JSPackage, spec)
	wantError(t, err, "whose package.json declares no workspace")
	_, err = resolve(t, generatedRootFiles(), resolvers.JSPackage, `{"dir":"typescript/shop-cart","workspace":"../out"}`)
	wantError(t, err, "outside the repository")
}

// TestJSPackageThatBorrowsAWorkspace: a generated site's package.json
// lists the generated packages of the workspace beside it, so that `bun
// add` works in the site (#1050). It is no root: a task over the site with
// no `workspace` is still told to name the root, whose lockfile the site
// installs from, and one that names it reads that lockfile. Discovery in
// the site's directory finds the site. A package that lists packages
// outside it beside a lockfile of its own, or one inside it, is a root,
// and so is one the spec names as the workspace.
func TestJSPackageThatBorrowsAWorkspace(t *testing.T) {
	site := func(workspaces string) map[string]string {
		files := generatedRootFiles()
		files["typescript/shop-cart/package.json"] = `{
  "name": "@acme/shop-cart-implementation",
  "workspaces": ` + workspaces + `,
  "dependencies": {"@acme/shop-cart-api": "workspace:*"}
}`
		return files
	}
	borrowed := `["../../schemas/dist/api/*", "../../schemas/dist/types/typescript/*"]`
	_, err := resolve(t, site(borrowed), resolvers.JSPackage, `{"dir":"typescript/shop-cart"}`)
	wantError(t, err, "Name the directory of the workspace's root in the input's `workspace`")
	res := mustResolve(t, site(borrowed), resolvers.JSPackage, `{"dir":"typescript/shop-cart","workspace":"schemas/dist"}`)
	wantPaths(t, res, "schemas/dist/bun.lock", "typescript/shop-cart/index.ts", "typescript/shop-cart/package.json")
	wantUnits(t, mustDiscoverUnits(t, site(borrowed), resolvers.JSPackage, `{"dir":"typescript/shop-cart","workspace":"schemas/dist"}`), []registry.TaskUnit{
		{Name: "@acme/shop-cart-implementation", Dir: "typescript/shop-cart", File: "typescript/shop-cart/package.json", Root: "typescript/shop-cart", Spec: json.RawMessage(`{"dir":"typescript/shop-cart","workspace":"schemas/dist"}`)},
	})

	locked := site(borrowed)
	locked["typescript/shop-cart/bun.lock"] = "{}"
	for name, files := range map[string]map[string]string{
		"a lockfile beside it":        locked,
		"a member inside its own dir": site(`["../../schemas/dist/api/*", "packages/*"]`),
	} {
		res, err := resolve(t, files, resolvers.JSPackage, `{"dir":"typescript/shop-cart"}`)
		if err != nil {
			t.Errorf("a package with %s is not read as a root: %v", name, err)
			continue
		}
		if !contains(generatedPaths(res), "schemas/dist/api") {
			t.Errorf("a package with %s: generated paths %v lack its workspace's", name, generatedPaths(res))
		}
	}

	// A package outside which every member sits is the workspace the spec
	// names, for an input and for discovery alike.
	files := map[string]string{
		"tools/ws/package.json":    `{"name": "@acme/ws", "workspaces": ["../../apps/*", "../../packages/*"]}`,
		"apps/api/package.json":    `{"name": "@acme/api"}`,
		"apps/web/package.json":    `{"name": "@acme/web", "dependencies": {"@acme/ui": "workspace:*"}}`,
		"packages/ui/package.json": `{"name": "@acme/ui"}`,
	}
	res = mustResolve(t, files, resolvers.JSPackage, `{"dir":"apps/web","workspace":"tools/ws"}`)
	wantPaths(t, res, "tools/ws/package.json", "apps/web/package.json", "packages/ui/package.json")
	wantUnits(t, mustDiscoverUnits(t, files, resolvers.JSPackage, `{"dir":"tools/ws","workspace":"./tools/ws"}`), []registry.TaskUnit{
		{Name: "@acme/api", Dir: "apps/api", File: "apps/api/package.json", Root: "tools/ws", Spec: json.RawMessage(`{"dir":"apps/api","workspace":"tools/ws"}`)},
		{Name: "@acme/web", Dir: "apps/web", File: "apps/web/package.json", Root: "tools/ws", Spec: json.RawMessage(`{"dir":"apps/web","workspace":"tools/ws"}`)},
		{Name: "@acme/ui", Dir: "packages/ui", File: "packages/ui/package.json", Root: "tools/ws", Spec: json.RawMessage(`{"dir":"packages/ui","workspace":"tools/ws"}`)},
	})
}

// TestJSPackageBelowAPnpmWorkspaceFile: a directory that holds a
// pnpm-workspace.yaml is a workspace's root whatever the file says and with
// no lockfile beside it: one that holds only settings, which decide how the
// package below it installs, and one whose every member sits outside it
// (#1050).
func TestJSPackageBelowAPnpmWorkspaceFile(t *testing.T) {
	res := mustResolve(t, map[string]string{
		"pnpm-workspace.yaml":   "overrides:\n  react: 19.0.0\n",
		".npmrc":                "node-linker=hoisted\n",
		"package.json":          `{"name": "root"}`,
		"apps/web/package.json": `{"name": "web"}`,
		"apps/web/index.ts":     "\n",
	}, resolvers.JSPackage, `{"dir":"apps/web"}`)
	wantPaths(t, res, "pnpm-workspace.yaml", ".npmrc", "package.json", "apps/web/package.json", "apps/web/index.ts")

	wantUnits(t, mustDiscoverUnits(t, map[string]string{
		"tools/ws/pnpm-workspace.yaml": "packages:\n  - '../../apps/*'\n",
		"tools/ws/package.json":        `{"name": "ws"}`,
		"apps/web/package.json":        `{"name": "web"}`,
	}, resolvers.JSPackage, `{"dir":"tools/ws"}`), []registry.TaskUnit{
		{Name: "web", Dir: "apps/web", File: "apps/web/package.json", Root: "tools/ws", Spec: json.RawMessage(`{"dir":"apps/web"}`)},
	})
}

// TestAResolverReadsManifestsAndNothingElse: a resolution reads the
// manifests it parses, by name, and no source file.
func TestAResolverReadsManifestsAndNothingElse(t *testing.T) {
	reg, err := generator.Assemble(registry.DefaultNaming(), resolvers.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	for kind, c := range map[string]struct {
		files map[string]string
		spec  string
	}{
		resolvers.GoModule:  {goFiles(), `{"dir":"go/api"}`},
		resolvers.RustCrate: {cargoFiles(), `{"dir":"crates/api"}`},
		resolvers.JSPackage: {jsFiles(), `{"dir":"web/shop"}`},
		resolvers.Image:     {imageFiles(), `{"dockerfile":"docker/api.Dockerfile","context":"."}`},
	} {
		tree := newCommit(c.files)
		resolver, _ := reg.TaskResolver(kind)
		first, err := resolver.Resolve(registry.TaskResolveRequest{Tree: tree, Spec: json.RawMessage(c.spec)})
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		for _, name := range tree.read {
			base := name[strings.LastIndex(name, "/")+1:]
			manifest := base == "go.mod" || base == "go.work" || base == "Cargo.toml" || base == "package.json" ||
				base == "pnpm-workspace.yaml" || strings.HasPrefix(base, "tsconfig") || strings.HasSuffix(base, "Dockerfile") ||
				base == "bun.lock" || base == "package-lock.json" || base == "pnpm-lock.yaml" || base == "yarn.lock" || strings.HasSuffix(base, ".dockerignore")
			goEmbedSource := kind == resolvers.GoModule && strings.HasSuffix(base, ".go")
			if !manifest && !goEmbedSource {
				t.Errorf("%s read %s, which is no manifest", kind, name)
			}
		}
		// One tree and one spec give one answer.
		second, err := resolver.Resolve(registry.TaskResolveRequest{Tree: newCommit(c.files), Spec: json.RawMessage(c.spec)})
		if err != nil || !reflect.DeepEqual(first, second) {
			t.Errorf("%s resolved one commit two ways: %v", kind, err)
		}
	}
}

func contains(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

func generatedPaths(res registry.TaskResolution) []string {
	var out []string
	for _, g := range res.Generated {
		out = append(out, g.Path)
	}
	return out
}

// discoverUnits runs the registered Units function of a kind on a commit,
// validating over.spec against UnitsSpec first.
func discoverUnits(t *testing.T, files map[string]string, kind, spec string) ([]registry.TaskUnit, error) {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), resolvers.Extension{})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	resolver, ok := reg.TaskResolver(kind)
	if !ok || resolver.Units == nil {
		t.Fatalf("unit resolver %s: %+v, %v", kind, resolver, ok)
	}
	if err := reg.CheckTaskUnits(kind, json.RawMessage(spec)); err != nil {
		return nil, err
	}
	return resolver.Units(registry.TaskUnitsRequest{Tree: newCommit(files), Family: "family", Spec: json.RawMessage(spec)})
}

// mustDiscoverUnits calls discoverUnits and verifies that every returned unit's
// Spec passes CheckTaskInput and resolves cleanly through Resolve.
func mustDiscoverUnits(t *testing.T, files map[string]string, kind, spec string) []registry.TaskUnit {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), resolvers.Extension{})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	resolver, ok := reg.TaskResolver(kind)
	if !ok || resolver.Units == nil {
		t.Fatalf("unit resolver %s: %+v, %v", kind, resolver, ok)
	}
	if err := reg.CheckTaskUnits(kind, json.RawMessage(spec)); err != nil {
		t.Fatalf("CheckTaskUnits(%s, %q): %v", kind, spec, err)
	}
	tree := newCommit(files)
	units, err := resolver.Units(registry.TaskUnitsRequest{Tree: tree, Family: "family", Spec: json.RawMessage(spec)})
	if err != nil {
		t.Fatalf("Units(%s, %q): %v", kind, spec, err)
	}
	for i, u := range units {
		if err := reg.CheckTaskInput(kind, u.Spec); err != nil {
			t.Fatalf("unit[%d] (%s) Spec %s failed CheckTaskInput: %v", i, u.File, u.Spec, err)
		}
		if _, err := resolver.Resolve(registry.TaskResolveRequest{Tree: tree, Task: "family/" + u.File, Spec: u.Spec}); err != nil {
			t.Fatalf("unit[%d] (%s) Spec %s failed Resolve: %v", i, u.File, u.Spec, err)
		}
	}
	return units
}

func wantUnits(t *testing.T, got, want []registry.TaskUnit) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("units:\n got  %+v\n want %+v", got, want)
	}
}

func TestUnitsGoModule(t *testing.T) {
	files := goFiles()
	files["node_modules/fake/go.mod"] = "module example.com/fake\n"
	files[".git/hooks/go.mod"] = "module example.com/git\n"

	// Default (empty) spec discovers every tracked go.mod outside node_modules and .git.
	got := mustDiscoverUnits(t, files, resolvers.GoModule, "")
	want := []registry.TaskUnit{
		{Dir: "go/api", File: "go/api/go.mod", Root: "", Nested: []string{"go/api/tools"}, Spec: json.RawMessage(`{"dir":"go/api"}`)},
		{Dir: "go/api/tools", File: "go/api/tools/go.mod", Root: "", Spec: json.RawMessage(`{"dir":"go/api/tools"}`)},
		{Dir: "go/base", File: "go/base/go.mod", Root: "", Spec: json.RawMessage(`{"dir":"go/base"}`)},
		{Dir: "go/lib", File: "go/lib/go.mod", Root: "", Spec: json.RawMessage(`{"dir":"go/lib"}`)},
		{Dir: "go/tools", File: "go/tools/go.mod", Root: "", Spec: json.RawMessage(`{"dir":"go/tools"}`)},
	}
	wantUnits(t, got, want)

	// `{}` and `{"dir":"."}` produce the same units.
	wantUnits(t, mustDiscoverUnits(t, files, resolvers.GoModule, `{}`), want)
	wantUnits(t, mustDiscoverUnits(t, files, resolvers.GoModule, `{"dir":"."}`), want)

	// Subdirectory filter sets Root and limits discovered modules.
	got = mustDiscoverUnits(t, files, resolvers.GoModule, `{"dir":"go/api"}`)
	wantUnits(t, got, []registry.TaskUnit{
		{Dir: "go/api", File: "go/api/go.mod", Root: "go/api", Nested: []string{"go/api/tools"}, Spec: json.RawMessage(`{"dir":"go/api"}`)},
		{Dir: "go/api/tools", File: "go/api/tools/go.mod", Root: "go/api", Spec: json.RawMessage(`{"dir":"go/api/tools"}`)},
	})

	// Root module with nested modules (including deeply nested, sorted).
	rootFiles := map[string]string{
		"go.mod":                  "module example.com/root\n",
		"main.go":                 "package main\n",
		"sub/go.mod":              "module example.com/root/sub\n",
		"sub/deep/go.mod":         "module example.com/root/sub/deep\n",
		"node_modules/dep/go.mod": "module example.com/ignored\n",
	}
	got = mustDiscoverUnits(t, rootFiles, resolvers.GoModule, `{}`)
	wantUnits(t, got, []registry.TaskUnit{
		{Dir: "", File: "go.mod", Root: "", Nested: []string{"sub", "sub/deep"}, Spec: json.RawMessage(`{"dir":"."}`)},
		{Dir: "sub", File: "sub/go.mod", Root: "", Nested: []string{"sub/deep"}, Spec: json.RawMessage(`{"dir":"sub"}`)},
		{Dir: "sub/deep", File: "sub/deep/go.mod", Root: "", Spec: json.RawMessage(`{"dir":"sub/deep"}`)},
	})

	_, err := discoverUnits(t, files, resolvers.GoModule, `{"dir":"../outside"}`)
	wantError(t, err, `"../outside" is outside the repository`)
}

func TestUnitsRustCrate(t *testing.T) {
	// Virtual workspace (no root [package]): enumerates members less exclude,
	// omits non-member crates (vendor/tokio, standalone, crates/api/fuzz).
	got := mustDiscoverUnits(t, cargoFiles(), resolvers.RustCrate, "")
	wantUnits(t, got, []registry.TaskUnit{
		{Name: "shop-api", Dir: "crates/api", File: "crates/api/Cargo.toml", Root: "", Nested: []string{"crates/api/fuzz"}, Spec: json.RawMessage(`{"dir":"crates/api"}`)},
		{Name: "shop-build", Dir: "crates/build", File: "crates/build/Cargo.toml", Root: "", Spec: json.RawMessage(`{"dir":"crates/build"}`)},
		{Name: "shop-model", Dir: "crates/model", File: "crates/model/Cargo.toml", Root: "", Spec: json.RawMessage(`{"dir":"crates/model"}`)},
		{Name: "shop-testkit", Dir: "crates/testkit", File: "crates/testkit/Cargo.toml", Root: "", Spec: json.RawMessage(`{"dir":"crates/testkit"}`)},
		{Name: "shop-unix", Dir: "crates/unix", File: "crates/unix/Cargo.toml", Root: "", Spec: json.RawMessage(`{"dir":"crates/unix"}`)},
		{Name: "unrelated", Dir: "crates/unrelated", File: "crates/unrelated/Cargo.toml", Root: "", Spec: json.RawMessage(`{"dir":"crates/unrelated"}`)},
	})

	// Workspace with a root [package] includes the root crate along with non-excluded members.
	wsWithRoot := map[string]string{
		"Cargo.toml": `[workspace]
members = ["crates/*"]
exclude = ["crates/scratch"]

[package]
name = "root-app"
`,
		"src/main.rs":               "\n",
		"crates/api/Cargo.toml":     "[package]\nname = \"shop-api\"\n",
		"crates/api/src/lib.rs":     "\n",
		"crates/scratch/Cargo.toml": "[package]\nname = \"scratch\"\n",
		"crates/scratch/src/lib.rs": "\n",
	}
	got = mustDiscoverUnits(t, wsWithRoot, resolvers.RustCrate, `{}`)
	wantUnits(t, got, []registry.TaskUnit{
		{Name: "root-app", Dir: "", File: "Cargo.toml", Root: "", Nested: []string{"crates/api", "crates/scratch"}, Spec: json.RawMessage(`{"dir":"."}`)},
		{Name: "shop-api", Dir: "crates/api", File: "crates/api/Cargo.toml", Root: "", Spec: json.RawMessage(`{"dir":"crates/api"}`)},
	})

	// Subdirectory workspace with sibling member outside dir.
	siblingWS := map[string]string{
		"engine/rust/Cargo.toml":      "[workspace]\nmembers = [\"core\", \"../../commerce/rust\"]\n",
		"engine/rust/core/Cargo.toml": "[package]\nname = \"core\"\n",
		"engine/rust/core/src/lib.rs": "\n",
		"commerce/rust/Cargo.toml":    "[package]\nname = \"commerce\"\n",
		"commerce/rust/src/lib.rs":    "\n",
	}
	got = mustDiscoverUnits(t, siblingWS, resolvers.RustCrate, `{"dir":"engine/rust"}`)
	wantUnits(t, got, []registry.TaskUnit{
		{Name: "commerce", Dir: "commerce/rust", File: "commerce/rust/Cargo.toml", Root: "engine/rust", Spec: json.RawMessage(`{"dir":"commerce/rust"}`)},
		{Name: "core", Dir: "engine/rust/core", File: "engine/rust/core/Cargo.toml", Root: "engine/rust", Spec: json.RawMessage(`{"dir":"engine/rust/core"}`)},
	})

	// Non-workspace directory scan discovers every Cargo.toml with [package]
	// (including nested crates) and skips virtual manifests and node_modules.
	scanFiles := map[string]string{
		"rust/Cargo.toml":                 "[workspace]\nmembers = [\"crates/*\"]\n",
		"rust/crates/a/Cargo.toml":        "[package]\nname = \"crate-a\"\n",
		"rust/crates/a/src/lib.rs":        "\n",
		"rust/crates/a/fuzz/Cargo.toml":   "[package]\nname = \"crate-a-fuzz\"\n",
		"rust/crates/a/fuzz/src/main.rs":  "\n",
		"rust/crates/b/Cargo.toml":        "[package]\nname = \"crate-b\"\n",
		"rust/crates/b/src/lib.rs":        "\n",
		"node_modules/ignored/Cargo.toml": "[package]\nname = \"ignored\"\n",
	}
	got = mustDiscoverUnits(t, scanFiles, resolvers.RustCrate, `{}`)
	wantUnits(t, got, []registry.TaskUnit{
		{Name: "crate-a", Dir: "rust/crates/a", File: "rust/crates/a/Cargo.toml", Root: "", Nested: []string{"rust/crates/a/fuzz"}, Spec: json.RawMessage(`{"dir":"rust/crates/a"}`)},
		{Name: "crate-a-fuzz", Dir: "rust/crates/a/fuzz", File: "rust/crates/a/fuzz/Cargo.toml", Root: "", Spec: json.RawMessage(`{"dir":"rust/crates/a/fuzz"}`)},
		{Name: "crate-b", Dir: "rust/crates/b", File: "rust/crates/b/Cargo.toml", Root: "", Spec: json.RawMessage(`{"dir":"rust/crates/b"}`)},
	})

	// Standalone [package] at dir (no [workspace]) also discovers nested crates.
	got = mustDiscoverUnits(t, scanFiles, resolvers.RustCrate, `{"dir":"rust/crates/a"}`)
	wantUnits(t, got, []registry.TaskUnit{
		{Name: "crate-a", Dir: "rust/crates/a", File: "rust/crates/a/Cargo.toml", Root: "rust/crates/a", Nested: []string{"rust/crates/a/fuzz"}, Spec: json.RawMessage(`{"dir":"rust/crates/a"}`)},
		{Name: "crate-a-fuzz", Dir: "rust/crates/a/fuzz", File: "rust/crates/a/fuzz/Cargo.toml", Root: "rust/crates/a", Spec: json.RawMessage(`{"dir":"rust/crates/a/fuzz"}`)},
	})

	// Malformed Cargo.toml fails cleanly.
	bad := cargoFiles()
	bad["crates/unix/Cargo.toml"] = "[package\n"
	_, err := discoverUnits(t, bad, resolvers.RustCrate, `{}`)
	wantError(t, err, "crates/unix/Cargo.toml:")
}

func TestUnitsJSPackage(t *testing.T) {
	// npm/bun workspace: enumerates tracked workspace members, respecting
	// `!` exclusions and skipping non-member fixtures, vendor, and standalone.
	got := mustDiscoverUnits(t, jsFiles(), resolvers.JSPackage, "")
	wantUnits(t, got, []registry.TaskUnit{
		{Name: "@acme/eslint-config", Dir: "packages/eslint-config", File: "packages/eslint-config/package.json", Root: "", Spec: json.RawMessage(`{"dir":"packages/eslint-config"}`)},
		{Name: "@acme/ui", Dir: "packages/ui", File: "packages/ui/package.json", Root: "", Nested: []string{"packages/ui/tokens"}, Spec: json.RawMessage(`{"dir":"packages/ui"}`)},
		{Name: "@acme/tokens", Dir: "packages/ui/tokens", File: "packages/ui/tokens/package.json", Root: "", Spec: json.RawMessage(`{"dir":"packages/ui/tokens"}`)},
		{Name: "@acme/unrelated", Dir: "packages/unrelated", File: "packages/unrelated/package.json", Root: "", Spec: json.RawMessage(`{"dir":"packages/unrelated"}`)},
		{Name: "@acme/web-shop", Dir: "web/shop", File: "web/shop/package.json", Root: "", Nested: []string{"web/shop/fixtures/pkg"}, Spec: json.RawMessage(`{"dir":"web/shop"}`)},
	})

	// pnpm-workspace.yaml with scoped package names and negation.
	pnpmFiles := map[string]string{
		"pnpm-workspace.yaml":      "packages:\n  - 'apps/*'\n  - 'libs/*'\n  - '!apps/legacy'\n",
		"pnpm-lock.yaml":           "lock\n",
		"package.json":             `{"name": "root", "private": true}`,
		"apps/web/package.json":    `{"name": "@acme/web-app", "dependencies": {"@acme/lib": "workspace:*"}}`,
		"apps/legacy/package.json": `{"name": "@acme/legacy"}`,
		"libs/lib/package.json":    `{"name": "@acme/lib"}`,
		"libs/lib/index.ts":        "\n",
	}
	got = mustDiscoverUnits(t, pnpmFiles, resolvers.JSPackage, `{}`)
	wantUnits(t, got, []registry.TaskUnit{
		{Name: "@acme/web-app", Dir: "apps/web", File: "apps/web/package.json", Root: "", Spec: json.RawMessage(`{"dir":"apps/web"}`)},
		{Name: "@acme/lib", Dir: "libs/lib", File: "libs/lib/package.json", Root: "", Spec: json.RawMessage(`{"dir":"libs/lib"}`)},
	})

	// Non-workspace scan skips node_modules and .git and accepts unnamed packages.
	nonWS := map[string]string{
		"services/a/package.json":                  `{"name": "@acme/web-app"}`,
		"services/a/index.ts":                      "\n",
		"services/a/node_modules/dep/package.json": `{"name": "dep"}`,
		"services/b/package.json":                  `{}`,
		"services/b/index.ts":                      "\n",
		"node_modules/top/package.json":            `{"name": "top"}`,
		".git/hooks/package.json":                  `{"name": "hook"}`,
	}
	got = mustDiscoverUnits(t, nonWS, resolvers.JSPackage, `{}`)
	wantUnits(t, got, []registry.TaskUnit{
		{Name: "@acme/web-app", Dir: "services/a", File: "services/a/package.json", Root: "", Spec: json.RawMessage(`{"dir":"services/a"}`)},
		{Name: "", Dir: "services/b", File: "services/b/package.json", Root: "", Spec: json.RawMessage(`{"dir":"services/b"}`)},
	})

	// `workspace` field is validated and propagated to each unit's Spec, so
	// every unit resolves cleanly against a generated workspace root.
	got = mustDiscoverUnits(t, generatedRootFiles(), resolvers.JSPackage, `{"dir":"typescript","workspace":"schemas/dist"}`)
	wantUnits(t, got, []registry.TaskUnit{
		{Name: "@acme/shared", Dir: "typescript/shared", File: "typescript/shared/package.json", Root: "typescript", Nested: []string{"typescript/shared/inner"}, Spec: json.RawMessage(`{"dir":"typescript/shared","workspace":"schemas/dist"}`)},
		{Name: "@acme/inner", Dir: "typescript/shared/inner", File: "typescript/shared/inner/package.json", Root: "typescript", Spec: json.RawMessage(`{"dir":"typescript/shared/inner","workspace":"schemas/dist"}`)},
		{Name: "@acme/shop-cart-implementation", Dir: "typescript/shop-cart", File: "typescript/shop-cart/package.json", Root: "typescript", Spec: json.RawMessage(`{"dir":"typescript/shop-cart","workspace":"schemas/dist"}`)},
		{Name: "@acme/unrelated", Dir: "typescript/unrelated", File: "typescript/unrelated/package.json", Root: "typescript", Spec: json.RawMessage(`{"dir":"typescript/unrelated","workspace":"schemas/dist"}`)},
	})

	_, err := discoverUnits(t, generatedRootFiles(), resolvers.JSPackage, `{"dir":"typescript","workspace":"../outside"}`)
	wantError(t, err, "outside the repository")
}

func TestUnitsImage(t *testing.T) {
	files := imageFiles()
	files["docker/worker.Dockerfile"] = "FROM scratch\nCOPY go.mod ./\n"
	files["docker/worker.Dockerfile.dockerignore"] = "*.tmp\n"
	files["docker/.dockerignore"] = "*.log\n"
	files["Dockerfile"] = "FROM scratch\nCOPY go.mod ./\n"

	// Multiple Dockerfiles in one directory; .dockerignore files excluded;
	// context propagated in canonical JSON order.
	got := mustDiscoverUnits(t, files, resolvers.Image, `{"paths":["docker/*"],"context":"."}`)
	wantUnits(t, got, []registry.TaskUnit{
		{
			Dir:       "docker",
			File:      "docker/api.Dockerfile",
			FileBased: true,
			Root:      "docker",
			Spec:      json.RawMessage(`{"context":".","dockerfile":"docker/api.Dockerfile"}`),
		},
		{
			Dir:       "docker",
			File:      "docker/worker.Dockerfile",
			FileBased: true,
			Root:      "docker",
			Spec:      json.RawMessage(`{"context":".","dockerfile":"docker/worker.Dockerfile"}`),
		},
	})

	// Without context, Spec holds only dockerfile.
	got = mustDiscoverUnits(t, files, resolvers.Image, `{"paths":["web/Dockerfile"]}`)
	wantUnits(t, got, []registry.TaskUnit{
		{
			Dir:       "web",
			File:      "web/Dockerfile",
			FileBased: true,
			Root:      "web",
			Spec:      json.RawMessage(`{"dockerfile":"web/Dockerfile"}`),
		},
	})

	// Single root-level Dockerfile sets Root to "" (parent of root file).
	got = mustDiscoverUnits(t, files, resolvers.Image, `{"paths":["Dockerfile"]}`)
	wantUnits(t, got, []registry.TaskUnit{
		{
			Dir:       "",
			File:      "Dockerfile",
			FileBased: true,
			Root:      "",
			Spec:      json.RawMessage(`{"dockerfile":"Dockerfile"}`),
		},
	})

	// Multiple patterns set Root to "" and deduplicate overlapping matches.
	got = mustDiscoverUnits(t, files, resolvers.Image, `{"paths":["docker/*.Dockerfile","docker/api.Dockerfile","web/Dockerfile"],"context":"."}`)
	wantUnits(t, got, []registry.TaskUnit{
		{Dir: "docker", File: "docker/api.Dockerfile", FileBased: true, Root: "", Spec: json.RawMessage(`{"context":".","dockerfile":"docker/api.Dockerfile"}`)},
		{Dir: "docker", File: "docker/worker.Dockerfile", FileBased: true, Root: "", Spec: json.RawMessage(`{"context":".","dockerfile":"docker/worker.Dockerfile"}`)},
		{Dir: "web", File: "web/Dockerfile", FileBased: true, Root: "", Spec: json.RawMessage(`{"context":".","dockerfile":"web/Dockerfile"}`)},
	})

	// Wildcard with no leading literal directory sets Root to "".
	got = mustDiscoverUnits(t, files, resolvers.Image, `{"paths":["**/Dockerfile"]}`)
	wantUnits(t, got, []registry.TaskUnit{
		{Dir: "", File: "Dockerfile", FileBased: true, Root: "", Spec: json.RawMessage(`{"dockerfile":"Dockerfile"}`)},
		{Dir: "var", File: "var/Dockerfile", FileBased: true, Root: "", Spec: json.RawMessage(`{"dockerfile":"var/Dockerfile"}`)},
		{Dir: "web", File: "web/Dockerfile", FileBased: true, Root: "", Spec: json.RawMessage(`{"dockerfile":"web/Dockerfile"}`)},
	})

	// Invalid patterns and context are refused.
	_, err := discoverUnits(t, files, resolvers.Image, `{"paths":["../outside/Dockerfile"]}`)
	wantError(t, err, "paths:")
	_, err = discoverUnits(t, files, resolvers.Image, `{"paths":["docker/**.Dockerfile"]}`)
	wantError(t, err, "paths:")
	_, err = discoverUnits(t, files, resolvers.Image, `{"paths":["docker/*.Dockerfile"],"context":"../outside"}`)
	wantError(t, err, "outside the repository")
}

// TestUnitsReadsManifestsAndIsDeterministic: unit discovery reads only
// manifests (never source files) and returns the same units on every run.
func TestUnitsReadsManifestsAndIsDeterministic(t *testing.T) {
	reg, err := generator.Assemble(registry.DefaultNaming(), resolvers.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	for kind, c := range map[string]struct {
		files map[string]string
		spec  string
	}{
		resolvers.GoModule:  {goFiles(), `{}`},
		resolvers.RustCrate: {cargoFiles(), `{}`},
		resolvers.JSPackage: {jsFiles(), `{}`},
		resolvers.Image:     {imageFiles(), `{"paths":["docker/*.Dockerfile"],"context":"."}`},
	} {
		tree := newCommit(c.files)
		resolver, _ := reg.TaskResolver(kind)
		first, err := resolver.Units(registry.TaskUnitsRequest{Tree: tree, Family: "f", Spec: json.RawMessage(c.spec)})
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		for _, name := range tree.read {
			base := name[strings.LastIndex(name, "/")+1:]
			manifest := base == "Cargo.toml" || base == "package.json" || base == "pnpm-workspace.yaml"
			if !manifest {
				t.Errorf("%s Units read %s, which is no manifest", kind, name)
			}
		}
		second, err := resolver.Units(registry.TaskUnitsRequest{Tree: newCommit(c.files), Family: "f", Spec: json.RawMessage(c.spec)})
		if err != nil || !reflect.DeepEqual(first, second) {
			t.Errorf("%s Units returned two answers for one commit: %v", kind, err)
		}
	}
}

func TestGoModuleReadsGoEmbed(t *testing.T) {
	files := map[string]string{
		"go/api/go.mod": "module example.com/shop/api\n\ngo 1.27\n\nrequire example.com/shop/lib v0.0.0\n\nreplace example.com/shop/lib => ../lib\n",
		"go/api/assets.go": `package api

import _ "embed"

//go:embed dist/app.wasm
var appWasm []byte

//go:embed "dist/with space.wasm" ` + "`gen/data.bin`" + `
var more []byte

//go:embed all:build/*.wasm
var globWasm []byte

//go:embed static/index.html static
var tracked []byte

var notDirective = "//go:embed fake/in_string.wasm"
/*
//go:embed fake/in_block_comment.wasm
*/
`,
		"go/api/build/.gitkeep":       "",
		"go/api/static/index.html":    "<html/>\n",
		"go/api/doc.go":               "package api\n//go:embed fake/no_embed_import.wasm\n",
		"go/api/testdata/fixture.go":  "package fixture\nimport _ \"embed\"\n//go:embed fake/in_testdata.wasm\n",
		"go/api/_draft/draft.go":      "package draft\nimport _ \"embed\"\n//go:embed fake/in_underscore.wasm\n",
		"go/api/nested/go.mod":        "module example.com/shop/api/nested\n",
		"go/api/nested/embed.go":      "package nested\nimport _ \"embed\"\n//go:embed fake/in_nested.wasm\n",
		"go/lib/go.mod":               "module example.com/shop/lib\n",
		"go/lib/embed.go":             "package lib\nimport _ \"embed\"\n//go:embed generated/lib.wasm\nvar libWasm []byte\n",
		"go/lib/embed_test.go":        "package lib\nimport _ \"embed\"\n//go:embed fixtures/test.wasm\nvar testWasm []byte\n",
		"go/lib/fixtures/tracked.txt": "ok\n",
	}
	res := mustResolve(t, files, resolvers.GoModule, `{"dir":"go/api"}`)
	wantGenerated(t, res,
		registry.TaskGeneratedPath{Path: "go/api/build", From: "go/api/assets.go"},
		registry.TaskGeneratedPath{Path: "go/api/dist/app.wasm", From: "go/api/assets.go"},
		registry.TaskGeneratedPath{Path: "go/api/dist/with space.wasm", From: "go/api/assets.go"},
		registry.TaskGeneratedPath{Path: "go/api/gen/data.bin", From: "go/api/assets.go"},
		registry.TaskGeneratedPath{Path: "go/lib/fixtures/test.wasm", From: "go/lib/embed_test.go"},
		registry.TaskGeneratedPath{Path: "go/lib/generated/lib.wasm", From: "go/lib/embed.go"},
	)
}

func TestRustCrateWorkspaceMemberPathDeps(t *testing.T) {
	files := map[string]string{
		"Cargo.toml": `[workspace]
members = ["crates/*", "schemas/dist/rust/*"]

[workspace.dependencies]
shared-gen = { path = "schemas/dist/rust/shared-gen" }
unused-gen = { path = "schemas/dist/rust/unused-gen" }
`,
		"Cargo.lock":            "lock\n",
		"crates/api/Cargo.toml": "[package]\nname = \"api\"\n",
		"crates/api/src/lib.rs": "\n",
		"crates/other/Cargo.toml": `[package]
name = "other"

[dependencies]
other-gen = { path = "../../schemas/dist/rust/other-gen" }
shared-gen = { workspace = true }
helper = { path = "../helper" }
`,
		"crates/other/src/lib.rs": "\n",
		"crates/helper/Cargo.toml": `[package]
name = "helper"

[dependencies]
deep-gen = { path = "../../schemas/dist/rust/deep-gen" }
`,
		"crates/helper/src/lib.rs": "\n",
	}
	res := mustResolve(t, files, resolvers.RustCrate, `{"dir":"crates/api"}`)
	wantPaths(t, res,
		"Cargo.lock",
		"Cargo.toml",
		"crates/api/Cargo.toml",
		"crates/api/src/lib.rs",
		"crates/helper/Cargo.toml",
		"crates/other/Cargo.toml",
	)
	wantGenerated(t, res,
		registry.TaskGeneratedPath{Path: "schemas/dist/rust/deep-gen", From: "crates/helper/Cargo.toml", Access: registry.TaskCargoManifest},
		registry.TaskGeneratedPath{Path: "schemas/dist/rust/other-gen", From: "crates/other/Cargo.toml", Access: registry.TaskCargoManifest},
		registry.TaskGeneratedPath{Path: "schemas/dist/rust/shared-gen", From: "Cargo.toml", Access: registry.TaskCargoManifest},
	)
}

// The root patch reaches a generated crate before the sibling walk.
// The other compiled dependencies reach their generated crates later.
func TestCargoGeneratedCrateAccess(t *testing.T) {
	files := map[string]string{
		"Cargo.toml": `[workspace]
members = ["crates/*", "gen/literal"]

[workspace.dependencies]
model = { path = "crates/model" }
inherited = { path = "gen/inherited" }

[patch.crates-io]
patched = { path = "gen/patched" }
`,
		"crates/alpha/Cargo.toml": `[package]
name = "alpha"

[dependencies]
patched = { path = "../../gen/patched" }
dev = { path = "../../gen/dev" }
helper = { path = "../../vendor/helper" }
model = { workspace = true }
`,
		"crates/app/Cargo.toml": `[package]
name = "app"

[dependencies]
model = { workspace = true }
inherited = { workspace = true }

[dev-dependencies]
dev = { path = "../../gen/dev" }

[target.'cfg(unix)'.dependencies]
native = { path = "../../gen/native" }
`,
		"crates/model/Cargo.toml": `[package]
name = "model"

[dependencies]
types = { path = "../../gen/types" }

[build-dependencies]
builder = { path = "../../gen/builder" }

[dev-dependencies]
model_tests = { path = "../../gen/model-tests" }
`,
		"vendor/helper/Cargo.toml": `[package]
name = "helper"

[target.'cfg(windows)'.build-dependencies]
side = { path = "../../gen/side" }
`,
	}
	res := mustResolve(t, files, resolvers.RustCrate, `{"dir":"crates/app"}`)
	wantGenerated(t, res,
		registry.TaskGeneratedPath{Path: "gen/builder", From: "crates/model/Cargo.toml"},
		registry.TaskGeneratedPath{Path: "gen/dev", From: "crates/app/Cargo.toml"},
		registry.TaskGeneratedPath{Path: "gen/inherited", From: "Cargo.toml"},
		registry.TaskGeneratedPath{Path: "gen/literal", From: "Cargo.toml", Access: registry.TaskCargoManifest},
		registry.TaskGeneratedPath{Path: "gen/model-tests", From: "crates/model/Cargo.toml", Access: registry.TaskCargoManifest},
		registry.TaskGeneratedPath{Path: "gen/native", From: "crates/app/Cargo.toml"},
		registry.TaskGeneratedPath{Path: "gen/patched", From: "Cargo.toml"},
		registry.TaskGeneratedPath{Path: "gen/side", From: "vendor/helper/Cargo.toml", Access: registry.TaskCargoManifest},
		registry.TaskGeneratedPath{Path: "gen/types", From: "crates/model/Cargo.toml"},
	)

	// A root build compiles every member, including each member's own dev
	// dependencies, even when a dependency visited that member first.
	root := mustResolve(t, files, resolvers.RustCrate, `{"dir":"."}`)
	if !reflect.DeepEqual(generatedPaths(root), generatedPaths(res)) {
		t.Fatalf("root generated paths %v, member %v", root.Generated, res.Generated)
	}
	for _, g := range root.Generated {
		if g.Access != "" {
			t.Errorf("workspace build needs the full generated crate %s from %s", g.Path, g.From)
		}
	}
}

func TestCargoSiblingExplicitWorkspace(t *testing.T) {
	files := map[string]string{
		"Cargo.toml": `[workspace]
members = ["app", "peer"]`,
		"app/Cargo.toml": `[package]
name = "app"`,
		"peer/Cargo.toml": `[package]
name = "peer"

[dependencies]
helper = { path = "../helper" }`,
		"helper/Cargo.toml": `[package]
name = "helper"
workspace = "../gen/workspace"`,
	}
	app := mustResolve(t, files, resolvers.RustCrate, `{"dir":"app"}`)
	wantGenerated(t, app, registry.TaskGeneratedPath{Path: "gen/workspace", From: "helper/Cargo.toml", Access: registry.TaskCargoManifest})
	peer := mustResolve(t, files, resolvers.RustCrate, `{"dir":"peer"}`)
	wantGenerated(t, peer, registry.TaskGeneratedPath{Path: "gen/workspace", From: "helper/Cargo.toml"})
}

func TestJSPackageFollowsTSConfigPaths(t *testing.T) {
	files := map[string]string{
		"package.json": `{"name": "root", "private": true, "workspaces": ["apps/*", "packages/*"]}`,
		"bun.lock":     "{}\n",
		"configs/tsconfig.base.json": `{
  "compilerOptions": {
    "paths": {
      "@base-gen/*": ["../schemas/dist/base/*"],
      "@local/*": ["${configDir}/src/*"]
    }
  }
}`,
		"apps/web/package.json": `{"name": "@acme/web"}`,
		"apps/web/tsconfig.json": `{
  "extends": "../../configs/tsconfig.base.json",
  "compilerOptions": {
    "baseUrl": ".",
    "paths": {
      "@gen-db/*": ["../../schemas/dist/types/db/*"],
      "@gen-ir": ["../../schemas/dist/schema-ir/index.ts"],
      "@shared-util": ["../../shared/util"],
      "@shared-dir/*": ["../../shared/helpers/*"],
      "@ui/*": ["../../packages/ui/*"],
      "*": ["*", "node_modules/*"]
    }
  }
}`,
		"apps/web/src/main.ts":         "\n",
		"shared/util.ts":               "\n",
		"shared/helpers/format.ts":     "\n",
		"packages/ui/package.json":     `{"name": "@acme/ui", "dependencies": {"@acme/tokens": "workspace:*"}}`,
		"packages/ui/index.ts":         "\n",
		"packages/tokens/package.json": `{"name": "@acme/tokens"}`,
		"packages/tokens/index.ts":     "\n",
		// A second app that inherits compilerOptions.paths from base.
		"apps/admin/package.json":  `{"name": "@acme/admin"}`,
		"apps/admin/tsconfig.json": `{"extends": "../../configs/tsconfig.base.json"}`,
		"apps/admin/src/index.ts":  "\n",
	}

	// apps/web declares its own paths, overriding base paths.
	res := mustResolve(t, files, resolvers.JSPackage, `{"dir":"apps/web"}`)
	for _, want := range []string{
		"configs/tsconfig.base.json",
		"shared/util.ts",
		"shared/helpers/format.ts",
		"packages/ui/package.json",
		"packages/ui/index.ts",
		"packages/tokens/package.json",
		"packages/tokens/index.ts",
	} {
		if !contains(res.Paths, want) {
			t.Errorf("apps/web missing %s: %v", want, res.Paths)
		}
	}
	wantGenerated(t, res,
		registry.TaskGeneratedPath{Path: "schemas/dist/schema-ir/index.ts", From: "apps/web/tsconfig.json"},
		registry.TaskGeneratedPath{Path: "schemas/dist/types/db", From: "apps/web/tsconfig.json"},
	)

	// apps/admin inherits base paths (including ${configDir}/src/*).
	res = mustResolve(t, files, resolvers.JSPackage, `{"dir":"apps/admin"}`)
	wantGenerated(t, res,
		registry.TaskGeneratedPath{Path: "schemas/dist/base", From: "configs/tsconfig.base.json"},
	)
}

func TestRustCrateStandaloneWorkspaceDoesNotLeakExternalWorkspaceSiblings(t *testing.T) {
	files := map[string]string{
		// Root Cargo workspace with two members: crates/shared and crates/server.
		// crates/server depends on an untracked generated crate, and the root
		// workspace also has a literal untracked member and a workspace patch.
		"Cargo.toml": `
[workspace]
members = ["crates/shared", "crates/server", "schemas/dist/ws-gen"]

[workspace.package]
version = "0.1.0"

[patch.crates-io]
patched = { path = "vendor/patched" }
`,
		"Cargo.lock":                "# root lock\n",
		"vendor/patched/Cargo.toml": "[package]\nname = \"patched\"\n",
		"vendor/patched/src/lib.rs": "\n",
		"crates/shared/Cargo.toml": `
[package]
name = "shared"
version.workspace = true
`,
		"crates/shared/src/lib.rs": "pub fn ok() {}\n",
		"crates/server/Cargo.toml": `
[package]
name = "server"
[dependencies]
gen_types = { path = "../../schemas/dist/server-types" }
`,
		"crates/server/src/main.rs": "fn main() {}\n",

		// Separate standalone [workspace] crate that path-depends on crates/shared.
		"tools/runner/Cargo.toml": `
[package]
name = "runner"
version = "0.1.0"

[workspace]

[dependencies]
shared = { path = "../../crates/shared" }
`,
		"tools/runner/Cargo.lock":  "# runner lock\n",
		"tools/runner/src/main.rs": "fn main() { shared::ok(); }\n",
	}

	// Resolving tools/runner must include its own workspace + transitive path dep
	// crates/shared (+ root Cargo.toml for version.workspace inheritance), and
	// must NOT pull unrelated root workspace siblings, patches, lockfile, or
	// generated paths.
	res := mustResolve(t, files, resolvers.RustCrate, `{"dir":"tools/runner"}`)
	wantPaths(t, res,
		"Cargo.toml",
		"tools/runner/Cargo.toml",
		"tools/runner/Cargo.lock",
		"tools/runner/src/main.rs",
		"crates/shared/Cargo.toml",
		"crates/shared/src/lib.rs",
	)
	wantGenerated(t, res)

	// Resolving crates/shared directly still loads its own workspace's sibling
	// manifests, lockfile, patches, and generated workspace dependencies.
	res = mustResolve(t, files, resolvers.RustCrate, `{"dir":"crates/shared"}`)
	for _, want := range []string{"Cargo.toml", "Cargo.lock", "crates/server/Cargo.toml", "vendor/patched/Cargo.toml"} {
		if !contains(res.Paths, want) {
			t.Errorf("crates/shared missing %s: %v", want, res.Paths)
		}
	}
	wantGenerated(t, res,
		registry.TaskGeneratedPath{Path: "schemas/dist/server-types", From: "crates/server/Cargo.toml", Access: registry.TaskCargoManifest},
		registry.TaskGeneratedPath{Path: "schemas/dist/ws-gen", From: "Cargo.toml", Access: registry.TaskCargoManifest},
	)
}

func TestRustCrateStandaloneWorkspaceSkipsTransitiveDevDepsAndOuterSiblings(t *testing.T) {
	files := map[string]string{
		"Cargo.toml": `
[workspace]
members = ["crates/core", "crates/used-dep", "crates/unrelated-a", "crates/unrelated-b"]
exclude = ["crates/standalone"]

[workspace.dependencies]
used-dep = { path = "crates/used-dep" }
dev-only = { path = "crates/dev-only" }
`,
		"Cargo.lock": "# root lock\n",
		"crates/core/Cargo.toml": `
[package]
name = "core"
version = "0.1.0"

[dependencies]
used-dep = { path = "../used-dep" }

[dev-dependencies]
dev-only = { workspace = true }
`,
		"crates/core/src/lib.rs": "pub fn core_fn() {}\n",
		"crates/used-dep/Cargo.toml": `
[package]
name = "used-dep"
version = "0.1.0"
`,
		"crates/used-dep/src/lib.rs": "pub fn used() {}\n",
		"crates/dev-only/Cargo.toml": `
[package]
name = "dev-only"
version = "0.1.0"

[dependencies]
dev-gen = { path = "../../schemas/dist/dev-only-gen" }
`,
		"crates/dev-only/src/lib.rs": "pub fn dev_helper() {}\n",
		"crates/unrelated-a/Cargo.toml": `
[package]
name = "unrelated-a"
version = "0.1.0"

[dependencies]
gen-a = { path = "../../schemas/dist/gen-a" }
`,
		"crates/unrelated-a/src/lib.rs": "\n",
		"crates/unrelated-b/Cargo.toml": `
[package]
name = "unrelated-b"
version = "0.1.0"
`,
		"crates/unrelated-b/src/lib.rs": "\n",
		"crates/standalone/Cargo.toml": `
[workspace]

[package]
name = "standalone"
version = "0.1.0"

[dependencies]
core = { path = "../core" }
`,
		"crates/standalone/Cargo.lock": "# standalone lock\n",
		"crates/standalone/src/lib.rs": "pub fn entry() { core::core_fn(); }\n",
	}

	// Standalone crate depends on crates/core -> crates/used-dep. Because
	// crates/core only uses workspace = true in [dev-dependencies] (which Cargo
	// never compiles for a transitive dependency), resolving crates/standalone
	// must NOT pull root Cargo.toml, Cargo.lock, crates/dev-only,
	// crates/unrelated-a, crates/unrelated-b, or any unrelated generated paths.
	res := mustResolve(t, files, resolvers.RustCrate, `{"dir":"crates/standalone"}`)
	wantPaths(t, res,
		"crates/standalone/Cargo.toml",
		"crates/standalone/Cargo.lock",
		"crates/standalone/src/lib.rs",
		"crates/core/Cargo.toml",
		"crates/core/src/lib.rs",
		"crates/used-dep/Cargo.toml",
		"crates/used-dep/src/lib.rs",
	)
	wantGenerated(t, res)

	// Resolving crates/core directly DOES walk its own [dev-dependencies]
	// (crates/dev-only) and its workspace root.
	res = mustResolve(t, files, resolvers.RustCrate, `{"dir":"crates/core"}`)
	for _, want := range []string{
		"Cargo.toml",
		"Cargo.lock",
		"crates/core/src/lib.rs",
		"crates/used-dep/src/lib.rs",
		"crates/dev-only/src/lib.rs",
	} {
		if !contains(res.Paths, want) {
			t.Errorf("crates/core missing %s: %v", want, res.Paths)
		}
	}

	// Resolving the root workspace itself walks [dev-dependencies] for all
	// workspace members (even if a member was first reached as a transitive dep).
	res = mustResolve(t, files, resolvers.RustCrate, `{"dir":"."}`)
	if !contains(res.Paths, "crates/dev-only/src/lib.rs") {
		t.Errorf("workspace root missing member dev-dependency crates/dev-only/src/lib.rs: %v", res.Paths)
	}
}

// TestImageIgnorePrecedence covers siblings that inherit opposite decisions
// and multiple COPY instructions that revisit the same parent directory.
func TestImageIgnorePrecedence(t *testing.T) {
	files := map[string]string{
		"Dockerfile":             "FROM scratch\nCOPY src /app\nCOPY src/open/deep /other\n",
		".dockerignore":          "!src/hidden/early.txt\nsrc\n!src/open\nsrc/open/deep\n!src/open/deep/keep.txt\nsrc/open/omit.txt\n",
		"src/hidden/early.txt":   "a",
		"src/open/first.txt":     "a",
		"src/open/omit.txt":      "a",
		"src/open/deep/keep.txt": "a",
		"src/open/deep/drop.txt": "a",
		"src/open/last.txt":      "a",
		"src/else/drop.txt":      "a",
	}
	res := mustResolve(t, files, resolvers.Image, `{"dockerfile":"Dockerfile"}`)
	wantPaths(t, res, "Dockerfile", ".dockerignore", "src/open/first.txt", "src/open/last.txt", "src/open/deep/keep.txt")
}

// A suffix can rule out a match, but a shared suffix alone cannot
// exclude a file. Escapes and character classes need the full regexp.
func TestImageIgnoreWildcardSuffixes(t *testing.T) {
	files := map[string]string{
		"Dockerfile":          "FROM scratch\nCOPY . /app\n",
		".dockerignore":       "**/test\n**/*.test.ts\n!**/keep.test.ts\n**/a?.log\n**/lib[12].js\n**/file\\*.txt\n",
		"test/root.txt":       "",
		"src/test/drop.ts":    "",
		"src/contest/keep.ts": "",
		"src/a.test.ts":       "",
		"src/keep.test.ts":    "",
		"src/a1.log":          "",
		"src/abc.log":         "",
		"src/lib2.js":         "",
		"src/lib3.js":         "",
		"src/file*.txt":       "",
		"src/files.txt":       "",
	}
	res := mustResolve(t, files, resolvers.Image, "{\"dockerfile\":\"Dockerfile\"}")
	wantPaths(t, res, "Dockerfile", ".dockerignore", "src/contest/keep.ts",
		"src/keep.test.ts", "src/abc.log", "src/lib3.js", "src/files.txt")
}
