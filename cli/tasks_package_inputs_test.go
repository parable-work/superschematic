package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/schemadeps"
	"github.com/parable-work/superschematic/tasks"
)

// The core test binary has no language extensions. This resolver reports
// the same generated path that a go.mod replacement supplies to the planner.
type previewImports struct{}

func (previewImports) Name() string { return "preview" }
func (previewImports) Register(r *registry.Registry) error {
	return r.RegisterTaskResolver(registry.TaskResolverSpec{
		Kind: "module-imports", Extension: "preview", Spec: json.RawMessage(`{"type":"object"}`),
		Resolve: func(req registry.TaskResolveRequest) (registry.TaskResolution, error) {
			return registry.TaskResolution{
				Generated: []registry.TaskGeneratedPath{{From: "go/main.go", Path: "schemas/dist/types/go/shop-media"}},
			}, nil
		},
	})
}

func TestTasksPlanPackageInputs(t *testing.T) {
	root := prepareTasksRepo(t)
	writeTasksFiles(t, root, map[string]string{
		"schemas/superschematic.toml": "[deps]\ncopy = \"schemas/deps.gen.json\"\n",
	})
	graph := &schemadeps.Graph{Version: schemadeps.GraphVersion, Packages: []schemadeps.Package{{
		Language: "go", Kind: "types", ID: "shop-media-types", Path: "types/go/shop-media", Service: "shop-media",
	}}}
	require.NoError(t, schemadeps.Write(filepath.Join(root, "schemas", "deps.gen.json"), graph))
	dep := tasks.Use{Family: "build", Output: "generated", By: tasks.EdgeByCovering}
	consumer := tasks.Family{
		Over:     tasks.FamilyOver{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["go"],"marker":"main.go"}`)},
		Inputs:   []tasks.Input{{Kind: "module-imports", Spec: json.RawMessage(`{}`)}},
		Hermetic: true, Run: []string{"go", "test", "./..."}, Uses: []tasks.Use{dep},
	}
	override := consumer
	override.Uses = nil
	override.UnitOverrides = map[string]tasks.FamilyUnitOverride{"go": {Uses: []tasks.Use{dep}}}
	file := &tasks.File{
		Version: tasks.FileVersion, Image: tasksTestImage, Platform: "linux/amd64",
		Families: map[string]tasks.Family{
			"build": {
				Over: tasks.FamilyOver{Kind: tasks.InputSchema, Spec: json.RawMessage(`{"root":"schemas"}`)},
				Run:  []string{"build", "{unit.dir}"}, Hermetic: true,
				Outputs: []tasks.Output{{Name: "generated", Kind: tasks.OutputPaths, KeyBy: tasks.OutputKeyByContent, Paths: []string{"schemas/dist/types/*/{unit}"}}},
			},
			"check":    consumer,
			"override": override,
		},
		Tasks: map[string]tasks.Task{"full": {Run: consumer.Run, Hermetic: true, Inputs: consumer.Inputs, Uses: []tasks.Use{dep}}},
	}
	encoded, err := file.Encode()
	require.NoError(t, err)
	writeTasksFiles(t, root, map[string]string{"ci/tasks.json": string(encoded)})
	base := commitAll(t, root, "initial tasks")
	writeTasksFiles(t, root, map[string]string{"docs/intro": "text"})
	commitAll(t, root, "unrelated edit")

	run := func(args ...string) (string, string, error) {
		stdout, stderr := new(bytes.Buffer), new(bytes.Buffer)
		cmd := New(Config{}, previewImports{})
		cmd.SetOut(stdout)
		cmd.SetErr(stderr)
		cmd.SetArgs(append([]string{"tasks", "plan", "HEAD", "--repo", root, "--file", "ci/tasks.json"}, args...))
		err := cmd.Execute()
		return stdout.String(), stderr.String(), err
	}
	plan := func(args ...string) *tasks.Plan {
		t.Helper()
		out, msg, err := run(args...)
		require.NoError(t, err, msg)
		p, err := tasks.DecodePlan([]byte(out))
		require.NoError(t, err)
		return p
	}
	regular := plan()
	preview := plan("--package-inputs=path")
	withBase := plan("--package-inputs=path", "--base", base)
	for _, name := range []string{"check-go", "override-go"} {
		require.Equal(t, regular.Tasks["full"].Uses, regular.Tasks[name].Uses)
		require.Equal(t, []tasks.Use{{Task: "build-shop-media", Output: "generated-go-shop-media-types"}}, preview.Tasks[name].Uses)
		require.Equal(t, preview.Tasks[name], withBase.Tasks[name])
	}
	require.Equal(t, regular.Tasks["full"], preview.Tasks["full"])
	require.Equal(t, regular, plan())
	for _, args := range [][]string{
		{"--package-inputs="},
		{"--package-inputs=path,missing"},
		{"--package-inputs=path", "--keys"},
		{"--package-inputs=path", "--pre-keys"},
		{"--package-inputs=path", "--matrix"},
	} {
		out, _, err := run(args...)
		require.ErrorContains(t, err, "--package-inputs")
		require.Empty(t, out)
	}
	require.NoError(t, os.Remove(filepath.Join(root, "schemas", "deps.gen.json")))
	commitAll(t, root, "missing graph")
	_, _, err = run("--package-inputs=path")
	require.ErrorContains(t, err, "deps.gen.json")
	plan()
}
