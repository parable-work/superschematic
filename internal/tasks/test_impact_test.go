package tasks

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/registry"
)

func compareTestFiles(t *testing.T, files, edits map[string]string, s TestScope) *TestImpact {
	t.Helper()
	tree := func(files map[string]string) registry.TaskTree {
		content := map[string]MemoryFile{}
		for name, data := range files {
			content[name] = MemoryFile{Data: []byte(data)}
		}
		return MemoryTree(FormatSHA1, content)
	}
	head := maps.Clone(files)
	maps.Copy(head, edits)
	got, err := CompareTests(tree(files), tree(head), testRegistry(t), s)
	require.NoError(t, err)
	return got
}

func TestTestImpactFollowsAliasAndReexportBeforeSharding(t *testing.T) {
	files := map[string]string{
		"web/tsconfig.json": `{"compilerOptions":{"paths":{"~/*":["./app/*"]}}}`,
		"web/app/index.ts":  `export { value } from "./value.js"`,
		"web/app/value.ts":  "export const value = 1",
		"web/a.test.ts":     `import { value } from "~/index"`,
		"web/b.spec.ts":     `import("./app/value")`,
		"sibling/c.test.ts": `import "../web/app/value.ts?raw"`,
		"web/d.test.ts":     `const name = "~/index"`,
		"web/weights.json":  `{"a.test.ts":10,"b.spec.ts":20,"../sibling/c.test.ts":4,"d.test.ts":90}`,
	}
	s := TestScope{Kind: "vitest", Dir: "web", Shards: 2, Weights: "web/weights.json",
		Tests: []string{"web/a.test.ts", "web/d.test.ts", "web/b.spec.ts", "sibling/c.test.ts"}}
	edits := map[string]string{"web/app/value.ts": "export const value = 2"}
	got := compareTestFiles(t, files, edits, s)
	require.Equal(t, "candidates", got.Mode)
	require.Equal(t, [][]string{{"web/b.spec.ts"}, {"web/a.test.ts", "sibling/c.test.ts"}}, got.Shards)
	require.Contains(t, got.Evidence, TestTrace{Revision: "head", Path: []string{"web/a.test.ts", "web/app/index.ts", "web/app/value.ts"}, Reason: "input"})
	require.Equal(t, got, compareTestFiles(t, files, edits, s))
}

func TestTestImpactRetainsUnknownReadersAndRejectsUntracedChanges(t *testing.T) {
	files := map[string]string{
		"app/a.test.ts": `import "./api"`,
		"app/b.test.ts": `import "./b"`,
		"app/b.ts":      `import("./plugins/"+name)`,
		"app/c.test.ts": `import "./missing"`,
		"app/d.test.ts": "export {}",
		"app/api.ts":    "export {}",
	}
	s := TestScope{Kind: "vitest", Dir: "app", Inputs: []string{"app/api.ts"}, Shards: 20}
	got := compareTestFiles(t, files, nil, s)
	require.Equal(t, []string{"app/a.test.ts", "app/b.test.ts", "app/c.test.ts"}, got.Selected)
	require.Contains(t, got.Evidence, TestTrace{Revision: "head", Path: []string{"app/b.test.ts", "app/b.ts"}, Reason: "computed import"})
	got = compareTestFiles(t, files, map[string]string{"app/vitest.config.ts": "export {}"}, s)
	require.Equal(t, "full", got.Mode)
	require.Contains(t, got.Selected, "app/d.test.ts")
	require.Contains(t, got.Reasons, "no test path for app/vitest.config.ts")
}

func TestTestImpactHandlesRemovedImportAndCycle(t *testing.T) {
	files := map[string]string{
		"a.test.ts": `import "./b"`,
		"b.ts":      `import "./c"; import "./old"`,
		"c.ts":      `import "./b"`,
		"old.ts":    "export {}",
		"d.test.ts": "export {}",
	}
	s := TestScope{Kind: "vitest", Dir: ".", Shards: 1, Inputs: []string{"old.ts"}}
	got := compareTestFiles(t, files, map[string]string{"b.ts": `import "./c"`}, s)
	require.Equal(t, "candidates", got.Mode)
	require.Equal(t, []string{"a.test.ts"}, got.Selected)
}

func TestTestImpactFindsGoImportersAndIgnoresNestedModules(t *testing.T) {
	files := map[string]string{
		"svc/go.mod":           "module example.com/svc\n",
		"svc/a/b_test.go":      "package a",
		"svc/a/a.go":           "package a",
		"svc/b/b.go":           "package b\nimport _ \"example.com/svc/a\"",
		"svc/c/c_test.go":      "package c_test\nimport _ \"example.com/svc/b\"",
		"svc/d/d_test.go":      "package d",
		"svc/nested/go.mod":    "module example.com/nested\n",
		"svc/nested/n_test.go": "package nested\nimport _ \"example.com/svc/b\"",
	}
	got := compareTestFiles(t, files, map[string]string{"svc/a/a.go": "package a\nconst N=2"}, TestScope{Kind: "go", Dir: "svc", Shards: 3})
	require.Equal(t, []string{"svc/a", "svc/c"}, got.Selected)
	require.Contains(t, got.Evidence, TestTrace{Revision: "head", Reason: "input", Path: []string{"svc/c", "svc/c/c_test.go", "svc/b/", "svc/b/b.go", "svc/a/", "svc/a/a.go"}})
	local := compareTestFiles(t, files, map[string]string{"svc/a/b_test.go": "package a_test"}, TestScope{Kind: "go", Dir: "svc", Shards: 3})
	require.Equal(t, []string{"svc/a"}, local.Selected)
}

func TestVitestKeepsRuntimeAndDeclarationSiblings(t *testing.T) {
	for _, name := range []string{"rule", "rule/index"} {
		for _, ext := range []string{".js", ".d.ts"} {
			files := map[string]string{
				"bare.test.ts":     `import "./rule"`,
				"explicit.test.ts": `import "./` + name + ext + `"`,
				"other.test.ts":    "export {}",
				name + ".js":       "export const x = 1",
				name + ".d.ts":     "export declare const x: number",
			}
			got := compareTestFiles(t, files, map[string]string{name + ext: "export {}"}, TestScope{Kind: "vitest", Dir: ".", Shards: 2})
			require.Equal(t, "candidates", got.Mode)
			require.Equal(t, []string{"bare.test.ts", "explicit.test.ts"}, got.Selected)
		}
	}
}

func TestVitestRetainsWholeSuiteWithUnparsedAliasMap(t *testing.T) {
	files := map[string]string{
		"web/tsconfig.json":    `{"compilerOptions":{"paths":{"~/*":["./app/*"]},}}`,
		"web/relative.test.ts": `import "./app/item"`,
		"web/alias.test.ts":    `import "~/item"`,
		"web/app/item.ts":      "export {}",
	}
	got := compareTestFiles(t, files, map[string]string{"web/app/item.ts": "export const x=1"}, TestScope{Kind: "vitest", Dir: "web", Shards: 1})
	require.Equal(t, "full", got.Mode)
	require.Contains(t, got.Reasons, "head: unresolved web/tsconfig.json")
	require.Equal(t, []string{"web/alias.test.ts", "web/relative.test.ts"}, got.Selected)
}

func TestVitestKeepsRuntimeReadsWhenTypesAreErased(t *testing.T) {
	files := map[string]string{
		"direct.test.ts":  `import "./changed"`,
		"changed.ts":      "export const x = 1",
		"type.test.ts":    `import type { Route } from "./+types/route"; export type { Page } from "./+types/page"`,
		"live.test.ts":    `import type { Route } from "./route"; import "./route"`,
		"default.test.ts": `import type from "./route"`,
		"schema.test.ts":  `import schema from "./generated/schema.json"`,
		"tracked.test.ts": `import type { Thing } from "./types"`,
		"types.d.ts":      "export type Thing = string",
	}
	scope := TestScope{Kind: "vitest", Dir: ".", Shards: 1, Inputs: []string{"changed.ts"}}
	got := compareTestFiles(t, files, nil, scope)
	require.Equal(t, []string{"default.test.ts", "direct.test.ts", "live.test.ts", "schema.test.ts"}, got.Selected)
	got = compareTestFiles(t, files, map[string]string{"types.d.ts": "export type Thing = number"}, scope)
	require.Equal(t, "candidates", got.Mode)
	require.Contains(t, got.Selected, "tracked.test.ts")
}

func TestVitestFollowsTrackedAssetGlobsAndKeepsComputedImports(t *testing.T) {
	files := map[string]string{
		"asset.test.ts": `import.meta.glob<string>('./icons/*.svg', {
			eager: true, query: '?url&no-inline', import: 'default',
		})`,
		"empty.test.ts":    `import.meta.glob('./missing/*.svg', { query: '?raw' })`,
		"base.test.ts":     `import.meta.glob('./icons/*.svg', { query: '?raw', base: '../custom' })`,
		"dynamic.test.ts":  `import.meta.glob('./icons/*.svg', { query: '?raw' }); import(name)`,
		"many.test.ts":     `import.meta.glob('./icons/*.svg', { query: '?raw' }); import.meta.glob(files)`,
		"typed.test.ts":    `class Store { #import(doc: Doc): void {} }`,
		"runtime.test.ts":  `class Store { #import(doc: Doc): void {} }; import(flag ? 1 : fallback)`,
		"icons/one.svg":    "<svg/>",
		"ordinary.test.ts": "export {}",
	}
	s := TestScope{Kind: "vitest", Dir: ".", Shards: 1, Inputs: []string{"ordinary.test.ts"}}
	got := compareTestFiles(t, files, nil, s)
	require.Equal(t, []string{"base.test.ts", "dynamic.test.ts", "empty.test.ts", "many.test.ts", "ordinary.test.ts", "runtime.test.ts"}, got.Selected)
	got = compareTestFiles(t, files, map[string]string{"icons/two.svg": "<svg/>"}, s)
	require.Equal(t, "candidates", got.Mode)
	require.Contains(t, got.Evidence, TestTrace{Revision: "head", Path: []string{"asset.test.ts", "icons/two.svg"}, Reason: "input"})
}

func TestVitestDistinguishesRequireMethodsFromLoaders(t *testing.T) {
	const methods = `
		interface Registry { require(id: string): unknown }
		const registry = { require(id) { return id } }
		const invoke = (require: Registry) => registry.require("a")
	`
	files := map[string]string{
		"methods.test.ts":  methods,
		"call.test.ts":     methods + "\nrequire(id)\n{ use(id) }",
		"broken.test.ts":   methods + "\nrequire(",
		"dynamic.test.ts":  methods + "\nimport(id)",
		"body.test.ts":     "const x = { require(id) { return require(id) } }",
		"computed.test.ts": methods + "\nconst y = { [require(id)]: true }",
		"ordinary.test.ts": "export {}",
	}
	scope := TestScope{Kind: "vitest", Dir: ".", Shards: 1, Inputs: []string{"ordinary.test.ts"}}
	got := compareTestFiles(t, files, nil, scope)
	require.Equal(t, "candidates", got.Mode, got.Reasons)
	require.Equal(t, []string{"body.test.ts", "broken.test.ts", "call.test.ts", "computed.test.ts", "dynamic.test.ts", "ordinary.test.ts"}, got.Selected)
}
