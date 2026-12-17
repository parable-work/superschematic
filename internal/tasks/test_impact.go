package tasks

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/registry"
)

// TestScope describes one advisory comparison. Tests, if supplied, is
// Vitest's file inventory at head. Inputs add source files reached through
// contracts, even when their own bytes did not change.
type TestScope struct {
	Kind, Dir, Weights string
	SuiteDir           string
	File, Task, Format string
	Inputs, Tests      []string
	Shards             int
}

// TestImpact describes candidates within one suite. A report never
// authorizes a skip. Full means to keep the entire suite.
type TestImpact struct {
	Kind           string          `json:"kind"`
	Dir            string          `json:"dir"`
	Mode           string          `json:"mode"`
	SuiteDir       string          `json:"suiteDir,omitempty"`
	Inventory      []string        `json:"inventory,omitempty"`
	Reasons        []string        `json:"reasons"`
	Task           string          `json:"task,omitempty"`
	OutsideTask    []string        `json:"outsideTask,omitempty"`
	GeneratedReads []GeneratedRead `json:"generatedReads,omitempty"`
	Total          int             `json:"total"`
	Selected       []string        `json:"selected"`
	Evidence       []TestTrace     `json:"evidence"`
	Shards         [][]string      `json:"shards"`
}

// TestTrace follows a test to a change or a read with an unknown target.
type TestTrace struct {
	Revision string   `json:"revision"`
	Path     []string `json:"path"`
	Reason   string   `json:"reason"`
}

type testGraph struct {
	units     map[string]bool
	reads     map[string][]string
	gaps      map[string]string
	generated map[string]GeneratedRead
	fallback  string
}

func (s TestScope) graph(tree registry.TaskTree, reg *registry.Registry, generated testOutputs) (*testGraph, error) {
	g := &testGraph{units: map[string]bool{}, reads: map[string][]string{}, gaps: map[string]string{}}
	var err error
	switch s.Kind {
	case "vitest":
		err = g.vitest(tree, s, generated)
	case "go":
		err = g.goPackages(tree, s.Dir)
	case "rust":
		err = g.crates(tree, reg, s.Dir)
	default:
		return nil, fmt.Errorf("expected vitest, go or rust, got %q", s.Kind)
	}
	return g, err
}

// CompareTests follows edges within each revision separately. An old
// import can still explain why a surviving test should run.
func CompareTests(base, head registry.TaskTree, reg *registry.Registry, s TestScope) (*TestImpact, error) {
	if !fs.ValidPath(s.Dir) || s.Shards < 1 {
		return nil, fmt.Errorf("expected a repository-relative directory and a positive shard count")
	}
	if s.Tests != nil && (s.Kind != "vitest" || len(s.Tests) == 0) {
		return nil, fmt.Errorf("--tests needs a nonempty Vitest inventory")
	}
	for _, file := range s.Tests {
		if _, ok := head.Entry(file); !ok || !fs.ValidPath(file) || !isJSSourceFile(file) {
			return nil, fmt.Errorf("expected a tracked JS or TS test at head, got %q", file)
		}
	}
	if s.Task != "" || s.File != "" {
		if s.Task == "" || !fs.ValidPath(s.File) || s.File == "." || s.Tests == nil {
			return nil, fmt.Errorf("task scope needs --task, --file and --tests for Vitest")
		}
	}
	if s.SuiteDir != "" {
		if s.Task == "" || !fs.ValidPath(s.SuiteDir) || s.SuiteDir == "." ||
			(s.Dir != "." && !strings.HasPrefix(s.SuiteDir, s.Dir+"/")) {
			return nil, fmt.Errorf("--suite-dir needs a directory below --dir and a scoped Vitest task")
		}
		inventory := slices.Clone(s.Tests)
		slices.Sort(inventory)
		if len(slices.Compact(inventory)) != len(s.Tests) {
			return nil, fmt.Errorf("duplicate test in --tests")
		}
	}
	changes := map[string]bool{}
	for _, file := range s.Inputs {
		if !fs.ValidPath(file) || file == "." {
			return nil, fmt.Errorf("invalid source path %q", file)
		}
		changes[file] = true
	}
	for _, entry := range base.Entries() {
		if other, ok := head.Entry(entry.Path); !ok || entry != other {
			changes[entry.Path] = true
		}
	}
	for _, entry := range head.Entries() {
		if _, ok := base.Entry(entry.Path); !ok {
			changes[entry.Path] = true
		}
	}

	var scope vitestScope
	var scopeErr error
	if s.Task != "" {
		scope, scopeErr = s.taskScope(base, head, reg, changes)
	}
	now, err := s.graph(head, reg, scope.head)
	if err != nil {
		return nil, fmt.Errorf("head: %w", err)
	}
	if len(now.units) == 0 {
		return nil, fmt.Errorf("no %s tests found at %s", s.Kind, s.Dir)
	}
	report := &TestImpact{Kind: s.Kind, Dir: s.Dir, Total: len(now.units), Mode: "candidates", Reasons: []string{}, Evidence: []TestTrace{}}
	reached := map[string]bool{}
	selected := map[string]bool{}
	collect := func(g *testGraph, side string) {
		if g.fallback != "" {
			report.Reasons = append(report.Reasons, side+": "+g.fallback)
			return
		}
		for _, file := range slices.Sorted(maps.Keys(g.generated)) {
			edge := g.generated[file]
			edge.Revision = side
			report.GeneratedReads = append(report.GeneratedReads, edge)
		}
		for _, trace := range g.trace(side, changes, now.units, reached) {
			selected[trace.Path[0]] = true
			report.Evidence = append(report.Evidence, trace)
		}
	}
	collect(now, "head")
	if !slices.Equal(base.Entries(), head.Entries()) {
		before, err := s.graph(base, reg, scope.base)
		if err != nil {
			report.Reasons = append(report.Reasons, "base: "+err.Error())
		} else {
			collect(before, "base")
		}
	}
	if len(changes) == 0 {
		report.Reasons = append(report.Reasons, "no input changes")
	}
	report.Task = s.Task
	if scopeErr != nil {
		report.Reasons = append(report.Reasons, scopeErr.Error())
	}
	for _, file := range slices.Sorted(maps.Keys(changes)) {
		if reached[file] {
			continue
		}
		if len(reached) > 0 && scope.inside != nil && !scope.inside[file] && s.Dir != "." && !strings.HasPrefix(file, s.Dir+"/") {
			report.OutsideTask = append(report.OutsideTask, file)
		} else {
			report.Reasons = append(report.Reasons, "no test path for "+file)
		}
	}
	if s.SuiteDir != "" {
		// Project only after resolving every change against the full inventory.
		// A path outside this directory can still invalidate the whole task.
		report.SuiteDir = s.SuiteDir
		for test := range now.units {
			if !strings.HasPrefix(test, s.SuiteDir+"/") {
				delete(now.units, test)
				delete(selected, test)
			}
		}
		if len(now.units) == 0 {
			return nil, fmt.Errorf("no tests in --suite-dir %s", s.SuiteDir)
		}
		report.Inventory = slices.Sorted(maps.Keys(now.units))
		report.Total = len(now.units)
		report.Evidence = slices.DeleteFunc(report.Evidence, func(e TestTrace) bool { return !now.units[e.Path[0]] })
		if !slices.ContainsFunc(report.Evidence, func(e TestTrace) bool { return e.Reason == "input" }) {
			report.Reasons = append(report.Reasons, "no input witness in "+s.SuiteDir)
		}
	}
	if len(report.Reasons) > 0 {
		report.Mode, selected = "full", now.units
	}
	report.Selected = slices.Sorted(maps.Keys(selected))
	weights := map[string]int{}
	if s.Weights != "" {
		data, err := head.Read(s.Weights)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &weights); err != nil {
			return nil, fmt.Errorf("%s: %w", s.Weights, err)
		}
	}
	report.Shards = partitionTests(report.Selected, s, weights)
	return report, nil
}

// Walk from the surviving tests to their inputs, then back from each
// reached change. One shortest witness per test suffices for each graph.
func (g *testGraph) trace(side string, changes, surviving, reached map[string]bool) []TestTrace {
	var roots []string
	visited := map[string]bool{}
	for _, unit := range slices.Sorted(maps.Keys(g.units)) {
		if surviving[unit] {
			roots = append(roots, unit)
			visited[unit] = true
		}
	}
	readers := map[string][]string{}
	var queue []string
	next := map[string]string{}
	for i := 0; i < len(roots); i++ {
		node := roots[i]
		if changes[node] {
			reached[node] = true
		}
		if changes[node] || g.gaps[node] != "" {
			queue = append(queue, node)
			next[node] = ""
		}
		slices.Sort(g.reads[node])
		for _, dep := range g.reads[node] {
			readers[dep] = append(readers[dep], node)
			if !visited[dep] {
				visited[dep] = true
				roots = append(roots, dep)
			}
		}
	}
	var out []TestTrace
	for i := 0; i < len(queue); i++ {
		node := queue[i]
		if surviving[node] && g.units[node] {
			trace := TestTrace{Revision: side, Reason: "input"}
			for p := node; p != ""; p = next[p] {
				trace.Path = append(trace.Path, p)
				if g.gaps[p] != "" {
					trace.Reason = g.gaps[p]
				}
			}
			out = append(out, trace)
		}
		for _, reader := range readers[node] {
			if _, seen := next[reader]; !seen {
				next[reader] = node
				queue = append(queue, reader)
			}
		}
	}
	return out
}

// Distribute the selected tests only. A test without a cost takes the
// median of the known costs. Ties use the path, then the shard index.
func partitionTests(selected []string, s TestScope, weights map[string]int) [][]string {
	cost := map[string]int{}
	var known []int
	for file, weight := range weights {
		key := path.Join(s.Dir, file)
		cost[key] = max(1, cost[key], weight)
	}
	for _, test := range selected {
		if weight, ok := cost[test]; ok {
			known = append(known, weight)
		}
	}
	slices.Sort(known)
	for _, test := range selected {
		if _, ok := cost[test]; !ok {
			cost[test] = 1
			if len(known) > 0 {
				cost[test] = known[len(known)/2]
			}
		}
	}
	order := slices.Clone(selected)
	slices.SortFunc(order, func(a, b string) int {
		if cost[a] == cost[b] {
			return strings.Compare(a, b)
		}
		return cost[b] - cost[a]
	})
	shards := make([][]string, min(s.Shards, len(order)))
	load := make([]int, len(shards))
	for _, name := range order {
		i := slices.Index(load, slices.Min(load))
		shards[i] = append(shards[i], name)
		load[i] += cost[name]
	}
	return shards
}
