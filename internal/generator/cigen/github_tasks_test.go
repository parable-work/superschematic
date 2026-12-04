package cigen_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/parable-work/superschematic/internal/generator/cigen"
	"github.com/parable-work/superschematic/internal/registry"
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
	if *update {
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
	if *update {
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
