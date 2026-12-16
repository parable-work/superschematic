package tasks

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/tasks"
)

func TestResolverBoundToSinglePlan(t *testing.T) {
	reg := testRegistry(t)
	resolver, ok := reg.TaskResolver("manifest")
	require.True(t, ok)
	resolver.Kind = "session"
	var trees []registry.TaskTree
	resolver.ForPlan = func() registry.TaskResolveFunc {
		var tree registry.TaskTree
		return func(req registry.TaskResolveRequest) (registry.TaskResolution, error) {
			if tree == nil {
				tree = req.Tree
				trees = append(trees, tree)
			}
			require.Same(t, tree, req.Tree)
			return resolver.Resolve(req)
		}
	}
	require.NoError(t, reg.RegisterTaskResolver(resolver))
	file := testFile()
	lint := file.Tasks["lint"]
	lint.Inputs = []tasks.Input{
		{Kind: "session", Spec: json.RawMessage(`{"file":"go.work"}`)},
		{Kind: "session", Spec: json.RawMessage(`{"file":"other.work"}`)},
	}
	file.Tasks["lint"] = lint
	files := testFiles()
	files["other.work"] = MemoryFile{Data: []byte("docs/readme.md\n")}
	run := func(path string) (*tasks.Plan, error) {
		files["go.work"] = MemoryFile{Data: []byte(path)}
		return Plan(PlanInput{Registry: reg, File: file, Tree: MemoryTree(FormatSHA1, files), Format: FormatSHA1, Commit: commitA})
	}
	before, err := run("go/main.go")
	require.NoError(t, err)
	require.Len(t, trees, 1, "distinct inputs share one resolver in a plan")
	after, err := run("go/main_test.go")
	require.NoError(t, err)
	require.NotEqual(t, before.Tasks["lint"].Key, after.Tasks["lint"].Key)
	_, err = run("missing-manifest")
	require.ErrorContains(t, err, "missing-manifest")
	restored, err := run("go/main.go")
	require.NoError(t, err)
	require.Equal(t, before, restored)
}

func TestFamilyCoverageSeparatesOutputs(t *testing.T) {
	files := testFiles()
	files["go.work"] = MemoryFile{Data: []byte("schemas/dist/go/shop-db\n")}
	family := func(lang string) tasks.Family {
		return tasks.Family{
			Over: tasks.FamilyOver{Kind: tasks.InputSchema, Spec: json.RawMessage(`{"root":"schemas"}`)},
			Run:  []string{"build", "{unit.dir}"}, Hermetic: true,
			Outputs: []tasks.Output{
				{Name: "lib", Kind: tasks.OutputPaths, Paths: []string{"schemas/dist/" + lang + "/{unit}"}},
				{Name: "extra", Kind: tasks.OutputPaths, Paths: []string{"schemas/extra/" + lang + "/{unit}"}},
			},
		}
	}
	file := &tasks.File{
		Version: tasks.FileVersion, Image: testImage, Platform: "linux/amd64",
		Families: map[string]tasks.Family{"build": family("go"), "another": family("rust")},
		Tasks: map[string]tasks.Task{"consumer": {
			Run: []string{"check"}, Hermetic: true,
			Inputs: []tasks.Input{{Kind: "manifest", Spec: json.RawMessage(`{"file":"go.work"}`)}},
			Uses: []tasks.Use{
				{Family: "build", Output: "lib", By: tasks.EdgeByCovering},
				{Family: "build", Output: "extra", By: tasks.EdgeByCovering},
				{Family: "another", Output: "lib", By: tasks.EdgeByCovering},
			},
		}},
	}
	p := planOf(t, FormatSHA1, files, file, nil)
	require.Equal(t, []tasks.Use{{Task: "build-shop-db", Output: "lib"}}, p.Tasks["consumer"].Uses)
}
