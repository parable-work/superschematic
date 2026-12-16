package tasks

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/tasks"
)

const generatedPath = "web/gen/model.json"

// Exercise both revisions through the strict planner, including a producer
// whose own input comes from an upstream task.
func compareJSON(t *testing.T, edit func(*tasks.File), inputs []string, changes map[string]string) *TestImpact {
	t.Helper()
	return compareGenerated(t, `import schema from "./gen/model.json"; export {schema}`, edit, inputs, changes)
}

func compareGenerated(t *testing.T, reader string, edit func(*tasks.File), inputs []string, changes map[string]string) *TestImpact {
	t.Helper()
	reg := testRegistry(t)
	require.NoError(t, reg.RegisterTaskResolver(registry.TaskResolverSpec{
		Kind: "js-package", Spec: json.RawMessage(`{"type":"object"}`),
		Resolve: func(req registry.TaskResolveRequest) (registry.TaskResolution, error) {
			return registry.TaskResolution{Paths: match(req.Tree, "web/**")}, nil
		},
	}))
	file := &tasks.File{Version: tasks.FileVersion, Image: testImage, Tasks: map[string]tasks.Task{
		"compile": {Run: []string{"compile"}, Hermetic: true, Inputs: []tasks.Input{{Kind: "path", Spec: json.RawMessage(`{"paths":["api/**"]}`)}},
			Outputs: []tasks.Output{{Name: "ir", Kind: tasks.OutputPaths, Paths: []string{"dist/ir"}, KeyBy: tasks.OutputKeyByContent}}},
		"emit": {Run: []string{"emit"}, Hermetic: true, Inputs: []tasks.Input{{Kind: "path", Spec: json.RawMessage(`{"paths":["emit.ts"]}`)}},
			Uses: []tasks.Use{{Task: "compile", Output: "ir"}}, Outputs: []tasks.Output{{Name: "model", Kind: tasks.OutputPaths, Paths: []string{generatedPath}, KeyBy: tasks.OutputKeyByContent}}},
		"check": {Run: []string{"vitest"}, Hermetic: true, Inputs: []tasks.Input{{Kind: "js-package", Spec: json.RawMessage(`{"dir":"web"}`)}},
			Uses: []tasks.Use{{Task: "emit", Output: "model"}}},
	}}
	if edit != nil {
		edit(file)
	}
	data, err := file.Encode()
	require.NoError(t, err)
	tree := func(edits map[string]string) registry.TaskTree {
		files := map[string]MemoryFile{
			"ci.json":            {Data: data},
			"web/tsconfig.json":  {Data: []byte(`{"compilerOptions":{"paths":{"~/*":["./*"]}}}`)},
			"web/reader.test.ts": {Data: []byte(`import "./reader"`)},
			"web/reader.ts":      {Data: []byte(reader)},
			"web/alias.test.ts":  {Data: []byte(`import data from "~/gen/model.json"`)},
			"web/change.test.ts": {Data: []byte(`import "./change"`)},
			"web/change.ts":      {Data: []byte("export {}")},
			"web/other.test.ts":  {Data: []byte("export {}")},
			"api/schema.ts":      {Data: []byte("export {}")},
			"emit.ts":            {Data: []byte("export {}")},
		}
		for path, value := range edits {
			if value == "" {
				delete(files, path)
			} else {
				files[path] = MemoryFile{Data: []byte(value)}
			}
		}
		return MemoryTree(FormatSHA1, files)
	}
	scope := TestScope{Kind: "vitest", Dir: "web", File: "ci.json", Task: "check", Format: FormatSHA1, Inputs: inputs, Shards: 2,
		Tests: []string{"web/reader.test.ts", "web/alias.test.ts", "web/change.test.ts", "web/other.test.ts"}}
	report, err := CompareTests(tree(nil), tree(changes), reg, scope)
	require.NoError(t, err)
	return report
}

func TestVitestGeneratedJSON(t *testing.T) {
	input := []string{"web/change.ts"}
	stable := compareJSON(t, nil, input, nil)
	require.Equal(t, "candidates", stable.Mode, stable.Reasons)
	require.Equal(t, []string{"web/change.test.ts"}, stable.Selected)
	require.Equal(t, []GeneratedRead{{Kind: "json", Revision: "head", Task: "emit", Output: "model", Path: generatedPath}}, stable.GeneratedReads)

	explicit := compareJSON(t, nil, []string{generatedPath}, nil)
	require.Equal(t, "candidates", explicit.Mode, explicit.Reasons)
	require.Equal(t, []string{"web/alias.test.ts", "web/reader.test.ts"}, explicit.Selected)
	require.Contains(t, explicit.Evidence, TestTrace{Revision: "head", Reason: "input", Path: []string{"web/reader.test.ts", "web/reader.ts", generatedPath}})

	// Producer edits must reach readers even when a different edit already
	// reached a test. No other trace explains the changed emitter or schema.
	changed := compareJSON(t, nil, input, map[string]string{"emit.ts": "changed", "api/schema.ts": "changed"})
	require.Equal(t, "full", changed.Mode)
	require.Len(t, changed.GeneratedReads, 2)
	for _, edge := range changed.GeneratedReads {
		require.Equal(t, []string{"api/schema.ts", "emit.ts"}, edge.ChangedInputs)
	}
	require.Contains(t, changed.Evidence, TestTrace{Revision: "head", Reason: "generated input changed", Path: []string{"web/reader.test.ts", "web/reader.ts", generatedPath}})

	deleted := compareJSON(t, nil, input, map[string]string{"api/schema.ts": ""})
	require.Equal(t, "full", deleted.Mode)
	require.Contains(t, deleted.Evidence, TestTrace{Revision: "base", Reason: "generated input changed", Path: []string{"web/reader.test.ts", "web/reader.ts", generatedPath}})

	// Resolving one read must never conceal a different gap in the same file.
	mixed := compareJSON(t, nil, input, map[string]string{"web/reader.ts": `import "./gen/model.json"; import "./missing.json"`})
	require.Contains(t, mixed.Selected, "web/reader.test.ts")
	require.Contains(t, mixed.Evidence, TestTrace{Revision: "head", Reason: "unresolved import ./missing.json", Path: []string{"web/reader.test.ts", "web/reader.ts"}})
}

func TestVitestRequiresAnExactConsumedContentOutput(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*tasks.File)
	}{
		{"after only", func(f *tasks.File) {
			x := f.Tasks["check"]
			x.Uses = nil
			x.After = []string{"emit"}
			f.Tasks["check"] = x
		}},
		{"wrong file", func(f *tasks.File) { f.Tasks["emit"].Outputs[0].Paths = []string{"web/gen/other.json"} }},
		{"directory", func(f *tasks.File) { f.Tasks["emit"].Outputs[0].Paths = []string{"web/gen"} }},
		{"wildcard", func(f *tasks.File) { f.Tasks["emit"].Outputs[0].Paths = []string{"web/gen/*.json"} }},
		{"without digest", func(f *tasks.File) { f.Tasks["emit"].Outputs[0].KeyBy = tasks.OutputKeyByKey }},
		{"overlapping restores", func(f *tasks.File) {
			f.Tasks["compile"].Outputs[0].Paths = []string{"web/gen"}
			x := f.Tasks["check"]
			x.Uses = append(x.Uses, tasks.Use{Task: "compile", Output: "ir"})
			f.Tasks["check"] = x
		}},
		{"transitive only", func(f *tasks.File) {
			f.Tasks["compile"].Outputs[0].Paths = []string{generatedPath}
			f.Tasks["emit"].Outputs[0].Paths = []string{"copied.json"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := compareJSON(t, tc.edit, []string{"web/change.ts"}, nil)
			require.Equal(t, "candidates", got.Mode, got.Reasons)
			require.Empty(t, got.GeneratedReads)
			require.Equal(t, []string{"web/alias.test.ts", "web/change.test.ts", "web/reader.test.ts"}, got.Selected)
		})
	}
}

func TestVitestGeneratedAssetGlob(t *testing.T) {
	const reader = `import.meta.glob<string>('../dist/icons/*', {
		query: '?url&no-inline', import: 'default', eager: true,
	})`
	assets := func(f *tasks.File) { f.Tasks["emit"].Outputs[0].Paths = []string{generatedPath, "dist"} }
	source := []string{"web/change.ts"}
	got := compareGenerated(t, reader, assets, source, nil)
	require.Equal(t, "candidates", got.Mode, got.Reasons)
	require.Equal(t, []string{"web/change.test.ts"}, got.Selected)
	require.Contains(t, got.GeneratedReads, GeneratedRead{
		Revision: "head", Kind: "asset-glob", Path: "dist/icons/*", Task: "emit", Output: "model",
	})
	direct := compareGenerated(t, reader, assets, []string{"dist/icons/one.svg"}, nil)
	require.Equal(t, "candidates", direct.Mode, direct.Reasons)
	require.Equal(t, []string{"web/reader.test.ts"}, direct.Selected)
	mixed := compareGenerated(t, reader, assets, []string{"dist/icons/one.svg"}, map[string]string{"dist/icons/two.svg": "tracked"})
	require.Equal(t, "candidates", mixed.Mode, mixed.Reasons)
	require.Equal(t, []string{"web/reader.test.ts"}, mixed.Selected)

	changed := compareGenerated(t, reader, assets, source, map[string]string{"api/schema.ts": "changed"})
	require.Equal(t, "full", changed.Mode)
	require.Contains(t, changed.Evidence, TestTrace{Revision: "head", Reason: "generated input changed",
		Path: []string{"web/reader.test.ts", "web/reader.ts", "dist/icons/*"}})

	for _, tc := range []struct {
		name string
		load string
		edit func(*tasks.File)
	}{
		{"no output", reader, nil},
		{"partial coverage", reader, func(f *tasks.File) { f.Tasks["emit"].Outputs[0].Paths = []string{generatedPath, "dist/icons/*.svg"} }},
		{"competing output", reader, func(f *tasks.File) {
			assets(f)
			f.Tasks["compile"].Outputs[0].Paths = []string{"dist/icons/other.svg"}
			x := f.Tasks["check"]
			x.Uses = append(x.Uses, tasks.Use{Task: "compile", Output: "ir"})
			f.Tasks["check"] = x
		}},
		{"custom base", `import.meta.glob('../dist/icons/*', {query:'?raw', base:'./other'})`, assets},
		{"module glob", `import.meta.glob('../dist/icons/*')`, assets},
		{"computed", reader + "; import(name)", assets},
		{"another glob", reader + "; import.meta.glob(custom)", assets},
		{"different directory", `import.meta.glob('../dist2/icons/*', {query:'?raw'})`, assets},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := compareGenerated(t, tc.load, tc.edit, source, nil)
			require.Equal(t, "candidates", got.Mode, got.Reasons)
			require.Equal(t, []string{"web/change.test.ts", "web/reader.test.ts"}, got.Selected)
			require.Contains(t, got.Evidence, TestTrace{Revision: "head", Reason: "computed import", Path: []string{"web/reader.test.ts", "web/reader.ts"}})
		})
	}
}

func TestVitestKeepsAmbiguousGeneratedRead(t *testing.T) {
	got := compareJSON(t, nil, []string{"web/change.ts"}, map[string]string{generatedPath + ".d.ts": "export default {}"})
	require.Contains(t, got.Selected, "web/reader.test.ts")
	require.Contains(t, got.Evidence, TestTrace{Revision: "head", Reason: "ambiguous generated import ./gen/model.json", Path: []string{"web/reader.test.ts", "web/reader.ts"}})
}
