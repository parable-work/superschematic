package ir

import (
	"sort"
	"strings"
	"unicode"
)

// The Tasks kind (D203, amended): a schema of kind Tasks declares the work a
// commit of its repository needs. Its classes are declarations, as a Stack
// schema's are: `@task` from `@superschematic/tasks` writes a [TaskDecl] on
// its class's TypeDef, `@taskFamily` a [TaskFamilyDecl], and `@tasks` a
// [TasksDecl]. [TasksOf] assembles them into the schema's [Tasks], with each
// edge's class read as its task's or family's name. The task file the build
// writes, the input key and the plan are made from that value (the public
// `tasks` package and internal/tasks).

// TaskOutputKind is what a task's output is.
type TaskOutputKind string

// The output kinds. An output of kind paths is the files the task writes
// at its paths; an image is an image's digest; a value is a string. A
// runner stores each under the task's name and key on a trusted pass, and
// puts it in place for a task that uses it.
const (
	TaskOutputPaths TaskOutputKind = "paths"
	TaskOutputImage TaskOutputKind = "image"
	TaskOutputValue TaskOutputKind = "value"
)

// TaskOutputKeyBy controls how a task's output enters a downstream
// task's key (#920).
type TaskOutputKeyBy string

const (
	TaskOutputKeyByKey     TaskOutputKeyBy = "key"
	TaskOutputKeyByContent TaskOutputKeyBy = "content"
)

// TaskPathInput is the kind of the core's path input: tracked files by
// path or glob. TaskSchemaInput is the kind of the core's schema-service
// input: a service's sources with all it reaches.
const (
	TaskPathInput   = "path"
	TaskSchemaInput = "schema"
)

// TaskPlatformProfile holds per-platform defaults declared on `@tasks` (#1142):
// a container image or non-container toolchain digest (mutually exclusive) and
// default task sections for that platform.
type TaskPlatformProfile struct {
	Image     string                    `json:"image,omitempty" yaml:"image,omitempty"`
	Toolchain string                    `json:"toolchain,omitempty" yaml:"toolchain,omitempty"`
	Sections  map[string]map[string]any `json:"sections,omitempty" yaml:"sections,omitempty"`
}

// TasksDecl is the `@tasks` declaration of a Tasks schema's class: the
// defaults of every task, and each section's part that belongs to the
// file, keyed by the section's name. A schema has at most one.
type TasksDecl struct {
	// Image is the digest of the image a task runs from unless it names
	// its own, `sha256:<64 hex>`. The plan command ships in it.
	Image string `json:"image,omitempty" yaml:"image,omitempty"`

	// Toolchain is the digest of a pinned non-container toolchain
	// environment a task runs with unless it names its own, `sha256:<64 hex>`.
	// Mutually exclusive with Image.
	Toolchain string `json:"toolchain,omitempty" yaml:"toolchain,omitempty"`

	// Platform is the platform a task runs on unless it names its own, as
	// `linux/amd64`.
	Platform string `json:"platform,omitempty" yaml:"platform,omitempty"`

	// Platforms holds per-platform default profiles keyed by platform string
	// (#1142).
	Platforms map[string]TaskPlatformProfile `json:"platforms,omitempty" yaml:"platforms,omitempty"`

	// Sections holds each section's file part, which the core checks
	// against the section's schema and copies into the task file.
	Sections map[string]map[string]any `json:"sections,omitempty" yaml:"sections,omitempty"`
}

// TaskDecl is the `@task` declaration of a Tasks schema's class: one unit
// of work. Run, Inputs, Uses, Outputs, Services, Env, Image, Platform and
// Hermetic are the work fields, which the input key reads. After orders the
// plan and Sections belongs to the forges that read it; neither enters the
// key.
type TaskDecl struct {
	// Name is the task's name when it is not the class's in kebab case.
	Name string `json:"name,omitempty" yaml:"name,omitempty"`

	// Run is the command, an argument list. Nothing starts a shell: a task
	// that wants one says `["bash", "-c", "..."]`.
	Run []string `json:"run" yaml:"run"`

	// Inputs are what the task reads of the commit, each by a resolver's
	// kind.
	Inputs []TaskInput `json:"inputs,omitempty" yaml:"inputs,omitempty"`

	// Uses are the outputs of other tasks this one reads.
	Uses []TaskUse `json:"uses,omitempty" yaml:"uses,omitempty"`

	// After names the classes of the tasks that must pass before this one
	// starts, and from which it reads nothing.
	After []string `json:"after,omitempty" yaml:"after,omitempty"`

	// Outputs are the named results the task declares.
	Outputs []TaskOutput `json:"outputs,omitempty" yaml:"outputs,omitempty"`

	// TestReports are test reports ingested and validated after the task runs.
	TestReports []TaskTestReport `json:"testReports,omitempty" yaml:"testReports,omitempty"`

	// Services are the service containers the task runs beside, each by
	// its image's digest.
	Services []TaskService `json:"services,omitempty" yaml:"services,omitempty"`

	// Env is the environment the command starts with.
	Env map[string]string `json:"env,omitempty" yaml:"env,omitempty"`

	// Image, Toolchain, Platform, and Platforms replace the file's defaults
	// for this task.
	Image     string   `json:"image,omitempty" yaml:"image,omitempty"`
	Toolchain string   `json:"toolchain,omitempty" yaml:"toolchain,omitempty"`
	Platform  string   `json:"platform,omitempty" yaml:"platform,omitempty"`
	Platforms []string `json:"platforms,omitempty" yaml:"platforms,omitempty"`

	// Hermetic is false for a task whose result its inputs do not decide:
	// it has no key and is never reused. Unset is true.
	Hermetic *bool `json:"hermetic,omitempty" yaml:"hermetic,omitempty"`

	// Sections holds each section's part that belongs to this task.
	Sections map[string]map[string]any `json:"sections,omitempty" yaml:"sections,omitempty"`
}

// TaskFamilyOver declares the units a task family expands over: a unit
// resolver's kind and spec, optional path filters, unit naming mode, and
// whether an empty expansion is permitted.
type TaskFamilyOver struct {
	Kind       string         `json:"kind" yaml:"kind"`
	Spec       map[string]any `json:"spec,omitempty" yaml:"spec,omitempty"`
	Include    []string       `json:"include,omitempty" yaml:"include,omitempty"`
	Exclude    []string       `json:"exclude,omitempty" yaml:"exclude,omitempty"`
	Holds      []string       `json:"holds,omitempty" yaml:"holds,omitempty"`
	Name       string         `json:"name,omitempty" yaml:"name,omitempty"`
	AllowEmpty bool           `json:"allowEmpty,omitempty" yaml:"allowEmpty,omitempty"`
}

// TaskFamilyAfter is one ordering edge of a task family: a task or another
// task family that must pass before each unit starts. Task and Family hold
// class names in a declaration and resolved task/family names in a
// [TaskFamily].
type TaskFamilyAfter struct {
	Task     string `json:"task,omitempty" yaml:"task,omitempty"`
	Family   string `json:"family,omitempty" yaml:"family,omitempty"`
	By       string `json:"by,omitempty" yaml:"by,omitempty"`
	Optional bool   `json:"optional,omitempty" yaml:"optional,omitempty"`
	Platform string `json:"platform,omitempty" yaml:"platform,omitempty"`
}

// TaskFamilyUnitOverride holds per-unit overrides for one expanded member of a
// task family (#1138). Uses and After hold class names in a declaration and
// resolved task/family names in a [TaskFamily].
type TaskFamilyUnitOverride struct {
	Run      []string                  `json:"run,omitempty" yaml:"run,omitempty"`
	Inputs   []TaskInput               `json:"inputs,omitempty" yaml:"inputs,omitempty"`
	Uses     []TaskUse                 `json:"uses,omitempty" yaml:"uses,omitempty"`
	After    []TaskFamilyAfter         `json:"after,omitempty" yaml:"after,omitempty"`
	Env      map[string]string         `json:"env,omitempty" yaml:"env,omitempty"`
	Sections map[string]map[string]any `json:"sections,omitempty" yaml:"sections,omitempty"`
}

// TaskFamilyDecl is the `@taskFamily` declaration of a Tasks schema's class:
// one template expanded over discovered units. Run, Env values, and Output
// paths may carry `{unit}`, `{unit.dir}`, and `{unit.file}` placeholders.
type TaskFamilyDecl struct {
	Name          string                               `json:"name,omitempty" yaml:"name,omitempty"`
	Over          TaskFamilyOver                       `json:"over" yaml:"over"`
	Run           []string                             `json:"run" yaml:"run"`
	Inputs        []TaskInput                          `json:"inputs,omitempty" yaml:"inputs,omitempty"`
	Uses          []TaskUse                            `json:"uses,omitempty" yaml:"uses,omitempty"`
	After         []TaskFamilyAfter                    `json:"after,omitempty" yaml:"after,omitempty"`
	Outputs       []TaskOutput                         `json:"outputs,omitempty" yaml:"outputs,omitempty"`
	TestReports   []TaskTestReport                     `json:"testReports,omitempty" yaml:"testReports,omitempty"`
	Services      []TaskService                        `json:"services,omitempty" yaml:"services,omitempty"`
	Env           map[string]string                    `json:"env,omitempty" yaml:"env,omitempty"`
	Image         string                               `json:"image,omitempty" yaml:"image,omitempty"`
	Toolchain     string                               `json:"toolchain,omitempty" yaml:"toolchain,omitempty"`
	Platform      string                               `json:"platform,omitempty" yaml:"platform,omitempty"`
	Platforms     []string                             `json:"platforms,omitempty" yaml:"platforms,omitempty"`
	Hermetic      *bool                                `json:"hermetic,omitempty" yaml:"hermetic,omitempty"`
	Sections      map[string]map[string]any            `json:"sections,omitempty" yaml:"sections,omitempty"`
	UnitSections  map[string]map[string]map[string]any `json:"unitSections,omitempty" yaml:"unitSections,omitempty"`
	UnitOverrides map[string]TaskFamilyUnitOverride    `json:"unitOverrides,omitempty" yaml:"unitOverrides,omitempty"`
}

// TaskInput is one input of a task: a resolver's kind and the spec the
// resolver reads, an object as the data forms decode it. A kind that takes
// no spec has none.
type TaskInput struct {
	Kind string         `json:"kind" yaml:"kind"`
	Spec map[string]any `json:"spec,omitempty" yaml:"spec,omitempty"`
}

// TaskUse is one output of another task or task family that a task or family
// reads. Task and Family hold class names in a declaration and resolved
// task/family names in a [Task] or [TaskFamily].
type TaskUse struct {
	Task     string `json:"task,omitempty" yaml:"task,omitempty"`
	Family   string `json:"family,omitempty" yaml:"family,omitempty"`
	Output   string `json:"output" yaml:"output"`
	By       string `json:"by,omitempty" yaml:"by,omitempty"`
	Optional bool   `json:"optional,omitempty" yaml:"optional,omitempty"`
	Platform string `json:"platform,omitempty" yaml:"platform,omitempty"`
}

// TaskOutput is one named result of a task. Paths are the files an output
// of kind paths holds, slash-separated and relative to the repository
// root, each a path or a glob; the other kinds have none. KeyBy controls
// how the output enters a downstream task's key: by this task's key
// (default) or by the output's content digest (#920).
type TaskOutput struct {
	Name  string          `json:"name" yaml:"name"`
	Kind  TaskOutputKind  `json:"kind,omitempty" yaml:"kind,omitempty"`
	Paths []string        `json:"paths,omitempty" yaml:"paths,omitempty"`
	KeyBy TaskOutputKeyBy `json:"keyBy,omitempty" yaml:"keyBy,omitempty"`
}

// OutputKind is the output's kind, paths when it is unset.
func (o TaskOutput) OutputKind() TaskOutputKind {
	if o.Kind == "" {
		return TaskOutputPaths
	}
	return o.Kind
}

// OutputKeyBy controls how this output enters a downstream task's key,
// key when it is unset.
func (o TaskOutput) OutputKeyBy() TaskOutputKeyBy {
	if o.KeyBy == "" {
		return TaskOutputKeyByKey
	}
	return o.KeyBy
}

// TaskService is one service container: the name the task reaches it by
// and its image, `<repository>@sha256:<64 hex>`.
type TaskService struct {
	Name       string   `json:"name" yaml:"name"`
	Image      string   `json:"image" yaml:"image"`
	Command    []string `json:"command,omitempty" yaml:"command,omitempty"`
	Privileged bool     `json:"privileged,omitempty" yaml:"privileged,omitempty"`
}

// TaskTestReportFormat identifies the encoding of a declared test report.
type TaskTestReportFormat string

// Supported test report formats.
const (
	TaskTestReportJUnit TaskTestReportFormat = "junit"
)

// TaskTestReport declares test report files produced by a task and optional
// assertions enforced after the task runs.
type TaskTestReport struct {
	Format             TaskTestReportFormat `json:"format" yaml:"format"`
	Paths              []string             `json:"paths" yaml:"paths"`
	MinTests           int                  `json:"minTests,omitempty" yaml:"minTests,omitempty"`
	MinPassed          int                  `json:"minPassed,omitempty" yaml:"minPassed,omitempty"`
	ForbidSkipPatterns []string             `json:"forbidSkipPatterns,omitempty" yaml:"forbidSkipPatterns,omitempty"`
}

// Tasks is what a Tasks schema declares, assembled by [TasksOf].
type Tasks struct {
	// Service is the schema's name.
	Service string

	// Image, Toolchain, Platform, and Platforms are the defaults `@tasks` gives.
	Image     string
	Toolchain string
	Platform  string
	Platforms map[string]TaskPlatformProfile

	// Sections is each section's file part.
	Sections map[string]map[string]any

	// Tasks are the declared tasks, sorted by name.
	Tasks []*Task

	// Families are the declared task families, sorted by name.
	Families []*TaskFamily
}

// Task is one declared task with its edges read: Uses and After hold task
// or family names, and Image, Platform and Hermetic the values in effect.
type Task struct {
	Name string

	// Class is the declaring class, and File the schema file that holds
	// it.
	Class string
	File  string

	Run         []string
	Inputs      []TaskInput
	Uses        []TaskUse
	After       []string
	Outputs     []TaskOutput
	TestReports []TaskTestReport
	Services    []TaskService
	Env         map[string]string
	Image       string
	Toolchain   string
	Platform    string
	Platforms   []string
	Hermetic    bool
	Sections    map[string]map[string]any

	// OwnImage, OwnToolchain, and OwnPlatform report that the task names its
	// own image, toolchain, or platform, not the file's default.
	OwnImage     bool
	OwnToolchain bool
	OwnPlatform  bool
}

// TaskFamily is one declared task family with its edges read: Uses and After
// hold resolved task or family names, and Image, Toolchain, Platform and
// Hermetic the values in effect.
type TaskFamily struct {
	Name string

	// Class is the declaring class, and File the schema file that holds
	// it.
	Class string
	File  string

	Over          TaskFamilyOver
	Run           []string
	Inputs        []TaskInput
	Uses          []TaskUse
	After         []TaskFamilyAfter
	Outputs       []TaskOutput
	TestReports   []TaskTestReport
	Services      []TaskService
	Env           map[string]string
	Image         string
	Toolchain     string
	Platform      string
	Platforms     []string
	Hermetic      bool
	Sections      map[string]map[string]any
	UnitSections  map[string]map[string]map[string]any
	UnitOverrides map[string]TaskFamilyUnitOverride

	// OwnImage, OwnToolchain, and OwnPlatform report that the family names
	// its own image, toolchain, or platform, not the file's default.
	OwnImage     bool
	OwnToolchain bool
	OwnPlatform  bool
}

// Task returns the task named name, or nil.
func (t *Tasks) Task(name string) *Task {
	if t == nil {
		return nil
	}
	for _, task := range t.Tasks {
		if task.Name == name {
			return task
		}
	}
	return nil
}

// Family returns the task family named name, or nil.
func (t *Tasks) Family(name string) *TaskFamily {
	if t == nil {
		return nil
	}
	for _, family := range t.Families {
		if family.Name == name {
			return family
		}
	}
	return nil
}

// Output returns the task's output named name.
func (t *Task) Output(name string) (TaskOutput, bool) {
	for _, out := range t.Outputs {
		if out.Name == name {
			return out, true
		}
	}
	return TaskOutput{}, false
}

// Output returns the task family's output named name.
func (f *TaskFamily) Output(name string) (TaskOutput, bool) {
	for _, out := range f.Outputs {
		if out.Name == name {
			return out, true
		}
	}
	return TaskOutput{}, false
}

// TaskName is the name of the task a class declares: the declaration's
// name, or the class's in kebab case (`SchemaBuild` is `schema-build`).
func TaskName(class string, decl *TaskDecl) string {
	if decl != nil && decl.Name != "" {
		return decl.Name
	}
	runes := []rune(class)
	var b strings.Builder
	for i, r := range runes {
		if unicode.IsUpper(r) {
			if i > 0 {
				prev := runes[i-1]
				nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
				if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
					b.WriteByte('-')
				}
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		if r == '_' {
			b.WriteByte('-')
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// TasksOf assembles the tasks and task families a Tasks schema declares. It
// reads the first `@tasks` class by name for the defaults, every `@task`
// class, and every `@taskFamily` class. An edge that names a class with no
// `@task` or `@taskFamily` keeps the class's name, so the Tasks kind's
// verification can name it. It checks nothing itself, and returns nil when
// the schema declares none.
func TasksOf(schema *Schema) *Tasks {
	if schema == nil {
		return nil
	}
	classes := make([]string, 0, len(schema.Types))
	for name := range schema.Types {
		classes = append(classes, name)
	}
	sort.Strings(classes)
	out := &Tasks{Service: schema.Name}
	found, defaults := false, false
	taskNames := map[string]string{}
	familyNames := map[string]string{}
	for _, class := range classes {
		td := schema.Types[class]
		if td == nil {
			continue
		}
		if td.Tasks != nil && !defaults {
			defaults, found = true, true
			out.Image, out.Toolchain, out.Platform, out.Platforms, out.Sections = td.Tasks.Image, td.Tasks.Toolchain, td.Tasks.Platform, td.Tasks.Platforms, td.Tasks.Sections
		}
		if td.Task != nil {
			found = true
			taskNames[class] = TaskName(class, td.Task)
		}
		if td.TaskFamily != nil {
			found = true
			if td.TaskFamily.Name != "" {
				familyNames[class] = td.TaskFamily.Name
			} else {
				familyNames[class] = TaskName(class, nil)
			}
		}
	}
	if !found {
		return nil
	}
	nameOf := func(class string) string {
		if name, ok := taskNames[class]; ok {
			return name
		}
		if name, ok := familyNames[class]; ok {
			return name
		}
		return class
	}
	resolveUse := func(use TaskUse) TaskUse {
		resolved := TaskUse{
			Output:   use.Output,
			By:       use.By,
			Optional: use.Optional,
			Platform: use.Platform,
		}
		if use.Task != "" {
			resolved.Task = nameOf(use.Task)
		}
		if use.Family != "" {
			resolved.Family = nameOf(use.Family)
		}
		return resolved
	}
	resolveFamilyAfter := func(after TaskFamilyAfter) TaskFamilyAfter {
		resolved := TaskFamilyAfter{
			By:       after.By,
			Optional: after.Optional,
			Platform: after.Platform,
		}
		if after.Task != "" && after.Family == "" {
			if name, ok := taskNames[after.Task]; ok {
				resolved.Task = name
			} else if name, ok := familyNames[after.Task]; ok {
				resolved.Family = name
			} else {
				resolved.Task = after.Task
			}
			return resolved
		}
		if after.Task != "" {
			resolved.Task = nameOf(after.Task)
		}
		if after.Family != "" {
			resolved.Family = nameOf(after.Family)
		}
		return resolved
	}
	resolveEnvForPlatform := func(platform string) (image, toolchain string) {
		if platform != "" {
			if prof, ok := out.Platforms[platform]; ok {
				if prof.Image != "" || prof.Toolchain != "" {
					return prof.Image, prof.Toolchain
				}
			}
		}
		return out.Image, out.Toolchain
	}
	for _, class := range classes {
		td := schema.Types[class]
		if td == nil {
			continue
		}
		if decl := td.Task; decl != nil {
			task := &Task{
				Name:         taskNames[class],
				Class:        class,
				File:         td.Owner,
				Run:          decl.Run,
				Inputs:       decl.Inputs,
				Outputs:      decl.Outputs,
				TestReports:  decl.TestReports,
				Services:     decl.Services,
				Env:          decl.Env,
				Image:        decl.Image,
				Toolchain:    decl.Toolchain,
				Platform:     decl.Platform,
				Platforms:    decl.Platforms,
				Hermetic:     decl.Hermetic == nil || *decl.Hermetic,
				Sections:     decl.Sections,
				OwnImage:     decl.Image != "",
				OwnToolchain: decl.Toolchain != "",
				OwnPlatform:  decl.Platform != "",
			}
			if task.Platform == "" && len(task.Platforms) == 0 {
				task.Platform = out.Platform
			}
			if !task.OwnImage && !task.OwnToolchain && len(task.Platforms) == 0 {
				task.Image, task.Toolchain = resolveEnvForPlatform(task.Platform)
			}
			for _, use := range decl.Uses {
				task.Uses = append(task.Uses, resolveUse(use))
			}
			for _, after := range decl.After {
				task.After = append(task.After, nameOf(after))
			}
			out.Tasks = append(out.Tasks, task)
		}
		if decl := td.TaskFamily; decl != nil {
			family := &TaskFamily{
				Name:         familyNames[class],
				Class:        class,
				File:         td.Owner,
				Over:         decl.Over,
				Run:          decl.Run,
				Inputs:       decl.Inputs,
				Outputs:      decl.Outputs,
				TestReports:  decl.TestReports,
				Services:     decl.Services,
				Env:          decl.Env,
				Image:        decl.Image,
				Toolchain:    decl.Toolchain,
				Platform:     decl.Platform,
				Platforms:    decl.Platforms,
				Hermetic:     decl.Hermetic == nil || *decl.Hermetic,
				Sections:     decl.Sections,
				UnitSections: decl.UnitSections,
				OwnImage:     decl.Image != "",
				OwnToolchain: decl.Toolchain != "",
				OwnPlatform:  decl.Platform != "",
			}
			if family.Platform == "" && len(family.Platforms) == 0 {
				family.Platform = out.Platform
			}
			if !family.OwnImage && !family.OwnToolchain && len(family.Platforms) == 0 {
				family.Image, family.Toolchain = resolveEnvForPlatform(family.Platform)
			}
			for _, use := range decl.Uses {
				family.Uses = append(family.Uses, resolveUse(use))
			}
			for _, after := range decl.After {
				family.After = append(family.After, resolveFamilyAfter(after))
			}
			if len(decl.UnitOverrides) > 0 {
				family.UnitOverrides = make(map[string]TaskFamilyUnitOverride, len(decl.UnitOverrides))
				for unit, ov := range decl.UnitOverrides {
					resolved := TaskFamilyUnitOverride{
						Run:      ov.Run,
						Inputs:   ov.Inputs,
						Env:      ov.Env,
						Sections: ov.Sections,
					}
					for _, use := range ov.Uses {
						resolved.Uses = append(resolved.Uses, resolveUse(use))
					}
					for _, after := range ov.After {
						resolved.After = append(resolved.After, resolveFamilyAfter(after))
					}
					family.UnitOverrides[unit] = resolved
				}
			}
			out.Families = append(out.Families, family)
		}
	}
	sort.SliceStable(out.Tasks, func(i, j int) bool { return out.Tasks[i].Name < out.Tasks[j].Name })
	sort.SliceStable(out.Families, func(i, j int) bool { return out.Families[i].Name < out.Families[j].Name })
	return out
}
