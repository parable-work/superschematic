package tasks

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/tasks"
)

// The scope is the union of in-scope paths. Keep generated reads separate
// so an old import cannot acquire a dependency from the new tree.
type vitestScope struct {
	inside     map[string]bool
	head, base testOutputs
}

// A mixed diff can include paths outside the Vitest task. Only separate
// them when the same task and producers cover the inventory in both
// revisions. An explicit source is always in scope.
func (s TestScope) taskScope(base, head registry.TaskTree, reg *registry.Registry, changes map[string]bool) (vitestScope, error) {
	inside := map[string]bool{s.File: true}
	for _, file := range s.Inputs {
		inside[file] = true
	}
	work, current, err := s.taskInputs(head, reg, changes, inside)
	if err != nil {
		return vitestScope{}, fmt.Errorf("head: %w", err)
	}
	scope := vitestScope{inside: inside, head: current}
	if !slices.Equal(base.Entries(), head.Entries()) {
		before, previous, err := s.taskInputs(base, reg, changes, inside)
		if err != nil {
			return vitestScope{}, fmt.Errorf("base: %w", err)
		}
		if !maps.Equal(before, work) {
			return vitestScope{}, fmt.Errorf("task %s or its producers changed definition or resolved values", s.Task)
		}
		scope.base = previous
	}
	return scope, nil
}

// Use the strict plan to expand families, resolve workspace dependencies
// and validate producers. Follow uses edges only. After orders work but
// passes no bytes.
func (s TestScope) taskInputs(tree registry.TaskTree, reg *registry.Registry, changes, inside map[string]bool) (map[string]string, testOutputs, error) {
	data, err := tree.Read(s.File)
	if err != nil {
		return nil, nil, err
	}
	file, err := tasks.Decode(data)
	if err != nil {
		return nil, nil, err
	}
	inputs := map[string][]*resolvedInput{}
	inventory := map[string]bool{}
	in := PlanInput{Tree: tree, Registry: reg, File: file, Format: s.Format}
	in.observeInput = func(name string, input tasks.Input, resolved *resolvedInput) {
		inputs[name] = append(inputs[name], resolved)
		if name != s.Task || input.Kind != "js-package" {
			return
		}
		var spec struct{ Dir string }
		if json.Unmarshal(input.Spec, &spec) == nil && spec.Dir == s.Dir {
			for _, file := range resolved.paths {
				inventory[file] = true
			}
		}
	}
	plan, err := Plan(in)
	if err != nil {
		return nil, nil, err
	}
	for _, test := range s.Tests {
		if _, ok := tree.Entry(test); ok && !inventory[test] {
			return nil, nil, fmt.Errorf("task %s has no js-package input at %s covering %s", s.Task, s.Dir, test)
		}
	}
	work := map[string]string{}
	edited := map[string][]string{}
	queue := []string{s.Task}
	for i := 0; i < len(queue); i++ {
		name := queue[i]
		if _, seen := work[name]; seen {
			continue
		}
		task := plan.Tasks[name]
		if task.Key == nil && task.PreKey == nil {
			return nil, nil, fmt.Errorf("expected a hermetic task %s", name)
		}
		edited[name] = nil
		work[name] = task.WorkHash
		for _, input := range inputs[name] {
			// A resolver can report the meaning of a file instead of
			// its path. A changed value cannot be scoped by filename.
			work[name] += "/" + input.valueHash
			for _, file := range input.paths {
				if changes[file] {
					inside[file] = true
					edited[name] = append(edited[name], file)
				}
			}
		}
		for _, use := range task.Uses {
			queue = append(queue, use.Task)
		}
	}
	return work, testRestores(plan, file, s.Task, edited), nil
}
