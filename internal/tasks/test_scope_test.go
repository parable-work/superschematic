package tasks

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/tasks"
)

func TestVitestTaskScopeKeepsProducerInputsAndReportsUnrelatedChanges(t *testing.T) {
	reg := testRegistry(t)
	require.NoError(t, reg.RegisterTaskResolver(registry.TaskResolverSpec{
		Kind: "js-package", Spec: json.RawMessage(`{"type":"object"}`),
		Resolve: func(req registry.TaskResolveRequest) (registry.TaskResolution, error) {
			config, err := req.Tree.Read("settings")
			return registry.TaskResolution{
				Paths:  match(req.Tree, "web/**"),
				Values: []registry.TaskValue{{Name: "settings", Data: config}},
			}, err
		},
	}))
	scope := TestScope{
		Kind: "vitest", Dir: "web", Shards: 2, Tests: []string{"web/a.test.ts", "web/b.test.ts"},
		File: "tasks.json", Task: "test", Format: FormatSHA1,
	}
	js := tasks.Input{Kind: "js-package", Spec: json.RawMessage(`{"dir":"web"}`)}
	schema := tasks.Input{Kind: "path", Spec: json.RawMessage(`{"paths":["schema/**"]}`)}
	outputs := []tasks.Output{{Name: "sdk", Kind: tasks.OutputPaths, Paths: []string{"gen"}, KeyBy: tasks.OutputKeyByContent}}
	file := &tasks.File{Version: tasks.FileVersion, Image: testImage, Tasks: map[string]tasks.Task{
		// An unrelated task resolves these same inputs first.
		"also":     {Run: []string{"do"}, Hermetic: true, Inputs: []tasks.Input{js, schema}},
		"generate": {Run: []string{"do"}, Hermetic: true, Inputs: []tasks.Input{schema}, Outputs: outputs},
		"bundle":   {Run: []string{"do"}, Hermetic: true, Uses: []tasks.Use{{Task: "generate", Output: "sdk"}}, Outputs: outputs},
		"test":     {Run: []string{"do"}, Hermetic: true, Inputs: []tasks.Input{js}, Uses: []tasks.Use{{Task: "bundle", Output: "sdk"}}},
	}}
	tree := func(values map[string]string) registry.TaskTree {
		data, err := file.Encode()
		require.NoError(t, err)
		files := map[string]MemoryFile{
			"settings":             {Data: []byte("a")},
			"tasks.json":           {Data: data},
			"web/a.test.ts":        {Data: []byte(`import "./a"`)},
			"web/b.test.ts":        {Data: []byte("export {}")},
			"web/unit/a.test.ts":   {Data: []byte(`import "../a"`)},
			"web/unit/b.test.ts":   {Data: []byte("export {}")},
			"web/unit2/c.test.ts":  {Data: []byte(`import "../a"`)},
			"web/unit/gap.test.ts": {Data: []byte(`import(name)`)},
			"web/a.ts":             {Data: []byte("export {}")},
			"schema/a.ts":          {Data: []byte("export {}")},
			"docs/note":            {Data: []byte("draft")},
			"ui/c.test.ts":         {Data: []byte("export {}")},
		}
		for path, value := range values {
			files[path] = MemoryFile{Data: []byte(value)}
		}
		return MemoryTree(FormatSHA1, files)
	}
	before := tree(map[string]string{"schema/old.ts": "export {}"})
	changes := map[string]string{"web/a.ts": "export const a=1", "docs/note": "published", "schema/old.ts": "export {}"}
	after := tree(changes)
	report, err := CompareTests(before, after, reg, scope)
	require.NoError(t, err)
	require.Equal(t, "candidates", report.Mode, report.Reasons)
	require.Equal(t, []string{"web/a.test.ts"}, report.Selected)
	require.Equal(t, []string{"docs/note"}, report.OutsideTask)

	t.Run("project a directory after tracing the task", func(t *testing.T) {
		s := scope
		s.SuiteDir = "web/unit"
		s.Tests = []string{"web/unit/b.test.ts", "web/a.test.ts", "web/unit/a.test.ts", "web/unit2/c.test.ts", "web/unit/gap.test.ts"}
		got, err := CompareTests(before, after, reg, s)
		require.NoError(t, err)
		require.Equal(t, "candidates", got.Mode, got.Reasons)
		require.Equal(t, []string{"web/unit/a.test.ts", "web/unit/b.test.ts", "web/unit/gap.test.ts"}, got.Inventory)
		require.Equal(t, []string{"web/unit/a.test.ts", "web/unit/gap.test.ts"}, got.Selected)
		require.Equal(t, len(got.Inventory), got.Total)
		require.ElementsMatch(t, got.Selected, append(got.Shards[0], got.Shards[1]...))
		for _, trace := range got.Evidence {
			require.Contains(t, got.Selected, trace.Path[0])
		}

		// A change only reached outside the directory cannot leave just
		// a computed reader as the trial's entire selection.
		s.Inputs = []string{"web/a.test.ts"}
		got, err = CompareTests(before, before, reg, s)
		require.NoError(t, err)
		require.Equal(t, "full", got.Mode)
		require.Equal(t, got.Inventory, got.Selected)
		require.Contains(t, got.Reasons, "no input witness in web/unit")

		// A producer input without a witness still invalidates the directory.
		s.Inputs = []string{"schema/a.ts"}
		got, err = CompareTests(before, after, reg, s)
		require.NoError(t, err)
		require.Equal(t, "full", got.Mode)
		require.Equal(t, got.Inventory, got.Selected)
		require.Contains(t, got.Reasons, "no test path for schema/a.ts")

		for _, dir := range []string{"web/missing", "web/../unit", "web", "web2/unit"} {
			s.SuiteDir = dir
			_, err := CompareTests(before, after, reg, s)
			require.Error(t, err, dir)
		}
		s.SuiteDir = "web/unit"
		s.Tests = append(s.Tests, s.Tests[0])
		_, err = CompareTests(before, after, reg, s)
		require.ErrorContains(t, err, "duplicate")
	})

	full := func(s TestScope, head registry.TaskTree, why string) {
		t.Helper()
		actual, err := CompareTests(before, head, reg, s)
		require.NoError(t, err)
		require.Equal(t, "full", actual.Mode)
		require.ElementsMatch(t, s.Tests, actual.Selected)
		require.Contains(t, actual.Reasons, why)
	}
	forced := scope
	forced.Inputs = []string{"docs/note"}
	full(forced, after, "no test path for docs/note")
	wrong := scope
	wrong.Tests = append(wrong.Tests, "ui/c.test.ts")
	full(wrong, after, "head: task test has no js-package input at web covering ui/c.test.ts")
	full(scope, tree(map[string]string{"docs/note": "done", "schema/old.ts": "export {}"}), "no test path for docs/note")
	changes["settings"] = "b"
	full(scope, tree(changes), "task test or its producers changed definition or resolved values")
	delete(changes, "settings")
	delete(changes, "schema/old.ts")
	full(scope, tree(changes), "no test path for schema/old.ts")
	changes["schema/new.ts"] = "export {}"
	full(scope, tree(changes), "no test path for schema/new.ts")
	file.Tasks["test"] = tasks.Task{Run: []string{"test"}, Inputs: []tasks.Input{js}}
	full(scope, tree(changes), "head: expected a hermetic task test")
}
