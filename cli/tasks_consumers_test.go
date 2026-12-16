package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/schemadeps"
	"github.com/parable-work/superschematic/tasks"
)

func TestTasksConsumersBothRevisions(t *testing.T) {
	root := prepareTasksRepo(t)
	const graphPath = "schemas/deps.json"
	const file = "schemas/dist/types/go/catalog/item.go"
	modules := []schemadeps.Package{
		{Language: "go", ID: "catalog", Path: "types/go/catalog", Name: "shop/catalog", Service: "catalog"},
		{Language: "go", ID: "client", Path: "sdk/go/store", Name: "shop/client", Service: "store", Deps: []string{"catalog"}},
		{Language: "typescript", ID: "catalog", Path: "types/typescript/catalog", Name: "@shop/catalog", Service: "catalog"},
		{Language: "typescript", ID: "client", Path: "sdk/typescript/store", Name: "@shop/client", Service: "store", Deps: []string{"catalog"}},
	}
	graph := &schemadeps.Graph{Version: schemadeps.GraphVersion, Packages: modules}
	require.NoError(t, schemadeps.Write(filepath.Join(root, graphPath), graph))
	writeTasksFiles(t, root, map[string]string{
		"schemas/superschematic.toml": "[deps]\ncopy = \"schemas/deps.json\"\n",
		"go/main.go":                  "package main\nimport _ \"shop/client/api\"\n",
		"go/other.go":                 "package main\nimport _ \"shop/clientx\"\n",
		"web/route.ts":                "// import stuff from '@shop/client'\nexport { get } from '@shop/client/subpath'",
		"web/unused.ts":               "const text = '@shop/catalog' // api.put()",
		"web/caller.ts":               "api.put(1); api.put(2)",
		"web/noncaller.ts":            "const text = 'api.put()'",
	})
	test := tasks.Task{
		Run:     []string{"test"},
		Inputs:  []tasks.Input{{Kind: "path", Spec: json.RawMessage(`{"paths":["go","web"]}`)}},
		Outputs: []tasks.Output{{Kind: tasks.OutputPaths, Name: "bin", Paths: []string{"build"}}},
	}
	f := tasks.File{Version: tasks.FileVersion, Image: tasksTestImage, Platform: "linux/amd64", Tasks: map[string]tasks.Task{
		"test": test, "lint": test,
		"generated": {Run: []string{"build"}, Outputs: []tasks.Output{{Kind: tasks.OutputPaths, Name: "types", Paths: []string{"schemas/dist/types/go/catalog"}}}},
		"opaque":    {Run: []string{"opaque"}, Uses: []tasks.Use{{Task: "generated", Output: "types"}}},
		"smoke":     {Run: []string{"smoke"}, Uses: []tasks.Use{{Task: "test", Output: "bin"}}},
		"scheduled": {Run: []string{"later"}, After: []string{"test"}},
	}}
	data, err := json.Marshal(f)
	require.NoError(t, err)
	writeTasksFiles(t, root, map[string]string{"ci/tasks.json": string(data)})
	base := commitAll(t, root, "before")
	// Keep a direct import in the head but remove the SDK dependency.
	writeTasksFiles(t, root, map[string]string{"go/main.go": "package main\nimport \"shop/client\"\n"})
	for i := range graph.Packages {
		graph.Packages[i].Deps = nil
	}
	require.NoError(t, schemadeps.Write(filepath.Join(root, graphPath), graph))
	head := commitAll(t, root, "after")
	require.NoError(t, os.Remove(filepath.Join(root, graphPath)))
	check := func(args ...string) consumersReport {
		t.Helper()
		args = append([]string{"tasks", "consumers", base, head, "--repo", root, "--root", "schemas", "--file", "ci/tasks.json"}, args...)
		out, err := runTasks(t, args...)
		require.NoError(t, err, out)
		var r consumersReport
		require.NoError(t, json.Unmarshal([]byte(out), &r))
		return r
	}
	r := check("--changed", file)
	require.Equal(t, []string{"go/main.go"}, r.Base.Sources)
	require.Empty(t, r.Head.Sources)
	require.Empty(t, r.Head.Tasks)
	require.Equal(t, []string{"opaque"}, r.Head.Declared)
	require.NotContains(t, r.Base.Packages, "typescript/client")
	require.Equal(t, "go/catalog", r.Base.Packages["go/client"].Via)
	require.Equal(t, file, r.Base.Packages["go/catalog"].File)
	require.Equal(t, "go/main.go", r.Base.Tasks["test"].Reads[0].From)
	require.Equal(t, r.Base.Tasks["test"], r.Base.Tasks["lint"])
	require.Equal(t, "test", r.Base.Tasks["smoke"].Via[0].Task)
	require.NotContains(t, r.Base.Tasks, "scheduled")
	require.Equal(t, r, check("--changed", file, "--changed", file))

	diff := filepath.Join(root, "api.json")
	require.NoError(t, os.WriteFile(diff, []byte(`{"version":1,"service":"store","operations":[{"set":"Writes","name":"put","changes":[{"kind":"permissions_changed"}]}],"unknowns":["missing service"]}`), 0600))
	api := check("--impact", diff)
	require.Equal(t, []string{"web/caller.ts"}, api.Head.Calls["Writes.put"])
	require.Equal(t, []string{"go/main.go", "web/route.ts"}, api.Head.Sources)
	require.Equal(t, "store", api.Head.Packages["typescript/client"].Service)
	require.Equal(t, []string{"missing service"}, api.Impact.Unknowns)
	require.Equal(t, r.Base.Packages["go/client"], check("--changed", file, "--impact", diff).Base.Packages["go/client"])
	require.NotEmpty(t, check("--changed", "schemas/dist/missing.rs").Base.Unknowns)
	for _, invalid := range []string{`{}`, `{"version":2,"service":"store","operations":[],"unknowns":[]}`, `{} {}`, `{"version":1,"service":"store","operations":[],"unknowns":[],"extra":true}`} {
		require.NoError(t, os.WriteFile(diff, []byte(invalid), 0o600))
		_, err := runTasks(t, "tasks", "consumers", base, head, "--repo", root, "--root", "schemas", "--file", "ci/tasks.json", "--impact", diff)
		require.ErrorContains(t, err, "--impact")
	}
	for _, p := range []string{"schemas/dist/../oops", "schemas/dist/*", "other/dist/types.go"} {
		_, err := runTasks(t, "tasks", "consumers", base, head, "--repo", root, "--root", "schemas", "--file", "ci/tasks.json", "--changed", p)
		require.ErrorContains(t, err, "expected a literal file")
	}
}
