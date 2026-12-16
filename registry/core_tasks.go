package registry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/tasks"
)

// pkgTasks is the authoring package of the Tasks kind's decorators, @tasks
// and @task (D203).
const pkgTasks = "@superschematic/tasks"

// tasksGenerator is the Tasks kind's one generator: it writes the task
// file. It is registered by generator.RegisterCore, with the other core
// generators.
const tasksGenerator = "tasks"

// tasksKind is the core Tasks kind (D203): the work a commit of a
// repository needs. Its schema declares each task with @task, a class per
// task, and the defaults of all of them with @tasks. Like a Stack's, its
// classes declare: they hold no fields and are no language's types, so the
// kind's one generator writes the task file. Nothing names a Tasks
// service, so it has no sentinel. A schema input may name its service by
// the service's handle, so its schema files import its siblings'
// sentinels, which names them and references no type of theirs. Its
// verification reads the registry, for the input kinds and the sections
// an extension registers.
func tasksKind(r *Registry) KindSpec {
	return KindSpec{
		Name:       string(ir.SchemaKindTasks),
		StructRole: ir.RoleEmbeddedStruct,
		ForbiddenPackages: map[string]bool{
			pkgAPI:   true,
			pkgDB:    true,
			pkgStack: true,
		},
		Pipeline:                []string{tasksGenerator},
		NoSentinel:              true,
		ImportsSiblingSentinels: true,
		Verify:                  func(schema *ir.Schema, rep VerifyReporter) { verifyTasks(r, schema, rep) },
		// A build of a Tasks service reads no key of the naming file beyond
		// what every build reads: the task file is the schema's, its
		// sections are [tasks]'s, and the github renderer reads the file
		// alone. cli's TestATasksBuildReadsOnlyTheNamingKeysItDeclares
		// holds this to a build of a Tasks service under each key changed.
		NamingKeys: []string{},
	}
}

// taskClassSchema is the JSON Schema of the place that takes a task's
// class: a class reference in every form.
const taskClassSchema = `{"type":"object","required":["class"],"additionalProperties":false,"properties":{"class":{"type":"string","minLength":1}}}`

// taskSectionsSchema is the JSON Schema of a declaration's `sections`: an
// object per section, which the section's own schema then checks.
const taskSectionsSchema = `{"type":"object","additionalProperties":{"type":"object"}}`

// taskUnitSectionsSchema is the JSON Schema of a family's `unitSections`:
// unit name -> section name -> section object.
const taskUnitSectionsSchema = `{"type":"object","additionalProperties":` + taskSectionsSchema + `}`

const taskFamilyUsesSchema = `{"type": "array", "items": {"oneOf": [
	{
		"type": "object", "required": ["task", "output"], "additionalProperties": false,
		"properties": {"task": ` + taskClassSchema + `, "output": {"type": "string", "minLength": 1}, "by": {"enum": ["covering"]}, "platform": {"type": "string", "minLength": 1}}
	},
	{
		"type": "object", "required": ["family", "output"], "additionalProperties": false,
		"properties": {
			"family": ` + taskClassSchema + `,
			"output": {"type": "string", "minLength": 1},
			"by": {"enum": ["unit", "covering", "package"]},
			"optional": {"type": "boolean"},
			"platform": {"type": "string", "minLength": 1}
		}
	}
]}}`

const taskFamilyAfterSchema = `{"type": "array", "items": {"oneOf": [
	` + taskClassSchema + `,
	{
		"type": "object", "required": ["task"], "additionalProperties": false,
		"properties": {
			"task": ` + taskClassSchema + `,
			"platform": {"type": "string", "minLength": 1}
		}
	},
	{
		"type": "object", "required": ["family"], "additionalProperties": false,
		"properties": {
			"family": ` + taskClassSchema + `,
			"by": {"enum": ["unit"]},
			"optional": {"type": "boolean"},
			"platform": {"type": "string", "minLength": 1}
		}
	}
]}}`

const taskPlatformProfilesSchema = `{"type": "object", "additionalProperties": {
	"type": "object",
	"additionalProperties": false,
	"properties": {
		"image": {"type": "string", "minLength": 1},
		"toolchain": {"type": "string", "minLength": 1},
		"sections": ` + taskSectionsSchema + `
	}
}}`

const taskUnitOverridesSchema = `{"type": "object", "additionalProperties": {
	"type": "object",
	"additionalProperties": false,
	"properties": {
		"run": {"type": "array", "minItems": 1, "items": {"type": "string"}},
		"inputs": ` + taskInputsSchema + `,
		"uses": ` + taskFamilyUsesSchema + `,
		"after": ` + taskFamilyAfterSchema + `,
		"env": {"type": "object", "additionalProperties": {"type": "string"}},
		"sections": ` + taskSectionsSchema + `
	}
}}`

const taskInputsSchema = `{"type": "array", "items": {"oneOf": [
	{"type": "string", "minLength": 1},
	{"type": "object", "required": ["kind"], "additionalProperties": false, "properties": {"kind": {"type": "string", "minLength": 1}, "spec": {"type": "object"}}}
]}}`

const taskOutputsSchema = `{"type": "array", "items": {
	"type": "object", "required": ["name"], "additionalProperties": false,
	"properties": {
		"name": {"type": "string", "minLength": 1},
		"kind": {"enum": ["paths", "image", "value"]},
		"paths": {"type": "array", "items": {"type": "string", "minLength": 1}},
		"keyBy": {"enum": ["key", "content"]}
	}
}}`

const taskTestReportsSchema = `{"type": "array", "items": {
	"type": "object", "required": ["format", "paths"], "additionalProperties": false,
	"properties": {
		"format": {"enum": ["junit"]},
		"paths": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}},
		"minTests": {"type": "integer", "minimum": 0},
		"minPassed": {"type": "integer", "minimum": 0},
		"forbidSkipPatterns": {"type": "array", "items": {"type": "string", "minLength": 1}}
	}
}}`

const taskServicesSchema = `{"type": "array", "items": {
	"type": "object", "required": ["name", "image"], "additionalProperties": false,
	"properties": {
		"name": {"type": "string", "minLength": 1},
		"image": {"type": "string", "minLength": 1},
		"command": {"type": "array", "minItems": 1, "items": {"type": "string"}},
		"privileged": {"type": "boolean"}
	}
}}`

var (
	tasksArgs = json.RawMessage(`{
		"type": "object",
		"additionalProperties": false,
		"properties": {
			"image": {"type": "string", "minLength": 1},
			"toolchain": {"type": "string", "minLength": 1},
			"platform": {"type": "string", "minLength": 1},
			"platforms": ` + taskPlatformProfilesSchema + `,
			"sections": ` + taskSectionsSchema + `
		}
	}`)
	taskArgs = json.RawMessage(`{
		"type": "object",
		"required": ["run"],
		"additionalProperties": false,
		"properties": {
			"name": {"type": "string", "minLength": 1},
			"run": {"type": "array", "minItems": 1, "items": {"type": "string"}},
			"inputs": ` + taskInputsSchema + `,
			"uses": {"type": "array", "items": {"oneOf": [
				{
					"type": "object", "required": ["task", "output"], "additionalProperties": false,
					"properties": {"task": ` + taskClassSchema + `, "output": {"type": "string", "minLength": 1}, "by": {"enum": ["covering"]}, "platform": {"type": "string", "minLength": 1}}
				},
				{
					"type": "object", "required": ["family", "output"], "additionalProperties": false,
					"properties": {"family": ` + taskClassSchema + `, "output": {"type": "string", "minLength": 1}, "by": {"enum": ["covering", "package"]}, "platform": {"type": "string", "minLength": 1}}
				}
			]}},
			"after": {"type": "array", "items": ` + taskClassSchema + `},
			"outputs": ` + taskOutputsSchema + `,
			"testReports": ` + taskTestReportsSchema + `,
			"services": ` + taskServicesSchema + `,
			"env": {"type": "object", "additionalProperties": {"type": "string"}},
			"image": {"type": "string", "minLength": 1},
			"toolchain": {"type": "string", "minLength": 1},
			"platform": {"type": "string", "minLength": 1},
			"platforms": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}},
			"hermetic": {"type": "boolean"},
			"sections": ` + taskSectionsSchema + `
		}
	}`)
	taskFamilyArgs = json.RawMessage(`{
		"type": "object",
		"required": ["over"],
		"oneOf": [{"required": ["run"]}, {"required": ["action"]}],
		"additionalProperties": false,
		"properties": {
			"name": {"type": "string", "minLength": 1},
			"action": {"type": "string", "minLength": 1},
			"over": {
				"type": "object",
				"required": ["kind"],
				"additionalProperties": false,
				"properties": {
					"kind": {"type": "string", "minLength": 1},
					"spec": {"type": "object"},
					"include": {"type": "array", "items": {"type": "string", "minLength": 1}},
					"exclude": {"type": "array", "items": {"type": "string", "minLength": 1}},
					"holds": {"oneOf": [
						{"type": "string", "minLength": 1},
						{"type": "array", "items": {"type": "string", "minLength": 1}}
					]},
					"name": {"enum": ["dir", "manifest"]},
					"allowEmpty": {"type": "boolean"}
				}
			},
			"run": {"type": "array", "minItems": 1, "items": {"type": "string"}},
			"inputs": ` + taskInputsSchema + `,
			"uses": ` + taskFamilyUsesSchema + `,
			"after": ` + taskFamilyAfterSchema + `,
			"outputs": ` + taskOutputsSchema + `,
			"testReports": ` + taskTestReportsSchema + `,
			"services": ` + taskServicesSchema + `,
			"env": {"type": "object", "additionalProperties": {"type": "string"}},
			"image": {"type": "string", "minLength": 1},
			"toolchain": {"type": "string", "minLength": 1},
			"platform": {"type": "string", "minLength": 1},
			"platforms": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}},
			"hermetic": {"type": "boolean"},
			"sections": ` + taskSectionsSchema + `,
			"unitSections": ` + taskUnitSectionsSchema + `,
			"unitOverrides": ` + taskUnitOverridesSchema + `
		}
	}`)
)

// tasksDecorators returns @tasks, @task and @taskFamily, from
// @superschematic/tasks and only in Tasks schemas. Each writes its class's
// declaration (ir.TypeDef's Tasks, Task or TaskFamily), and a class takes
// one. A task or family named as a value is a class reference in every form,
// so Apply reads the same value from each. Whether an edge names a task or
// family of the schema is verifyTasks's, so it holds for the data forms too.
func tasksDecorators(r *Registry) []DecoratorSpec {
	kinds := []string{string(ir.SchemaKindTasks)}
	spec := func(name string, args json.RawMessage, apply func(*ir.TypeDef, any) error) DecoratorSpec {
		return DecoratorSpec{
			Name: name, Packages: []string{pkgTasks}, Target: TargetType, Kinds: kinds, Args: args,
			// A handle in an input, as a schema input's service, only
			// names its service: the task file holds the name, and the
			// build of a Tasks schema reads nothing of the service.
			Identities: []string{"inputs", "unitOverrides"},
			Apply: func(n Node, args []any, _ Site) error {
				if n.Type.Tasks != nil || n.Type.Task != nil || n.Type.TaskFamily != nil {
					return fmt.Errorf("class %s already has a declaration; a class takes one of @tasks, @task and @taskFamily", n.Type.Name)
				}
				if len(args) != 1 {
					return fmt.Errorf("@%s takes exactly one argument", name)
				}
				return apply(n.Type, args[0])
			},
		}
	}
	return []DecoratorSpec{
		spec("tasks", tasksArgs, func(td *ir.TypeDef, arg any) error {
			var args struct {
				Image     string                            `json:"image"`
				Toolchain string                            `json:"toolchain"`
				Platform  string                            `json:"platform"`
				Platforms map[string]ir.TaskPlatformProfile `json:"platforms"`
				Sections  map[string]map[string]any         `json:"sections"`
			}
			if err := DecodeArgs([]any{arg}, &args); err != nil {
				return err
			}
			td.Tasks = &ir.TasksDecl{Image: args.Image, Toolchain: args.Toolchain, Platform: args.Platform, Platforms: args.Platforms, Sections: args.Sections}
			return nil
		}),
		spec("task", taskArgs, applyTask),
		spec("taskFamily", taskFamilyArgs, r.applyTaskFamily),
	}
}

type taskUseArg struct {
	Task     any    `json:"task"`
	Family   any    `json:"family"`
	Output   string `json:"output"`
	By       string `json:"by"`
	Optional bool   `json:"optional"`
	Platform string `json:"platform"`
}

func decodeTaskInputs(raw []any, decorator string) ([]ir.TaskInput, error) {
	var out []ir.TaskInput
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, ir.TaskInput{Kind: ir.TaskPathInput, Spec: map[string]any{"paths": []any{s}}})
			continue
		}
		obj, _ := v.(map[string]any)
		input := ir.TaskInput{}
		input.Kind, _ = obj["kind"].(string)
		input.Spec, _ = obj["spec"].(map[string]any)
		// A schema input's service is written as its name, or as its
		// handle, which a wrong name cannot be: the declaration keeps the
		// name, as the data forms write it.
		if handle, ok := input.Spec["service"].(map[string]any); ok && input.Kind == ir.TaskSchemaInput {
			name, _ := handle["name"].(string)
			if name == "" {
				return nil, ArgErrorf(0, "%s inputs: a schema input's service is a service's name or its handle", decorator)
			}
			spec := make(map[string]any, len(input.Spec))
			for key, value := range input.Spec {
				spec[key] = value
			}
			spec["service"] = name
			input.Spec = spec
		}
		out = append(out, input)
	}
	return out, nil
}

func decodeTaskUses(raw []taskUseArg, decorator string) ([]ir.TaskUse, error) {
	var out []ir.TaskUse
	for i, use := range raw {
		switch {
		case use.Task != nil && use.Family != nil:
			return nil, ArgErrorf(0, "%s uses[%d] sets both task and family; name one", decorator, i)
		case use.Task != nil:
			class, err := DecodeClassRef(use.Task)
			if err != nil {
				return nil, ArgErrorf(0, "%s uses[%d] task is the class of the task whose output this one reads: %v", decorator, i, err)
			}
			out = append(out, ir.TaskUse{Task: class, Output: use.Output, By: use.By, Optional: use.Optional, Platform: use.Platform})
		case use.Family != nil:
			class, err := DecodeClassRef(use.Family)
			if err != nil {
				return nil, ArgErrorf(0, "%s uses[%d] family is the class of the task family whose output this one reads: %v", decorator, i, err)
			}
			out = append(out, ir.TaskUse{Family: class, Output: use.Output, By: use.By, Optional: use.Optional, Platform: use.Platform})
		default:
			return nil, ArgErrorf(0, "%s uses[%d] must name task or family", decorator, i)
		}
	}
	return out, nil
}

// applyTask reads @task's argument. An input written as a string is a path
// input, a schema input's service written as a handle is its name, and a
// task or task family named as a value is its class.
func applyTask(td *ir.TypeDef, arg any) error {
	var args struct {
		Name        string                    `json:"name"`
		Run         []string                  `json:"run"`
		Inputs      []any                     `json:"inputs"`
		Uses        []taskUseArg              `json:"uses"`
		After       []any                     `json:"after"`
		Outputs     []ir.TaskOutput           `json:"outputs"`
		TestReports []ir.TaskTestReport       `json:"testReports"`
		Services    []ir.TaskService          `json:"services"`
		Env         map[string]string         `json:"env"`
		Image       string                    `json:"image"`
		Toolchain   string                    `json:"toolchain"`
		Platform    string                    `json:"platform"`
		Platforms   []string                  `json:"platforms"`
		Hermetic    *bool                     `json:"hermetic"`
		Sections    map[string]map[string]any `json:"sections"`
	}
	if err := DecodeArgs([]any{arg}, &args); err != nil {
		return err
	}
	inputs, err := decodeTaskInputs(args.Inputs, "@task")
	if err != nil {
		return err
	}
	uses, err := decodeTaskUses(args.Uses, "@task")
	if err != nil {
		return err
	}
	decl := &ir.TaskDecl{
		Name: args.Name, Run: args.Run, Inputs: inputs, Uses: uses, Outputs: args.Outputs, TestReports: args.TestReports, Services: args.Services,
		Env: args.Env, Image: args.Image, Toolchain: args.Toolchain, Platform: args.Platform, Platforms: args.Platforms, Hermetic: args.Hermetic,
		Sections: args.Sections,
	}
	for i, v := range args.After {
		class, err := DecodeClassRef(v)
		if err != nil {
			return ArgErrorf(0, "@task after[%d] is the class of a task or task family this one follows: %v", i, err)
		}
		decl.After = append(decl.After, class)
	}
	td.Task = decl
	return nil
}

type taskFamilyUnitOverrideArg struct {
	Run      []string                  `json:"run"`
	Inputs   []any                     `json:"inputs"`
	Uses     []taskUseArg              `json:"uses"`
	After    []any                     `json:"after"`
	Env      map[string]string         `json:"env"`
	Sections map[string]map[string]any `json:"sections"`
}

func decodeFamilyAfter(raw []any, label string) ([]ir.TaskFamilyAfter, error) {
	var after []ir.TaskFamilyAfter
	for i, v := range raw {
		if class, err := DecodeClassRef(v); err == nil {
			after = append(after, ir.TaskFamilyAfter{Task: class})
			continue
		}
		obj, ok := v.(map[string]any)
		if !ok || (obj["family"] == nil && obj["task"] == nil) {
			return nil, ArgErrorf(0, "%s after[%d] is a task/family class or { task?, family?, by?, optional?, platform? }", label, i)
		}
		if obj["task"] != nil && obj["family"] != nil {
			return nil, ArgErrorf(0, "%s after[%d] sets both task and family; name one", label, i)
		}
		platform, _ := obj["platform"].(string)
		if obj["task"] != nil {
			class, err := DecodeClassRef(obj["task"])
			if err != nil {
				return nil, ArgErrorf(0, "%s after[%d] task is the class of a task this one follows: %v", label, i, err)
			}
			after = append(after, ir.TaskFamilyAfter{Task: class, Platform: platform})
			continue
		}
		class, err := DecodeClassRef(obj["family"])
		if err != nil {
			return nil, ArgErrorf(0, "%s after[%d] family is the class of a task family this one follows: %v", label, i, err)
		}
		by, _ := obj["by"].(string)
		optional, _ := obj["optional"].(bool)
		after = append(after, ir.TaskFamilyAfter{Family: class, By: by, Optional: optional, Platform: platform})
	}
	return after, nil
}

// applyTaskFamily reads @taskFamily's argument. over.holds accepts either a
// single pattern string or an array of patterns, normalized to a slice. Each
// bare class reference in after is recorded in Task (which TasksOf resolves
// to Task or Family once every class is read), and an object { family, by?,
// optional? } is recorded in Family.
func (r *Registry) applyTaskFamily(td *ir.TypeDef, arg any) error {
	var args struct {
		Name string `json:"name"`
		Over struct {
			Kind       string         `json:"kind"`
			Spec       map[string]any `json:"spec"`
			Include    []string       `json:"include"`
			Exclude    []string       `json:"exclude"`
			Holds      any            `json:"holds"`
			Name       string         `json:"name"`
			AllowEmpty bool           `json:"allowEmpty"`
		} `json:"over"`
		Action        string                               `json:"action"`
		Run           []string                             `json:"run"`
		Inputs        []any                                `json:"inputs"`
		Uses          []taskUseArg                         `json:"uses"`
		After         []any                                `json:"after"`
		Outputs       []ir.TaskOutput                      `json:"outputs"`
		TestReports   []ir.TaskTestReport                  `json:"testReports"`
		Services      []ir.TaskService                     `json:"services"`
		Env           map[string]string                    `json:"env"`
		Image         string                               `json:"image"`
		Toolchain     string                               `json:"toolchain"`
		Platform      string                               `json:"platform"`
		Platforms     []string                             `json:"platforms"`
		Hermetic      *bool                                `json:"hermetic"`
		Sections      map[string]map[string]any            `json:"sections"`
		UnitSections  map[string]map[string]map[string]any `json:"unitSections"`
		UnitOverrides map[string]taskFamilyUnitOverrideArg `json:"unitOverrides"`
	}
	if err := DecodeArgs([]any{arg}, &args); err != nil {
		return err
	}
	// Lower before verification so actions and explicit commands have
	// identical validation, task keys and runner requirements.
	if args.Action != "" {
		resolver, _ := r.TaskResolver(args.Over.Kind)
		action, ok := resolver.Actions[args.Action]
		if !ok {
			return ArgErrorf(0, "@taskFamily resolver %q does not support action %q", args.Over.Kind, args.Action)
		}
		args.Run = slices.Clone(action.Run)
		for _, path := range action.InputPaths {
			args.Inputs = append(args.Inputs, path)
		}
		for _, out := range action.Outputs {
			out.Paths = slices.Clone(out.Paths)
			args.Outputs = append(args.Outputs, out)
		}
	}
	var holds []string
	switch v := args.Over.Holds.(type) {
	case nil:
	case string:
		holds = []string{v}
	case []any:
		if len(v) > 0 {
			holds = make([]string, len(v))
			for i, item := range v {
				s, ok := item.(string)
				if !ok {
					return ArgErrorf(0, "@taskFamily over.holds[%d] must be a string", i)
				}
				holds[i] = s
			}
		}
	default:
		return ArgErrorf(0, "@taskFamily over.holds must be a string or an array of strings")
	}
	inputs, err := decodeTaskInputs(args.Inputs, "@taskFamily")
	if err != nil {
		return err
	}
	uses, err := decodeTaskUses(args.Uses, "@taskFamily")
	if err != nil {
		return err
	}
	after, err := decodeFamilyAfter(args.After, "@taskFamily")
	if err != nil {
		return err
	}
	var unitOverrides map[string]ir.TaskFamilyUnitOverride
	if len(args.UnitOverrides) > 0 {
		unitOverrides = make(map[string]ir.TaskFamilyUnitOverride, len(args.UnitOverrides))
		for _, unit := range keysOf(args.UnitOverrides) {
			rawOv := args.UnitOverrides[unit]
			label := fmt.Sprintf("@taskFamily unitOverrides[%q]", unit)
			ovInputs, err := decodeTaskInputs(rawOv.Inputs, label)
			if err != nil {
				return err
			}
			ovUses, err := decodeTaskUses(rawOv.Uses, label)
			if err != nil {
				return err
			}
			ovAfter, err := decodeFamilyAfter(rawOv.After, label)
			if err != nil {
				return err
			}
			unitOverrides[unit] = ir.TaskFamilyUnitOverride{
				Run:      rawOv.Run,
				Inputs:   ovInputs,
				Uses:     ovUses,
				After:    ovAfter,
				Env:      rawOv.Env,
				Sections: rawOv.Sections,
			}
		}
	}
	td.TaskFamily = &ir.TaskFamilyDecl{
		Name: args.Name,
		Over: ir.TaskFamilyOver{
			Kind:       args.Over.Kind,
			Spec:       args.Over.Spec,
			Include:    args.Over.Include,
			Exclude:    args.Over.Exclude,
			Holds:      holds,
			Name:       args.Over.Name,
			AllowEmpty: args.Over.AllowEmpty,
		},
		Run:           args.Run,
		Inputs:        inputs,
		Uses:          uses,
		After:         after,
		Outputs:       args.Outputs,
		TestReports:   args.TestReports,
		Services:      args.Services,
		Env:           args.Env,
		Image:         args.Image,
		Toolchain:     args.Toolchain,
		Platform:      args.Platform,
		Platforms:     args.Platforms,
		Hermetic:      args.Hermetic,
		Sections:      args.Sections,
		UnitSections:  args.UnitSections,
		UnitOverrides: unitOverrides,
	}
	return nil
}

var (
	taskImagePattern          = regexp.MustCompile(tasks.ImagePattern)
	taskServiceImagePattern   = regexp.MustCompile(tasks.ServiceImagePattern)
	taskPlatformPattern       = regexp.MustCompile(tasks.PlatformPattern)
	taskEnvPattern            = regexp.MustCompile(tasks.EnvPattern)
	familyPlaceholderPattern  = regexp.MustCompile(`\{[^{}]*\}`)
	familyPlaceholderReplacer = strings.NewReplacer(
		"{unit}", "unit",
		"{unit.dir}", "unit",
		"{unit.file}", "unit",
		"{platform}", "linux/amd64",
		"{platform.os}", "linux",
		"{platform.arch}", "amd64",
	)
)

// checkTaskPlaceholders verifies that every {...} placeholder in s is allowed
// for the declaration's context (unit placeholders on task families, platform
// placeholders on multi-platform tasks/families). When allowShellVars is true,
// shell parameter expansions (${...}) are permitted.
func checkTaskPlaceholders(s string, allowUnit, allowPlatform, allowShellVars bool) error {
	for _, loc := range familyPlaceholderPattern.FindAllStringIndex(s, -1) {
		tok := s[loc[0]:loc[1]]
		if allowUnit && (tok == "{unit}" || tok == "{unit.dir}" || tok == "{unit.file}") {
			continue
		}
		if allowPlatform && (tok == "{platform}" || tok == "{platform.os}" || tok == "{platform.arch}") {
			continue
		}
		if allowShellVars && loc[0] > 0 && s[loc[0]-1] == '$' {
			continue
		}
		switch {
		case allowUnit && allowPlatform:
			return fmt.Errorf("unknown placeholder %q; only {unit}, {unit.dir}, {unit.file}, {platform}, {platform.os} and {platform.arch} are permitted", tok)
		case allowUnit:
			return fmt.Errorf("unknown placeholder %q; only {unit}, {unit.dir} and {unit.file} are permitted", tok)
		default:
			return fmt.Errorf("unknown placeholder %q; only {platform}, {platform.os} and {platform.arch} are permitted", tok)
		}
	}
	return nil
}

// CheckTaskPath checks one path of an output or of a path input: a path
// or a glob from the repository root, slash-separated, that stays inside
// it.
func CheckTaskPath(p string) error { return tasks.CheckPath(p) }

// verifyTasks is the Tasks kind's verification (D203, amended), in every
// form.
//
// Every class is an @tasks, @task or @taskFamily class, and at most one is
// @tasks. Tasks and task families share one namespace. Each task or family
// has a name of its own, a command, inputs whose kind a resolver registers
// and whose spec that resolver's schema takes, and outputs, service
// containers and environment variables that are well formed. A family's over
// names a resolver with Units, passes its UnitsSpec, and validates its
// patterns and placeholders. An image and a service container's image are
// digests. Edges name tasks or families of the schema, `uses` edges an
// output that target declares, and the two kinds of edge together hold no
// cycle across tasks and families. A hermetic task or family has an image
// and a platform, and uses no task or family that is not hermetic. Each
// section (and merged unitSection) is registered and passes its schema.
func verifyTasks(reg *Registry, schema *ir.Schema, r VerifyReporter) {
	classes := slices.Sorted(maps.Keys(schema.Types))
	var defaults []string
	for _, class := range classes {
		td := schema.Types[class]
		if td == nil {
			continue
		}
		var decls []string
		if td.Tasks != nil {
			decls = append(decls, "@tasks")
		}
		if td.Task != nil {
			decls = append(decls, "@task")
		}
		if td.TaskFamily != nil {
			decls = append(decls, "@taskFamily")
		}
		switch len(decls) {
		case 0:
			r.Errorf(td.Owner, "class %s declares nothing; every class of a %s schema is an @task class, or the one @tasks class, or an @taskFamily class, from %s", class, ir.SchemaKindTasks, pkgTasks)
		case 1:
			if td.Tasks != nil {
				defaults = append(defaults, class)
			}
		case 2:
			r.Errorf(td.Owner, "class %s is both an %s and an %s class; a class takes one", class, decls[0], decls[1])
		default:
			r.Errorf(td.Owner, "class %s declares %s; a class takes one", class, strings.Join(decls, ", "))
		}
		if len(td.Fields) > 0 || td.Extends != "" || len(td.Implements) > 0 {
			r.Errorf(td.Owner, "class %s has fields or a parent; a class of a %s schema is a declaration, and its decorator's argument holds all it says", class, ir.SchemaKindTasks)
		}
	}
	if len(defaults) > 1 {
		r.Errorf("", "%s declares %d @tasks classes (%s); a schema has one, since it gives the defaults of every task", schema.Name, len(defaults), strings.Join(defaults, ", "))
	}
	var declared []string
	for name := range schema.Enums {
		declared = append(declared, "enum "+name)
	}
	for name := range schema.Unions {
		declared = append(declared, "union "+name)
	}
	for _, set := range schema.OperationSets {
		if set != nil {
			declared = append(declared, "operation set "+set.Name)
		}
	}
	for _, job := range schema.Jobs {
		if job != nil {
			declared = append(declared, "job "+job.Name)
		}
	}
	for _, worker := range schema.Workers {
		if worker != nil {
			declared = append(declared, "worker "+worker.Name)
		}
	}
	sort.Strings(declared)
	for _, what := range declared {
		r.Errorf("", "%s is a %s service, whose schema declares only tasks (%s)", schema.Name, ir.SchemaKindTasks, what)
	}

	decl := ir.TasksOf(schema)
	if decl == nil {
		return
	}
	if decl.Image != "" && decl.Toolchain != "" {
		r.Errorf("", "@tasks sets both image and toolchain; name one")
	}
	if decl.Image != "" && !taskImagePattern.MatchString(decl.Image) {
		r.Errorf("", "@tasks image is %q; an image is named by its digest, sha256:<64 hex>, since a tag names no bytes", decl.Image)
	}
	if decl.Toolchain != "" && !taskImagePattern.MatchString(decl.Toolchain) {
		r.Errorf("", "@tasks toolchain is %q; a toolchain is named by its digest, sha256:<64 hex>, since a tag names no bytes", decl.Toolchain)
	}
	if decl.Platform != "" && !taskPlatformPattern.MatchString(decl.Platform) {
		r.Errorf("", "@tasks platform is %q; a platform is an operating system and an architecture, as linux/amd64", decl.Platform)
	}
	for _, plat := range keysOf(decl.Platforms) {
		if !taskPlatformPattern.MatchString(plat) {
			r.Errorf("", "@tasks platforms names %q; a platform is an operating system and an architecture, as linux/amd64", plat)
			continue
		}
		prof := decl.Platforms[plat]
		if prof.Image != "" && prof.Toolchain != "" {
			r.Errorf("", "@tasks platforms[%q] sets both image and toolchain; name one", plat)
		}
		if prof.Image != "" && !taskImagePattern.MatchString(prof.Image) {
			r.Errorf("", "@tasks platforms[%q] image is %q; an image is named by its digest, sha256:<64 hex>, since a tag names no bytes", plat, prof.Image)
		}
		if prof.Toolchain != "" && !taskImagePattern.MatchString(prof.Toolchain) {
			r.Errorf("", "@tasks platforms[%q] toolchain is %q; a toolchain is named by its digest, sha256:<64 hex>, since a tag names no bytes", plat, prof.Toolchain)
		}
		for _, secName := range keysOf(prof.Sections) {
			part, err := rawSectionObject(prof.Sections[secName])
			if err == nil {
				err = reg.CheckTaskSectionTask(secName, part)
			}
			if err != nil {
				r.Errorf("", "@tasks platforms[%q]: %v", plat, err)
			}
		}
	}

	byName := map[string]*ir.Task{}
	familiesByName := map[string]*ir.TaskFamily{}
	ownerClass := map[string]string{}
	ownerKind := map[string]string{}
	for _, task := range decl.Tasks {
		where := fmt.Sprintf("task %s (class %s)", task.Name, task.Class)
		if !taskNamePattern.MatchString(task.Name) {
			r.Errorf(task.File, "%s: its name is lowercase words joined by hyphens", where)
			continue
		}
		if otherClass, dup := ownerClass[task.Name]; dup {
			r.Errorf(task.File, "%s and class %s are both named %s; each task takes its own name", where, otherClass, task.Name)
			continue
		}
		byName[task.Name] = task
		ownerClass[task.Name] = task.Class
		ownerKind[task.Name] = "task"
	}
	for _, family := range decl.Families {
		where := fmt.Sprintf("task family %s (class %s)", family.Name, family.Class)
		if !taskNamePattern.MatchString(family.Name) {
			r.Errorf(family.File, "%s: its name is lowercase words joined by hyphens", where)
			continue
		}
		if otherClass, dup := ownerClass[family.Name]; dup {
			r.Errorf(family.File, "%s and %s (class %s) are both named %s; tasks and task families share one namespace", where, ownerKind[family.Name], otherClass, family.Name)
			continue
		}
		familiesByName[family.Name] = family
		ownerClass[family.Name] = family.Class
		ownerKind[family.Name] = "task family"
	}

	for _, task := range decl.Tasks {
		if byName[task.Name] != task {
			continue
		}
		where := fmt.Sprintf("task %s (class %s)", task.Name, task.Class)
		errorf := func(format string, args ...any) {
			r.Errorf(task.File, "%s: %s", where, fmt.Sprintf(format, args...))
		}
		verifyWorkFields(reg, decl, taskWorkFields{
			run:          task.Run,
			inputs:       task.Inputs,
			outputs:      task.Outputs,
			testReports:  task.TestReports,
			services:     task.Services,
			env:          task.Env,
			image:        task.Image,
			toolchain:    task.Toolchain,
			platform:     task.Platform,
			platforms:    task.Platforms,
			hermetic:     task.Hermetic,
			ownImage:     task.OwnImage,
			ownToolchain: task.OwnToolchain,
			ownPlatform:  task.OwnPlatform,
		}, errorf)
		verifyTaskEdges(task, byName, familiesByName, errorf)
		for _, name := range keysOf(task.Sections) {
			part, err := rawSectionObject(task.Sections[name])
			if err == nil {
				err = reg.CheckTaskSectionTask(name, part)
			}
			if err != nil {
				errorf("%v", err)
			}
		}
	}

	for _, family := range decl.Families {
		if familiesByName[family.Name] != family {
			continue
		}
		where := fmt.Sprintf("task family %s (class %s)", family.Name, family.Class)
		errorf := func(format string, args ...any) {
			r.Errorf(family.File, "%s: %s", where, fmt.Sprintf(format, args...))
		}
		verifyFamilyOver(reg, family.Over, errorf)
		verifyWorkFields(reg, decl, taskWorkFields{
			run:          family.Run,
			inputs:       family.Inputs,
			outputs:      family.Outputs,
			testReports:  family.TestReports,
			services:     family.Services,
			env:          family.Env,
			image:        family.Image,
			toolchain:    family.Toolchain,
			platform:     family.Platform,
			platforms:    family.Platforms,
			hermetic:     family.Hermetic,
			ownImage:     family.OwnImage,
			ownToolchain: family.OwnToolchain,
			ownPlatform:  family.OwnPlatform,
			isFamily:     true,
		}, errorf)
		verifyFamilyEdges(family, byName, familiesByName, errorf)
		for _, name := range keysOf(family.Sections) {
			part, err := rawSectionObject(family.Sections[name])
			if err == nil {
				err = reg.CheckTaskSectionTask(name, part)
			}
			if err != nil {
				errorf("%v", err)
			}
		}
		for _, unitName := range keysOf(family.UnitSections) {
			if !taskNamePattern.MatchString(unitName) {
				errorf("unitSections names unit %q; a unit's name is lowercase words joined by hyphens", unitName)
				continue
			}
			for _, secName := range keysOf(family.UnitSections[unitName]) {
				merged := mergeSectionMaps(family.Sections[secName], family.UnitSections[unitName][secName])
				part, err := rawSectionObject(merged)
				if err == nil {
					err = reg.CheckTaskSectionTask(secName, part)
				}
				if err != nil {
					errorf("unitSections[%q]: %v", unitName, err)
				}
			}
		}
		for _, unitName := range keysOf(family.UnitOverrides) {
			if !taskNamePattern.MatchString(unitName) {
				errorf("unitOverrides names unit %q; a unit's name is lowercase words joined by hyphens", unitName)
				continue
			}
			ov := family.UnitOverrides[unitName]
			ovErrorf := func(format string, args ...any) {
				errorf("unitOverrides[%q]: %s", unitName, fmt.Sprintf(format, args...))
			}
			if ov.Run != nil {
				if len(ov.Run) == 0 || ov.Run[0] == "" {
					ovErrorf("run is empty; omit run to keep the family's command, or give a non-empty argument list")
				}
				for i, arg := range ov.Run {
					if err := checkTaskPlaceholders(arg, true, len(family.Platforms) > 0, true); err != nil {
						ovErrorf("run[%d]: %v", i, err)
					}
				}
			}
			for i, input := range ov.Inputs {
				spec, err := rawObject(input.Spec)
				if err == nil {
					err = reg.CheckTaskInput(input.Kind, spec)
				}
				if err != nil {
					ovErrorf("inputs[%d]: %v", i, err)
				}
			}
			if len(ov.Uses) > 0 {
				verifyUsesEdges(family.Name, family.Hermetic, true, family.Platforms, ov.Uses, byName, familiesByName, ovErrorf)
			}
			if len(ov.After) > 0 {
				verifyFamilyAfterEdges(family.Name, family.Platforms, ov.After, byName, familiesByName, ovErrorf)
			}
			for _, envName := range keysOf(ov.Env) {
				if !taskEnvPattern.MatchString(envName) {
					ovErrorf("env names the variable %q; a name is letters, digits and underscores, and starts with no digit", envName)
				}
				if err := checkTaskPlaceholders(ov.Env[envName], true, len(family.Platforms) > 0, false); err != nil {
					ovErrorf("env[%q]: %v", envName, err)
				}
			}
			if len(ov.Sections) > 0 {
				if len(family.UnitSections[unitName]) > 0 {
					ovErrorf("sets sections in both unitSections and unitOverrides; use one")
				}
				for _, secName := range keysOf(ov.Sections) {
					merged := mergeSectionMaps(family.Sections[secName], ov.Sections[secName])
					part, err := rawSectionObject(merged)
					if err == nil {
						err = reg.CheckTaskSectionTask(secName, part)
					}
					if err != nil {
						ovErrorf("%v", err)
					}
				}
			}
		}
	}

	for _, cycle := range taskCycles(byName, familiesByName) {
		r.Errorf("", "%s: the tasks %s form a cycle through uses and after, so none of them can start first", schema.Name, strings.Join(cycle, " -> "))
	}

	// The sections: each part against its schema, then each section's own
	// Verify over the parts the schema holds.
	held := map[string]TaskSectionRequest{}
	for _, name := range keysOf(decl.Sections) {
		part, err := rawSectionObject(decl.Sections[name])
		if err == nil {
			err = reg.CheckTaskSectionFile(name, part)
		}
		if err != nil {
			r.Errorf("", "@tasks: %v", err)
			continue
		}
		held[name] = TaskSectionRequest{File: part}
	}
	for _, task := range decl.Tasks {
		if byName[task.Name] != task {
			continue
		}
		for _, name := range keysOf(task.Sections) {
			part, err := rawSectionObject(task.Sections[name])
			if err != nil {
				continue
			}
			req := held[name]
			if req.Tasks == nil {
				req.Tasks = map[string]json.RawMessage{}
			}
			req.Tasks[task.Name] = part
			held[name] = req
		}
	}
	for _, family := range decl.Families {
		if familiesByName[family.Name] != family {
			continue
		}
		for _, name := range keysOf(family.Sections) {
			part, err := rawSectionObject(family.Sections[name])
			if err != nil {
				continue
			}
			req := held[name]
			if req.Families == nil {
				req.Families = map[string]json.RawMessage{}
			}
			req.Families[family.Name] = part
			held[name] = req
		}
		for _, unitName := range keysOf(family.UnitSections) {
			if !taskNamePattern.MatchString(unitName) {
				continue
			}
			for _, secName := range keysOf(family.UnitSections[unitName]) {
				merged := mergeSectionMaps(family.Sections[secName], family.UnitSections[unitName][secName])
				part, err := rawSectionObject(merged)
				if err != nil {
					continue
				}
				req := held[secName]
				if req.UnitSections == nil {
					req.UnitSections = map[string]map[string]json.RawMessage{}
				}
				if req.UnitSections[family.Name] == nil {
					req.UnitSections[family.Name] = map[string]json.RawMessage{}
				}
				req.UnitSections[family.Name][unitName] = part
				held[secName] = req
			}
		}
		for _, unitName := range keysOf(family.UnitOverrides) {
			if !taskNamePattern.MatchString(unitName) {
				continue
			}
			for _, secName := range keysOf(family.UnitOverrides[unitName].Sections) {
				merged := mergeSectionMaps(family.Sections[secName], family.UnitOverrides[unitName].Sections[secName])
				part, err := rawSectionObject(merged)
				if err != nil {
					continue
				}
				req := held[secName]
				if req.UnitSections == nil {
					req.UnitSections = map[string]map[string]json.RawMessage{}
				}
				if req.UnitSections[family.Name] == nil {
					req.UnitSections[family.Name] = map[string]json.RawMessage{}
				}
				req.UnitSections[family.Name][unitName] = part
				held[secName] = req
			}
		}
	}
	names := keysOf(byName)
	familyNames := keysOf(familiesByName)
	for _, name := range keysOf(held) {
		section, ok := reg.TaskSection(name)
		if !ok || section.Verify == nil {
			continue
		}
		req := held[name]
		req.Names = names
		req.FamilyNames = familyNames
		req.Decl = decl
		section.Verify(req, r)
	}
}

func verifyFamilyOver(reg *Registry, over ir.TaskFamilyOver, errorf func(string, ...any)) {
	spec, err := rawObject(over.Spec)
	if err == nil {
		err = reg.CheckTaskUnits(over.Kind, spec)
	}
	if err != nil {
		errorf("over: %v", err)
	}
	switch over.Name {
	case "", "dir", "manifest":
	default:
		errorf("over.name is %q; name is \"dir\" or \"manifest\"", over.Name)
	}
	for i, p := range over.Include {
		if p == "." {
			continue
		}
		if err := tasks.CheckPattern(p); err != nil {
			errorf("over.include[%d]: %v", i, err)
		}
	}
	for i, p := range over.Exclude {
		if p == "." {
			continue
		}
		if err := tasks.CheckPattern(p); err != nil {
			errorf("over.exclude[%d]: %v", i, err)
		}
	}
	for i, p := range over.Holds {
		if err := tasks.CheckPattern(p); err != nil {
			errorf("over.holds[%d]: %v", i, err)
		}
	}
}

type taskWorkFields struct {
	run          []string
	inputs       []ir.TaskInput
	outputs      []ir.TaskOutput
	testReports  []ir.TaskTestReport
	services     []ir.TaskService
	env          map[string]string
	image        string
	toolchain    string
	platform     string
	platforms    []string
	hermetic     bool
	ownImage     bool
	ownToolchain bool
	ownPlatform  bool
	isFamily     bool
}

// verifyWorkFields checks one task's or task family's work fields.
func verifyWorkFields(reg *Registry, decl *ir.Tasks, work taskWorkFields, errorf func(string, ...any)) {
	allowUnit := work.isFamily
	allowPlatform := len(work.platforms) > 0
	if len(work.run) == 0 || work.run[0] == "" {
		errorf("run is empty; it is the command as an argument list, as [\"go\", \"test\", \"./...\"]")
	}
	if allowUnit || allowPlatform {
		for i, arg := range work.run {
			if err := checkTaskPlaceholders(arg, allowUnit, allowPlatform, true); err != nil {
				errorf("run[%d]: %v", i, err)
			}
		}
	}
	for i, input := range work.inputs {
		spec, err := rawObject(input.Spec)
		if err == nil {
			err = reg.CheckTaskInput(input.Kind, spec)
		}
		if err != nil {
			errorf("inputs[%d]: %v", i, err)
		}
	}
	outputs := map[string]bool{}
	for i, out := range work.outputs {
		switch {
		case !taskNamePattern.MatchString(out.Name):
			errorf("outputs[%d] is named %q; an output's name is lowercase words joined by hyphens", i, out.Name)
			continue
		case outputs[out.Name]:
			errorf("output %s is declared twice", out.Name)
			continue
		}
		outputs[out.Name] = true
		switch out.OutputKind() {
		case ir.TaskOutputPaths:
			if len(out.Paths) == 0 {
				errorf("output %s names no paths; an output of kind paths is the files the task writes there", out.Name)
			}
			for _, p := range out.Paths {
				if allowUnit || allowPlatform {
					if err := checkTaskPlaceholders(p, allowUnit, allowPlatform, false); err != nil {
						errorf("output %s: path %q: %v", out.Name, p, err)
						continue
					}
					subst := familyPlaceholderReplacer.Replace(p)
					if err := CheckTaskPath(subst); err != nil {
						if subst == p {
							errorf("output %s: path %v", out.Name, err)
						} else {
							errorf("output %s: path %q (%v)", out.Name, p, err)
						}
					}
					continue
				}
				if err := CheckTaskPath(p); err != nil {
					errorf("output %s: path %v", out.Name, err)
				}
			}
		case ir.TaskOutputImage, ir.TaskOutputValue:
			if len(out.Paths) > 0 {
				errorf("output %s is of kind %s and names paths; only an output of kind paths has them", out.Name, out.Kind)
			}
		default:
			errorf("output %s is of kind %q; an output is paths, image or value", out.Name, out.Kind)
		}
		switch out.OutputKeyBy() {
		case ir.TaskOutputKeyByKey:
		case ir.TaskOutputKeyByContent:
			if !work.hermetic {
				errorf("output %s sets keyBy %q on a task that is not hermetic; its bytes are that run's and stored under no key, so no digest is trusted", out.Name, out.KeyBy)
			}
		default:
			errorf("output %s has keyBy %q; keyBy is key or content", out.Name, out.KeyBy)
		}
	}
	for i, rep := range work.testReports {
		switch rep.Format {
		case ir.TaskTestReportJUnit:
		default:
			errorf("testReports[%d] has format %q; format is junit", i, rep.Format)
		}
		if len(rep.Paths) == 0 {
			errorf("testReports[%d] names no paths; give at least one workspace-relative report path or glob", i)
		}
		for _, p := range rep.Paths {
			if allowUnit || allowPlatform {
				if err := checkTaskPlaceholders(p, allowUnit, allowPlatform, false); err != nil {
					errorf("testReports[%d]: path %q: %v", i, p, err)
					continue
				}
				subst := familyPlaceholderReplacer.Replace(p)
				if err := CheckTaskPath(subst); err != nil {
					if subst == p {
						errorf("testReports[%d]: path %v", i, err)
					} else {
						errorf("testReports[%d]: path %q (%v)", i, p, err)
					}
				}
				continue
			}
			if err := CheckTaskPath(p); err != nil {
				errorf("testReports[%d]: path %v", i, err)
			}
		}
		if rep.MinTests < 0 {
			errorf("testReports[%d]: minTests %d must be non-negative", i, rep.MinTests)
		}
		if rep.MinPassed < 0 {
			errorf("testReports[%d]: minPassed %d must be non-negative", i, rep.MinPassed)
		}
		for j, pat := range rep.ForbidSkipPatterns {
			if pat == "" {
				errorf("testReports[%d]: forbidSkipPatterns[%d] is empty", i, j)
				continue
			}
			if _, err := regexp.Compile(pat); err != nil {
				errorf("testReports[%d]: forbidSkipPatterns[%d] %q: invalid regular expression: %v", i, j, pat, err)
			}
		}
	}
	services := map[string]bool{}
	for i, svc := range work.services {
		switch {
		case !taskNamePattern.MatchString(svc.Name):
			errorf("services[%d] is named %q; a service container's name is lowercase words joined by hyphens", i, svc.Name)
		case services[svc.Name]:
			errorf("service container %s is declared twice", svc.Name)
		}
		services[svc.Name] = true
		if !taskServiceImagePattern.MatchString(svc.Image) {
			errorf("service container %s runs image %q; an image is named by its digest, <repository>@sha256:<64 hex>, since a tag names no bytes", svc.Name, svc.Image)
		}
	}
	for _, name := range keysOf(work.env) {
		if !taskEnvPattern.MatchString(name) {
			errorf("env names the variable %q; a name is letters, digits and underscores, and starts with no digit", name)
		}
		if allowUnit || allowPlatform {
			if err := checkTaskPlaceholders(work.env[name], allowUnit, allowPlatform, false); err != nil {
				errorf("env[%q]: %v", name, err)
			}
		}
	}
	if work.ownImage && work.ownToolchain {
		errorf("sets both image and toolchain; name one")
	}
	if work.image != "" && work.ownImage && !taskImagePattern.MatchString(work.image) {
		errorf("image is %q; an image is named by its digest, sha256:<64 hex>, since a tag names no bytes", work.image)
	}
	if work.toolchain != "" && work.ownToolchain && !taskImagePattern.MatchString(work.toolchain) {
		errorf("toolchain is %q; a toolchain is named by its digest, sha256:<64 hex>, since a tag names no bytes", work.toolchain)
	}
	if work.ownPlatform && len(work.platforms) > 0 {
		errorf("sets both platform and platforms; name one")
	}
	if work.platform != "" && work.ownPlatform && !taskPlatformPattern.MatchString(work.platform) {
		errorf("platform is %q; a platform is an operating system and an architecture, as linux/amd64", work.platform)
	}
	if len(work.platforms) > 0 {
		seenPlat := map[string]bool{}
		for i, p := range work.platforms {
			if !taskPlatformPattern.MatchString(p) {
				errorf("platforms[%d] is %q; a platform is an operating system and an architecture, as linux/amd64", i, p)
				continue
			}
			if seenPlat[p] {
				errorf("platforms names %q twice", p)
				continue
			}
			seenPlat[p] = true
			if work.hermetic {
				effImg, effTc := work.image, work.toolchain
				if !work.ownImage && !work.ownToolchain {
					if prof, ok := decl.Platforms[p]; ok && (prof.Image != "" || prof.Toolchain != "") {
						effImg, effTc = prof.Image, prof.Toolchain
					} else {
						effImg, effTc = decl.Image, decl.Toolchain
					}
				}
				if effImg == "" && effTc == "" {
					errorf("is hermetic on platform %s and has no image or toolchain; configure @tasks platforms[%q], give @tasks an image or toolchain, give the task one, or say hermetic: false", p, p)
				}
			}
		}
	} else if work.hermetic {
		if work.image == "" && work.toolchain == "" {
			errorf("is hermetic and has no image or toolchain; its tools would be a machine's, so its inputs would not decide its result. Give @tasks an image or toolchain, give the task one, or say hermetic: false")
		}
		if work.platform == "" {
			errorf("is hermetic and has no platform; its key would not say where it ran. Give @tasks a platform, give the task one, or say hermetic: false")
		}
	}
}

func verifyCrossPlatformRef(kindLabel, targetName string, consumerPlatforms, targetPlatforms []string, explicitPlatform string, errorf func(string, ...any)) {
	if explicitPlatform != "" {
		if !taskPlatformPattern.MatchString(explicitPlatform) {
			errorf("%s %s has invalid platform %q; a platform is an operating system and an architecture, as linux/amd64", kindLabel, targetName, explicitPlatform)
			return
		}
		if len(targetPlatforms) == 0 {
			errorf("%s %s specifies platform %q, but %s does not declare platforms", kindLabel, targetName, explicitPlatform, targetName)
			return
		}
		if !slices.Contains(targetPlatforms, explicitPlatform) {
			errorf("%s %s specifies platform %q, which %s does not declare", kindLabel, targetName, explicitPlatform, targetName)
		}
		return
	}
	if len(consumerPlatforms) > 0 && len(targetPlatforms) > 0 {
		for _, p := range consumerPlatforms {
			if !slices.Contains(targetPlatforms, p) {
				errorf("%s %s on platform %s, which %s does not declare", kindLabel, targetName, p, targetName)
			}
		}
	}
}

// verifyTaskEdges checks one task's uses and after.
func verifyTaskEdges(task *ir.Task, byName map[string]*ir.Task, familiesByName map[string]*ir.TaskFamily, errorf func(string, ...any)) {
	verifyUsesEdges(task.Name, task.Hermetic, false, task.Platforms, task.Uses, byName, familiesByName, errorf)
	followed := map[string]bool{}
	for _, after := range task.After {
		switch {
		case after == task.Name:
			errorf("comes after itself")
		case byName[after] == nil && familiesByName[after] == nil:
			errorf("comes after %s, which is no task of this schema", after)
		case followed[after]:
			errorf("names task %s twice in after", after)
		default:
			if other := byName[after]; other != nil {
				verifyCrossPlatformRef("comes after task", after, task.Platforms, other.Platforms, "", errorf)
			} else if otherFam := familiesByName[after]; otherFam != nil {
				verifyCrossPlatformRef("comes after task family", after, task.Platforms, otherFam.Platforms, "", errorf)
			}
		}
		followed[after] = true
	}
}

// verifyFamilyEdges checks one task family's uses and after.
func verifyFamilyEdges(family *ir.TaskFamily, byName map[string]*ir.Task, familiesByName map[string]*ir.TaskFamily, errorf func(string, ...any)) {
	verifyUsesEdges(family.Name, family.Hermetic, true, family.Platforms, family.Uses, byName, familiesByName, errorf)
	verifyFamilyAfterEdges(family.Name, family.Platforms, family.After, byName, familiesByName, errorf)
}

func verifyFamilyAfterEdges(self string, selfPlatforms []string, afterList []ir.TaskFamilyAfter, byName map[string]*ir.Task, familiesByName map[string]*ir.TaskFamily, errorf func(string, ...any)) {
	followed := map[string]bool{}
	for _, after := range afterList {
		switch {
		case after.Task != "" && after.Family != "":
			errorf("after sets both task %s and family %s; name one", after.Task, after.Family)
			continue
		case after.Task == "" && after.Family == "":
			errorf("after names neither a task nor a family")
			continue
		}
		switch after.By {
		case "", "unit":
		default:
			errorf("after has by %q; after only supports by: \"unit\"", after.By)
		}
		if after.By != "" && after.Family == "" {
			errorf("after sets by %q on task %s; by: \"unit\" requires a task family", after.By, after.Task)
		}
		if after.Optional && after.By != "unit" {
			errorf("after sets optional: true; optional requires by: \"unit\"")
		}
		if after.Task != "" {
			key := after.Task + "@" + after.Platform
			switch {
			case after.Task == self:
				errorf("comes after itself")
			case byName[after.Task] == nil:
				errorf("comes after %s, which is no task or task family of this schema", after.Task)
			case followed[key]:
				errorf("names %s twice in after", after.Task)
			default:
				verifyCrossPlatformRef("comes after task", after.Task, selfPlatforms, byName[after.Task].Platforms, after.Platform, errorf)
			}
			followed[key] = true
			continue
		}
		key := after.Family + "@" + after.Platform
		switch {
		case after.Family == self:
			errorf("comes after itself")
		case familiesByName[after.Family] == nil:
			if byName[after.Family] != nil {
				errorf("comes after %s with family, which is a task (not a task family)", after.Family)
			} else {
				errorf("comes after %s, which is no task family of this schema", after.Family)
			}
		case followed[key]:
			errorf("names %s twice in after", after.Family)
		default:
			verifyCrossPlatformRef("comes after task family", after.Family, selfPlatforms, familiesByName[after.Family].Platforms, after.Platform, errorf)
		}
		followed[key] = true
	}
}

// verifyUsesEdges checks the uses list of a task or task family.
func verifyUsesEdges(self string, hermetic, isFamily bool, selfPlatforms []string, uses []ir.TaskUse, byName map[string]*ir.Task, familiesByName map[string]*ir.TaskFamily, errorf func(string, ...any)) {
	used := map[string]bool{}
	for _, use := range uses {
		switch {
		case use.Task != "" && use.Family != "":
			errorf("uses sets both task %s and family %s; name one", use.Task, use.Family)
			continue
		case use.Task == "" && use.Family == "":
			errorf("uses names neither a task nor a family")
			continue
		}
		if use.Task != "" {
			if use.By != "" && use.By != "covering" {
				errorf("uses task %s output %s with by %q; a task use may only set by: \"covering\"", use.Task, use.Output, use.By)
			}
			if use.Optional {
				errorf("uses task %s output %s with optional: true; optional is only valid on a family's by: \"unit\" use", use.Task, use.Output)
			}
			other := byName[use.Task]
			edge := use.Task + "." + use.Output + "@" + use.Platform
			switch {
			case use.Task == self:
				errorf("uses its own output %s", use.Output)
				continue
			case other == nil:
				if familiesByName[use.Task] != nil {
					errorf("uses output %s of %s with task, which is a task family (use family instead)", use.Output, use.Task)
				} else {
					errorf("uses output %s of %s, which is no task of this schema", use.Output, use.Task)
				}
				continue
			case used[edge]:
				errorf("uses output %s of task %s twice", use.Output, use.Task)
				continue
			}
			used[edge] = true
			out, ok := other.Output(use.Output)
			if !ok {
				errorf("uses output %s of task %s, which declares no such output (declared: %s)", use.Output, use.Task, outputNames(other.Outputs))
			} else if use.By == "covering" && out.OutputKind() != ir.TaskOutputPaths {
				errorf("uses output %s of task %s with by: \"covering\", which requires an output of kind paths (output %s is %s)", use.Output, use.Task, out.Name, out.OutputKind())
			}
			if hermetic && !other.Hermetic {
				errorf("is hermetic and uses output %s of task %s, which is not; the key of %s would not decide what it read. Say hermetic: false here too, or make %s hermetic", use.Output, use.Task, self, use.Task)
			}
			verifyCrossPlatformRef("uses task", use.Task, selfPlatforms, other.Platforms, use.Platform, errorf)
			continue
		}

		// use.Family != ""
		if isFamily {
			switch use.By {
			case "", "unit", "covering", "package":
			default:
				errorf("uses family %s output %s with by %q; by is \"unit\", \"covering\" or \"package\"", use.Family, use.Output, use.By)
			}
			if use.Optional && use.By != "unit" {
				errorf("uses family %s output %s with optional: true; optional requires by: \"unit\"", use.Family, use.Output)
			}
		} else {
			if use.By != "" && use.By != "covering" && use.By != "package" {
				errorf("uses family %s output %s with by %q; a task may only use a family with no by or by: \"covering\" or \"package\"", use.Family, use.Output, use.By)
			}
			if use.Optional {
				errorf("uses family %s output %s with optional: true; optional is only valid on a family's by: \"unit\" use", use.Family, use.Output)
			}
		}
		fam := familiesByName[use.Family]
		edge := use.Family + "." + use.Output + "@" + use.Platform
		switch {
		case use.Family == self:
			errorf("uses its own output %s", use.Output)
			continue
		case fam == nil:
			if byName[use.Family] != nil {
				errorf("uses output %s of %s with family, which is a task (use task instead)", use.Output, use.Family)
			} else {
				errorf("uses output %s of %s, which is no task family of this schema", use.Output, use.Family)
			}
			continue
		case used[edge]:
			errorf("uses output %s of task family %s twice", use.Output, use.Family)
			continue
		}
		used[edge] = true
		out, ok := fam.Output(use.Output)
		if !ok {
			errorf("uses output %s of task family %s, which declares no such output (declared: %s)", use.Output, use.Family, outputNames(fam.Outputs))
		} else if use.By == "covering" && out.OutputKind() != ir.TaskOutputPaths {
			errorf("uses output %s of task family %s with by: \"covering\", which requires an output of kind paths (output %s is %s)", use.Output, use.Family, out.Name, out.OutputKind())
		} else if use.By == "package" && (fam.Over.Kind != ir.TaskSchemaInput || out.OutputKind() != ir.TaskOutputPaths || out.OutputKeyBy() != ir.TaskOutputKeyByContent) {
			errorf("uses output %s of task family %s with by: \"package\", which requires a schema family with a content-keyed paths output", use.Output, use.Family)
		}
		if hermetic && !fam.Hermetic {
			errorf("is hermetic and uses output %s of task family %s, which is not; the key of %s would not decide what it read. Say hermetic: false here too, or make %s hermetic", use.Output, use.Family, self, use.Family)
		}
		verifyCrossPlatformRef("uses task family", use.Family, selfPlatforms, fam.Platforms, use.Platform, errorf)
	}
}

// outputNames lists outputs for an error message.
func outputNames(outs []ir.TaskOutput) string {
	if len(outs) == 0 {
		return "none"
	}
	names := make([]string, len(outs))
	for i, out := range outs {
		names[i] = out.Name
	}
	return strings.Join(names, ", ")
}

// taskCycles returns each cycle the tasks' and task families' edges hold,
// uses and after together, as the names along it with the first repeated at
// the end. Nodes are visited by name, so the result is the same on every
// run.
func taskCycles(byName map[string]*ir.Task, familiesByName map[string]*ir.TaskFamily) [][]string {
	const (
		unseen = iota
		open
		done
	)
	exists := func(name string) bool {
		return byName[name] != nil || familiesByName[name] != nil
	}
	neighbors := func(name string) []string {
		var next []string
		if task := byName[name]; task != nil {
			for _, use := range task.Uses {
				if use.Task != "" {
					next = append(next, use.Task)
				}
				if use.Family != "" {
					next = append(next, use.Family)
				}
			}
			next = append(next, task.After...)
		} else if family := familiesByName[name]; family != nil {
			for _, use := range family.Uses {
				if use.Task != "" {
					next = append(next, use.Task)
				}
				if use.Family != "" {
					next = append(next, use.Family)
				}
			}
			for _, after := range family.After {
				if after.Task != "" {
					next = append(next, after.Task)
				}
				if after.Family != "" {
					next = append(next, after.Family)
				}
			}
			for _, unitName := range keysOf(family.UnitOverrides) {
				ov := family.UnitOverrides[unitName]
				for _, use := range ov.Uses {
					if use.Task != "" {
						next = append(next, use.Task)
					}
					if use.Family != "" {
						next = append(next, use.Family)
					}
				}
				for _, after := range ov.After {
					if after.Task != "" {
						next = append(next, after.Task)
					}
					if after.Family != "" {
						next = append(next, after.Family)
					}
				}
			}
		}
		sort.Strings(next)
		return next
	}

	all := make([]string, 0, len(byName)+len(familiesByName))
	for name := range byName {
		all = append(all, name)
	}
	for name := range familiesByName {
		all = append(all, name)
	}
	sort.Strings(all)

	state := map[string]int{}
	var stack []string
	var cycles [][]string
	var visit func(name string)
	visit = func(name string) {
		state[name] = open
		stack = append(stack, name)
		for _, other := range neighbors(name) {
			if !exists(other) || other == name {
				continue
			}
			switch state[other] {
			case unseen:
				visit(other)
			case open:
				for i, on := range stack {
					if on == other {
						cycle := append(append([]string{}, stack[i:]...), other)
						cycles = append(cycles, cycle)
						break
					}
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[name] = done
	}
	for _, name := range all {
		if state[name] == unseen {
			visit(name)
		}
	}
	return cycles
}

// rawObject encodes a decoded JSON object, an empty one as none: the data
// forms leave an empty object out, so the two are one.
func rawObject(value map[string]any) (json.RawMessage, error) {
	if len(value) == 0 {
		return nil, nil
	}
	return json.Marshal(value)
}

// rawSectionObject encodes a decoded section JSON object, keeping an empty
// map as "{}" so JSON Schema validation checks an empty object rather than
// empty bytes.
func rawSectionObject(value map[string]any) (json.RawMessage, error) {
	if len(value) == 0 {
		return json.RawMessage("{}"), nil
	}
	return json.Marshal(value)
}

// mergeSectionMaps shallow-merges override onto base, returning a new map.
func mergeSectionMaps(base, override map[string]any) map[string]any {
	merged := make(map[string]any, len(base)+len(override))
	for k, v := range base {
		merged[k] = v
	}
	for k, v := range override {
		merged[k] = v
	}
	return merged
}

// pathInputSpec is the JSON Schema of a path input's spec.
var pathInputSpec = json.RawMessage(`{
	"type": "object",
	"required": ["paths"],
	"additionalProperties": false,
	"properties": {
		"paths": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}},
		"exclude": {"type": "array", "items": {"type": "string", "minLength": 1}}
	}
}`)

// TaskPathSpec is a path input's spec: the paths and globs it covers, and
// those it leaves out.
type TaskPathSpec struct {
	Paths   []string `json:"paths"`
	Exclude []string `json:"exclude,omitempty"`
}

// PathInputSpec returns the JSON Schema of a path input's spec, which the
// core's path resolver registers with.
func PathInputSpec() json.RawMessage { return bytes.Clone(pathInputSpec) }
