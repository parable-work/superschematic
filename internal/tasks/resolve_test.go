package tasks

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/goldentest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/tasks"
)

func TestCovers(t *testing.T) {
	for _, c := range []struct {
		pattern, name string
		want          bool
	}{
		{"go.mod", "go.mod", true},
		{"go.mod", "go.sum", false},
		{"go", "go/main.go", true},
		{"go", "go/pkg/deep/file.go", true},
		{"go", "golang/main.go", false},
		{"go/*.go", "go/main.go", true},
		{"go/*.go", "go/pkg/main.go", false},
		{"go/**", "go/pkg/main.go", true},
		{"go/**/*.go", "go/main.go", true},
		{"go/**/*.go", "go/a/b/main.go", true},
		{"go/**/*.go", "go/a/b/main.rs", false},
		{"**/*.proto", "api/v1/shop.proto", true},
		{"**/testdata", "go/pkg/testdata/golden.json", true},
		{"schemas/services/*/src", "schemas/services/shop-api/src/api.schema.ts", true},
		{"schemas/services/*/src", "schemas/services/shop-api/package.json", false},
		{"docs/[a-c]*.md", "docs/build.md", true},
		{"docs/[a-c]*.md", "docs/readme.md", false},
		{"a/b/c", "a/b", false},
	} {
		require.Equal(t, c.want, Covers(c.pattern, c.name), "%s covers %s", c.pattern, c.name)
	}
}

func TestCheckPattern(t *testing.T) {
	for _, ok := range []string{"go", "go/**", "go/**/*.go", "**/*.proto", "a/b/c.txt", "docs/[a-c]*.md"} {
		require.NoError(t, CheckPattern(ok), ok)
	}
	for pattern, want := range map[string]string{
		"":          "is empty",
		"/etc":      "is absolute",
		"../other":  "leaves the repository",
		".":         "leaves the repository or names all of it",
		"a//b":      "not in its shortest form",
		"a/./b":     "not in its shortest form",
		`a\b`:       "backslash",
		"go/**.go":  "holds ** inside a segment",
		"docs/[a-c": "is no pattern",
	} {
		require.ErrorContains(t, CheckPattern(pattern), want, pattern)
	}
}

func resolve(t *testing.T, files map[string]MemoryFile, kind, spec string) (registry.TaskResolution, error) {
	t.Helper()
	resolver, ok := testRegistry(t).TaskResolver(kind)
	require.True(t, ok)
	res, err := resolver.Resolve(registry.TaskResolveRequest{Tree: MemoryTree(FormatSHA1, files), Task: "task", Spec: json.RawMessage(spec)})
	sort.Strings(res.Paths)
	return res, err
}

func TestPathResolver(t *testing.T) {
	files := testFiles()
	res, err := resolve(t, files, ir.TaskPathInput, `{"paths":["go","go.mod"]}`)
	require.NoError(t, err)
	require.Equal(t, []string{"go.mod", "go/main.go", "go/main_test.go"}, res.Paths)

	res, err = resolve(t, files, ir.TaskPathInput, `{"paths":["go"],"exclude":["**/*_test.go"]}`)
	require.NoError(t, err)
	require.Equal(t, []string{"go/main.go"}, res.Paths)

	// A glob may cover nothing: a repository with no .proto file has none
	// to read.
	res, err = resolve(t, files, ir.TaskPathInput, `{"paths":["**/*.proto"]}`)
	require.NoError(t, err)
	require.Empty(t, res.Paths)

	// A path with no wildcard that covers nothing is a slip, or a file a
	// task writes.
	_, err = resolve(t, files, ir.TaskPathInput, `{"paths":["schemas/dist"]}`)
	require.ErrorContains(t, err, `path "schemas/dist" covers no tracked file of the commit; a file a task writes is read through uses`)

	_, err = resolve(t, files, ir.TaskPathInput, `{"paths":["../outside"]}`)
	require.ErrorContains(t, err, "leaves the repository")
}

func TestSchemaResolver(t *testing.T) {
	files := testFiles()

	// shop-api names shop-db by its package; nothing names shop, whose
	// name is a part of both names and not a whole name in either.
	res, err := resolve(t, files, ir.TaskSchemaInput, `{"service":"shop-api","root":"schemas"}`)
	require.NoError(t, err)
	require.Equal(t, []string{
		"schemas/services/shop-api/package.json",
		"schemas/services/shop-api/schema.config.ts",
		"schemas/services/shop-api/src/api.schema.ts",
		"schemas/services/shop-db/package.json",
		"schemas/services/shop-db/schema.config.ts",
		"schemas/services/shop-db/src/db.schema.ts",
		"schemas/tsconfig.base.json",
	}, res.Paths)
	require.Empty(t, res.Generated)
	// The naming file is in the set by what it says, and not as a file.
	require.Len(t, res.Values, 1)
	require.Equal(t, "naming schemas/superschematic.toml", res.Values[0].Name)

	// A service that names none is itself and the root's shared workspace config files.
	res, err = resolve(t, files, ir.TaskSchemaInput, `{"service":"shop-db"}`)
	require.NoError(t, err)
	require.Len(t, res.Paths, 4)

	// The data forms name a service by its directory's name.
	files["schemas/services/shop/schema.config.yaml"] = MemoryFile{Data: []byte("name: shop\nkind: General\ndependencies:\n  - name: shop-db\n    kind: DB\n")}
	res, err = resolve(t, files, ir.TaskSchemaInput, `{"service":"shop"}`)
	require.NoError(t, err)
	require.Contains(t, res.Paths, "schemas/services/shop-db/src/db.schema.ts")
	require.NotContains(t, res.Paths, "schemas/services/shop-api/src/api.schema.ts")

	// Two schemas roots hold a shop-api.
	_, err = resolve(t, files, ir.TaskSchemaInput, `{"service":"shop-api"}`)
	require.ErrorContains(t, err, `the commit holds a schema service shop-api under 2 schemas roots ("other/schemas", "schemas"); name one with root`)
	_, err = resolve(t, files, ir.TaskSchemaInput, `{"service":"shop-web"}`)
	require.ErrorContains(t, err, "the commit holds no schema service shop-web")
	_, err = resolve(t, files, ir.TaskSchemaInput, `{"service":"shop-db","root":"other/schemas"}`)
	require.ErrorContains(t, err, "the commit holds no schema service shop-db under other/schemas/services")
}

func TestSchemaResolverNarrowsNonServiceFilesAndSupportsExclude(t *testing.T) {
	t.Run("unreferenced sibling directories and unrelated root files are omitted", func(t *testing.T) {
		files := testFiles()
		files["schemas/package.json"] = MemoryFile{Data: []byte(`{"name":"schemas-root","private":true}`)}
		files["schemas/bun.lock"] = MemoryFile{Data: []byte("{}\n")}
		files["schemas/Makefile"] = MemoryFile{Data: []byte("all:\n\t@true\n")}
		files["schemas/README.md"] = MemoryFile{Data: []byte("# schemas\n")}
		files["schemas/data/seed.json"] = MemoryFile{Data: []byte(`{"seed":true}`)}
		files["schemas/data/nested/fixtures.yaml"] = MemoryFile{Data: []byte("rows: []\n")}
		files["schemas/docs/guide.md"] = MemoryFile{Data: []byte("# guide\n")}
		files["schemas/shared/unused.ts"] = MemoryFile{Data: []byte("export const unused = 1;\n")}

		res, err := resolve(t, files, ir.TaskSchemaInput, `{"service":"shop-db","root":"schemas"}`)
		require.NoError(t, err)
		// Root workspace manifests/configs stay included.
		require.Contains(t, res.Paths, "schemas/package.json")
		require.Contains(t, res.Paths, "schemas/bun.lock")
		require.Contains(t, res.Paths, "schemas/tsconfig.base.json")
		// Unreferenced sibling dirs and unrelated root files are omitted.
		require.NotContains(t, res.Paths, "schemas/data/seed.json")
		require.NotContains(t, res.Paths, "schemas/data/nested/fixtures.yaml")
		require.NotContains(t, res.Paths, "schemas/docs/guide.md")
		require.NotContains(t, res.Paths, "schemas/shared/unused.ts")
		require.NotContains(t, res.Paths, "schemas/services/_drafts/notes.md")
		require.NotContains(t, res.Paths, "schemas/Makefile")
		require.NotContains(t, res.Paths, "schemas/README.md")

		// Project behaviors and [tasks.sections] schemas named in superschematic.toml
		// stay in the shared set.
		files["schemas/superschematic.toml"] = MemoryFile{Data: []byte(
			"npm_scope = \"@acme\"\nbehaviors = \"behaviors\"\n[tasks.sections.forge]\ntask = \"forge/task.schema.json\"\n",
		)}
		files["schemas/behaviors/custom.behavior.ts"] = MemoryFile{Data: []byte("export class Custom {}\n")}
		files["schemas/forge/task.schema.json"] = MemoryFile{Data: []byte(`{"type":"object"}`)}
		res, err = resolve(t, files, ir.TaskSchemaInput, `{"service":"shop-db","root":"schemas"}`)
		require.NoError(t, err)
		require.Contains(t, res.Paths, "schemas/behaviors/custom.behavior.ts")
		require.Contains(t, res.Paths, "schemas/forge/task.schema.json")
		require.NotContains(t, res.Paths, "schemas/data/seed.json")
	})

	t.Run("relative imports, transitive shared refs, tsconfig extends/paths, and shared packages are followed", func(t *testing.T) {
		files := testFiles()
		files["schemas/tsconfig.base.json"] = MemoryFile{Data: []byte(`{
			"extends": "./config/tsconfig.strict.json",
			"compilerOptions": {
				"paths": {
					"@acme/shop-db": ["./services/shop-db/src/index.ts"],
					"@acme/common/*": ["./shared/common/*"]
				}
			}
		}`)}
		files["schemas/config/tsconfig.strict.json"] = MemoryFile{Data: []byte(`{"compilerOptions":{"strict":true}}`)}
		files["schemas/shared/helpers.ts"] = MemoryFile{Data: []byte(`import { leaf } from "./leaf.js"; export const h = leaf;`)}
		files["schemas/shared/leaf.ts"] = MemoryFile{Data: []byte(`export const leaf = 42;`)}
		files["schemas/shared/common/ids.ts"] = MemoryFile{Data: []byte(`export type ID = string;`)}
		files["schemas/shared-pkg/package.json"] = MemoryFile{Data: []byte(`{"name":"@acme/shared-pkg"}`)}
		files["schemas/shared-pkg/index.ts"] = MemoryFile{Data: []byte(`import { ShopDb } from "@acme/shop-db"; export const ref = ShopDb;`)}
		files["schemas/data/unrelated.json"] = MemoryFile{Data: []byte(`{"ok":true}`)}

		// shop-api imports helpers via relative path and ids via tsconfig path alias.
		files["schemas/services/shop-api/src/api.schema.ts"] = MemoryFile{Data: []byte(
			`import { h } from "../../../shared/helpers";` + "\n" +
				`import type { ID } from "@acme/common/ids";` + "\n" +
				`export class Products { id: ID; v = h; }` + "\n",
		)}
		// shop (isolated service) imports @acme/shared-pkg which transitively names shop-db.
		files["schemas/services/shop/src/shop.schema.yaml"] = MemoryFile{Data: []byte(
			"name: shop\nimports:\n  - '@acme/shared-pkg'\n",
		)}

		apiRes, err := resolve(t, files, ir.TaskSchemaInput, `{"service":"shop-api","root":"schemas"}`)
		require.NoError(t, err)
		require.Contains(t, apiRes.Paths, "schemas/config/tsconfig.strict.json")
		require.Contains(t, apiRes.Paths, "schemas/shared/helpers.ts")
		require.Contains(t, apiRes.Paths, "schemas/shared/leaf.ts")
		require.Contains(t, apiRes.Paths, "schemas/shared/common/ids.ts")
		require.NotContains(t, apiRes.Paths, "schemas/data/unrelated.json")
		require.NotContains(t, apiRes.Paths, "schemas/shared-pkg/index.ts")

		// shop-db does not import helpers or common/ids, so it only gets root tsconfig + extends.
		dbRes, err := resolve(t, files, ir.TaskSchemaInput, `{"service":"shop-db","root":"schemas"}`)
		require.NoError(t, err)
		require.Contains(t, dbRes.Paths, "schemas/config/tsconfig.strict.json")
		require.NotContains(t, dbRes.Paths, "schemas/shared/helpers.ts")
		require.NotContains(t, dbRes.Paths, "schemas/shared/common/ids.ts")
		require.NotContains(t, dbRes.Paths, "schemas/data/unrelated.json")

		// shop reaches @acme/shared-pkg and transitively shop-db through it.
		shopRes, err := resolve(t, files, ir.TaskSchemaInput, `{"service":"shop","root":"schemas"}`)
		require.NoError(t, err)
		require.Contains(t, shopRes.Paths, "schemas/shared-pkg/index.ts")
		require.Contains(t, shopRes.Paths, "schemas/services/shop-db/src/db.schema.ts")
		require.NotContains(t, shopRes.Paths, "schemas/shared/helpers.ts")
		require.NotContains(t, shopRes.Paths, "schemas/data/unrelated.json")
	})

	t.Run("exclude filters paths on both schema input spec and schema family units", func(t *testing.T) {
		files := testFiles()
		files["schemas/bun.lock"] = MemoryFile{Data: []byte("{}\n")}
		files["schemas/shared/extra.ts"] = MemoryFile{Data: []byte("export const x = 1;\n")}
		files["schemas/services/shop-db/src/db.schema.ts"] = MemoryFile{Data: []byte(
			`import { x } from "../../../shared/extra"; export class Product { x = x; }` + "\n",
		)}

		res, err := resolve(t, files, ir.TaskSchemaInput, `{"service":"shop-db","root":"schemas","exclude":["schemas/bun.lock","schemas/shared"]}`)
		require.NoError(t, err)
		require.Contains(t, res.Paths, "schemas/tsconfig.base.json")
		require.NotContains(t, res.Paths, "schemas/bun.lock")
		require.NotContains(t, res.Paths, "schemas/shared/extra.ts")

		// Invalid exclude pattern is rejected.
		_, err = resolve(t, files, ir.TaskSchemaInput, `{"service":"shop-db","root":"schemas","exclude":["../outside"]}`)
		require.ErrorContains(t, err, "schema exclude")

		// unitsSchema propagates exclude into every discovered unit's spec.
		resolver, ok := testRegistry(t).TaskResolver(ir.TaskSchemaInput)
		require.True(t, ok)
		units, err := resolver.Units(registry.TaskUnitsRequest{
			Tree: MemoryTree(FormatSHA1, files),
			Spec: json.RawMessage(`{"root":"schemas","exclude":["schemas/bun.lock"]}`),
		})
		require.NoError(t, err)
		require.NotEmpty(t, units)
		for _, u := range units {
			var spec SchemaSpec
			require.NoError(t, json.Unmarshal(u.Spec, &spec))
			require.Equal(t, []string{"schemas/bun.lock"}, spec.Exclude)
		}
	})

	t.Run("parent-directory reference to schemas root does not sweep sibling directories", func(t *testing.T) {
		files := testFiles()
		files["schemas/data/seed.json"] = MemoryFile{Data: []byte(`{"seed":true}`)}
		files["schemas/data/nested/fixtures.yaml"] = MemoryFile{Data: []byte("rows: []\n")}
		files["schemas/shared/helpers.ts"] = MemoryFile{Data: []byte("export const helper = 1;\n")}
		files["schemas/services/shop-db/check.test.ts"] = MemoryFile{Data: []byte(
			`import { join } from "node:path";` + "\n" +
				`const root = join(import.meta.dir, "../..");` + "\n" +
				`export const dir = root;` + "\n",
		)}
		files["schemas/services/shop-db/src/deep.test.ts"] = MemoryFile{Data: []byte(
			`const root = "../../..";` + "\n" +
				`export const r = root;` + "\n",
		)}

		res, err := resolve(t, files, ir.TaskSchemaInput, `{"service":"shop-db","root":"schemas"}`)
		require.NoError(t, err)
		require.Contains(t, res.Paths, "schemas/tsconfig.base.json")
		require.NotContains(t, res.Paths, "schemas/data/seed.json")
		require.NotContains(t, res.Paths, "schemas/data/nested/fixtures.yaml")
		require.NotContains(t, res.Paths, "schemas/shared/helpers.ts")
	})
}

func TestSchemaResolverReadsTheNamingFilesCacheInputs(t *testing.T) {
	files := testFiles()
	files["schemas/superschematic.toml"] = MemoryFile{Data: []byte("[cache]\ninputs = [\"permissions.yaml\", \"gen/roles.json\"]\n")}
	files["permissions.yaml"] = MemoryFile{Data: []byte("roles: []\n")}
	res, err := resolve(t, files, ir.TaskSchemaInput, `{"service":"shop-db"}`)
	require.NoError(t, err)
	require.Contains(t, res.Paths, "permissions.yaml", "an entry is relative to the parent of the schemas root")
	// One the commit does not hold is a file a task writes.
	require.Equal(t, []registry.TaskGeneratedPath{{Path: "gen/roles.json", From: "schemas/superschematic.toml"}}, res.Generated)
}

func TestSchemaResolverTakesAFileItCannotReadToNameEveryService(t *testing.T) {
	files := testFiles()
	files["schemas/services/shop-db/src/big.schema.json"] = MemoryFile{Data: bytes.Repeat([]byte("x"), ManifestLimit+1)}
	res, err := resolve(t, files, ir.TaskSchemaInput, `{"service":"shop-db"}`)
	require.NoError(t, err)
	require.Contains(t, res.Paths, "schemas/services/shop/src/shop.schema.yaml")
	require.Contains(t, res.Paths, "schemas/services/shop-api/src/api.schema.ts")

	// A file with a NUL byte holds no name, whatever bytes it has.
	files = testFiles()
	files["schemas/services/shop-db/src/logo.schema.json"] = MemoryFile{Data: []byte("\x00@acme/shop-api\x00")}
	res, err = resolve(t, files, ir.TaskSchemaInput, `{"service":"shop-db"}`)
	require.NoError(t, err)
	require.NotContains(t, res.Paths, "schemas/services/shop-api/src/api.schema.ts")
}

func TestSchemaResolverIgnoresCommentsAndMarkdown(t *testing.T) {
	t.Run("typescript line and block comments do not reach other services", func(t *testing.T) {
		files := testFiles()
		files["schemas/services/shop-db/src/db.schema.ts"] = MemoryFile{Data: []byte(
			"// Read by @acme/shop-api and shop.\n" +
				"/* Also referenced in prose: shop-api */\n" +
				"export class Product {}\n",
		)}
		res, err := resolve(t, files, ir.TaskSchemaInput, `{"service":"shop-db"}`)
		require.NoError(t, err)
		require.NotContains(t, res.Paths, "schemas/services/shop-api/src/api.schema.ts")
		require.NotContains(t, res.Paths, "schemas/services/shop/src/shop.schema.yaml")
	})

	t.Run("yaml and toml hash comments do not reach other services", func(t *testing.T) {
		files := testFiles()
		files["schemas/services/shop/src/shop.schema.yaml"] = MemoryFile{Data: []byte(
			"# Previously depended on shop-db and @acme/shop-api\n" +
				"name: shop # not shop-db\n",
		)}
		files["schemas/services/shop/meta.toml"] = MemoryFile{Data: []byte(
			"# See shop-api and shop-db\n" +
				"owner = \"core\" # shop-api\n",
		)}
		res, err := resolve(t, files, ir.TaskSchemaInput, `{"service":"shop"}`)
		require.NoError(t, err)
		require.NotContains(t, res.Paths, "schemas/services/shop-db/src/db.schema.ts")
		require.NotContains(t, res.Paths, "schemas/services/shop-api/src/api.schema.ts")
	})

	t.Run("markdown files name nothing but stay in owning service paths", func(t *testing.T) {
		files := testFiles()
		files["schemas/services/shop-db/README.MD"] = MemoryFile{Data: []byte(
			"# shop-db\nConsumed by @acme/shop-api and shop.\n",
		)}
		files["schemas/services/shop-db/docs/guide.mdx"] = MemoryFile{Data: []byte(
			"import Foo from '@acme/shop-api';\nSee shop.\n",
		)}
		files["schemas/services/shop-db/docs/CHANGELOG.md"] = MemoryFile{Data: bytes.Repeat([]byte("x"), ManifestLimit+1)}
		res, err := resolve(t, files, ir.TaskSchemaInput, `{"service":"shop-db"}`)
		require.NoError(t, err)
		require.NotContains(t, res.Paths, "schemas/services/shop-api/src/api.schema.ts")
		require.NotContains(t, res.Paths, "schemas/services/shop/src/shop.schema.yaml")
		require.Contains(t, res.Paths, "schemas/services/shop-db/README.MD")
		require.Contains(t, res.Paths, "schemas/services/shop-db/docs/guide.mdx")
		require.Contains(t, res.Paths, "schemas/services/shop-db/docs/CHANGELOG.md")
	})

	t.Run("glob string before import still reaches target service", func(t *testing.T) {
		files := testFiles()
		files["schemas/services/shop/src/check.ts"] = MemoryFile{Data: []byte(
			"const globs = [\"schemas/**/*.ts\"];\n" +
				"import { ShopDb } from \"@acme/shop-db\";\n" +
				"export const used = [globs, ShopDb];\n",
		)}
		res, err := resolve(t, files, ir.TaskSchemaInput, `{"service":"shop"}`)
		require.NoError(t, err)
		require.Contains(t, res.Paths, "schemas/services/shop-db/src/db.schema.ts")
	})

	t.Run("typescript triple-slash directive still reaches target service", func(t *testing.T) {
		files := testFiles()
		files["schemas/services/shop/src/types.d.ts"] = MemoryFile{Data: []byte(
			"/// <reference path=\"../../shop-db/src/db.schema.ts\" />\n" +
				"// Not a directive: shop-api\n",
		)}
		res, err := resolve(t, files, ir.TaskSchemaInput, `{"service":"shop"}`)
		require.NoError(t, err)
		require.Contains(t, res.Paths, "schemas/services/shop-db/src/db.schema.ts")
		require.NotContains(t, res.Paths, "schemas/services/shop-api/src/api.schema.ts")
	})

	t.Run("jsonc and tsconfig strip comments while plain json scans raw bytes", func(t *testing.T) {
		files := testFiles()
		files["schemas/services/shop/tsconfig.json"] = MemoryFile{Data: []byte(
			"{\n  // Do not depend on shop-api\n  /* @acme/shop-api */\n  \"compilerOptions\": {}\n}\n",
		)}
		files["schemas/services/shop/tsconfig.test.json"] = MemoryFile{Data: []byte(
			"{ // shop-api\n}\n",
		)}
		files["schemas/services/shop/settings.jsonc"] = MemoryFile{Data: []byte(
			"{ /* shop-api */ \"ok\": true }\n",
		)}
		res, err := resolve(t, files, ir.TaskSchemaInput, `{"service":"shop"}`)
		require.NoError(t, err)
		require.NotContains(t, res.Paths, "schemas/services/shop-api/src/api.schema.ts")

		// A plain .schema.json file (not tsconfig*.json) is scanned raw without comment stripping.
		files["schemas/services/shop/src/extra.schema.json"] = MemoryFile{Data: []byte("// shop-db\n")}
		res, err = resolve(t, files, ir.TaskSchemaInput, `{"service":"shop"}`)
		require.NoError(t, err)
		require.Contains(t, res.Paths, "schemas/services/shop-db/src/db.schema.ts")
		require.NotContains(t, res.Paths, "schemas/services/shop-api/src/api.schema.ts")
	})
}

func TestSchemaResolverIgnoresEnumStringLiteralsAndFollowsRealRefs(t *testing.T) {
	baseFiles := func() map[string]MemoryFile {
		f := func(s string) MemoryFile { return MemoryFile{Data: []byte(s)} }
		return map[string]MemoryFile{
			"schemas/superschematic.toml":                  f("npm_scope = \"@acme\"\n"),
			"schemas/tsconfig.base.json":                   f(`{"compilerOptions":{"strict":true}}`),
			"schemas/services/enums/package.json":          f(`{"name":"@acme/enums"}`),
			"schemas/services/enums/schema.config.ts":      f("import { defineConfig } from \"@superschematic/schema-config\";\nexport default defineConfig({ name: \"enums\", outputs: { api: { enabled: false } } });\n"),
			"schemas/services/enums/src/enums.schema.ts":   f("export enum Peer {\n  API = 'api',\n  WORKER = 'worker',\n}\nconst re = /['\"]/g;\nconst fake = \"import { X } from '@acme/api'\";\nexport const meta = { re, fake };\n"),
			"schemas/services/enums/fixtures/cases.json":   f(`{"rule":"Stored in lower case as api stores it; see services/worker/main.go"}`),
			"schemas/services/enums/src/enums.test.ts":     f("import { Req } from \"@acme/api\";\nexport const t = Req;\n"),
			"schemas/services/api/package.json":            f(`{"name":"@acme/api"}`),
			"schemas/services/api/schema.config.ts":        f("import { defineConfig } from \"@superschematic/schema-config\";\nexport default defineConfig({ name: \"api\" });\n"),
			"schemas/services/api/src/api.schema.ts":       f("import { Peer } from \"@acme/enums\";\nexport class Req { peer: Peer; }\n"),
			"schemas/services/worker/package.json":         f(`{"name":"@acme/worker"}`),
			"schemas/services/worker/schema.config.ts":     f("import { defineConfig } from \"@superschematic/schema-config\";\nexport default defineConfig({ name: \"worker\" });\n"),
			"schemas/services/worker/src/worker.schema.ts": f("import { Peer } from \"@acme/enums\";\nexport class Job { peer: Peer; }\n"),
			"schemas/services/dep/package.json":            f(`{"name":"@acme/dep"}`),
			"schemas/services/dep/schema.config.ts":        f("import { defineConfig } from \"@superschematic/schema-config\";\nexport default defineConfig({ name: \"dep\" });\n"),
			"schemas/services/dep/src/dep.schema.ts":       f("export class Dep { id: string; }\n"),
		}
	}

	t.Run("leaf enum literals, config output keys, non-schema fixtures, and test files do not reach peer services", func(t *testing.T) {
		res, err := resolve(t, baseFiles(), ir.TaskSchemaInput, `{"service":"enums","root":"schemas"}`)
		require.NoError(t, err)
		require.Contains(t, res.Paths, "schemas/services/enums/src/enums.schema.ts")
		require.Contains(t, res.Paths, "schemas/services/enums/fixtures/cases.json")
		require.NotContains(t, res.Paths, "schemas/services/api/src/api.schema.ts")
		require.NotContains(t, res.Paths, "schemas/services/worker/src/worker.schema.ts")
		require.NotContains(t, res.Paths, "schemas/services/dep/src/dep.schema.ts")
	})

	t.Run("real cross-service references in config, manifests, and TS imports are followed", func(t *testing.T) {
		cases := []struct {
			name    string
			mutate  func(map[string]MemoryFile)
			wantDep bool
		}{
			{
				name: "schema.config.ts inline service sentinel",
				mutate: func(m map[string]MemoryFile) {
					m["schemas/services/api/schema.config.ts"] = MemoryFile{Data: []byte(
						"import { defineConfig, service, SchemaKind } from \"@superschematic/schema-config\";\n" +
							"export default defineConfig({ name: \"api\", dependencies: [service({ name: \"dep\", kind: SchemaKind.DB })] });\n",
					)}
				},
				wantDep: true,
			},
			{
				name: "package.json dependency",
				mutate: func(m map[string]MemoryFile) {
					m["schemas/services/api/package.json"] = MemoryFile{Data: []byte(`{"name":"@acme/api","dependencies":{"@acme/dep":"workspace:*"}}`)}
				},
				wantDep: true,
			},
			{
				name: "tsconfig.json references",
				mutate: func(m map[string]MemoryFile) {
					m["schemas/services/api/tsconfig.json"] = MemoryFile{Data: []byte(`{"references":[{"path":"../dep"}]}`)}
				},
				wantDep: true,
			},
			{
				name: "tsconfig.json paths alias imported in TS",
				mutate: func(m map[string]MemoryFile) {
					m["schemas/tsconfig.base.json"] = MemoryFile{Data: []byte(`{"compilerOptions":{"paths":{"@alias/dep-pkg":["./services/dep/src/dep.schema.ts"]}}}`)}
					m["schemas/services/api/src/api.schema.ts"] = MemoryFile{Data: []byte("import { Dep } from \"@alias/dep-pkg\";\nexport class Req { d: Dep; }\n")}
				},
				wantDep: true,
			},
			{
				name: "TS scoped package import",
				mutate: func(m map[string]MemoryFile) {
					m["schemas/services/api/src/api.schema.ts"] = MemoryFile{Data: []byte("import type { Dep } from \"@acme/dep/src/dep.schema\";\nexport class Req { d: Dep; }\n")}
				},
				wantDep: true,
			},
			{
				name: "TS relative re-export across services",
				mutate: func(m map[string]MemoryFile) {
					m["schemas/services/api/src/api.schema.ts"] = MemoryFile{Data: []byte("export { Dep } from \"../../dep/src/dep.schema\";\n")}
				},
				wantDep: true,
			},
			{
				name: "TS require call",
				mutate: func(m map[string]MemoryFile) {
					m["schemas/services/api/src/api.schema.ts"] = MemoryFile{Data: []byte("const d = require(\"@acme/dep\");\nexport const x = d;\n")}
				},
				wantDep: true,
			},
			{
				name: "TS inline service sentinel inside schema file",
				mutate: func(m map[string]MemoryFile) {
					m["schemas/services/api/src/api.schema.ts"] = MemoryFile{Data: []byte("const target = service({ name: 'dep', kind: 'DB' });\nexport const x = target;\n")}
				},
				wantDep: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				files := baseFiles()
				tc.mutate(files)
				res, err := resolve(t, files, ir.TaskSchemaInput, `{"service":"api","root":"schemas"}`)
				require.NoError(t, err)
				require.Equal(t, tc.wantDep, slicesContains(res.Paths, "schemas/services/dep/src/dep.schema.ts"))
				require.NotContains(t, res.Paths, "schemas/services/worker/src/worker.schema.ts")
			})
		}
	})
}

func TestSchemaResolverSeparatesSchemaDepsFromSidecarAuthoringImports(t *testing.T) {
	f := func(s string) MemoryFile { return MemoryFile{Data: []byte(s)} }
	baseFiles := func() map[string]MemoryFile {
		return map[string]MemoryFile{
			"schemas/superschematic.toml":                        f("npm_scope = \"@acme\"\n"),
			"schemas/tsconfig.base.json":                         f(`{"compilerOptions":{"strict":true}}`),
			"schemas/services/svc-shared/package.json":           f(`{"name":"@acme/svc-shared"}`),
			"schemas/services/svc-shared/schema.config.ts":       f("export default defineConfig({ name: \"svc-shared\", kind: SchemaKind.General });\n"),
			"schemas/services/svc-shared/src/shared.schema.ts":   f("export class SharedId { id: string; }\n"),
			"schemas/services/svc-helper-dep/package.json":       f(`{"name":"@acme/svc-helper-dep"}`),
			"schemas/services/svc-helper-dep/schema.config.ts":   f("export default defineConfig({ name: \"svc-helper-dep\", kind: SchemaKind.General });\n"),
			"schemas/services/svc-helper-dep/src/dep.schema.ts":  f("export class HelperDep { id: string; }\n"),
			"schemas/services/svc-a/package.json":                f(`{"name":"@acme/svc-a"}`),
			"schemas/services/svc-a/tsconfig.json":               f(`{"extends":"../../tsconfig.base.json","include":["schema.config.ts","deploy.values.ts","src/**/*.ts"]}`),
			"schemas/services/svc-a/schema.config.ts":            f("export default defineConfig({ name: \"svc-a\", kind: SchemaKind.API, dependencies: [service({ name: \"svc-shared\", kind: SchemaKind.General })] });\n"),
			"schemas/services/svc-a/src/a.schema.ts":             f("import { SharedId } from \"@acme/svc-shared\";\nexport class Record { ref: SharedId; }\n"),
			"schemas/services/svc-a/deploy.values.ts":            f("import { workloads } from \"../deploy-model/model\";\nexport default { workloads, config: service({ name: \"svc-a\", kind: SchemaKind.API }) };\n"),
			"schemas/services/deploy-model/package.json":         f(`{"name":"@acme/deploy-model"}`),
			"schemas/services/deploy-model/schema.config.ts":     f("export default defineConfig({ name: \"deploy-model\", kind: SchemaKind.General, outputs: {} });\n"),
			"schemas/services/deploy-model/argo.config.ts":       f("import { workloads } from \"./model\";\nexport default { workloads };\n"),
			"schemas/services/deploy-model/model/index.ts":       f("export * from \"./workloads\";\n"),
			"schemas/services/deploy-model/model/workloads.ts":   f("import unrelatedCfg from \"../../svc-unrelated/schema.config\";\nexport const workloads = [unrelatedCfg];\n"),
			"schemas/services/svc-unrelated/package.json":        f(`{"name":"@acme/svc-unrelated"}`),
			"schemas/services/svc-unrelated/schema.config.ts":    f("export default defineConfig({ name: \"svc-unrelated\", kind: SchemaKind.API });\n"),
			"schemas/services/svc-unrelated/src/other.schema.ts": f("export class Unrelated { id: string; }\n"),
			"schemas/services/svc-unrelated/deploy.values.ts":    f("import { workloads } from \"../deploy-model/model\";\nexport default { workloads };\n"),
			"schemas/shared/unused-deploy-note.ts":               f("export const unused = true;\n"),
		}
	}

	t.Run("sidecar deploy imports stay tracked at file granularity without dragging unrelated service schemas", func(t *testing.T) {
		tree := MemoryTree(FormatSHA1, baseFiles())
		root := SchemaRoots(tree)[0]
		set, err := SchemaInputSet(tree, root, "svc-a", nil)
		require.NoError(t, err)

		// Schema service dependencies cover only real schema deps, not deploy carriers or unrelated services.
		require.Equal(t, []string{"svc-a", "svc-shared"}, set.Services)

		// Authoring-imported files stay in set.Paths so deploy generation never misses an edit.
		require.Contains(t, set.Paths, "schemas/services/svc-a/deploy.values.ts")
		require.Contains(t, set.Paths, "schemas/services/deploy-model/model/index.ts")
		require.Contains(t, set.Paths, "schemas/services/deploy-model/model/workloads.ts")
		require.Contains(t, set.Paths, "schemas/services/svc-unrelated/schema.config.ts")

		// Unrelated service schema sources and unrelated sidecar documents stay out of set.Paths.
		require.NotContains(t, set.Paths, "schemas/services/svc-unrelated/src/other.schema.ts")
		require.NotContains(t, set.Paths, "schemas/services/svc-unrelated/deploy.values.ts")
		require.NotContains(t, set.Paths, "schemas/services/deploy-model/argo.config.ts")
		require.NotContains(t, set.Paths, "schemas/shared/unused-deploy-note.ts")

		// The deploy carrier's own build still tracks its model and imported schema configs, not unrelated src/*.schema.ts.
		carrierSet, err := SchemaInputSet(tree, root, "deploy-model", nil)
		require.NoError(t, err)
		require.Equal(t, []string{"deploy-model"}, carrierSet.Services)
		require.Contains(t, carrierSet.Paths, "schemas/services/deploy-model/argo.config.ts")
		require.Contains(t, carrierSet.Paths, "schemas/services/deploy-model/model/index.ts")
		require.Contains(t, carrierSet.Paths, "schemas/services/deploy-model/model/workloads.ts")
		require.Contains(t, carrierSet.Paths, "schemas/services/svc-unrelated/schema.config.ts")
		require.NotContains(t, carrierSet.Paths, "schemas/services/svc-unrelated/src/other.schema.ts")
	})

	t.Run("intra-service helper outside src imported by a schema file still contributes schema dependencies", func(t *testing.T) {
		files := baseFiles()
		files["schemas/services/svc-a/local-helper.ts"] = f("import { HelperDep } from \"@acme/svc-helper-dep\";\nexport type LocalRef = HelperDep;\n")
		files["schemas/services/svc-a/src/a.schema.ts"] = f("import { SharedId } from \"@acme/svc-shared\";\nimport type { LocalRef } from \"../local-helper\";\nexport class Record { ref: SharedId; h: LocalRef; }\n")

		tree := MemoryTree(FormatSHA1, files)
		root := SchemaRoots(tree)[0]
		set, err := SchemaInputSet(tree, root, "svc-a", nil)
		require.NoError(t, err)

		require.Equal(t, []string{"svc-a", "svc-helper-dep", "svc-shared"}, set.Services)
		require.Contains(t, set.Paths, "schemas/services/svc-helper-dep/src/dep.schema.ts")
		require.NotContains(t, set.Paths, "schemas/services/svc-unrelated/src/other.schema.ts")
	})

	t.Run("sidecar fallback cannot widen a cached schema closure", func(t *testing.T) {
		files := baseFiles()
		files["schemas/services/svc-a/deploy.values.ts"] = MemoryFile{Data: bytes.Repeat([]byte("x"), ManifestLimit+1)}
		tree := &planTree{TaskTree: MemoryTree(FormatSHA1, files), schemas: map[string]*preparedSchemaRoot{}, imports: map[string]jsReferences{}}
		root := SchemaRoots(tree)[0]
		prep, err := prepareSchemaRoot(tree, root)
		require.NoError(t, err)
		deps, err := prep.reachSchemaDeps(tree, "svc-a")
		require.NoError(t, err)
		require.False(t, deps["svc-unrelated"])
		set, err := SchemaInputSet(tree, root, "svc-a", nil)
		require.NoError(t, err)
		require.Contains(t, set.Paths, "schemas/services/svc-unrelated/src/other.schema.ts")
		deps, err = prep.reachSchemaDeps(tree, "svc-a")
		require.NoError(t, err)
		require.False(t, deps["svc-unrelated"])
	})

	t.Run("oversized sidecar document fails safe in SchemaInputSet without polluting schema-dep closure", func(t *testing.T) {
		files := baseFiles()
		files["schemas/services/svc-a/deploy.values.ts"] = MemoryFile{Data: bytes.Repeat([]byte("x"), ManifestLimit+1)}

		tree := MemoryTree(FormatSHA1, files)
		root := SchemaRoots(tree)[0]
		set, err := SchemaInputSet(tree, root, "svc-a", nil)
		require.NoError(t, err)
		require.Contains(t, set.Paths, "schemas/services/svc-unrelated/src/other.schema.ts")

		prep, err := prepareSchemaRoot(tree, root)
		require.NoError(t, err)
		deps, err := prep.reachSchemaDeps(tree, "svc-a")
		require.NoError(t, err)
		require.True(t, deps["svc-a"])
		require.True(t, deps["svc-shared"])
		require.False(t, deps["svc-unrelated"])
		require.False(t, deps["deploy-model"])
	})
}

func slicesContains(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

func TestHoldsName(t *testing.T) {
	for _, c := range []struct {
		text, name string
		want       bool
	}{
		{`import { ShopDb } from "@acme/shop-db";`, "@acme/shop-db", true},
		{`import { ShopDb } from "@acme/shop-db";`, "shop-db", true},
		{`import { ShopDb } from "@acme/shop-db-types";`, "shop-db", false},
		{`import x from "../shop/src/model";`, "shop", true},
		{`import x from "../shop-api/src/model";`, "shop", false},
		{`authDb: shop_db`, "shop", false},
		{"name: shop\n", "shop", true},
		{"shop", "shop", true},
		{"workshop", "shop", false},
	} {
		require.Equal(t, c.want, holdsName([]byte(c.text), c.name), "%q in %q", c.name, c.text)
	}
}

// git runs git in dir with an identity of its own and no configuration
// of the machine.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_AUTHOR_DATE=2026-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2026-01-01T00:00:00Z",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s: %s", strings.Join(args, " "), out)
	return strings.TrimSpace(string(out))
}

// writeRepo makes a repository of the format with the files committed.
func writeRepo(t *testing.T, format string, files map[string]MemoryFile) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	git(t, dir, "init", "-q", "--object-format="+format, "-b", "main")
	for name, file := range files {
		target := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
		switch file.Mode {
		case ModeSymlink:
			require.NoError(t, os.Symlink(string(file.Data), target))
		case ModeExecutable:
			require.NoError(t, os.WriteFile(target, file.Data, 0o755))
		default:
			require.NoError(t, os.WriteFile(target, file.Data, 0o644))
		}
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "files")
	return dir
}

// TestARepositoryGivesTheTreeItsFilesMake: a commit read through git has
// the entries, the modes and the object ids a memory tree of the same
// files has, in both object formats, so a plan of one is the plan of the
// other.
func TestARepositoryGivesTheTreeItsFilesMake(t *testing.T) {
	files := testFiles()
	files["link"] = MemoryFile{Data: []byte("go/main.go"), Mode: ModeSymlink}
	for _, format := range []string{FormatSHA1, FormatSHA256} {
		t.Run(format, func(t *testing.T) {
			dir := writeRepo(t, format, files)
			repo, err := OpenRepository(filepath.Join(dir, "go"))
			require.NoError(t, err)
			defer func() { require.NoError(t, repo.Close()) }()
			require.Equal(t, format, repo.Format())
			commit, err := repo.Commit("HEAD")
			require.NoError(t, err)
			require.Equal(t, git(t, dir, "rev-parse", "HEAD"), commit)

			tree, err := repo.Tree(commit)
			require.NoError(t, err)
			require.Equal(t, MemoryTree(format, files).Entries(), tree.Entries())
			entry, ok := tree.Entry("scripts/run.sh")
			require.True(t, ok)
			require.Equal(t, ModeExecutable, entry.Mode)

			data, err := tree.Read("go.mod")
			require.NoError(t, err)
			require.Equal(t, "module example.com/shop\n", string(data))
			// A second read goes through the same process.
			data, err = tree.Read("schemas/services/shop-db/package.json")
			require.NoError(t, err)
			require.Equal(t, `{"name": "@acme/shop-db"}`, string(data))
			_, err = tree.Read("go/missing.go")
			require.ErrorContains(t, err, "go/missing.go is not a tracked file of the commit")

			whole, err := repo.File(commit, "docs/readme.md")
			require.NoError(t, err)
			require.Equal(t, "# shop\n", string(whole))
			_, err = repo.File(commit, "docs/none.md")
			require.ErrorContains(t, err, "holds no file docs/none.md")
		})
	}
}

// TestARepositoryReadsCommitsAndNothingElse: a plan is a function of a
// commit. An edit that is not committed, a file git does not track and a
// replace ref change nothing a tree gives.
func TestARepositoryReadsCommitsAndNothingElse(t *testing.T) {
	dir := writeRepo(t, FormatSHA1, testFiles())
	repo, err := OpenRepository(dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, repo.Close()) }()
	commit, err := repo.Commit("HEAD")
	require.NoError(t, err)
	before, err := repo.Tree(commit)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/edited\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "untracked.txt"), []byte("new\n"), 0o644))
	// A replace ref makes git show other bytes under an id.
	other := git(t, dir, "hash-object", "-w", "untracked.txt")
	entry, _ := before.Entry("docs/readme.md")
	git(t, dir, "replace", entry.ID, other)

	after, err := repo.Tree(commit)
	require.NoError(t, err)
	require.Equal(t, before.Entries(), after.Entries())
	data, err := after.Read("go.mod")
	require.NoError(t, err)
	require.Equal(t, "module example.com/shop\n", string(data))
	data, err = after.Read("docs/readme.md")
	require.NoError(t, err)
	require.Equal(t, "# shop\n", string(data), "an id names the bytes it was made from")

	_, err = repo.Commit("--upload-pack=x")
	require.ErrorContains(t, err, "names no commit")
	_, err = repo.Commit("no-such-branch")
	require.ErrorContains(t, err, "names no commit of the repository")
}

func TestATreeBoundsTheFilesAResolverReads(t *testing.T) {
	files := map[string]MemoryFile{
		"big.json":   {Data: bytes.Repeat([]byte("x"), ManifestLimit+1)},
		"small.json": {Data: []byte("{}")},
	}
	dir := writeRepo(t, FormatSHA1, files)
	git(t, dir, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", "-q", dir, "vendor/sub")
	git(t, dir, "commit", "-q", "-m", "submodule")
	repo, err := OpenRepository(dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, repo.Close()) }()
	commit, err := repo.Commit("HEAD")
	require.NoError(t, err)
	tree, err := repo.Tree(commit)
	require.NoError(t, err)

	_, err = tree.Read("big.json")
	var tooLarge *TooLargeError
	require.ErrorAs(t, err, &tooLarge)
	require.Equal(t, int64(ManifestLimit+1), tooLarge.Size)
	// The next read still starts at a header.
	data, err := tree.Read("small.json")
	require.NoError(t, err)
	require.Equal(t, "{}", string(data))
	// The task file itself is read whole.
	whole, err := repo.File(commit, "big.json")
	require.NoError(t, err)
	require.Len(t, whole, ManifestLimit+1)

	sub, ok := tree.Entry("vendor/sub")
	require.True(t, ok)
	require.Equal(t, ModeSubmodule, sub.Mode)
	_, err = tree.Read("vendor/sub")
	require.ErrorContains(t, err, "vendor/sub is a submodule")
}

// renderSchema is a Tasks schema as a loader builds it, with its inputs,
// edges and outputs out of order.
func renderSchema(reverse bool) *ir.Schema {
	no := false
	order := func(inputs ...ir.TaskInput) []ir.TaskInput {
		if reverse {
			for i, j := 0, len(inputs)-1; i < j; i, j = i+1, j-1 {
				inputs[i], inputs[j] = inputs[j], inputs[i]
			}
		}
		return inputs
	}
	path := func(p string) ir.TaskInput {
		return ir.TaskInput{Kind: ir.TaskPathInput, Spec: map[string]any{"paths": []any{p}}}
	}
	return &ir.Schema{
		Name: "repo-tasks",
		Kind: ir.SchemaKindTasks,
		Types: map[string]*ir.TypeDef{
			"Repo": {Name: "Repo", Tasks: &ir.TasksDecl{
				Image: testImage, Platform: "linux/amd64",
				Sections: map[string]map[string]any{"forge": {"tiers": []any{"pr", "nightly"}}},
			}},
			"SchemaBuild": {Name: "SchemaBuild", Task: &ir.TaskDecl{
				Run:     []string{"superschematic", "build-all", "schemas/services"},
				Inputs:  order(ir.TaskInput{Kind: ir.TaskSchemaInput, Spec: map[string]any{"service": "shop-api", "root": "schemas"}}, path("go.mod")),
				Outputs: []ir.TaskOutput{{Name: "sdk", Kind: ir.TaskOutputImage}, {Name: "generated", Paths: []string{"schemas/gen", "schemas/dist"}}},
			}},
			"Lint": {Name: "Lint", Task: &ir.TaskDecl{Run: []string{"golangci-lint", "run"}, Inputs: order(path("go"), path(".golangci.yml"))}},
			"GoTest": {Name: "GoTest", Task: &ir.TaskDecl{
				Name:     "test",
				Run:      []string{"go", "test", "./..."},
				Inputs:   order(path("go"), path("go.mod")),
				Uses:     []ir.TaskUse{{Task: "SchemaBuild", Output: "sdk"}, {Task: "SchemaBuild", Output: "generated"}},
				After:    []string{"Lint", "SchemaBuild"},
				Services: []ir.TaskService{{Name: "valkey", Image: "valkey@" + testOther}, {Name: "postgres", Image: "postgres@" + testOther}},
				Env:      map[string]string{"CGO_ENABLED": "1"},
				Image:    testOther, Platform: "linux/arm64",
				Sections: map[string]map[string]any{"forge": {"tier": "pr", "timeoutSeconds": float64(600)}},
			}},
			"Smoke": {Name: "Smoke", Task: &ir.TaskDecl{Run: []string{"scripts/run.sh"}, After: []string{"GoTest"}, Hermetic: &no}},
		},
	}
}

// TestRenderGolden: the task file of a schema, byte for byte, and the same
// bytes whatever order the schema lists a task's inputs in. What Render
// writes is what a reader decodes.
func TestRenderGolden(t *testing.T) {
	const golden = "testdata/tasks.golden.json"
	got, err := RenderBytes(renderSchema(false))
	require.NoError(t, err)
	reversed, err := RenderBytes(renderSchema(true))
	require.NoError(t, err)
	require.Equal(t, string(got), string(reversed))
	require.True(t, bytes.HasSuffix(got, []byte("}\n")))

	file, err := tasks.Decode(got)
	require.NoError(t, err)
	require.Equal(t, []string{"lint", "schema-build", "smoke", "test"}, file.Names())
	again, err := file.Encode()
	require.NoError(t, err)
	require.Equal(t, string(got), string(again))
	require.False(t, file.Tasks["smoke"].Hermetic)
	require.Equal(t, testImage, file.ImageOf("lint"))
	require.Equal(t, testOther, file.ImageOf("test"))
	require.Equal(t, "linux/arm64", file.PlatformOf("test"))

	if goldentest.Updating() {
		require.NoError(t, os.WriteFile(golden, got, 0o644))
		return
	}
	want, err := os.ReadFile(golden)
	require.NoError(t, err, "run go test ./internal/tasks -update")
	require.Equal(t, string(want), string(got))
}

func TestRenderOfASchemaWithNoTask(t *testing.T) {
	got, err := RenderBytes(&ir.Schema{Name: "repo-tasks", Kind: ir.SchemaKindTasks})
	require.NoError(t, err)
	require.Equal(t, "{\n  \"tasks\": {},\n  \"version\": 2\n}\n", string(got))
}

func TestRenderOutputKeyBy(t *testing.T) {
	schema := &ir.Schema{
		Name: "repo-tasks",
		Kind: ir.SchemaKindTasks,
		Types: map[string]*ir.TypeDef{
			"Repo": {Name: "Repo", Tasks: &ir.TasksDecl{Image: testImage, Platform: "linux/amd64"}},
			"Build": {Name: "Build", Task: &ir.TaskDecl{
				Run: []string{"make", "build"},
				Outputs: []ir.TaskOutput{
					{Name: "default-out", Paths: []string{"dist/a"}},
					{Name: "explicit-key", Kind: ir.TaskOutputValue, KeyBy: ir.TaskOutputKeyByKey},
					{Name: "content-paths", Paths: []string{"dist/b"}, KeyBy: ir.TaskOutputKeyByContent},
					{Name: "content-image", Kind: ir.TaskOutputImage, KeyBy: ir.TaskOutputKeyByContent},
					{Name: "content-value", Kind: ir.TaskOutputValue, KeyBy: ir.TaskOutputKeyByContent},
				},
			}},
		},
	}

	file, err := Render(schema)
	require.NoError(t, err)
	require.Equal(t, tasks.FileVersion, file.Version)

	byName := map[string]tasks.Output{}
	for _, out := range file.Tasks["build"].Outputs {
		byName[out.Name] = out
	}
	require.Equal(t, "", byName["default-out"].KeyBy)
	require.Equal(t, tasks.OutputKeyByKey, byName["default-out"].OutputKeyBy())
	require.Equal(t, "", byName["explicit-key"].KeyBy, "explicit default keyBy is omitted in canonical tasks.json")
	require.Equal(t, tasks.OutputKeyByKey, byName["explicit-key"].OutputKeyBy())
	require.Equal(t, tasks.OutputKeyByContent, byName["content-paths"].KeyBy)
	require.Equal(t, tasks.OutputKeyByContent, byName["content-image"].KeyBy)
	require.Equal(t, tasks.OutputKeyByContent, byName["content-value"].KeyBy)

	raw, err := RenderBytes(schema)
	require.NoError(t, err)
	decoded, err := tasks.Decode(raw)
	require.NoError(t, err)
	again, err := decoded.Encode()
	require.NoError(t, err)
	require.Equal(t, string(raw), string(again))

	var doc struct {
		Version int `json:"version"`
		Tasks   map[string]struct {
			Outputs []map[string]any `json:"outputs"`
		} `json:"tasks"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	require.Equal(t, 2, doc.Version)
	for _, out := range doc.Tasks["build"].Outputs {
		switch out["name"] {
		case "default-out", "explicit-key":
			_, hasKeyBy := out["keyBy"]
			require.False(t, hasKeyBy, "output %s should omit default keyBy", out["name"])
		case "content-paths", "content-image", "content-value":
			require.Equal(t, "content", out["keyBy"], "output %s should emit keyBy content", out["name"])
		default:
			t.Fatalf("unexpected output %v", out["name"])
		}
	}
}

func discoverUnits(t *testing.T, files map[string]MemoryFile, kind, spec string) ([]registry.TaskUnit, error) {
	t.Helper()
	reg := testRegistry(t)
	if err := reg.CheckTaskUnits(kind, json.RawMessage(spec)); err != nil {
		return nil, err
	}
	resolver, ok := reg.TaskResolver(kind)
	require.True(t, ok)
	require.NotNil(t, resolver.Units)
	return resolver.Units(registry.TaskUnitsRequest{
		Tree:   MemoryTree(FormatSHA1, files),
		Family: "fam",
		Spec:   json.RawMessage(spec),
	})
}

func TestUnitsPath(t *testing.T) {
	f := func(s string) MemoryFile { return MemoryFile{Data: []byte(s)} }
	files := map[string]MemoryFile{
		"python/billing/pyproject.toml":    f("[project]\nname = \"billing\"\n"),
		"python/billing/app.py":            f("print('billing')\n"),
		"python/orders/pyproject.toml":     f("[project]\nname = \"orders\"\n"),
		"python/orders/app.py":             f("print('orders')\n"),
		"python/orders/sub/pyproject.toml": f("[project]\nname = \"sub\"\n"),
		"python/orders/sub/worker.py":      f("print('sub')\n"),
		"python/legacy/pyproject.toml":     f("[project]\nname = \"legacy\"\n"),
		"extra/tools/pyproject.toml":       f("[project]\nname = \"tools\"\n"),
		"go/main.go":                       f("package main\n"),
	}

	units, err := discoverUnits(t, files, ir.TaskPathInput, `{"paths":["python/*"],"marker":"pyproject.toml","exclude":["python/legacy"]}`)
	require.NoError(t, err)
	require.Equal(t, []registry.TaskUnit{
		{
			Dir:  "python/billing",
			File: "python/billing/pyproject.toml",
			Root: "python",
			Spec: json.RawMessage(`{"paths":["python/billing"]}`),
		},
		{
			Dir:    "python/orders",
			File:   "python/orders/pyproject.toml",
			Root:   "python",
			Nested: []string{"python/orders/sub"},
			Spec:   json.RawMessage(`{"exclude":["python/orders/sub"],"paths":["python/orders"]}`),
		},
		{
			Dir:  "python/orders/sub",
			File: "python/orders/sub/pyproject.toml",
			Root: "python",
			Spec: json.RawMessage(`{"paths":["python/orders/sub"]}`),
		},
	}, units)

	// Multiple paths clear Root so unit dirs stay qualified.
	units, err = discoverUnits(t, files, ir.TaskPathInput, `{"paths":["python/billing","extra/*"],"marker":"pyproject.toml"}`)
	require.NoError(t, err)
	require.Len(t, units, 2)
	require.Equal(t, "", units[0].Root)
	require.Equal(t, "extra/tools", units[0].Dir)
	require.Equal(t, "python/billing", units[1].Dir)

	// Root unit (dir == "") uses a valid pattern and excludes nested unit dirs.
	rootFiles := map[string]MemoryFile{
		"pyproject.toml":     f("[project]\nname = \"root\"\n"),
		"app.py":             f("print('root')\n"),
		"sub/pyproject.toml": f("[project]\nname = \"sub\"\n"),
		"sub/mod.py":         f("print('sub')\n"),
	}
	units, err = discoverUnits(t, rootFiles, ir.TaskPathInput, `{"paths":["**"],"marker":"pyproject.toml"}`)
	require.NoError(t, err)
	require.Len(t, units, 2)
	require.Equal(t, "", units[0].Dir)
	require.Equal(t, "pyproject.toml", units[0].File)
	require.Equal(t, []string{"sub"}, units[0].Nested)
	require.Equal(t, json.RawMessage(`{"exclude":["sub"],"paths":["**"]}`), units[0].Spec)
	// Confirm the root unit's generated spec resolves cleanly through resolvePath.
	resolvedRoot, err := resolve(t, rootFiles, ir.TaskPathInput, string(units[0].Spec))
	require.NoError(t, err)
	require.Equal(t, []string{"app.py", "pyproject.toml"}, resolvedRoot.Paths)

	// Invalid marker and invalid patterns are refused.
	for _, bad := range []struct {
		spec string
		want string
	}{
		{`{"paths":["python/*"],"marker":"sub/pyproject.toml"}`, "single file name"},
		{`{"paths":["python/*"],"marker":"*.toml"}`, "single file name"},
		{`{"paths":["../outside"],"marker":"pyproject.toml"}`, "leaves the repository"},
		{`{"paths":["python/*"],"marker":"pyproject.toml","exclude":["/abs"]}`, "is absolute"},
	} {
		_, err := discoverUnits(t, files, ir.TaskPathInput, bad.spec)
		require.ErrorContains(t, err, bad.want, bad.spec)
	}
}

func TestUnitsSchema(t *testing.T) {
	files := testFiles()

	// Multiple roots require naming root.
	_, err := discoverUnits(t, files, ir.TaskSchemaInput, `{}`)
	require.ErrorContains(t, err, `the commit holds 2 schemas roots ("other/schemas", "schemas"); name one with root`)

	// Explicit root returns every service in that root.
	units, err := discoverUnits(t, files, ir.TaskSchemaInput, `{"root":"schemas"}`)
	require.NoError(t, err)
	require.Equal(t, []registry.TaskUnit{
		{
			Name: "shop",
			Dir:  "schemas/services/shop",
			File: "schemas/services/shop/schema.config.yaml",
			Root: "schemas",
			Spec: json.RawMessage(`{"root":"schemas","service":"shop"}`),
		},
		{
			Name: "shop-api",
			Dir:  "schemas/services/shop-api",
			File: "schemas/services/shop-api/schema.config.ts",
			Root: "schemas",
			Spec: json.RawMessage(`{"root":"schemas","service":"shop-api"}`),
		},
		{
			Name: "shop-db",
			Dir:  "schemas/services/shop-db",
			File: "schemas/services/shop-db/schema.config.ts",
			Root: "schemas",
			Spec: json.RawMessage(`{"root":"schemas","service":"shop-db"}`),
		},
	}, units)

	// Missing explicit root fails.
	_, err = discoverUnits(t, files, ir.TaskSchemaInput, `{"root":"no-such-root"}`)
	require.ErrorContains(t, err, "the commit holds no schemas root at no-such-root")

	// Unique root at repository root omits "root" in each unit's Spec.
	rootOnly := map[string]MemoryFile{
		"services/billing/schema.config.yaml": {Data: []byte("name: billing\n")},
		"services/orders/schema.config.ts":    {Data: []byte("export default {};\n")},
	}
	units, err = discoverUnits(t, rootOnly, ir.TaskSchemaInput, ``)
	require.NoError(t, err)
	require.Equal(t, []registry.TaskUnit{
		{
			Name: "billing",
			Dir:  "services/billing",
			File: "services/billing/schema.config.yaml",
			Root: "",
			Spec: json.RawMessage(`{"service":"billing"}`),
		},
		{
			Name: "orders",
			Dir:  "services/orders",
			File: "services/orders/schema.config.ts",
			Root: "",
			Spec: json.RawMessage(`{"service":"orders"}`),
		},
	}, units)

	// Zero roots fails.
	_, err = discoverUnits(t, map[string]MemoryFile{"README.md": {Data: []byte("hi")}}, ir.TaskSchemaInput, `{}`)
	require.ErrorContains(t, err, "the commit holds no schemas root")
}

func TestRenderFamilies(t *testing.T) {
	no := false
	buildSchema := func(reverse bool) *ir.Schema {
		flip := func(xs []string) []string {
			out := append([]string(nil), xs...)
			if reverse {
				for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
					out[i], out[j] = out[j], out[i]
				}
			}
			return out
		}
		uses := []ir.TaskUse{
			{Task: "Lint", Output: "report"},
			{Family: "SchemaFamily", Output: "generated", By: "covering"},
			{Family: "SchemaFamily", Output: "generated", By: "unit", Optional: true},
		}
		after := []ir.TaskFamilyAfter{
			{Task: "Lint"},
			{Family: "SchemaFamily", By: "unit", Optional: true},
			{Family: "SchemaFamily"},
		}
		if reverse {
			uses[0], uses[2] = uses[2], uses[0]
			after[0], after[2] = after[2], after[0]
		}
		return &ir.Schema{
			Name: "repo-tasks",
			Kind: ir.SchemaKindTasks,
			Types: map[string]*ir.TypeDef{
				"Repo": {Name: "Repo", Tasks: &ir.TasksDecl{Image: testImage, Platform: "linux/amd64"}},
				"Lint": {Name: "Lint", Task: &ir.TaskDecl{
					Run:     []string{"golangci-lint", "run"},
					Outputs: []ir.TaskOutput{{Name: "report", Kind: ir.TaskOutputValue}},
				}},
				"SchemaFamily": {Name: "SchemaFamily", TaskFamily: &ir.TaskFamilyDecl{
					Over: ir.TaskFamilyOver{
						Kind:    ir.TaskSchemaInput,
						Spec:    map[string]any{"root": "schemas"},
						Include: flip([]string{"schemas/services/shop-api", "schemas/services/shop-db"}),
						Exclude: flip([]string{"schemas/services/legacy", "schemas/services/tmp"}),
						Holds:   flip([]string{"**/*.ts", "**/*.yaml"}),
					},
					Run: []string{"superschematic", "build", "{unit.dir}"},
					Outputs: []ir.TaskOutput{
						{Name: "generated", Paths: flip([]string{"schemas/dist/{unit}", "schemas/gen/{unit}"}), KeyBy: ir.TaskOutputKeyByContent},
						{Name: "meta", Kind: ir.TaskOutputValue, KeyBy: ir.TaskOutputKeyByKey},
					},
					Sections: map[string]map[string]any{"forge": {"tier": "pr"}},
					UnitSections: map[string]map[string]map[string]any{
						"shop-api": {"forge": {"timeoutSeconds": 600}},
					},
				}},
				"PyTest": {Name: "PyTest", TaskFamily: &ir.TaskFamilyDecl{
					Over: ir.TaskFamilyOver{
						Kind:       ir.TaskPathInput,
						Spec:       map[string]any{"marker": "pyproject.toml", "paths": []any{"python/*"}},
						Name:       "dir",
						AllowEmpty: true,
					},
					Run:      []string{"pytest", "{unit.dir}"},
					Inputs:   []ir.TaskInput{{Kind: ir.TaskPathInput, Spec: map[string]any{"paths": []any{"go.mod"}}}},
					Uses:     uses,
					After:    after,
					Services: []ir.TaskService{{Name: "valkey", Image: "valkey@" + testOther}, {Name: "postgres", Image: "postgres@" + testOther}},
					Env:      map[string]string{"UNIT": "{unit}"},
					Image:    testOther,
					Platform: "linux/arm64",
					Hermetic: &no,
				}},
				"Release": {Name: "Release", Task: &ir.TaskDecl{
					Run: []string{"release.sh"},
					Uses: []ir.TaskUse{
						{Family: "SchemaFamily", Output: "generated", By: "covering"},
						{Family: "SchemaFamily", Output: "generated"},
						{Task: "Lint", Output: "report"},
					},
					After: []string{"PyTest", "SchemaFamily"},
				}},
			},
		}
	}

	got, err := RenderBytes(buildSchema(false))
	require.NoError(t, err)
	rev, err := RenderBytes(buildSchema(true))
	require.NoError(t, err)
	require.Equal(t, string(got), string(rev), "rendering must be independent of declaration order")

	decoded, err := tasks.Decode(got)
	require.NoError(t, err)
	again, err := decoded.Encode()
	require.NoError(t, err)
	require.Equal(t, string(got), string(again))

	require.Equal(t, []string{"py-test", "schema-family"}, decoded.FamilyNames())
	sf := decoded.Families["schema-family"]
	require.Equal(t, tasks.OutputKeyByContent, sf.Outputs[0].KeyBy)
	require.Equal(t, "", sf.Outputs[1].KeyBy, "default keyBy omitted on family outputs")
	require.JSONEq(t, `{"timeoutSeconds":600}`, string(sf.UnitSections["shop-api"]["forge"]))

	pt := decoded.Families["py-test"]
	require.False(t, pt.Hermetic)
	require.True(t, pt.Over.AllowEmpty)
	require.Equal(t, testOther, pt.Image)
	require.Equal(t, "linux/arm64", pt.Platform)
	require.Equal(t, []tasks.Service{
		{Name: "postgres", Image: "postgres@" + testOther},
		{Name: "valkey", Image: "valkey@" + testOther},
	}, pt.Services)

	rel := decoded.Tasks["release"]
	require.Equal(t, []tasks.Use{
		{Family: "schema-family", Output: "generated"},
		{Family: "schema-family", Output: "generated", By: "covering"},
		{Task: "lint", Output: "report"},
	}, rel.Uses)
	require.Equal(t, []string{"py-test", "schema-family"}, rel.After)
}
