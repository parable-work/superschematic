package tasks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/schemadeps"
	"github.com/parable-work/superschematic/tasks"
)

func TestSchemaPackageKeys(t *testing.T) {
	// Use the graph collector that build-all uses. Only its committed copy
	// and the source tree are visible to the planner.
	checkout := t.TempDir()
	dist := filepath.Join(checkout, "schemas/dist")
	write := func(name, data string) {
		t.Helper()
		file := filepath.Join(dist, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0755))
		require.NoError(t, os.WriteFile(file, []byte(data), 0644))
	}
	prefix := naming.Active().GoModulePrefix()
	write("sdk/go/shop-api/go.mod", "module "+prefix+"sdk/go/shop-api\n")
	write("types/go/shop-api/go.mod", "module "+prefix+"types/go/shop-api\nrequire "+prefix+"types/go/shop-db v0.0.0\n")
	write("types/go/shop-db/go.mod", "module "+prefix+"types/go/shop-db\n")
	write("types/rust/shop-api/Cargo.toml", "[package]\nname = \""+naming.Active().RustCratePrefix+"shop-api-types\"\n")
	graph, err := schemadeps.CollectFromDist(dist, map[string]string{
		"sdk/go/shop-api": "shop-api", "types/go/shop-api": "shop-api",
		"types/go/shop-db": "shop-db", "types/rust/shop-api": "shop-api",
	})
	require.NoError(t, err)

	plan := func(t *testing.T, edit func(*tasks.File, map[string]MemoryFile)) (*tasks.Plan, error) {
		t.Helper()
		files := testFiles()
		files["schemas/superschematic.toml"] = MemoryFile{Data: []byte("npm_scope = \"@acme\"\n[deps]\ncopy = \"schemas/deps.gen.json\"\n")}
		data, err := json.Marshal(graph)
		require.NoError(t, err)
		files["schemas/deps.gen.json"] = MemoryFile{Data: data}
		files["go.work"] = MemoryFile{Data: []byte("schemas/dist/sdk/go/shop-api\nschemas/dist/sdk/go/shop-api/go.mod\n")}
		files["Cargo.toml"] = MemoryFile{Data: []byte("schemas/dist/types/rust/shop-api")}
		files["copy.txt"] = MemoryFile{Data: []byte("schemas/dist/types")}
		consumer := func(file, by string) tasks.Task {
			return tasks.Task{
				Run: []string{"test"}, Hermetic: true,
				Inputs: []tasks.Input{{Kind: "manifest", Spec: json.RawMessage(`{"file":"` + file + `"}`)}},
				Uses:   []tasks.Use{{Family: "build", Output: "generated", By: by}},
			}
		}
		f := &tasks.File{
			Version: tasks.FileVersion, Image: testImage, Platform: "linux/amd64",
			Families: map[string]tasks.Family{"build": {
				Over: tasks.FamilyOver{Kind: tasks.InputSchema, Spec: json.RawMessage(`{"root":"schemas"}`)},
				Run:  []string{"superschematic", "build", "{unit.dir}"}, Hermetic: true,
				Outputs: []tasks.Output{{Name: "generated", Kind: tasks.OutputPaths, KeyBy: tasks.OutputKeyByContent,
					Paths: []string{"schemas/dist/sdk/*/{unit}", "schemas/dist/types/*/{unit}", "schemas/dist/sql/{unit}"}}},
			}},
			Tasks: map[string]tasks.Task{
				"client":    consumer("go.work", tasks.EdgeByPackage),
				"rust":      consumer("Cargo.toml", tasks.EdgeByPackage),
				"bundle":    consumer("go.work", tasks.EdgeByCovering),
				"directory": consumer("copy.txt", ""),
			},
		}
		if edit != nil {
			edit(f, files)
		}
		encoded, err := f.Encode()
		require.NoError(t, err)
		f, err = tasks.Decode(encoded)
		require.NoError(t, err)
		return Plan(PlanInput{Registry: testRegistry(t), File: f, Tree: MemoryTree(FormatSHA1, files), Format: FormatSHA1, Commit: commitA})
	}

	p, err := plan(t, nil)
	require.NoError(t, err)
	encoded, err := p.Encode()
	require.NoError(t, err)
	p, err = tasks.DecodePlan(encoded)
	require.NoError(t, err)
	require.Equal(t, []tasks.Use{
		{Task: "build-shop-api", Output: "generated-go-shop-api-sdk"},
		{Task: "build-shop-api", Output: "generated-go-shop-api-types"},
		{Task: "build-shop-db", Output: "generated-go-shop-db-types"},
	}, p.Tasks["client"].Uses)
	// The Rust types do not import shop-db, but the schema reaches it.
	// Keep the entire unmatched dependency.
	require.Equal(t, []tasks.Use{
		{Task: "build-shop-api", Output: "generated-rust-shop-api-types"},
		{Task: "build-shop-db", Output: "generated"},
	}, p.Tasks["rust"].Uses)
	require.Equal(t, []tasks.Use{
		{Task: "build-shop-api", Output: "generated"},
		{Task: "build-shop-db", Output: "generated"},
	}, p.Tasks["bundle"].Uses)

	complete := func(p *tasks.Plan, name string) string {
		t.Helper()
		task := p.Tasks[name]
		var values []tasks.AwaitedValue
		for _, a := range task.Awaits {
			require.Equal(t, tasks.AwaitByContent, a.By)
			producer := p.Tasks[a.Task]
			out, ok := findTaskOutput(tasks.Task{Outputs: producer.Outputs}, a.Output)
			require.True(t, ok)
			d, err := tasks.DigestPaths(checkout, out.Paths)
			require.NoError(t, err)
			values = append(values, tasks.AwaitedValue{Task: a.Task, Output: a.Output, By: a.By, Value: d})
		}
		k, err := tasks.CompleteKey(*task.PreKey, values)
		require.NoError(t, err)
		return k
	}
	goKey, rustKey, bundleKey := complete(p, "client"), complete(p, "rust"), complete(p, "bundle")
	edited, err := plan(t, func(_ *tasks.File, files map[string]MemoryFile) {
		files["schemas/services/shop-api/src/api.schema.ts"] = MemoryFile{Data: []byte("export class Changed {}\n")}
	})
	require.NoError(t, err)
	require.NotEqual(t, p.Tasks["build-shop-api"].Key, edited.Tasks["build-shop-api"].Key)
	write("types/rust/shop-api/src/lib.rs", "pub struct Changed;")
	require.Equal(t, goKey, complete(edited, "client"))
	require.NotEqual(t, rustKey, complete(edited, "rust"))
	require.NotEqual(t, bundleKey, complete(edited, "bundle"))
	write("types/go/shop-db/types.go", "package types")
	require.NotEqual(t, goKey, complete(edited, "client"), "an unchanged SDK must include its transitive type inputs")

	t.Run("unknown generated files retain covering", func(t *testing.T) {
		p, err := plan(t, func(_ *tasks.File, files map[string]MemoryFile) {
			files["go.work"] = MemoryFile{Data: []byte("schemas/dist/sdk/go/shop-api\nschemas/dist/sql/shop-api/schema.sql")}
		})
		require.NoError(t, err)
		require.Equal(t, p.Tasks["bundle"].Uses, p.Tasks["client"].Uses)
	})
	t.Run("same platform only", func(t *testing.T) {
		p, err := plan(t, func(f *tasks.File, _ map[string]MemoryFile) {
			family := f.Families["build"]
			family.Platforms = []string{"linux/arm64", "linux/amd64"}
			f.Families["build"] = family
			client := f.Tasks["client"]
			client.Uses[0].Platform = "linux/arm64"
			f.Tasks = map[string]tasks.Task{"client": client}
		})
		require.NoError(t, err)
		for _, u := range p.Tasks["client"].Uses {
			require.Equal(t, "linux/arm64", p.Tasks[u.Task].Platform)
		}
	})
	t.Run("long output names remain distinct and portable", func(t *testing.T) {
		p, err := plan(t, func(f *tasks.File, _ map[string]MemoryFile) {
			name := strings.Repeat("a", 199)
			f.Families["build"].Outputs[0].Name = name
			for _, task := range f.Tasks {
				task.Uses[0].Output = name
			}
		})
		require.NoError(t, err)
		require.Len(t, p.Tasks["client"].Uses, 3)
		for _, u := range p.Tasks["client"].Uses {
			require.LessOrEqual(t, len(u.Output), 200)
		}
		require.NotEmpty(t, complete(p, "client"))
	})
	t.Run("invalid graph and output conflicts fail closed", func(t *testing.T) {
		for _, tc := range []struct {
			name, want string
			edit       func(*tasks.File, map[string]MemoryFile)
		}{
			{"missing", "tracked regular file", func(_ *tasks.File, files map[string]MemoryFile) { delete(files, "schemas/deps.gen.json") }},
			{"version", "unsupported package graph version", func(_ *tasks.File, files map[string]MemoryFile) {
				files["schemas/deps.gen.json"] = MemoryFile{Data: []byte(`{"version":99}`)}
			}},
			{"path", "literal directory", func(_ *tasks.File, files map[string]MemoryFile) {
				files["schemas/deps.gen.json"] = MemoryFile{Data: []byte(`{"version":1,"packages":[{"language":"go","id":"shop","path":"../secrets","service":"shop"}]}`)}
			}},
			{"nested packages", "overlaps", func(_ *tasks.File, files map[string]MemoryFile) {
				var g schemadeps.Graph
				require.NoError(t, json.Unmarshal(files["schemas/deps.gen.json"].Data, &g))
				nested := g.Packages[0]
				nested.ID += "-nested"
				nested.Path += "/nested"
				g.Packages = append(g.Packages, nested)
				data, err := json.Marshal(g)
				require.NoError(t, err)
				files["schemas/deps.gen.json"] = MemoryFile{Data: data}
			}},
			{"overlapping transitive owner", "multiple members", func(f *tasks.File, _ map[string]MemoryFile) {
				out := &f.Families["build"].Outputs[0]
				out.Paths = append(out.Paths, "schemas/dist/types/go/shop-db")
			}},
			{"by key", "content-keyed paths output", func(f *tasks.File, _ map[string]MemoryFile) { f.Families["build"].Outputs[0].KeyBy = "" }},
			{"conflict", "conflicting output", func(f *tasks.File, _ map[string]MemoryFile) {
				family := f.Families["build"]
				family.Outputs = append(family.Outputs, tasks.Output{Name: "generated-go-shop-api-sdk", Kind: tasks.OutputValue})
				f.Families["build"] = family
			}},
			{"missing transitive producer", "does not cover it", func(f *tasks.File, _ map[string]MemoryFile) {
				family := f.Families["build"]
				family.Over.Exclude = []string{"schemas/services/shop-db"}
				f.Families["build"] = family
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := plan(t, tc.edit)
				require.ErrorContains(t, err, tc.want)
			})
		}
	})
}
