package tasks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/goldentest"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/tasks"
)

const (
	testImage = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918"
	testOther = "sha256:0b1c2d3e4f5061728394a5b6c7d8e9f00b1c2d3e4f5061728394a5b6c7d8e9f0"
	commitA   = "1111111111111111111111111111111111111111"
	commitB   = "2222222222222222222222222222222222222222"
)

// testRegistry is a registry with the core's two resolvers and `manifest`,
// a resolver that reads go.work as a manifest would be read: each line is
// a path, tracked or one a build writes.
func testRegistry(t *testing.T) *registry.Registry {
	t.Helper()
	reg := registry.New(naming.Default())
	require.NoError(t, Register(reg))
	require.NoError(t, reg.RegisterTaskResolver(registry.TaskResolverSpec{
		Kind: "manifest",
		Spec: json.RawMessage(`{"type":"object","required":["file"],"additionalProperties":false,"properties":{"file":{"type":"string"}}}`),
		Resolve: func(req registry.TaskResolveRequest) (registry.TaskResolution, error) {
			var spec struct {
				File string `json:"file"`
			}
			if err := json.Unmarshal(req.Spec, &spec); err != nil {
				return registry.TaskResolution{}, err
			}
			data, err := req.Tree.Read(spec.File)
			if err != nil {
				return registry.TaskResolution{}, err
			}
			out := registry.TaskResolution{Paths: []string{spec.File}}
			for _, line := range strings.Fields(string(data)) {
				if tracked := match(req.Tree, line); len(tracked) > 0 {
					out.Paths = append(out.Paths, tracked...)
					continue
				}
				out.Generated = append(out.Generated, registry.TaskGeneratedPath{Path: line, From: spec.File})
			}
			return out, nil
		},
	}))
	return reg
}

// testFiles is a small repository: a Go module, a script, and a schemas
// root of three services, of which shop-api names shop-db and nothing
// names shop.
func testFiles() map[string]MemoryFile {
	file := func(s string) MemoryFile { return MemoryFile{Data: []byte(s)} }
	return map[string]MemoryFile{
		".golangci.yml":               file("linters: {}\n"),
		"go.mod":                      file("module example.com/shop\n"),
		"go/main.go":                  file("package main\n"),
		"go/main_test.go":             file("package main\n"),
		"scripts/run.sh":              {Data: []byte("#!/bin/sh\n"), Mode: ModeExecutable},
		"docs/readme.md":              file("# shop\n"),
		"schemas/superschematic.toml": file("npm_scope = \"@acme\"\n"),
		"schemas/tsconfig.base.json":  file(`{"paths": {"@acme/shop-db": [], "@acme/shop-api": [], "@acme/shop": []}}`),
		"schemas/services/shop-db/schema.config.ts":        file("export default defineConfig({ name: \"shop-db\" });\n"),
		"schemas/services/shop-db/package.json":            file(`{"name": "@acme/shop-db"}`),
		"schemas/services/shop-db/src/db.schema.ts":        file("export class Product {}\n"),
		"schemas/services/shop-api/schema.config.ts":       file("import { ShopDb } from \"@acme/shop-db\";\nexport default defineConfig({ name: \"shop-api\", authDb: ShopDb });\n"),
		"schemas/services/shop-api/package.json":           file(`{"name": "@acme/shop-api"}`),
		"schemas/services/shop-api/src/api.schema.ts":      file("export class Products {}\n"),
		"schemas/services/shop/schema.config.yaml":         file("name: shop\nkind: General\n"),
		"schemas/services/shop/src/shop.schema.yaml":       file("name: shop\n"),
		"schemas/services/_drafts/notes.md":                file("not a service\n"),
		"other/schemas/services/shop-api/schema.config.ts": file("export default defineConfig({ name: \"shop-api\" });\n"),
	}
}

// testFile is the task file the plan tests read: schema-build writes the
// generated tree, lint reads the Go sources, test reads them and uses what
// schema-build wrote and follows lint, and smoke is not hermetic.
func testFile() *tasks.File {
	spec := func(v any) json.RawMessage {
		data, err := tasks.Canonical(v)
		if err != nil {
			panic(err)
		}
		return data
	}
	paths := func(p ...string) tasks.Input {
		return tasks.Input{Kind: tasks.InputPath, Spec: spec(map[string]any{"paths": p})}
	}
	return &tasks.File{
		Version:  tasks.FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks: map[string]tasks.Task{
			"schema-build": {
				Run:      []string{"superschematic", "build-all", "schemas/services"},
				Inputs:   []tasks.Input{{Kind: tasks.InputSchema, Spec: spec(map[string]any{"service": "shop-api", "root": "schemas"})}},
				Outputs:  []tasks.Output{{Name: "generated", Kind: tasks.OutputPaths, Paths: []string{"schemas/dist"}}},
				Hermetic: true,
			},
			"lint": {
				Run:      []string{"golangci-lint", "run"},
				Inputs:   []tasks.Input{paths(".golangci.yml"), paths("go")},
				Hermetic: true,
			},
			"test": {
				Run:      []string{"go", "test", "./..."},
				Inputs:   []tasks.Input{paths("go", "go.mod"), paths("scripts/run.sh")},
				Uses:     []tasks.Use{{Task: "schema-build", Output: "generated"}},
				After:    []string{"lint"},
				Hermetic: true,
				Sections: map[string]json.RawMessage{"forge": json.RawMessage(`{"tier":"pr"}`)},
			},
			"smoke": {
				Run:   []string{"scripts/run.sh"},
				After: []string{"test"},
			},
		},
		Sections: map[string]json.RawMessage{"forge": json.RawMessage(`{"tiers":["pr"]}`)},
	}
}

func planOf(t *testing.T, format string, files map[string]MemoryFile, file *tasks.File, base *tasks.File) *tasks.Plan {
	t.Helper()
	in := PlanInput{Registry: testRegistry(t), File: file, Tree: MemoryTree(format, files), Format: format, Commit: commitA}
	if base != nil {
		in.Base, in.BaseFile = commitB, base
	}
	plan, err := Plan(in)
	require.NoError(t, err)
	return plan
}

func keysOf(plan *tasks.Plan) map[string]string {
	out := map[string]string{}
	for name, task := range plan.Tasks {
		if task.Key != nil {
			out[name] = *task.Key
		}
	}
	return out
}

// changed lists the tasks whose key differs between two plans.
func changed(t *testing.T, before, after *tasks.Plan) []string {
	t.Helper()
	var names []string
	a, b := keysOf(before), keysOf(after)
	require.Len(t, b, len(a))
	for _, name := range before.Order {
		if a[name] != b[name] {
			names = append(names, name)
		}
	}
	return names
}

// TestKeyVectors holds the keys of a fixed tree and a fixed task file. A
// key is what a forge reuses work by, so a change to how a key is made
// must raise tasks.KeyVersion: the golden is rewritten only when the key
// version moved, or when no key did.
func TestKeyVectors(t *testing.T) {
	const golden = "testdata/plan.golden.json"
	for _, format := range []string{FormatSHA1, FormatSHA256} {
		plan := planOf(t, format, testFiles(), testFile(), nil)
		got, err := plan.Encode()
		require.NoError(t, err)
		// What `tasks plan` prints is what a reader decodes.
		_, err = tasks.DecodePlan(got)
		require.NoError(t, err)
		path := strings.Replace(golden, ".golden", "."+format+".golden", 1)
		want, readErr := os.ReadFile(path)
		if goldentest.Updating() {
			if readErr == nil {
				old, err := tasks.DecodePlan(want)
				require.NoError(t, err)
				if old.KeyVersion == plan.KeyVersion {
					require.Equal(t, keysOf(old), keysOf(plan), "the keys of a fixed tree changed and tasks.KeyVersion did not: raise it, since no key made before the change may equal one made after")
				}
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, got, 0o644))
			continue
		}
		require.NoError(t, readErr, "run go test ./internal/tasks -update")
		require.Equal(t, string(want), string(got), "the plan of a fixed tree changed; if a key did, raise tasks.KeyVersion before go test ./internal/tasks -update")
	}
}

func TestKeysOfTwoObjectFormatsNeverMatch(t *testing.T) {
	one := planOf(t, FormatSHA1, testFiles(), testFile(), nil)
	two := planOf(t, FormatSHA256, testFiles(), testFile(), nil)
	require.Equal(t, "4:sha1", one.KeyVersion)
	require.Equal(t, "4:sha256", two.KeyVersion)
	for name, key := range keysOf(one) {
		require.NotEqual(t, key, keysOf(two)[name], name)
	}
}

// TestAChangedInputChangesTheKeysDownstreamThroughUses: an edit changes the
// key of each task that reads the file, and of each task that uses an
// output of one of those. A task that only comes after one keeps its key.
func TestAChangedInputChangesTheKeysDownstreamThroughUses(t *testing.T) {
	before := planOf(t, FormatSHA1, testFiles(), testFile(), nil)
	edit := func(path, content string) *tasks.Plan {
		files := testFiles()
		files[path] = MemoryFile{Data: []byte(content), Mode: files[path].Mode}
		return planOf(t, FormatSHA1, files, testFile(), nil)
	}
	// shop-db is reached by shop-api, the service schema-build names, and
	// test uses schema-build's output.
	require.Equal(t, []string{"schema-build", "test"}, changed(t, before, edit("schemas/services/shop-db/src/db.schema.ts", "export class Product { sku: string }\n")))
	// Only lint reads its config; test comes after lint and reads nothing
	// of it.
	require.Equal(t, []string{"lint"}, changed(t, before, edit(".golangci.yml", "linters: { enable: [govet] }\n")))
	// Both lint and test read the Go sources.
	require.Equal(t, []string{"lint", "test"}, changed(t, before, edit("go/main.go", "package main\n\nfunc main() {}\n")))
	// Nothing reads the docs, and nothing names the service shop.
	require.Empty(t, changed(t, before, edit("docs/readme.md", "# the shop\n")))
	require.Empty(t, changed(t, before, edit("schemas/services/shop/src/shop.schema.yaml", "name: shop\ntypes: {}\n")))
	// A file of the schemas root that belongs to no service is every
	// schema input's.
	require.Equal(t, []string{"schema-build", "test"}, changed(t, before, edit("schemas/tsconfig.base.json", "{}")))
}

func TestAModeChangeChangesTheKey(t *testing.T) {
	before := planOf(t, FormatSHA1, testFiles(), testFile(), nil)
	files := testFiles()
	files["scripts/run.sh"] = MemoryFile{Data: files["scripts/run.sh"].Data, Mode: ModeFile}
	require.Equal(t, []string{"test"}, changed(t, before, planOf(t, FormatSHA1, files, testFile(), nil)))
	files["scripts/run.sh"] = MemoryFile{Data: []byte("../go/main.go"), Mode: ModeSymlink}
	require.Equal(t, []string{"test"}, changed(t, before, planOf(t, FormatSHA1, files, testFile(), nil)))
}

func TestOnlyWorkFieldsEnterAKey(t *testing.T) {
	before := planOf(t, FormatSHA1, testFiles(), testFile(), nil)
	edit := func(change func(*tasks.File)) *tasks.Plan {
		file := testFile()
		change(file)
		return planOf(t, FormatSHA1, testFiles(), file, nil)
	}
	set := func(name string, change func(*tasks.Task)) func(*tasks.File) {
		return func(f *tasks.File) {
			task := f.Tasks[name]
			change(&task)
			f.Tasks[name] = task
		}
	}
	// A section and an after edge are a forge's and the order's.
	require.Empty(t, changed(t, before, edit(set("test", func(task *tasks.Task) {
		task.Sections = map[string]json.RawMessage{"forge": json.RawMessage(`{"tier":"nightly","timeoutSeconds":900}`)}
	}))))
	require.Empty(t, changed(t, before, edit(set("test", func(task *tasks.Task) { task.After = nil }))))
	require.Empty(t, changed(t, before, edit(func(f *tasks.File) { f.Sections = nil })))
	// The command, the environment, the image, the platform and a
	// service container are the work.
	require.Equal(t, []string{"lint"}, changed(t, before, edit(set("lint", func(task *tasks.Task) { task.Run = append(task.Run, "--fix") }))))
	require.Equal(t, []string{"lint"}, changed(t, before, edit(set("lint", func(task *tasks.Task) { task.Env = map[string]string{"CGO_ENABLED": "0"} }))))
	require.Equal(t, []string{"lint"}, changed(t, before, edit(set("lint", func(task *tasks.Task) { task.Image = testOther }))))
	require.Equal(t, []string{"lint"}, changed(t, before, edit(set("lint", func(task *tasks.Task) { task.Platform = "linux/arm64" }))))
	require.Equal(t, []string{"lint"}, changed(t, before, edit(set("lint", func(task *tasks.Task) {
		task.Services = []tasks.Service{{Name: "postgres", Image: "postgres@" + testOther}}
	}))))
	// The file's image is every task's that names none.
	require.Equal(t, []string{"lint", "schema-build", "test"}, changed(t, before, edit(func(f *tasks.File) { f.Image = testOther })))
	// An output's paths are what a task that uses it reads.
	require.Equal(t, []string{"schema-build", "test"}, changed(t, before, edit(set("schema-build", func(task *tasks.Task) {
		task.Outputs = []tasks.Output{{Name: "generated", Kind: tasks.OutputPaths, Paths: []string{"schemas/dist", "schemas/gen"}}}
	}))))
}

func TestATaskThatIsNotHermeticHasNoKey(t *testing.T) {
	plan := planOf(t, FormatSHA1, testFiles(), testFile(), nil)
	require.Nil(t, plan.Tasks["smoke"].Key)
	require.NotEmpty(t, plan.Tasks["smoke"].WorkHash)
	require.Equal(t, []string{"lint", "schema-build", "test", "smoke"}, plan.Order)

	// A file edited by hand may hold what the kind's verification
	// refuses: a hermetic task over one that is not.
	file := testFile()
	build := file.Tasks["schema-build"]
	build.Hermetic = false
	file.Tasks["schema-build"] = build
	_, err := Plan(PlanInput{Registry: testRegistry(t), File: file, Tree: MemoryTree(FormatSHA1, testFiles()), Format: FormatSHA1, Commit: commitA})
	require.ErrorContains(t, err, "task test is hermetic and uses output generated of task schema-build, which has no key")
}

// TestABaseKeysAnEditedTaskOnBothDefinitions: with a base, a task whose
// work fields differ from the base's is keyed on both definitions and on
// the inputs of both, and so is each task that uses it. Those keys differ
// from the keys the same tree has with no base.
func TestABaseKeysAnEditedTaskOnBothDefinitions(t *testing.T) {
	landed := planOf(t, FormatSHA1, testFiles(), testFile(), nil)

	// The same file at the base: nothing was edited, so every key is the
	// key of the landed tree.
	same := planOf(t, FormatSHA1, testFiles(), testFile(), testFile())
	require.Empty(t, changed(t, landed, same))
	require.Equal(t, commitB, same.Base)
	for _, task := range same.Tasks {
		require.Empty(t, task.BaseWorkHash)
	}

	// The base ran lint over the docs too. The change narrows it.
	base := testFile()
	lint := base.Tasks["lint"]
	lint.Inputs = append(lint.Inputs, tasks.Input{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["docs"]}`)})
	base.Tasks["lint"] = lint
	edited := planOf(t, FormatSHA1, testFiles(), testFile(), base)
	require.Equal(t, []string{"lint"}, changed(t, landed, edited))
	baseHash, err := base.WorkHash("lint")
	require.NoError(t, err)
	require.Equal(t, baseHash, edited.Tasks["lint"].BaseWorkHash)
	require.Equal(t, landed.Tasks["lint"].WorkHash, edited.Tasks["lint"].WorkHash)

	// The key still covers what the base's definition read: an edit to
	// the docs changes it, though the new definition reads none of them.
	files := testFiles()
	files["docs/readme.md"] = MemoryFile{Data: []byte("# the shop\n")}
	require.Equal(t, []string{"lint"}, changed(t, edited, planOf(t, FormatSHA1, files, testFile(), base)))

	// An edit to a task others use reaches them through uses.
	base = testFile()
	build := base.Tasks["schema-build"]
	build.Run = []string{"superschematic", "build-all", "schemas/services", "--no-cache"}
	base.Tasks["schema-build"] = build
	require.Equal(t, []string{"schema-build", "test"}, changed(t, landed, planOf(t, FormatSHA1, testFiles(), testFile(), base)))

	// A task the base does not hold is new, and keyed on what it is.
	base = testFile()
	delete(base.Tasks, "lint")
	test := base.Tasks["test"]
	test.After = nil
	base.Tasks["test"] = test
	require.Empty(t, changed(t, landed, planOf(t, FormatSHA1, testFiles(), testFile(), base)))

	// A path the base's definition named and the commit dropped digests
	// as nothing; it does not fail the plan.
	base = testFile()
	lint = base.Tasks["lint"]
	lint.Inputs = []tasks.Input{{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["removed/dir"]}`)}}
	base.Tasks["lint"] = lint
	require.Equal(t, []string{"lint"}, changed(t, landed, planOf(t, FormatSHA1, testFiles(), testFile(), base)))
}

// TestAPathAManifestNamesAndNoFileHoldsMustBeUsed: a resolver reports a
// path a manifest points at and the commit does not hold. The plan fails
// unless the task uses an output that covers it, and names the edge.
func TestAPathAManifestNamesAndNoFileHoldsMustBeUsed(t *testing.T) {
	files := testFiles()
	files["go.work"] = MemoryFile{Data: []byte("go\nschemas/dist/types/go/shop-api\n")}
	manifest := tasks.Input{Kind: "manifest", Spec: json.RawMessage(`{"file":"go.work"}`)}
	plan := func(change func(*tasks.File)) (*tasks.Plan, error) {
		file := testFile()
		change(file)
		return Plan(PlanInput{Registry: testRegistry(t), File: file, Tree: MemoryTree(FormatSHA1, files), Format: FormatSHA1, Commit: commitA})
	}
	add := func(name string) func(*tasks.File) {
		return func(f *tasks.File) {
			task := f.Tasks[name]
			task.Inputs = append(task.Inputs, manifest)
			f.Tasks[name] = task
		}
	}

	// test uses the output that covers the path.
	got, err := plan(add("test"))
	require.NoError(t, err)
	require.Equal(t, 3, got.Tasks["test"].Inputs[2].Files, "go.work and the two Go files it names")

	// lint does not, and the output that would cover it is named.
	_, err = plan(add("lint"))
	require.ErrorContains(t, err, "task lint: go.work names schemas/dist/types/go/shop-api, which no tracked file of the commit holds")
	require.ErrorContains(t, err, `Output generated of task schema-build covers it: add `+"`"+`uses: [{ task: schema-build, output: "generated" }]`+"`")

	// No output covers a path nothing declares.
	files["go.work"] = MemoryFile{Data: []byte("vendor/generated\n")}
	_, err = plan(add("test"))
	require.ErrorContains(t, err, "task test: go.work names vendor/generated, which no tracked file of the commit holds and no task's output covers")
}

func TestADirectorySeveralOutputsWriteIntoMustBeUsedWhole(t *testing.T) {
	files := testFiles()
	files["go.work"] = MemoryFile{Data: []byte("go\nschemas/dist\n")}
	manifest := tasks.Input{Kind: "manifest", Spec: json.RawMessage(`{"file":"go.work"}`)}
	types := tasks.Use{Task: "schema-build", Output: "generated"}
	docs := tasks.Use{Task: "docs-build", Output: "site"}
	plan := func(uses ...tasks.Use) (*tasks.Plan, error) {
		file := testFile()
		build := file.Tasks["schema-build"]
		build.Outputs = []tasks.Output{{Name: "generated", Kind: tasks.OutputPaths, Paths: []string{"schemas/dist/types"}}}
		file.Tasks["schema-build"] = build
		file.Tasks["docs-build"] = tasks.Task{
			Run:      []string{"scripts/run.sh"},
			Inputs:   []tasks.Input{{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["docs"]}`)}},
			Outputs:  []tasks.Output{{Name: "site", Kind: tasks.OutputPaths, Paths: []string{"schemas/dist/docs"}}},
			Hermetic: true,
		}
		test := file.Tasks["test"]
		test.Inputs = append(test.Inputs, manifest)
		test.Uses = uses
		file.Tasks["test"] = test
		return Plan(PlanInput{Registry: testRegistry(t), File: file, Tree: MemoryTree(FormatSHA1, files), Format: FormatSHA1, Commit: commitA})
	}

	// No one output covers schemas/dist, and test uses both that write under it.
	got, err := plan(types, docs)
	require.NoError(t, err)
	require.NotNil(t, got.Tasks["test"].Key)

	// test uses one, and the plan names the other.
	_, err = plan(types)
	require.ErrorContains(t, err, "task test: go.work names schemas/dist, which no tracked file of the commit holds. Outputs of 2 tasks write under it, and the task must use each: add `uses: [{ task: docs-build, output: \"site\" }]`")

	// test uses neither, and the plan names both.
	_, err = plan()
	require.ErrorContains(t, err, "add `uses: [{ task: docs-build, output: \"site\" }, { task: schema-build, output: \"generated\" }]`")
}

func TestOrderRefusesWhatAHandEditedFileMayHold(t *testing.T) {
	edit := func(change func(*tasks.File)) error {
		file := testFile()
		change(file)
		_, err := Order(file)
		return err
	}
	require.ErrorContains(t, edit(func(f *tasks.File) {
		lint := f.Tasks["lint"]
		lint.After = []string{"smoke"}
		f.Tasks["lint"] = lint
	}), "the tasks lint, smoke, test form a cycle through uses and after")
	require.ErrorContains(t, edit(func(f *tasks.File) {
		lint := f.Tasks["lint"]
		lint.After = []string{"vet"}
		f.Tasks["lint"] = lint
	}), "task lint names task vet, which the task file does not hold")
	require.ErrorContains(t, edit(func(f *tasks.File) {
		test := f.Tasks["test"]
		test.Uses = []tasks.Use{{Task: "schema-build", Output: "sdk"}}
		f.Tasks["test"] = test
	}), "task test uses output sdk of task schema-build, which declares no such output")
}

func TestAPlanRefusesAnInputNoResolverResolves(t *testing.T) {
	file := testFile()
	lint := file.Tasks["lint"]
	lint.Inputs = []tasks.Input{{Kind: "cargo", Spec: json.RawMessage(`{"crate":"shop"}`)}}
	file.Tasks["lint"] = lint
	_, err := Plan(PlanInput{Registry: testRegistry(t), File: file, Tree: MemoryTree(FormatSHA1, testFiles()), Format: FormatSHA1, Commit: commitA})
	require.ErrorContains(t, err, `task lint: inputs[0] is of kind "cargo", which no resolver of this binary resolves (registered: manifest, path, schema)`)
}

// TestContentKeyedDirectOutput: when a hermetic task declares an output with
// keyBy: "content", the producer keeps a ready Key while a downstream task that
// uses it gets a PreKey and Awaits entry with By: "content" (and Key == nil).
func TestContentKeyedDirectOutput(t *testing.T) {
	file := testFile()
	sb := file.Tasks["schema-build"]
	sb.Outputs = []tasks.Output{{
		Name:  "generated",
		Kind:  tasks.OutputPaths,
		Paths: []string{"schemas/dist"},
		KeyBy: tasks.OutputKeyByContent,
	}}
	file.Tasks["schema-build"] = sb

	plan := planOf(t, FormatSHA1, testFiles(), file, nil)
	require.Equal(t, tasks.PlanVersion, plan.Version)
	require.Equal(t, "4:sha1", plan.KeyVersion)

	// Producer and unrelated ready tasks have Key; pending downstream has PreKey + Awaits;
	// non-hermetic task has neither.
	require.NotNil(t, plan.Tasks["schema-build"].Key)
	require.Nil(t, plan.Tasks["schema-build"].PreKey)
	require.Empty(t, plan.Tasks["schema-build"].Awaits)

	require.NotNil(t, plan.Tasks["lint"].Key)
	require.Nil(t, plan.Tasks["lint"].PreKey)

	testTask := plan.Tasks["test"]
	require.Nil(t, testTask.Key)
	require.NotNil(t, testTask.PreKey)
	require.Equal(t, []tasks.Await{{Task: "schema-build", Output: "generated", By: tasks.AwaitByContent}}, testTask.Awaits)

	require.Nil(t, plan.Tasks["smoke"].Key)
	require.Nil(t, plan.Tasks["smoke"].PreKey)
	require.Empty(t, plan.Tasks["smoke"].Awaits)

	// Round-trip through Encode and DecodePlan, verifying JSON shape.
	data, err := plan.Encode()
	require.NoError(t, err)
	decoded, err := tasks.DecodePlan(data)
	require.NoError(t, err)
	again, err := decoded.Encode()
	require.NoError(t, err)
	require.Equal(t, string(data), string(again))
	require.Nil(t, decoded.Tasks["test"].Key)
	require.NotNil(t, decoded.Tasks["test"].PreKey)
	require.Equal(t, *testTask.PreKey, *decoded.Tasks["test"].PreKey)
	require.Equal(t, testTask.Awaits, decoded.Tasks["test"].Awaits)

	var raw struct {
		Tasks map[string]map[string]any `json:"tasks"`
	}
	require.NoError(t, json.Unmarshal(data, &raw))
	_, testHasKey := raw.Tasks["test"]["key"]
	require.False(t, testHasKey, "pending task must omit key in JSON")
	require.Equal(t, *testTask.PreKey, raw.Tasks["test"]["preKey"])
	smokeKey, smokeHasKey := raw.Tasks["smoke"]["key"]
	require.True(t, smokeHasKey)
	require.Nil(t, smokeKey)
}

// TestContentKeyedMultiHopChain: A (keyBy: "content") -> B (keyBy: "key" and
// keyBy: "content") -> C (uses B by key) & D (uses B by content). Changing A's
// inputs changes A's key while leaving B, C, and D's pre-keys intact, so an
// unchanged output digest from A yields identical completed keys for B and C.
func TestContentKeyedMultiHopChain(t *testing.T) {
	pathsInput := func(p ...string) tasks.Input {
		spec, err := tasks.Canonical(map[string]any{"paths": p})
		require.NoError(t, err)
		return tasks.Input{Kind: tasks.InputPath, Spec: spec}
	}
	schemaInput := func(svc string) tasks.Input {
		spec, err := tasks.Canonical(map[string]any{"service": svc, "root": "schemas"})
		require.NoError(t, err)
		return tasks.Input{Kind: tasks.InputSchema, Spec: spec}
	}
	file := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks: map[string]tasks.Task{
			"a": {
				Run:      []string{"gen"},
				Inputs:   []tasks.Input{schemaInput("shop-api")},
				Outputs:  []tasks.Output{{Name: "gen", Kind: tasks.OutputPaths, Paths: []string{"schemas/dist"}, KeyBy: tasks.OutputKeyByContent}},
				Hermetic: true,
			},
			"b": {
				Run:    []string{"build-lib"},
				Inputs: []tasks.Input{pathsInput("go/main.go")},
				Uses:   []tasks.Use{{Task: "a", Output: "gen"}},
				Outputs: []tasks.Output{
					{Name: "lib", Kind: tasks.OutputPaths, Paths: []string{"out/lib"}},
					{Name: "bundle", Kind: tasks.OutputPaths, Paths: []string{"out/bundle"}, KeyBy: tasks.OutputKeyByContent},
				},
				Hermetic: true,
			},
			"c": {
				Run:      []string{"test-app"},
				Inputs:   []tasks.Input{pathsInput("go/main_test.go")},
				Uses:     []tasks.Use{{Task: "b", Output: "lib"}},
				Hermetic: true,
			},
			"d": {
				Run:      []string{"verify-bundle"},
				Inputs:   []tasks.Input{pathsInput("go.mod")},
				Uses:     []tasks.Use{{Task: "b", Output: "bundle"}},
				Hermetic: true,
			},
		},
	}

	plan1 := planOf(t, FormatSHA1, testFiles(), file, nil)
	require.Equal(t, []string{"a", "b", "c", "d"}, plan1.Order)

	require.NotNil(t, plan1.Tasks["a"].Key)
	require.Nil(t, plan1.Tasks["a"].PreKey)

	require.Nil(t, plan1.Tasks["b"].Key)
	require.NotNil(t, plan1.Tasks["b"].PreKey)
	require.Equal(t, []tasks.Await{{Task: "a", Output: "gen", By: tasks.AwaitByContent}}, plan1.Tasks["b"].Awaits)

	require.Nil(t, plan1.Tasks["c"].Key)
	require.NotNil(t, plan1.Tasks["c"].PreKey)
	require.Equal(t, []tasks.Await{{Task: "b", Output: "lib", By: tasks.AwaitByKey}}, plan1.Tasks["c"].Awaits)

	require.Nil(t, plan1.Tasks["d"].Key)
	require.NotNil(t, plan1.Tasks["d"].PreKey)
	require.Equal(t, []tasks.Await{{Task: "b", Output: "bundle", By: tasks.AwaitByContent}}, plan1.Tasks["d"].Awaits)

	genDigest := tasks.DigestValue("generated-v1")
	keyB1, err := tasks.CompleteKey(*plan1.Tasks["b"].PreKey, []tasks.AwaitedValue{
		{Task: "a", Output: "gen", By: tasks.AwaitByContent, Value: genDigest},
	})
	require.NoError(t, err)
	keyC1, err := tasks.CompleteKey(*plan1.Tasks["c"].PreKey, []tasks.AwaitedValue{
		{Task: "b", Output: "lib", By: tasks.AwaitByKey, Value: keyB1},
	})
	require.NoError(t, err)

	// Edit A's input (shop-db schema). A's key changes, but B, C, and D keep
	// their exact PreKeys.
	editedFiles := testFiles()
	editedFiles["schemas/services/shop-db/src/db.schema.ts"] = MemoryFile{Data: []byte("export class Product { note?: string }\n")}
	plan2 := planOf(t, FormatSHA1, editedFiles, file, nil)

	require.NotEqual(t, *plan1.Tasks["a"].Key, *plan2.Tasks["a"].Key)
	require.Equal(t, *plan1.Tasks["b"].PreKey, *plan2.Tasks["b"].PreKey)
	require.Equal(t, *plan1.Tasks["c"].PreKey, *plan2.Tasks["c"].PreKey)
	require.Equal(t, *plan1.Tasks["d"].PreKey, *plan2.Tasks["d"].PreKey)

	// Same output digest from A -> identical completed keys for B and C.
	keyB2, err := tasks.CompleteKey(*plan2.Tasks["b"].PreKey, []tasks.AwaitedValue{
		{Task: "a", Output: "gen", By: tasks.AwaitByContent, Value: genDigest},
	})
	require.NoError(t, err)
	keyC2, err := tasks.CompleteKey(*plan2.Tasks["c"].PreKey, []tasks.AwaitedValue{
		{Task: "b", Output: "lib", By: tasks.AwaitByKey, Value: keyB2},
	})
	require.NoError(t, err)
	require.Equal(t, keyB1, keyB2)
	require.Equal(t, keyC1, keyC2)

	// Different output digest from A -> different completed keys for B and C.
	keyB3, err := tasks.CompleteKey(*plan2.Tasks["b"].PreKey, []tasks.AwaitedValue{
		{Task: "a", Output: "gen", By: tasks.AwaitByContent, Value: tasks.DigestValue("generated-v2")},
	})
	require.NoError(t, err)
	keyC3, err := tasks.CompleteKey(*plan2.Tasks["c"].PreKey, []tasks.AwaitedValue{
		{Task: "b", Output: "lib", By: tasks.AwaitByKey, Value: keyB3},
	})
	require.NoError(t, err)
	require.NotEqual(t, keyB1, keyB3)
	require.NotEqual(t, keyC1, keyC3)

	// Plan encodes and decodes cleanly.
	raw, err := plan2.Encode()
	require.NoError(t, err)
	_, err = tasks.DecodePlan(raw)
	require.NoError(t, err)
}

// TestContentKeyedMixedUsesAndSortedAwaits: a task using both a ready key-based
// upstream output and multiple content-keyed outputs hashes the ready upstream
// key into PreKey and emits sorted Awaits for the content-keyed outputs alone.
func TestContentKeyedMixedUsesAndSortedAwaits(t *testing.T) {
	pathsInput := func(p ...string) tasks.Input {
		spec, err := tasks.Canonical(map[string]any{"paths": p})
		require.NoError(t, err)
		return tasks.Input{Kind: tasks.InputPath, Spec: spec}
	}
	file := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks: map[string]tasks.Task{
			"static-up": {
				Run:      []string{"build-static"},
				Inputs:   []tasks.Input{pathsInput(".golangci.yml")},
				Outputs:  []tasks.Output{{Name: "cfg", Kind: tasks.OutputValue}},
				Hermetic: true,
			},
			"zeta-gen": {
				Run:      []string{"gen-zeta"},
				Inputs:   []tasks.Input{pathsInput("docs/readme.md")},
				Outputs:  []tasks.Output{{Name: "out", Kind: tasks.OutputValue, KeyBy: tasks.OutputKeyByContent}},
				Hermetic: true,
			},
			"alpha-gen": {
				Run:    []string{"gen-alpha"},
				Inputs: []tasks.Input{pathsInput("go.mod")},
				Outputs: []tasks.Output{
					{Name: "b-out", Kind: tasks.OutputValue, KeyBy: tasks.OutputKeyByContent},
					{Name: "a-out", Kind: tasks.OutputValue, KeyBy: tasks.OutputKeyByContent},
				},
				Hermetic: true,
			},
			"consumer": {
				Run:    []string{"consume"},
				Inputs: []tasks.Input{pathsInput("go/main.go")},
				// Intentionally out of order to verify Awaits canonical sorting.
				Uses: []tasks.Use{
					{Task: "zeta-gen", Output: "out"},
					{Task: "static-up", Output: "cfg"},
					{Task: "alpha-gen", Output: "b-out"},
					{Task: "alpha-gen", Output: "a-out"},
				},
				Hermetic: true,
			},
		},
	}

	before := planOf(t, FormatSHA1, testFiles(), file, nil)
	consumer := before.Tasks["consumer"]
	require.Nil(t, consumer.Key)
	require.NotNil(t, consumer.PreKey)
	require.Equal(t, []tasks.Await{
		{Task: "alpha-gen", Output: "a-out", By: tasks.AwaitByContent},
		{Task: "alpha-gen", Output: "b-out", By: tasks.AwaitByContent},
		{Task: "zeta-gen", Output: "out", By: tasks.AwaitByContent},
	}, consumer.Awaits)

	// Editing the ready static upstream's input changes consumer's PreKey.
	editStatic := testFiles()
	editStatic[".golangci.yml"] = MemoryFile{Data: []byte("linters: { enable: [errcheck] }\n")}
	afterStatic := planOf(t, FormatSHA1, editStatic, file, nil)
	require.NotEqual(t, *before.Tasks["static-up"].Key, *afterStatic.Tasks["static-up"].Key)
	require.NotEqual(t, *before.Tasks["consumer"].PreKey, *afterStatic.Tasks["consumer"].PreKey)

	// Editing a content-keyed upstream's input leaves consumer's PreKey intact.
	editContent := testFiles()
	editContent["docs/readme.md"] = MemoryFile{Data: []byte("# updated\n")}
	afterContent := planOf(t, FormatSHA1, editContent, file, nil)
	require.NotEqual(t, *before.Tasks["zeta-gen"].Key, *afterContent.Tasks["zeta-gen"].Key)
	require.Equal(t, *before.Tasks["consumer"].PreKey, *afterContent.Tasks["consumer"].PreKey)
}

// TestContentKeyedWithBase:
//   - Editing a content-keyed upstream task changes the upstream's Key (with
//     BaseWorkHash) while leaving the downstream's PreKey unchanged, so an
//     identical output digest still matches main's completed key.
//   - Editing the pending downstream task itself sets its BaseWorkHash and
//     changes its PreKey (covering base-work and base-input), so its completed
//     key differs from main's even with the same upstream output digest.
func TestContentKeyedWithBase(t *testing.T) {
	contentFile := func() *tasks.File {
		f := testFile()
		sb := f.Tasks["schema-build"]
		sb.Outputs = []tasks.Output{{
			Name:  "generated",
			Kind:  tasks.OutputPaths,
			Paths: []string{"schemas/dist"},
			KeyBy: tasks.OutputKeyByContent,
		}}
		f.Tasks["schema-build"] = sb
		return f
	}

	mainPlan := planOf(t, FormatSHA1, testFiles(), contentFile(), nil)
	genDigest := tasks.DigestValue("same-generated-bytes")
	mainTestKey, err := tasks.CompleteKey(*mainPlan.Tasks["test"].PreKey, []tasks.AwaitedValue{
		{Task: "schema-build", Output: "generated", By: tasks.AwaitByContent, Value: genDigest},
	})
	require.NoError(t, err)

	// Case 1: PR edits upstream schema-build (which has keyBy: "content").
	prUpstream := contentFile()
	sb := prUpstream.Tasks["schema-build"]
	sb.Run = append(append([]string{}, sb.Run...), "--verbose")
	prUpstream.Tasks["schema-build"] = sb

	planPRUpstream := planOf(t, FormatSHA1, testFiles(), prUpstream, contentFile())
	require.NotEmpty(t, planPRUpstream.Tasks["schema-build"].BaseWorkHash)
	require.NotEqual(t, *mainPlan.Tasks["schema-build"].Key, *planPRUpstream.Tasks["schema-build"].Key)
	require.Empty(t, planPRUpstream.Tasks["test"].BaseWorkHash)
	require.Equal(t, *mainPlan.Tasks["test"].PreKey, *planPRUpstream.Tasks["test"].PreKey)

	prUpstreamTestKey, err := tasks.CompleteKey(*planPRUpstream.Tasks["test"].PreKey, []tasks.AwaitedValue{
		{Task: "schema-build", Output: "generated", By: tasks.AwaitByContent, Value: genDigest},
	})
	require.NoError(t, err)
	require.Equal(t, mainTestKey, prUpstreamTestKey)

	// Case 2: PR edits pending downstream test itself (narrows its inputs by
	// dropping docs/readme.md that base read).
	baseWithDocs := contentFile()
	baseTest := baseWithDocs.Tasks["test"]
	baseTest.Inputs = append(baseTest.Inputs, tasks.Input{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["docs"]}`)})
	baseWithDocs.Tasks["test"] = baseTest

	planPRDownstream := planOf(t, FormatSHA1, testFiles(), contentFile(), baseWithDocs)
	baseTestWorkHash, err := baseWithDocs.WorkHash("test")
	require.NoError(t, err)
	require.Equal(t, baseTestWorkHash, planPRDownstream.Tasks["test"].BaseWorkHash)
	require.NotEqual(t, *mainPlan.Tasks["test"].PreKey, *planPRDownstream.Tasks["test"].PreKey)

	prDownstreamTestKey, err := tasks.CompleteKey(*planPRDownstream.Tasks["test"].PreKey, []tasks.AwaitedValue{
		{Task: "schema-build", Output: "generated", By: tasks.AwaitByContent, Value: genDigest},
	})
	require.NoError(t, err)
	require.NotEqual(t, mainTestKey, prDownstreamTestKey)

	// Editing docs/readme.md (only read by base's definition of test) changes
	// test's PreKey, proving base-input enters PreKey.
	editedDocs := testFiles()
	editedDocs["docs/readme.md"] = MemoryFile{Data: []byte("# changed docs\n")}
	planPRDownstreamDocs := planOf(t, FormatSHA1, editedDocs, contentFile(), baseWithDocs)
	require.NotEqual(t, *planPRDownstream.Tasks["test"].PreKey, *planPRDownstreamDocs.Tasks["test"].PreKey)
}

// TestDomainSeparationBetweenKeyPreKeyAndCompleteKey verifies that static keys,
// pre-keys, and completed keys are domain-separated and never match each other.
func TestDomainSeparationBetweenKeyPreKeyAndCompleteKey(t *testing.T) {
	staticPlan := planOf(t, FormatSHA1, testFiles(), testFile(), nil)

	contentFile := testFile()
	sb := contentFile.Tasks["schema-build"]
	sb.Outputs = []tasks.Output{{
		Name:  "generated",
		Kind:  tasks.OutputPaths,
		Paths: []string{"schemas/dist"},
		KeyBy: tasks.OutputKeyByContent,
	}}
	contentFile.Tasks["schema-build"] = sb
	contentPlan := planOf(t, FormatSHA1, testFiles(), contentFile, nil)

	staticKey := *staticPlan.Tasks["test"].Key
	preKey := *contentPlan.Tasks["test"].PreKey
	completedKey, err := tasks.CompleteKey(preKey, []tasks.AwaitedValue{
		{Task: "schema-build", Output: "generated", By: tasks.AwaitByContent, Value: *staticPlan.Tasks["schema-build"].Key},
	})
	require.NoError(t, err)

	require.NotEqual(t, staticKey, preKey)
	require.NotEqual(t, staticKey, completedKey)
	require.NotEqual(t, preKey, completedKey)

	// Even when completing with By: "key" using the exact static upstream key,
	// CompleteKey's "pre " line keeps it separated from staticKey.
	completedByKey, err := tasks.CompleteKey(preKey, []tasks.AwaitedValue{
		{Task: "schema-build", Output: "generated", By: tasks.AwaitByKey, Value: *staticPlan.Tasks["schema-build"].Key},
	})
	require.NoError(t, err)
	require.NotEqual(t, staticKey, completedByKey)
	require.NotEqual(t, preKey, completedByKey)
	require.NotEqual(t, completedKey, completedByKey)
}

// TestPlanRefusesInvalidHandEditedKeyBy verifies Plan catches invalid keyBy
// configurations that bypass schema validation in hand-edited task files.
func TestPlanRefusesInvalidHandEditedKeyBy(t *testing.T) {
	t.Run("content keyBy on non-hermetic task", func(t *testing.T) {
		file := testFile()
		smoke := file.Tasks["smoke"]
		smoke.Outputs = []tasks.Output{{Name: "report", Kind: tasks.OutputValue, KeyBy: tasks.OutputKeyByContent}}
		file.Tasks["smoke"] = smoke

		_, err := Plan(PlanInput{Registry: testRegistry(t), File: file, Tree: MemoryTree(FormatSHA1, testFiles()), Format: FormatSHA1, Commit: commitA})
		require.ErrorContains(t, err, `task smoke: output report sets keyBy "content" on a task that is not hermetic`)
	})

	t.Run("unknown keyBy value", func(t *testing.T) {
		file := testFile()
		sb := file.Tasks["schema-build"]
		sb.Outputs = []tasks.Output{{Name: "generated", Kind: tasks.OutputPaths, Paths: []string{"schemas/dist"}, KeyBy: "digest"}}
		file.Tasks["schema-build"] = sb

		_, err := Plan(PlanInput{Registry: testRegistry(t), File: file, Tree: MemoryTree(FormatSHA1, testFiles()), Format: FormatSHA1, Commit: commitA})
		require.ErrorContains(t, err, `task schema-build: output generated has keyBy "digest"; keyBy is key or content`)
	})

	t.Run("hermetic task using non-hermetic task still refused", func(t *testing.T) {
		file := testFile()
		smoke := file.Tasks["smoke"]
		smoke.Outputs = []tasks.Output{{Name: "report", Kind: tasks.OutputValue, KeyBy: tasks.OutputKeyByKey}}
		smoke.After = nil
		file.Tasks["smoke"] = smoke
		lint := file.Tasks["lint"]
		lint.Uses = []tasks.Use{{Task: "smoke", Output: "report"}}
		file.Tasks["lint"] = lint

		_, err := Plan(PlanInput{Registry: testRegistry(t), File: file, Tree: MemoryTree(FormatSHA1, testFiles()), Format: FormatSHA1, Commit: commitA})
		require.ErrorContains(t, err, "task lint is hermetic and uses output report of task smoke, which has no key")
	})
}

// TestCommentOnlySchemaMentionDoesNotExpandKeyReach (#921): mentioning another
// service only in a comment does not pull that service into a schema input's
// reach, so editing that other service changes no key of the referencing task.
func TestCommentOnlySchemaMentionDoesNotExpandKeyReach(t *testing.T) {
	files := testFiles()
	// shop-db mentions shop only in a TS comment.
	files["schemas/services/shop-db/src/db.schema.ts"] = MemoryFile{
		Data: []byte("// Note: shop is unrelated and should not be reached.\nexport class Product {}\n"),
	}
	// shop mentions shop-db and @acme/shop-api only in a YAML comment.
	files["schemas/services/shop/src/shop.schema.yaml"] = MemoryFile{
		Data: []byte("# Formerly referenced shop-db and @acme/shop-api\nname: shop\n"),
	}

	file := testFile()
	shopSpec, err := tasks.Canonical(map[string]any{"service": "shop", "root": "schemas"})
	require.NoError(t, err)
	file.Tasks["shop-build"] = tasks.Task{
		Run:      []string{"superschematic", "build", "schemas/services/shop"},
		Inputs:   []tasks.Input{{Kind: tasks.InputSchema, Spec: shopSpec}},
		Hermetic: true,
	}

	before := planOf(t, FormatSHA1, files, file, nil)

	// Editing shop (mentioned only in shop-db's TS comment) changes shop-build's
	// key alone, not schema-build or test.
	editShop := map[string]MemoryFile{}
	for k, v := range files {
		editShop[k] = v
	}
	editShop["schemas/services/shop/src/shop.schema.yaml"] = MemoryFile{
		Data: []byte("# Formerly referenced shop-db and @acme/shop-api\nname: shop\ntypes: {}\n"),
	}
	require.Equal(t, []string{"shop-build"}, changed(t, before, planOf(t, FormatSHA1, editShop, file, nil)))

	// Editing shop-db (mentioned only in shop's YAML comment) changes
	// schema-build and test, not shop-build.
	editDB := map[string]MemoryFile{}
	for k, v := range files {
		editDB[k] = v
	}
	editDB["schemas/services/shop-db/src/db.schema.ts"] = MemoryFile{
		Data: []byte("// Note: shop is unrelated and should not be reached.\nexport class Product { id: string }\n"),
	}
	require.Equal(t, []string{"schema-build", "test"}, changed(t, before, planOf(t, FormatSHA1, editDB, file, nil)))
}

// TestPlanRegularTaskCoveringFamilyAndEmptyFamily verifies a regular task
// using a family by:"covering" (wiring only covering members), a regular task
// following an empty allowEmpty family, and refusal of task/family name collisions.
func TestPlanRegularTaskCoveringFamilyAndEmptyFamily(t *testing.T) {
	files := testFiles()
	files["go.work"] = MemoryFile{Data: []byte("go\nschemas/dist/types/go/shop-api\n")}
	file := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks: map[string]tasks.Task{
			"go-test": {
				Run:      []string{"go", "test", "./..."},
				Inputs:   []tasks.Input{{Kind: "manifest", Spec: json.RawMessage(`{"file":"go.work"}`)}},
				Uses:     []tasks.Use{{Family: "schema-build", Output: "generated", By: tasks.EdgeByCovering}},
				After:    []string{"empty-fam"},
				Hermetic: true,
			},
		},
		Families: map[string]tasks.Family{
			"schema-build": {
				Over:     tasks.FamilyOver{Kind: tasks.InputSchema, Spec: json.RawMessage(`{"root":"schemas"}`)},
				Run:      []string{"superschematic", "build", "{unit.dir}"},
				Outputs:  []tasks.Output{{Name: "generated", Kind: tasks.OutputPaths, Paths: []string{"schemas/dist/types/go/{unit}"}}},
				Hermetic: true,
			},
			"empty-fam": {
				Over: tasks.FamilyOver{
					Kind:       tasks.InputPath,
					Spec:       json.RawMessage(`{"paths":["python/*"],"marker":"pyproject.toml"}`),
					AllowEmpty: true,
				},
				Run:      []string{"pytest", "{unit.dir}"},
				Hermetic: true,
			},
		},
	}

	plan := planOf(t, FormatSHA1, files, file, nil)
	// shop-api imports shop-db, so covering over the schema family wires both
	// shop-api and its transitive schema dependency shop-db (excluding unrelated shop).
	require.Equal(t, []tasks.Use{
		{Task: "schema-build-shop-api", Output: "generated"},
		{Task: "schema-build-shop-db", Output: "generated"},
	}, plan.Tasks["go-test"].Uses)
	require.Empty(t, plan.Tasks["go-test"].After)
	require.NotNil(t, plan.Tasks["go-test"].Key)

	// Task and family sharing a name is refused by Plan.
	colliding := *file
	colliding.Tasks = map[string]tasks.Task{
		"schema-build": {Run: []string{"true"}, Hermetic: true},
	}
	_, err := Plan(PlanInput{Registry: testRegistry(t), File: &colliding, Tree: MemoryTree(FormatSHA1, files), Format: FormatSHA1, Commit: commitA})
	require.ErrorContains(t, err, "task file has both a task and a task family named schema-build")
}

// Two services import the same helper. Its @model alias means different
// files in each service and its imports can change in the next commit.
func TestPlanSharedSchemaImports(t *testing.T) {
	src := func(s string) MemoryFile { return MemoryFile{Data: []byte(s)} }
	files := map[string]MemoryFile{
		"schemas/common.ts":                       src("import '@model/product';"),
		"schemas/services/alpha/schema.config.ts": src("import '../../common';"),
		"schemas/services/beta/schema.config.ts":  src("import '../../common';"),
		"schemas/services/alpha/tsconfig.json":    src(`{"compilerOptions":{"paths":{"@model/*":["../../a/*"]}}}`),
		"schemas/services/beta/tsconfig.json":     src(`{"compilerOptions":{"paths":{"@model/*":["../../b/*"]}}}`),
		"schemas/a/product.ts":                    src("export class A {}"),
		"schemas/b/product.ts":                    src("export class B {}"),
	}
	file := &tasks.File{Version: tasks.FileVersion, Tasks: map[string]tasks.Task{}}
	for _, name := range []string{"alpha", "beta"} {
		spec, err := tasks.Canonical(SchemaSpec{Service: name})
		require.NoError(t, err)
		file.Tasks[name] = tasks.Task{
			Run:      []string{"build", name},
			Hermetic: true,
			Inputs:   []tasks.Input{{Kind: tasks.InputSchema, Spec: spec}},
		}
	}
	plan := func() *tasks.Plan { return planOf(t, FormatSHA1, files, file, nil) }
	before := plan()
	files["schemas/a/product.ts"] = src("export class A { id: number }")
	require.Equal(t, []string{"alpha"}, changed(t, before, plan()))

	files["schemas/common.ts"] = src("export const version = 1;")
	before = plan()
	files["schemas/b/product.ts"] = src("export class B { id: number }")
	require.Empty(t, changed(t, before, plan()))
}
