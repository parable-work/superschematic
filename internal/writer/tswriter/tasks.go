package tswriter

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// The Tasks kind's declarations (D203, amended): each @tasks, @task and
// @taskFamily class is written with its decorator, the argument the reader
// evaluates back to the declaration. A task or task family named by an edge
// is its class. A path input whose spec is one path is written as that path,
// as the reader takes it.

func init() {
	symbolPackages["taskFamily"] = "@superschematic/tasks"
}

// emitTaskDeclarations renders the declarations def carries.
func (e *emitter) emitTaskDeclarations(def *ir.TypeDef) {
	if t := def.Tasks; t != nil {
		var parts []string
		if t.Image != "" {
			parts = append(parts, "image: "+quote(t.Image))
		}
		if t.Toolchain != "" {
			parts = append(parts, "toolchain: "+quote(t.Toolchain))
		}
		if t.Platform != "" {
			parts = append(parts, "platform: "+quote(t.Platform))
		}
		if platforms := e.platformProfilesLiteral(t.Platforms); platforms != "" {
			parts = append(parts, "platforms: "+platforms)
		}
		if sections := e.sectionsLiteral(t.Sections); sections != "" {
			parts = append(parts, "sections: "+sections)
		}
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("tasks"), objectLiteral(parts))
	}
	if t := def.Task; t != nil {
		var parts []string
		if t.Name != "" {
			parts = append(parts, "name: "+quote(t.Name))
		}
		parts = append(parts, "run: "+stringListLiteral(t.Run))
		if len(t.Inputs) > 0 {
			parts = append(parts, "inputs: "+e.taskInputsLiteral(t.Inputs))
		}
		if len(t.Uses) > 0 {
			parts = append(parts, "uses: "+e.taskUsesLiteral(t.Uses))
		}
		if len(t.After) > 0 {
			after := make([]string, len(t.After))
			for i, class := range t.After {
				e.recordHeritageImports(class)
				after[i] = e.ident(class, "task")
			}
			parts = append(parts, "after: ["+strings.Join(after, ", ")+"]")
		}
		if len(t.Outputs) > 0 {
			parts = append(parts, "outputs: "+taskOutputsLiteral(t.Outputs))
		}
		if len(t.TestReports) > 0 {
			parts = append(parts, "testReports: "+taskTestReportsLiteral(t.TestReports))
		}
		if len(t.Services) > 0 {
			parts = append(parts, "services: "+taskServicesLiteral(t.Services))
		}
		if len(t.Env) > 0 {
			parts = append(parts, "env: "+taskEnvLiteral(t.Env))
		}
		if t.Image != "" {
			parts = append(parts, "image: "+quote(t.Image))
		}
		if t.Toolchain != "" {
			parts = append(parts, "toolchain: "+quote(t.Toolchain))
		}
		if t.Platform != "" {
			parts = append(parts, "platform: "+quote(t.Platform))
		}
		if len(t.Platforms) > 0 {
			parts = append(parts, "platforms: "+stringListLiteral(t.Platforms))
		}
		if t.Hermetic != nil {
			parts = append(parts, "hermetic: "+strconv.FormatBool(*t.Hermetic))
		}
		if sections := e.sectionsLiteral(t.Sections); sections != "" {
			parts = append(parts, "sections: "+sections)
		}
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("task"), objectLiteral(parts))
	}
	if f := def.TaskFamily; f != nil {
		var parts []string
		if f.Name != "" {
			parts = append(parts, "name: "+quote(f.Name))
		}
		parts = append(parts, "over: "+taskFamilyOverLiteral(f.Over))
		parts = append(parts, "run: "+stringListLiteral(f.Run))
		if len(f.Inputs) > 0 {
			parts = append(parts, "inputs: "+e.taskInputsLiteral(f.Inputs))
		}
		if len(f.Uses) > 0 {
			parts = append(parts, "uses: "+e.taskUsesLiteral(f.Uses))
		}
		if len(f.After) > 0 {
			after := make([]string, len(f.After))
			for i, item := range f.After {
				after[i] = e.taskFamilyAfterLiteral(item)
			}
			parts = append(parts, "after: ["+strings.Join(after, ", ")+"]")
		}
		if len(f.Outputs) > 0 {
			parts = append(parts, "outputs: "+taskOutputsLiteral(f.Outputs))
		}
		if len(f.TestReports) > 0 {
			parts = append(parts, "testReports: "+taskTestReportsLiteral(f.TestReports))
		}
		if len(f.Services) > 0 {
			parts = append(parts, "services: "+taskServicesLiteral(f.Services))
		}
		if len(f.Env) > 0 {
			parts = append(parts, "env: "+taskEnvLiteral(f.Env))
		}
		if f.Image != "" {
			parts = append(parts, "image: "+quote(f.Image))
		}
		if f.Toolchain != "" {
			parts = append(parts, "toolchain: "+quote(f.Toolchain))
		}
		if f.Platform != "" {
			parts = append(parts, "platform: "+quote(f.Platform))
		}
		if len(f.Platforms) > 0 {
			parts = append(parts, "platforms: "+stringListLiteral(f.Platforms))
		}
		if f.Hermetic != nil {
			parts = append(parts, "hermetic: "+strconv.FormatBool(*f.Hermetic))
		}
		if sections := e.sectionsLiteral(f.Sections); sections != "" {
			parts = append(parts, "sections: "+sections)
		}
		if unitSections := e.unitSectionsLiteral(f.UnitSections); unitSections != "" {
			parts = append(parts, "unitSections: "+unitSections)
		}
		if unitOverrides := e.unitOverridesLiteral(f.UnitOverrides); unitOverrides != "" {
			parts = append(parts, "unitOverrides: "+unitOverrides)
		}
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("taskFamily"), objectLiteral(parts))
	}
}

func (e *emitter) taskInputsLiteral(inputs []ir.TaskInput) string {
	out := make([]string, len(inputs))
	for i, input := range inputs {
		out[i] = e.taskInputLiteral(input)
	}
	return "[" + strings.Join(out, ", ") + "]"
}

func (e *emitter) taskUsesLiteral(uses []ir.TaskUse) string {
	out := make([]string, len(uses))
	for i, use := range uses {
		out[i] = e.taskUseLiteral(use)
	}
	return "[" + strings.Join(out, ", ") + "]"
}

func (e *emitter) taskUseLiteral(use ir.TaskUse) string {
	var members []string
	if use.Task != "" {
		e.recordHeritageImports(use.Task)
		members = append(members, "task: "+e.ident(use.Task, "task"))
	}
	if use.Family != "" {
		e.recordHeritageImports(use.Family)
		members = append(members, "family: "+e.ident(use.Family, "task family"))
	}
	members = append(members, "output: "+quote(use.Output))
	if use.By != "" {
		members = append(members, "by: "+quote(use.By))
	}
	if use.Optional {
		members = append(members, "optional: true")
	}
	if use.Platform != "" {
		members = append(members, "platform: "+quote(use.Platform))
	}
	return objectLiteral(members)
}

func (e *emitter) taskFamilyAfterLiteral(after ir.TaskFamilyAfter) string {
	if after.Family == "" && after.By == "" && !after.Optional && after.Platform == "" {
		e.recordHeritageImports(after.Task)
		return e.ident(after.Task, "task")
	}
	var members []string
	if after.Task != "" {
		e.recordHeritageImports(after.Task)
		members = append(members, "task: "+e.ident(after.Task, "task"))
	}
	if after.Family != "" {
		e.recordHeritageImports(after.Family)
		members = append(members, "family: "+e.ident(after.Family, "task family"))
	}
	if after.By != "" {
		members = append(members, "by: "+quote(after.By))
	}
	if after.Optional {
		members = append(members, "optional: true")
	}
	if after.Platform != "" {
		members = append(members, "platform: "+quote(after.Platform))
	}
	return objectLiteral(members)
}

func taskFamilyOverLiteral(over ir.TaskFamilyOver) string {
	members := []string{"kind: " + quote(over.Kind)}
	if len(over.Spec) > 0 {
		members = append(members, "spec: "+valueLiteral(map[string]any(over.Spec)))
	}
	if len(over.Include) > 0 {
		members = append(members, "include: "+stringListLiteral(over.Include))
	}
	if len(over.Exclude) > 0 {
		members = append(members, "exclude: "+stringListLiteral(over.Exclude))
	}
	if len(over.Holds) > 0 {
		members = append(members, "holds: "+stringListLiteral(over.Holds))
	}
	if over.Name != "" {
		members = append(members, "name: "+quote(over.Name))
	}
	if over.AllowEmpty {
		members = append(members, "allowEmpty: true")
	}
	return objectLiteral(members)
}

func taskOutputsLiteral(outputs []ir.TaskOutput) string {
	out := make([]string, len(outputs))
	for i, item := range outputs {
		members := []string{"name: " + quote(item.Name)}
		if item.Kind != "" {
			members = append(members, "kind: "+quote(string(item.Kind)))
		}
		if len(item.Paths) > 0 {
			members = append(members, "paths: "+stringListLiteral(item.Paths))
		}
		if item.KeyBy != "" {
			members = append(members, "keyBy: "+quote(string(item.KeyBy)))
		}
		out[i] = objectLiteral(members)
	}
	return "[" + strings.Join(out, ", ") + "]"
}

func taskServicesLiteral(services []ir.TaskService) string {
	out := make([]string, len(services))
	for i, svc := range services {
		members := []string{"name: " + quote(svc.Name), "image: " + quote(svc.Image)}
		if len(svc.Command) > 0 {
			members = append(members, "command: "+stringListLiteral(svc.Command))
		}
		if svc.Privileged {
			members = append(members, "privileged: true")
		}
		out[i] = objectLiteral(members)
	}
	return "[" + strings.Join(out, ", ") + "]"
}

func taskTestReportsLiteral(reports []ir.TaskTestReport) string {
	out := make([]string, len(reports))
	for i, rep := range reports {
		members := []string{
			"format: " + quote(string(rep.Format)),
			"paths: " + stringListLiteral(rep.Paths),
		}
		if rep.MinTests > 0 {
			members = append(members, "minTests: "+strconv.Itoa(rep.MinTests))
		}
		if rep.MinPassed > 0 {
			members = append(members, "minPassed: "+strconv.Itoa(rep.MinPassed))
		}
		if len(rep.ForbidSkipPatterns) > 0 {
			members = append(members, "forbidSkipPatterns: "+stringListLiteral(rep.ForbidSkipPatterns))
		}
		out[i] = objectLiteral(members)
	}
	return "[" + strings.Join(out, ", ") + "]"
}

func taskEnvLiteral(env map[string]string) string {
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)
	members := make([]string, len(names))
	for i, name := range names {
		members[i] = propertyName(name) + ": " + quote(env[name])
	}
	return objectLiteral(members)
}

// taskInputLiteral renders one input: a path input of one path and no
// exclusion as the path, and any other as its kind and spec.
func (e *emitter) taskInputLiteral(input ir.TaskInput) string {
	spec := input.Spec
	if input.Kind == ir.TaskPathInput && len(spec) == 1 {
		if paths, ok := spec["paths"].([]any); ok && len(paths) == 1 {
			if p, ok := paths[0].(string); ok {
				return quote(p)
			}
		}
	}
	members := []string{"kind: " + quote(input.Kind)}
	if len(spec) > 0 {
		members = append(members, "spec: "+valueLiteral(map[string]any(spec)))
	}
	return objectLiteral(members)
}

// sectionsLiteral renders a declaration's sections, "" for none.
func (e *emitter) sectionsLiteral(sections map[string]map[string]any) string {
	if len(sections) == 0 {
		return ""
	}
	value := make(map[string]any, len(sections))
	for name, part := range sections {
		value[name] = part
	}
	return valueLiteral(value)
}

// platformProfilesLiteral renders `@tasks` per-platform profiles, "" for none.
func (e *emitter) platformProfilesLiteral(profiles map[string]ir.TaskPlatformProfile) string {
	if len(profiles) == 0 {
		return ""
	}
	plats := make([]string, 0, len(profiles))
	for p := range profiles {
		plats = append(plats, p)
	}
	sort.Strings(plats)
	entries := make([]string, len(plats))
	for i, p := range plats {
		prof := profiles[p]
		var fields []string
		if prof.Image != "" {
			fields = append(fields, "image: "+quote(prof.Image))
		}
		if prof.Toolchain != "" {
			fields = append(fields, "toolchain: "+quote(prof.Toolchain))
		}
		if sections := e.sectionsLiteral(prof.Sections); sections != "" {
			fields = append(fields, "sections: "+sections)
		}
		entries[i] = propertyName(p) + ": " + objectLiteral(fields)
	}
	return objectLiteral(entries)
}

// unitSectionsLiteral renders a family's unitSections, "" for none.
func (e *emitter) unitSectionsLiteral(unitSections map[string]map[string]map[string]any) string {
	if len(unitSections) == 0 {
		return ""
	}
	value := make(map[string]any, len(unitSections))
	for unit, secs := range unitSections {
		secMap := make(map[string]any, len(secs))
		for secName, part := range secs {
			secMap[secName] = part
		}
		value[unit] = secMap
	}
	return valueLiteral(value)
}

// unitOverridesLiteral renders a family's unitOverrides, "" for none.
func (e *emitter) unitOverridesLiteral(unitOverrides map[string]ir.TaskFamilyUnitOverride) string {
	if len(unitOverrides) == 0 {
		return ""
	}
	units := make([]string, 0, len(unitOverrides))
	for unit := range unitOverrides {
		units = append(units, unit)
	}
	sort.Strings(units)
	entries := make([]string, len(units))
	for i, unit := range units {
		ov := unitOverrides[unit]
		var fields []string
		if len(ov.Run) > 0 {
			fields = append(fields, "run: "+stringListLiteral(ov.Run))
		}
		if len(ov.Inputs) > 0 {
			fields = append(fields, "inputs: "+e.taskInputsLiteral(ov.Inputs))
		}
		if len(ov.Uses) > 0 {
			fields = append(fields, "uses: "+e.taskUsesLiteral(ov.Uses))
		}
		if len(ov.After) > 0 {
			after := make([]string, len(ov.After))
			for j, item := range ov.After {
				after[j] = e.taskFamilyAfterLiteral(item)
			}
			fields = append(fields, "after: ["+strings.Join(after, ", ")+"]")
		}
		if len(ov.Env) > 0 {
			fields = append(fields, "env: "+taskEnvLiteral(ov.Env))
		}
		if sections := e.sectionsLiteral(ov.Sections); sections != "" {
			fields = append(fields, "sections: "+sections)
		}
		entries[i] = propertyName(unit) + ": " + objectLiteral(fields)
	}
	return objectLiteral(entries)
}

// taskClassRefs returns the classes def's @task or @taskFamily names as
// values: the tasks and task families whose outputs it uses and those it
// follows.
func taskClassRefs(def *ir.TypeDef) []string {
	var refs []string
	if def.Task != nil {
		refs = append(refs, def.Task.After...)
		for _, use := range def.Task.Uses {
			if use.Task != "" {
				refs = append(refs, use.Task)
			}
			if use.Family != "" {
				refs = append(refs, use.Family)
			}
		}
	}
	if def.TaskFamily != nil {
		for _, use := range def.TaskFamily.Uses {
			if use.Task != "" {
				refs = append(refs, use.Task)
			}
			if use.Family != "" {
				refs = append(refs, use.Family)
			}
		}
		for _, after := range def.TaskFamily.After {
			if after.Task != "" {
				refs = append(refs, after.Task)
			}
			if after.Family != "" {
				refs = append(refs, after.Family)
			}
		}
		units := make([]string, 0, len(def.TaskFamily.UnitOverrides))
		for u := range def.TaskFamily.UnitOverrides {
			units = append(units, u)
		}
		sort.Strings(units)
		for _, u := range units {
			ov := def.TaskFamily.UnitOverrides[u]
			for _, use := range ov.Uses {
				if use.Task != "" {
					refs = append(refs, use.Task)
				}
				if use.Family != "" {
					refs = append(refs, use.Family)
				}
			}
			for _, after := range ov.After {
				if after.Task != "" {
					refs = append(refs, after.Task)
				}
				if after.Family != "" {
					refs = append(refs, after.Family)
				}
			}
		}
	}
	return refs
}
