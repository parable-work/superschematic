package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/tasks"
)

const tasksTestImage = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918"

// The Tasks fixture, in the data forms: repo-tasks declares three tasks
// over a repository with a Go file and two Bucket services. The naming
// file registers a section, forge, as data, by the JSON Schemas of its
// two parts.
var tasksFixture = map[string]string{
	"go/main.go":     "package main\n",
	"docs/readme.md": "# shop\n",
	"schemas/superschematic.toml": `[tasks.sections.forge]
file = "forge/file.schema.json"
task = "forge/task.schema.json"
`,
	"schemas/forge/file.schema.json":                 `{"type":"object","required":["tiers"],"additionalProperties":false,"properties":{"tiers":{"type":"array","items":{"type":"string"}}}}`,
	"schemas/forge/task.schema.json":                 `{"type":"object","required":["tier"],"additionalProperties":false,"properties":{"tier":{"type":"string"},"timeoutSeconds":{"type":"integer"}}}`,
	"schemas/services/shop-media/schema.config.yaml": "name: shop-media\nkind: Bucket\noutputs: {}\n",
	"schemas/services/shop-extra/schema.config.yaml": "name: shop-extra\nkind: Bucket\noutputs: {}\n",
	"schemas/services/repo-tasks/schema.config.yaml": `name: repo-tasks
kind: Tasks
outputs:
  tasks:
    install: ci/tasks.json
`,
	"schemas/services/repo-tasks/src/tasks.schema.yaml": `name: repo-tasks
kind: Tasks
types:
  Repo:
    name: Repo
    role: EmbeddedStruct
    tasks:
      image: ` + tasksTestImage + `
      platform: linux/amd64
      sections:
        forge:
          tiers: [pr, nightly]
  SchemaBuild:
    name: SchemaBuild
    role: EmbeddedStruct
    task:
      run: [superschematic, build-all, schemas/services]
      inputs:
        - kind: schema
          spec: { service: shop-media }
      outputs:
        - name: generated
          paths: [schemas/dist]
      sections:
        forge: { tier: pr }
  Lint:
    name: Lint
    role: EmbeddedStruct
    task:
      run: [golangci-lint, run]
      inputs:
        - kind: path
          spec: { paths: [go] }
      sections:
        forge: { tier: pr, timeoutSeconds: 120 }
  GoTest:
    name: GoTest
    role: EmbeddedStruct
    task:
      name: test
      run: [go, test, ./...]
      inputs:
        - kind: path
          spec: { paths: [go] }
      uses:
        - task: SchemaBuild
          output: generated
      after: [Lint]
      sections:
        forge: { tier: nightly }
`,
}

// tasksGit runs git in dir with an identity of its own and none of the
// machine's configuration.
func tasksGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s: %s", strings.Join(args, " "), out)
	return strings.TrimSpace(string(out))
}

// prepareTasksRepo writes the Tasks fixture into a git repository of its
// own, with the directory the task file installs into, and returns the
// repository root.
func prepareTasksRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	writeTasksFiles(t, root, tasksFixture)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "ci"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".gitignore"), []byte("dist/\n*.generated.ts\n"), 0o644))
	tasksGit(t, root, "init", "-q", "-b", "main")
	return root
}

func writeTasksFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		target := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
		require.NoError(t, os.WriteFile(target, []byte(content), 0o644))
	}
}

// runTasks runs the core CLI and returns what it wrote and its error.
func runTasks(t *testing.T, args ...string) (string, error) {
	t.Helper()
	buf := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(buf)
	root.SetErr(buf)
	root.SetArgs(args)
	err := root.Execute()
	return buf.String(), err
}

func commitAll(t *testing.T, root, message string) string {
	t.Helper()
	tasksGit(t, root, "add", "-A")
	tasksGit(t, root, "commit", "-q", "-m", message)
	return tasksGit(t, root, "rev-parse", "HEAD")
}

func editFile(t *testing.T, path, old, replacement string) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(data), old)
	require.NoError(t, os.WriteFile(path, []byte(strings.Replace(string(data), old, replacement, 1)), 0o644))
}

// TestTasksWritesAndChecksTheFile: `tasks` installs the file where the
// config says, `--check` holds the committed file to the schema and names
// the first line that differs, and writes nothing.
func TestTasksWritesAndChecksTheFile(t *testing.T) {
	root := prepareTasksRepo(t)
	service := filepath.Join(root, "schemas", "services", "repo-tasks")
	installed := filepath.Join(root, "ci", "tasks.json")

	_, err := runTasks(t, "tasks", service, "--check")
	require.ErrorContains(t, err, "tasks --check: ci/tasks.json is missing")
	require.NoFileExists(t, installed)

	out, err := runTasks(t, "tasks", service)
	require.NoError(t, err, out)
	require.Contains(t, out, "repo-tasks: "+installed+" written")
	data, err := os.ReadFile(installed)
	require.NoError(t, err)
	file, err := tasks.Decode(data)
	require.NoError(t, err)
	require.Equal(t, []string{"lint", "schema-build", "test"}, file.Names())
	require.Equal(t, []tasks.Use{{Task: "schema-build", Output: "generated"}}, file.Tasks["test"].Uses)
	require.Equal(t, []string{"lint"}, file.Tasks["test"].After)
	require.JSONEq(t, `{"tier":"pr","timeoutSeconds":120}`, string(file.Tasks["lint"].Sections["forge"]))
	require.JSONEq(t, `{"tiers":["pr","nightly"]}`, string(file.Sections["forge"]))

	out, err = runTasks(t, "tasks", service)
	require.NoError(t, err, out)
	require.Contains(t, out, "is current")
	out, err = runTasks(t, "tasks", service, "--check")
	require.NoError(t, err, out)
	require.Contains(t, out, "repo-tasks: ci/tasks.json is current")

	// The schema moves and the committed file does not.
	editFile(t, filepath.Join(service, "src", "tasks.schema.yaml"), "run: [golangci-lint, run]", "run: [golangci-lint, run, --fix]")
	_, err = runTasks(t, "tasks", service, "--check")
	require.ErrorContains(t, err, "tasks --check: ci/tasks.json is not what repo-tasks gives")
	require.ErrorContains(t, err, `line 27: committed "\"run\"", schema "\"run\","`)
	after, err := os.ReadFile(installed)
	require.NoError(t, err)
	require.Equal(t, string(data), string(after), "--check writes nothing")

	// A service of another kind has no task file.
	_, err = runTasks(t, "tasks", filepath.Join(root, "schemas", "services", "shop-media"))
	require.ErrorContains(t, err, "shop-media is of kind Bucket; a Tasks service declares tasks")
}

// TestTheTaskFileIsTheSameFromTwoCheckouts: the render reads the schema
// and nothing of the machine, so two checkouts at two paths write the
// same bytes.
func TestTheTaskFileIsTheSameFromTwoCheckouts(t *testing.T) {
	var files [][]byte
	for range 2 {
		root := prepareTasksRepo(t)
		out, err := runTasks(t, "tasks", filepath.Join(root, "schemas", "services", "repo-tasks"))
		require.NoError(t, err, out)
		data, err := os.ReadFile(filepath.Join(root, "ci", "tasks.json"))
		require.NoError(t, err)
		require.NotContains(t, string(data), root)
		files = append(files, data)
	}
	require.Equal(t, string(files[0]), string(files[1]))
}

// TestBuildAllInstallsTheTaskFileOnEveryBuild: the install is a build-all
// hook's, so a build that restores the service from the cache, or finds
// it up to date, installs the file as a build that generated it does.
func TestBuildAllInstallsTheTaskFileOnEveryBuild(t *testing.T) {
	root := prepareTasksRepo(t)
	services := filepath.Join(root, "schemas", "services")
	installed := filepath.Join(root, "ci", "tasks.json")
	cache := t.TempDir()

	out, err := runTasks(t, "build-all", services, "--cache", "--cache-root", cache)
	require.NoError(t, err, out)
	first, err := os.ReadFile(installed)
	require.NoError(t, err, out)
	generated, err := os.ReadFile(filepath.Join(root, "schemas", "dist", "tasks", "repo-tasks", tasks.FileName))
	require.NoError(t, err)
	require.Equal(t, string(generated), string(first))

	// Up to date: nothing is generated, and the file is installed.
	require.NoError(t, os.Remove(installed))
	out, err = runTasks(t, "build-all", services, "--cache", "--cache-root", cache)
	require.NoError(t, err, out)
	again, err := os.ReadFile(installed)
	require.NoError(t, err, out)
	require.Equal(t, string(first), string(again))

	// Restored from the cache: the output root is gone, and no generator
	// runs.
	require.NoError(t, os.Remove(installed))
	require.NoError(t, os.RemoveAll(filepath.Join(root, "schemas", "dist")))
	out, err = runTasks(t, "build-all", services, "--cache", "--cache-root", cache)
	require.NoError(t, err, out)
	require.Contains(t, out, "restored from cache")
	again, err = os.ReadFile(installed)
	require.NoError(t, err, out)
	require.Equal(t, string(first), string(again))

	// A path whose directory does not exist fails the build, and names
	// it.
	editFile(t, filepath.Join(services, "repo-tasks", "schema.config.yaml"), "install: ci/tasks.json", "install: ops/tasks.json")
	out, err = runTasks(t, "build-all", services, "--cache", "--cache-root", cache)
	require.Error(t, err, out)
	require.Contains(t, err.Error()+out, "does not exist; create it, or correct outputs.tasks.install")
}

// TestTasksPlanKeysACommit: `tasks plan` reads a commit and prints each
// task's key. An edit changes the key of each task that reads the file
// and of each that uses one of those, and leaves the others'. A dirty
// checkout changes nothing.
func TestTasksPlanKeysACommit(t *testing.T) {
	root := prepareTasksRepo(t)
	service := filepath.Join(root, "schemas", "services", "repo-tasks")
	out, err := runTasks(t, "tasks", service)
	require.NoError(t, err, out)
	first := commitAll(t, root, "tasks")

	plan := func(args ...string) *tasks.Plan {
		t.Helper()
		out, err := runTasks(t, append([]string{"tasks", "plan", "--repo", root, "--file", "ci/tasks.json"}, args...)...)
		require.NoError(t, err, out)
		p, err := tasks.DecodePlan([]byte(out))
		require.NoError(t, err, out)
		return p
	}
	before := plan("HEAD")
	require.Equal(t, first, before.Commit)
	require.Equal(t, "3:sha1", before.KeyVersion)
	require.Equal(t, []string{"lint", "schema-build", "test"}, before.Order)
	for name, task := range before.Tasks {
		require.NotNil(t, task.Key, name)
	}
	// The schema input holds shop-media's directory and the root's shared
	// files, and not shop-extra, which shop-media does not name. The
	// naming file is in it by what it says, and is no file of it.
	require.Equal(t, 3, before.Tasks["schema-build"].Inputs[0].Files)

	// --keys prints the keys alone: a line for each task that has one.
	keys, err := runTasks(t, "tasks", "plan", "HEAD", "--repo", root, "--file", "ci/tasks.json", "--keys")
	require.NoError(t, err, keys)
	require.Equal(t, "lint="+*before.Tasks["lint"].Key+"\nschema-build="+*before.Tasks["schema-build"].Key+"\ntest="+*before.Tasks["test"].Key+"\n", keys)

	// With no pending tasks, --pre-keys prints nothing (and not the plan).
	preKeys, err := runTasks(t, "tasks", "plan", "HEAD", "--repo", root, "--file", "ci/tasks.json", "--pre-keys")
	require.NoError(t, err, preKeys)
	require.Empty(t, preKeys)

	// An edit that is not committed is not the commit's.
	require.NoError(t, os.WriteFile(filepath.Join(root, "go", "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644))
	require.Equal(t, before.Tasks, plan(first).Tasks)

	second := commitAll(t, root, "go")
	after := plan(second)
	require.NotEqual(t, *before.Tasks["lint"].Key, *after.Tasks["lint"].Key)
	require.NotEqual(t, *before.Tasks["test"].Key, *after.Tasks["test"].Key)
	require.Equal(t, *before.Tasks["schema-build"].Key, *after.Tasks["schema-build"].Key)

	// A service the schema input does not reach changes no key.
	require.NoError(t, os.WriteFile(filepath.Join(root, "schemas", "services", "shop-extra", "notes.md"), []byte("notes\n"), 0o644))
	third := commitAll(t, root, "extra")
	require.Equal(t, after.Tasks, plan(third).Tasks)

	// With a base that holds the same file, the keys are the commit's own.
	based := plan(third, "--base", first)
	require.Equal(t, first, based.Base)
	require.Equal(t, after.Tasks, based.Tasks)

	// A change that edits a task is keyed on both definitions.
	editFile(t, filepath.Join(service, "src", "tasks.schema.yaml"), "run: [golangci-lint, run]", "run: [golangci-lint, run, --fast]")
	out, err = runTasks(t, "tasks", service)
	require.NoError(t, err, out)
	fourth := commitAll(t, root, "lint")
	landed, proposed := plan(fourth), plan(fourth, "--base", third)
	require.Equal(t, after.Tasks["lint"].WorkHash, proposed.Tasks["lint"].BaseWorkHash)
	require.NotEqual(t, *landed.Tasks["lint"].Key, *proposed.Tasks["lint"].Key)
	require.Equal(t, *landed.Tasks["test"].Key, *proposed.Tasks["test"].Key, "test comes after lint and uses nothing of it")

	_, err = runTasks(t, "tasks", "plan", "HEAD", "--repo", root)
	require.ErrorContains(t, err, "--file names the task file's path")
	_, err = runTasks(t, "tasks", "plan", "HEAD", "--repo", root, "--file", "ci/none.json")
	require.ErrorContains(t, err, "holds no file ci/none.json")
	_, err = runTasks(t, "tasks", "plan", "no-such-ref", "--repo", root, "--file", "ci/tasks.json")
	require.ErrorContains(t, err, "no-such-ref names no commit of the repository")
}

// TestTasksInputsHoldsASchemaInputToWhatTheBuildRead: after a build,
// `tasks inputs` compares each schema input's static set with what the
// build recorded, and names a service the set lacks.
func TestTasksInputsHoldsASchemaInputToWhatTheBuildRead(t *testing.T) {
	root := prepareTasksRepo(t)
	services := filepath.Join(root, "schemas", "services")
	service := filepath.Join(services, "repo-tasks")
	out, err := runTasks(t, "build-all", services, "--cache", "--cache-root", t.TempDir())
	require.NoError(t, err, out)
	commitAll(t, root, "tasks")

	out, err = runTasks(t, "tasks", "inputs", service)
	require.NoError(t, err, out)
	require.Contains(t, out, "repo-tasks: 1 schema input(s) hold what the last build read")

	// The build of shop-media read shop-extra and a file outside the
	// schemas root, as a schema file that references a service and a
	// document that imports a file make it record.
	refs := filepath.Join(root, "schemas", "dist", ".schema-references", "shop-media.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(refs), 0o755))
	require.NoError(t, os.WriteFile(refs, []byte(`{"references":["shop-extra"]}`), 0o644))
	imports := filepath.Join(root, "schemas", "dist", ".authoring-imports", "shop-media.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(imports), 0o755))
	require.NoError(t, os.WriteFile(imports, []byte(`["docs/readme.md","schemas/forge/task.schema.json"]`), 0o644))
	_, err = runTasks(t, "tasks", "inputs", service)
	require.ErrorContains(t, err, "task schema-build: schema input shop-media: service shop-extra is outside the set (a schema file of shop-media references it)")
	require.ErrorContains(t, err, "task schema-build: schema input shop-media: file docs/readme.md is outside the set (a document of shop-media imports it)")
	require.NotContains(t, err.Error(), "forge/task.schema.json", "a shared file of the schemas root is in every set")
}

// TestATaskSectionRegisteredAsData: the naming file names the JSON
// Schemas of a section's parts, and the core holds each part to them
// with no extension linked.
func TestATaskSectionRegisteredAsData(t *testing.T) {
	root := prepareTasksRepo(t)
	service := filepath.Join(root, "schemas", "services", "repo-tasks")
	schema := filepath.Join(service, "src", "tasks.schema.yaml")

	editFile(t, schema, "forge: { tier: nightly }", "forge: { tier: 3 }")
	out, err := runTasks(t, "check", service)
	require.Error(t, err, out)
	require.Contains(t, out, `task test (class GoTest): section "forge":`)

	editFile(t, schema, "forge: { tier: 3 }", "jenkins: { node: big }")
	out, err = runTasks(t, "check", service)
	require.Error(t, err, out)
	require.Contains(t, out, `section "jenkins" is not registered (registered: [forge github])`)

	// A schema file the naming file names and the root lacks.
	require.NoError(t, os.Remove(filepath.Join(root, "schemas", "forge", "task.schema.json")))
	out, err = runTasks(t, "check", service)
	require.Error(t, err, out)
	require.Contains(t, err.Error()+out, "[tasks.sections.forge] task:")
}

// TestTasksFormatsToTypeScript: the data form of a Tasks schema is
// written back as its decorators, a task named by an edge as its class
// and a one-path input as the path.
func TestTasksFormatsToTypeScript(t *testing.T) {
	root := prepareTasksRepo(t)
	out, err := runTasks(t, "format", "--to=ts", "--stdout", filepath.Join(root, "schemas", "services", "repo-tasks", "src", "tasks.schema.yaml"))
	require.NoError(t, err, out)
	for _, want := range []string{
		`import { task, tasks } from "@superschematic/tasks";`,
		`@tasks({ image: "` + tasksTestImage + `", platform: "linux/amd64", sections: { forge: { tiers: ["pr", "nightly"] } } })`,
		`@task({ run: ["golangci-lint", "run"], inputs: ["go"], sections: { forge: { tier: "pr", timeoutSeconds: 120 } } })`,
		`@task({ run: ["superschematic", "build-all", "schemas/services"], inputs: [{ kind: "schema", spec: { service: "shop-media" } }], outputs: [{ name: "generated", paths: ["schemas/dist"] }], sections: { forge: { tier: "pr" } } })`,
		`@task({ name: "test", run: ["go", "test", "./..."], inputs: ["go"], uses: [{ task: SchemaBuild, output: "generated" }], after: [Lint], sections: { forge: { tier: "nightly" } } })`,
	} {
		require.Contains(t, out, want)
	}
	// A class a task names is declared above it.
	require.Less(t, strings.Index(out, "class SchemaBuild"), strings.Index(out, "class GoTest"))
	require.Less(t, strings.Index(out, "class Lint"), strings.Index(out, "class GoTest"))
}

func TestJSONSchemaPrintsTheTaskFileAndThePlan(t *testing.T) {
	for flag, want := range map[string][]byte{"--task-file": tasks.FileSchema(), "--task-plan": tasks.PlanSchema()} {
		out, err := runTasks(t, "json-schema", flag)
		require.NoError(t, err)
		require.Equal(t, string(want), out)
		require.True(t, json.Valid([]byte(out)))
	}
	_, err := runTasks(t, "json-schema", "--task-file", "--task-plan")
	require.Error(t, err)
}

// TestTasksContentKeyedPlanAndPreKeys verifies end-to-end CLI behavior for
// content-keyed outputs (#920): v2 tasks.json rendering, multi-hop pending
// preKeys and awaits, --keys / --pre-keys / --keys --pre-keys output, and
// preserving keyBy: "content" when formatting to TypeScript.
func TestTasksContentKeyedPlanAndPreKeys(t *testing.T) {
	root := prepareTasksRepo(t)
	service := filepath.Join(root, "schemas", "services", "repo-tasks")
	schemaPath := filepath.Join(service, "src", "tasks.schema.yaml")

	contentSchema := `name: repo-tasks
kind: Tasks
types:
  Repo:
    name: Repo
    role: EmbeddedStruct
    tasks:
      image: ` + tasksTestImage + `
      platform: linux/amd64
      sections:
        forge:
          tiers: [pr, nightly]
  SchemaBuild:
    name: SchemaBuild
    role: EmbeddedStruct
    task:
      run: [superschematic, build-all, schemas/services]
      inputs:
        - kind: schema
          spec: { service: shop-media }
      outputs:
        - name: generated
          paths: [schemas/dist]
          keyBy: content
      sections:
        forge: { tier: pr }
  Lint:
    name: Lint
    role: EmbeddedStruct
    task:
      run: [golangci-lint, run]
      inputs:
        - kind: path
          spec: { paths: [go] }
      sections:
        forge: { tier: pr }
  GoBuild:
    name: GoBuild
    role: EmbeddedStruct
    task:
      run: [go, build, ./...]
      inputs:
        - kind: path
          spec: { paths: [go] }
      uses:
        - task: SchemaBuild
          output: generated
      outputs:
        - name: bin
          paths: [out/bin]
          keyBy: key
      sections:
        forge: { tier: pr }
  GoTest:
    name: GoTest
    role: EmbeddedStruct
    task:
      name: test
      run: [go, test, ./...]
      inputs:
        - kind: path
          spec: { paths: [go] }
      uses:
        - task: GoBuild
          output: bin
      after: [Lint]
      sections:
        forge: { tier: nightly }
  Smoke:
    name: Smoke
    role: EmbeddedStruct
    task:
      run: ["true"]
      after: [GoTest]
      hermetic: false
      sections:
        forge: { tier: nightly }
`
	require.NoError(t, os.WriteFile(schemaPath, []byte(contentSchema), 0o644))

	// `tasks` writes v2 tasks.json with keyBy: "content" emitted and default keyBy omitted.
	out, err := runTasks(t, "tasks", service)
	require.NoError(t, err, out)
	taskFileBytes, err := os.ReadFile(filepath.Join(root, "ci", "tasks.json"))
	require.NoError(t, err)
	taskFile, err := tasks.Decode(taskFileBytes)
	require.NoError(t, err)
	require.Equal(t, 2, taskFile.Version)
	require.Equal(t, tasks.OutputKeyByContent, taskFile.Tasks["schema-build"].Outputs[0].KeyBy)
	require.Equal(t, "", taskFile.Tasks["go-build"].Outputs[0].KeyBy, "default keyBy is omitted in canonical tasks.json")

	commitAll(t, root, "content-keyed tasks")

	// `tasks plan` outputs ready keys, pending preKeys + awaits, and non-hermetic key: null.
	planOut, err := runTasks(t, "tasks", "plan", "HEAD", "--repo", root, "--file", "ci/tasks.json")
	require.NoError(t, err, planOut)
	plan, err := tasks.DecodePlan([]byte(planOut))
	require.NoError(t, err, planOut)
	require.Equal(t, 2, plan.Version)
	require.Equal(t, "3:sha1", plan.KeyVersion)
	require.Equal(t, []string{"lint", "schema-build", "go-build", "test", "smoke"}, plan.Order)

	require.NotNil(t, plan.Tasks["lint"].Key)
	require.Nil(t, plan.Tasks["lint"].PreKey)
	require.NotNil(t, plan.Tasks["schema-build"].Key)
	require.Nil(t, plan.Tasks["schema-build"].PreKey)

	require.Nil(t, plan.Tasks["go-build"].Key)
	require.NotNil(t, plan.Tasks["go-build"].PreKey)
	require.Equal(t, []tasks.Await{{Task: "schema-build", Output: "generated", By: tasks.AwaitByContent}}, plan.Tasks["go-build"].Awaits)

	require.Nil(t, plan.Tasks["test"].Key)
	require.NotNil(t, plan.Tasks["test"].PreKey)
	require.Equal(t, []tasks.Await{{Task: "go-build", Output: "bin", By: tasks.AwaitByKey}}, plan.Tasks["test"].Awaits)

	require.Nil(t, plan.Tasks["smoke"].Key)
	require.Nil(t, plan.Tasks["smoke"].PreKey)
	require.Empty(t, plan.Tasks["smoke"].Awaits)

	var rawPlan struct {
		Tasks map[string]map[string]any `json:"tasks"`
	}
	require.NoError(t, json.Unmarshal([]byte(planOut), &rawPlan))
	_, goBuildHasKey := rawPlan.Tasks["go-build"]["key"]
	require.False(t, goBuildHasKey)
	_, testHasKey := rawPlan.Tasks["test"]["key"]
	require.False(t, testHasKey)
	smokeKey, smokeHasKey := rawPlan.Tasks["smoke"]["key"]
	require.True(t, smokeHasKey)
	require.Nil(t, smokeKey)

	// `--keys` prints ONLY ready tasks (never pending or non-hermetic).
	keysOut, err := runTasks(t, "tasks", "plan", "HEAD", "--repo", root, "--file", "ci/tasks.json", "--keys")
	require.NoError(t, err, keysOut)
	wantKeys := "lint=" + *plan.Tasks["lint"].Key + "\n" +
		"schema-build=" + *plan.Tasks["schema-build"].Key + "\n"
	require.Equal(t, wantKeys, keysOut)
	require.NotContains(t, keysOut, "pending")
	require.NotContains(t, keysOut, "go-build")
	require.NotContains(t, keysOut, "test")
	require.NotContains(t, keysOut, "smoke")

	// `--pre-keys` prints ONLY pending tasks as pre_<task>=<preKey>, sorted by name.
	preKeysOut, err := runTasks(t, "tasks", "plan", "HEAD", "--repo", root, "--file", "ci/tasks.json", "--pre-keys")
	require.NoError(t, err, preKeysOut)
	wantPreKeys := "pre_go-build=" + *plan.Tasks["go-build"].PreKey + "\n" +
		"pre_test=" + *plan.Tasks["test"].PreKey + "\n"
	require.Equal(t, wantPreKeys, preKeysOut)

	// `--keys --pre-keys` prints ready lines followed by pending lines in one invocation.
	bothOut, err := runTasks(t, "tasks", "plan", "HEAD", "--repo", root, "--file", "ci/tasks.json", "--keys", "--pre-keys")
	require.NoError(t, err, bothOut)
	require.Equal(t, wantKeys+wantPreKeys, bothOut)

	// `format --to=ts` preserves keyBy: "content".
	tsOut, err := runTasks(t, "format", "--to=ts", "--stdout", schemaPath)
	require.NoError(t, err, tsOut)
	require.Contains(t, tsOut, `{ name: "generated", paths: ["schemas/dist"], keyBy: "content" }`)
}

// TestTasksFamiliesUnitsMatrixAndInputs verifies end-to-end CLI behavior for
// task families (#936): rendering families, `tasks units` (text, --json, and
// filtered by family), `tasks plan --matrix`, `--max-matrix`, `--keys --pre-keys --matrix`,
// `--profile` unit timings, and `tasks inputs` checking a schema family's members.
func TestTasksFamiliesUnitsMatrixAndInputs(t *testing.T) {
	root := prepareTasksRepo(t)
	services := filepath.Join(root, "schemas", "services")
	service := filepath.Join(services, "repo-tasks")
	schemaPath := filepath.Join(service, "src", "tasks.schema.yaml")

	writeTasksFiles(t, root, map[string]string{
		"python/billing/pyproject.toml": "[project]\nname = \"billing\"\n",
		"python/billing/test_app.py":    "def test_ok(): assert True\n",
		"python/orders/pyproject.toml":  "[project]\nname = \"orders\"\n",
		"python/orders/test_orders.py":  "def test_ok(): assert True\n",
	})

	familySchema := `name: repo-tasks
kind: Tasks
types:
  Repo:
    name: Repo
    role: EmbeddedStruct
    tasks:
      image: ` + tasksTestImage + `
      platform: linux/amd64
      sections:
        forge:
          tiers: [pr, nightly]
  Lint:
    name: Lint
    role: EmbeddedStruct
    task:
      run: [golangci-lint, run]
      inputs:
        - kind: path
          spec: { paths: [go] }
      sections:
        forge: { tier: pr }
  SchemaBuild:
    name: SchemaBuild
    role: EmbeddedStruct
    taskFamily:
      over:
        kind: schema
        spec: { root: schemas }
        exclude: [schemas/services/repo-tasks]
      run: [superschematic, build, "{unit.dir}"]
      outputs:
        - name: generated
          paths: ["schemas/dist/{unit}"]
          keyBy: content
      sections:
        forge: { tier: pr }
      unitSections:
        shop-media:
          forge: { timeoutSeconds: 600 }
  PyTest:
    name: PyTest
    role: EmbeddedStruct
    taskFamily:
      over:
        kind: path
        spec:
          paths: ["python/*"]
          marker: pyproject.toml
      run: [pytest, "{unit.dir}"]
      uses:
        - family: SchemaBuild
          output: generated
      sections:
        forge: { tier: pr }
  EmptyFam:
    name: EmptyFam
    role: EmbeddedStruct
    taskFamily:
      over:
        kind: path
        spec:
          paths: ["ruby/*"]
          marker: Gemfile
        allowEmpty: true
      run: [rspec, "{unit.dir}"]
      sections:
        forge: { tier: nightly }
`
	require.NoError(t, os.WriteFile(schemaPath, []byte(familySchema), 0o644))

	// Build-all installs ci/tasks.json with families and prepares dist/ for `tasks inputs`.
	out, err := runTasks(t, "build-all", services, "--cache", "--cache-root", t.TempDir())
	require.NoError(t, err, out)
	commit := commitAll(t, root, "task families")

	// `tasks units` lists all expanded family members in text mode.
	unitsText, err := runTasks(t, "tasks", "units", "HEAD", "--repo", root, "--file", "ci/tasks.json")
	require.NoError(t, err, unitsText)
	wantUnitsText := strings.Join([]string{
		"py-test-billing\tbilling\tpython/billing",
		"py-test-orders\torders\tpython/orders",
		"schema-build-shop-extra\tshop-extra\tschemas/services/shop-extra",
		"schema-build-shop-media\tshop-media\tschemas/services/shop-media",
	}, "\n") + "\n"
	require.Equal(t, wantUnitsText, unitsText)

	// `tasks units` filtered to one family + --json.
	unitsJSON, err := runTasks(t, "tasks", "units", "HEAD", "--repo", root, "--file", "ci/tasks.json", "schema-build", "--json")
	require.NoError(t, err, unitsJSON)
	var decodedUnits struct {
		Commit   string `json:"commit"`
		Families map[string][]struct {
			Name string `json:"name"`
			Unit string `json:"unit"`
			Dir  string `json:"dir"`
			File string `json:"file"`
		} `json:"families"`
	}
	require.NoError(t, json.Unmarshal([]byte(unitsJSON), &decodedUnits))
	require.Equal(t, commit, decodedUnits.Commit)
	require.Len(t, decodedUnits.Families, 1)
	require.Len(t, decodedUnits.Families["schema-build"], 2)
	require.Equal(t, "schema-build-shop-extra", decodedUnits.Families["schema-build"][0].Name)
	require.Equal(t, "schemas/services/shop-extra/schema.config.yaml", decodedUnits.Families["schema-build"][0].File)
	require.Equal(t, "schema-build-shop-media", decodedUnits.Families["schema-build"][1].Name)

	// Unknown family filter fails clearly.
	_, err = runTasks(t, "tasks", "units", "HEAD", "--repo", root, "--file", "ci/tasks.json", "no-such-family")
	require.ErrorContains(t, err, `holds no task family "no-such-family"`)

	// Full plan decodes against PlanSchema and populates member fields.
	planOut, err := runTasks(t, "tasks", "plan", "HEAD", "--repo", root, "--file", "ci/tasks.json")
	require.NoError(t, err, planOut)
	plan, err := tasks.DecodePlan([]byte(planOut))
	require.NoError(t, err, planOut)
	require.Equal(t, "schema-build", plan.Tasks["schema-build-shop-media"].Family)
	require.Equal(t, "shop-media", plan.Tasks["schema-build-shop-media"].Unit)
	require.Equal(t, "schemas/services/shop-media", plan.Tasks["schema-build-shop-media"].UnitDir)
	require.JSONEq(t, `{"tier":"pr","timeoutSeconds":600}`, string(plan.Tasks["schema-build-shop-media"].Sections["forge"]))
	require.NotNil(t, plan.Tasks["schema-build-shop-media"].Key)
	require.Nil(t, plan.Tasks["py-test-billing"].Key)
	require.NotNil(t, plan.Tasks["py-test-billing"].PreKey)

	// `--matrix` prints one compact JSON array per family (including empty-fam=[]).
	matrixOut, err := runTasks(t, "tasks", "plan", "HEAD", "--repo", root, "--file", "ci/tasks.json", "--matrix")
	require.NoError(t, err, matrixOut)
	lines := strings.Split(strings.TrimSuffix(matrixOut, "\n"), "\n")
	require.Len(t, lines, 3)
	require.Equal(t, "empty-fam=[]", lines[0])
	require.True(t, strings.HasPrefix(lines[1], "py-test=["), lines[1])
	require.True(t, strings.HasPrefix(lines[2], "schema-build=["), lines[2])

	var pyMatrix []map[string]any
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(lines[1], "py-test=")), &pyMatrix))
	require.Len(t, pyMatrix, 2)
	require.Equal(t, "py-test-billing", pyMatrix[0]["name"])
	require.Equal(t, "billing", pyMatrix[0]["unit"])
	require.Equal(t, "python/billing", pyMatrix[0]["dir"])
	require.Equal(t, "python/billing/pyproject.toml", pyMatrix[0]["file"])
	require.Equal(t, *plan.Tasks["py-test-billing"].PreKey, pyMatrix[0]["preKey"])
	_, hasKey := pyMatrix[0]["key"]
	require.False(t, hasKey)

	var schemaMatrix []map[string]any
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(lines[2], "schema-build=")), &schemaMatrix))
	require.Len(t, schemaMatrix, 2)
	require.Equal(t, "schema-build-shop-media", schemaMatrix[1]["name"])
	require.Equal(t, *plan.Tasks["schema-build-shop-media"].Key, schemaMatrix[1]["key"])
	_, hasPreKey := schemaMatrix[1]["preKey"]
	require.False(t, hasPreKey)
	mediaSecs := schemaMatrix[1]["sections"].(map[string]any)["forge"].(map[string]any)
	require.Equal(t, float64(600), mediaSecs["timeoutSeconds"])

	// `--max-matrix` passes at limit (2) and fails under limit (1).
	_, err = runTasks(t, "tasks", "plan", "HEAD", "--repo", root, "--file", "ci/tasks.json", "--matrix", "--max-matrix", "2")
	require.NoError(t, err)
	_, err = runTasks(t, "tasks", "plan", "HEAD", "--repo", root, "--file", "ci/tasks.json", "--matrix", "--max-matrix", "1")
	require.ErrorContains(t, err, "family py-test expanded to 2 units, over --max-matrix 1")

	// `--keys --pre-keys --matrix` composes all three in one invocation.
	combinedOut, err := runTasks(t, "tasks", "plan", "HEAD", "--repo", root, "--file", "ci/tasks.json", "--keys", "--pre-keys", "--matrix")
	require.NoError(t, err, combinedOut)
	wantCombined := "lint=" + *plan.Tasks["lint"].Key + "\n" +
		"schema-build-shop-extra=" + *plan.Tasks["schema-build-shop-extra"].Key + "\n" +
		"schema-build-shop-media=" + *plan.Tasks["schema-build-shop-media"].Key + "\n" +
		"pre_py-test-billing=" + *plan.Tasks["py-test-billing"].PreKey + "\n" +
		"pre_py-test-orders=" + *plan.Tasks["py-test-orders"].PreKey + "\n" +
		matrixOut
	require.Equal(t, wantCombined, combinedOut)

	// `--profile` prints family unit discovery timings.
	profileOut, err := runTasks(t, "tasks", "plan", "HEAD", "--repo", root, "--file", "ci/tasks.json", "--keys", "--profile")
	require.NoError(t, err, profileOut)
	require.Contains(t, profileOut, "discover family units")
	require.Contains(t, profileOut, "schema")
	require.Contains(t, profileOut, "path")

	// `tasks inputs` checks expanded members of the `schema` family.
	inputsOut, err := runTasks(t, "tasks", "inputs", service)
	require.NoError(t, err, inputsOut)
	require.Contains(t, inputsOut, "repo-tasks: 2 schema input(s) hold what the last build read")

	// A build read outside a family member's static set is caught by `tasks inputs`.
	refs := filepath.Join(root, "schemas", "dist", ".schema-references", "shop-media.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(refs), 0o755))
	require.NoError(t, os.WriteFile(refs, []byte(`{"references":["shop-extra"]}`), 0o644))
	_, err = runTasks(t, "tasks", "inputs", service)
	require.ErrorContains(t, err, "task schema-build-shop-media: schema input shop-media: service shop-extra is outside the set")
}
