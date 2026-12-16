package cigen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/tasks"
)

// The github renderer over a Tasks service (D203): one GitHub Actions
// workflow, `<service>.yml`, that runs the tasks of the task file. A task
// is a job. Both of its edges, `uses` and `after`, are the job's `needs`.
// A paths output travels from the job that wrote it to each job that uses
// it as an artifact, and a value or an image output as a job output.
//
// The task file says nothing of when a workflow runs, on what runner, or
// from which registry an image is pulled: those are GitHub's, so they are
// the `github` task section, which this file registers and reads.
//
// The workflow runs every task on every run, unless the section asks for
// reuse. With `reuse`, a first job plans the commit (`tasks plan --keys`,
// or `--keys --pre-keys` when any task awaits a content-keyed output), and
// each hermetic task looks for a pass under its input key before it runs:
// the workflow keeps a pass, with the task's outputs and content digests,
// in GitHub's cache under the task's name and its input key. A task that
// uses a content-keyed output (or a task that does, transitively) gets a
// pre-key from the plan job and completes its input key from the upstream
// digests and keys before looking up its pass. A job that finds a pass
// runs nothing and hands on the outputs and digests it found, so the jobs
// that use them read what they would have read had it run.
//
// What may read a pass is GitHub's rule and not this file's: a cache
// entry a pull request's run saved is read by that pull request's runs
// alone, and one a run on the default branch saved by every branch. So a
// change cannot leave a pass for the branch it lands on, and a task whose
// definition a pull request edits runs once more after it lands, as the
// plan's base has it. On a pull request the plan is given the commit the
// change lands on, the merge commit's first parent, as its base.

// GitHubTaskSection is the task section the github renderer reads: the
// part of a task file that is GitHub's. The file's part holds the
// workflow's triggers, as GitHub writes `on`, and may hold its name, its
// permissions, the runner every job runs on and the repository the
// tasks' image is pulled from. A task's part may hold its runner, its
// timeout and its condition.
func GitHubTaskSection() registry.TaskSectionSpec {
	return registry.TaskSectionSpec{
		Name:   GitHubRenderer,
		File:   githubTasksFile,
		Task:   githubTasksTask,
		Verify: verifyGitHubTasks,
	}
}

var githubTasksFile = json.RawMessage(`{
	"type": "object",
	"required": ["on"],
	"additionalProperties": false,
	"properties": {
		"name": {"type": "string", "minLength": 1},
		"on": {"type": "object", "minProperties": 1},
		"permissions": {"type": "object", "additionalProperties": {"enum": ["read", "write", "none"]}},
		"runsOn": {"type": "string", "minLength": 1},
		"imageRepository": {"type": "string", "pattern": "^[a-z0-9][a-z0-9._/:-]*$"},
		"reuse": {
			"type": "object",
			"additionalProperties": false,
			"properties": {
				"command": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}}
			}
		}
	}
}`)

var githubTasksTask = json.RawMessage(`{
	"type": "object",
	"additionalProperties": false,
	"properties": {
		"runsOn": {"type": "string", "minLength": 1},
		"timeoutMinutes": {"type": "integer", "minimum": 1},
		"if": {"type": "string", "minLength": 1}
	}
}`)

// githubTasksSection is the section's part of the file.
type githubTasksSection struct {
	Name            string            `json:"name"`
	On              map[string]any    `json:"on"`
	Permissions     map[string]string `json:"permissions"`
	RunsOn          string            `json:"runsOn"`
	ImageRepository string            `json:"imageRepository"`
	// Reuse, when set, has the workflow plan the commit and keep each
	// keyed task's pass under its input key.
	Reuse *githubTasksReuse `json:"reuse"`
}

// githubTasksReuse is the section's `reuse`. Command is the plan command's
// first words: the binary that links the resolvers the task file's inputs
// name, as it is called in the file's image. Unset, it is superschematic.
type githubTasksReuse struct {
	Command []string `json:"command"`
}

// githubTaskSection is the section's part of one task.
type githubTaskSection struct {
	RunsOn         string `json:"runsOn"`
	TimeoutMinutes int    `json:"timeoutMinutes"`
	If             string `json:"if"`
}

// The directories a job's steps hand a task's command, each under the
// runner's temporary directory and named in the job's environment. A
// command writes a value or an image output as the file
// $TASK_OUTPUTS/<output>, and reads one it uses from
// $TASK_USES/<task>/<output>. $TASK_ARTIFACTS holds the archives of paths
// outputs on their way in and out. In a workflow that reuses, a task with
// a key keeps what a pass leaves under $TASK_PASS, which is what the
// cache holds: its value outputs, the archives of its paths outputs, the
// digests of its content-keyed outputs under $TASK_PASS/digests, and the
// key it passed under. $TASK_KEY is that key.
const (
	taskOutputsEnv   = "TASK_OUTPUTS"
	taskUsesEnv      = "TASK_USES"
	taskArtifactsEnv = "TASK_ARTIFACTS"
	taskPassEnv      = "TASK_PASS"
	taskKeyEnv       = "TASK_KEY"
)

// The environment variables a matrix family step binds from matrix.* so
// placeholders ({unit}, {unit.dir}, {unit.file}) expand safely through the
// shell without direct ${{ }} interpolation inside run scripts.
const (
	unitEnv     = "UNIT"
	unitDirEnv  = "UNIT_DIR"
	unitFileEnv = "UNIT_FILE"
)

// githubMaxMatrix is GitHub Actions' hard limit on jobs in one matrix.
const githubMaxMatrix = 256

// githubDefaultTimeoutMinutes is GitHub Actions' default job timeout, used as
// the fallback in dynamic timeout-minutes expressions when a family sets no
// default timeout of its own.
const githubDefaultTimeoutMinutes = 360

// passMissed is the condition of a step that runs only when the job found
// no pass of the task's key.
const passMissed = "steps.pass.outputs.cache-hit != 'true'"

// passVersion is the version of what a pass holds in the cache. A change
// to the layout under $TASK_PASS raises it, so no job reads a pass laid
// out another way. v2 adds $TASK_PASS/digests/<output> for content-keyed
// outputs.
const passVersion = "v2"

// runnerOf is the GitHub-hosted runner of each platform a task may name.
// A task on another platform names its runner in the section.
var runnerOf = map[string]string{
	"":            "ubuntu-latest",
	"linux/amd64": "ubuntu-latest",
	"linux/arm64": "ubuntu-24.04-arm",
}

// serviceID is what GitHub takes as a service container's id.
var serviceID = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

// renderGitHubTasks writes the workflow of a Tasks service.
func renderGitHubTasks(req registry.CITasksRequest) ([]registry.CIFile, error) {
	file := req.File
	raw, ok := file.Sections[GitHubRenderer]
	if !ok {
		return nil, fmt.Errorf("the workflow's triggers are the %[1]s section's, and @tasks holds none; give @tasks sections.%[1]s.on, written as GitHub writes a workflow's `on`", GitHubRenderer)
	}
	var section githubTasksSection
	if err := strictJSON(raw, &section); err != nil {
		return nil, fmt.Errorf("sections.%s: %w", GitHubRenderer, err)
	}
	if len(section.On) == 0 {
		return nil, fmt.Errorf("sections.%s.on is empty, so the workflow would never run", GitHubRenderer)
	}
	familyNames := file.FamilyNames()
	if len(familyNames) > 0 {
		taskNodes, familyNodes := validationNodesFromFile(file)
		if problems := validateGitHubFamilyGraph(taskNodes, familyNodes, section.Reuse != nil); len(problems) > 0 {
			return nil, fmt.Errorf("%s", problems[0].msg)
		}
	}
	var err error
	file, err = expandStaticPlatformsForGitHub(file)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(file.Tasks))
	for name := range file.Tasks {
		names = append(names, name)
	}
	sort.Strings(names)
	familyNames = file.FamilyNames()

	w := &yamlWriter{}
	w.line(0, fmt.Sprintf("# Code generated by superschematic from Tasks service %s. DO NOT EDIT.", req.Service))
	w.line(0, "#")
	w.comment(0, "Change the service's schema and build it again, which writes this file. Each task of the task file is a job, and a job needs the tasks its task uses and the tasks it follows. A paths output goes from the job that wrote it to each job that uses it as an artifact, and a value or an image output as a job output.")
	w.line(0, "#")
	w.comment(0, fmt.Sprintf("A command writes a value or an image output, one line, to the file $%s/<output>, and reads one it uses from $%s/<task>/<output>.", taskOutputsEnv, taskUsesEnv))
	w.line(0, "#")
	reqFileCopy := req
	reqFileCopy.File = file
	var plan *planJob
	if section.Reuse != nil || len(familyNames) > 0 {
		var err error
		if plan, err = planJobOf(reqFileCopy, section, names, familyNames); err != nil {
			return nil, err
		}
	}
	switch {
	case section.Reuse != nil:
		header := fmt.Sprintf("The job %s plans the commit, and each task that has an input key looks for a pass under it before it runs. A job that finds one runs nothing and hands on the outputs the pass left. A pass is kept in GitHub's cache, which says what may read it: a pull request's runs read their own and the default branch's, and the default branch reads its own. A task that is not hermetic has no key and runs every time.", plan.id)
		if len(plan.pending) > 0 || plan.hasPendingFamily {
			header += " A task that uses a content-keyed output completes its key from upstream digests and keys before looking for a pass."
		}
		w.comment(0, header)
	case len(familyNames) > 0:
		w.comment(0, fmt.Sprintf("The job %s expands task families for the commit, and every run runs every task. With sections.github.reuse the workflow also keeps each task's pass under its input key.", plan.id))
	default:
		w.comment(0, "Every run runs every task. With sections.github.reuse the workflow plans the commit and keeps each task's pass under its input key.")
	}
	w.blank()
	name := section.Name
	if name == "" {
		name = req.Service
	}
	w.line(0, "name: "+scalar(name))
	w.blank()
	on, err := yamlBlock(section.On)
	if err != nil {
		return nil, fmt.Errorf("sections.%s.on: %w", GitHubRenderer, err)
	}
	w.line(0, "on:")
	for _, line := range on {
		w.line(1, line)
	}
	w.blank()
	w.line(0, "permissions:")
	if len(section.Permissions) == 0 {
		w.line(1, "contents: read")
	}
	for _, scope := range slices.Sorted(maps.Keys(section.Permissions)) {
		w.line(1, scalar(scope)+": "+section.Permissions[scope])
	}
	w.blank()
	w.line(0, "jobs:")
	wroteJob := false
	if plan != nil {
		plan.write(w)
		wroteJob = true
	}
	for _, name := range names {
		if wroteJob {
			w.blank()
		}
		if err := writeTaskJob(w, req.Service, file, section, plan, name); err != nil {
			return nil, fmt.Errorf("task %s: %w", name, err)
		}
		wroteJob = true
	}
	for _, name := range familyNames {
		if wroteJob {
			w.blank()
		}
		if err := writeFamilyJob(w, req.Service, file, section, plan, name); err != nil {
			return nil, fmt.Errorf("task family %s: %w", name, err)
		}
		wroteJob = true
	}
	return []registry.CIFile{{Path: req.Service + ".yml", Data: w.bytes()}}, nil
}

// ghValidationNode is the projection of a task or task family needed to check
// GitHub Actions matrix limitations identically during schema verification
// (over *ir.Tasks) and workflow rendering (over *tasks.File).
type ghValidationNode struct {
	file                string
	hermetic            bool
	platforms           []string
	uses                []tasks.Use
	outputs             []tasks.Output
	unitIfUnits         []string
	unitOverrideRefused []string
}

type ghValidationProblem struct {
	file string
	msg  string
}

// verifyGitHubTasks checks GitHub Actions matrix limitations at schema
// verification time. It is registered on GitHubTaskSection so it runs ONLY
// when a Tasks schema declares sections.github, leaving the core Tasks schema
// and non-GitHub forges unrestricted.
func verifyGitHubTasks(req registry.TaskSectionRequest, r registry.VerifyReporter) {
	if req.Decl == nil || len(req.Decl.Families) == 0 {
		return
	}
	reuse := false
	if len(bytes.TrimSpace(req.File)) > 0 {
		var section githubTasksSection
		if err := json.Unmarshal(req.File, &section); err == nil {
			reuse = section.Reuse != nil
		}
	}
	taskNodes, familyNodes := validationNodesFromIR(req.Decl)
	for _, p := range validateGitHubFamilyGraph(taskNodes, familyNodes, reuse) {
		r.Errorf(p.file, "%s", p.msg)
	}
}

func validationNodesFromIR(decl *ir.Tasks) (map[string]ghValidationNode, map[string]ghValidationNode) {
	taskNodes := make(map[string]ghValidationNode, len(decl.Tasks))
	for _, t := range decl.Tasks {
		if _, dup := taskNodes[t.Name]; dup {
			continue
		}
		uses := make([]tasks.Use, 0, len(t.Uses))
		for _, u := range t.Uses {
			uses = append(uses, tasks.Use{Task: u.Task, Family: u.Family, Output: u.Output, By: u.By, Optional: u.Optional})
		}
		outs := make([]tasks.Output, 0, len(t.Outputs))
		for _, o := range t.Outputs {
			outs = append(outs, tasks.Output{
				Name:  o.Name,
				Kind:  string(o.OutputKind()),
				Paths: o.Paths,
				KeyBy: string(o.OutputKeyBy()),
			})
		}
		taskNodes[t.Name] = ghValidationNode{file: t.File, hermetic: t.Hermetic, uses: uses, outputs: outs}
	}
	familyNodes := make(map[string]ghValidationNode, len(decl.Families))
	for _, f := range decl.Families {
		if _, dup := familyNodes[f.Name]; dup {
			continue
		}
		uses := make([]tasks.Use, 0, len(f.Uses))
		for _, u := range f.Uses {
			uses = append(uses, tasks.Use{Task: u.Task, Family: u.Family, Output: u.Output, By: u.By, Optional: u.Optional})
		}
		outs := make([]tasks.Output, 0, len(f.Outputs))
		for _, o := range f.Outputs {
			outs = append(outs, tasks.Output{
				Name:  o.Name,
				Kind:  string(o.OutputKind()),
				Paths: o.Paths,
				KeyBy: string(o.OutputKeyBy()),
			})
		}
		var unitIfUnits []string
		var unitOverrideRefused []string
		for _, unitName := range slices.Sorted(maps.Keys(f.UnitSections)) {
			if ghSec, ok := f.UnitSections[unitName][GitHubRenderer]; ok {
				if cond, ok := ghSec["if"].(string); ok && cond != "" {
					unitIfUnits = append(unitIfUnits, unitName)
				}
			}
		}
		for _, unitName := range slices.Sorted(maps.Keys(f.UnitOverrides)) {
			ov := f.UnitOverrides[unitName]
			if ghSec, ok := ov.Sections[GitHubRenderer]; ok {
				if cond, ok := ghSec["if"].(string); ok && cond != "" {
					unitIfUnits = append(unitIfUnits, unitName)
				}
			}
			var fields []string
			if len(ov.Run) > 0 {
				fields = append(fields, "run")
			}
			if len(ov.Uses) > 0 {
				fields = append(fields, "uses")
			}
			if len(ov.After) > 0 {
				fields = append(fields, "after")
			}
			if len(ov.Env) > 0 {
				fields = append(fields, "env")
			}
			if len(fields) > 0 {
				unitOverrideRefused = append(unitOverrideRefused, fmt.Sprintf("%s (%s)", unitName, strings.Join(fields, ", ")))
			}
		}
		familyNodes[f.Name] = ghValidationNode{file: f.File, hermetic: f.Hermetic, platforms: f.Platforms, uses: uses, outputs: outs, unitIfUnits: unitIfUnits, unitOverrideRefused: unitOverrideRefused}
	}
	return taskNodes, familyNodes
}

func validationNodesFromFile(file *tasks.File) (map[string]ghValidationNode, map[string]ghValidationNode) {
	normalizeOutputs := func(src []tasks.Output) []tasks.Output {
		outs := make([]tasks.Output, 0, len(src))
		for _, o := range src {
			kind := o.Kind
			if kind == "" {
				kind = tasks.OutputPaths
			}
			outs = append(outs, tasks.Output{
				Name:  o.Name,
				Kind:  kind,
				Paths: o.Paths,
				KeyBy: o.OutputKeyBy(),
			})
		}
		return outs
	}
	taskNodes := make(map[string]ghValidationNode, len(file.Tasks))
	for name, t := range file.Tasks {
		taskNodes[name] = ghValidationNode{hermetic: t.Hermetic, uses: t.Uses, outputs: normalizeOutputs(t.Outputs)}
	}
	familyNodes := make(map[string]ghValidationNode, len(file.Families))
	for name, f := range file.Families {
		var unitIfUnits []string
		var unitOverrideRefused []string
		for _, unitName := range slices.Sorted(maps.Keys(f.UnitSections)) {
			raw, ok := f.UnitSections[unitName][GitHubRenderer]
			if !ok {
				continue
			}
			var unitSec githubTaskSection
			if err := json.Unmarshal(raw, &unitSec); err == nil && unitSec.If != "" {
				unitIfUnits = append(unitIfUnits, unitName)
			}
		}
		for _, unitName := range slices.Sorted(maps.Keys(f.UnitOverrides)) {
			ov := f.UnitOverrides[unitName]
			if raw, ok := ov.Sections[GitHubRenderer]; ok {
				var unitSec githubTaskSection
				if err := json.Unmarshal(raw, &unitSec); err == nil && unitSec.If != "" {
					unitIfUnits = append(unitIfUnits, unitName)
				}
			}
			var fields []string
			if len(ov.Run) > 0 {
				fields = append(fields, "run")
			}
			if len(ov.Uses) > 0 {
				fields = append(fields, "uses")
			}
			if len(ov.After) > 0 {
				fields = append(fields, "after")
			}
			if len(ov.Env) > 0 {
				fields = append(fields, "env")
			}
			if len(fields) > 0 {
				unitOverrideRefused = append(unitOverrideRefused, fmt.Sprintf("%s (%s)", unitName, strings.Join(fields, ", ")))
			}
		}
		familyNodes[name] = ghValidationNode{hermetic: f.Hermetic, platforms: f.Platforms, uses: f.Uses, outputs: normalizeOutputs(f.Outputs), unitIfUnits: unitIfUnits, unitOverrideRefused: unitOverrideRefused}
	}
	return taskNodes, familyNodes
}

func findNodeOutput(node ghValidationNode, name string) (tasks.Output, bool) {
	for _, out := range node.outputs {
		if out.Name == name {
			return out, true
		}
	}
	return tasks.Output{}, false
}

// validateGitHubFamilyGraph checks the four task-family capabilities that
// GitHub Actions matrix jobs cannot express.
func validateGitHubFamilyGraph(taskNodes, familyNodes map[string]ghValidationNode, reuse bool) []ghValidationProblem {
	if len(familyNodes) == 0 {
		return nil
	}
	taskNames := slices.Sorted(maps.Keys(taskNodes))
	familyNames := slices.Sorted(maps.Keys(familyNodes))

	pending := map[string]bool{}
	if reuse {
		total := len(taskNames) + len(familyNames)
		checkPending := func(name string, node ghValidationNode) bool {
			if !node.hermetic || pending[name] {
				return false
			}
			for _, use := range node.uses {
				if use.Task != "" {
					upstream, ok := taskNodes[use.Task]
					if !ok {
						continue
					}
					out, ok := findNodeOutput(upstream, use.Output)
					if !ok {
						continue
					}
					if out.OutputKeyBy() == tasks.OutputKeyByContent || pending[use.Task] {
						pending[name] = true
						return true
					}
				} else if use.Family != "" {
					upstream, ok := familyNodes[use.Family]
					if !ok {
						continue
					}
					out, ok := findNodeOutput(upstream, use.Output)
					if !ok {
						continue
					}
					if out.OutputKeyBy() == tasks.OutputKeyByContent || pending[use.Family] {
						pending[name] = true
						return true
					}
				}
			}
			return false
		}
		for range total {
			changed := false
			for _, name := range taskNames {
				if checkPending(name, taskNodes[name]) {
					changed = true
				}
			}
			for _, name := range familyNames {
				if checkPending(name, familyNodes[name]) {
					changed = true
				}
			}
			if !changed {
				break
			}
		}
	}

	var problems []ghValidationProblem

	// 1. Family declares any output with keyBy: "content" under sections.github.reuse.
	if reuse {
		for _, famName := range familyNames {
			fam := familyNodes[famName]
			for _, out := range fam.outputs {
				if out.OutputKeyBy() == tasks.OutputKeyByContent {
					problems = append(problems, ghValidationProblem{
						file: fam.file,
						msg: fmt.Sprintf(
							"task family %s: output %s sets keyBy %q with sections.%s.reuse; GitHub Actions matrix jobs share one job-level outputs map and cannot publish per-member _digest_%s values (use a non-GitHub forge or separate tasks for content-keyed outputs on GitHub)",
							famName, out.Name, tasks.OutputKeyByContent, GitHubRenderer, out.Name,
						),
					})
				}
			}
		}
	}

	// 1b. Family sets per-unit sections.github.if inside unitSections or unitOverrides,
	// per-unit run/uses/after/env overrides, or multi-platform expansion that a single
	// GitHub matrix job cannot express across legs.
	for _, famName := range familyNames {
		fam := familyNodes[famName]
		if len(fam.platforms) > 0 {
			problems = append(problems, ghValidationProblem{
				file: fam.file,
				msg: fmt.Sprintf(
					"task family %s: declares platforms (%s) under sections.%s; GitHub Actions matrix jobs share one container and cannot vary platform environments across legs (use a non-GitHub forge or separate families per platform on GitHub)",
					famName, strings.Join(fam.platforms, ", "), GitHubRenderer,
				),
			})
		}
		for _, unitName := range fam.unitIfUnits {
			problems = append(problems, ghValidationProblem{
				file: fam.file,
				msg: fmt.Sprintf(
					"task family %s: unitSections[%q].%s sets \"if\"; GitHub Actions evaluates job-level \"if\" before matrix expansion so matrix values cannot be referenced there (set \"if\" on the family's sections.%s or use a separate task or non-GitHub forge)",
					famName, unitName, GitHubRenderer, GitHubRenderer,
				),
			})
		}
		for _, entry := range fam.unitOverrideRefused {
			problems = append(problems, ghValidationProblem{
				file: fam.file,
				msg: fmt.Sprintf(
					"task family %s: unitOverrides[%s] varies fields that a GitHub Actions matrix job cannot specialize per leg (use a non-GitHub forge or a separate task for per-unit run/uses/after/env on GitHub)",
					famName, entry,
				),
			})
		}
	}

	checkConsumer := func(kindLabel, consumerName string, consumer ghValidationNode) {
		for _, use := range consumer.uses {
			if use.Family == "" {
				continue
			}
			targetFam, ok := familyNodes[use.Family]
			if !ok {
				continue
			}
			out, ok := findNodeOutput(targetFam, use.Output)
			if !ok {
				continue
			}
			// 3. Dynamic output selection cannot be expressed as a matrix download.
			if (use.By == tasks.EdgeByCovering || use.By == tasks.EdgeByPackage) && out.Kind == tasks.OutputPaths {
				problems = append(problems, ghValidationProblem{
					file: consumer.file,
					msg: fmt.Sprintf(
						"%s %s: uses output %s of task family %s with by %q under sections.%s; GitHub Actions matrix jobs cannot run dynamic per-member actions/download-artifact steps (use whole-family uses without by, or a non-GitHub forge)",
						kindLabel, consumerName, use.Output, use.Family, use.By, GitHubRenderer,
					),
				})
			}
			// 4. Any task or family uses a family output of kind value or image.
			if out.Kind == tasks.OutputValue || out.Kind == tasks.OutputImage {
				problems = append(problems, ghValidationProblem{
					file: consumer.file,
					msg: fmt.Sprintf(
						"%s %s: uses %s output %s of task family %s under sections.%s; GitHub Actions matrix jobs overwrite one job-level outputs map across matrix legs and cannot carry per-member value or image outputs (use a paths output or a non-GitHub forge)",
						kindLabel, consumerName, out.Kind, use.Output, use.Family, GitHubRenderer,
					),
				})
			}
			// 2. A pending family has any downstream hermetic task or family using one of its outputs by key under reuse.
			if reuse && consumer.hermetic && pending[use.Family] && out.OutputKeyBy() != tasks.OutputKeyByContent {
				problems = append(problems, ghValidationProblem{
					file: consumer.file,
					msg: fmt.Sprintf(
						"%s %s: uses output %s of pending task family %s by key under sections.%s.reuse; GitHub Actions matrix jobs cannot publish per-member _key values (use a non-GitHub forge or make %s independent of content-keyed outputs)",
						kindLabel, consumerName, use.Output, use.Family, GitHubRenderer, use.Family,
					),
				})
			}
		}
	}

	for _, name := range taskNames {
		checkConsumer("task", name, taskNodes[name])
	}
	for _, name := range familyNames {
		checkConsumer("task family", name, familyNodes[name])
	}
	return problems
}

// taskGraph holds the static two-phase reuse analysis over a task file:
// which hermetic tasks and task families are pending (awaiting upstream
// content digests or upstream completed keys), which declare any content-keyed
// output, and which pending tasks must publish their completed _key for
// downstream hermetic consumers.
type taskGraph struct {
	awaits           map[string][]tasks.Await
	hasContentOutput map[string]bool
	needsKeyOutput   map[string]bool
}

// analyzeTaskGraph computes two-phase reuse metadata over file across both
// regular tasks and task families. Using a bounded fixpoint handles any
// hand-edited task file safely even if its edges are out of topological order
// or cyclic.
func analyzeTaskGraph(file *tasks.File, names, familyNames []string) *taskGraph {
	g := &taskGraph{
		awaits:           make(map[string][]tasks.Await),
		hasContentOutput: make(map[string]bool),
		needsKeyOutput:   make(map[string]bool),
	}
	for _, name := range names {
		for _, out := range file.Tasks[name].Outputs {
			if out.OutputKeyBy() == tasks.OutputKeyByContent {
				g.hasContentOutput[name] = true
				break
			}
		}
	}
	for _, name := range familyNames {
		for _, out := range file.Families[name].Outputs {
			if out.OutputKeyBy() == tasks.OutputKeyByContent {
				g.hasContentOutput[name] = true
				break
			}
		}
	}
	pending := make(map[string]bool)
	checkPending := func(name string, hermetic bool, uses []tasks.Use) bool {
		if !hermetic || pending[name] {
			return false
		}
		for _, use := range uses {
			upstreamOut, ok := outputOf(file, use)
			if !ok {
				continue
			}
			upstreamName := use.Task
			if use.Family != "" {
				upstreamName = use.Family
			}
			if upstreamOut.OutputKeyBy() == tasks.OutputKeyByContent || pending[upstreamName] {
				pending[name] = true
				return true
			}
		}
		return false
	}
	for range len(names) + len(familyNames) {
		changed := false
		for _, name := range names {
			task := file.Tasks[name]
			if checkPending(name, task.Hermetic, task.Uses) {
				changed = true
			}
		}
		for _, name := range familyNames {
			fam := file.Families[name]
			if checkPending(name, fam.Hermetic, fam.Uses) {
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	collectAwaits := func(name string, rawUses []tasks.Use) {
		if !pending[name] {
			return
		}
		uses := append([]tasks.Use(nil), rawUses...)
		slices.SortFunc(uses, func(a, b tasks.Use) int {
			if c := strings.Compare(a.Task, b.Task); c != 0 {
				return c
			}
			if c := strings.Compare(a.Family, b.Family); c != 0 {
				return c
			}
			return strings.Compare(a.Output, b.Output)
		})
		type useKey struct{ task, family, output string }
		seen := make(map[useKey]bool, len(uses))
		var awaited []tasks.Await
		for _, use := range uses {
			uk := useKey{use.Task, use.Family, use.Output}
			if seen[uk] {
				continue
			}
			seen[uk] = true
			upstreamOut, ok := outputOf(file, use)
			if !ok {
				continue
			}
			if use.Task == "" {
				continue
			}
			switch {
			case upstreamOut.OutputKeyBy() == tasks.OutputKeyByContent:
				awaited = append(awaited, tasks.Await{Task: use.Task, Output: use.Output, By: tasks.AwaitByContent})
			case pending[use.Task]:
				awaited = append(awaited, tasks.Await{Task: use.Task, Output: use.Output, By: tasks.AwaitByKey})
				g.needsKeyOutput[use.Task] = true
			}
		}
		if len(awaited) > 0 {
			g.awaits[name] = awaited
		}
	}
	for _, name := range names {
		collectAwaits(name, file.Tasks[name].Uses)
	}
	for _, name := range familyNames {
		collectAwaits(name, file.Families[name].Uses)
	}
	return g
}

// planJob is the job that plans the commit in a workflow that reuses passes
// or expands task families: it runs the plan command in the task file's image
// and gives each ready hermetic task's key as `<task>`, each pending hermetic
// task's pre-key as `pre_<task>`, and each task family's matrix JSON array as
// `<family>`.
type planJob struct {
	id               string
	runsOn           string
	container        string
	reuse            bool
	keyed            []string
	pending          []string
	families         []string
	hasPendingFamily bool
	graph            *taskGraph
	script           string
}

// planJobOf works out the plan job, and refuses a workflow that cannot
// plan: one whose task file is committed nowhere, or names no image to
// run the plan command from.
func planJobOf(req registry.CITasksRequest, section githubTasksSection, names, familyNames []string) (*planJob, error) {
	file := req.File
	reuse := section.Reuse != nil
	option := "sections." + GitHubRenderer + ".reuse"
	if !reuse {
		option = "task families"
	}
	planImage, _ := file.ResolveEnv(file.Platform, "", "")
	switch {
	case req.TaskFile == "":
		if reuse {
			return nil, fmt.Errorf("%s plans the commit from its committed task file, and the service commits none; give outputs.tasks.install the file's path", option)
		}
		return nil, fmt.Errorf("%s plan the commit from its committed task file, and the service commits none; give outputs.tasks.install the file's path", option)
	case planImage == "":
		if reuse {
			return nil, fmt.Errorf("%s plans the commit with the plan command, which ships in the image @tasks names, and @tasks names none; give @tasks an image", option)
		}
		return nil, fmt.Errorf("%s plan the commit with the plan command, which ships in the image @tasks names, and @tasks names none; give @tasks an image", option)
	case section.ImageRepository == "":
		if reuse {
			return nil, fmt.Errorf("%[1]s runs the plan command from image %[2]s, and GitHub pulls an image by its repository and digest; give @tasks sections.%[3]s.imageRepository, the repository that holds it", option, planImage, GitHubRenderer)
		}
		return nil, fmt.Errorf("%[1]s run the plan command from image %[2]s, and GitHub pulls an image by its repository and digest; give @tasks sections.%[3]s.imageRepository, the repository that holds it", option, planImage, GitHubRenderer)
	}
	runsOn := section.RunsOn
	if runsOn == "" {
		hosted, ok := runnerOf[file.Platform]
		if !ok {
			if reuse {
				return nil, fmt.Errorf("%s runs the plan command on platform %s, which no GitHub-hosted runner the renderer knows is; name the runner in sections.%s.runsOn", option, file.Platform, GitHubRenderer)
			}
			return nil, fmt.Errorf("%s run the plan command on platform %s, which no GitHub-hosted runner the renderer knows is; name the runner in sections.%s.runsOn", option, file.Platform, GitHubRenderer)
		}
		runsOn = hosted
	}
	var command []string
	if reuse {
		command = section.Reuse.Command
	}
	if len(command) == 0 {
		command = []string{"superschematic"}
	}
	for _, word := range command {
		if strings.Contains(word, "${{") {
			return nil, fmt.Errorf("%s.command holds %q, and GitHub would read the ${{ }} as an expression before the command runs", option, word)
		}
	}
	if reuse {
		for _, name := range names {
			task := file.Tasks[name]
			if !task.Hermetic {
				for _, out := range task.Outputs {
					if out.OutputKeyBy() == tasks.OutputKeyByContent {
						return nil, fmt.Errorf("task %s: output %s sets keyBy %q on a task that is not hermetic", name, out.Name, out.KeyBy)
					}
				}
				continue
			}
			for _, use := range task.Uses {
				if use.Task != "" {
					if upstream, ok := file.Tasks[use.Task]; ok && !upstream.Hermetic {
						return nil, fmt.Errorf("task %s: is hermetic and uses output %s of task %s, which is not hermetic", name, use.Output, use.Task)
					}
				} else if use.Family != "" {
					if upstream, ok := file.Families[use.Family]; ok && !upstream.Hermetic {
						return nil, fmt.Errorf("task %s: is hermetic and uses output %s of task family %s, which is not hermetic", name, use.Output, use.Family)
					}
				}
			}
		}
		for _, name := range familyNames {
			fam := file.Families[name]
			if !fam.Hermetic {
				for _, out := range fam.Outputs {
					if out.OutputKeyBy() == tasks.OutputKeyByContent {
						return nil, fmt.Errorf("task family %s: output %s sets keyBy %q on a task family that is not hermetic", name, out.Name, out.KeyBy)
					}
				}
				continue
			}
			for _, use := range fam.Uses {
				if use.Task != "" {
					if upstream, ok := file.Tasks[use.Task]; ok && !upstream.Hermetic {
						return nil, fmt.Errorf("task family %s: is hermetic and uses output %s of task %s, which is not hermetic", name, use.Output, use.Task)
					}
				} else if use.Family != "" {
					if upstream, ok := file.Families[use.Family]; ok && !upstream.Hermetic {
						return nil, fmt.Errorf("task family %s: is hermetic and uses output %s of task family %s, which is not hermetic", name, use.Output, use.Family)
					}
				}
			}
		}
	}
	graph := analyzeTaskGraph(file, names, familyNames)
	plan := &planJob{
		id:        "plan",
		runsOn:    runsOn,
		container: section.ImageRepository + "@" + planImage,
		reuse:     reuse,
		families:  familyNames,
		graph:     graph,
	}
	// The job's id is no task's or task family's: one may be named plan.
	plan.id = codegen.UniqueName(plan.id, "-", func(id string) bool { return slices.Contains(names, id) || slices.Contains(familyNames, id) })
	if reuse {
		for _, name := range names {
			if !file.Tasks[name].Hermetic {
				continue
			}
			if len(graph.awaits[name]) > 0 {
				plan.pending = append(plan.pending, name)
			} else {
				plan.keyed = append(plan.keyed, name)
			}
		}
		for _, name := range familyNames {
			if file.Families[name].Hermetic && len(graph.awaits[name]) > 0 {
				plan.hasPendingFamily = true
				break
			}
		}
	}
	var flags string
	if len(familyNames) == 0 {
		flags = "--keys"
		if len(plan.pending) > 0 {
			flags = "--keys --pre-keys"
		}
	} else {
		var flagParts []string
		if reuse && len(plan.keyed) > 0 {
			flagParts = append(flagParts, "--keys")
		}
		if reuse && len(plan.pending) > 0 {
			flagParts = append(flagParts, "--pre-keys")
		}
		flagParts = append(flagParts, fmt.Sprintf("--matrix --max-matrix %d", githubMaxMatrix))
		flags = strings.Join(flagParts, " ")
	}
	planCommand := shellCommand(append(append([]string{}, command...), "tasks", "plan", "HEAD", "--file", req.TaskFile))
	if reuse {
		plan.script = strings.Join([]string{
			// A container's user is seldom the checkout's owner, and git
			// reads no repository it takes for another user's.
			`git config --global --add safe.directory "$GITHUB_WORKSPACE"`,
			// On a pull request HEAD is the merge commit, and its first
			// parent the commit the change lands on. A base that holds no
			// task file gives no definition to hold a task to.
			`if [ "$GITHUB_EVENT_NAME" = pull_request ] && git cat-file -e ` + shellWord("HEAD^1:"+req.TaskFile) + ` 2>/dev/null; then`,
			`  ` + planCommand + ` --base 'HEAD^1' ` + flags + ` >> "$GITHUB_OUTPUT"`,
			`else`,
			`  ` + planCommand + ` ` + flags + ` >> "$GITHUB_OUTPUT"`,
			`fi`,
		}, "\n")
	} else {
		plan.script = strings.Join([]string{
			`git config --global --add safe.directory "$GITHUB_WORKSPACE"`,
			planCommand + ` ` + flags + ` >> "$GITHUB_OUTPUT"`,
		}, "\n")
	}
	return plan, nil
}

// has reports whether the regular task is reused (has a key or pre-key from the plan job).
func (p *planJob) has(name string) bool {
	return p != nil && p.reuse && (slices.Contains(p.keyed, name) || slices.Contains(p.pending, name))
}

// isPending reports whether the task or task family is a pending hermetic unit
// that completes its key from awaited upstream digests or keys.
func (p *planJob) isPending(name string) bool {
	return p != nil && p.reuse && len(p.graph.awaits[name]) > 0
}

func (p *planJob) write(w *yamlWriter) {
	w.line(1, p.id+":")
	w.line(2, "name: "+scalar(p.id))
	w.line(2, "runs-on: "+scalar(p.runsOn))
	w.line(2, "container: "+scalar(p.container))
	outNames := make([]string, 0, len(p.keyed)+len(p.pending)+len(p.families))
	outNames = append(outNames, p.keyed...)
	for _, name := range p.pending {
		outNames = append(outNames, "pre_"+name)
	}
	outNames = append(outNames, p.families...)
	sort.Strings(outNames)
	if len(outNames) > 0 {
		w.line(2, "outputs:")
		for _, out := range outNames {
			w.line(3, out+": ${{ steps.keys.outputs."+out+" }}")
		}
	}
	w.line(2, "steps:")
	if p.reuse {
		// The merge commit and its parents: the plan reads the commit, and on
		// a pull request the commit it lands on.
		step{name: "Check out", uses: &actionCheckout, with: [][2]string{{"fetch-depth", "2"}}}.write(w)
	} else {
		step{name: "Check out", uses: &actionCheckout}.write(w)
	}
	step{name: "Plan the commit", id: "keys", run: p.script}.write(w)
}

// writeTaskJob writes the job of one task. plan is the workflow's plan
// job, nil for a workflow that reuses nothing.
func writeTaskJob(w *yamlWriter, service string, file *tasks.File, section githubTasksSection, plan *planJob, name string) error {
	task := file.Tasks[name]
	// reuse is set for a task whose pass the workflow keeps: one with a
	// key (or pre-key), in a workflow that plans.
	reuse := plan.has(name)
	pending := plan.isPending(name)
	hasContent := reuse && plan.graph.hasContentOutput[name]
	needsKey := reuse && plan.graph.needsKeyOutput[name]
	var own githubTaskSection
	if raw, ok := task.Sections[GitHubRenderer]; ok {
		if err := strictJSON(raw, &own); err != nil {
			return fmt.Errorf("sections.%s: %w", GitHubRenderer, err)
		}
	}

	// GitHub reads ${{ }} in a workflow before any shell does, so a
	// command or a variable that holds one would not run as written.
	for _, arg := range task.Run {
		if strings.Contains(arg, "${{") {
			return fmt.Errorf("its command holds %q, and GitHub would read the ${{ }} as an expression before the command runs", arg)
		}
	}
	envNames := slices.Sorted(maps.Keys(task.Env))
	for _, key := range envNames {
		switch {
		case key == taskOutputsEnv || key == taskUsesEnv || key == taskArtifactsEnv || key == taskPassEnv || key == taskKeyEnv:
			return fmt.Errorf("its env sets %s, which the workflow sets for every task", key)
		case strings.Contains(task.Env[key], "${{"):
			return fmt.Errorf("its env %s holds %q, and GitHub would read the ${{ }} as an expression", key, task.Env[key])
		}
	}

	runsOn := own.RunsOn
	if runsOn == "" {
		runsOn = section.RunsOn
	}
	if runsOn == "" {
		platform := file.PlatformOf(name)
		hosted, ok := runnerOf[platform]
		if !ok {
			return fmt.Errorf("runs on platform %s, which no GitHub-hosted runner the renderer knows is; name its runner in sections.%s.runsOn", platform, GitHubRenderer)
		}
		runsOn = hosted
	}
	image := file.ImageOf(name)
	if image != "" && section.ImageRepository == "" {
		return fmt.Errorf("runs from image %s, and GitHub pulls an image by its repository and digest; give @tasks sections.%s.imageRepository, the repository that holds it", image, GitHubRenderer)
	}

	// Both edges are the job's needs: GitHub has one kind.
	needs := map[string]bool{}
	for _, use := range task.Uses {
		if use.Task != "" {
			needs[use.Task] = true
		} else if use.Family != "" {
			needs[use.Family] = true
		}
	}
	for _, after := range task.After {
		needs[after] = true
	}
	if reuse {
		needs[plan.id] = true
	}

	w.line(1, name+":")
	w.line(2, "name: "+scalar(name))
	if len(needs) > 0 {
		w.line(2, "needs: ["+strings.Join(slices.Sorted(maps.Keys(needs)), ", ")+"]")
	}
	if own.If != "" {
		w.line(2, "if: "+scalar(own.If))
	}
	w.line(2, "runs-on: "+scalar(runsOn))
	if own.TimeoutMinutes > 0 {
		w.line(2, fmt.Sprintf("timeout-minutes: %d", own.TimeoutMinutes))
	}
	if image != "" {
		w.line(2, "container: "+scalar(section.ImageRepository+"@"+image))
	}
	if len(task.Services) > 0 {
		w.line(2, "services:")
		for _, svc := range task.Services {
			if !serviceID.MatchString(svc.Name) {
				return fmt.Errorf("service container %q has a name GitHub does not take as a service's id: letters, digits, hyphens and underscores, not beginning with a digit or a hyphen", svc.Name)
			}
			w.line(3, svc.Name+":")
			w.line(4, "image: "+scalar(svc.Image))
		}
	}
	var packed, values, contentOutputs []tasks.Output
	for _, out := range task.Outputs {
		if out.Kind == tasks.OutputPaths || out.Kind == "" {
			packed = append(packed, out)
		} else {
			values = append(values, out)
		}
		if reuse && out.OutputKeyBy() == tasks.OutputKeyByContent {
			contentOutputs = append(contentOutputs, out)
		}
	}
	var jobOutputs []string
	for _, out := range values {
		jobOutputs = append(jobOutputs, out.Name)
	}
	for _, out := range contentOutputs {
		jobOutputs = append(jobOutputs, "_digest_"+out.Name)
	}
	if needsKey {
		jobOutputs = append(jobOutputs, "_key")
	}
	sort.Strings(jobOutputs)
	if len(jobOutputs) > 0 {
		w.line(2, "outputs:")
		for _, out := range jobOutputs {
			w.line(3, out+": ${{ steps.outputs.outputs."+out+" }}")
		}
	}

	// The steps a pass stands in for run only when the job found none.
	var steps []step
	ran := func(s step) step {
		if reuse {
			s.cond = passMissed
		}
		return s
	}
	// archives is where the archives of the task's own paths outputs are
	// written: with a pass, inside what the cache keeps.
	archives := taskArtifactsEnv
	switch {
	case reuse:
		archives = taskPassEnv
		var initStep step
		if pending {
			initStep = completeKeyStep("${{ needs."+plan.id+".outputs.pre_"+name+" }}", plan.graph.awaits[name], hasContent)
		} else {
			mkdirDirs := `"$RUNNER_TEMP/task/pass/outputs" "$RUNNER_TEMP/task/uses" "$RUNNER_TEMP/task/artifacts"`
			if hasContent {
				mkdirDirs = `"$RUNNER_TEMP/task/pass/outputs" "$RUNNER_TEMP/task/pass/digests" "$RUNNER_TEMP/task/uses" "$RUNNER_TEMP/task/artifacts"`
			}
			initStep = step{
				// A key the plan did not give would be every commit's:
				// the job stops before it looks a pass up under none.
				name: "Name the task's directories",
				env:  [][2]string{{taskKeyEnv, "${{ needs." + plan.id + ".outputs." + name + " }}"}},
				run: strings.Join([]string{
					`test -n "$` + taskKeyEnv + `"`,
					`mkdir -p ` + mkdirDirs,
					`{`,
					`  echo "` + taskKeyEnv + `=$` + taskKeyEnv + `"`,
					`  echo "` + taskPassEnv + `=$RUNNER_TEMP/task/pass"`,
					`  echo "` + taskOutputsEnv + `=$RUNNER_TEMP/task/pass/outputs"`,
					`  echo "` + taskUsesEnv + `=$RUNNER_TEMP/task/uses"`,
					`  echo "` + taskArtifactsEnv + `=$RUNNER_TEMP/task/artifacts"`,
					`} >> "$GITHUB_ENV"`,
				}, "\n"),
			}
		}
		steps = append(steps,
			initStep,
			step{
				name: "Look for a pass under the task's key",
				id:   "pass",
				uses: &actionCacheRestore,
				with: [][2]string{{"path", "${{ env." + taskPassEnv + " }}"}, {"key", passKey(service, name)}},
			},
			ran(step{name: "Check out", uses: &actionCheckout}))
	case len(task.Uses) > 0 || len(task.Outputs) > 0:
		steps = append(steps, step{name: "Check out", uses: &actionCheckout}, step{
			name: "Name the task's directories",
			run: strings.Join([]string{
				`mkdir -p "$RUNNER_TEMP/task/outputs" "$RUNNER_TEMP/task/uses" "$RUNNER_TEMP/task/artifacts"`,
				`{`,
				`  echo "` + taskOutputsEnv + `=$RUNNER_TEMP/task/outputs"`,
				`  echo "` + taskUsesEnv + `=$RUNNER_TEMP/task/uses"`,
				`  echo "` + taskArtifactsEnv + `=$RUNNER_TEMP/task/artifacts"`,
				`} >> "$GITHUB_ENV"`,
			}, "\n"),
		})
	default:
		steps = append(steps, step{name: "Check out", uses: &actionCheckout})
	}

	// What the task uses, in place before its command starts: the files
	// of a paths output at their paths, and a value as a file.
	useSteps, err := buildUsesSteps(file, task.Uses, false, ran)
	if err != nil {
		return err
	}
	steps = append(steps, useSteps...)

	run := step{name: "Run", run: shellCommand(task.Run)}
	for _, key := range envNames {
		run.env = append(run.env, [2]string{key, task.Env[key]})
	}
	steps = append(steps, ran(run))

	for _, out := range packed {
		patterns := make([]string, 0, len(out.Paths))
		for _, pattern := range out.Paths {
			patterns = append(patterns, shellGlob(pattern))
		}
		archive := fmt.Sprintf(`"$%s/%s.tar"`, archives, out.Name)
		// A pattern is the shell's to expand, and one that matches
		// nothing leaves tar no file, which fails the job: a task that
		// declares an output writes it.
		steps = append(steps, ran(step{
			name:  "Pack " + out.Name,
			shell: "bash",
			run:   "shopt -s globstar nullglob dotglob\ntar -cf " + archive + " -- " + strings.Join(patterns, " "),
		}))
		if reuse && out.OutputKeyBy() == tasks.OutputKeyByContent {
			steps = append(steps, ran(digestPathsStep(out, patterns)))
		}
	}
	if reuse {
		// What the cache keeps is whole before it is kept: every archive
		// is packed, a value or image output the command did not write
		// stops the job, every content-keyed output has its digest under
		// $TASK_PASS/digests, and the key the task passed under is beside
		// them.
		var keep []string
		for _, out := range values {
			keep = append(keep, fmt.Sprintf(`test -f "$%s/%s"`, taskOutputsEnv, out.Name))
			if out.OutputKeyBy() == tasks.OutputKeyByContent {
				switch out.Kind {
				case tasks.OutputValue:
					keep = append(keep,
						fmt.Sprintf(`value=$(cat "$%s/%s")`, taskOutputsEnv, out.Name),
						fmt.Sprintf(`printf '%%s' "$value" | sha256sum | awk '{print $1}' > "$%s/digests/%s"`, taskPassEnv, out.Name),
					)
				case tasks.OutputImage:
					keep = append(keep,
						fmt.Sprintf(`value=$(cat "$%s/%s")`, taskOutputsEnv, out.Name),
						`value=$(printf '%s\n' "$value" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')`,
						`test "$(printf '%s\n' "$value" | wc -l)" -eq 1`,
						`printf '%s\n' "$value" | grep -Eq '^sha256:[0-9a-f]{64}$'`,
						fmt.Sprintf(`printf '%%s\n' "$value" > "$%s/digests/%s"`, taskPassEnv, out.Name),
					)
				}
			}
		}
		for _, out := range contentOutputs {
			keep = append(keep, fmt.Sprintf(`test -s "$%s/digests/%s"`, taskPassEnv, out.Name))
		}
		keep = append(keep, fmt.Sprintf(`printf '%%s\n' "$%s" > "$%s/key"`, taskKeyEnv, taskPassEnv))
		steps = append(steps,
			ran(step{name: "Record the pass", run: strings.Join(keep, "\n")}),
			ran(step{
				name: "Keep the pass under the task's key",
				uses: &actionCacheSave,
				with: [][2]string{{"path", "${{ env." + taskPassEnv + " }}"}, {"key", passKey(service, name)}},
			}))
	}
	// An output goes on from where it was packed, or from the pass the
	// job found: a job that uses it downloads it either way.
	for _, out := range packed {
		steps = append(steps, step{
			name: "Upload " + out.Name,
			uses: &actionUpload,
			with: [][2]string{
				{"name", name + "." + out.Name},
				{"path", "${{ env." + archives + " }}/" + out.Name + ".tar"},
				{"if-no-files-found", "error"},
			},
		})
	}
	if len(jobOutputs) > 0 {
		var read []string
		for _, out := range values {
			read = append(read,
				fmt.Sprintf(`value=$(cat "$%s/%s")`, taskOutputsEnv, out.Name),
				fmt.Sprintf(`echo "%s=$value" >> "$GITHUB_OUTPUT"`, out.Name))
		}
		for _, out := range contentOutputs {
			read = append(read,
				fmt.Sprintf(`test -s "$%s/digests/%s"`, taskPassEnv, out.Name),
				fmt.Sprintf(`digest=$(cat "$%s/digests/%s")`, taskPassEnv, out.Name),
				`test -n "$digest"`,
				fmt.Sprintf(`echo "_digest_%s=$digest" >> "$GITHUB_OUTPUT"`, out.Name))
		}
		if needsKey {
			read = append(read,
				fmt.Sprintf(`test -n "$%s"`, taskKeyEnv),
				fmt.Sprintf(`echo "_key=$%s" >> "$GITHUB_OUTPUT"`, taskKeyEnv))
		}
		steps = append(steps, step{name: "Read the task's outputs", id: "outputs", run: strings.Join(read, "\n")})
	}
	w.line(2, "steps:")
	for _, s := range steps {
		s.write(w)
	}
	return nil
}

// buildUsesSteps constructs the download and placement steps for a task's or
// task family's uses edges.
func buildUsesSteps(file *tasks.File, uses []tasks.Use, isFamily bool, ran func(step) step) ([]step, error) {
	var steps []step
	var place []string
	var placeEnv [][2]string
	for _, use := range uses {
		if use.Task == "" && use.Family == "" {
			return nil, fmt.Errorf("uses output %s names neither a task nor a task family", use.Output)
		}
		upstream, ok := outputOf(file, use)
		if !ok {
			if use.Family != "" {
				return nil, fmt.Errorf("uses output %s of task family %s, which that family does not declare", use.Output, use.Family)
			}
			return nil, fmt.Errorf("uses output %s of task %s, which that task does not declare", use.Output, use.Task)
		}
		if use.Family != "" {
			if !isFamily && use.By == tasks.EdgeByUnit {
				return nil, fmt.Errorf("uses output %s of task family %s with by %q, which only a task family may use", use.Output, use.Family, tasks.EdgeByUnit)
			}
			dir := use.Family + "." + use.Output
			if use.By == tasks.EdgeByUnit && !use.Optional {
				steps = append(steps, ran(step{
					name: fmt.Sprintf("Download %s of %s", use.Output, use.Family),
					uses: &actionDownload,
					with: [][2]string{
						{"name", use.Family + "-${{ matrix.unit }}." + use.Output},
						{"path", "${{ env." + taskArtifactsEnv + " }}/" + dir},
					},
				}))
				place = append(place, fmt.Sprintf(`tar -xf "$%s/%s/%s.tar"`, taskArtifactsEnv, dir, use.Output))
				continue
			}
			pattern := use.Family + "-*." + use.Output
			if use.By == tasks.EdgeByUnit {
				// Optional per-unit download: pattern matches at most one
				// artifact and succeeds cleanly with 0 matches when the
				// upstream family has no matching unit.
				pattern = use.Family + "-${{ matrix.unit }}." + use.Output
			}
			steps = append(steps, ran(step{
				name: fmt.Sprintf("Download %s of %s", use.Output, use.Family),
				uses: &actionDownload,
				with: [][2]string{
					{"pattern", pattern},
					{"path", "${{ env." + taskArtifactsEnv + " }}/" + dir},
				},
			}))
			place = append(place,
				fmt.Sprintf(`if [ -d "$%s/%s" ]; then`, taskArtifactsEnv, dir),
				fmt.Sprintf(`  for archive in "$%s/%s"/*/*.tar; do`, taskArtifactsEnv, dir),
				`    [ -f "$archive" ] || continue`,
				`    tar -xf "$archive"`,
				`  done`,
				`fi`,
			)
			continue
		}
		artifact := use.Task + "." + use.Output
		if upstream.Kind == tasks.OutputPaths || upstream.Kind == "" {
			steps = append(steps, ran(step{
				name: fmt.Sprintf("Download %s of %s", use.Output, use.Task),
				uses: &actionDownload,
				with: [][2]string{{"name", artifact}, {"path", "${{ env." + taskArtifactsEnv + " }}/" + artifact}},
			}))
			place = append(place, fmt.Sprintf(`tar -xf "$%s/%s/%s.tar"`, taskArtifactsEnv, artifact, use.Output))
			continue
		}
		variable := fmt.Sprintf("USE_%d", len(placeEnv)+1)
		placeEnv = append(placeEnv, [2]string{variable, "${{ needs." + use.Task + ".outputs." + use.Output + " }}"})
		place = append(place,
			fmt.Sprintf(`mkdir -p "$%s/%s"`, taskUsesEnv, use.Task),
			fmt.Sprintf(`printf '%%s\n' "$%s" > "$%s/%s/%s"`, variable, taskUsesEnv, use.Task, use.Output))
	}
	if len(place) > 0 {
		steps = append(steps, ran(step{name: "Put what the task uses in place", env: placeEnv, run: strings.Join(place, "\n")}))
	}
	return steps, nil
}

// writeFamilyJob writes one GitHub Actions matrix job for task family name.
func writeFamilyJob(w *yamlWriter, service string, file *tasks.File, section githubTasksSection, plan *planJob, name string) error {
	family := file.Families[name]
	reuse := plan != nil && plan.reuse && family.Hermetic
	pending := reuse && plan.isPending(name)

	var own githubTaskSection
	if raw, ok := family.Sections[GitHubRenderer]; ok {
		if err := strictJSON(raw, &own); err != nil {
			return fmt.Errorf("sections.%s: %w", GitHubRenderer, err)
		}
	}
	hasUnitRunsOn := false
	hasUnitTimeout := false
	checkUnitSection := func(label string, raw json.RawMessage) error {
		var unitSec githubTaskSection
		if err := strictJSON(raw, &unitSec); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		if unitSec.RunsOn != "" && unitSec.RunsOn != own.RunsOn {
			hasUnitRunsOn = true
		}
		if unitSec.TimeoutMinutes > 0 && unitSec.TimeoutMinutes != own.TimeoutMinutes {
			hasUnitTimeout = true
		}
		return nil
	}
	for _, unitName := range slices.Sorted(maps.Keys(family.UnitSections)) {
		raw, ok := family.UnitSections[unitName][GitHubRenderer]
		if !ok {
			continue
		}
		if err := checkUnitSection(fmt.Sprintf("unitSections[%q].sections.%s", unitName, GitHubRenderer), raw); err != nil {
			return err
		}
	}
	for _, unitName := range slices.Sorted(maps.Keys(family.UnitOverrides)) {
		raw, ok := family.UnitOverrides[unitName].Sections[GitHubRenderer]
		if !ok {
			continue
		}
		if err := checkUnitSection(fmt.Sprintf("unitOverrides[%q].sections.%s", unitName, GitHubRenderer), raw); err != nil {
			return err
		}
	}

	for _, arg := range family.Run {
		if strings.Contains(arg, "${{") {
			return fmt.Errorf("its command holds %q, and GitHub would read the ${{ }} as an expression before the command runs", arg)
		}
	}
	envNames := slices.Sorted(maps.Keys(family.Env))
	for _, key := range envNames {
		switch {
		case key == taskOutputsEnv || key == taskUsesEnv || key == taskArtifactsEnv || key == taskPassEnv || key == taskKeyEnv:
			return fmt.Errorf("its env sets %s, which the workflow sets for every task", key)
		case strings.Contains(family.Env[key], "${{"):
			return fmt.Errorf("its env %s holds %q, and GitHub would read the ${{ }} as an expression", key, family.Env[key])
		}
	}

	defaultRunsOn := own.RunsOn
	if defaultRunsOn == "" {
		defaultRunsOn = section.RunsOn
	}
	if defaultRunsOn == "" {
		platform := file.PlatformOfFamily(name)
		hosted, ok := runnerOf[platform]
		if !ok {
			return fmt.Errorf("runs on platform %s, which no GitHub-hosted runner the renderer knows is; name its runner in sections.%s.runsOn", platform, GitHubRenderer)
		}
		defaultRunsOn = hosted
	}
	image := file.ImageOfFamily(name)
	if image != "" && section.ImageRepository == "" {
		return fmt.Errorf("runs from image %s, and GitHub pulls an image by its repository and digest; give @tasks sections.%s.imageRepository, the repository that holds it", image, GitHubRenderer)
	}

	needs := map[string]bool{plan.id: true}
	for _, use := range family.Uses {
		if use.Task != "" {
			needs[use.Task] = true
		} else if use.Family != "" {
			needs[use.Family] = true
		}
	}
	for _, after := range family.After {
		switch {
		case after.Task != "":
			needs[after.Task] = true
		case after.Family != "":
			needs[after.Family] = true
		default:
			return fmt.Errorf("after names neither a task nor a task family")
		}
	}

	jobIf := "needs." + plan.id + ".outputs." + name + " != '[]'"
	if own.If != "" {
		cond := strings.TrimSpace(own.If)
		if strings.HasPrefix(cond, "${{") && strings.HasSuffix(cond, "}}") {
			cond = strings.TrimSpace(cond[3 : len(cond)-2])
		}
		jobIf = "(" + jobIf + ") && (" + cond + ")"
	}

	w.line(1, name+":")
	w.line(2, "name: ${{ matrix.name }}")
	w.line(2, "needs: ["+strings.Join(slices.Sorted(maps.Keys(needs)), ", ")+"]")
	w.line(2, "if: "+scalar(jobIf))
	w.line(2, "strategy:")
	w.line(3, "fail-fast: false")
	w.line(3, "matrix:")
	w.line(4, "include: ${{ fromJSON(needs."+plan.id+".outputs."+name+") }}")
	if hasUnitRunsOn {
		w.line(2, "runs-on: "+scalar("${{ matrix.sections."+GitHubRenderer+".runsOn || "+ghExprString(defaultRunsOn)+" }}"))
	} else {
		w.line(2, "runs-on: "+scalar(defaultRunsOn))
	}
	if hasUnitTimeout {
		defaultTimeout := own.TimeoutMinutes
		if defaultTimeout == 0 {
			defaultTimeout = githubDefaultTimeoutMinutes
		}
		w.line(2, fmt.Sprintf("timeout-minutes: ${{ matrix.sections.%s.timeoutMinutes || %d }}", GitHubRenderer, defaultTimeout))
	} else if own.TimeoutMinutes > 0 {
		w.line(2, fmt.Sprintf("timeout-minutes: %d", own.TimeoutMinutes))
	}
	if image != "" {
		w.line(2, "container: "+scalar(section.ImageRepository+"@"+image))
	}
	if len(family.Services) > 0 {
		w.line(2, "services:")
		for _, svc := range family.Services {
			if !serviceID.MatchString(svc.Name) {
				return fmt.Errorf("service container %q has a name GitHub does not take as a service's id: letters, digits, hyphens and underscores, not beginning with a digit or a hyphen", svc.Name)
			}
			w.line(3, svc.Name+":")
			w.line(4, "image: "+scalar(svc.Image))
		}
	}

	var packed, values []tasks.Output
	for _, out := range family.Outputs {
		if out.Kind == tasks.OutputPaths || out.Kind == "" {
			packed = append(packed, out)
		} else {
			values = append(values, out)
		}
	}

	var steps []step
	ran := func(s step) step {
		if reuse {
			s.cond = passMissed
		}
		return s
	}
	archives := taskArtifactsEnv
	matrixPassKey := passKey(service, "${{ matrix.name }}")
	switch {
	case reuse:
		archives = taskPassEnv
		var initStep step
		if pending {
			initStep = completeKeyStep("${{ matrix.preKey }}", plan.graph.awaits[name], false)
		} else {
			initStep = step{
				name: "Name the task's directories",
				env:  [][2]string{{taskKeyEnv, "${{ matrix.key }}"}},
				run: strings.Join([]string{
					`test -n "$` + taskKeyEnv + `"`,
					`mkdir -p "$RUNNER_TEMP/task/pass/outputs" "$RUNNER_TEMP/task/uses" "$RUNNER_TEMP/task/artifacts"`,
					`{`,
					`  echo "` + taskKeyEnv + `=$` + taskKeyEnv + `"`,
					`  echo "` + taskPassEnv + `=$RUNNER_TEMP/task/pass"`,
					`  echo "` + taskOutputsEnv + `=$RUNNER_TEMP/task/pass/outputs"`,
					`  echo "` + taskUsesEnv + `=$RUNNER_TEMP/task/uses"`,
					`  echo "` + taskArtifactsEnv + `=$RUNNER_TEMP/task/artifacts"`,
					`} >> "$GITHUB_ENV"`,
				}, "\n"),
			}
		}
		steps = append(steps,
			initStep,
			step{
				name: "Look for a pass under the task's key",
				id:   "pass",
				uses: &actionCacheRestore,
				with: [][2]string{{"path", "${{ env." + taskPassEnv + " }}"}, {"key", matrixPassKey}},
			},
			ran(step{name: "Check out", uses: &actionCheckout}))
	case len(family.Uses) > 0 || len(family.Outputs) > 0:
		steps = append(steps, step{name: "Check out", uses: &actionCheckout}, step{
			name: "Name the task's directories",
			run: strings.Join([]string{
				`mkdir -p "$RUNNER_TEMP/task/outputs" "$RUNNER_TEMP/task/uses" "$RUNNER_TEMP/task/artifacts"`,
				`{`,
				`  echo "` + taskOutputsEnv + `=$RUNNER_TEMP/task/outputs"`,
				`  echo "` + taskUsesEnv + `=$RUNNER_TEMP/task/uses"`,
				`  echo "` + taskArtifactsEnv + `=$RUNNER_TEMP/task/artifacts"`,
				`} >> "$GITHUB_ENV"`,
			}, "\n"),
		})
	default:
		steps = append(steps, step{name: "Check out", uses: &actionCheckout})
	}

	useSteps, err := buildUsesSteps(file, family.Uses, true, ran)
	if err != nil {
		return err
	}
	steps = append(steps, useSteps...)

	steps = append(steps, ran(familyRunStep(family.Run, family.Env, envNames)))

	for _, out := range packed {
		patterns := make([]string, 0, len(out.Paths))
		var used placeholderUsage
		for _, pattern := range out.Paths {
			p, u := shellGlobWithPlaceholders(pattern)
			patterns = append(patterns, p)
			used.merge(u)
		}
		archive := fmt.Sprintf(`"$%s/%s.tar"`, archives, out.Name)
		steps = append(steps, ran(step{
			name:  "Pack " + out.Name,
			shell: "bash",
			env:   used.envPairs(),
			run:   "shopt -s globstar nullglob dotglob\ntar -cf " + archive + " -- " + strings.Join(patterns, " "),
		}))
	}
	if reuse {
		var keep []string
		for _, out := range values {
			keep = append(keep, fmt.Sprintf(`test -f "$%s/%s"`, taskOutputsEnv, out.Name))
		}
		keep = append(keep, fmt.Sprintf(`printf '%%s\n' "$%s" > "$%s/key"`, taskKeyEnv, taskPassEnv))
		steps = append(steps,
			ran(step{name: "Record the pass", run: strings.Join(keep, "\n")}),
			ran(step{
				name: "Keep the pass under the task's key",
				uses: &actionCacheSave,
				with: [][2]string{{"path", "${{ env." + taskPassEnv + " }}"}, {"key", matrixPassKey}},
			}))
	}
	for _, out := range packed {
		steps = append(steps, step{
			name: "Upload " + out.Name,
			uses: &actionUpload,
			with: [][2]string{
				{"name", "${{ matrix.name }}." + out.Name},
				{"path", "${{ env." + archives + " }}/" + out.Name + ".tar"},
				{"if-no-files-found", "error"},
			},
		})
	}
	w.line(2, "steps:")
	for _, s := range steps {
		s.write(w)
	}
	return nil
}

// passKey is the cache key a task's pass is kept under: the workflow's
// service, the task and its input key, which the plan job gives.
func passKey(service, name string) string {
	return "tasks-" + passVersion + "-" + service + "-" + name + "-${{ env." + taskKeyEnv + " }}"
}

// completeKeyStep builds Step 1 for a pending hermetic task or task family:
// it asserts the plan's pre-key and every awaited upstream digest/key are
// present, computes TASK_KEY matching tasks.CompleteKey byte-for-byte,
// prepares the task directories, and exports the TASK_* environment variables
// before actions/cache/restore runs.
func completeKeyStep(preKeyExpr string, awaits []tasks.Await, hasContent bool) step {
	env := [][2]string{{"PRE_KEY", preKeyExpr}}
	lines := []string{`test -n "$PRE_KEY"`}
	var awaitLines []string
	for i, a := range awaits {
		varName := fmt.Sprintf("AWAIT_%d", i+1)
		var expr, prefix string
		if a.By == tasks.AwaitByContent {
			expr = "${{ needs." + a.Task + ".outputs._digest_" + a.Output + " }}"
			prefix = "content"
		} else {
			expr = "${{ needs." + a.Task + ".outputs._key }}"
			prefix = "use"
		}
		env = append(env, [2]string{varName, expr})
		lines = append(lines, fmt.Sprintf(`test -n "$%s"`, varName))
		awaitLines = append(awaitLines, fmt.Sprintf(`    printf '%s %%s %%s %%s\n' %s %s "$%s"`, prefix, shellWord(a.Task), shellWord(a.Output), varName))
	}
	mkdirDirs := `"$RUNNER_TEMP/task/pass/outputs" "$RUNNER_TEMP/task/uses" "$RUNNER_TEMP/task/artifacts"`
	if hasContent {
		mkdirDirs = `"$RUNNER_TEMP/task/pass/outputs" "$RUNNER_TEMP/task/pass/digests" "$RUNNER_TEMP/task/uses" "$RUNNER_TEMP/task/artifacts"`
	}
	lines = append(lines,
		taskKeyEnv+`=$({`,
		`  printf 'superschematic-task-key\n'`,
		`  printf 'pre %s\n' "$PRE_KEY"`,
		`  {`,
	)
	lines = append(lines, awaitLines...)
	lines = append(lines,
		`  } | LC_ALL=C sort`,
		`} | sha256sum | awk '{print $1}')`,
		`test -n "$`+taskKeyEnv+`"`,
		`mkdir -p `+mkdirDirs,
		`{`,
		`  echo "`+taskKeyEnv+`=$`+taskKeyEnv+`"`,
		`  echo "`+taskPassEnv+`=$RUNNER_TEMP/task/pass"`,
		`  echo "`+taskOutputsEnv+`=$RUNNER_TEMP/task/pass/outputs"`,
		`  echo "`+taskUsesEnv+`=$RUNNER_TEMP/task/uses"`,
		`  echo "`+taskArtifactsEnv+`=$RUNNER_TEMP/task/artifacts"`,
		`} >> "$GITHUB_ENV"`,
	)
	return step{
		name: "Complete the task's key",
		env:  env,
		run:  strings.Join(lines, "\n"),
	}
}

// digestPathsStep builds the bash step that computes the canonical content
// digest of a content-keyed paths output, matching tasks.DigestPaths
// byte-for-byte without requiring git.
func digestPathsStep(out tasks.Output, patterns []string) step {
	shopt := "shopt -s nullglob dotglob"
	if hasGlobstar(out.Paths) {
		shopt = "shopt -s globstar nullglob dotglob"
	}
	script := strings.Join([]string{
		`set -euo pipefail`,
		`tmp=$(mktemp)`,
		`found=$(mktemp)`,
		`trap 'rm -f "$tmp" "$found"' EXIT`,
		shopt,
		`for p in ` + strings.Join(patterns, " ") + `; do`,
		`  p="${p%/}"`,
		`  if [[ -z "$p" || ( ! -e "$p" && ! -L "$p" ) ]]; then`,
		`    continue`,
		`  fi`,
		`  find -P "./$p" ! -type d -print0 >> "$found"`,
		`done`,
		`while IFS= read -r -d '' f; do`,
		`  rel="${f#./}"`,
		`  while [[ "$rel" == ./* ]]; do rel="${rel#./}"; done`,
		`  while [[ "$rel" == *//* ]]; do rel="${rel//\/\///}"; done`,
		`  if [ -L "$f" ]; then`,
		`    mode=120000`,
		`    target=$(readlink "$f"; printf x)`,
		`    target="${target%x}"`,
		`    target="${target%$'\n'}"`,
		`    hash=$(printf '%s' "$target" | sha256sum | awk '{print $1}')`,
		`  elif [ -f "$f" ]; then`,
		`    case "$(LC_ALL=C ls -ld -- "$f")" in`,
		`      -??[xs]*) mode=100755 ;;`,
		`      *) mode=100644 ;;`,
		`    esac`,
		`    hash=$(sha256sum < "$f" | awk '{print $1}')`,
		`  else`,
		`    echo "unsupported file type: $rel" >&2`,
		`    exit 1`,
		`  fi`,
		`  printf '%s %s %s\n' "$mode" "$rel" "$hash" >> "$tmp"`,
		`done < "$found"`,
		`test -s "$tmp"`,
		fmt.Sprintf(`LC_ALL=C sort -u "$tmp" | sha256sum | awk '{print $1}' > "$%s/digests/%s"`, taskPassEnv, out.Name),
	}, "\n")
	return step{
		name:  "Digest " + out.Name,
		shell: "bash",
		run:   script,
	}
}

// hasGlobstar reports whether any pattern uses a ** segment.
func hasGlobstar(patterns []string) bool {
	for _, p := range patterns {
		if slices.Contains(strings.Split(p, "/"), "**") {
			return true
		}
	}
	return false
}

// outputOf finds the output a use names, on either a task or a task family.
func outputOf(file *tasks.File, use tasks.Use) (tasks.Output, bool) {
	var outs []tasks.Output
	if use.Family != "" {
		fam, ok := file.Families[use.Family]
		if !ok {
			return tasks.Output{}, false
		}
		outs = fam.Outputs
	} else {
		task, ok := file.Tasks[use.Task]
		if !ok {
			return tasks.Output{}, false
		}
		outs = task.Outputs
	}
	for _, out := range outs {
		if out.Name == use.Output {
			return out, true
		}
	}
	return tasks.Output{}, false
}

// strictJSON decodes data into v and refuses a field v does not hold.
func strictJSON(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// yamlBlock writes a value as block YAML, two spaces an indent and keys
// sorted, and returns its lines.
func yamlBlock(v any) ([]string, error) {
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimRight(b.String(), "\n"), "\n"), nil
}

// shellSafe matches a word a shell reads as itself.
var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// shellWord quotes a word so a shell reads it as itself.
func shellWord(word string) string {
	if shellSafe.MatchString(word) {
		return word
	}
	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}

// shellCommand writes an argument list as the one command a shell runs:
// each argument quoted, so the shell splits, expands and substitutes
// nothing. A task's command starts no shell, and GitHub starts every step
// in one.
func shellCommand(argv []string) string {
	words := make([]string, 0, len(argv))
	for _, arg := range argv {
		words = append(words, shellWord(arg))
	}
	return strings.Join(words, " ")
}

// shellGlob writes a task's pattern for a shell to expand: its `*`, `?`
// and `[...]` as they are and every other run quoted. With bash's
// globstar a `**` segment stands for any number of directories, as it
// does in a pattern.
func shellGlob(pattern string) string {
	var b strings.Builder
	var literal strings.Builder
	flush := func() {
		if literal.Len() > 0 {
			b.WriteString(shellWord(literal.String()))
			literal.Reset()
		}
	}
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; c {
		case '*', '?':
			flush()
			b.WriteByte(c)
		case '[':
			end := strings.IndexByte(pattern[i+1:], ']')
			if end < 0 {
				literal.WriteByte(c)
				continue
			}
			flush()
			b.WriteString(pattern[i : i+end+2])
			i += end + 1
		default:
			literal.WriteByte(c)
		}
	}
	flush()
	return b.String()
}

// ghExprString quotes s as a GitHub Actions expression string literal.
func ghExprString(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

type placeholderUsage struct {
	unit bool
	dir  bool
	file bool
}

func (u *placeholderUsage) merge(other placeholderUsage) {
	u.unit = u.unit || other.unit
	u.dir = u.dir || other.dir
	u.file = u.file || other.file
}

func (u placeholderUsage) hasVar(name string) bool {
	switch name {
	case unitEnv:
		return u.unit
	case unitDirEnv:
		return u.dir
	case unitFileEnv:
		return u.file
	default:
		return false
	}
}

func (u placeholderUsage) envPairs() [][2]string {
	var env [][2]string
	if u.unit {
		env = append(env, [2]string{unitEnv, "${{ matrix.unit }}"})
	}
	if u.dir {
		env = append(env, [2]string{unitDirEnv, "${{ matrix.dir }}"})
	}
	if u.file {
		env = append(env, [2]string{unitFileEnv, "${{ matrix.file }}"})
	}
	return env
}

func placeholderMatrixExpr(envVar string) string {
	switch envVar {
	case unitEnv:
		return "${{ matrix.unit }}"
	case unitDirEnv:
		return "${{ matrix.dir }}"
	case unitFileEnv:
		return "${{ matrix.file }}"
	default:
		return ""
	}
}

var matrixEnvReplacer = strings.NewReplacer(
	"{unit}", "${{ matrix.unit }}",
	"{unit.dir}", "${{ matrix.dir }}",
	"{unit.file}", "${{ matrix.file }}",
)

// matchPlaceholder checks whether s[i:] starts with a recognized family
// placeholder, returning the placeholder's length and shell env var name.
func matchPlaceholder(s string, i int) (int, string, bool) {
	switch {
	case strings.HasPrefix(s[i:], "{unit}"):
		return len("{unit}"), unitEnv, true
	case strings.HasPrefix(s[i:], "{unit.dir}"):
		return len("{unit.dir}"), unitDirEnv, true
	case strings.HasPrefix(s[i:], "{unit.file}"):
		return len("{unit.file}"), unitFileEnv, true
	default:
		return 0, "", false
	}
}

func singleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shellWordWithPlaceholders quotes one argument for a shell while expanding
// {unit}, {unit.dir}, and {unit.file} safely via double-quoted "$UNIT",
// "$UNIT_DIR", and "$UNIT_FILE" variable references.
func shellWordWithPlaceholders(word string) (string, placeholderUsage) {
	var used placeholderUsage
	var b strings.Builder
	var literal strings.Builder
	hasPlaceholder := false
	flush := func() {
		if literal.Len() > 0 {
			b.WriteString(singleQuote(literal.String()))
			literal.Reset()
		}
	}
	for i := 0; i < len(word); {
		if n, envVar, ok := matchPlaceholder(word, i); ok {
			hasPlaceholder = true
			flush()
			b.WriteString(`"$` + envVar + `"`)
			switch envVar {
			case unitEnv:
				used.unit = true
			case unitDirEnv:
				used.dir = true
			case unitFileEnv:
				used.file = true
			}
			i += n
			continue
		}
		literal.WriteByte(word[i])
		i++
	}
	if !hasPlaceholder {
		return shellWord(word), used
	}
	flush()
	return b.String(), used
}

// shellCommandWithPlaceholders writes a family's argument list as a single
// shell command with safe placeholder expansion.
func shellCommandWithPlaceholders(argv []string) (string, placeholderUsage) {
	var used placeholderUsage
	words := make([]string, 0, len(argv))
	for _, arg := range argv {
		w, u := shellWordWithPlaceholders(arg)
		words = append(words, w)
		used.merge(u)
	}
	return strings.Join(words, " "), used
}

// shellGlobWithPlaceholders writes a family output pattern for bash globbing
// while expanding {unit}, {unit.dir}, and {unit.file} via double-quoted shell
// variables so unit values are never split or interpreted as globs.
func shellGlobWithPlaceholders(pattern string) (string, placeholderUsage) {
	var used placeholderUsage
	var b strings.Builder
	var literal strings.Builder
	flush := func() {
		if literal.Len() > 0 {
			b.WriteString(shellWord(literal.String()))
			literal.Reset()
		}
	}
	for i := 0; i < len(pattern); {
		if n, envVar, ok := matchPlaceholder(pattern, i); ok {
			flush()
			b.WriteString(`"$` + envVar + `"`)
			switch envVar {
			case unitEnv:
				used.unit = true
			case unitDirEnv:
				used.dir = true
			case unitFileEnv:
				used.file = true
			}
			i += n
			continue
		}
		switch c := pattern[i]; c {
		case '*', '?':
			flush()
			b.WriteByte(c)
			i++
		case '[':
			end := strings.IndexByte(pattern[i+1:], ']')
			if end < 0 {
				literal.WriteByte(c)
				i++
				continue
			}
			flush()
			b.WriteString(pattern[i : i+end+2])
			i += end + 2
		default:
			literal.WriteByte(c)
			i++
		}
	}
	flush()
	return b.String(), used
}

// familyRunStep builds the Run step of a matrix job, substituting placeholders
// safely in argv via "$UNIT" / "$UNIT_DIR" / "$UNIT_FILE" and in step env via
// ${{ matrix.* }} (which GitHub Actions passes directly to the process
// environment without invoking a shell).
func familyRunStep(argv []string, envMap map[string]string, envNames []string) step {
	cmd, used := shellCommandWithPlaceholders(argv)

	// Detect any env key that collides with a placeholder variable needed by
	// cmd with a different value; keep the real matrix value in step env for
	// argv expansion and pass the user's override as an inline prefix
	// assignment on the command.
	inlineKeys := map[string]bool{}
	for range 3 {
		changed := false
		for _, k := range envNames {
			if inlineKeys[k] || !used.hasVar(k) {
				continue
			}
			resolved := matrixEnvReplacer.Replace(envMap[k])
			if resolved == placeholderMatrixExpr(k) {
				continue
			}
			inlineKeys[k] = true
			_, extra := shellWordWithPlaceholders(envMap[k])
			before := used
			used.merge(extra)
			if used != before {
				changed = true
			}
		}
		if !changed {
			break
		}
	}

	stepEnvMap := map[string]string{}
	for _, kv := range used.envPairs() {
		stepEnvMap[kv[0]] = kv[1]
	}
	var prefixes []string
	for _, k := range envNames {
		if inlineKeys[k] {
			val, _ := shellWordWithPlaceholders(envMap[k])
			prefixes = append(prefixes, k+"="+val)
			continue
		}
		stepEnvMap[k] = matrixEnvReplacer.Replace(envMap[k])
	}
	if len(prefixes) > 0 {
		cmd = strings.Join(prefixes, " ") + " " + cmd
	}
	var stepEnv [][2]string
	for _, k := range slices.Sorted(maps.Keys(stepEnvMap)) {
		stepEnv = append(stepEnv, [2]string{k, stepEnvMap[k]})
	}
	return step{name: "Run", env: stepEnv, run: cmd}
}

var ghPlatformPlaceholderPattern = regexp.MustCompile(`\{[a-zA-Z][a-zA-Z0-9_.-]*\}`)

func substPlatformPlaceholdersForGitHub(s, platform string) string {
	locs := ghPlatformPlaceholderPattern.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	osName, arch := tasks.SplitPlatform(platform)
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		start, end := loc[0], loc[1]
		if start > 0 && s[start-1] == '$' {
			continue
		}
		tok := s[start:end]
		var rep string
		switch tok {
		case "{platform}":
			rep = platform
		case "{platform.os}":
			rep = osName
		case "{platform.arch}":
			rep = arch
		default:
			continue
		}
		b.WriteString(s[last:start])
		b.WriteString(rep)
		last = end
	}
	b.WriteString(s[last:])
	return b.String()
}

func mergeRawSectionsForGitHub(base, override map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	if len(base) == 0 {
		return override, nil
	}
	if len(override) == 0 {
		return base, nil
	}
	out := make(map[string]json.RawMessage, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for _, k := range slices.Sorted(maps.Keys(override)) {
		ovRaw := override[k]
		baseRaw, ok := out[k]
		if !ok {
			out[k] = ovRaw
			continue
		}
		var baseMap, ovMap map[string]any
		if err := json.Unmarshal(baseRaw, &baseMap); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(ovRaw, &ovMap); err != nil {
			return nil, err
		}
		for fk, fv := range ovMap {
			baseMap[fk] = fv
		}
		merged, err := json.Marshal(baseMap)
		if err != nil {
			return nil, err
		}
		out[k] = merged
	}
	return out, nil
}

// expandStaticPlatformsForGitHub expands multi-platform @task declarations into
// concrete <name>-<os>-<arch> tasks, merges @tasks.platforms[p].sections
// beneath task and family sections, and rewrites cross-platform uses/after
// edges for the GitHub Actions renderer.
func expandStaticPlatformsForGitHub(file *tasks.File) (*tasks.File, error) {
	needed := len(file.Platforms) > 0
	if !needed {
		for _, t := range file.Tasks {
			if len(t.Platforms) > 0 {
				needed = true
				break
			}
		}
	}
	if !needed {
		return file, nil
	}

	out := &tasks.File{
		Version:   file.Version,
		Image:     file.Image,
		Toolchain: file.Toolchain,
		Platform:  file.Platform,
		Platforms: file.Platforms,
		Tasks:     make(map[string]tasks.Task, len(file.Tasks)),
		Families:  make(map[string]tasks.Family, len(file.Families)),
		Sections:  file.Sections,
	}

	taskPlatMembers := map[string]map[string]string{}
	taskPlatOrder := map[string][]string{}
	expandedPlatOf := map[string]string{}
	expandedSourceOf := map[string]string{}

	for _, name := range file.Names() {
		t := file.Tasks[name]
		if len(t.Platforms) == 0 {
			effPlat := file.PlatformOf(name)
			if prof, ok := file.Platforms[effPlat]; ok && len(prof.Sections) > 0 {
				merged, err := mergeRawSectionsForGitHub(prof.Sections, t.Sections)
				if err != nil {
					return nil, fmt.Errorf("task %s: sections: %w", name, err)
				}
				t.Sections = merged
			}
			out.Tasks[name] = t
			continue
		}
		plats := append([]string(nil), t.Platforms...)
		sort.Strings(plats)
		platMap := make(map[string]string, len(plats))
		var order []string
		for _, p := range plats {
			concreteName := name + "-" + tasks.PlatformSlug(p)
			if _, exists := file.Tasks[concreteName]; exists {
				return nil, fmt.Errorf("task %s: expanded task %s collides with task %s", name, concreteName, concreteName)
			}
			if _, exists := file.Families[concreteName]; exists {
				return nil, fmt.Errorf("task %s: expanded task %s collides with task family %s", name, concreteName, concreteName)
			}
			if _, exists := out.Tasks[concreteName]; exists {
				return nil, fmt.Errorf("task %s: expanded task %s collides with another expanded task", name, concreteName)
			}
			run := make([]string, len(t.Run))
			for i, arg := range t.Run {
				run[i] = substPlatformPlaceholdersForGitHub(arg, p)
			}
			var env map[string]string
			if len(t.Env) > 0 {
				env = make(map[string]string, len(t.Env))
				for k, v := range t.Env {
					env[k] = substPlatformPlaceholdersForGitHub(v, p)
				}
			}
			var outputs []tasks.Output
			if len(t.Outputs) > 0 {
				outputs = make([]tasks.Output, len(t.Outputs))
				for i, o := range t.Outputs {
					copyOut := o
					if len(o.Paths) > 0 {
						copyOut.Paths = make([]string, len(o.Paths))
						for j, pathPat := range o.Paths {
							copyOut.Paths[j] = substPlatformPlaceholdersForGitHub(pathPat, p)
						}
					}
					outputs[i] = copyOut
				}
			}
			effImg, effTc := file.ResolveEnv(p, t.Image, t.Toolchain)
			sections := t.Sections
			if prof, ok := file.Platforms[p]; ok && len(prof.Sections) > 0 {
				var err error
				sections, err = mergeRawSectionsForGitHub(prof.Sections, t.Sections)
				if err != nil {
					return nil, fmt.Errorf("task %s (%s): sections: %w", name, p, err)
				}
			}
			out.Tasks[concreteName] = tasks.Task{
				Run:       run,
				Inputs:    t.Inputs,
				Uses:      t.Uses,
				After:     t.After,
				Outputs:   outputs,
				Services:  t.Services,
				Env:       env,
				Image:     effImg,
				Toolchain: effTc,
				Platform:  p,
				Hermetic:  t.Hermetic,
				Sections:  sections,
			}
			platMap[p] = concreteName
			order = append(order, concreteName)
			expandedPlatOf[concreteName] = p
			expandedSourceOf[concreteName] = name
		}
		taskPlatMembers[name] = platMap
		taskPlatOrder[name] = order
	}

	resolveTargets := func(consumerName, consumerPlat, target, explicitPlat string) ([]string, error) {
		platMap, isMulti := taskPlatMembers[target]
		if !isMulti {
			if explicitPlat != "" {
				return nil, fmt.Errorf("%s: references %s with platform %q, which does not declare platforms", consumerName, target, explicitPlat)
			}
			return []string{target}, nil
		}
		if explicitPlat != "" {
			member, ok := platMap[explicitPlat]
			if !ok {
				return nil, fmt.Errorf("%s: references %s on platform %q, which %s does not declare", consumerName, target, explicitPlat, target)
			}
			return []string{member}, nil
		}
		if consumerPlat != "" {
			member, ok := platMap[consumerPlat]
			if !ok {
				return nil, fmt.Errorf("%s: references %s on platform %q, which %s does not declare", consumerName, target, consumerPlat, target)
			}
			return []string{member}, nil
		}
		return taskPlatOrder[target], nil
	}

	rewriteUses := func(consumerName, consumerPlat string, uses []tasks.Use) ([]tasks.Use, error) {
		if len(uses) == 0 {
			return uses, nil
		}
		var rewritten []tasks.Use
		for _, u := range uses {
			if u.Task == "" {
				rewritten = append(rewritten, u)
				continue
			}
			targets, err := resolveTargets(consumerName, consumerPlat, u.Task, u.Platform)
			if err != nil {
				return nil, err
			}
			for _, target := range targets {
				rewritten = append(rewritten, tasks.Use{Task: target, Output: u.Output})
			}
		}
		return rewritten, nil
	}

	for _, name := range out.Names() {
		t := out.Tasks[name]
		consumerPlat := ""
		if expandedSourceOf[name] != "" {
			consumerPlat = expandedPlatOf[name]
		}
		rewrittenUses, err := rewriteUses("task "+name, consumerPlat, t.Uses)
		if err != nil {
			return nil, err
		}
		t.Uses = rewrittenUses
		if len(t.After) > 0 {
			seen := map[string]bool{}
			var rewrittenAfter []string
			for _, a := range t.After {
				targets, err := resolveTargets("task "+name, consumerPlat, a, "")
				if err != nil {
					return nil, err
				}
				for _, target := range targets {
					if !seen[target] {
						seen[target] = true
						rewrittenAfter = append(rewrittenAfter, target)
					}
				}
			}
			sort.Strings(rewrittenAfter)
			t.After = rewrittenAfter
		}
		out.Tasks[name] = t
	}

	for _, famName := range file.FamilyNames() {
		f := file.Families[famName]
		effPlat := file.PlatformOfFamily(famName)
		if prof, ok := file.Platforms[effPlat]; ok && len(prof.Sections) > 0 {
			merged, err := mergeRawSectionsForGitHub(prof.Sections, f.Sections)
			if err != nil {
				return nil, fmt.Errorf("task family %s: sections: %w", famName, err)
			}
			f.Sections = merged
		}
		rewrittenUses, err := rewriteUses("task family "+famName, "", f.Uses)
		if err != nil {
			return nil, err
		}
		f.Uses = rewrittenUses
		if len(f.After) > 0 {
			var rewrittenAfter []tasks.FamilyAfter
			for _, a := range f.After {
				if a.Task == "" {
					rewrittenAfter = append(rewrittenAfter, a)
					continue
				}
				targets, err := resolveTargets("task family "+famName, "", a.Task, a.Platform)
				if err != nil {
					return nil, err
				}
				for _, target := range targets {
					rewrittenAfter = append(rewrittenAfter, tasks.FamilyAfter{Task: target})
				}
			}
			f.After = rewrittenAfter
		}
		out.Families[famName] = f
	}
	return out, nil
}
