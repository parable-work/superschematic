package tasks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/tasks"
)

// Render returns the task file a Tasks schema declares. It is a pure
// function of the schema: it reads no file, no clock and nothing of the
// machine, so one schema gives one file from any checkout.
//
// A task's inputs, edges, outputs and service containers are sets, so
// each is written sorted and the order a schema lists them in changes no
// byte and no key. `run` keeps its order.
func Render(schema *ir.Schema) (*tasks.File, error) {
	decl := ir.TasksOf(schema)
	file := &tasks.File{Version: tasks.FileVersion, Tasks: map[string]tasks.Task{}}
	if decl == nil {
		return file, nil
	}
	file.Image, file.Toolchain, file.Platform = decl.Image, decl.Toolchain, decl.Platform
	if len(decl.Platforms) > 0 {
		file.Platforms = make(map[string]tasks.PlatformProfile, len(decl.Platforms))
		for _, plat := range slices.Sorted(maps.Keys(decl.Platforms)) {
			prof := decl.Platforms[plat]
			rendered := tasks.PlatformProfile{
				Image:     prof.Image,
				Toolchain: prof.Toolchain,
			}
			profSections, err := canonicalSections(prof.Sections)
			if err != nil {
				return nil, fmt.Errorf("@tasks platforms[%q] sections: %w", plat, err)
			}
			rendered.Sections = profSections
			file.Platforms[plat] = rendered
		}
	}
	sections, err := canonicalSections(decl.Sections)
	if err != nil {
		return nil, fmt.Errorf("@tasks sections: %w", err)
	}
	file.Sections = sections
	for _, t := range decl.Tasks {
		if _, dup := file.Tasks[t.Name]; dup {
			return nil, fmt.Errorf("two tasks are named %s", t.Name)
		}
		task := tasks.Task{
			Run:      append([]string{}, t.Run...),
			After:    sortedStrings(t.After),
			Env:      t.Env,
			Hermetic: t.Hermetic,
		}
		if t.OwnImage {
			task.Image = t.Image
		}
		if t.OwnToolchain {
			task.Toolchain = t.Toolchain
		}
		if t.OwnPlatform {
			task.Platform = t.Platform
		}
		if len(t.Platforms) > 0 {
			task.Platforms = sortedStrings(t.Platforms)
		}
		if task.Inputs, err = renderInputs(t.Inputs, "task "+t.Name); err != nil {
			return nil, err
		}
		task.Uses = renderUses(t.Uses)
		task.Outputs = renderOutputs(t.Outputs)
		task.TestReports = renderTestReports(t.TestReports)
		task.Services = renderServices(t.Services)
		if task.Sections, err = canonicalSections(t.Sections); err != nil {
			return nil, fmt.Errorf("task %s sections: %w", t.Name, err)
		}
		file.Tasks[t.Name] = task
	}
	if len(decl.Families) > 0 {
		file.Families = make(map[string]tasks.Family, len(decl.Families))
		for _, f := range decl.Families {
			if _, dup := file.Tasks[f.Name]; dup {
				return nil, fmt.Errorf("a task and a task family are both named %s", f.Name)
			}
			if _, dup := file.Families[f.Name]; dup {
				return nil, fmt.Errorf("two task families are named %s", f.Name)
			}
			overSpec, err := canonicalRaw(f.Over.Spec)
			if err != nil {
				return nil, fmt.Errorf("task family %s: over spec of kind %s: %w", f.Name, f.Over.Kind, err)
			}
			fam := tasks.Family{
				Over: tasks.FamilyOver{
					Kind:       f.Over.Kind,
					Spec:       overSpec,
					Include:    sortedStrings(f.Over.Include),
					Exclude:    sortedStrings(f.Over.Exclude),
					Holds:      sortedStrings(f.Over.Holds),
					Name:       f.Over.Name,
					AllowEmpty: f.Over.AllowEmpty,
				},
				Run:      append([]string{}, f.Run...),
				Env:      f.Env,
				Hermetic: f.Hermetic,
			}
			if f.OwnImage {
				fam.Image = f.Image
			}
			if f.OwnToolchain {
				fam.Toolchain = f.Toolchain
			}
			if f.OwnPlatform {
				fam.Platform = f.Platform
			}
			if len(f.Platforms) > 0 {
				fam.Platforms = sortedStrings(f.Platforms)
			}
			if fam.Inputs, err = renderInputs(f.Inputs, "task family "+f.Name); err != nil {
				return nil, err
			}
			fam.Uses = renderUses(f.Uses)
			fam.After = renderFamilyAfter(f.After)
			fam.Outputs = renderOutputs(f.Outputs)
			fam.TestReports = renderTestReports(f.TestReports)
			fam.Services = renderServices(f.Services)
			if fam.Sections, err = canonicalSections(f.Sections); err != nil {
				return nil, fmt.Errorf("task family %s sections: %w", f.Name, err)
			}
			if len(f.UnitSections) > 0 {
				fam.UnitSections = make(map[string]map[string]json.RawMessage, len(f.UnitSections))
				for _, unit := range slices.Sorted(maps.Keys(f.UnitSections)) {
					rendered, err := canonicalSections(f.UnitSections[unit])
					if err != nil {
						return nil, fmt.Errorf("task family %s unitSections[%q]: %w", f.Name, unit, err)
					}
					if len(rendered) > 0 {
						fam.UnitSections[unit] = rendered
					}
				}
				if len(fam.UnitSections) == 0 {
					fam.UnitSections = nil
				}
			}
			if len(f.UnitOverrides) > 0 {
				fam.UnitOverrides = make(map[string]tasks.FamilyUnitOverride, len(f.UnitOverrides))
				for _, unit := range slices.Sorted(maps.Keys(f.UnitOverrides)) {
					ov := f.UnitOverrides[unit]
					rendered := tasks.FamilyUnitOverride{
						Uses:  renderUses(ov.Uses),
						After: renderFamilyAfter(ov.After),
						Env:   ov.Env,
					}
					if len(ov.Run) > 0 {
						rendered.Run = append([]string{}, ov.Run...)
					}
					if rendered.Inputs, err = renderInputs(ov.Inputs, fmt.Sprintf("task family %s unitOverrides[%q]", f.Name, unit)); err != nil {
						return nil, err
					}
					if rendered.Sections, err = canonicalSections(ov.Sections); err != nil {
						return nil, fmt.Errorf("task family %s unitOverrides[%q] sections: %w", f.Name, unit, err)
					}
					fam.UnitOverrides[unit] = rendered
				}
			}
			file.Families[f.Name] = fam
		}
	}
	return file, nil
}

func sortedStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

func renderInputs(inputs []ir.TaskInput, owner string) ([]tasks.Input, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	out := make([]tasks.Input, 0, len(inputs))
	for _, input := range inputs {
		spec, err := canonicalRaw(input.Spec)
		if err != nil {
			return nil, fmt.Errorf("%s: input of kind %s: %w", owner, input.Kind, err)
		}
		out = append(out, tasks.Input{Kind: input.Kind, Spec: spec})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return bytes.Compare(a.Spec, b.Spec) < 0
	})
	return out, nil
}

func renderUses(uses []ir.TaskUse) []tasks.Use {
	if len(uses) == 0 {
		return nil
	}
	out := make([]tasks.Use, 0, len(uses))
	for _, use := range uses {
		out = append(out, tasks.Use{
			Task:     use.Task,
			Family:   use.Family,
			Output:   use.Output,
			By:       use.By,
			Optional: use.Optional,
			Platform: use.Platform,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Task != b.Task {
			return a.Task < b.Task
		}
		if a.Family != b.Family {
			return a.Family < b.Family
		}
		if a.Output != b.Output {
			return a.Output < b.Output
		}
		if a.By != b.By {
			return a.By < b.By
		}
		return a.Platform < b.Platform
	})
	return out
}

func renderFamilyAfter(after []ir.TaskFamilyAfter) []tasks.FamilyAfter {
	if len(after) == 0 {
		return nil
	}
	out := make([]tasks.FamilyAfter, 0, len(after))
	for _, edge := range after {
		out = append(out, tasks.FamilyAfter{
			Task:     edge.Task,
			Family:   edge.Family,
			By:       edge.By,
			Optional: edge.Optional,
			Platform: edge.Platform,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Task != b.Task {
			return a.Task < b.Task
		}
		if a.Family != b.Family {
			return a.Family < b.Family
		}
		if a.By != b.By {
			return a.By < b.By
		}
		return a.Platform < b.Platform
	})
	return out
}

func renderOutputs(outputs []ir.TaskOutput) []tasks.Output {
	if len(outputs) == 0 {
		return nil
	}
	out := make([]tasks.Output, 0, len(outputs))
	for _, item := range outputs {
		rendered := tasks.Output{
			Name:  item.Name,
			Kind:  string(item.OutputKind()),
			Paths: sortedStrings(item.Paths),
		}
		if item.OutputKeyBy() == ir.TaskOutputKeyByContent {
			rendered.KeyBy = tasks.OutputKeyByContent
		}
		out = append(out, rendered)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func renderServices(services []ir.TaskService) []tasks.Service {
	if len(services) == 0 {
		return nil
	}
	out := make([]tasks.Service, 0, len(services))
	for _, svc := range services {
		out = append(out, tasks.Service{
			Name:       svc.Name,
			Image:      svc.Image,
			Command:    append([]string(nil), svc.Command...),
			Privileged: svc.Privileged,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func renderTestReports(reports []ir.TaskTestReport) []tasks.TestReport {
	if len(reports) == 0 {
		return nil
	}
	out := make([]tasks.TestReport, 0, len(reports))
	for _, rep := range reports {
		rendered := tasks.TestReport{
			Format:             string(rep.Format),
			Paths:              sortedStrings(rep.Paths),
			MinTests:           rep.MinTests,
			MinPassed:          rep.MinPassed,
			ForbidSkipPatterns: append([]string(nil), rep.ForbidSkipPatterns...),
		}
		if len(rendered.ForbidSkipPatterns) == 0 {
			rendered.ForbidSkipPatterns = nil
		}
		out = append(out, rendered)
	}
	return out
}

// RenderBytes is Render, encoded as the file is committed.
func RenderBytes(schema *ir.Schema) ([]byte, error) {
	file, err := Render(schema)
	if err != nil {
		return nil, err
	}
	return file.Encode()
}

// canonicalRaw returns a decoded JSON object in canonical JSON, or nil
// for none: an empty object is none, as the data forms leave it out.
func canonicalRaw(value map[string]any) (json.RawMessage, error) {
	if len(value) == 0 {
		return nil, nil
	}
	return tasks.Canonical(value)
}

func canonicalSections(sections map[string]map[string]any) (map[string]json.RawMessage, error) {
	if len(sections) == 0 {
		return nil, nil
	}
	out := make(map[string]json.RawMessage, len(sections))
	for _, name := range slices.Sorted(maps.Keys(sections)) {
		value, err := tasks.Canonical(map[string]any(sections[name]))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out[name] = value
	}
	return out, nil
}
