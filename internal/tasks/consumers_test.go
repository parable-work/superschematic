package tasks

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/schemadeps"
	"github.com/parable-work/superschematic/tasks"
)

func TestTraceConsumersSeparatesCargoManifestFromCompilation(t *testing.T) {
	const generated = "schemas/dist/types/rust/library"
	graph := schemadeps.Graph{Version: schemadeps.GraphVersion, Packages: []schemadeps.Package{
		{Language: "rust", Kind: "types", Name: "library", ID: "library-types", Service: "library", Path: "types/rust/library"},
	}}
	data, err := json.Marshal(graph)
	require.NoError(t, err)
	files := map[string]MemoryFile{
		"schemas/superschematic.toml": {Data: []byte("[deps]\ncopy = \"schemas/deps.json\"\n")},
		"schemas/deps.json":           {Data: data},
	}
	reg := testRegistry(t)
	require.NoError(t, reg.RegisterTaskResolver(registry.TaskResolverSpec{
		Kind: "sibling", Spec: json.RawMessage(`{"type":"object"}`),
		Resolve: func(req registry.TaskResolveRequest) (registry.TaskResolution, error) {
			return registry.TaskResolution{Generated: []registry.TaskGeneratedPath{
				{Path: generated, From: "sibling/Cargo.toml", Access: registry.TaskCargoManifest},
			}}, nil
		},
	}))
	in := PlanInput{Registry: reg, Tree: MemoryTree(FormatSHA1, files), Format: FormatSHA1, Commit: commitA, File: &tasks.File{
		Version: tasks.FileVersion, Image: testImage, Platform: "linux/amd64", Tasks: map[string]tasks.Task{
			"make":  {Run: []string{"build"}, Outputs: []tasks.Output{{Name: "types", Kind: tasks.OutputPaths, Paths: []string{generated}}}},
			"check": {Run: []string{"check"}, Inputs: []tasks.Input{{Kind: "sibling", Spec: json.RawMessage(`{}`)}}, Uses: []tasks.Use{{Task: "make", Output: "types"}}},
		},
	}}
	before, err := Plan(in)
	require.NoError(t, err)
	report, err := TraceConsumers(in, "schemas", []string{generated + "/src/other.rs"}, nil)
	require.NoError(t, err)
	require.Empty(t, report.Tasks)
	require.Equal(t, []string{"check"}, report.Declared)
	report, err = TraceConsumers(in, "schemas", []string{generated + "/src/lib.rs", generated + "/src/other.rs"}, nil)
	require.NoError(t, err)
	require.Equal(t, "sibling/Cargo.toml", report.Tasks["check"].Reads[0].From)
	require.Contains(t, report.Unknowns, "no source import scan for rust")
	after, err := Plan(in)
	require.NoError(t, err)
	require.Equal(t, before, after)
}
