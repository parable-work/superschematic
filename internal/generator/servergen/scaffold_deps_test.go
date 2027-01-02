package servergen_test

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
)

// TestAScaffoldWarnsOfADependencyItsPackageLacks (D100): every build
// writes a site's config.generated.ts, which imports each SDK, and builds
// the servers, jobs and workers of a stack against each TypeScript
// implementation, but writes the package.json of either once, with its
// scaffold. A site whose package predates the API its config calls lacks
// the SDK, and an implementation whose package predates its API's worker
// and memory store lacks the database's types and the store's
// definitions: the site's build and the stack's then warn, naming the
// lines to add, the stack's once although ts-shop's server, job and
// worker each build against it, and write into neither package. Packages
// that have them draw no warning.
func TestAScaffoldWarnsOfADependencyItsPackageLacks(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadTypeScriptFixture(t)
	paths := tsFakePaths(repoRoot)
	f.build(t, repoRoot, paths, append(slices.Clone(tsOrder[:len(tsOrder)-1]), tsSite)...)
	build := func(service string) []string {
		t.Helper()
		result, err := generator.Run(f.schemas[service], f.configs[service], f.options(repoRoot, paths))
		if err != nil {
			t.Fatalf("build %s: %v", service, err)
		}
		return result.Warnings
	}
	if warnings := build(tsSite); len(warnings) != 0 {
		t.Errorf("the scaffolded site warns: %q", warnings)
	}
	if warnings := build("ts-stack"); len(warnings) != 0 {
		t.Errorf("the scaffolded implementations warn: %q", warnings)
	}

	// The packages as their authors left them: the lines a later config
	// needs are not in them.
	drop := func(dir string, lines ...string) string {
		t.Helper()
		path := filepath.Join(dir, "package.json")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		manifest := string(data)
		for _, line := range lines {
			if !strings.Contains(manifest, line) {
				t.Fatalf("%s holds no %s:\n%s", path, line, manifest)
			}
			manifest = strings.Replace(manifest, line, "", 1)
		}
		if err := os.WriteFile(path, []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
		return manifest
	}
	site := naming.Default().SiteImplementationDir(repoRoot, tsSite)
	siteManifest := drop(site, `
    "@schemas/ts-shop-sdk": "workspace:*"`)
	shop := naming.Default().TypeScriptImplementationDir(repoRoot, "ts-shop")
	shopManifest := drop(shop, `
    "@schemas/ts-db-types": "workspace:*",`, `
    "@schemas/ts-cache-types": "workspace:*",`)

	want := []string{`site ts-web: its package, at web/ts-web, does not depend on @schemas/ts-shop-sdk, which config.generated.ts imports; the build wrote the package's package.json once and does not write it again, so add

    "@schemas/ts-shop-sdk": "workspace:*"

to its dependencies (D100)`}
	if warnings := build(tsSite); !reflect.DeepEqual(warnings, want) {
		t.Errorf("the site's warnings =\n%q\nwant\n%q", warnings, want)
	}
	want = []string{`stack ts-stack: the implementation of ts-shop, at typescript/ts-shop, does not depend on @schemas/ts-db-types and @schemas/ts-cache-types, which its scaffold depends on now; the build wrote the package's package.json once and does not write it again, so add

    "@schemas/ts-db-types": "workspace:*",
    "@schemas/ts-cache-types": "workspace:*"

to its dependencies (D100)`}
	if warnings := build("ts-stack"); !reflect.DeepEqual(warnings, want) {
		t.Errorf("the stack's warnings =\n%q\nwant\n%q", warnings, want)
	}
	for dir, manifest := range map[string]string{site: siteManifest, shop: shopManifest} {
		if data, err := os.ReadFile(filepath.Join(dir, "package.json")); err != nil || string(data) != manifest {
			t.Errorf("a build wrote %s/package.json: %v\n%s", dir, err, data)
		}
	}
}

// TestARustScaffoldWarnsOfADependencyItsCrateLacks (D100): a stack's
// build builds against a Rust implementation it scaffolded once and no
// longer writes. One whose Cargo.toml predates its API's manual route and
// memory store lacks axum and the store's definitions: the stack's build
// warns once, naming the entries its scaffold writes now, and writes
// nothing into the crate.
func TestARustScaffoldWarnsOfADependencyItsCrateLacks(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadRustFixture(t)
	paths := rustFakePaths(repoRoot)
	result := f.build(t, repoRoot, paths, rustOrder[:len(rustOrder)-1]...)
	if len(result.Warnings) != 0 {
		t.Errorf("the scaffolded implementations warn: %q", result.Warnings)
	}
	path := filepath.Join(naming.Default().RustImplementationDir(repoRoot, "rs-stock"), "Cargo.toml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var kept, dropped []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "axum = ") || strings.HasPrefix(line, "schemas-rs-cache-types = ") {
			dropped = append(dropped, "    "+line)
			continue
		}
		kept = append(kept, line)
	}
	if len(dropped) != 2 {
		t.Fatalf("rs-stock's scaffold depends on axum and schemas-rs-cache-types:\n%s", data)
	}
	manifest := strings.Join(kept, "\n")
	if err := os.WriteFile(path, []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err = generator.Run(f.schemas[rustStack], f.configs[rustStack], f.options(repoRoot, paths))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"stack rs-stack: the implementation of rs-stock, at rust/rs-stock, does not depend on axum and schemas-rs-cache-types, which its scaffold depends on now; the build wrote the crate's Cargo.toml once and does not write it again, so add\n\n" +
		strings.Join(dropped, "\n") + "\n\nto its [dependencies] (D100)"}
	if !reflect.DeepEqual(result.Warnings, want) {
		t.Errorf("the stack's warnings =\n%q\nwant\n%q", result.Warnings, want)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != manifest {
		t.Errorf("a build wrote %s: %v\n%s", path, err, data)
	}
}

// TestASiteScaffoldTypeChecksBeforeItBundles (D101): the scaffold's build
// script runs its typecheck script before `bun build`, which checks no
// type. A site whose package.json still holds the build script its
// scaffold wrote before D101, word for word, draws a warning on each build
// naming the script to write, and the build writes nothing into it; a
// build script of the author's own draws none.
func TestASiteScaffoldTypeChecksBeforeItBundles(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadTypeScriptFixture(t)
	paths := tsFakePaths(repoRoot)
	f.build(t, repoRoot, paths, append(slices.Clone(tsOrder[:len(tsOrder)-1]), tsSite)...)
	build := func() []string {
		t.Helper()
		result, err := generator.Run(f.schemas[tsSite], f.configs[tsSite], f.options(repoRoot, paths))
		if err != nil {
			t.Fatalf("build %s: %v", tsSite, err)
		}
		return result.Warnings
	}
	path := filepath.Join(naming.Default().SiteImplementationDir(repoRoot, tsSite), "package.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const checked = `"build": "bun run typecheck && rm -rf dist && bun build ./index.html --outdir=dist --public-path=/ --minify",`
	if !strings.Contains(string(data), checked) || !strings.Contains(string(data), `"typecheck": "tsc --noEmit -p tsconfig.json"`) {
		t.Fatalf("the scaffold's build does not run its typecheck first:\n%s", data)
	}
	if warnings := build(); len(warnings) != 0 {
		t.Errorf("the scaffolded site warns: %q", warnings)
	}

	write := func(manifest string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	before := strings.Replace(string(data), "bun run typecheck && ", "", 1)
	write(before)
	want := []string{`site ts-web: its package, at web/ts-web, builds without a type-check, with the build script its scaffold wrote before D101; the build wrote the package's package.json once and does not write it again, so change the script to

    "build": "bun run typecheck && rm -rf dist && bun build ./index.html --outdir=dist --public-path=/ --minify"

which type-checks the site, and the SDKs it calls, before it bundles them (D101)`}
	if warnings := build(); !reflect.DeepEqual(warnings, want) {
		t.Errorf("the site's warnings =\n%q\nwant\n%q", warnings, want)
	}
	if again, err := os.ReadFile(path); err != nil || string(again) != before {
		t.Errorf("a build wrote %s: %v\n%s", path, err, again)
	}

	write(strings.Replace(before, "--minify", "--minify --sourcemap=linked", 1))
	if warnings := build(); len(warnings) != 0 {
		t.Errorf("a build script of the author's own draws warnings: %q", warnings)
	}
}

// TestMissingImplementationReplacesParsing exercises single-line replace,
// replace (...) blocks, comments, quotes, pinned replaces, self-module skips,
// and relative path resolution from an enclosing moduleDir (D100).
func TestMissingImplementationReplacesParsing(t *testing.T) {
	root := t.TempDir()
	modDir := filepath.Join(root, "repo")
	if err := os.MkdirAll(modDir, 0o755); err != nil {
		t.Fatal(err)
	}
	goMod := `module example.com/project

go 1.27.3

replace example.com/single => ./schemas/dist/api/single // trailing comment
replace "example.com/quoted" v0.0.0-00010101000000-000000000000 => "./schemas/dist/quoted"
replace (
	// example.com/commented => ./schemas/dist/commented
	"example.com/block" => "./schemas/dist/a path"
	example.com/pinned-present => example.com/pinned-present v0.1.0 // ok
)
replace example.com/inline => ./schemas/dist/inline
`
	if err := os.WriteFile(filepath.Join(modDir, servergen.ModFile), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}

	modules := []servergen.Module{
		{Path: "example.com/project", Dir: modDir}, // self: must be skipped
		{Path: "example.com/single", Dir: filepath.Join(modDir, "schemas", "dist", "api", "single")},
		{Path: "example.com/quoted", Dir: filepath.Join(modDir, "schemas", "dist", "quoted")},
		{Path: "example.com/block", Dir: filepath.Join(modDir, "schemas", "dist", "a path")},
		{Path: "example.com/inline", Dir: filepath.Join(modDir, "schemas", "dist", "inline")},
		{Path: "example.com/pinned-present", Version: "v0.1.0", Pinned: true},
		{Path: "example.com/commented", Dir: filepath.Join(modDir, "schemas", "dist", "commented")},
		{Path: "example.com/missing-local", Dir: filepath.Join(modDir, "schemas", "dist", "api", "orders")},
		{Path: "example.com/missing-pinned", Version: "v0.2.0", Pinned: true},
		{Path: "example.com/unreplaced"}, // Dir == "" and !Pinned: ignored
	}
	got, err := servergen.MissingImplementationReplaces(modDir, "example.com/project", modules)
	if err != nil {
		t.Fatal(err)
	}
	want := []servergen.Replace{
		{Path: "example.com/commented", Dir: "./schemas/dist/commented"},
		{Path: "example.com/missing-local", Dir: "./schemas/dist/api/orders"},
		{Path: "example.com/missing-pinned", Version: "v0.2.0"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("MissingImplementationReplaces =\n%+v\nwant\n%+v", got, want)
	}
}

// TestAGoScaffoldWarnsOfMissingModuleReplaces (D100): a stack build warns
// once when an existing Go implementation's per-API go.mod or enclosing
// project go.mod lacks replace directives for the API's modules, without
// editing go.mod or failing the build.
func TestAGoScaffoldWarnsOfMissingModuleReplaces(t *testing.T) {
	t.Run("per-API go.mod", func(t *testing.T) {
		repoRoot := t.TempDir()
		f := loadFixture(t, servicesRoot)
		paths := fakePaths(repoRoot)
		f.build(t, repoRoot, paths, order...)

		result, err := generator.Run(f.schemas["shop-stack"], f.configs["shop-stack"], f.options(repoRoot, paths))
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Warnings) != 0 {
			t.Fatalf("fresh Go scaffold warned: %q", result.Warnings)
		}

		modPath := filepath.Join(naming.Default().GoImplementationDir(repoRoot, "shop-orders"), servergen.ModFile)
		data, err := os.ReadFile(modPath)
		if err != nil {
			t.Fatal(err)
		}
		var kept, dropped []string
		for _, line := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "example.com/schemas/types/go/shop-cache => ") ||
				strings.HasPrefix(trimmed, "example.com/schemas/sdk/go/shop-api => ") {
				dropped = append(dropped, "    "+trimmed)
				continue
			}
			kept = append(kept, line)
		}
		if len(dropped) != 2 {
			t.Fatalf("expected shop-api SDK and shop-cache types replaces in %s:\n%s", modPath, data)
		}
		edited := strings.Join(kept, "\n")
		if err := os.WriteFile(modPath, []byte(edited), 0o644); err != nil {
			t.Fatal(err)
		}

		result, err = generator.Run(f.schemas["shop-stack"], f.configs["shop-stack"], f.options(repoRoot, paths))
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"stack shop-stack: the implementation of shop-orders, whose go.mod is at go/shop-orders/go.mod, has no replace for example.com/schemas/sdk/go/shop-api and example.com/schemas/types/go/shop-cache, which its module needs to build on its own; the build does not edit go.mod, so add\n\n" +
			strings.Join(dropped, "\n") + "\n\nto its replace directives (D100)"}
		if !reflect.DeepEqual(result.Warnings, want) {
			t.Errorf("stack warnings =\n%q\nwant\n%q", result.Warnings, want)
		}
		if again, err := os.ReadFile(modPath); err != nil || string(again) != edited {
			t.Errorf("build modified %s: %v\n%s", modPath, err, again)
		}
	})

	t.Run("enclosing project go.mod", func(t *testing.T) {
		repoRoot := t.TempDir()
		f := loadFixture(t, servicesRoot)
		paths := fakePaths(repoRoot)
		rootMod := filepath.Join(repoRoot, servergen.ModFile)
		rootModContent := "module example.com/myproject\n\ngo 1.27.3\n"
		if err := os.WriteFile(rootMod, []byte(rootModContent), 0o644); err != nil {
			t.Fatal(err)
		}
		// First build scaffolds implementation.go files under the enclosing go.mod.
		f.build(t, repoRoot, paths, order...)
		// Second build sees existing implementations and warns with relative
		// paths computed from the enclosing repo-root go.mod.
		result, err := generator.Run(f.schemas["shop-stack"], f.configs["shop-stack"], f.options(repoRoot, paths))
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Warnings) == 0 {
			t.Fatalf("expected warnings for enclosing go.mod missing replaces")
		}
		joined := strings.Join(result.Warnings, "\n---\n")
		for _, wantSub := range []string{
			"stack shop-stack: the implementation of shop-orders, whose go.mod is at go.mod, has no replace for",
			"    example.com/schemas/api/shop-orders => ./schemas/dist/api/shop-orders",
			"    example.com/schemas/types/go/shop-cache => ./schemas/dist/types/go/shop-cache",
		} {
			if !strings.Contains(joined, wantSub) {
				t.Errorf("missing %q in warnings:\n%s", wantSub, joined)
			}
		}
		if again, err := os.ReadFile(rootMod); err != nil || string(again) != rootModContent {
			t.Errorf("build modified enclosing %s: %v\n%s", rootMod, err, again)
		}
	})
}

// TestStandaloneBuildScaffoldWarnsOnExistingImplementations (D100): running a
// single API build with ImplementationRoot set (as `build --scaffold` does)
// warns when an existing TypeScript, Rust or Go implementation lacks required
// dependencies or go.mod replaces, without modifying the manifest, even when
// RepositoryRoot is empty.
func TestStandaloneBuildScaffoldWarnsOnExistingImplementations(t *testing.T) {
	t.Run("TypeScript", func(t *testing.T) {
		repoRoot := t.TempDir()
		f := loadTypeScriptFixture(t)
		paths := tsFakePaths(repoRoot)
		f.build(t, repoRoot, paths, tsOrder[:len(tsOrder)-1]...)
		f.build(t, repoRoot, paths, "ts-stack")

		shopDir := naming.Default().TypeScriptImplementationDir(repoRoot, "ts-shop")
		pkgPath := filepath.Join(shopDir, "package.json")
		data, err := os.ReadFile(pkgPath)
		if err != nil {
			t.Fatal(err)
		}
		edited := strings.Replace(string(data), "\n    \"@schemas/ts-cache-types\": \"workspace:*\",", "", 1)
		if edited == string(data) {
			t.Fatalf("expected @schemas/ts-cache-types in %s:\n%s", pkgPath, data)
		}
		if err := os.WriteFile(pkgPath, []byte(edited), 0o644); err != nil {
			t.Fatal(err)
		}

		opts := f.options(repoRoot, paths)
		opts.RepositoryRoot = ""
		opts.ImplementationRoot = repoRoot
		result, err := generator.Run(f.schemas["ts-shop"], f.configs["ts-shop"], opts)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{`the implementation of ts-shop, at typescript/ts-shop, does not depend on @schemas/ts-cache-types, which its scaffold depends on now; the build wrote the package's package.json once and does not write it again, so add

    "@schemas/ts-cache-types": "workspace:*"

to its dependencies (D100)`}
		if !reflect.DeepEqual(result.Warnings, want) {
			t.Errorf("standalone TS scaffold warnings =\n%q\nwant\n%q", result.Warnings, want)
		}
		if again, err := os.ReadFile(pkgPath); err != nil || string(again) != edited {
			t.Errorf("standalone build modified %s", pkgPath)
		}
	})

	t.Run("Rust", func(t *testing.T) {
		repoRoot := t.TempDir()
		f := loadRustFixture(t)
		paths := rustFakePaths(repoRoot)
		f.build(t, repoRoot, paths, rustOrder[:len(rustOrder)-1]...)

		manifestPath := filepath.Join(naming.Default().RustImplementationDir(repoRoot, "rs-stock"), "Cargo.toml")
		data, err := os.ReadFile(manifestPath)
		if err != nil {
			t.Fatal(err)
		}
		var kept, dropped []string
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "axum = ") {
				dropped = append(dropped, "    "+line)
				continue
			}
			kept = append(kept, line)
		}
		if len(dropped) != 1 {
			t.Fatalf("expected axum in %s:\n%s", manifestPath, data)
		}
		edited := strings.Join(kept, "\n")
		if err := os.WriteFile(manifestPath, []byte(edited), 0o644); err != nil {
			t.Fatal(err)
		}

		opts := f.options(repoRoot, paths)
		opts.RepositoryRoot = ""
		opts.ImplementationRoot = repoRoot
		result, err := generator.Run(f.schemas["rs-stock"], f.configs["rs-stock"], opts)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"the implementation of rs-stock, at rust/rs-stock, does not depend on axum, which its scaffold depends on now; the build wrote the crate's Cargo.toml once and does not write it again, so add\n\n" +
			strings.Join(dropped, "\n") + "\n\nto its [dependencies] (D100)"}
		if !reflect.DeepEqual(result.Warnings, want) {
			t.Errorf("standalone Rust scaffold warnings =\n%q\nwant\n%q", result.Warnings, want)
		}
		if again, err := os.ReadFile(manifestPath); err != nil || string(again) != edited {
			t.Errorf("standalone build modified %s", manifestPath)
		}
	})

	t.Run("Go", func(t *testing.T) {
		repoRoot := t.TempDir()
		f := loadFixture(t, servicesRoot)
		paths := fakePaths(repoRoot)
		f.build(t, repoRoot, paths, order...)

		modPath := filepath.Join(naming.Default().GoImplementationDir(repoRoot, "shop-orders"), servergen.ModFile)
		data, err := os.ReadFile(modPath)
		if err != nil {
			t.Fatal(err)
		}
		var kept, dropped []string
		for _, line := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "example.com/schemas/types/go/shop-cache => ") {
				dropped = append(dropped, "    "+trimmed)
				continue
			}
			kept = append(kept, line)
		}
		if len(dropped) != 1 {
			t.Fatalf("expected shop-cache replace in %s:\n%s", modPath, data)
		}
		edited := strings.Join(kept, "\n")
		if err := os.WriteFile(modPath, []byte(edited), 0o644); err != nil {
			t.Fatal(err)
		}

		opts := f.options(repoRoot, paths)
		opts.RepositoryRoot = ""
		opts.ImplementationRoot = repoRoot
		result, err := generator.Run(f.schemas["shop-orders"], f.configs["shop-orders"], opts)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"the implementation of shop-orders, whose go.mod is at go/shop-orders/go.mod, has no replace for example.com/schemas/types/go/shop-cache, which its module needs to build on its own; the build does not edit go.mod, so add\n\n" +
			strings.Join(dropped, "\n") + "\n\nto its replace directives (D100)"}
		if !reflect.DeepEqual(result.Warnings, want) {
			t.Errorf("standalone Go scaffold warnings =\n%q\nwant\n%q", result.Warnings, want)
		}
		if again, err := os.ReadFile(modPath); err != nil || string(again) != edited {
			t.Errorf("standalone build modified %s", modPath)
		}
	})
}

func TestMissingImplementationReplacesReportsMalformedGoMod(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, servergen.ModFile)
	if err := os.WriteFile(path, []byte("module example.com/main\nreplace ( example.com/local => ./local )\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := servergen.MissingImplementationReplaces(dir, "example.com/main", nil); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("expected parse error naming %s, got %v", path, err)
	}
}
