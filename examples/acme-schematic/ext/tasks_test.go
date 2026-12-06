package ext_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/cli"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/tasks"

	"example.com/acme/schematic/ext"
)

// This file is a reader of the task file (D203): a forge in miniature. It
// has what an out-of-tree forge has, the public tasks package, the acme
// binary's `tasks plan` and acme's own section, and with them it runs the
// example's tasks across commits, reusing each pass it has already seen
// by its key.

// taskFilePath is where shop-tasks installs its file, from the repository
// root.
const taskFilePath = "examples/acme-schematic/ci/tasks.json"

// registryRequest is what a task section's Verify receives.
type registryRequest = registry.TaskSectionRequest

// findings records what a Verify reports.
type findings struct{ errs []string }

func (f *findings) Errorf(_ string, format string, args ...any) {
	f.errs = append(f.errs, fmt.Sprintf(format, args...))
}
func (f *findings) Warnf(string, string, ...any) {}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=acme", "GIT_AUTHOR_EMAIL=acme@example.com",
		"GIT_COMMITTER_NAME=acme", "GIT_COMMITTER_EMAIL=acme@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// exampleRepo is a repository of its own that holds the example where
// this one holds it: the files the example's tasks read, and the task
// file as it is committed here.
func exampleRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	root := t.TempDir()
	example := filepath.Join(root, "examples", "acme-schematic")
	for _, name := range []string{"ci", "cmd", "ext", "schemas", "go.mod", "go.sum"} {
		copyTree(t, filepath.Join("..", name), filepath.Join(example, name))
	}
	gitIn(t, root, "init", "-q", "-b", "main")
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-q", "-m", "the example")
	return root
}

// copyTree copies a file or a directory, leaving out what a build writes.
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "dist" || d.Name() == "node_modules" || d.Name() == "target") {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// planAt runs the acme binary's `tasks plan` and decodes what it prints.
func planAt(t *testing.T, repo, commit string, more ...string) *tasks.Plan {
	t.Helper()
	cmd := cli.New(cli.Config{Name: "acme-schematic"}, ext.Extension{})
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(append([]string{"tasks", "plan", commit, "--repo", repo, "--file", taskFilePath}, more...))
	if err := cmd.Execute(); err != nil {
		t.Fatalf("tasks plan %s: %v\n%s", commit, err, stderr.String())
	}
	plan, err := tasks.DecodePlan(stdout.Bytes())
	if err != nil {
		t.Fatalf("the plan `tasks plan` printed does not decode: %v\n%s", err, stdout.String())
	}
	return plan
}

// forgePass is one cached pass of a hermetic task: the outputs it declared
// and the content digest of each output keyed by content.
type forgePass struct {
	outputs []string
	digests map[string]string
}

// forge is a forge in miniature. It keeps each pass it saw under the
// task's name and key, with the outputs the task declared and any content
// digests, and it reads one section of the plan, acme's, to choose the
// tasks of a tier.
type forge struct {
	t     *testing.T
	store map[string]map[string]forgePass
}

// run runs the plan's tasks of a tier in the plan's order, and returns
// the tasks it ran and the tasks it reused. A task whose key the store
// holds is reused. A task that runs has each output it uses put in place
// first, from what the store holds under the upstream task's key.
func (f *forge) run(file *tasks.File, plan *tasks.Plan, tier string) (ran, reused []string) {
	f.t.Helper()
	return f.runWith(file, plan, tier, "", nil)
}

// runWith runs the plan's tasks of a tier in the plan's order, completing
// pre-keys from upstream content digests and completed keys as tasks
// finish. For each task that runs, produce writes its outputs under
// workDir before content-keyed outputs are digested with tasks.DigestPaths.
func (f *forge) runWith(file *tasks.File, plan *tasks.Plan, tier, workDir string, produce func(task string)) (ran, reused []string) {
	f.t.Helper()
	if f.store == nil {
		f.store = map[string]map[string]forgePass{}
	}
	resolvedKey := map[string]string{}
	resolvedDigest := map[tasks.Use]string{}
	for _, name := range plan.Order {
		planned := plan.Tasks[name]
		var placement ext.TaskPlacement
		if err := json.Unmarshal(planned.Sections[ext.TaskSection], &placement); err != nil {
			f.t.Fatalf("task %s: acme's section: %v", name, err)
		}
		if placement.Tier != tier {
			continue
		}
		var key string
		switch {
		case planned.Key != nil:
			key = *planned.Key
		case planned.PreKey != nil:
			awaited := make([]tasks.AwaitedValue, 0, len(planned.Awaits))
			for _, a := range planned.Awaits {
				var value string
				switch a.By {
				case tasks.AwaitByContent:
					d, ok := resolvedDigest[tasks.Use{Task: a.Task, Output: a.Output}]
					if !ok {
						f.t.Fatalf("task %s awaits content digest of %s.%s, which has none", name, a.Task, a.Output)
					}
					value = d
				case tasks.AwaitByKey:
					upKey, ok := resolvedKey[a.Task]
					if !ok {
						f.t.Fatalf("task %s awaits completed key of %s, which has none", name, a.Task)
					}
					value = upKey
				default:
					f.t.Fatalf("task %s awaits %s.%s by unknown kind %q", name, a.Task, a.Output, a.By)
				}
				awaited = append(awaited, tasks.AwaitedValue{Task: a.Task, Output: a.Output, By: a.By, Value: value})
			}
			completed, err := tasks.CompleteKey(*planned.PreKey, awaited)
			if err != nil {
				f.t.Fatalf("task %s: complete key: %v", name, err)
			}
			key = completed
		}
		if key != "" {
			if saved, seen := f.store[name][key]; seen {
				resolvedKey[name] = key
				for outName, d := range saved.digests {
					resolvedDigest[tasks.Use{Task: name, Output: outName}] = d
				}
				reused = append(reused, name)
				continue
			}
		}
		for _, use := range planned.Uses {
			upKey, ok := resolvedKey[use.Task]
			if !ok {
				f.t.Fatalf("task %s uses %s, which has no key to find its output under", name, use.Task)
			}
			if !contains(f.store[use.Task][upKey].outputs, use.Output) {
				f.t.Fatalf("task %s uses output %s of %s, and the store holds none under key %s", name, use.Output, use.Task, upKey)
			}
		}
		if produce != nil {
			produce(name)
		}
		ran = append(ran, name)
		if key == "" {
			// A task that is not hermetic has no key: its pass is this
			// run's and no other's.
			continue
		}
		var outputs []string
		var digests map[string]string
		taskOutputs := planned.Outputs
		if planned.Family == "" {
			taskOutputs = file.Tasks[name].Outputs
		}
		for _, out := range taskOutputs {
			outputs = append(outputs, out.Name)
			if out.OutputKeyBy() == tasks.OutputKeyByContent {
				if out.Kind != tasks.OutputPaths {
					f.t.Fatalf("task %s output %s: test forge only digests paths outputs, got %s", name, out.Name, out.Kind)
				}
				d, err := tasks.DigestPaths(workDir, out.Paths)
				if err != nil {
					f.t.Fatalf("digest %s.%s: %v", name, out.Name, err)
				}
				if digests == nil {
					digests = map[string]string{}
				}
				digests[out.Name] = d
				resolvedDigest[tasks.Use{Task: name, Output: out.Name}] = d
			}
		}
		if f.store[name] == nil {
			f.store[name] = map[string]forgePass{}
		}
		f.store[name][key] = forgePass{outputs: outputs, digests: digests}
		resolvedKey[name] = key
	}
	sort.Strings(ran)
	sort.Strings(reused)
	return ran, reused
}

func contains(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

func appendTo(t *testing.T, path, text string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, []byte(text)...), 0o644); err != nil {
		t.Fatal(err)
	}
}

// replaceIn replaces the one occurrence of old in the file at path.
func replaceIn(t *testing.T, path, old, replacement string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), old) != 1 {
		t.Fatalf("%s holds %q %d times, want once", path, old, strings.Count(string(data), old))
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), old, replacement, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func commit(t *testing.T, repo, message string) string {
	t.Helper()
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", message)
	return gitIn(t, repo, "rev-parse", "HEAD")
}

func expect(t *testing.T, what string, got, want []string) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: got %v, want %v", what, got, want)
	}
}

// TestAForgeReusesWorkByKeyAcrossCommits runs the example's tasks as a
// forge would. Every hermetic task runs once on the first commit and is
// reused on the next run of it. An edit then runs the tasks that read the
// edited file and the tasks that use what those wrote, and no other.
func TestAForgeReusesWorkByKeyAcrossCommits(t *testing.T) {
	repo := exampleRepo(t)
	example := filepath.Join(repo, "examples", "acme-schematic")
	committed, err := os.ReadFile(filepath.Join(example, "ci", "tasks.json"))
	if err != nil {
		t.Fatal(err)
	}
	file, err := tasks.Decode(committed)
	if err != nil {
		t.Fatalf("the committed task file does not decode: %v", err)
	}
	// What the forge reads of the file is its own section.
	var section struct {
		Tiers []ext.TaskTier `json:"tiers"`
	}
	if err := json.Unmarshal(file.Sections[ext.TaskSection], &section); err != nil || len(section.Tiers) != 2 || section.Tiers[0].Name != "pr" {
		t.Fatalf("acme's section of the file: %+v, %v", section, err)
	}

	f := &forge{t: t}
	first := planAt(t, repo, "HEAD")
	if first.KeyVersion != "3:sha1" {
		t.Fatalf("key version %s", first.KeyVersion)
	}
	hermetic := []string{"api-build", "schema-build", "task-file", "vet"}
	ran, reused := f.run(file, first, "pr")
	expect(t, "the first run ran", ran, hermetic)
	expect(t, "the first run reused", reused, nil)

	// The same commit again: every task's key is one the store holds.
	ran, reused = f.run(file, planAt(t, repo, "HEAD"), "pr")
	expect(t, "the second run ran", ran, nil)
	expect(t, "the second run reused", reused, hermetic)

	// smoke is not hermetic. It has no key, so it runs on every run of
	// its tier.
	for range 2 {
		ran, reused = f.run(file, first, "nightly")
		expect(t, "a nightly run ran", ran, []string{"smoke"})
		expect(t, "a nightly run reused", reused, nil)
	}

	// An edit to the extension. vet and schema-build read it; api-build
	// uses what schema-build writes, so its key covers schema-build's.
	// task-file reads none of it.
	appendTo(t, filepath.Join(example, "ext", "kind.go"), "\n// An edit.\n")
	second := planAt(t, repo, commit(t, repo, "the extension"))
	ran, reused = f.run(file, second, "pr")
	expect(t, "after an edit to the extension, ran", ran, []string{"api-build", "schema-build", "vet"})
	expect(t, "after an edit to the extension, reused", reused, []string{"task-file"})

	// An edit to shop-db's schema. shop-api names shop-db, so the schema
	// input of schema-build holds it, and api-build follows through
	// uses. vet reads no schema: it comes after nothing and uses nothing.
	// shop-tasks names the services its tasks read, so its own set holds
	// them, and task-file runs too.
	appendTo(t, filepath.Join(example, "schemas", "services", "shop-db", "src", "shop.schema.ts"), "\n// An edit.\n")
	third := planAt(t, repo, commit(t, repo, "shop-db"))
	ran, reused = f.run(file, third, "pr")
	expect(t, "after an edit to shop-db, ran", ran, []string{"api-build", "schema-build", "task-file"})
	expect(t, "after an edit to shop-db, reused", reused, []string{"vet"})

	// A file no task reads changes no key.
	if err := os.WriteFile(filepath.Join(repo, "NOTES.md"), []byte("notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fourth := planAt(t, repo, commit(t, repo, "notes"))
	ran, reused = f.run(file, fourth, "pr")
	expect(t, "after an edit no task reads, ran", ran, nil)
	expect(t, "after an edit no task reads, reused", reused, hermetic)

	// An edit to a key of the naming file a build of a Tasks service does
	// not read. A schema input of an API holds the whole file, since the
	// registry bounds no key an API's build reads, so schema-build runs
	// and api-build follows through uses. shop-tasks' input holds the keys
	// a Tasks build reads alone, so task-file is reused (D203).
	naming := filepath.Join(example, "schemas", "superschematic.toml")
	replaceIn(t, naming, `python_sdk_module_suffix = "_sdk"`, `python_sdk_module_suffix = "_client"`)
	fifth := planAt(t, repo, commit(t, repo, "a naming key a Tasks build does not read"))
	ran, reused = f.run(file, fifth, "pr")
	expect(t, "after an edit to a naming key a Tasks build does not read, ran", ran, []string{"api-build", "schema-build"})
	expect(t, "after an edit to a naming key a Tasks build does not read, reused", reused, []string{"task-file", "vet"})

	// An edit to a key every build reads: acme's own table, which acme
	// reads when it registers. task-file runs too.
	replaceIn(t, naming, `region = "eu"`, `region = "us"`)
	sixth := planAt(t, repo, commit(t, repo, "a naming key every build reads"))
	ran, reused = f.run(file, sixth, "pr")
	expect(t, "after an edit to a naming key every build reads, ran", ran, []string{"api-build", "schema-build", "task-file"})
	expect(t, "after an edit to a naming key every build reads, reused", reused, []string{"vet"})

	// A change that edits a task. Planned on its base, vet is keyed on
	// both definitions, so no pass of the task it replaces is reused;
	// api-build comes after vet and uses nothing of it, so it is.
	edited := *file
	edited.Tasks = map[string]tasks.Task{}
	for name, task := range file.Tasks {
		edited.Tasks[name] = task
	}
	vet := edited.Tasks["vet"]
	vet.Run = []string{"go", "vet", "-tags", "acme", "./..."}
	edited.Tasks["vet"] = vet
	data, err := edited.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(example, "ci", "tasks.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	base := gitIn(t, repo, "rev-parse", "HEAD")
	change := commit(t, repo, "vet with a tag")
	proposed := planAt(t, repo, change, "--base", base)
	if proposed.Tasks["vet"].BaseWorkHash != fourth.Tasks["vet"].WorkHash {
		t.Fatalf("vet's base work hash is %q, want the base's %q", proposed.Tasks["vet"].BaseWorkHash, fourth.Tasks["vet"].WorkHash)
	}
	ran, reused = f.run(&edited, proposed, "pr")
	// task-file reads the committed file, which the change edits.
	expect(t, "a change that edits vet, ran", ran, []string{"task-file", "vet"})
	expect(t, "a change that edits vet, reused", reused, []string{"api-build", "schema-build"})

	// Once the change has landed, the commit is planned with no base, and
	// vet's key is the key of its one definition: it runs once more.
	landed := planAt(t, repo, change)
	if *landed.Tasks["vet"].Key == *proposed.Tasks["vet"].Key {
		t.Fatal("vet's key on its base equals its key once landed")
	}
	ran, _ = f.run(&edited, landed, "pr")
	expect(t, "the landed change ran", ran, []string{"vet"})
}

// TestAForgeCutsOffEarlyByContentDigest demonstrates two-phase reuse (#920)
// in the miniature forge: schema-build keys its generated output by content,
// api-build uses schema-build.generated, and api-test uses api-build.binary
// by key. When a schema edit changes schema-build's key without changing its
// generated output bytes, schema-build reruns while api-build and api-test
// are reused; when the generated output bytes change, both downstream tasks
// rerun.
func TestAForgeCutsOffEarlyByContentDigest(t *testing.T) {
	repo := exampleRepo(t)
	example := filepath.Join(repo, "examples", "acme-schematic")
	committed, err := os.ReadFile(filepath.Join(example, "ci", "tasks.json"))
	if err != nil {
		t.Fatal(err)
	}
	file, err := tasks.Decode(committed)
	if err != nil {
		t.Fatalf("the committed task file does not decode: %v", err)
	}

	// Mark schema-build's generated output as content-keyed, give api-build a
	// default key-based output, and add a third task (api-test) that uses
	// api-build's output by key to exercise multi-hop pending key completion.
	schemaBuild := file.Tasks["schema-build"]
	schemaBuild.Outputs = append([]tasks.Output(nil), schemaBuild.Outputs...)
	if len(schemaBuild.Outputs) != 1 || schemaBuild.Outputs[0].Name != "generated" {
		t.Fatalf("unexpected schema-build outputs: %+v", schemaBuild.Outputs)
	}
	schemaBuild.Outputs[0].KeyBy = tasks.OutputKeyByContent
	file.Tasks["schema-build"] = schemaBuild

	apiBuild := file.Tasks["api-build"]
	apiBuild.Outputs = []tasks.Output{{Name: "binary", Kind: tasks.OutputValue}}
	file.Tasks["api-build"] = apiBuild

	file.Tasks["api-test"] = tasks.Task{
		Run:      []string{"go", "test", "./..."},
		Inputs:   []tasks.Input{{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["examples/acme-schematic/go.mod"]}`)}},
		Uses:     []tasks.Use{{Task: "api-build", Output: "binary"}},
		Hermetic: true,
		Sections: map[string]json.RawMessage{
			ext.TaskSection: json.RawMessage(`{"tier":"pr"}`),
		},
	}

	encoded, err := file.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(example, "ci", "tasks.json"), encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	firstCommit := commit(t, repo, "enable content-keyed schema-build output")

	first := planAt(t, repo, firstCommit)
	if first.Version != tasks.PlanVersion || first.KeyVersion != "3:sha1" {
		t.Fatalf("plan version %d, keyVersion %s", first.Version, first.KeyVersion)
	}
	if first.Tasks["schema-build"].Key == nil || first.Tasks["schema-build"].PreKey != nil {
		t.Fatalf("schema-build should have a ready key, got %+v", first.Tasks["schema-build"])
	}
	wantAPIBuildAwaits := []tasks.Await{{Task: "schema-build", Output: "generated", By: tasks.AwaitByContent}}
	if first.Tasks["api-build"].Key != nil || first.Tasks["api-build"].PreKey == nil || !reflect.DeepEqual(first.Tasks["api-build"].Awaits, wantAPIBuildAwaits) {
		t.Fatalf("api-build should be pending on schema-build.generated by content, got %+v", first.Tasks["api-build"])
	}
	wantAPITestAwaits := []tasks.Await{{Task: "api-build", Output: "binary", By: tasks.AwaitByKey}}
	if first.Tasks["api-test"].Key != nil || first.Tasks["api-test"].PreKey == nil || !reflect.DeepEqual(first.Tasks["api-test"].Awaits, wantAPITestAwaits) {
		t.Fatalf("api-test should be pending on api-build.binary by key, got %+v", first.Tasks["api-test"])
	}

	writeGenerated := func(workDir, content string) func(string) {
		return func(taskName string) {
			if taskName != "schema-build" {
				return
			}
			outFile := filepath.Join(workDir, "examples", "acme-schematic", "schemas", "dist", "api.go")
			if err := os.MkdirAll(filepath.Dir(outFile), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(outFile, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	f := &forge{t: t}
	allPR := []string{"api-build", "api-test", "schema-build", "task-file", "vet"}

	// First run: every hermetic PR task runs and caches its pass and digests.
	work1 := t.TempDir()
	ran, reused := f.runWith(file, first, "pr", work1, writeGenerated(work1, "package dist\nconst Version = 1\n"))
	expect(t, "initial content-keyed run ran", ran, allPR)
	expect(t, "initial content-keyed run reused", reused, nil)

	// Same commit again: schema-build hits cache and restores its stored
	// content digest, so api-build and api-test complete the same keys and
	// hit cache too.
	work1b := t.TempDir()
	ran, reused = f.runWith(file, planAt(t, repo, firstCommit), "pr", work1b, writeGenerated(work1b, "package dist\nconst Version = 1\n"))
	expect(t, "repeat commit ran", ran, nil)
	expect(t, "repeat commit reused", reused, allPR)

	// Edit a schema file in shop-db, changing schema-build's key, while
	// schema-build writes identical generated output bytes: early cutoff
	// reuses api-build and its transitive consumer api-test.
	appendTo(t, filepath.Join(example, "schemas", "services", "shop-db", "src", "shop.schema.ts"), "\n// Comment that changes no generated bytes.\n")
	second := planAt(t, repo, commit(t, repo, "comment edit in shop-db"))
	if *second.Tasks["schema-build"].Key == *first.Tasks["schema-build"].Key {
		t.Fatal("schema-build key did not change after editing shop-db")
	}
	if *second.Tasks["api-build"].PreKey != *first.Tasks["api-build"].PreKey {
		t.Fatal("api-build preKey changed unexpectedly on a schema-only edit")
	}
	work2 := t.TempDir()
	ran, reused = f.runWith(file, second, "pr", work2, writeGenerated(work2, "package dist\nconst Version = 1\n"))
	expect(t, "identical generated bytes ran", ran, []string{"schema-build", "task-file"})
	expect(t, "identical generated bytes reused", reused, []string{"api-build", "api-test", "vet"})

	// Edit shop-db again and produce different generated output bytes:
	// schema-build's content digest changes, invalidating api-build and
	// transitively api-test.
	appendTo(t, filepath.Join(example, "schemas", "services", "shop-db", "src", "shop.schema.ts"), "\n// Semantic edit that changes generated bytes.\n")
	third := planAt(t, repo, commit(t, repo, "semantic edit in shop-db"))
	work3 := t.TempDir()
	ran, reused = f.runWith(file, third, "pr", work3, writeGenerated(work3, "package dist\nconst Version = 2\n"))
	expect(t, "changed generated bytes ran", ran, []string{"api-build", "api-test", "schema-build", "task-file"})
	expect(t, "changed generated bytes reused", reused, []string{"vet"})
}

// TestTheExampleTaskFileIsCurrent: the file committed here is what
// shop-tasks gives, so the reader above reads the schema's own tasks.
func TestTheExampleTaskFileIsCurrent(t *testing.T) {
	if testing.Short() {
		t.Skip("loads the example's TypeScript")
	}
	cmd := cli.New(cli.Config{Name: "acme-schematic"}, ext.Extension{})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"tasks", filepath.Join(schemasRoot, "services", "shop-tasks"), "--check"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
}

// TestTheAcmeSectionHoldsEachTaskToATier: what the section's schemas
// cannot say, its Verify does.
func TestTheAcmeSectionHoldsEachTaskToATier(t *testing.T) {
	reg, _ := assemble(t)
	section, ok := reg.TaskSection(ext.TaskSection)
	if !ok || section.Extension != ext.Name {
		t.Fatalf("section %s: %+v, %v", ext.TaskSection, section, ok)
	}
	tiers := json.RawMessage(`{"tiers":[{"name":"pr","budgetSeconds":180}]}`)
	for _, tc := range []struct {
		name string
		req  registryRequest
		want string
	}{
		{"a task with no tier", registryRequest{File: tiers, Names: []string{"vet"}}, "task vet names no tier"},
		{"a tier the file does not declare", registryRequest{File: tiers, Names: []string{"vet"}, Tasks: map[string]json.RawMessage{"vet": json.RawMessage(`{"tier":"weekly"}`)}}, "task vet runs in tier weekly, which @tasks does not declare"},
		{"a timeout over its tier's budget", registryRequest{File: tiers, Names: []string{"vet"}, Tasks: map[string]json.RawMessage{"vet": json.RawMessage(`{"tier":"pr","timeoutSeconds":600}`)}}, "task vet may run 600 seconds, longer than the 180 its tier pr allows"},
		{"tasks and no tiers", registryRequest{Names: []string{"vet"}}, "the tasks name tiers and @tasks declares none"},
	} {
		var f findings
		section.Verify(tc.req, &f)
		if len(f.errs) != 1 || !strings.Contains(f.errs[0], tc.want) {
			t.Errorf("%s: got %v, want one error holding %q", tc.name, f.errs, tc.want)
		}
	}
	var f findings
	section.Verify(registryRequest{File: tiers, Names: []string{"vet"}, Tasks: map[string]json.RawMessage{"vet": json.RawMessage(`{"tier":"pr","timeoutSeconds":60}`)}}, &f)
	if len(f.errs) != 0 {
		t.Errorf("a task in a declared tier within its budget: %v", f.errs)
	}
}

func buildSuperschematicCLI(t *testing.T, repoRoot string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "superschematic")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = filepath.Join(repoRoot, "cmd", "superschematic")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build cmd/superschematic: %v\n%s", err, out)
	}
	return bin
}

func runCLI(t *testing.T, bin, dir string, args ...string) (string, string, error) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func mustRunCLI(t *testing.T, bin, dir string, args ...string) string {
	t.Helper()
	stdout, stderr, err := runCLI(t, bin, dir, args...)
	if err != nil {
		t.Fatalf("%s %s: %v\nstdout:\n%s\nstderr:\n%s", filepath.Base(bin), strings.Join(args, " "), err, stdout, stderr)
	}
	return stdout
}

func writeRepoFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		target := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestTaskFamiliesEndToEnd exercises Task Families (#936) end to end through
// the miniature forge, the real official resolvers extension (go-module,
// js-package, rust-crate, image), the core schema and path resolvers, and the
// CLI commands (check, tasks, tasks units, tasks plan, tasks plan --matrix
// --max-matrix).
func TestTaskFamiliesEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	bin := buildSuperschematicCLI(t, repoRoot)

	tasksPkg := filepath.ToSlash(filepath.Join(repoRoot, "packages", "tasks", "src", "index.ts"))
	configPkg := filepath.ToSlash(filepath.Join(repoRoot, "packages", "schema-config", "src", "index.ts"))
	tsconfigBase := fmt.Sprintf(`{
  "compilerOptions": {
    "target": "ES2022",
    "module": "ESNext",
    "moduleResolution": "Bundler",
    "lib": ["ES2022"],
    "strict": true,
    "strictPropertyInitialization": false,
    "experimentalDecorators": true,
    "emitDecoratorMetadata": false,
    "esModuleInterop": true,
    "skipLibCheck": true,
    "forceConsistentCasingInFileNames": true,
    "noEmit": true,
    "paths": {
      "@superschematic/schema-config": [%q],
      "@superschematic/tasks": [%q]
    }
  }
}
`, configPkg, tasksPkg)

	const (
		acmeFileSchema = `{"type":"object","required":["tiers"],"additionalProperties":false,"properties":{"tiers":{"type":"array","minItems":1,"items":{"type":"object","required":["name","budgetSeconds"],"additionalProperties":false,"properties":{"name":{"type":"string","pattern":"^[a-z][a-z0-9-]*$"},"budgetSeconds":{"type":"integer","minimum":1}}}}}}`
		acmeTaskSchema = `{"type":"object","required":["tier"],"additionalProperties":false,"properties":{"tier":{"type":"string","minLength":1},"timeoutSeconds":{"type":"integer","minimum":1}}}`
		testImage      = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918"
	)

	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	if err := os.MkdirAll(filepath.Join(root, "ci"), 0o755); err != nil {
		t.Fatal(err)
	}

	writeRepoFiles(t, root, map[string]string{
		".gitignore": "schemas/dist/\n",
		"schemas/superschematic.toml": `[tasks.sections.acme]
file = "acme/file.schema.json"
task = "acme/task.schema.json"
`,
		"schemas/acme/file.schema.json": acmeFileSchema,
		"schemas/acme/task.schema.json": acmeTaskSchema,
		"schemas/tsconfig.base.json":    tsconfigBase,

		"schemas/services/shop-db/tsconfig.json": `{"extends":"../../tsconfig.base.json","include":["schema.config.ts","src/**/*.ts"]}`,
		"schemas/services/shop-db/schema.config.ts": `import { defineConfig, SchemaKind } from "@superschematic/schema-config";
export default defineConfig({ name: "shop-db", kind: SchemaKind.Bucket, outputs: {} });
`,
		"schemas/services/shop-billing/tsconfig.json": `{"extends":"../../tsconfig.base.json","include":["schema.config.ts","src/**/*.ts"]}`,
		"schemas/services/shop-billing/schema.config.ts": `import { defineConfig, SchemaKind } from "@superschematic/schema-config";
export default defineConfig({ name: "shop-billing", kind: SchemaKind.Bucket, outputs: {} });
`,

		"schemas/services/repo-tasks/tsconfig.json": `{"extends":"../../tsconfig.base.json","include":["schema.config.ts","src/**/*.ts"]}`,
		"schemas/services/repo-tasks/schema.config.ts": `import { defineConfig, SchemaKind } from "@superschematic/schema-config";
export default defineConfig({
  name: "repo-tasks",
  kind: SchemaKind.Tasks,
  outputs: { tasks: { install: "ci/tasks.json" } }
});
`,
		"schemas/services/repo-tasks/src/tasks.schema.ts": `import { task, taskFamily, tasks } from "@superschematic/tasks";

@tasks({
  image: "` + testImage + `",
  platform: "linux/amd64",
  sections: {
    acme: {
      tiers: [
        { name: "pr", budgetSeconds: 180 },
        { name: "nightly", budgetSeconds: 3600 }
      ]
    }
  }
})
export abstract class Repo {}

@taskFamily({
  over: { kind: "schema", spec: { root: "schemas" }, exclude: ["schemas/services/repo-tasks"] },
  run: ["superschematic", "build", "{unit.dir}"],
  env: { SCHEMA_UNIT: "{unit}", SCHEMA_DIR: "{unit.dir}" },
  outputs: [{ name: "generated", paths: ["schemas/dist/{unit}"], keyBy: "content" }],
  sections: { acme: { tier: "pr" } }
})
export abstract class SchemaBuild {}

@taskFamily({
  over: { kind: "go-module", spec: { dir: "go" }, holds: "**/*_test.go" },
  run: ["go", "vet", "./..."],
  uses: [{ family: SchemaBuild, output: "generated", by: "covering" }],
  sections: { acme: { tier: "pr" } }
})
export abstract class GoLint {}

@taskFamily({
  over: { kind: "go-module", spec: { dir: "go" } },
  run: ["go", "test", "./..."],
  env: { MODULE_DIR: "{unit.dir}" },
  uses: [{ family: SchemaBuild, output: "generated", by: "covering" }],
  after: [{ family: GoLint, by: "unit", optional: true }],
  sections: { acme: { tier: "pr" } },
  unitSections: {
    api: { acme: { timeoutSeconds: 120 } }
  }
})
export abstract class GoTest {}

@taskFamily({
  over: { kind: "js-package", spec: { dir: "web" }, holds: "**/*.ts" },
  run: ["bun", "test", "{unit.dir}"],
  sections: { acme: { tier: "pr" } }
})
export abstract class JsTest {}

@taskFamily({
  over: { kind: "rust-crate", spec: { dir: "crates" } },
  run: ["cargo", "test", "-p", "{unit}"],
  sections: { acme: { tier: "pr" } }
})
export abstract class RustTest {}

@taskFamily({
  over: { kind: "image", spec: { paths: ["docker/*.Dockerfile"], context: "." } },
  run: ["docker", "build", "-f", "{unit.file}", "."],
  outputs: [{ name: "digest", kind: "image" }],
  sections: { acme: { tier: "nightly" } }
})
export abstract class ImageBuild {}

@taskFamily({
  over: { kind: "path", spec: { paths: ["py/*"], marker: "pyproject.toml" } },
  run: ["pytest", "{unit.dir}"],
  outputs: [{ name: "report", kind: "value" }],
  sections: { acme: { tier: "nightly" } }
})
export abstract class PyTest {}

@task({
  run: ["echo", "release"],
  uses: [
    { family: ImageBuild, output: "digest" },
    { family: PyTest, output: "report" }
  ],
  sections: { acme: { tier: "nightly" } }
})
export abstract class ReleaseSummary {}
`,

		"go/api/go.mod": `module example.com/acme/api

go 1.24

require example.com/acme/generated/shop-db v0.0.0

replace example.com/acme/generated/shop-db => ../../schemas/dist/shop-db
`,
		"go/api/main.go":     "package main\nfunc main() {}\n",
		"go/api/api_test.go": "package main\nimport \"testing\"\nfunc TestAPI(t *testing.T) {}\n",
		"go/worker/go.mod":   "module example.com/acme/worker\n\ngo 1.24\n",
		"go/worker/main.go":  "package main\nfunc main() {}\n",

		"web/package.json":              `{"name":"acme-web","private":true,"workspaces":["packages/*"]}`,
		"web/packages/ui/package.json":  `{"name":"@acme/ui","version":"0.1.0"}`,
		"web/packages/ui/index.ts":      "export const ui = 1;\n",
		"web/packages/app/package.json": `{"name":"@acme/app","version":"0.1.0","dependencies":{"@acme/ui":"workspace:*"}}`,
		"web/packages/app/index.ts":     "import { ui } from \"@acme/ui\";\nexport const app = ui;\n",

		"crates/Cargo.toml": "[workspace]\nmembers = [\"core\", \"cli\"]\n",
		"crates/core/Cargo.toml": `[package]
name = "acme_core"
version = "0.1.0"
edition = "2021"
`,
		"crates/core/src/lib.rs": "pub fn version() -> u32 { 1 }\n",
		"crates/cli/Cargo.toml": `[package]
name = "acme_cli"
version = "0.1.0"
edition = "2021"

[dependencies]
acme_core = { path = "../core" }
`,
		"crates/cli/src/main.rs": "fn main() {}\n",

		"docker/api.Dockerfile":    "FROM scratch\nCOPY go/api/main.go /app/\n",
		"docker/worker.Dockerfile": "FROM scratch\nCOPY go/worker/main.go /app/\n",

		"py/billing/pyproject.toml":  "[project]\nname = \"billing\"\n",
		"py/billing/test_billing.py": "def test_ok():\n    assert True\n",
	})

	gitIn(t, root, "init", "-q", "-b", "main")

	// 1. Without sections.github, `superschematic check` succeeds even when using
	//    by:"covering", family keyBy:"content", and family value/image outputs.
	mustRunCLI(t, bin, root, "check", "schemas/services/repo-tasks")

	// 2. As soon as sections.github (with reuse) is added, `superschematic check`
	//    refuses every GitHub-matrix-incompatible family feature.
	t.Run("github check refuses matrix-incompatible family features", func(t *testing.T) {
		ghRoot := t.TempDir()
		writeRepoFiles(t, ghRoot, map[string]string{
			"schemas/tsconfig.base.json":              tsconfigBase,
			"schemas/services/gh-tasks/tsconfig.json": `{"extends":"../../tsconfig.base.json","include":["schema.config.ts","src/**/*.ts"]}`,
			"schemas/services/gh-tasks/schema.config.ts": `import { defineConfig, SchemaKind } from "@superschematic/schema-config";
export default defineConfig({
  name: "gh-tasks",
  kind: SchemaKind.Tasks,
  outputs: { tasks: { install: "ci/tasks.json", ci: { github: {} } } }
});
`,
			"schemas/services/gh-tasks/src/tasks.schema.ts": `import { task, taskFamily, tasks } from "@superschematic/tasks";

@tasks({
  image: "` + testImage + `",
  platform: "linux/amd64",
  sections: {
    github: {
      on: { push: { branches: ["main"] } },
      imageRepository: "ghcr.io/acme/ci",
      reuse: {}
    }
  }
})
export abstract class Repo {}

@task({
  run: ["echo", "seed"],
  outputs: [{ name: "seed", kind: "value", keyBy: "content" }]
})
export abstract class ContentSeed {}

@taskFamily({
  over: { kind: "schema", spec: { root: "schemas" } },
  run: ["superschematic", "build", "{unit.dir}"],
  outputs: [{ name: "generated", paths: ["schemas/dist/{unit}"], keyBy: "content" }]
})
export abstract class SchemaBuild {}

@taskFamily({
  over: { kind: "go-module", spec: { dir: "go" } },
  run: ["go", "test", "./..."],
  uses: [{ family: SchemaBuild, output: "generated", by: "covering" }],
  unitSections: {
    api: { github: { if: "github.event_name == 'push'" } }
  }
})
export abstract class GoTest {}

@taskFamily({
  over: { kind: "path", spec: { paths: ["py/*"], marker: "pyproject.toml" } },
  run: ["pytest", "{unit.dir}"],
  uses: [{ task: ContentSeed, output: "seed" }],
  outputs: [{ name: "artifact", paths: ["dist/{unit}"] }]
})
export abstract class PendingFam {}

@task({
  run: ["echo", "after-pending"],
  uses: [{ family: PendingFam, output: "artifact" }]
})
export abstract class PendingConsumer {}

@taskFamily({
  over: { kind: "image", spec: { paths: ["docker/*.Dockerfile"], context: "." } },
  run: ["docker", "build", "-f", "{unit.file}", "."],
  outputs: [{ name: "digest", kind: "image" }]
})
export abstract class ImageBuild {}

@taskFamily({
  over: { kind: "path", spec: { paths: ["py/*"], marker: "pyproject.toml" } },
  run: ["pytest", "{unit.dir}"],
  outputs: [{ name: "report", kind: "value" }]
})
export abstract class PyTest {}

@task({
  run: ["echo", "release"],
  uses: [
    { family: ImageBuild, output: "digest" },
    { family: PyTest, output: "report" }
  ]
})
export abstract class ReleaseSummary {}
`,
		})
		stdout, stderr, err := runCLI(t, bin, ghRoot, "check", "schemas/services/gh-tasks")
		if err == nil {
			t.Fatalf("expected `superschematic check` to refuse GitHub-incompatible family features, got success:\n%s\n%s", stdout, stderr)
		}
		combined := stdout + "\n" + stderr
		for _, want := range []string{
			`task family schema-build: output generated sets keyBy "content" with sections.github.reuse`,
			`task family go-test: unitSections["api"].github sets "if"`,
			`task family go-test: uses output generated of task family schema-build with by "covering" under sections.github`,
			`task pending-consumer: uses output artifact of pending task family pending-fam by key under sections.github.reuse`,
			`task release-summary: uses image output digest of task family image-build under sections.github`,
			`task release-summary: uses value output report of task family py-test under sections.github`,
		} {
			if !strings.Contains(combined, want) {
				t.Errorf("check output missing %q\ngot:\n%s", want, combined)
			}
		}
	})

	// 3. Render ci/tasks.json via `tasks` and verify `tasks --check`.
	mustRunCLI(t, bin, root, "tasks", "schemas/services/repo-tasks")
	mustRunCLI(t, bin, root, "tasks", "schemas/services/repo-tasks", "--check")
	firstCommit := commit(t, root, "initial task families")

	taskFileBytes, err := os.ReadFile(filepath.Join(root, "ci", "tasks.json"))
	if err != nil {
		t.Fatal(err)
	}
	file, err := tasks.Decode(taskFileBytes)
	if err != nil {
		t.Fatalf("decode ci/tasks.json: %v", err)
	}

	// 4. `tasks units` (text & --json) lists discovered units across all resolvers.
	unitsText := mustRunCLI(t, bin, root, "tasks", "units", "HEAD", "--repo", root, "--file", "ci/tasks.json")
	wantUnitsText := strings.Join([]string{
		"go-lint-api\tapi\tgo/api",
		"go-test-api\tapi\tgo/api",
		"go-test-worker\tworker\tgo/worker",
		"image-build-api\tapi\tdocker/api.Dockerfile",
		"image-build-worker\tworker\tdocker/worker.Dockerfile",
		"js-test-app\tapp\tweb/packages/app",
		"js-test-ui\tui\tweb/packages/ui",
		"py-test-billing\tbilling\tpy/billing",
		"rust-test-acme-cli\tacme-cli\tcrates/cli",
		"rust-test-acme-core\tacme-core\tcrates/core",
		"schema-build-shop-billing\tshop-billing\tschemas/services/shop-billing",
		"schema-build-shop-db\tshop-db\tschemas/services/shop-db",
	}, "\n") + "\n"
	if unitsText != wantUnitsText {
		t.Fatalf("tasks units text:\ngot:\n%s\nwant:\n%s", unitsText, wantUnitsText)
	}

	unitsJSON := mustRunCLI(t, bin, root, "tasks", "units", "HEAD", "--repo", root, "--file", "ci/tasks.json", "go-test", "--json")
	var decodedUnits struct {
		Commit   string `json:"commit"`
		Families map[string][]struct {
			Name string `json:"name"`
			Unit string `json:"unit"`
			Dir  string `json:"dir"`
			File string `json:"file"`
		} `json:"families"`
	}
	if err := json.Unmarshal([]byte(unitsJSON), &decodedUnits); err != nil {
		t.Fatalf("decode tasks units --json: %v\n%s", err, unitsJSON)
	}
	if decodedUnits.Commit != firstCommit || len(decodedUnits.Families) != 1 || len(decodedUnits.Families["go-test"]) != 2 {
		t.Fatalf("unexpected tasks units --json: %+v", decodedUnits)
	}
	if decodedUnits.Families["go-test"][0].Name != "go-test-api" || decodedUnits.Families["go-test"][0].File != "go/api/go.mod" {
		t.Fatalf("unexpected go-test[0]: %+v", decodedUnits.Families["go-test"][0])
	}

	// 5. `tasks plan` expands families, wires by:"covering" to only the matching
	//    schema member, merges unitSections, and enables content-keyed early
	//    cutoff in the miniature forge.
	planFromCLI := func(rev string) *tasks.Plan {
		t.Helper()
		raw := mustRunCLI(t, bin, root, "tasks", "plan", rev, "--repo", root, "--file", "ci/tasks.json")
		p, err := tasks.DecodePlan([]byte(raw))
		if err != nil {
			t.Fatalf("decode plan at %s: %v\n%s", rev, err, raw)
		}
		return p
	}

	firstPlan := planFromCLI("HEAD")

	dbBuild := firstPlan.Tasks["schema-build-shop-db"]
	if dbBuild.Family != "schema-build" || dbBuild.Unit != "shop-db" || dbBuild.UnitDir != "schemas/services/shop-db" {
		t.Fatalf("unexpected schema-build-shop-db metadata: %+v", dbBuild)
	}
	if !reflect.DeepEqual(dbBuild.Run, []string{"superschematic", "build", "schemas/services/shop-db"}) {
		t.Fatalf("schema-build-shop-db run = %v", dbBuild.Run)
	}
	if !reflect.DeepEqual(dbBuild.Env, map[string]string{"SCHEMA_UNIT": "shop-db", "SCHEMA_DIR": "schemas/services/shop-db"}) {
		t.Fatalf("schema-build-shop-db env = %v", dbBuild.Env)
	}
	wantDBOutputs := []tasks.Output{{Name: "generated", Kind: tasks.OutputPaths, Paths: []string{"schemas/dist/shop-db"}, KeyBy: tasks.OutputKeyByContent}}
	if !reflect.DeepEqual(dbBuild.Outputs, wantDBOutputs) {
		t.Fatalf("schema-build-shop-db outputs = %+v, want %+v", dbBuild.Outputs, wantDBOutputs)
	}
	if dbBuild.Key == nil || dbBuild.PreKey != nil {
		t.Fatalf("schema-build-shop-db should have a ready key, got %+v", dbBuild)
	}

	apiTest := firstPlan.Tasks["go-test-api"]
	if apiTest.Family != "go-test" || apiTest.Unit != "api" || apiTest.UnitDir != "go/api" || apiTest.UnitFile != "go/api/go.mod" {
		t.Fatalf("unexpected go-test-api metadata: %+v", apiTest)
	}
	if !reflect.DeepEqual(apiTest.Run, []string{"go", "test", "./..."}) {
		t.Fatalf("go-test-api run = %v", apiTest.Run)
	}
	if !reflect.DeepEqual(apiTest.Env, map[string]string{"MODULE_DIR": "go/api"}) {
		t.Fatalf("go-test-api env = %v", apiTest.Env)
	}
	var apiPlacement ext.TaskPlacement
	if err := json.Unmarshal(apiTest.Sections[ext.TaskSection], &apiPlacement); err != nil {
		t.Fatalf("unmarshal go-test-api acme section: %v", err)
	}
	if apiPlacement != (ext.TaskPlacement{Tier: "pr", TimeoutSeconds: 120}) {
		t.Fatalf("go-test-api merged acme section = %+v, want tier pr + timeoutSeconds 120", apiPlacement)
	}
	if !reflect.DeepEqual(apiTest.Uses, []tasks.Use{{Task: "schema-build-shop-db", Output: "generated"}}) {
		t.Fatalf("go-test-api uses = %+v, want only schema-build-shop-db.generated", apiTest.Uses)
	}
	if !reflect.DeepEqual(apiTest.After, []string{"go-lint-api"}) {
		t.Fatalf("go-test-api after = %v, want [go-lint-api]", apiTest.After)
	}
	wantAwaits := []tasks.Await{{Task: "schema-build-shop-db", Output: "generated", By: tasks.AwaitByContent}}
	if apiTest.Key != nil || apiTest.PreKey == nil || !reflect.DeepEqual(apiTest.Awaits, wantAwaits) {
		t.Fatalf("go-test-api should be pending on schema-build-shop-db.generated by content, got %+v", apiTest)
	}

	workerTest := firstPlan.Tasks["go-test-worker"]
	if len(workerTest.Uses) != 0 || len(workerTest.After) != 0 {
		t.Fatalf("go-test-worker should have no uses or after edges, got uses=%+v after=%v", workerTest.Uses, workerTest.After)
	}
	if workerTest.Key == nil || workerTest.PreKey != nil {
		t.Fatalf("go-test-worker should have a ready key, got %+v", workerTest)
	}
	var workerPlacement ext.TaskPlacement
	if err := json.Unmarshal(workerTest.Sections[ext.TaskSection], &workerPlacement); err != nil {
		t.Fatalf("unmarshal go-test-worker acme section: %v", err)
	}
	if workerPlacement != (ext.TaskPlacement{Tier: "pr"}) {
		t.Fatalf("go-test-worker acme section = %+v, want tier pr with no timeoutSeconds", workerPlacement)
	}

	writeSchemaOutputs := func(workDir, dbContent, billingContent string) func(string) {
		return func(taskName string) {
			var rel, content string
			switch taskName {
			case "schema-build-shop-db":
				rel, content = "schemas/dist/shop-db/types.go", dbContent
			case "schema-build-shop-billing":
				rel, content = "schemas/dist/shop-billing/types.go", billingContent
			default:
				return
			}
			outFile := filepath.Join(workDir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(outFile), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(outFile, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	allPR := []string{
		"go-lint-api",
		"go-test-api",
		"go-test-worker",
		"js-test-app",
		"js-test-ui",
		"rust-test-acme-cli",
		"rust-test-acme-core",
		"schema-build-shop-billing",
		"schema-build-shop-db",
	}
	allNightly := []string{
		"image-build-api",
		"image-build-worker",
		"py-test-billing",
		"release-summary",
	}

	f := &forge{t: t}
	work1 := t.TempDir()
	ran, reused := f.runWith(file, firstPlan, "pr", work1, writeSchemaOutputs(work1, "package db\nconst V = 1\n", "package billing\nconst V = 1\n"))
	expect(t, "initial pr family run ran", ran, allPR)
	expect(t, "initial pr family run reused", reused, nil)

	ran, reused = f.runWith(file, firstPlan, "nightly", work1, nil)
	expect(t, "initial nightly family run ran", ran, allNightly)
	expect(t, "initial nightly family run reused", reused, nil)

	// Repeat same commit: every member hits cache.
	work1b := t.TempDir()
	ran, reused = f.runWith(file, planFromCLI(firstCommit), "pr", work1b, writeSchemaOutputs(work1b, "package db\nconst V = 1\n", "package billing\nconst V = 1\n"))
	expect(t, "repeat pr family run ran", ran, nil)
	expect(t, "repeat pr family run reused", reused, allPR)

	// Edit shop-db with a comment that changes schema-build-shop-db's key while
	// producing identical generated bytes: go-test-api completes the same key
	// via tasks.DigestPaths + tasks.CompleteKey and skips (cache hit).
	appendTo(t, filepath.Join(root, "schemas", "services", "shop-db", "schema.config.ts"), "// comment only\n")
	secondCommit := commit(t, root, "comment edit in shop-db")
	secondPlan := planFromCLI(secondCommit)
	if *secondPlan.Tasks["schema-build-shop-db"].Key == *firstPlan.Tasks["schema-build-shop-db"].Key {
		t.Fatal("schema-build-shop-db key did not change after editing shop-db")
	}
	if *secondPlan.Tasks["schema-build-shop-billing"].Key != *firstPlan.Tasks["schema-build-shop-billing"].Key {
		t.Fatal("schema-build-shop-billing key changed unexpectedly on a shop-db edit")
	}
	if *secondPlan.Tasks["go-test-api"].PreKey != *firstPlan.Tasks["go-test-api"].PreKey {
		t.Fatal("go-test-api preKey changed unexpectedly on a shop-db-only edit")
	}
	work2 := t.TempDir()
	ran, reused = f.runWith(file, secondPlan, "pr", work2, writeSchemaOutputs(work2, "package db\nconst V = 1\n", "package billing\nconst V = 1\n"))
	expect(t, "unchanged generated output ran", ran, []string{"schema-build-shop-db"})
	expect(t, "unchanged generated output reused", reused, []string{
		"go-lint-api",
		"go-test-api",
		"go-test-worker",
		"js-test-app",
		"js-test-ui",
		"rust-test-acme-cli",
		"rust-test-acme-core",
		"schema-build-shop-billing",
	})

	// Edit shop-db again and write different generated bytes: go-lint-api and
	// go-test-api rerun while go-test-worker and schema-build-shop-billing
	// remain cached.
	appendTo(t, filepath.Join(root, "schemas", "services", "shop-db", "schema.config.ts"), "// semantic change\n")
	thirdCommit := commit(t, root, "semantic edit in shop-db")
	thirdPlan := planFromCLI(thirdCommit)
	work3 := t.TempDir()
	ran, reused = f.runWith(file, thirdPlan, "pr", work3, writeSchemaOutputs(work3, "package db\nconst V = 2\n", "package billing\nconst V = 1\n"))
	expect(t, "changed generated output ran", ran, []string{"go-lint-api", "go-test-api", "schema-build-shop-db"})
	expect(t, "changed generated output reused", reused, []string{
		"go-test-worker",
		"js-test-app",
		"js-test-ui",
		"rust-test-acme-cli",
		"rust-test-acme-core",
		"schema-build-shop-billing",
	})

	// 6. `tasks plan --matrix --max-matrix 256` emits `<family>=<compact-json-array>`
	//    and `--max-matrix` refuses when exceeded.
	matrixOut := mustRunCLI(t, bin, root, "tasks", "plan", "HEAD", "--repo", root, "--file", "ci/tasks.json", "--matrix", "--max-matrix", "256")
	matrixLines := strings.Split(strings.TrimSuffix(matrixOut, "\n"), "\n")
	if len(matrixLines) != 7 {
		t.Fatalf("expected 7 matrix lines, got %d:\n%s", len(matrixLines), matrixOut)
	}
	matrixByFamily := map[string]string{}
	for _, line := range matrixLines {
		fam, payload, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("malformed matrix line %q", line)
		}
		matrixByFamily[fam] = payload
	}

	var goMatrix []struct {
		Name     string                     `json:"name"`
		Unit     string                     `json:"unit"`
		Dir      string                     `json:"dir"`
		File     string                     `json:"file"`
		Key      *string                    `json:"key"`
		PreKey   *string                    `json:"preKey"`
		Sections map[string]json.RawMessage `json:"sections"`
	}
	if err := json.Unmarshal([]byte(matrixByFamily["go-test"]), &goMatrix); err != nil {
		t.Fatalf("decode go-test matrix: %v\n%s", err, matrixByFamily["go-test"])
	}
	if len(goMatrix) != 2 {
		t.Fatalf("go-test matrix has %d entries, want 2", len(goMatrix))
	}
	if goMatrix[0].Name != "go-test-api" || goMatrix[0].Unit != "api" || goMatrix[0].Dir != "go/api" ||
		goMatrix[0].Key != nil || goMatrix[0].PreKey == nil || *goMatrix[0].PreKey != *thirdPlan.Tasks["go-test-api"].PreKey {
		t.Fatalf("unexpected go-test matrix[0]: %+v", goMatrix[0])
	}
	var matrixAPIPlacement ext.TaskPlacement
	if err := json.Unmarshal(goMatrix[0].Sections[ext.TaskSection], &matrixAPIPlacement); err != nil {
		t.Fatalf("decode go-test matrix[0] sections: %v", err)
	}
	if matrixAPIPlacement != (ext.TaskPlacement{Tier: "pr", TimeoutSeconds: 120}) {
		t.Fatalf("go-test matrix[0] sections.acme = %+v, want tier pr + timeoutSeconds 120", matrixAPIPlacement)
	}
	if goMatrix[1].Name != "go-test-worker" || goMatrix[1].Unit != "worker" || goMatrix[1].Dir != "go/worker" ||
		goMatrix[1].PreKey != nil || goMatrix[1].Key == nil || *goMatrix[1].Key != *thirdPlan.Tasks["go-test-worker"].Key {
		t.Fatalf("unexpected go-test matrix[1]: %+v", goMatrix[1])
	}

	_, stderr, err := runCLI(t, bin, root, "tasks", "plan", "HEAD", "--repo", root, "--file", "ci/tasks.json", "--matrix", "--max-matrix", "1")
	if err == nil || !strings.Contains(stderr, "expanded to 2 units, over --max-matrix 1") {
		t.Fatalf("expected --max-matrix 1 failure, got err=%v stderr=%q", err, stderr)
	}
}
