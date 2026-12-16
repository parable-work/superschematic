package cigen_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/parable-work/superschematic/internal/generator/cigen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/goldentest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/tasks"
)

// tasksGolden is the workflow the task file below renders.
const tasksGolden = "testdata/golden/tasks/repo-tasks.yml"

const taskImage = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918"

// repoTasks is a task file with each thing the renderer carries: both
// edges, a paths output with a pattern, a value and an image output, a
// service container, an environment, a task with its own image and
// platform, one that is not hermetic and one with its own placement.
func repoTasks() *tasks.File {
	section := func(v any) map[string]json.RawMessage {
		data, err := json.Marshal(v)
		if err != nil {
			panic(err)
		}
		return map[string]json.RawMessage{cigen.GitHubRenderer: data}
	}
	return &tasks.File{
		Version:  tasks.FileVersion,
		Image:    taskImage,
		Platform: "linux/amd64",
		Sections: section(map[string]any{
			"on": map[string]any{
				"pull_request": map[string]any{"branches": []string{"main"}},
				"push":         map[string]any{"branches": []string{"main"}},
				"schedule":     []map[string]any{{"cron": "0 5 * * *"}},
			},
			"imageRepository": "ghcr.io/acme/ci",
			"permissions":     map[string]string{"contents": "read", "packages": "read"},
		}),
		Tasks: map[string]tasks.Task{
			"lint": {Run: []string{"golangci-lint", "run"}, Hermetic: true},
			"schema-build": {
				Run:      []string{"superschematic", "build-all", "schemas/services"},
				Hermetic: true,
				Outputs: []tasks.Output{
					{Name: "generated", Kind: tasks.OutputPaths, Paths: []string{"schemas/dist", "go/**/*_gen.go", "docs/it's here/[a-c]*.md"}},
					{Name: "schema-version", Kind: tasks.OutputValue},
				},
			},
			"go-test": {
				Run:      []string{"go", "test", "-run", "Test(A|B)", "./..."},
				Hermetic: true,
				Uses:     []tasks.Use{{Task: "schema-build", Output: "generated"}, {Task: "schema-build", Output: "schema-version"}},
				After:    []string{"lint"},
				Services: []tasks.Service{{Name: "postgres", Image: "docker.io/library/postgres@" + taskImage}},
				Env:      map[string]string{"PGHOST": "postgres", "GOFLAGS": "-mod=readonly -count=1"},
				Sections: section(map[string]any{"timeoutMinutes": 20}),
			},
			"image": {
				Run:      []string{"sh", "-c", `docker build -q . > "$TASK_OUTPUTS/api"`},
				Hermetic: true,
				Uses:     []tasks.Use{{Task: "schema-build", Output: "generated"}},
				Outputs:  []tasks.Output{{Name: "api", Kind: tasks.OutputImage}},
				Image:    "sha256:" + strings.Repeat("b", 64),
				Platform: "linux/arm64",
			},
			"deploy": {
				Run:      []string{"scripts/deploy.sh"},
				Hermetic: false,
				Uses:     []tasks.Use{{Task: "image", Output: "api"}},
				After:    []string{"go-test"},
				Sections: section(map[string]any{"if": "github.event_name == 'push'", "runsOn": "deploy-runner"}),
			},
		},
	}
}

func renderTasks(t *testing.T, file *tasks.File) ([]byte, error) {
	t.Helper()
	files, err := cigen.GitHub().RenderTasks(registry.CITasksRequest{Service: "repo-tasks", File: file})
	if err != nil {
		return nil, err
	}
	if len(files) != 1 || files[0].Path != "repo-tasks.yml" {
		t.Fatalf("the renderer writes %v, want repo-tasks.yml alone", files)
	}
	return files[0].Data, nil
}

// TestGitHubRendersATasksService holds the workflow of a task file to its
// golden, which -update rewrites, and to its structure: a job per task,
// both edges as needs, a paths output as an artifact between the two
// jobs, a value as a job output, and the section's triggers.
func TestGitHubRendersATasksService(t *testing.T) {
	got, err := renderTasks(t, repoTasks())
	if err != nil {
		t.Fatal(err)
	}
	if goldentest.Updating() {
		if err := os.MkdirAll(filepath.Dir(tasksGolden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tasksGolden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if want := readFile(t, tasksGolden); !bytes.Equal(got, want) {
		t.Errorf("the workflow differs from %s; run with -update and review the diff", tasksGolden)
	}
	// One file gives one workflow.
	if again, err := renderTasks(t, repoTasks()); err != nil || !bytes.Equal(got, again) {
		t.Errorf("two renders of one file differ: %v", err)
	}

	var workflow struct {
		Name        string            `yaml:"name"`
		On          map[string]any    `yaml:"on"`
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			Needs     []string          `yaml:"needs"`
			If        string            `yaml:"if"`
			RunsOn    string            `yaml:"runs-on"`
			Timeout   int               `yaml:"timeout-minutes"`
			Container string            `yaml:"container"`
			Outputs   map[string]string `yaml:"outputs"`
			Services  map[string]struct {
				Image string `yaml:"image"`
			} `yaml:"services"`
			Steps []struct {
				Name string            `yaml:"name"`
				Uses string            `yaml:"uses"`
				Run  string            `yaml:"run"`
				With map[string]string `yaml:"with"`
				Env  map[string]string `yaml:"env"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(got, &workflow); err != nil {
		t.Fatalf("the workflow is no YAML: %v", err)
	}
	if workflow.Name != "repo-tasks" || len(workflow.Jobs) != 5 || len(workflow.On) != 3 {
		t.Errorf("name %q, %d jobs, on %v", workflow.Name, len(workflow.Jobs), workflow.On)
	}
	if workflow.Permissions["packages"] != "read" {
		t.Errorf("permissions = %v", workflow.Permissions)
	}
	test := workflow.Jobs["go-test"]
	if strings.Join(test.Needs, ",") != "lint,schema-build" {
		t.Errorf("go-test needs %v; it uses schema-build and follows lint", test.Needs)
	}
	if test.Container != "ghcr.io/acme/ci@"+taskImage || test.Timeout != 20 || test.RunsOn != "ubuntu-latest" {
		t.Errorf("go-test runs in %q on %q for %d minutes", test.Container, test.RunsOn, test.Timeout)
	}
	if test.Services["postgres"].Image != "docker.io/library/postgres@"+taskImage {
		t.Errorf("go-test's services = %v", test.Services)
	}
	var names []string
	for _, s := range test.Steps {
		names = append(names, s.Name)
		switch s.Name {
		case "Download generated of schema-build":
			if s.With["name"] != "schema-build.generated" || !strings.HasPrefix(s.Uses, "actions/download-artifact@") {
				t.Errorf("the download step = %+v", s)
			}
		case "Put what the task uses in place":
			if !strings.Contains(s.Run, `tar -xf "$TASK_ARTIFACTS/schema-build.generated/generated.tar"`) ||
				!strings.Contains(s.Run, `> "$TASK_USES/schema-build/schema-version"`) ||
				s.Env["USE_1"] != "${{ needs.schema-build.outputs.schema-version }}" {
				t.Errorf("the place step = %+v", s)
			}
		case "Run":
			// The command is the argument list, quoted for the shell.
			if s.Run != "go test -run 'Test(A|B)' ./..." || s.Env["GOFLAGS"] != "-mod=readonly -count=1" || s.Env["PGHOST"] != "postgres" {
				t.Errorf("the run step = %+v", s)
			}
		}
	}
	if want := "Check out,Name the task's directories,Download generated of schema-build,Put what the task uses in place,Run"; strings.Join(names, ",") != want {
		t.Errorf("go-test's steps = %v, want %s", names, want)
	}
	build := workflow.Jobs["schema-build"]
	if build.Outputs["schema-version"] != "${{ steps.outputs.outputs.schema-version }}" {
		t.Errorf("schema-build's outputs = %v", build.Outputs)
	}
	for _, s := range build.Steps {
		switch s.Name {
		case "Pack generated":
			// A pattern is the shell's to expand; all else is quoted.
			if !strings.Contains(s.Run, `-- schemas/dist go/**/*_gen.go 'docs/it'\''s here/'[a-c]*.md`) {
				t.Errorf("the pack step runs %q", s.Run)
			}
		case "Upload generated":
			if s.With["name"] != "schema-build.generated" || s.With["if-no-files-found"] != "error" {
				t.Errorf("the upload step = %+v", s)
			}
		}
	}
	// A task's own image, platform and placement.
	if image := workflow.Jobs["image"]; image.RunsOn != "ubuntu-24.04-arm" || image.Container != "ghcr.io/acme/ci@sha256:"+strings.Repeat("b", 64) {
		t.Errorf("image runs in %q on %q", image.Container, image.RunsOn)
	}
	if deploy := workflow.Jobs["deploy"]; deploy.RunsOn != "deploy-runner" || deploy.If != "github.event_name == 'push'" || strings.Join(deploy.Needs, ",") != "go-test,image" {
		t.Errorf("deploy = %+v", deploy)
	}
	// A task with no edge and no output is a checkout and its command.
	if lint := workflow.Jobs["lint"]; len(lint.Steps) != 2 || lint.Needs != nil {
		t.Errorf("lint = %+v", lint)
	}
	lint(t, tasksGolden)
}

// TestGitHubRefusesATaskFileItCannotRun: each thing the workflow cannot
// carry is refused, by the task and the section field that settles it.
func TestGitHubRefusesATaskFileItCannotRun(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*tasks.File)
		want   string
	}{
		"no section": {
			func(f *tasks.File) { f.Sections = nil },
			"the workflow's triggers are the github section's, and @tasks holds none; give @tasks sections.github.on",
		},
		"no repository": {
			func(f *tasks.File) { f.Sections["github"] = json.RawMessage(`{"on": {"push": {}}}`) },
			"runs from image sha256:",
		},
		"an unknown field": {
			func(f *tasks.File) { f.Sections["github"] = json.RawMessage(`{"on": {"push": {}}, "runner": "x"}`) },
			`sections.github: json: unknown field "runner"`,
		},
		"an expression in a command": {
			func(f *tasks.File) {
				task := f.Tasks["lint"]
				task.Run = []string{"echo", "${{ secrets.TOKEN }}"}
				f.Tasks["lint"] = task
			},
			"task lint: its command holds \"${{ secrets.TOKEN }}\", and GitHub would read the ${{ }} as an expression",
		},
		"an expression in a variable": {
			func(f *tasks.File) {
				task := f.Tasks["lint"]
				task.Env = map[string]string{"TOKEN": "${{ secrets.TOKEN }}"}
				f.Tasks["lint"] = task
			},
			"task lint: its env TOKEN holds",
		},
		"a variable the workflow sets": {
			func(f *tasks.File) {
				task := f.Tasks["lint"]
				task.Env = map[string]string{"TASK_OUTPUTS": "/tmp"}
				f.Tasks["lint"] = task
			},
			"task lint: its env sets TASK_OUTPUTS, which the workflow sets for every task",
		},
		"a platform with no runner": {
			func(f *tasks.File) {
				task := f.Tasks["lint"]
				task.Platform = "darwin/arm64"
				f.Tasks["lint"] = task
			},
			"task lint: runs on platform darwin/arm64, which no GitHub-hosted runner the renderer knows is; name its runner in sections.github.runsOn",
		},
		"a service GitHub cannot name": {
			func(f *tasks.File) {
				task := f.Tasks["go-test"]
				task.Services = []tasks.Service{{Name: "the db", Image: "postgres@" + taskImage}}
				f.Tasks["go-test"] = task
			},
			`task go-test: service container "the db" has a name GitHub does not take as a service's id`,
		},
	} {
		file := repoTasks()
		c.change(file)
		_, err := renderTasks(t, file)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want an error with %q", name, err, c.want)
		}
	}
}

// reuseGolden is the workflow of the same task file with the section's
// `reuse`.
const reuseGolden = "testdata/golden/tasks/repo-tasks-reuse.yml"

// reuseTasks is repoTasks with the section asking for reuse.
func reuseTasks(t *testing.T, reuse string) *tasks.File {
	t.Helper()
	file := repoTasks()
	var section map[string]json.RawMessage
	if err := json.Unmarshal(file.Sections[cigen.GitHubRenderer], &section); err != nil {
		t.Fatal(err)
	}
	section["reuse"] = json.RawMessage(reuse)
	data, err := json.Marshal(section)
	if err != nil {
		t.Fatal(err)
	}
	file.Sections[cigen.GitHubRenderer] = data
	return file
}

func renderReuse(t *testing.T, file *tasks.File, taskFile string) ([]byte, error) {
	t.Helper()
	files, err := cigen.GitHub().RenderTasks(registry.CITasksRequest{Service: "repo-tasks", File: file, TaskFile: taskFile})
	if err != nil {
		return nil, err
	}
	if len(files) != 1 || files[0].Path != "repo-tasks.yml" {
		t.Fatalf("the renderer writes %v, want repo-tasks.yml alone", files)
	}
	return files[0].Data, nil
}

// reuseWorkflow is what the tests below read of a workflow.
type reuseWorkflow struct {
	Jobs map[string]struct {
		Needs     []string          `yaml:"needs"`
		Container string            `yaml:"container"`
		RunsOn    string            `yaml:"runs-on"`
		Outputs   map[string]string `yaml:"outputs"`
		Steps     []struct {
			Name  string            `yaml:"name"`
			ID    string            `yaml:"id"`
			If    string            `yaml:"if"`
			Uses  string            `yaml:"uses"`
			Shell string            `yaml:"shell"`
			Run   string            `yaml:"run"`
			With  map[string]string `yaml:"with"`
			Env   map[string]string `yaml:"env"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

// TestGitHubReusesAPassByItsInputKey: with the section's `reuse` a job
// plans the commit, and each task that has a key looks for a pass under
// it, runs its steps only when it found none, keeps the pass it made, and
// hands on its outputs either way. A task with no key is as it was.
func TestGitHubReusesAPassByItsInputKey(t *testing.T) {
	got, err := renderReuse(t, reuseTasks(t, `{}`), "ci/tasks.json")
	if err != nil {
		t.Fatal(err)
	}
	if goldentest.Updating() {
		if err := os.WriteFile(reuseGolden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if want := readFile(t, reuseGolden); !bytes.Equal(got, want) {
		t.Errorf("the workflow differs from %s; run with -update and review the diff", reuseGolden)
	}
	var workflow reuseWorkflow
	if err := yaml.Unmarshal(got, &workflow); err != nil {
		t.Fatalf("the workflow is no YAML: %v", err)
	}
	if len(workflow.Jobs) != 6 {
		t.Fatalf("%d jobs, want a job per task and the plan", len(workflow.Jobs))
	}

	// The plan job runs the plan command in the file's image and gives a
	// key per hermetic task.
	plan := workflow.Jobs["plan"]
	if plan.Container != "ghcr.io/acme/ci@"+taskImage || plan.RunsOn != "ubuntu-latest" || plan.Needs != nil {
		t.Errorf("plan runs in %q on %q after %v", plan.Container, plan.RunsOn, plan.Needs)
	}
	if len(plan.Outputs) != 4 || plan.Outputs["go-test"] != "${{ steps.keys.outputs.go-test }}" || plan.Outputs["deploy"] != "" {
		t.Errorf("plan's outputs = %v; deploy is not hermetic and has no key", plan.Outputs)
	}
	if len(plan.Steps) != 2 || plan.Steps[0].With["fetch-depth"] != "2" || plan.Steps[1].ID != "keys" {
		t.Fatalf("plan's steps = %+v", plan.Steps)
	}
	for _, want := range []string{
		`superschematic tasks plan HEAD --file ci/tasks.json --base 'HEAD^1' --keys >> "$GITHUB_OUTPUT"`,
		`superschematic tasks plan HEAD --file ci/tasks.json --keys >> "$GITHUB_OUTPUT"`,
		`git cat-file -e 'HEAD^1:ci/tasks.json'`,
	} {
		if !strings.Contains(plan.Steps[1].Run, want) {
			t.Errorf("the plan step lacks %q:\n%s", want, plan.Steps[1].Run)
		}
	}

	// A task with a key: the pass is looked up and kept under one key,
	// and what a pass stands in for runs only when none was found.
	const missed = "steps.pass.outputs.cache-hit != 'true'"
	test := workflow.Jobs["go-test"]
	if strings.Join(test.Needs, ",") != "lint,plan,schema-build" {
		t.Errorf("go-test needs %v", test.Needs)
	}
	var names []string
	keys := map[string]string{}
	for _, s := range test.Steps {
		names = append(names, s.Name)
		switch s.Name {
		case "Name the task's directories":
			if s.Env["TASK_KEY"] != "${{ needs.plan.outputs.go-test }}" || !strings.HasPrefix(s.Run, `test -n "$TASK_KEY"`) || s.If != "" {
				t.Errorf("the directories step = %+v", s)
			}
		case "Look for a pass under the task's key":
			keys["restore"] = s.With["key"]
			if s.ID != "pass" || !strings.HasPrefix(s.Uses, "actions/cache/restore@") || s.With["path"] != "${{ env.TASK_PASS }}" || s.If != "" {
				t.Errorf("the restore step = %+v", s)
			}
		case "Keep the pass under the task's key":
			keys["save"] = s.With["key"]
			if !strings.HasPrefix(s.Uses, "actions/cache/save@") || s.With["path"] != "${{ env.TASK_PASS }}" || s.If != missed {
				t.Errorf("the save step = %+v", s)
			}
		default:
			if s.If != missed {
				t.Errorf("step %q runs when a pass was found: if = %q", s.Name, s.If)
			}
		}
	}
	if want := "Name the task's directories,Look for a pass under the task's key,Check out,Download generated of schema-build,Put what the task uses in place,Run,Record the pass,Keep the pass under the task's key"; strings.Join(names, ",") != want {
		t.Errorf("go-test's steps = %v, want %s", names, want)
	}
	if keys["restore"] != "tasks-v2-repo-tasks-go-test-${{ env.TASK_KEY }}" || keys["save"] != keys["restore"] {
		t.Errorf("the pass is looked up under %q and kept under %q", keys["restore"], keys["save"])
	}

	// A task's outputs go on from the pass, found or made: the upload and
	// the job's outputs run either way and read under $TASK_PASS.
	build := workflow.Jobs["schema-build"]
	seen := map[string]bool{}
	for _, s := range build.Steps {
		seen[s.Name] = true
		switch s.Name {
		case "Pack generated":
			if s.If != missed || !strings.Contains(s.Run, `tar -cf "$TASK_PASS/generated.tar" -- `) {
				t.Errorf("the pack step = %+v", s)
			}
		case "Record the pass":
			if s.If != missed || strings.TrimSpace(s.Run) != "test -f \"$TASK_OUTPUTS/schema-version\"\nprintf '%s\\n' \"$TASK_KEY\" > \"$TASK_PASS/key\"" {
				t.Errorf("the record step = %+v", s)
			}
		case "Upload generated":
			if s.If != "" || s.With["path"] != "${{ env.TASK_PASS }}/generated.tar" {
				t.Errorf("the upload step = %+v", s)
			}
		case "Read the task's outputs":
			if s.If != "" || s.ID != "outputs" || !strings.Contains(s.Run, `cat "$TASK_OUTPUTS/schema-version"`) {
				t.Errorf("the outputs step = %+v", s)
			}
		case "Name the task's directories":
			if !strings.Contains(s.Run, `echo "TASK_OUTPUTS=$RUNNER_TEMP/task/pass/outputs"`) || !strings.Contains(s.Run, `echo "TASK_PASS=$RUNNER_TEMP/task/pass"`) {
				t.Errorf("the directories step runs %q", s.Run)
			}
		}
	}
	for _, name := range []string{"Pack generated", "Record the pass", "Keep the pass under the task's key", "Upload generated", "Read the task's outputs"} {
		if !seen[name] {
			t.Errorf("schema-build has no step %q", name)
		}
	}

	// A task that is not hermetic has no key: its job is the job of a
	// workflow that reuses nothing.
	plain, err := renderTasks(t, repoTasks())
	if err != nil {
		t.Fatal(err)
	}
	var without reuseWorkflow
	if err := yaml.Unmarshal(plain, &without); err != nil {
		t.Fatal(err)
	}
	if deploy := workflow.Jobs["deploy"]; strings.Join(deploy.Needs, ",") != "go-test,image" || len(deploy.Steps) != len(without.Jobs["deploy"].Steps) {
		t.Errorf("deploy = %+v", deploy)
	}
	for _, s := range workflow.Jobs["deploy"].Steps {
		if s.If != "" || strings.Contains(s.Uses, "actions/cache") {
			t.Errorf("deploy's step %q is a keyed task's: %+v", s.Name, s)
		}
	}

	// Every script the workflow adds is one its shell reads.
	for id, job := range workflow.Jobs {
		for _, s := range job.Steps {
			if s.Run == "" || s.Name == "Run" {
				continue
			}
			shell := "sh"
			if s.Shell != "" {
				shell = s.Shell
			}
			cmd := exec.Command(shell, "-n")
			cmd.Stdin = strings.NewReader(s.Run)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("job %s, step %q: %s does not read its script: %v\n%s", id, s.Name, shell, err, out)
			}
		}
	}
	lint(t, reuseGolden)

	// The section names the plan command, and a task may be named plan.
	file := reuseTasks(t, `{"command": ["acme-schematic", "--naming", "ci/naming file.toml"]}`)
	file.Tasks["plan"] = tasks.Task{Run: []string{"terraform", "plan"}, Hermetic: true}
	got, err = renderReuse(t, file, "ci/tasks.json")
	if err != nil {
		t.Fatal(err)
	}
	workflow = reuseWorkflow{}
	if err := yaml.Unmarshal(got, &workflow); err != nil {
		t.Fatal(err)
	}
	planner, ok := workflow.Jobs["plan-2"]
	if !ok || len(planner.Steps) != 2 || !strings.Contains(planner.Steps[1].Run, `acme-schematic --naming 'ci/naming file.toml' tasks plan HEAD --file ci/tasks.json --keys`) {
		t.Fatalf("the plan job of a file with a task named plan = %+v", planner)
	}
	if task := workflow.Jobs["plan"]; strings.Join(task.Needs, ",") != "plan-2" || task.Steps[0].Env["TASK_KEY"] != "${{ needs.plan-2.outputs.plan }}" {
		t.Errorf("the task named plan = %+v", task)
	}
}

// TestThePlanStepPlansAgainstTheBase runs the plan job's script as a
// runner would, with a command that prints what it was given: on a pull
// request the plan is given the merge commit's first parent as its base,
// when that commit holds the task file, and on any other event none.
func TestThePlanStepPlansAgainstTheBase(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	got, err := renderReuse(t, reuseTasks(t, `{"command": ["fake-plan"]}`), "ci/tasks.json")
	if err != nil {
		t.Fatal(err)
	}
	var workflow reuseWorkflow
	if err := yaml.Unmarshal(got, &workflow); err != nil {
		t.Fatal(err)
	}
	script := workflow.Jobs["plan"].Steps[1].Run

	dir := t.TempDir()
	repo, bin, home := filepath.Join(dir, "repo"), filepath.Join(dir, "bin"), filepath.Join(dir, "home")
	for _, d := range []string{filepath.Join(repo, "ci"), bin, home} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "fake-plan"), []byte("#!/bin/sh\necho \"lint=$*\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "HOME="+home, "GITHUB_WORKSPACE="+repo, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = repo, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	commit := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", "-A")
		git("commit", "-q", "-m", name)
	}
	run := func(event string) string {
		t.Helper()
		output := filepath.Join(dir, "output")
		_ = os.Remove(output)
		cmd := exec.Command("sh", "-e", "-c", script)
		cmd.Dir = repo
		cmd.Env = append(append([]string{}, env...), "GITHUB_EVENT_NAME="+event, "GITHUB_OUTPUT="+output)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("the plan step failed on %s: %v\n%s", event, err, out)
		}
		data, err := os.ReadFile(output)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(data))
	}
	git("init", "-q")
	commit("README.md", "one\n")
	commit("ci/tasks.json", "{}\n")

	// The base holds no task file: no definition to hold a task to.
	if got := run("pull_request"); got != "lint=tasks plan HEAD --file ci/tasks.json --keys" {
		t.Errorf("on a pull request whose base holds no task file the step ran %q", got)
	}
	commit("ci/tasks.json", "{ }\n")
	if got := run("pull_request"); got != "lint=tasks plan HEAD --file ci/tasks.json --base HEAD^1 --keys" {
		t.Errorf("on a pull request the step ran %q", got)
	}
	if got := run("push"); got != "lint=tasks plan HEAD --file ci/tasks.json --keys" {
		t.Errorf("on a push the step ran %q", got)
	}
}

// TestGitHubRefusesAReuseItCannotPlan: a workflow that reuses needs the
// committed task file, the image the plan command ships in, and a runner
// for it.
func TestGitHubRefusesAReuseItCannotPlan(t *testing.T) {
	for name, c := range map[string]struct {
		taskFile string
		reuse    string
		change   func(*tasks.File)
		want     string
	}{
		"no committed task file": {"", `{}`, func(*tasks.File) {},
			"sections.github.reuse plans the commit from its committed task file, and the service commits none; give outputs.tasks.install the file's path"},
		"no image": {"ci/tasks.json", `{}`, func(f *tasks.File) { f.Image = "" },
			"sections.github.reuse plans the commit with the plan command, which ships in the image @tasks names, and @tasks names none"},
		"no runner for the plan": {"ci/tasks.json", `{}`, func(f *tasks.File) { f.Platform = "darwin/arm64" },
			"sections.github.reuse runs the plan command on platform darwin/arm64"},
		"an expression in the command": {"ci/tasks.json", `{"command": ["${{ inputs.cli }}"]}`, func(*tasks.File) {},
			"sections.github.reuse.command holds"},
		"an unknown field": {"ci/tasks.json", `{"scope": "branch"}`, func(*tasks.File) {},
			`sections.github: json: unknown field "scope"`},
		"a variable the workflow sets": {"ci/tasks.json", `{}`, func(f *tasks.File) {
			task := f.Tasks["lint"]
			task.Env = map[string]string{"TASK_KEY": "x"}
			f.Tasks["lint"] = task
		}, "task lint: its env sets TASK_KEY, which the workflow sets for every task"},
	} {
		file := reuseTasks(t, c.reuse)
		c.change(file)
		_, err := renderReuse(t, file, c.taskFile)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want an error with %q", name, err, c.want)
		}
	}
	// The section's schema holds `reuse` to its one field.
	section := cigen.GitHubTaskSection()
	if !bytes.Contains(section.File, []byte(`"reuse"`)) {
		t.Errorf("the section's schema holds no reuse: %s", section.File)
	}
}

// contentKeyTasks builds a task file covering every two-phase reuse case:
// content-keyed paths, value, and image outputs; a multi-hop transitive chain
// (schema-build -> sdk-build -> app-test); mixed content+key awaits (smoke);
// a ready hermetic task (lint); and a non-hermetic consumer (deploy).
func contentKeyTasks(t *testing.T, withReuse bool) *tasks.File {
	t.Helper()
	secMap := map[string]any{
		"on": map[string]any{
			"pull_request": map[string]any{"branches": []string{"main"}},
			"push":         map[string]any{"branches": []string{"main"}},
		},
		"imageRepository": "ghcr.io/acme/ci",
	}
	if withReuse {
		secMap["reuse"] = map[string]any{}
	}
	secData, err := json.Marshal(secMap)
	if err != nil {
		t.Fatal(err)
	}
	return &tasks.File{
		Version:  tasks.FileVersion,
		Image:    taskImage,
		Platform: "linux/amd64",
		Sections: map[string]json.RawMessage{cigen.GitHubRenderer: secData},
		Tasks: map[string]tasks.Task{
			"lint": {
				Run:      []string{"golangci-lint", "run"},
				Hermetic: true,
			},
			"ready-lib": {
				Run:      []string{"scripts/build-lib.sh"},
				Hermetic: true,
				Outputs: []tasks.Output{
					{Name: "lib", Kind: tasks.OutputPaths, Paths: []string{"lib/dist"}, KeyBy: tasks.OutputKeyByKey},
				},
			},
			"schema-build": {
				Run:      []string{"superschematic", "build-all", "schemas/services"},
				Hermetic: true,
				Outputs: []tasks.Output{
					{Name: "generated", Kind: tasks.OutputPaths, Paths: []string{"schemas/dist", "go/**/*_gen.go"}, KeyBy: tasks.OutputKeyByContent},
					{Name: "schema-version", Kind: tasks.OutputValue, KeyBy: tasks.OutputKeyByContent},
					{Name: "note", Kind: tasks.OutputValue, KeyBy: tasks.OutputKeyByKey},
				},
			},
			"sdk-build": {
				Run:      []string{"scripts/build-sdk.sh"},
				Hermetic: true,
				Uses: []tasks.Use{
					{Task: "ready-lib", Output: "lib"},
					{Task: "schema-build", Output: "generated"},
					{Task: "schema-build", Output: "schema-version"},
				},
				Outputs: []tasks.Output{
					{Name: "pkg", Kind: tasks.OutputPaths, Paths: []string{"sdk/dist"}, KeyBy: tasks.OutputKeyByKey},
					{Name: "manifest", Kind: tasks.OutputValue, KeyBy: tasks.OutputKeyByContent},
				},
			},
			"app-test": {
				Run:      []string{"go", "test", "./..."},
				Hermetic: true,
				Uses:     []tasks.Use{{Task: "sdk-build", Output: "pkg"}},
				After:    []string{"lint"},
			},
			"image": {
				Run:      []string{"sh", "-c", `docker build -q . > "$TASK_OUTPUTS/api"`},
				Hermetic: true,
				Outputs: []tasks.Output{
					{Name: "api", Kind: tasks.OutputImage, KeyBy: tasks.OutputKeyByContent},
				},
			},
			"smoke": {
				Run:      []string{"scripts/smoke.sh"},
				Hermetic: true,
				Uses: []tasks.Use{
					{Task: "image", Output: "api"},
					{Task: "sdk-build", Output: "pkg"},
				},
			},
			"deploy": {
				Run:      []string{"scripts/deploy.sh"},
				Hermetic: false,
				Uses:     []tasks.Use{{Task: "image", Output: "api"}},
				After:    []string{"smoke"},
			},
		},
	}
}

// TestGitHubTwoPhaseContentKeyedReuse verifies two-phase reuse rendering for
// content-keyed outputs and pending tasks, including multi-hop transitive
// propagation, actionlint validation, shell syntax checks, and invariance
// when reuse is disabled.
func TestGitHubTwoPhaseContentKeyedReuse(t *testing.T) {
	got, err := renderReuse(t, contentKeyTasks(t, true), "ci/tasks.json")
	if err != nil {
		t.Fatal(err)
	}
	// Deterministic rendering.
	if again, err := renderReuse(t, contentKeyTasks(t, true), "ci/tasks.json"); err != nil || !bytes.Equal(got, again) {
		t.Fatalf("two renders differ: %v", err)
	}

	var wf reuseWorkflow
	if err := yaml.Unmarshal(got, &wf); err != nil {
		t.Fatalf("invalid YAML: %v\n%s", err, got)
	}
	if len(wf.Jobs) != 9 {
		t.Fatalf("got %d jobs, want 9 (plan + 8 tasks)", len(wf.Jobs))
	}

	// 1. Plan job: --keys --pre-keys in one invocation, ready keys + pre_ outputs.
	plan := wf.Jobs["plan"]
	if len(plan.Steps) != 2 {
		t.Fatalf("plan steps = %+v", plan.Steps)
	}
	planRun := plan.Steps[1].Run
	for _, want := range []string{
		`superschematic tasks plan HEAD --file ci/tasks.json --base 'HEAD^1' --keys --pre-keys >> "$GITHUB_OUTPUT"`,
		`superschematic tasks plan HEAD --file ci/tasks.json --keys --pre-keys >> "$GITHUB_OUTPUT"`,
	} {
		if !strings.Contains(planRun, want) {
			t.Errorf("plan step missing %q:\n%s", want, planRun)
		}
	}
	wantPlanOutputs := map[string]string{
		"image":         "${{ steps.keys.outputs.image }}",
		"lint":          "${{ steps.keys.outputs.lint }}",
		"pre_app-test":  "${{ steps.keys.outputs.pre_app-test }}",
		"pre_sdk-build": "${{ steps.keys.outputs.pre_sdk-build }}",
		"pre_smoke":     "${{ steps.keys.outputs.pre_smoke }}",
		"ready-lib":     "${{ steps.keys.outputs.ready-lib }}",
		"schema-build":  "${{ steps.keys.outputs.schema-build }}",
	}
	if len(plan.Outputs) != len(wantPlanOutputs) {
		t.Fatalf("plan.outputs = %v, want %v", plan.Outputs, wantPlanOutputs)
	}
	for k, v := range wantPlanOutputs {
		if plan.Outputs[k] != v {
			t.Errorf("plan.outputs[%q] = %q, want %q", k, plan.Outputs[k], v)
		}
	}

	const missed = "steps.pass.outputs.cache-hit != 'true'"

	// 2. schema-build: ready hermetic with content-keyed paths & value outputs.
	sb := wf.Jobs["schema-build"]
	wantSBOutputs := map[string]string{
		"_digest_generated":      "${{ steps.outputs.outputs._digest_generated }}",
		"_digest_schema-version": "${{ steps.outputs.outputs._digest_schema-version }}",
		"note":                   "${{ steps.outputs.outputs.note }}",
		"schema-version":         "${{ steps.outputs.outputs.schema-version }}",
	}
	if len(sb.Outputs) != len(wantSBOutputs) {
		t.Fatalf("schema-build.outputs = %v, want %v", sb.Outputs, wantSBOutputs)
	}
	for k, v := range wantSBOutputs {
		if sb.Outputs[k] != v {
			t.Errorf("schema-build.outputs[%q] = %q, want %q", k, sb.Outputs[k], v)
		}
	}
	var sbNames []string
	for _, s := range sb.Steps {
		sbNames = append(sbNames, s.Name)
		switch s.Name {
		case "Name the task's directories":
			if !strings.Contains(s.Run, `"$RUNNER_TEMP/task/pass/digests"`) {
				t.Errorf("schema-build directories step does not create pass/digests:\n%s", s.Run)
			}
		case "Digest generated":
			if s.If != missed || s.Shell != "bash" || !strings.Contains(s.Run, `shopt -s globstar nullglob dotglob`) || !strings.Contains(s.Run, `"$TASK_PASS/digests/generated"`) {
				t.Errorf("schema-build Digest generated step = %+v", s)
			}
		case "Record the pass":
			if s.If != missed ||
				!strings.Contains(s.Run, `"$TASK_PASS/digests/schema-version"`) ||
				!strings.Contains(s.Run, `test -s "$TASK_PASS/digests/generated"`) ||
				!strings.Contains(s.Run, `test -s "$TASK_PASS/digests/schema-version"`) {
				t.Errorf("schema-build Record the pass step = %+v", s)
			}
		case "Read the task's outputs":
			if s.If != "" ||
				!strings.Contains(s.Run, `echo "_digest_generated=$digest" >> "$GITHUB_OUTPUT"`) ||
				!strings.Contains(s.Run, `echo "_digest_schema-version=$digest" >> "$GITHUB_OUTPUT"`) ||
				!strings.Contains(s.Run, `echo "schema-version=$value" >> "$GITHUB_OUTPUT"`) ||
				!strings.Contains(s.Run, `echo "note=$value" >> "$GITHUB_OUTPUT"`) {
				t.Errorf("schema-build Read the task's outputs step = %+v", s)
			}
		}
	}
	wantSBOrder := "Name the task's directories,Look for a pass under the task's key,Check out,Run,Pack generated,Digest generated,Record the pass,Keep the pass under the task's key,Upload generated,Read the task's outputs"
	if strings.Join(sbNames, ",") != wantSBOrder {
		t.Errorf("schema-build steps = %v, want %s", sbNames, wantSBOrder)
	}

	// 3. image: ready hermetic with content-keyed image output.
	img := wf.Jobs["image"]
	if img.Outputs["_digest_api"] != "${{ steps.outputs.outputs._digest_api }}" || img.Outputs["api"] != "${{ steps.outputs.outputs.api }}" {
		t.Errorf("image.outputs = %v", img.Outputs)
	}
	foundImgRecord := false
	for _, s := range img.Steps {
		if s.Name == "Record the pass" {
			foundImgRecord = true
			if s.If != missed || !strings.Contains(s.Run, `grep -Eq '^sha256:[0-9a-f]{64}$'`) || !strings.Contains(s.Run, `"$TASK_PASS/digests/api"`) {
				t.Errorf("image Record the pass = %+v", s)
			}
		}
	}
	if !foundImgRecord {
		t.Error("image has no Record the pass step")
	}

	// 4. sdk-build: pending hermetic (awaits schema-build's two content digests,
	// does NOT await ready-lib whose key is already in pre_sdk-build), transitive
	// producer publishing _key for app-test & smoke AND its own content-keyed
	// manifest output (_digest_manifest + manifest).
	if readyLib := wf.Jobs["ready-lib"]; len(readyLib.Outputs) != 0 {
		t.Errorf("ready-lib should have no outputs (not pending, no value/content outputs), got %v", readyLib.Outputs)
	}
	sdk := wf.Jobs["sdk-build"]
	if strings.Join(sdk.Needs, ",") != "plan,ready-lib,schema-build" {
		t.Errorf("sdk-build.needs = %v", sdk.Needs)
	}
	wantSDKOutputs := map[string]string{
		"_digest_manifest": "${{ steps.outputs.outputs._digest_manifest }}",
		"_key":             "${{ steps.outputs.outputs._key }}",
		"manifest":         "${{ steps.outputs.outputs.manifest }}",
	}
	if len(sdk.Outputs) != len(wantSDKOutputs) {
		t.Fatalf("sdk-build.outputs = %v, want %v", sdk.Outputs, wantSDKOutputs)
	}
	for k, v := range wantSDKOutputs {
		if sdk.Outputs[k] != v {
			t.Errorf("sdk-build.outputs[%q] = %q, want %q", k, sdk.Outputs[k], v)
		}
	}
	var sdkNames []string
	for _, s := range sdk.Steps {
		sdkNames = append(sdkNames, s.Name)
	}
	wantSDKOrder := "Complete the task's key,Look for a pass under the task's key,Check out,Download lib of ready-lib,Download generated of schema-build,Put what the task uses in place,Run,Pack pkg,Record the pass,Keep the pass under the task's key,Upload pkg,Read the task's outputs"
	if strings.Join(sdkNames, ",") != wantSDKOrder {
		t.Errorf("sdk-build steps = %v, want %s", sdkNames, wantSDKOrder)
	}
	sdkStep0 := sdk.Steps[0]
	if sdkStep0.If != "" ||
		len(sdkStep0.Env) != 3 ||
		sdkStep0.Env["PRE_KEY"] != "${{ needs.plan.outputs.pre_sdk-build }}" ||
		sdkStep0.Env["AWAIT_1"] != "${{ needs.schema-build.outputs._digest_generated }}" ||
		sdkStep0.Env["AWAIT_2"] != "${{ needs.schema-build.outputs._digest_schema-version }}" ||
		!strings.Contains(sdkStep0.Run, `"$RUNNER_TEMP/task/pass/digests"`) {
		t.Errorf("sdk-build step 0 = %+v", sdkStep0)
	}
	// On cache hit, Check out, Download, Put in place, Run, Pack, Record, Keep are all skipped;
	// Upload and Read outputs run unconditionally.
	for _, s := range sdk.Steps {
		switch s.Name {
		case "Complete the task's key", "Look for a pass under the task's key", "Upload pkg", "Read the task's outputs":
			if s.If != "" {
				t.Errorf("sdk-build step %q should run unconditionally, got if=%q", s.Name, s.If)
			}
		default:
			if s.If != missed {
				t.Errorf("sdk-build step %q should be conditional on cache miss, got if=%q", s.Name, s.If)
			}
		}
	}

	// 5. app-test: pending hermetic awaiting sdk-build by key; no downstream awaits app-test.
	app := wf.Jobs["app-test"]
	if strings.Join(app.Needs, ",") != "lint,plan,sdk-build" {
		t.Errorf("app-test.needs = %v", app.Needs)
	}
	if len(app.Outputs) != 0 {
		t.Errorf("app-test.outputs = %v, want empty", app.Outputs)
	}
	if app.Steps[0].Name != "Complete the task's key" ||
		app.Steps[0].Env["PRE_KEY"] != "${{ needs.plan.outputs.pre_app-test }}" ||
		app.Steps[0].Env["AWAIT_1"] != "${{ needs.sdk-build.outputs._key }}" ||
		!strings.Contains(app.Steps[0].Run, `printf 'use %s %s %s\n' sdk-build pkg "$AWAIT_1"`) {
		t.Errorf("app-test step 0 = %+v", app.Steps[0])
	}

	// 6. smoke: pending hermetic awaiting mixed content (image.api) and key (sdk-build.pkg).
	smoke := wf.Jobs["smoke"]
	if smoke.Steps[0].Env["PRE_KEY"] != "${{ needs.plan.outputs.pre_smoke }}" ||
		smoke.Steps[0].Env["AWAIT_1"] != "${{ needs.image.outputs._digest_api }}" ||
		smoke.Steps[0].Env["AWAIT_2"] != "${{ needs.sdk-build.outputs._key }}" ||
		!strings.Contains(smoke.Steps[0].Run, `printf 'content %s %s %s\n' image api "$AWAIT_1"`) ||
		!strings.Contains(smoke.Steps[0].Run, `printf 'use %s %s %s\n' sdk-build pkg "$AWAIT_2"`) {
		t.Errorf("smoke step 0 = %+v", smoke.Steps[0])
	}

	// 7. deploy: non-hermetic, untouched by reuse.
	for _, s := range wf.Jobs["deploy"].Steps {
		if s.If != "" || strings.Contains(s.Uses, "actions/cache") || strings.Contains(s.Run, "TASK_KEY") {
			t.Errorf("deploy step %q unexpectedly has reuse logic: %+v", s.Name, s)
		}
	}

	// 8. Without reuse, content-keyed outputs emit zero digest/key/plan steps.
	noReuse, err := renderTasks(t, contentKeyTasks(t, false))
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"_digest_", "_key", "TASK_KEY", "TASK_PASS", "Digest ", "Complete the task's key", "actions/cache"} {
		if strings.Contains(string(noReuse), forbidden) {
			t.Errorf("non-reuse workflow unexpectedly contains %q", forbidden)
		}
	}

	// 9. Every generated step script parses cleanly with its shell (sh -n / bash -n).
	for id, job := range wf.Jobs {
		for _, s := range job.Steps {
			if s.Run == "" || s.Name == "Run" {
				continue
			}
			shell := "sh"
			if s.Shell != "" {
				shell = s.Shell
			}
			cmd := exec.Command(shell, "-n")
			cmd.Stdin = strings.NewReader(s.Run)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("job %s, step %q: %s -n failed: %v\n%s\nscript:\n%s", id, s.Name, shell, err, out, s.Run)
			}
		}
	}

	// 10. actionlint accepts the entire rendered workflow.
	wfPath := filepath.Join(t.TempDir(), "repo-tasks.yml")
	if err := os.WriteFile(wfPath, got, 0o644); err != nil {
		t.Fatal(err)
	}
	lint(t, wfPath)

	// 11. Refuses hand-edited non-hermetic content-keyed output or hermetic->non-hermetic under reuse.
	badNonHerm := contentKeyTasks(t, true)
	d := badNonHerm.Tasks["deploy"]
	d.Outputs = []tasks.Output{{Name: "out", Kind: tasks.OutputValue, KeyBy: tasks.OutputKeyByContent}}
	badNonHerm.Tasks["deploy"] = d
	if _, err := renderReuse(t, badNonHerm, "ci/tasks.json"); err == nil || !strings.Contains(err.Error(), "not hermetic") {
		t.Errorf("non-hermetic content-keyed output: got %v, want error", err)
	}
	badEdge := contentKeyTasks(t, true)
	d2 := badEdge.Tasks["deploy"]
	d2.Outputs = []tasks.Output{{Name: "out", Kind: tasks.OutputValue}}
	badEdge.Tasks["deploy"] = d2
	l := badEdge.Tasks["lint"]
	l.Uses = []tasks.Use{{Task: "deploy", Output: "out"}}
	badEdge.Tasks["lint"] = l
	if _, err := renderReuse(t, badEdge, "ci/tasks.json"); err == nil || !strings.Contains(err.Error(), "not hermetic") {
		t.Errorf("hermetic using non-hermetic output: got %v, want error", err)
	}
}

// ensureSHA256SumPath returns a PATH that includes sha256sum, adding a thin
// wrapper around `shasum -a 256` in a temp dir if sha256sum is not installed.
func ensureSHA256SumPath(t *testing.T) string {
	t.Helper()
	path := os.Getenv("PATH")
	if _, err := exec.LookPath("sha256sum"); err == nil {
		return path
	}
	bin := t.TempDir()
	wrapper := filepath.Join(bin, "sha256sum")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec shasum -a 256 \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin + string(os.PathListSeparator) + path
}

func findJobStep(t *testing.T, wf reuseWorkflow, jobName, stepName string) (string, string, map[string]string) {
	t.Helper()
	job, ok := wf.Jobs[jobName]
	if !ok {
		t.Fatalf("workflow has no job %q", jobName)
	}
	for _, s := range job.Steps {
		if s.Name == stepName {
			return s.Shell, s.Run, s.Env
		}
	}
	t.Fatalf("job %q has no step %q", jobName, stepName)
	return "", "", nil
}

// TestGitHubContentKeyedScriptParity executes the actual generated shell
// scripts (paths digest, value digest, image digest, pending key completion,
// and output publishing) against real filesystems and asserts byte-for-byte
// parity with tasks.DigestPaths, tasks.DigestValue, tasks.DigestImage, and
// tasks.CompleteKey.
func TestGitHubContentKeyedScriptParity(t *testing.T) {
	pathEnv := ensureSHA256SumPath(t)

	renderOne := func(t *testing.T, tasksMap map[string]tasks.Task) reuseWorkflow {
		t.Helper()
		secData := json.RawMessage(`{"on":{"push":{}},"imageRepository":"ghcr.io/acme/ci","reuse":{}}`)
		file := &tasks.File{
			Version:  tasks.FileVersion,
			Image:    taskImage,
			Platform: "linux/amd64",
			Sections: map[string]json.RawMessage{cigen.GitHubRenderer: secData},
			Tasks:    tasksMap,
		}
		got, err := renderReuse(t, file, "ci/tasks.json")
		if err != nil {
			t.Fatal(err)
		}
		var wf reuseWorkflow
		if err := yaml.Unmarshal(got, &wf); err != nil {
			t.Fatal(err)
		}
		return wf
	}

	writeFile := func(t *testing.T, p, body string, perm os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), perm); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, perm); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("paths digest parity", func(t *testing.T) {
		patterns := []string{
			"out",
			"out/sub",
			"out/*.txt",
			"out/[a-z]*.sh",
			"docs/it's here/[a-c]*.md",
			"missing/*.nope",
		}
		wf := renderOne(t, map[string]tasks.Task{
			"producer": {
				Run:      []string{"true"},
				Hermetic: true,
				Outputs: []tasks.Output{
					{Name: "generated", Kind: tasks.OutputPaths, Paths: patterns, KeyBy: tasks.OutputKeyByContent},
				},
			},
		})
		shell, script, _ := findJobStep(t, wf, "producer", "Digest generated")
		if shell != "bash" {
			t.Fatalf("Digest generated shell = %q, want bash", shell)
		}

		root := t.TempDir()
		// Regular files with diverse modes (testing exact owner-exec 0100 normalization).
		writeFile(t, filepath.Join(root, "out/z.txt"), "hello world\n", 0o644)
		writeFile(t, filepath.Join(root, "out/a.sh"), "#!/bin/sh\necho hi\n", 0o755)
		writeFile(t, filepath.Join(root, "out/secret.txt"), "restricted", 0o600)
		writeFile(t, filepath.Join(root, "out/groupexec.txt"), "not owner exec", 0o655)
		writeFile(t, filepath.Join(root, "out/ownerexec.sh"), "owner exec only", 0o700)
		writeFile(t, filepath.Join(root, "out/.hidden"), "dotfile", 0o644)
		writeFile(t, filepath.Join(root, "out/sub/nested.txt"), "nested content", 0o644)
		writeFile(t, filepath.Join(root, "docs/it's here/a note.md"), "quoted path\n", 0o644)
		writeFile(t, filepath.Join(root, "real/data.txt"), "symlink target content", 0o644)
		writeFile(t, filepath.Join(root, "ignored/other.txt"), "should not be hashed", 0o644)
		// Empty directories (must emit no line).
		if err := os.MkdirAll(filepath.Join(root, "out/empty/nested"), 0o755); err != nil {
			t.Fatal(err)
		}
		// Symlinks: to file, dangling, and to directory (must NOT be followed).
		if err := os.Symlink("../real/data.txt", filepath.Join(root, "out/0link")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("does-not-exist", filepath.Join(root, "out/broken")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../real", filepath.Join(root, "out/dirlink")); err != nil {
			t.Fatal(err)
		}

		want, err := tasks.DigestPaths(root, patterns)
		if err != nil {
			t.Fatal(err)
		}

		passDir := filepath.Join(t.TempDir(), "pass")
		if err := os.MkdirAll(filepath.Join(passDir, "digests"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-eo", "pipefail", "-c", script)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "PATH="+pathEnv, "TASK_PASS="+passDir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("Digest generated script failed: %v\n%s", err, out)
		}
		gotBytes, err := os.ReadFile(filepath.Join(passDir, "digests", "generated"))
		if err != nil {
			t.Fatal(err)
		}
		got := strings.TrimSpace(string(gotBytes))
		if got != want {
			t.Errorf("paths digest mismatch:\n  script: %s\n  go:     %s", got, want)
		}

		// Negative: FIFO inside matched directory must fail.
		fifoPath := filepath.Join(root, "out/named.pipe")
		if err := syscall.Mkfifo(fifoPath, 0o644); err == nil {
			cmd := exec.Command("bash", "-eo", "pipefail", "-c", script)
			cmd.Dir = root
			cmd.Env = append(os.Environ(), "PATH="+pathEnv, "TASK_PASS="+passDir)
			if out, err := cmd.CombinedOutput(); err == nil {
				t.Errorf("expected FIFO to fail digest script, but succeeded: %s", out)
			}
			_ = os.Remove(fifoPath)
		}

		// Negative: zero matched files (empty directory only) must fail.
		emptyRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(emptyRoot, "out/empty"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmdZero := exec.Command("bash", "-eo", "pipefail", "-c", script)
		cmdZero.Dir = emptyRoot
		cmdZero.Env = append(os.Environ(), "PATH="+pathEnv, "TASK_PASS="+passDir)
		if out, err := cmdZero.CombinedOutput(); err == nil {
			t.Errorf("expected empty directory to fail digest script, but succeeded: %s", out)
		}
	})

	t.Run("paths digest parity with globstar", func(t *testing.T) {
		patterns := []string{"out", "go/**/*_gen.go"}
		wf := renderOne(t, map[string]tasks.Task{
			"producer": {
				Run:      []string{"true"},
				Hermetic: true,
				Outputs: []tasks.Output{
					{Name: "generated", Kind: tasks.OutputPaths, Paths: patterns, KeyBy: tasks.OutputKeyByContent},
				},
			},
		})
		_, script, _ := findJobStep(t, wf, "producer", "Digest generated")
		if !strings.Contains(script, "shopt -s globstar nullglob dotglob") {
			t.Fatalf("globstar pattern script lacks shopt -s globstar:\n%s", script)
		}
		if err := exec.Command("bash", "-c", "shopt -s globstar").Run(); err != nil {
			t.Skip("local bash does not support globstar (bash < 4)")
		}

		root := t.TempDir()
		writeFile(t, filepath.Join(root, "out/a.txt"), "alpha", 0o644)
		writeFile(t, filepath.Join(root, "go/root_gen.go"), "package root\n", 0o644)
		writeFile(t, filepath.Join(root, "go/a/b/sub_gen.go"), "package b\n", 0o755)
		writeFile(t, filepath.Join(root, "go/a/b/manual.go"), "package b\n", 0o644)

		want, err := tasks.DigestPaths(root, patterns)
		if err != nil {
			t.Fatal(err)
		}
		passDir := filepath.Join(t.TempDir(), "pass")
		if err := os.MkdirAll(filepath.Join(passDir, "digests"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-eo", "pipefail", "-c", script)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "PATH="+pathEnv, "TASK_PASS="+passDir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("globstar digest script failed: %v\n%s", err, out)
		}
		gotBytes, err := os.ReadFile(filepath.Join(passDir, "digests", "generated"))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(gotBytes)); got != want {
			t.Errorf("globstar paths digest mismatch:\n  script: %s\n  go:     %s", got, want)
		}
	})

	t.Run("value and image digest parity", func(t *testing.T) {
		wf := renderOne(t, map[string]tasks.Task{
			"producer": {
				Run:      []string{"true"},
				Hermetic: true,
				Outputs: []tasks.Output{
					{Name: "ver", Kind: tasks.OutputValue, KeyBy: tasks.OutputKeyByContent},
					{Name: "api", Kind: tasks.OutputImage, KeyBy: tasks.OutputKeyByContent},
				},
			},
		})
		_, recordScript, _ := findJobStep(t, wf, "producer", "Record the pass")
		_, readScript, _ := findJobStep(t, wf, "producer", "Read the task's outputs")

		validImg := "sha256:" + strings.Repeat("0a", 32)
		for _, tc := range []struct {
			name     string
			verRaw   string
			verValue string
			imgRaw   string
		}{
			{"normal", "v1.2.3\n", "v1.2.3", validImg + "\n"},
			{"empty value and padded image", "", "", "  \t" + validImg + " \n"},
			{"special chars in value", "-n 100% ok\n", "-n 100% ok", validImg},
		} {
			t.Run(tc.name, func(t *testing.T) {
				passDir := filepath.Join(t.TempDir(), "pass")
				outDir := filepath.Join(passDir, "outputs")
				if err := os.MkdirAll(outDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(passDir, "digests"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(outDir, "ver"), []byte(tc.verRaw), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(outDir, "api"), []byte(tc.imgRaw), 0o644); err != nil {
					t.Fatal(err)
				}
				taskKey := strings.Repeat("12", 32)
				cmd := exec.Command("sh", "-e", "-c", recordScript)
				cmd.Env = append(os.Environ(), "PATH="+pathEnv, "TASK_PASS="+passDir, "TASK_OUTPUTS="+outDir, "TASK_KEY="+taskKey)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("Record the pass failed: %v\n%s", err, out)
				}

				gotVer, err := os.ReadFile(filepath.Join(passDir, "digests", "ver"))
				if err != nil {
					t.Fatal(err)
				}
				if want := tasks.DigestValue(tc.verValue); strings.TrimSpace(string(gotVer)) != want {
					t.Errorf("value digest: got %q, want %q", strings.TrimSpace(string(gotVer)), want)
				}

				gotImg, err := os.ReadFile(filepath.Join(passDir, "digests", "api"))
				if err != nil {
					t.Fatal(err)
				}
				wantImg, err := tasks.DigestImage(tc.imgRaw)
				if err != nil {
					t.Fatal(err)
				}
				if strings.TrimSpace(string(gotImg)) != wantImg {
					t.Errorf("image digest: got %q, want %q", strings.TrimSpace(string(gotImg)), wantImg)
				}

				// Also execute Read the task's outputs and verify $GITHUB_OUTPUT.
				ghOut := filepath.Join(t.TempDir(), "github_output")
				cmdRead := exec.Command("sh", "-e", "-c", readScript)
				cmdRead.Env = append(os.Environ(), "PATH="+pathEnv, "TASK_PASS="+passDir, "TASK_OUTPUTS="+outDir, "TASK_KEY="+taskKey, "GITHUB_OUTPUT="+ghOut)
				if out, err := cmdRead.CombinedOutput(); err != nil {
					t.Fatalf("Read the task's outputs failed: %v\n%s", err, out)
				}
				outData, err := os.ReadFile(ghOut)
				if err != nil {
					t.Fatal(err)
				}
				kv := parseKeyValues(t, string(outData))
				if kv["ver"] != tc.verValue || kv["_digest_ver"] != tasks.DigestValue(tc.verValue) || kv["_digest_api"] != wantImg {
					t.Errorf("GITHUB_OUTPUT = %v", kv)
				}
			})
		}

		// Invalid image digests must fail Record the pass.
		for _, badImg := range []string{
			"",
			"ubuntu:24.04\n",
			"sha256:" + strings.Repeat("0A", 32) + "\n",
			"sha256:short\n",
			validImg + "\nextra-line\n",
		} {
			passDir := filepath.Join(t.TempDir(), "pass")
			outDir := filepath.Join(passDir, "outputs")
			_ = os.MkdirAll(outDir, 0o755)
			_ = os.MkdirAll(filepath.Join(passDir, "digests"), 0o755)
			_ = os.WriteFile(filepath.Join(outDir, "ver"), []byte("ok\n"), 0o644)
			_ = os.WriteFile(filepath.Join(outDir, "api"), []byte(badImg), 0o644)
			cmd := exec.Command("sh", "-e", "-c", recordScript)
			cmd.Env = append(os.Environ(), "PATH="+pathEnv, "TASK_PASS="+passDir, "TASK_OUTPUTS="+outDir, "TASK_KEY="+strings.Repeat("12", 32))
			if out, err := cmd.CombinedOutput(); err == nil {
				t.Errorf("invalid image %q unexpectedly passed Record the pass: %s", badImg, out)
			}
		}
	})

	t.Run("pending key completion and transitive _key parity", func(t *testing.T) {
		// Deliberately choose task names so "content zeta ..." sorts BEFORE "use alpha ...".
		wf := renderOne(t, map[string]tasks.Task{
			"zeta": {
				Run:      []string{"true"},
				Hermetic: true,
				Outputs: []tasks.Output{
					{Name: "bin", Kind: tasks.OutputPaths, Paths: []string{"dist"}, KeyBy: tasks.OutputKeyByContent},
					{Name: "img", Kind: tasks.OutputImage, KeyBy: tasks.OutputKeyByContent},
				},
			},
			"alpha": {
				Run:      []string{"true"},
				Hermetic: true,
				Uses:     []tasks.Use{{Task: "zeta", Output: "bin"}},
				Outputs:  []tasks.Output{{Name: "pkg", Kind: tasks.OutputPaths, Paths: []string{"pkg"}, KeyBy: tasks.OutputKeyByKey}},
			},
			"consumer": {
				Run:      []string{"true"},
				Hermetic: true,
				Uses: []tasks.Use{
					{Task: "alpha", Output: "pkg"},
					{Task: "zeta", Output: "img"},
				},
			},
		})
		_, completeScript, completeEnv := findJobStep(t, wf, "consumer", "Complete the task's key")
		if completeEnv["AWAIT_1"] != "${{ needs.alpha.outputs._key }}" || completeEnv["AWAIT_2"] != "${{ needs.zeta.outputs._digest_img }}" {
			t.Fatalf("unexpected consumer await env: %v", completeEnv)
		}

		preKey := strings.Repeat("12", 32)
		alphaKey := strings.Repeat("bb", 32)
		zetaImgDigest := "sha256:" + strings.Repeat("cc", 32)

		wantKey, err := tasks.CompleteKey(preKey, []tasks.AwaitedValue{
			{Task: "alpha", Output: "pkg", By: tasks.AwaitByKey, Value: alphaKey},
			{Task: "zeta", Output: "img", By: tasks.AwaitByContent, Value: zetaImgDigest},
		})
		if err != nil {
			t.Fatal(err)
		}

		runnerTemp := t.TempDir()
		ghEnv := filepath.Join(t.TempDir(), "github_env")
		cmd := exec.Command("sh", "-e", "-c", completeScript)
		cmd.Env = append(os.Environ(),
			"PATH="+pathEnv,
			"RUNNER_TEMP="+runnerTemp,
			"GITHUB_ENV="+ghEnv,
			"PRE_KEY="+preKey,
			"AWAIT_1="+alphaKey,
			"AWAIT_2="+zetaImgDigest,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("Complete the task's key failed: %v\n%s", err, out)
		}
		envBytes, err := os.ReadFile(ghEnv)
		if err != nil {
			t.Fatal(err)
		}
		envKV := parseKeyValues(t, string(envBytes))
		if envKV["TASK_KEY"] != wantKey {
			t.Errorf("completed TASK_KEY mismatch:\n  script: %s\n  go:     %s", envKV["TASK_KEY"], wantKey)
		}

		// Transitive Read the task's outputs publishes _key=$TASK_KEY.
		_, alphaReadScript, _ := findJobStep(t, wf, "alpha", "Read the task's outputs")
		ghOut := filepath.Join(t.TempDir(), "github_output")
		cmdAlpha := exec.Command("sh", "-e", "-c", alphaReadScript)
		cmdAlpha.Env = append(os.Environ(), "PATH="+pathEnv, "TASK_KEY="+alphaKey, "GITHUB_OUTPUT="+ghOut)
		if out, err := cmdAlpha.CombinedOutput(); err != nil {
			t.Fatalf("alpha Read the task's outputs failed: %v\n%s", err, out)
		}
		outBytes, err := os.ReadFile(ghOut)
		if err != nil {
			t.Fatal(err)
		}
		if kv := parseKeyValues(t, string(outBytes)); kv["_key"] != alphaKey {
			t.Errorf("alpha _key output = %q, want %q", kv["_key"], alphaKey)
		}

		// Missing PRE_KEY or AWAIT_1 fails cleanly.
		for _, missing := range []struct {
			name string
			pre  string
			a1   string
			a2   string
		}{
			{"empty PRE_KEY", "", alphaKey, zetaImgDigest},
			{"empty AWAIT_1", preKey, "", zetaImgDigest},
			{"empty AWAIT_2", preKey, alphaKey, ""},
		} {
			cmdFail := exec.Command("sh", "-e", "-c", completeScript)
			cmdFail.Env = append(os.Environ(),
				"PATH="+pathEnv,
				"RUNNER_TEMP="+t.TempDir(),
				"GITHUB_ENV="+filepath.Join(t.TempDir(), "github_env"),
				"PRE_KEY="+missing.pre,
				"AWAIT_1="+missing.a1,
				"AWAIT_2="+missing.a2,
			)
			if out, err := cmdFail.CombinedOutput(); err == nil {
				t.Errorf("%s: expected failure, but succeeded: %s", missing.name, out)
			}
		}
	})
}

func parseKeyValues(t *testing.T, data string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, line := range strings.Split(strings.TrimSuffix(data, "\n"), "\n") {
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("malformed key=value line %q", line)
		}
		out[k] = v
	}
	return out
}

type testVerifyFinding struct {
	file string
	msg  string
}

type testVerifyReporter struct {
	errs []testVerifyFinding
}

func (r *testVerifyReporter) Errorf(file, format string, args ...any) {
	r.errs = append(r.errs, testVerifyFinding{file: file, msg: fmt.Sprintf(format, args...)})
}

func (r *testVerifyReporter) Warnf(string, string, ...any) {}

func (r *testVerifyReporter) messages() []string {
	out := make([]string, len(r.errs))
	for i, e := range r.errs {
		out[i] = e.msg
	}
	return out
}

func newFamilyVerifyRegistry(t *testing.T) *registry.Registry {
	t.Helper()
	reg := registry.New(naming.Default())
	if err := reg.RegisterTaskResolver(registry.TaskResolverSpec{
		Kind: "go-module",
		Spec: json.RawMessage(`{"type":"object","required":["dir"],"additionalProperties":false,"properties":{"dir":{"type":"string","minLength":1}}}`),
		Resolve: func(registry.TaskResolveRequest) (registry.TaskResolution, error) {
			return registry.TaskResolution{}, nil
		},
		UnitsSpec: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"root":{"type":"string","minLength":1}}}`),
		Units:     func(registry.TaskUnitsRequest) ([]registry.TaskUnit, error) { return nil, nil },
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterTaskSection(cigen.GitHubTaskSection()); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterTaskSection(registry.TaskSectionSpec{
		Name: "forge",
		File: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"pool":{"type":"string"}}}`),
		Task: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"tier":{"type":"string"}}}`),
	}); err != nil {
		t.Fatal(err)
	}
	return reg
}

// TestGitHubVerifyTaskFamilies verifies GitHub-only schema validation of
// task-family matrix incompatibilities: forbidden combinations are refused ONLY
// when sections.github is present, while the exact same schema targeting a
// non-GitHub forge passes with zero errors, and supported GitHub family
// topologies pass cleanly.
func TestGitHubVerifyTaskFamilies(t *testing.T) {
	reg := newFamilyVerifyRegistry(t)
	spec, ok := reg.Kind(string(ir.SchemaKindTasks))
	if !ok {
		t.Fatal("tasks kind not registered")
	}
	no := false

	githubFileSection := func(withReuse bool) map[string]any {
		sec := map[string]any{
			"on":              map[string]any{"push": map[string]any{"branches": []any{"main"}}},
			"imageRepository": "ghcr.io/acme/ci",
		}
		if withReuse {
			sec["reuse"] = map[string]any{}
		}
		return sec
	}

	verify := func(s *ir.Schema) *testVerifyReporter {
		rep := &testVerifyReporter{}
		spec.Verify(s, rep)
		return rep
	}

	t.Run("non-github forge allows every capability GitHub refuses", func(t *testing.T) {
		s := ir.NewSchema("forge-tasks", ir.SchemaKindTasks)
		s.Types["Repo"] = &ir.TypeDef{Name: "Repo", Tasks: &ir.TasksDecl{
			Image: taskImage, Platform: "linux/amd64",
			Sections: map[string]map[string]any{"forge": {"pool": "build-box"}},
		}}
		s.Types["SchemaBuild"] = &ir.TypeDef{Name: "SchemaBuild", Task: &ir.TaskDecl{
			Run:     []string{"superschematic", "build-all"},
			Outputs: []ir.TaskOutput{{Name: "generated", Kind: ir.TaskOutputPaths, Paths: []string{"dist"}, KeyBy: ir.TaskOutputKeyByContent}},
		}}
		s.Types["BuildMods"] = &ir.TypeDef{Name: "BuildMods", TaskFamily: &ir.TaskFamilyDecl{
			Over: ir.TaskFamilyOver{Kind: "go-module"},
			Run:  []string{"go", "build", "./{unit.dir}"},
			Uses: []ir.TaskUse{{Task: "SchemaBuild", Output: "generated"}},
			Outputs: []ir.TaskOutput{
				{Name: "bin", Kind: ir.TaskOutputPaths, Paths: []string{"bin/{unit}"}, KeyBy: ir.TaskOutputKeyByContent},
				{Name: "pkg", Kind: ir.TaskOutputPaths, Paths: []string{"pkg/{unit}"}},
				{Name: "ver", Kind: ir.TaskOutputValue},
				{Name: "img", Kind: ir.TaskOutputImage},
			},
			Sections: map[string]map[string]any{"forge": {"tier": "pr"}},
		}}
		s.Types["TestMods"] = &ir.TypeDef{Name: "TestMods", TaskFamily: &ir.TaskFamilyDecl{
			Over: ir.TaskFamilyOver{Kind: "go-module"},
			Run:  []string{"go", "test", "./{unit.dir}"},
			Uses: []ir.TaskUse{
				{Family: "BuildMods", Output: "pkg", By: "unit"},
				{Family: "BuildMods", Output: "bin", By: "covering"},
				{Family: "BuildMods", Output: "ver", By: "unit"},
				{Family: "BuildMods", Output: "img", By: "unit"},
			},
		}}
		s.Types["Release"] = &ir.TypeDef{Name: "Release", Task: &ir.TaskDecl{
			Run: []string{"scripts/release.sh"},
			Uses: []ir.TaskUse{
				{Family: "BuildMods", Output: "pkg"},
				{Family: "BuildMods", Output: "bin", By: "covering"},
				{Family: "BuildMods", Output: "ver"},
				{Family: "BuildMods", Output: "img"},
			},
		}}
		if rep := verify(s); len(rep.errs) > 0 {
			t.Fatalf("non-GitHub forge schema unexpectedly failed verification: %v", rep.messages())
		}
	})

	t.Run("refuses family keyBy content under reuse", func(t *testing.T) {
		makeSchema := func(withReuse bool) *ir.Schema {
			s := ir.NewSchema("repo-tasks", ir.SchemaKindTasks)
			s.Types["Repo"] = &ir.TypeDef{Name: "Repo", Tasks: &ir.TasksDecl{
				Image: taskImage, Platform: "linux/amd64",
				Sections: map[string]map[string]any{cigen.GitHubRenderer: githubFileSection(withReuse)},
			}}
			s.Types["BuildMods"] = &ir.TypeDef{Name: "BuildMods", Owner: "tasks/build.ts", TaskFamily: &ir.TaskFamilyDecl{
				Over:    ir.TaskFamilyOver{Kind: "go-module"},
				Run:     []string{"go", "build", "./{unit.dir}"},
				Outputs: []ir.TaskOutput{{Name: "bin", Kind: ir.TaskOutputPaths, Paths: []string{"bin/{unit}"}, KeyBy: ir.TaskOutputKeyByContent}},
			}}
			return s
		}
		rep := verify(makeSchema(true))
		if len(rep.errs) != 1 || rep.errs[0].file != "tasks/build.ts" ||
			!strings.Contains(rep.errs[0].msg, "_digest_bin") ||
			!strings.Contains(rep.errs[0].msg, `keyBy "content"`) {
			t.Fatalf("with reuse: got %+v, want 1 error on tasks/build.ts mentioning _digest_bin", rep.errs)
		}
		// Without reuse, keyBy: "content" on a family paths output is allowed.
		if repNoReuse := verify(makeSchema(false)); len(repNoReuse.errs) != 0 {
			t.Fatalf("without reuse: unexpected errors: %v", repNoReuse.messages())
		}
	})

	t.Run("refuses pending family used by key under reuse (direct and transitive)", func(t *testing.T) {
		makeSchema := func(withReuse, consumerHermetic bool, familyConsumer bool) *ir.Schema {
			s := ir.NewSchema("repo-tasks", ir.SchemaKindTasks)
			s.Types["Repo"] = &ir.TypeDef{Name: "Repo", Tasks: &ir.TasksDecl{
				Image: taskImage, Platform: "linux/amd64",
				Sections: map[string]map[string]any{cigen.GitHubRenderer: githubFileSection(withReuse)},
			}}
			s.Types["SchemaBuild"] = &ir.TypeDef{Name: "SchemaBuild", Task: &ir.TaskDecl{
				Run:     []string{"superschematic", "build-all"},
				Outputs: []ir.TaskOutput{{Name: "generated", Kind: ir.TaskOutputPaths, Paths: []string{"dist"}, KeyBy: ir.TaskOutputKeyByContent}},
			}}
			s.Types["MidTask"] = &ir.TypeDef{Name: "MidTask", Task: &ir.TaskDecl{
				Run:     []string{"scripts/mid.sh"},
				Uses:    []ir.TaskUse{{Task: "SchemaBuild", Output: "generated"}},
				Outputs: []ir.TaskOutput{{Name: "mid", Kind: ir.TaskOutputPaths, Paths: []string{"mid"}}},
			}}
			s.Types["BuildMods"] = &ir.TypeDef{Name: "BuildMods", TaskFamily: &ir.TaskFamilyDecl{
				Over:    ir.TaskFamilyOver{Kind: "go-module"},
				Run:     []string{"go", "build", "./{unit.dir}"},
				Uses:    []ir.TaskUse{{Task: "MidTask", Output: "mid"}},
				Outputs: []ir.TaskOutput{{Name: "bin", Kind: ir.TaskOutputPaths, Paths: []string{"bin/{unit}"}}},
			}}
			var hermPtr *bool
			if !consumerHermetic {
				hermPtr = &no
			}
			if familyConsumer {
				s.Types["TestMods"] = &ir.TypeDef{Name: "TestMods", Owner: "tasks/test.ts", TaskFamily: &ir.TaskFamilyDecl{
					Over:     ir.TaskFamilyOver{Kind: "go-module"},
					Run:      []string{"go", "test", "./{unit.dir}"},
					Hermetic: hermPtr,
					Uses:     []ir.TaskUse{{Family: "BuildMods", Output: "bin", By: "unit"}},
				}}
			} else {
				s.Types["Bundle"] = &ir.TypeDef{Name: "Bundle", Owner: "tasks/bundle.ts", Task: &ir.TaskDecl{
					Run:      []string{"scripts/bundle.sh"},
					Hermetic: hermPtr,
					Uses:     []ir.TaskUse{{Family: "BuildMods", Output: "bin"}},
				}}
			}
			return s
		}
		repTask := verify(makeSchema(true, true, false))
		if len(repTask.errs) != 1 || repTask.errs[0].file != "tasks/bundle.ts" || !strings.Contains(repTask.errs[0].msg, "_key") {
			t.Fatalf("hermetic task using pending family: got %+v, want error mentioning _key", repTask.errs)
		}
		repFam := verify(makeSchema(true, true, true))
		if len(repFam.errs) != 1 || repFam.errs[0].file != "tasks/test.ts" || !strings.Contains(repFam.errs[0].msg, "_key") {
			t.Fatalf("hermetic family using pending family: got %+v, want error mentioning _key", repFam.errs)
		}
		// Non-hermetic task does not read _key, so it is permitted.
		if repNonHerm := verify(makeSchema(true, false, false)); len(repNonHerm.errs) != 0 {
			t.Fatalf("non-hermetic task using pending family: unexpected errors %v", repNonHerm.messages())
		}
		// Without reuse, pending keys are not computed, so it is permitted.
		if repNoReuse := verify(makeSchema(false, true, false)); len(repNoReuse.errs) != 0 {
			t.Fatalf("without reuse: unexpected errors %v", repNoReuse.messages())
		}
	})

	t.Run("refuses by covering over paths output with or without reuse", func(t *testing.T) {
		for _, withReuse := range []bool{false, true} {
			s := ir.NewSchema("repo-tasks", ir.SchemaKindTasks)
			s.Types["Repo"] = &ir.TypeDef{Name: "Repo", Tasks: &ir.TasksDecl{
				Image: taskImage, Platform: "linux/amd64",
				Sections: map[string]map[string]any{cigen.GitHubRenderer: githubFileSection(withReuse)},
			}}
			s.Types["BuildMods"] = &ir.TypeDef{Name: "BuildMods", TaskFamily: &ir.TaskFamilyDecl{
				Over:    ir.TaskFamilyOver{Kind: "go-module"},
				Run:     []string{"go", "build", "./{unit.dir}"},
				Outputs: []ir.TaskOutput{{Name: "bin", Kind: ir.TaskOutputPaths, Paths: []string{"bin/{unit}"}}},
			}}
			s.Types["Check"] = &ir.TypeDef{Name: "Check", Owner: "tasks/check.ts", Task: &ir.TaskDecl{
				Run:  []string{"scripts/check.sh"},
				Uses: []ir.TaskUse{{Family: "BuildMods", Output: "bin", By: "covering"}},
			}}
			s.Types["TestMods"] = &ir.TypeDef{Name: "TestMods", Owner: "tasks/test.ts", TaskFamily: &ir.TaskFamilyDecl{
				Over: ir.TaskFamilyOver{Kind: "go-module"},
				Run:  []string{"go", "test", "./{unit.dir}"},
				Uses: []ir.TaskUse{{Family: "BuildMods", Output: "bin", By: "covering"}},
			}}
			rep := verify(s)
			if len(rep.errs) != 2 {
				t.Fatalf("reuse=%v: got %+v, want 2 covering errors", withReuse, rep.errs)
			}
			for _, e := range rep.errs {
				if !strings.Contains(e.msg, `by "covering"`) || !strings.Contains(e.msg, "download-artifact") {
					t.Errorf("reuse=%v: unexpected covering error %q", withReuse, e.msg)
				}
			}
		}
	})

	t.Run("refuses task or family using family value or image outputs", func(t *testing.T) {
		s := ir.NewSchema("repo-tasks", ir.SchemaKindTasks)
		s.Types["Repo"] = &ir.TypeDef{Name: "Repo", Tasks: &ir.TasksDecl{
			Image: taskImage, Platform: "linux/amd64",
			Sections: map[string]map[string]any{cigen.GitHubRenderer: githubFileSection(false)},
		}}
		s.Types["BuildMods"] = &ir.TypeDef{Name: "BuildMods", TaskFamily: &ir.TaskFamilyDecl{
			Over: ir.TaskFamilyOver{Kind: "go-module"},
			Run:  []string{"scripts/build.sh", "{unit}"},
			Outputs: []ir.TaskOutput{
				{Name: "ver", Kind: ir.TaskOutputValue},
				{Name: "img", Kind: ir.TaskOutputImage},
			},
		}}
		s.Types["Deploy"] = &ir.TypeDef{Name: "Deploy", Owner: "tasks/deploy.ts", Task: &ir.TaskDecl{
			Run:      []string{"scripts/deploy.sh"},
			Hermetic: &no,
			Uses:     []ir.TaskUse{{Family: "BuildMods", Output: "ver"}},
		}}
		s.Types["SmokeMods"] = &ir.TypeDef{Name: "SmokeMods", Owner: "tasks/smoke.ts", TaskFamily: &ir.TaskFamilyDecl{
			Over: ir.TaskFamilyOver{Kind: "go-module"},
			Run:  []string{"scripts/smoke.sh", "{unit}"},
			Uses: []ir.TaskUse{{Family: "BuildMods", Output: "img", By: "unit"}},
		}}
		rep := verify(s)
		if len(rep.errs) != 2 {
			t.Fatalf("got %+v, want 2 value/image family output errors", rep.errs)
		}
		if !strings.Contains(rep.errs[0].msg, "value output ver") || rep.errs[0].file != "tasks/deploy.ts" {
			t.Errorf("err[0] = %+v", rep.errs[0])
		}
		if !strings.Contains(rep.errs[1].msg, "image output img") || rep.errs[1].file != "tasks/smoke.ts" {
			t.Errorf("err[1] = %+v", rep.errs[1])
		}
	})

	t.Run("enforces covering and value/image checks when sections.github appears only on a family", func(t *testing.T) {
		s := ir.NewSchema("repo-tasks", ir.SchemaKindTasks)
		s.Types["Repo"] = &ir.TypeDef{Name: "Repo", Tasks: &ir.TasksDecl{
			Image: taskImage, Platform: "linux/amd64",
		}}
		s.Types["BuildMods"] = &ir.TypeDef{Name: "BuildMods", TaskFamily: &ir.TaskFamilyDecl{
			Over: ir.TaskFamilyOver{Kind: "go-module"},
			Run:  []string{"go", "build", "./{unit.dir}"},
			Outputs: []ir.TaskOutput{
				{Name: "bin", Kind: ir.TaskOutputPaths, Paths: []string{"bin/{unit}"}},
				{Name: "ver", Kind: ir.TaskOutputValue},
			},
			Sections: map[string]map[string]any{cigen.GitHubRenderer: {"timeoutMinutes": 10}},
		}}
		s.Types["Bundle"] = &ir.TypeDef{Name: "Bundle", Owner: "tasks/bundle.ts", Task: &ir.TaskDecl{
			Run: []string{"scripts/bundle.sh"},
			Uses: []ir.TaskUse{
				{Family: "BuildMods", Output: "bin", By: "covering"},
				{Family: "BuildMods", Output: "ver"},
			},
		}}
		rep := verify(s)
		if len(rep.errs) != 2 {
			t.Fatalf("got %+v, want 2 errors when sections.github is only on family", rep.errs)
		}
	})

	t.Run("accepts supported GitHub family schema including pending family and unitSections", func(t *testing.T) {
		s := ir.NewSchema("repo-tasks", ir.SchemaKindTasks)
		s.Types["Repo"] = &ir.TypeDef{Name: "Repo", Tasks: &ir.TasksDecl{
			Image: taskImage, Platform: "linux/amd64",
			Sections: map[string]map[string]any{cigen.GitHubRenderer: githubFileSection(true)},
		}}
		s.Types["SchemaBuild"] = &ir.TypeDef{Name: "SchemaBuild", Task: &ir.TaskDecl{
			Run: []string{"superschematic", "build-all"},
			Outputs: []ir.TaskOutput{
				{Name: "generated", Kind: ir.TaskOutputPaths, Paths: []string{"dist"}, KeyBy: ir.TaskOutputKeyByContent},
				{Name: "ver", Kind: ir.TaskOutputValue},
			},
		}}
		s.Types["SdkBuild"] = &ir.TypeDef{Name: "SdkBuild", Task: &ir.TaskDecl{
			Run:     []string{"scripts/sdk.sh"},
			Uses:    []ir.TaskUse{{Task: "SchemaBuild", Output: "generated"}},
			Outputs: []ir.TaskOutput{{Name: "pkg", Kind: ir.TaskOutputPaths, Paths: []string{"sdk/dist"}}},
		}}
		s.Types["BuildMods"] = &ir.TypeDef{Name: "BuildMods", TaskFamily: &ir.TaskFamilyDecl{
			Over: ir.TaskFamilyOver{Kind: "go-module", AllowEmpty: true},
			Run:  []string{"go", "build", "./{unit.dir}"},
			Outputs: []ir.TaskOutput{
				{Name: "bin", Kind: ir.TaskOutputPaths, Paths: []string{"bin/{unit}"}},
				// Unused value output on a family is allowed as long as nothing uses it.
				{Name: "meta", Kind: ir.TaskOutputValue},
			},
			Sections: map[string]map[string]any{
				cigen.GitHubRenderer: {"if": "github.event_name == 'push'", "timeoutMinutes": 15},
			},
			UnitSections: map[string]map[string]map[string]any{
				"heavy-api": {cigen.GitHubRenderer: {"runsOn": "deploy-runner", "timeoutMinutes": 45}},
			},
		}}
		s.Types["TestMods"] = &ir.TypeDef{Name: "TestMods", TaskFamily: &ir.TaskFamilyDecl{
			Over:  ir.TaskFamilyOver{Kind: "go-module"},
			Run:   []string{"go", "test", "./{unit.dir}/..."},
			Uses:  []ir.TaskUse{{Family: "BuildMods", Output: "bin", By: "unit", Optional: true}},
			After: []ir.TaskFamilyAfter{{Family: "BuildMods", By: "unit"}},
		}}
		s.Types["IntegrationMods"] = &ir.TypeDef{Name: "IntegrationMods", TaskFamily: &ir.TaskFamilyDecl{
			Over: ir.TaskFamilyOver{Kind: "go-module"},
			Run:  []string{"scripts/integration.sh", "{unit}"},
			Uses: []ir.TaskUse{
				{Task: "SchemaBuild", Output: "generated"},
				{Task: "SchemaBuild", Output: "ver"},
				{Task: "SdkBuild", Output: "pkg"},
				{Family: "BuildMods", Output: "bin", By: "unit"},
			},
		}}
		s.Types["Bundle"] = &ir.TypeDef{Name: "Bundle", Task: &ir.TaskDecl{
			Run:   []string{"scripts/bundle.sh"},
			Uses:  []ir.TaskUse{{Family: "BuildMods", Output: "bin"}},
			After: []string{"TestMods"},
		}}
		s.Types["BenchMods"] = &ir.TypeDef{Name: "BenchMods", TaskFamily: &ir.TaskFamilyDecl{
			Over:     ir.TaskFamilyOver{Kind: "go-module"},
			Run:      []string{"scripts/bench.sh", "{unit}"},
			Hermetic: &no,
		}}
		if rep := verify(s); len(rep.errs) > 0 {
			t.Fatalf("supported GitHub family schema failed verification: %v", rep.messages())
		}
	})

	t.Run("refuses unitSections github.if on a family", func(t *testing.T) {
		s := ir.NewSchema("repo-tasks", ir.SchemaKindTasks)
		s.Types["Repo"] = &ir.TypeDef{Name: "Repo", Tasks: &ir.TasksDecl{
			Image: taskImage, Platform: "linux/amd64",
			Sections: map[string]map[string]any{cigen.GitHubRenderer: githubFileSection(false)},
		}}
		s.Types["BuildMods"] = &ir.TypeDef{Name: "BuildMods", Owner: "tasks/build.ts", TaskFamily: &ir.TaskFamilyDecl{
			Over: ir.TaskFamilyOver{Kind: "go-module"},
			Run:  []string{"go", "build", "./{unit.dir}"},
			UnitSections: map[string]map[string]map[string]any{
				"heavy-api": {cigen.GitHubRenderer: {"if": "github.event_name == 'push'"}},
			},
		}}
		rep := verify(s)
		if len(rep.errs) != 1 || rep.errs[0].file != "tasks/build.ts" ||
			!strings.Contains(rep.errs[0].msg, `unitSections["heavy-api"].github sets "if"`) {
			t.Fatalf("got %+v, want 1 unitSections github.if error on tasks/build.ts", rep.errs)
		}
	})
}

type familyWorkflow struct {
	Name string `yaml:"name"`
	Jobs map[string]struct {
		Name     string   `yaml:"name"`
		Needs    []string `yaml:"needs"`
		If       string   `yaml:"if"`
		Strategy *struct {
			FailFast *bool `yaml:"fail-fast"`
			Matrix   struct {
				Include string `yaml:"include"`
			} `yaml:"matrix"`
		} `yaml:"strategy"`
		RunsOn    string            `yaml:"runs-on"`
		Timeout   any               `yaml:"timeout-minutes"`
		Container string            `yaml:"container"`
		Outputs   map[string]string `yaml:"outputs"`
		Services  map[string]struct {
			Image string `yaml:"image"`
		} `yaml:"services"`
		Steps []struct {
			Name  string            `yaml:"name"`
			ID    string            `yaml:"id"`
			If    string            `yaml:"if"`
			Uses  string            `yaml:"uses"`
			Shell string            `yaml:"shell"`
			Run   string            `yaml:"run"`
			With  map[string]string `yaml:"with"`
			Env   map[string]string `yaml:"env"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

func sampleFamilyFile(t *testing.T, withReuse bool) *tasks.File {
	t.Helper()
	sec := func(v any) map[string]json.RawMessage {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return map[string]json.RawMessage{cigen.GitHubRenderer: data}
	}
	fileSec := map[string]any{
		"on": map[string]any{
			"pull_request": map[string]any{"branches": []string{"main"}},
			"push":         map[string]any{"branches": []string{"main"}},
		},
		"imageRepository": "ghcr.io/acme/ci",
	}
	if withReuse {
		fileSec["reuse"] = map[string]any{}
	}
	return &tasks.File{
		Version:  tasks.FileVersion,
		Image:    taskImage,
		Platform: "linux/amd64",
		Sections: sec(fileSec),
		Tasks: map[string]tasks.Task{
			"schema-build": {
				Run:      []string{"superschematic", "build-all", "schemas/services"},
				Hermetic: true,
				Outputs: []tasks.Output{
					{Name: "generated", Kind: tasks.OutputPaths, Paths: []string{"schemas/dist"}, KeyBy: tasks.OutputKeyByContent},
					{Name: "schema-version", Kind: tasks.OutputValue},
				},
			},
			"sdk-build": {
				Run:      []string{"scripts/build-sdk.sh"},
				Hermetic: true,
				Uses:     []tasks.Use{{Task: "schema-build", Output: "generated"}},
				Outputs:  []tasks.Output{{Name: "pkg", Kind: tasks.OutputPaths, Paths: []string{"sdk/dist"}}},
			},
			"bundle": {
				Run:      []string{"scripts/bundle.sh"},
				Hermetic: true,
				Uses:     []tasks.Use{{Family: "build-mods", Output: "bin"}},
				After:    []string{"test-mods"},
			},
		},
		Families: map[string]tasks.Family{
			"build-mods": {
				Over:     tasks.FamilyOver{Kind: "go-module", AllowEmpty: true},
				Run:      []string{"go", "build", "-o", "dist/bin-{unit}-out", "./{unit.dir}", "{unit.file}"},
				Hermetic: true,
				Env: map[string]string{
					"CGO_ENABLED": "0",
					"TARGET_PKG":  "pkg-{unit}",
					"UNIT_FILE":   "{unit.file}",
				},
				Outputs: []tasks.Output{
					{Name: "bin", Kind: tasks.OutputPaths, Paths: []string{"dist/bin-{unit}-out", "{unit.dir}/out/**/*.so"}},
				},
				Sections: sec(map[string]any{
					"if":             "github.event_name == 'push'",
					"timeoutMinutes": 15,
				}),
				UnitSections: map[string]map[string]json.RawMessage{
					"heavy-api": sec(map[string]any{
						"runsOn":         "deploy-runner",
						"timeoutMinutes": 45,
					}),
				},
			},
			"test-mods": {
				Over:     tasks.FamilyOver{Kind: "go-module"},
				Run:      []string{"go", "test", "./{unit.dir}/..."},
				Hermetic: true,
				Uses: []tasks.Use{
					{Family: "build-mods", Output: "bin", By: tasks.EdgeByUnit, Optional: true},
				},
				After: []tasks.FamilyAfter{
					{Family: "build-mods", By: tasks.EdgeByUnit},
				},
				Services: []tasks.Service{{Name: "postgres", Image: "docker.io/library/postgres@" + taskImage}},
				Platform: "linux/arm64",
				UnitSections: map[string]map[string]json.RawMessage{
					"slow-mod": sec(map[string]any{"timeoutMinutes": 60}),
				},
			},
			"integration-mods": {
				Over:     tasks.FamilyOver{Kind: "go-module"},
				Run:      []string{"scripts/integration.sh", "{unit}"},
				Hermetic: true,
				Uses: []tasks.Use{
					{Task: "schema-build", Output: "generated"},
					{Task: "schema-build", Output: "schema-version"},
					{Task: "sdk-build", Output: "pkg"},
					{Family: "build-mods", Output: "bin", By: tasks.EdgeByUnit},
				},
			},
			"bench-mods": {
				Over:     tasks.FamilyOver{Kind: "go-module"},
				Run:      []string{"scripts/bench.sh", "{unit}"},
				Hermetic: false,
				Uses:     []tasks.Use{{Family: "build-mods", Output: "bin"}},
			},
		},
	}
}

func checkAllStepShellSyntax(t *testing.T, wf familyWorkflow) {
	t.Helper()
	for id, job := range wf.Jobs {
		for _, s := range job.Steps {
			if s.Run == "" {
				continue
			}
			shell := "sh"
			if s.Shell != "" {
				shell = s.Shell
			}
			cmd := exec.Command(shell, "-n")
			cmd.Stdin = strings.NewReader(s.Run)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("job %s, step %q: %s -n failed: %v\n%s\nscript:\n%s", id, s.Name, shell, err, out, s.Run)
			}
		}
	}
}

func TestGitHubRendersTaskFamiliesWithoutReuse(t *testing.T) {
	got, err := renderReuse(t, sampleFamilyFile(t, false), "ci/tasks.json")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := renderReuse(t, sampleFamilyFile(t, false), "ci/tasks.json"); err != nil || !bytes.Equal(got, again) {
		t.Fatalf("two renders differ: %v", err)
	}

	var wf familyWorkflow
	if err := yaml.Unmarshal(got, &wf); err != nil {
		t.Fatalf("invalid YAML: %v\n%s", err, got)
	}
	if len(wf.Jobs) != 8 {
		t.Fatalf("got %d jobs, want 8 (plan + 3 tasks + 4 families)", len(wf.Jobs))
	}

	// Plan job runs even without reuse, passing --matrix --max-matrix 256 alone.
	plan := wf.Jobs["plan"]
	if len(plan.Steps) != 2 || plan.Steps[1].ID != "keys" {
		t.Fatalf("plan.steps = %+v", plan.Steps)
	}
	planRun := plan.Steps[1].Run
	if !strings.Contains(planRun, `superschematic tasks plan HEAD --file ci/tasks.json --matrix --max-matrix 256 >> "$GITHUB_OUTPUT"`) {
		t.Errorf("plan step missing matrix invocation:\n%s", planRun)
	}
	for _, forbidden := range []string{"--keys", "--pre-keys", "--base"} {
		if strings.Contains(planRun, forbidden) {
			t.Errorf("non-reuse plan step unexpectedly contains %q:\n%s", forbidden, planRun)
		}
	}
	wantPlanOuts := []string{"bench-mods", "build-mods", "integration-mods", "test-mods"}
	if len(plan.Outputs) != len(wantPlanOuts) {
		t.Fatalf("plan.outputs = %v, want %v", plan.Outputs, wantPlanOuts)
	}
	for _, f := range wantPlanOuts {
		if plan.Outputs[f] != "${{ steps.keys.outputs."+f+" }}" {
			t.Errorf("plan.outputs[%q] = %q", f, plan.Outputs[f])
		}
	}

	// Zero reuse/cache constructs anywhere in a non-reuse workflow.
	for _, forbidden := range []string{"actions/cache", "TASK_KEY", "TASK_PASS", "_digest_", "_key"} {
		if strings.Contains(string(got), forbidden) {
			t.Errorf("non-reuse workflow unexpectedly contains %q", forbidden)
		}
	}

	// build-mods: combined if, dynamic runs-on and timeout-minutes (with family default 15), safe quoting.
	bm := wf.Jobs["build-mods"]
	if bm.Name != "${{ matrix.name }}" {
		t.Errorf("build-mods.name = %q", bm.Name)
	}
	if strings.Join(bm.Needs, ",") != "plan" {
		t.Errorf("build-mods.needs = %v", bm.Needs)
	}
	if bm.If != "(needs.plan.outputs.build-mods != '[]') && (github.event_name == 'push')" {
		t.Errorf("build-mods.if = %q", bm.If)
	}
	if bm.Strategy == nil || bm.Strategy.FailFast == nil || *bm.Strategy.FailFast != false ||
		bm.Strategy.Matrix.Include != "${{ fromJSON(needs.plan.outputs.build-mods) }}" {
		t.Errorf("build-mods.strategy = %+v", bm.Strategy)
	}
	if bm.RunsOn != "${{ matrix.sections.github.runsOn || 'ubuntu-latest' }}" {
		t.Errorf("build-mods.runs-on = %q", bm.RunsOn)
	}
	if bm.Timeout != "${{ matrix.sections.github.timeoutMinutes || 15 }}" {
		t.Errorf("build-mods.timeout-minutes = %v", bm.Timeout)
	}
	for _, s := range bm.Steps {
		switch s.Name {
		case "Run":
			wantRun := `go build -o 'dist/bin-'"$UNIT"'-out' './'"$UNIT_DIR" "$UNIT_FILE"`
			if s.Run != wantRun {
				t.Errorf("build-mods Run = %q, want %q", s.Run, wantRun)
			}
			if s.Env["UNIT"] != "${{ matrix.unit }}" ||
				s.Env["UNIT_DIR"] != "${{ matrix.dir }}" ||
				s.Env["UNIT_FILE"] != "${{ matrix.file }}" ||
				s.Env["TARGET_PKG"] != "pkg-${{ matrix.unit }}" ||
				s.Env["CGO_ENABLED"] != "0" {
				t.Errorf("build-mods Run env = %v", s.Env)
			}
		case "Pack bin":
			if s.Shell != "bash" ||
				!strings.Contains(s.Run, `tar -cf "$TASK_ARTIFACTS/bin.tar" -- dist/bin-"$UNIT"-out "$UNIT_DIR"/out/**/*.so`) ||
				s.Env["UNIT"] != "${{ matrix.unit }}" ||
				s.Env["UNIT_DIR"] != "${{ matrix.dir }}" {
				t.Errorf("build-mods Pack bin = %+v", s)
			}
		case "Upload bin":
			if s.With["name"] != "${{ matrix.name }}.bin" ||
				s.With["path"] != "${{ env.TASK_ARTIFACTS }}/bin.tar" ||
				s.With["if-no-files-found"] != "error" {
				t.Errorf("build-mods Upload bin = %+v", s)
			}
		}
	}

	// test-mods: static arm64 runner, dynamic timeout falling back to 360, optional per-unit download via pattern.
	tm := wf.Jobs["test-mods"]
	if strings.Join(tm.Needs, ",") != "build-mods,plan" {
		t.Errorf("test-mods.needs = %v", tm.Needs)
	}
	if tm.If != "needs.plan.outputs.test-mods != '[]'" {
		t.Errorf("test-mods.if = %q", tm.If)
	}
	if tm.RunsOn != "ubuntu-24.04-arm" {
		t.Errorf("test-mods.runs-on = %q", tm.RunsOn)
	}
	if tm.Timeout != "${{ matrix.sections.github.timeoutMinutes || 360 }}" {
		t.Errorf("test-mods.timeout-minutes = %v", tm.Timeout)
	}
	if tm.Services["postgres"].Image != "docker.io/library/postgres@"+taskImage {
		t.Errorf("test-mods.services = %v", tm.Services)
	}
	foundOptDL := false
	for _, s := range tm.Steps {
		if s.Name == "Download bin of build-mods" {
			foundOptDL = true
			if s.With["pattern"] != "build-mods-${{ matrix.unit }}.bin" || s.With["name"] != "" {
				t.Errorf("optional per-unit download = %+v", s)
			}
		}
	}
	if !foundOptDL {
		t.Error("test-mods missing Download bin of build-mods step")
	}

	// integration-mods: required per-unit download via name + regular task paths & value uses.
	im := wf.Jobs["integration-mods"]
	if strings.Join(im.Needs, ",") != "build-mods,plan,schema-build,sdk-build" {
		t.Errorf("integration-mods.needs = %v", im.Needs)
	}
	foundReqDL := false
	for _, s := range im.Steps {
		if s.Name == "Download bin of build-mods" {
			foundReqDL = true
			if s.With["name"] != "build-mods-${{ matrix.unit }}.bin" {
				t.Errorf("required per-unit download = %+v", s)
			}
		}
	}
	if !foundReqDL {
		t.Error("integration-mods missing required per-unit Download step")
	}

	// bundle (regular task): needs build-mods + test-mods, downloads whole-family via pattern.
	bundle := wf.Jobs["bundle"]
	if strings.Join(bundle.Needs, ",") != "build-mods,test-mods" {
		t.Errorf("bundle.needs = %v", bundle.Needs)
	}
	foundWholeDL := false
	for _, s := range bundle.Steps {
		if s.Name == "Download bin of build-mods" {
			foundWholeDL = true
			if s.With["pattern"] != "build-mods-*.bin" || s.With["path"] != "${{ env.TASK_ARTIFACTS }}/build-mods.bin" {
				t.Errorf("bundle whole-family download = %+v", s)
			}
		}
	}
	if !foundWholeDL {
		t.Error("bundle missing whole-family Download step")
	}

	checkAllStepShellSyntax(t, wf)
	wfPath := filepath.Join(t.TempDir(), "repo-tasks.yml")
	if err := os.WriteFile(wfPath, got, 0o644); err != nil {
		t.Fatal(err)
	}
	lint(t, wfPath)
}

func TestGitHubRendersTaskFamiliesWithReuse(t *testing.T) {
	got, err := renderReuse(t, sampleFamilyFile(t, true), "ci/tasks.json")
	if err != nil {
		t.Fatal(err)
	}
	var wf familyWorkflow
	if err := yaml.Unmarshal(got, &wf); err != nil {
		t.Fatalf("invalid YAML: %v\n%s", err, got)
	}

	// Plan job combines --keys --pre-keys --matrix --max-matrix 256 in ONE invocation.
	plan := wf.Jobs["plan"]
	if plan.Steps[0].With["fetch-depth"] != "2" {
		t.Errorf("plan checkout = %+v", plan.Steps[0])
	}
	planRun := plan.Steps[1].Run
	for _, want := range []string{
		`superschematic tasks plan HEAD --file ci/tasks.json --base 'HEAD^1' --keys --pre-keys --matrix --max-matrix 256 >> "$GITHUB_OUTPUT"`,
		`superschematic tasks plan HEAD --file ci/tasks.json --keys --pre-keys --matrix --max-matrix 256 >> "$GITHUB_OUTPUT"`,
	} {
		if !strings.Contains(planRun, want) {
			t.Errorf("plan step missing %q:\n%s", want, planRun)
		}
	}
	wantPlanOutputs := map[string]string{
		"bench-mods":       "${{ steps.keys.outputs.bench-mods }}",
		"build-mods":       "${{ steps.keys.outputs.build-mods }}",
		"bundle":           "${{ steps.keys.outputs.bundle }}",
		"integration-mods": "${{ steps.keys.outputs.integration-mods }}",
		"pre_sdk-build":    "${{ steps.keys.outputs.pre_sdk-build }}",
		"schema-build":     "${{ steps.keys.outputs.schema-build }}",
		"test-mods":        "${{ steps.keys.outputs.test-mods }}",
	}
	if len(plan.Outputs) != len(wantPlanOutputs) {
		t.Fatalf("plan.outputs = %v, want %v", plan.Outputs, wantPlanOutputs)
	}
	for k, v := range wantPlanOutputs {
		if plan.Outputs[k] != v {
			t.Errorf("plan.outputs[%q] = %q, want %q", k, plan.Outputs[k], v)
		}
	}

	const missed = "steps.pass.outputs.cache-hit != 'true'"

	// sdk-build MUST publish _key because pending family integration-mods awaits it!
	if wf.Jobs["sdk-build"].Outputs["_key"] != "${{ steps.outputs.outputs._key }}" {
		t.Errorf("sdk-build.outputs = %v, want _key published for pending family", wf.Jobs["sdk-build"].Outputs)
	}

	// build-mods (ready hermetic family): TASK_KEY from matrix.key, cache key uses matrix.name, upload unconditional from TASK_PASS.
	bm := wf.Jobs["build-mods"]
	if bm.Steps[0].Name != "Name the task's directories" || bm.Steps[0].Env["TASK_KEY"] != "${{ matrix.key }}" {
		t.Errorf("build-mods step 0 = %+v", bm.Steps[0])
	}
	wantCacheKey := "tasks-v2-repo-tasks-${{ matrix.name }}-${{ env.TASK_KEY }}"
	if bm.Steps[1].With["key"] != wantCacheKey || !strings.HasPrefix(bm.Steps[1].Uses, "actions/cache/restore@") {
		t.Errorf("build-mods restore step = %+v", bm.Steps[1])
	}
	foundSave, foundUpload := false, false
	for _, s := range bm.Steps {
		switch s.Name {
		case "Keep the pass under the task's key":
			foundSave = true
			if s.If != missed || s.With["key"] != wantCacheKey {
				t.Errorf("build-mods save step = %+v", s)
			}
		case "Upload bin":
			foundUpload = true
			if s.If != "" || s.With["name"] != "${{ matrix.name }}.bin" || s.With["path"] != "${{ env.TASK_PASS }}/bin.tar" {
				t.Errorf("build-mods upload step = %+v", s)
			}
		}
	}
	if !foundSave || !foundUpload {
		t.Errorf("build-mods foundSave=%v foundUpload=%v", foundSave, foundUpload)
	}

	// integration-mods (pending hermetic family): Complete the task's key from matrix.preKey + schema-build._digest_generated + sdk-build._key.
	im := wf.Jobs["integration-mods"]
	if im.Steps[0].Name != "Complete the task's key" ||
		im.Steps[0].Env["PRE_KEY"] != "${{ matrix.preKey }}" ||
		im.Steps[0].Env["AWAIT_1"] != "${{ needs.schema-build.outputs._digest_generated }}" ||
		im.Steps[0].Env["AWAIT_2"] != "${{ needs.sdk-build.outputs._key }}" {
		t.Errorf("integration-mods step 0 = %+v", im.Steps[0])
	}
	if im.Steps[1].With["key"] != wantCacheKey {
		t.Errorf("integration-mods cache restore key = %q, want %q", im.Steps[1].With["key"], wantCacheKey)
	}

	// bench-mods (non-hermetic family under reuse): no cache or TASK_KEY steps.
	for _, s := range wf.Jobs["bench-mods"].Steps {
		if s.If != "" || strings.Contains(s.Uses, "actions/cache") || strings.Contains(s.Run, "TASK_KEY") {
			t.Errorf("bench-mods unexpectedly has reuse logic in step %q: %+v", s.Name, s)
		}
	}

	// bundle (ready regular task using ready family): needs plan + build-mods + test-mods.
	if strings.Join(wf.Jobs["bundle"].Needs, ",") != "build-mods,plan,test-mods" {
		t.Errorf("bundle.needs = %v", wf.Jobs["bundle"].Needs)
	}

	checkAllStepShellSyntax(t, wf)
	wfPath := filepath.Join(t.TempDir(), "repo-tasks-families-reuse.yml")
	if err := os.WriteFile(wfPath, got, 0o644); err != nil {
		t.Fatal(err)
	}
	lint(t, wfPath)

	// Family-only file under reuse (0 regular tasks): omits --keys and --pre-keys, still uses --base on PR.
	famOnly := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    taskImage,
		Platform: "linux/amd64",
		Sections: map[string]json.RawMessage{
			cigen.GitHubRenderer: json.RawMessage(`{"on":{"push":{}},"imageRepository":"ghcr.io/acme/ci","reuse":{}}`),
		},
		Tasks: map[string]tasks.Task{},
		Families: map[string]tasks.Family{
			"plan": {
				Over:     tasks.FamilyOver{Kind: "go-module"},
				Run:      []string{"go", "test", "./{unit.dir}/..."},
				Hermetic: true,
			},
		},
	}
	gotFamOnly, err := renderReuse(t, famOnly, "ci/tasks.json")
	if err != nil {
		t.Fatal(err)
	}
	var wfFamOnly familyWorkflow
	if err := yaml.Unmarshal(gotFamOnly, &wfFamOnly); err != nil {
		t.Fatal(err)
	}
	// Family named "plan" forces plan job id to "plan-2".
	planner, ok := wfFamOnly.Jobs["plan-2"]
	if !ok {
		t.Fatalf("expected plan-2 job when family is named plan, got jobs %v", wfFamOnly.Jobs)
	}
	if !strings.Contains(planner.Steps[1].Run, `superschematic tasks plan HEAD --file ci/tasks.json --base 'HEAD^1' --matrix --max-matrix 256 >> "$GITHUB_OUTPUT"`) ||
		strings.Contains(planner.Steps[1].Run, "--keys") ||
		strings.Contains(planner.Steps[1].Run, "--pre-keys") {
		t.Errorf("family-only plan script = %s", planner.Steps[1].Run)
	}
	famPlan := wfFamOnly.Jobs["plan"]
	if strings.Join(famPlan.Needs, ",") != "plan-2" || famPlan.If != "needs.plan-2.outputs.plan != '[]'" {
		t.Errorf("family named plan = %+v", famPlan)
	}
	checkAllStepShellSyntax(t, wfFamOnly)
	famOnlyPath := filepath.Join(t.TempDir(), "fam-only.yml")
	if err := os.WriteFile(famOnlyPath, gotFamOnly, 0o644); err != nil {
		t.Fatal(err)
	}
	lint(t, famOnlyPath)

	// Custom reuse command + non-GitHub unitSections do not trigger dynamic runs-on/timeout-minutes.
	customFile := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    taskImage,
		Platform: "linux/amd64",
		Sections: map[string]json.RawMessage{
			cigen.GitHubRenderer: json.RawMessage(`{"on":{"push":{}},"imageRepository":"ghcr.io/acme/ci","reuse":{"command":["acme-cli","--flag"]}}`),
		},
		Tasks: map[string]tasks.Task{
			"lint": {Run: []string{"true"}, Hermetic: true},
		},
		Families: map[string]tasks.Family{
			"check-mods": {
				Over:     tasks.FamilyOver{Kind: "go-module"},
				Run:      []string{"go", "vet", "./{unit.dir}/..."},
				Hermetic: true,
				UnitSections: map[string]map[string]json.RawMessage{
					"api": {"forge": json.RawMessage(`{"tier":"nightly"}`)},
				},
			},
		},
	}
	gotCustom, err := renderReuse(t, customFile, "ci/tasks.json")
	if err != nil {
		t.Fatal(err)
	}
	var wfCustom familyWorkflow
	if err := yaml.Unmarshal(gotCustom, &wfCustom); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(wfCustom.Jobs["plan"].Steps[1].Run, `acme-cli --flag tasks plan HEAD --file ci/tasks.json --keys --matrix --max-matrix 256 >> "$GITHUB_OUTPUT"`) {
		t.Errorf("custom command plan script = %s", wfCustom.Jobs["plan"].Steps[1].Run)
	}
	if cm := wfCustom.Jobs["check-mods"]; cm.RunsOn != "ubuntu-latest" || cm.Timeout != nil {
		t.Errorf("non-GitHub unitSections should keep static runs-on and omit timeout-minutes; got runs-on=%q timeout=%v", cm.RunsOn, cm.Timeout)
	}
	checkAllStepShellSyntax(t, wfCustom)
	customPath := filepath.Join(t.TempDir(), "custom.yml")
	if err := os.WriteFile(customPath, gotCustom, 0o644); err != nil {
		t.Fatal(err)
	}
	lint(t, customPath)
}

func TestGitHubRefusesUnsupportedTaskFamilies(t *testing.T) {
	baseFile := func(withReuse bool) *tasks.File {
		sec := `{"on":{"push":{}},"imageRepository":"ghcr.io/acme/ci"}`
		if withReuse {
			sec = `{"on":{"push":{}},"imageRepository":"ghcr.io/acme/ci","reuse":{}}`
		}
		return &tasks.File{
			Version:  tasks.FileVersion,
			Image:    taskImage,
			Platform: "linux/amd64",
			Sections: map[string]json.RawMessage{cigen.GitHubRenderer: json.RawMessage(sec)},
			Tasks:    map[string]tasks.Task{},
			Families: map[string]tasks.Family{
				"build-mods": {
					Over:     tasks.FamilyOver{Kind: "go-module"},
					Run:      []string{"go", "build", "./{unit.dir}"},
					Hermetic: true,
					Outputs:  []tasks.Output{{Name: "bin", Kind: tasks.OutputPaths, Paths: []string{"bin/{unit}"}}},
				},
			},
		}
	}

	for name, tc := range map[string]struct {
		withReuse bool
		taskFile  string
		mutate    func(*tasks.File)
		want      string
	}{
		"family keyBy content under reuse": {
			withReuse: true, taskFile: "ci/tasks.json",
			mutate: func(f *tasks.File) {
				fam := f.Families["build-mods"]
				fam.Outputs[0].KeyBy = tasks.OutputKeyByContent
				f.Families["build-mods"] = fam
			},
			want: "_digest_bin",
		},
		"pending family used by key under reuse": {
			withReuse: true, taskFile: "ci/tasks.json",
			mutate: func(f *tasks.File) {
				f.Tasks["gen"] = tasks.Task{
					Run:      []string{"true"},
					Hermetic: true,
					Outputs:  []tasks.Output{{Name: "out", Kind: tasks.OutputPaths, Paths: []string{"out"}, KeyBy: tasks.OutputKeyByContent}},
				}
				fam := f.Families["build-mods"]
				fam.Uses = []tasks.Use{{Task: "gen", Output: "out"}}
				f.Families["build-mods"] = fam
				f.Tasks["bundle"] = tasks.Task{
					Run:      []string{"true"},
					Hermetic: true,
					Uses:     []tasks.Use{{Family: "build-mods", Output: "bin"}},
				}
			},
			want: "_key",
		},
		"by covering over paths output": {
			withReuse: false, taskFile: "ci/tasks.json",
			mutate: func(f *tasks.File) {
				f.Tasks["bundle"] = tasks.Task{
					Run:      []string{"true"},
					Hermetic: true,
					Uses:     []tasks.Use{{Family: "build-mods", Output: "bin", By: tasks.EdgeByCovering}},
				}
			},
			want: `by "covering"`,
		},
		"by package over schema output": {
			withReuse: false, taskFile: "ci/tasks.json",
			mutate: func(f *tasks.File) {
				f.Families["schemas"] = tasks.Family{
					Over: tasks.FamilyOver{Kind: tasks.InputSchema},
					Run:  []string{"build"}, Hermetic: true,
					Outputs: []tasks.Output{{Name: "generated", Kind: tasks.OutputPaths, Paths: []string{"dist/{unit}"}, KeyBy: tasks.OutputKeyByContent}},
				}
				f.Tasks["bundle"] = tasks.Task{
					Run: []string{"true"}, Hermetic: true,
					Uses: []tasks.Use{{Family: "schemas", Output: "generated", By: tasks.EdgeByPackage}},
				}
			},
			want: `by "package"`,
		},
		"uses family value output": {
			withReuse: false, taskFile: "ci/tasks.json",
			mutate: func(f *tasks.File) {
				fam := f.Families["build-mods"]
				fam.Outputs = append(fam.Outputs, tasks.Output{Name: "ver", Kind: tasks.OutputValue})
				f.Families["build-mods"] = fam
				f.Tasks["bundle"] = tasks.Task{
					Run:      []string{"true"},
					Hermetic: true,
					Uses:     []tasks.Use{{Family: "build-mods", Output: "ver"}},
				}
			},
			want: "value output ver",
		},
		"uses family image output": {
			withReuse: false, taskFile: "ci/tasks.json",
			mutate: func(f *tasks.File) {
				fam := f.Families["build-mods"]
				fam.Outputs = append(fam.Outputs, tasks.Output{Name: "img", Kind: tasks.OutputImage})
				f.Families["build-mods"] = fam
				f.Families["deploy-mods"] = tasks.Family{
					Over:     tasks.FamilyOver{Kind: "go-module"},
					Run:      []string{"true"},
					Hermetic: false,
					Uses:     []tasks.Use{{Family: "build-mods", Output: "img", By: tasks.EdgeByUnit}},
				}
			},
			want: "image output img",
		},
		"no committed task file for non-reuse family": {
			withReuse: false, taskFile: "",
			mutate: func(*tasks.File) {},
			want:   "outputs.tasks.install",
		},
		"no image for non-reuse family": {
			withReuse: false, taskFile: "ci/tasks.json",
			mutate: func(f *tasks.File) { f.Image = "" },
			want:   "give @tasks an image",
		},
		"expression in family run": {
			withReuse: false, taskFile: "ci/tasks.json",
			mutate: func(f *tasks.File) {
				fam := f.Families["build-mods"]
				fam.Run = []string{"echo", "${{ secrets.TOKEN }}"}
				f.Families["build-mods"] = fam
			},
			want: "GitHub would read the ${{ }}",
		},
		"expression in family env": {
			withReuse: false, taskFile: "ci/tasks.json",
			mutate: func(f *tasks.File) {
				fam := f.Families["build-mods"]
				fam.Env = map[string]string{"TOK": "${{ secrets.TOKEN }}"}
				f.Families["build-mods"] = fam
			},
			want: "GitHub would read the ${{ }}",
		},
		"reserved TASK_KEY in family env": {
			withReuse: false, taskFile: "ci/tasks.json",
			mutate: func(f *tasks.File) {
				fam := f.Families["build-mods"]
				fam.Env = map[string]string{"TASK_KEY": "x"}
				f.Families["build-mods"] = fam
			},
			want: "its env sets TASK_KEY",
		},
		"unknown field in family unitSections": {
			withReuse: false, taskFile: "ci/tasks.json",
			mutate: func(f *tasks.File) {
				fam := f.Families["build-mods"]
				fam.UnitSections = map[string]map[string]json.RawMessage{
					"api": {cigen.GitHubRenderer: json.RawMessage(`{"bogus":1}`)},
				}
				f.Families["build-mods"] = fam
			},
			want: `unknown field "bogus"`,
		},
		"unitSections github.if on family": {
			withReuse: false, taskFile: "ci/tasks.json",
			mutate: func(f *tasks.File) {
				fam := f.Families["build-mods"]
				fam.UnitSections = map[string]map[string]json.RawMessage{
					"api": {cigen.GitHubRenderer: json.RawMessage(`{"if":"github.event_name == 'push'"}`)},
				}
				f.Families["build-mods"] = fam
			},
			want: `unitSections["api"].github sets "if"`,
		},
		"regular task uses by unit": {
			withReuse: false, taskFile: "ci/tasks.json",
			mutate: func(f *tasks.File) {
				f.Tasks["bundle"] = tasks.Task{
					Run:      []string{"true"},
					Hermetic: true,
					Uses:     []tasks.Use{{Family: "build-mods", Output: "bin", By: tasks.EdgeByUnit}},
				}
			},
			want: `only a task family may use`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := baseFile(tc.withReuse)
			tc.mutate(f)
			_, err := renderReuse(t, f, tc.taskFile)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestGitHubTaskFamilyScriptExecution(t *testing.T) {
	pathEnv := ensureSHA256SumPath(t)

	t.Run("placeholder quoting blocks shell injection and preserves colliding env", func(t *testing.T) {
		sec := json.RawMessage(`{"on":{"push":{}},"imageRepository":"ghcr.io/acme/ci"}`)
		file := &tasks.File{
			Version:  tasks.FileVersion,
			Image:    taskImage,
			Platform: "linux/amd64",
			Sections: map[string]json.RawMessage{cigen.GitHubRenderer: sec},
			Tasks:    map[string]tasks.Task{},
			Families: map[string]tasks.Family{
				"probe": {
					Over:     tasks.FamilyOver{Kind: "go-module"},
					Run:      []string{"sh", "-c", `printf '%s|%s|%s|%s\n' "$1" "$2" "$3" "$UNIT_DIR"`, "_", "foo-{unit}-bar", "./{unit.dir}/...", "{unit.file}"},
					Env:      map[string]string{"UNIT_DIR": "custom-{unit}"},
					Hermetic: true,
				},
			},
		}
		got, err := renderReuse(t, file, "ci/tasks.json")
		if err != nil {
			t.Fatal(err)
		}
		var wf familyWorkflow
		if err := yaml.Unmarshal(got, &wf); err != nil {
			t.Fatal(err)
		}
		var runScript string
		for _, s := range wf.Jobs["probe"].Steps {
			if s.Name == "Run" {
				runScript = s.Run
			}
		}
		if runScript == "" {
			t.Fatal("missing Run step")
		}
		dir := t.TempDir()
		hostileUnit := `a b; $(touch pwned) ` + "`touch pwned2`" + ` 'q' "dq" *`
		hostileDir := `dir with 'spaces'/$(touch pwned3)`
		hostileFile := `file;touch pwned4`
		cmd := exec.Command("sh", "-e", "-c", runScript)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"UNIT="+hostileUnit,
			"UNIT_DIR="+hostileDir,
			"UNIT_FILE="+hostileFile,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Run script failed: %v\n%s\nscript: %s", err, out, runScript)
		}
		want := fmt.Sprintf("foo-%s-bar|./%s/...|%s|custom-%s\n", hostileUnit, hostileDir, hostileFile, hostileUnit)
		if string(out) != want {
			t.Errorf("Run output =\n  %q\nwant:\n  %q", string(out), want)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Errorf("shell injection created unexpected files in %s: %v", dir, entries)
		}
	})

	t.Run("whole-family unpack and pending family CompleteKey parity", func(t *testing.T) {
		got, err := renderReuse(t, sampleFamilyFile(t, true), "ci/tasks.json")
		if err != nil {
			t.Fatal(err)
		}
		var wf familyWorkflow
		if err := yaml.Unmarshal(got, &wf); err != nil {
			t.Fatal(err)
		}

		// Execute integration-mods Complete the task's key and check parity with tasks.CompleteKey.
		step0 := wf.Jobs["integration-mods"].Steps[0]
		preKey := strings.Repeat("aa", 32)
		genDigest := strings.Repeat("bb", 32)
		sdkKey := strings.Repeat("cc", 32)
		wantKey, err := tasks.CompleteKey(preKey, []tasks.AwaitedValue{
			{Task: "schema-build", Output: "generated", By: tasks.AwaitByContent, Value: genDigest},
			{Task: "sdk-build", Output: "pkg", By: tasks.AwaitByKey, Value: sdkKey},
		})
		if err != nil {
			t.Fatal(err)
		}
		ghEnv := filepath.Join(t.TempDir(), "github_env")
		cmd := exec.Command("sh", "-e", "-c", step0.Run)
		cmd.Env = append(os.Environ(),
			"PATH="+pathEnv,
			"RUNNER_TEMP="+t.TempDir(),
			"GITHUB_ENV="+ghEnv,
			"PRE_KEY="+preKey,
			"AWAIT_1="+genDigest,
			"AWAIT_2="+sdkKey,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("Complete the task's key failed: %v\n%s", err, out)
		}
		envBytes, err := os.ReadFile(ghEnv)
		if err != nil {
			t.Fatal(err)
		}
		if kv := parseKeyValues(t, string(envBytes)); kv["TASK_KEY"] != wantKey {
			t.Errorf("completed family TASK_KEY = %s, want %s", kv["TASK_KEY"], wantKey)
		}

		// Execute bundle's whole-family unpack step: succeeds when empty and unpacks all member archives.
		var placeScript string
		for _, s := range wf.Jobs["bundle"].Steps {
			if s.Name == "Put what the task uses in place" {
				placeScript = s.Run
			}
		}
		if placeScript == "" {
			t.Fatal("bundle missing place step")
		}
		// Empty/missing artifacts directory (e.g. allowEmpty family with 0 units) succeeds cleanly.
		workEmpty := t.TempDir()
		cmdEmpty := exec.Command("sh", "-e", "-c", placeScript)
		cmdEmpty.Dir = workEmpty
		cmdEmpty.Env = append(os.Environ(), "TASK_ARTIFACTS="+t.TempDir())
		if out, err := cmdEmpty.CombinedOutput(); err != nil {
			t.Fatalf("empty whole-family unpack failed: %v\n%s", err, out)
		}

		// With two member archives, both extract cleanly.
		artRoot := t.TempDir()
		src := t.TempDir()
		for _, unit := range []string{"alpha", "beta"} {
			if err := os.MkdirAll(filepath.Join(src, "dist"), 0o755); err != nil {
				t.Fatal(err)
			}
			f := filepath.Join("dist", "bin-"+unit+"-out")
			if err := os.WriteFile(filepath.Join(src, f), []byte("payload-"+unit), 0o644); err != nil {
				t.Fatal(err)
			}
			memberDir := filepath.Join(artRoot, "build-mods.bin", "build-mods-"+unit+".bin")
			if err := os.MkdirAll(memberDir, 0o755); err != nil {
				t.Fatal(err)
			}
			tarCmd := exec.Command("tar", "-cf", filepath.Join(memberDir, "bin.tar"), "--", f)
			tarCmd.Dir = src
			if out, err := tarCmd.CombinedOutput(); err != nil {
				t.Fatalf("tar create failed: %v\n%s", err, out)
			}
		}
		work := t.TempDir()
		cmdUnpack := exec.Command("sh", "-e", "-c", placeScript)
		cmdUnpack.Dir = work
		cmdUnpack.Env = append(os.Environ(), "TASK_ARTIFACTS="+artRoot)
		if out, err := cmdUnpack.CombinedOutput(); err != nil {
			t.Fatalf("whole-family unpack failed: %v\n%s", err, out)
		}
		for _, unit := range []string{"alpha", "beta"} {
			data, err := os.ReadFile(filepath.Join(work, "dist", "bin-"+unit+"-out"))
			if err != nil || string(data) != "payload-"+unit {
				t.Errorf("unpacked %s = %q (err=%v)", unit, string(data), err)
			}
		}
	})

	t.Run("Pack step with placeholders archives expected files", func(t *testing.T) {
		sec := json.RawMessage(`{"on":{"push":{}},"imageRepository":"ghcr.io/acme/ci"}`)
		file := &tasks.File{
			Version:  tasks.FileVersion,
			Image:    taskImage,
			Platform: "linux/amd64",
			Sections: map[string]json.RawMessage{cigen.GitHubRenderer: sec},
			Tasks:    map[string]tasks.Task{},
			Families: map[string]tasks.Family{
				"pack-mods": {
					Over:     tasks.FamilyOver{Kind: "go-module"},
					Run:      []string{"true"},
					Hermetic: true,
					Outputs: []tasks.Output{
						{Name: "bin", Kind: tasks.OutputPaths, Paths: []string{"dist/bin-{unit}-out", "{unit.dir}/out/*.txt"}},
					},
				},
			},
		}
		got, err := renderReuse(t, file, "ci/tasks.json")
		if err != nil {
			t.Fatal(err)
		}
		var wf familyWorkflow
		if err := yaml.Unmarshal(got, &wf); err != nil {
			t.Fatal(err)
		}
		var packScript string
		for _, s := range wf.Jobs["pack-mods"].Steps {
			if s.Name == "Pack bin" {
				packScript = s.Run
			}
		}
		if packScript == "" {
			t.Fatal("missing Pack bin step")
		}
		// Strip globstar if local bash < 4 so the placeholder tar execution runs everywhere.
		if err := exec.Command("bash", "-c", "shopt -s globstar").Run(); err != nil {
			packScript = strings.Replace(packScript, "shopt -s globstar nullglob dotglob", "shopt -s nullglob dotglob", 1)
		}
		work := t.TempDir()
		artDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(work, "dist"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(work, "go", "shop-api", "out"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, "dist", "bin-shop-api-out"), []byte("bin"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, "go", "shop-api", "out", "meta.txt"), []byte("meta"), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-e", "-c", packScript)
		cmd.Dir = work
		cmd.Env = append(os.Environ(),
			"TASK_ARTIFACTS="+artDir,
			"UNIT=shop-api",
			"UNIT_DIR=go/shop-api",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("Pack bin failed: %v\n%s", err, out)
		}
		listCmd := exec.Command("tar", "-tf", filepath.Join(artDir, "bin.tar"))
		out, err := listCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tar -tf failed: %v\n%s", err, out)
		}
		listing := string(out)
		if !strings.Contains(listing, "dist/bin-shop-api-out") || !strings.Contains(listing, "go/shop-api/out/meta.txt") {
			t.Errorf("archive listing = %q", listing)
		}
	})
}

func TestGitHubTasksFamilyUnitOverrides(t *testing.T) {
	// unitOverrides with inputs and sections (runsOn/timeoutMinutes) renders cleanly.
	file := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918",
		Platform: "linux/amd64",
		Sections: map[string]json.RawMessage{
			"github": json.RawMessage(`{"on":{"push":{}},"imageRepository":"ghcr.io/acme/ci"}`),
		},
		Tasks: map[string]tasks.Task{},
		Families: map[string]tasks.Family{
			"go-test": {
				Over:     tasks.FamilyOver{Kind: "go-module", Spec: json.RawMessage(`{"dir":"go"}`)},
				Run:      []string{"go", "test", "./..."},
				Hermetic: true,
				UnitOverrides: map[string]tasks.FamilyUnitOverride{
					"api": {
						Inputs:   []tasks.Input{{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["testdata"]}`)}},
						Sections: map[string]json.RawMessage{"github": json.RawMessage(`{"runsOn":"ubuntu-24.04-8core","timeoutMinutes":45}`)},
					},
				},
			},
		},
	}
	wfBytes, err := renderReuse(t, file, "ci/tasks.json")
	if err != nil {
		t.Fatalf("renderReuse: %v", err)
	}
	wf := string(wfBytes)
	if !strings.Contains(wf, "matrix.sections.github.runsOn") || !strings.Contains(wf, "matrix.sections.github.timeoutMinutes") {
		t.Errorf("expected dynamic runs-on and timeout-minutes from unitOverrides.sections:\n%s", wf)
	}

	// unitOverrides varying run under sections.github is refused.
	badRun := *file
	badRun.Families = map[string]tasks.Family{
		"go-test": {
			Over:     tasks.FamilyOver{Kind: "go-module", Spec: json.RawMessage(`{"dir":"go"}`)},
			Run:      []string{"go", "test", "./..."},
			Hermetic: true,
			UnitOverrides: map[string]tasks.FamilyUnitOverride{
				"api": {Run: []string{"go", "test", "-race", "./..."}},
			},
		},
	}
	if _, err := renderReuse(t, &badRun, "ci/tasks.json"); err == nil || !strings.Contains(err.Error(), "unitOverrides[api (run)]") {
		t.Errorf("expected error for per-unit run override on GitHub, got %v", err)
	}
}

func TestGitHubTasksToolchainWithoutContainer(t *testing.T) {
	file := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918",
		Platform: "linux/amd64",
		Sections: map[string]json.RawMessage{
			"github": json.RawMessage(`{"on":{"push":{}},"imageRepository":"ghcr.io/acme/ci","reuse":{}}`),
		},
		Tasks: map[string]tasks.Task{
			"mac-test": {
				Run:       []string{"swift", "test"},
				Platform:  "darwin/arm64",
				Toolchain: "sha256:1111111111111111111111111111111111111111111111111111111111111111",
				Hermetic:  true,
				Sections:  map[string]json.RawMessage{"github": json.RawMessage(`{"runsOn":"macos-15"}`)},
			},
		},
	}
	wfBytes, err := renderReuse(t, file, "ci/tasks.json")
	if err != nil {
		t.Fatalf("renderReuse: %v", err)
	}
	wf := string(wfBytes)
	if !strings.Contains(wf, "runs-on: macos-15") {
		t.Errorf("expected macos-15 runner:\n%s", wf)
	}
	// mac-test job must not emit a container block, while still reusing its key.
	_, afterMac, ok := strings.Cut(wf, "\n  mac-test:\n")
	if !ok {
		t.Fatalf("missing mac-test job:\n%s", wf)
	}
	if strings.Contains(afterMac, "container:") {
		t.Errorf("toolchain task should not emit container block:\n%s", afterMac)
	}
	if !strings.Contains(afterMac, "needs.plan.outputs.mac-test") {
		t.Errorf("hermetic toolchain task should reuse pass by key:\n%s", afterMac)
	}
}

func TestGitHubTasksMultiPlatformTaskAndFamilyRefusal(t *testing.T) {
	imgLinux := "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918"
	tcDarwin := "sha256:1111111111111111111111111111111111111111111111111111111111111111"

	file := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    imgLinux,
		Platform: "linux/amd64",
		Platforms: map[string]tasks.PlatformProfile{
			"darwin/arm64": {
				Toolchain: tcDarwin,
				Sections:  map[string]json.RawMessage{"github": json.RawMessage(`{"runsOn":"macos-15"}`)},
			},
			"linux/amd64": {
				Image: imgLinux,
			},
		},
		Sections: map[string]json.RawMessage{
			"github": json.RawMessage(`{"on":{"push":{}},"imageRepository":"ghcr.io/acme/ci","reuse":{}}`),
		},
		Tasks: map[string]tasks.Task{
			"build": {
				Run:       []string{"build", "--target", "{platform}"},
				Platforms: []string{"darwin/arm64", "linux/amd64"},
				Outputs:   []tasks.Output{{Name: "bin", Kind: tasks.OutputPaths, Paths: []string{"dist/{platform.os}-{platform.arch}/app"}}},
				Hermetic:  true,
			},
			"release": {
				Run:      []string{"release"},
				Uses:     []tasks.Use{{Task: "build", Output: "bin"}},
				Hermetic: true,
			},
		},
	}
	wfBytes, err := renderReuse(t, file, "ci/tasks.json")
	if err != nil {
		t.Fatalf("renderReuse: %v", err)
	}
	wf := string(wfBytes)
	for _, want := range []string{
		"build-darwin-arm64:",
		"build-linux-amd64:",
		"runs-on: macos-15",
		"needs: [build-darwin-arm64, build-linux-amd64, plan]",
		"build --target darwin/arm64",
		"build --target linux/amd64",
	} {
		if !strings.Contains(wf, want) {
			t.Errorf("workflow missing %q:\n%s", want, wf)
		}
	}
	// build-darwin-arm64 uses toolchain so must not have container:, while build-linux-amd64 has container:.
	_, afterMac, _ := strings.Cut(wf, "\n  build-darwin-arm64:\n")
	macBlock, afterLinux, _ := strings.Cut(afterMac, "\n  build-linux-amd64:\n")
	if strings.Contains(macBlock, "container:") {
		t.Errorf("darwin toolchain job should not emit container:\n%s", macBlock)
	}
	if !strings.Contains(afterLinux, "container: ghcr.io/acme/ci@"+imgLinux) {
		t.Errorf("linux image job missing container:\n%s", afterLinux)
	}

	// Multi-platform @taskFamily is refused under sections.github.
	badFam := *file
	badFam.Families = map[string]tasks.Family{
		"pkg": {
			Over:      tasks.FamilyOver{Kind: "go-module"},
			Run:       []string{"go", "test", "./{unit.dir}/..."},
			Platforms: []string{"darwin/arm64", "linux/amd64"},
			Hermetic:  true,
		},
	}
	if _, err := renderReuse(t, &badFam, "ci/tasks.json"); err == nil || !strings.Contains(err.Error(), "declares platforms") {
		t.Errorf("expected error for multi-platform family under sections.github, got %v", err)
	}
}
