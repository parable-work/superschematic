package tasks

import (
	"container/heap"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/tasks"
)

// PlanInput is what a plan is computed from.
type PlanInput struct {
	// Registry holds the input resolvers.
	Registry *registry.Registry

	// File is the task file at the commit, and Tree the commit's tree.
	File *tasks.File
	Tree registry.TaskTree

	// Format is the repository's object format, sha1 or sha256. It is
	// part of the key version, so keys of two formats never compare
	// equal.
	Format string

	// Commit is the commit's id.
	Commit string

	// Base is the id of the commit the plan's commit lands on, and
	// BaseFile the task file there. Both are empty for a plan with no
	// base, as a commit that has landed has.
	Base     string
	BaseFile *tasks.File

	// Timings, when set, receives what resolving the inputs cost, by
	// resolver kind.
	Timings *Timings

	// packageBundles maps a package projection to the declared output
	// containing the same files. Only the current plan needs coverage checks.
	packageBundles map[tasks.Use]tasks.Use

	// trace retains source paths only for the advisory consumer report.
	trace *consumerTrace

	// observeInput sees every task that shares a resolution. Only the
	// test preview needs to retain its tracked paths after hashing.
	observeInput func(string, tasks.Input, *resolvedInput)

	// resolved holds each input resolved once: tasks that name one unit
	// read one resolution.
	resolved map[string]*resolvedInput

	// unitsCache holds each family unit discovery once per (kind, spec).
	unitsCache map[string]*unitsResult
}

// planTree shares schema indexes and parsed imports across family
// expansion and input resolution for this commit only. Each traversal
// still resolves the imports with its own service and tsconfig rules.
type planTree struct {
	registry.TaskTree
	resolvers map[string]registry.TaskResolveFunc
	schemas   map[string]*preparedSchemaRoot
	imports   map[string]jsReferences
}

// Timings is what a plan's inputs and family unit discovery cost to resolve,
// by resolver kind.
type Timings struct {
	Kinds map[string]*KindTiming
	Units map[string]*UnitTiming
}

// KindTiming is the cost of one kind's inputs: how many inputs the tasks
// name, how many of those differ and were resolved, the tracked files
// they resolved to, and the time the resolver took.
type KindTiming struct {
	Inputs   int
	Resolved int
	Files    int
	Duration time.Duration
}

// UnitTiming is the cost of one kind's unit discovery: how many families
// expand over it, how many distinct specs were resolved, the discovered
// units, and the time the resolver took.
type UnitTiming struct {
	Families int
	Resolved int
	Units    int
	Duration time.Duration
}

func (t *Timings) unitTiming(kind string) *UnitTiming {
	if t.Units == nil {
		t.Units = map[string]*UnitTiming{}
	}
	if t.Units[kind] == nil {
		t.Units[kind] = &UnitTiming{}
	}
	return t.Units[kind]
}

// resolvedInput is one input's resolution, or the error it met.
type resolvedInput struct {
	// digest is the input's digest and files the number of tracked files
	// it covers: both are the input's alone, so they are worked out once.
	digest    string
	files     int
	generated []registry.TaskGeneratedPath
	reads     []ConsumerRead
	paths     []string
	valueHash string
	err       error
}

// KeyVersion is the key version of a repository of the format: the key
// definition's version and the format's name.
func KeyVersion(format string) string {
	return fmt.Sprintf("%d:%s", tasks.KeyVersion, format)
}

// Plan computes the plan of a commit: every task's work hash and input
// key (or pre-key and awaits when pending), and an order that runs each
// task after the tasks it uses and the tasks it follows.
//
// A ready hermetic task's key covers, in order: the key version; the
// task's work hash; the digest of each of its inputs; and the key of each
// upstream task whose output it uses by key. A task that is not hermetic
// has no key.
//
// When a hermetic task uses an upstream output whose keyBy is "content",
// or uses by key an output of an upstream task that is itself pending, its
// final key cannot be known until those upstream tasks finish (#920). Plan
// then emits a pre-key covering everything already known (version, work
// hash, inputs, base fields when edited, and any ready key-based uses)
// under a distinct domain tag, together with the sorted awaits entries
// ("content" for content-keyed outputs, "key" for key-based outputs of
// pending upstream tasks). The runner completes the pre-key with
// tasks.CompleteKey once each awaited digest or completed key is known,
// propagating through multi-hop chains.
//
// With a base, a task whose work hash differs from the base's is keyed on
// both hashes and on the inputs of both definitions, so a change that
// edits a task cannot reuse a pass of the task it replaced, and cannot
// pass by narrowing what the task reads. Those keys (or pre-keys) differ
// from those of the same tree with no base: after the change lands, that
// task and each task that uses it by key runs once more.
func Plan(in PlanInput) (*tasks.Plan, error) {
	if in.Format != FormatSHA1 && in.Format != FormatSHA256 {
		return nil, fmt.Errorf("object format %q is neither sha1 nor sha256", in.Format)
	}
	in.Tree = &planTree{
		TaskTree:  in.Tree,
		resolvers: map[string]registry.TaskResolveFunc{},
		schemas:   map[string]*preparedSchemaRoot{},
		imports:   map[string]jsReferences{},
	}
	in.resolved = map[string]*resolvedInput{}
	in.unitsCache = map[string]*unitsResult{}
	if in.Timings != nil {
		if in.Timings.Kinds == nil {
			in.Timings.Kinds = map[string]*KindTiming{}
		}
		if in.Timings.Units == nil {
			in.Timings.Units = map[string]*UnitTiming{}
		}
	}
	expanded, err := ExpandFile(&in, in.File, true)
	if err != nil {
		return nil, err
	}
	in.File = expanded.file
	if in.BaseFile != nil {
		baseExpanded, err := ExpandFile(&in, in.BaseFile, false)
		if err != nil {
			return nil, err
		}
		in.BaseFile = baseExpanded.file
	}
	order, err := Order(in.File)
	if err != nil {
		return nil, err
	}
	// Validate outputs on every task before computing keys, catching
	// hand-edited task files that bypass schema checking.
	for _, name := range order {
		task := in.File.Tasks[name]
		for _, out := range task.Outputs {
			switch out.KeyBy {
			case "", tasks.OutputKeyByKey:
			case tasks.OutputKeyByContent:
				if !task.Hermetic {
					return nil, fmt.Errorf("task %s: output %s sets keyBy %q on a task that is not hermetic; its bytes are that run's and stored under no key, so no digest is trusted", name, out.Name, out.KeyBy)
				}
			default:
				return nil, fmt.Errorf("task %s: output %s has keyBy %q; keyBy is key or content", name, out.Name, out.KeyBy)
			}
		}
	}
	plan := &tasks.Plan{
		Version:    tasks.PlanVersion,
		KeyVersion: KeyVersion(in.Format),
		Commit:     in.Commit,
		Base:       in.Base,
		Order:      order,
		Tasks:      make(map[string]tasks.PlanTask, len(order)),
		Sections:   in.File.Sections,
	}
	for _, name := range order {
		task := in.File.Tasks[name]
		work, err := in.File.WorkHash(name)
		if err != nil {
			return nil, err
		}
		planned := tasks.PlanTask{WorkHash: work, Uses: task.Uses, After: task.After, Sections: task.Sections}
		if meta, ok := expanded.members[name]; ok {
			if meta.Family != "" {
				planned.Family = meta.Family
				planned.Unit = meta.Unit
				planned.UnitDir = showDir(meta.Dir)
				planned.UnitFile = meta.File
				planned.Run = task.Run
				planned.Env = task.Env
				planned.Outputs = task.Outputs
				planned.TestReports = task.TestReports
			}
			if meta.SourceTask != "" {
				planned.SourceTask = meta.SourceTask
				planned.Run = task.Run
				planned.Env = task.Env
				planned.Outputs = task.Outputs
				planned.TestReports = task.TestReports
			}
			if meta.Platform != "" {
				planned.Platform = meta.Platform
				planned.Image = meta.Image
				planned.Toolchain = meta.Toolchain
			}
		}

		lines := []string{"version " + plan.KeyVersion, "work " + work}
		digests, err := resolveInputs(in, name, task, true)
		if err != nil {
			return nil, err
		}
		planned.Inputs = digests
		for _, input := range digests {
			lines = append(lines, "input "+input.Kind+" "+input.Digest)
		}
		if in.BaseFile != nil {
			if baseTask, ok := in.BaseFile.Tasks[name]; ok {
				baseWork, err := in.BaseFile.WorkHash(name)
				if err != nil {
					return nil, err
				}
				if baseWork != work {
					planned.BaseWorkHash = baseWork
					lines = append(lines, "base-work "+baseWork)
					// The base's definition is read against the commit's
					// tree, which may no longer hold what it names.
					baseDigests, err := resolveInputs(in, name, baseTask, false)
					if err != nil {
						return nil, fmt.Errorf("the base's definition: %w", err)
					}
					for _, input := range baseDigests {
						lines = append(lines, "base-input "+input.Kind+" "+input.Digest)
					}
				}
			}
		}
		if task.Hermetic {
			var awaits []tasks.Await
			for _, use := range task.Uses {
				upstreamPlan := plan.Tasks[use.Task]
				if upstreamPlan.Key == nil && upstreamPlan.PreKey == nil {
					return nil, fmt.Errorf("task %s is hermetic and uses output %s of task %s, which has no key; its own key would not decide what it read", name, use.Output, use.Task)
				}
				upstreamOut, ok := findOutput(in.File.Tasks[use.Task], use.Output)
				if !ok {
					return nil, fmt.Errorf("task %s uses output %s of task %s, which declares no such output", name, use.Output, use.Task)
				}
				switch {
				case upstreamOut.OutputKeyBy() == tasks.OutputKeyByContent:
					awaits = append(awaits, tasks.Await{Task: use.Task, Output: use.Output, By: tasks.AwaitByContent})
				case upstreamPlan.PreKey != nil:
					awaits = append(awaits, tasks.Await{Task: use.Task, Output: use.Output, By: tasks.AwaitByKey})
				default:
					lines = append(lines, "use "+use.Task+" "+use.Output+" "+*upstreamPlan.Key)
				}
			}
			if len(awaits) > 0 {
				sort.Slice(awaits, func(i, j int) bool {
					a, b := awaits[i], awaits[j]
					if a.Task != b.Task {
						return a.Task < b.Task
					}
					if a.Output != b.Output {
						return a.Output < b.Output
					}
					return a.By < b.By
				})
				sum := sha256.Sum256([]byte("superschematic-task-pre-key\n" + strings.Join(lines, "\n") + "\n"))
				preKey := hex.EncodeToString(sum[:])
				planned.PreKey = &preKey
				planned.Awaits = awaits
			} else {
				sum := sha256.Sum256([]byte("superschematic-task-key\n" + strings.Join(lines, "\n") + "\n"))
				key := hex.EncodeToString(sum[:])
				planned.Key = &key
			}
		}
		plan.Tasks[name] = planned
	}
	return plan, nil
}

// resolveInputs resolves a task's inputs against the commit's tree and
// returns each input's digest. With strict set, a path a manifest names
// and the commit does not hold must be covered by an output the task
// uses, and a path input must cover a tracked file; without it, as for a
// base's definition, an input that finds nothing digests nothing.
func resolveInputs(in PlanInput, name string, task tasks.Task, strict bool) ([]tasks.PlanInput, error) {
	out := make([]tasks.PlanInput, 0, len(task.Inputs))
	for i, input := range task.Inputs {
		res, err := resolveOneInput(in, name, i, input, true)
		if err != nil {
			return nil, err
		}
		if res.err != nil {
			if !strict {
				out = append(out, tasks.PlanInput{Kind: input.Kind, Digest: digest(nil)})
				continue
			}
			return nil, fmt.Errorf("task %s: inputs[%d] (%s): %w", name, i, input.Kind, res.err)
		}
		if strict {
			if in.observeInput != nil {
				in.observeInput(name, input, res)
			}
			if in.trace != nil {
				in.trace.record(name, res.reads)
			}
			for _, generated := range res.generated {
				if err := covered(in.File, name, task, generated, in.packageBundles); err != nil {
					return nil, err
				}
			}
		}
		out = append(out, tasks.PlanInput{Kind: input.Kind, Digest: res.digest, Files: res.files})
	}
	return out, nil
}

// resolveOneInput resolves a single task input against the commit's tree,
// memoized in in.resolved by (kind, spec). When countInput is true, it
// increments Timings.Kinds[kind].Inputs.
func resolveOneInput(in PlanInput, name string, index int, input tasks.Input, countInput bool) (*resolvedInput, error) {
	resolver, ok := in.Registry.TaskResolver(input.Kind)
	if !ok {
		return nil, fmt.Errorf("task %s: inputs[%d] is of kind %q, which no resolver of this binary resolves (registered: %s)", name, index, input.Kind, strings.Join(in.Registry.TaskResolvers(), ", "))
	}
	if err := in.Registry.CheckTaskInput(input.Kind, input.Spec); err != nil {
		return nil, fmt.Errorf("task %s: inputs[%d]: %w", name, index, err)
	}
	// A resolver is pure, so one kind and one spec resolve once for
	// the plan, however many tasks name them.
	key := input.Kind + "\x00" + string(input.Spec)
	res, seen := in.resolved[key]
	if !seen {
		start := time.Now()
		res = &resolvedInput{}
		resolve := resolver.Resolve
		if tree, ok := in.Tree.(*planTree); ok && resolver.ForPlan != nil {
			resolve = tree.resolvers[input.Kind]
			if resolve == nil {
				resolve = resolver.ForPlan()
				if resolve == nil {
					return nil, fmt.Errorf("task %s: resolver %q returned no function for the plan", name, input.Kind)
				}
				tree.resolvers[input.Kind] = resolve
			}
		}
		resolution, err := resolve(registry.TaskResolveRequest{Tree: in.Tree, Task: name, Spec: input.Spec})
		if err == nil {
			res.generated = resolution.Generated
			if in.trace != nil {
				res.reads = in.trace.reads(in.Tree, resolution)
			}
			var lines, values []string
			if lines, err = entryLines(in.Tree, resolution.Paths); err == nil {
				values, err = valueLines(resolution.Values)
			}
			if err == nil {
				if in.observeInput != nil {
					res.paths = resolution.Paths
					slices.Sort(values)
					res.valueHash = digest(values)
				}
				res.digest, res.files = digest(merge(lines, values)), len(lines)
			}
		}
		res.err = err
		in.resolved[key] = res
		if in.Timings != nil {
			timing := in.timing(input.Kind)
			timing.Resolved++
			timing.Files += res.files
			timing.Duration += time.Since(start)
		}
	}
	if countInput && in.Timings != nil {
		in.timing(input.Kind).Inputs++
	}
	return res, nil
}

// timing returns the timing of a kind.
func (in PlanInput) timing(kind string) *KindTiming {
	if in.Timings.Kinds == nil {
		in.Timings.Kinds = map[string]*KindTiming{}
	}
	if in.Timings.Kinds[kind] == nil {
		in.Timings.Kinds[kind] = &KindTiming{}
	}
	return in.Timings.Kinds[kind]
}

// InputDigest is the digest of an input that resolves to paths in a
// tree, and to values: the SHA-256 over one line per tracked file,
// `<mode> <path> <object id>`, and one per value, `value <sha256> <name>`,
// each once and sorted. A file's line starts with its mode, which is
// digits, so no value's line is a file's.
func InputDigest(tree registry.TaskTree, paths []string, values ...registry.TaskValue) (string, error) {
	lines, err := entryLines(tree, paths)
	if err != nil {
		return "", err
	}
	named, err := valueLines(values)
	if err != nil {
		return "", err
	}
	return digest(merge(lines, named)), nil
}

// valueLines returns one line per value, `value <sha256> <name>`. The
// digest comes first, so a name may hold a space.
func valueLines(values []registry.TaskValue) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(values))
	lines := make([]string, 0, len(values))
	for _, value := range values {
		switch {
		case value.Name == "" || strings.ContainsAny(value.Name, "\r\n"):
			return nil, fmt.Errorf("the resolver named a value %q; a value's name is one line and not empty", value.Name)
		case seen[value.Name]:
			return nil, fmt.Errorf("the resolver gave the value %q twice", value.Name)
		}
		seen[value.Name] = true
		sum := sha256.Sum256(value.Data)
		lines = append(lines, "value "+hex.EncodeToString(sum[:])+" "+value.Name)
	}
	return lines, nil
}

// merge returns the lines of both, sorted.
func merge(lines, more []string) []string {
	if len(more) == 0 {
		return lines
	}
	out := append(append(make([]string, 0, len(lines)+len(more)), lines...), more...)
	sort.Strings(out)
	return out
}

// entryLines returns one line per tracked file of paths, each once and
// sorted: `<mode> <path> <object id>`. The mode is in the line, so an
// executable bit, a symbolic link and a submodule's commit change the
// digest as a file's bytes do.
func entryLines(tree registry.TaskTree, paths []string) ([]string, error) {
	seen := make(map[string]bool, len(paths))
	lines := make([]string, 0, len(paths))
	for _, p := range paths {
		if seen[p] {
			continue
		}
		seen[p] = true
		entry, ok := tree.Entry(p)
		if !ok {
			return nil, fmt.Errorf("the resolver named %s, which is no tracked file of the commit; a resolver returns tracked files only", p)
		}
		lines = append(lines, entry.Mode+" "+entry.Path+" "+entry.ID)
	}
	sort.Strings(lines)
	return lines, nil
}

// digest is the hex SHA-256 of the lines, each ended by a newline.
func digest(lines []string) string {
	h := sha256.New()
	for _, line := range lines {
		_, _ = h.Write([]byte(line))
		_, _ = h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// covered checks that a path a manifest names and the commit does not
// hold comes from an output the task uses. It names the task whose output
// covers the path when the edge is all that is missing.
//
// A directory that several tasks write into, each its own part, is covered
// by their outputs together: the task must use every output that may write
// under it, and at least one must. An output the task does not use would
// change what the task reads without changing its key, so the plan names
// each such output.
func covered(file *tasks.File, name string, task tasks.Task, generated registry.TaskGeneratedPath, bundles map[tasks.Use]tasks.Use) error {
	covers := func(taskName, output string) bool {
		for _, out := range file.Tasks[taskName].Outputs {
			if out.Name != output || out.Kind != tasks.OutputPaths {
				continue
			}
			if generated.Access == registry.TaskCargoManifest {
				_, derived := bundles[tasks.Use{Task: taskName, Output: output}]
				if derived && slices.Equal(out.Paths, cargoManifestPaths(generated.Path)) {
					return true
				}
			}
			for _, pattern := range out.Paths {
				if Covers(pattern, generated.Path) {
					return true
				}
			}
		}
		return false
	}
	for _, use := range task.Uses {
		if covers(use.Task, use.Output) {
			return nil
		}
	}
	for _, other := range file.Names() {
		if other == name {
			continue
		}
		for _, out := range file.Tasks[other].Outputs {
			if covers(other, out.Name) {
				return fmt.Errorf("task %s: %s names %s, which no tracked file of the commit holds. Output %s of task %s covers it: add `uses: [{ task: %s, output: %q }]`, so the key covers what wrote it", name, generated.From, generated.Path, out.Name, other, other, out.Name)
			}
		}
	}
	if writers := writersUnder(file, name, generated.Path); len(writers) > 0 {
		used := make(map[tasks.Use]bool, len(task.Uses))
		for _, use := range task.Uses {
			used[tasks.Use{Task: use.Task, Output: use.Output}] = true
		}
		var missing []string
		for _, w := range writers {
			// A derived package is a subset of the same producer's bundle.
			// A directory consumer using the bundle already has these bytes.
			if !used[w] && !used[bundles[w]] {
				missing = append(missing, fmt.Sprintf("{ task: %s, output: %q }", w.Task, w.Output))
			}
		}
		if len(missing) == 0 {
			return nil
		}
		return fmt.Errorf("task %s: %s names %s, which no tracked file of the commit holds. Outputs of %d tasks write under it, and the task must use each: add `uses: [%s]`, so the key covers what wrote it", name, generated.From, generated.Path, len(writers), strings.Join(missing, ", "))
	}
	return fmt.Errorf("task %s: %s names %s, which no tracked file of the commit holds and no task's output covers. A file a build writes is read through uses: declare it as an output of the task that writes it", name, generated.From, generated.Path)
}

// writersUnder returns each paths output, of a task other than the reader,
// that may write under dir, sorted by task and output.
func writersUnder(file *tasks.File, reader, dir string) []tasks.Use {
	var out []tasks.Use
	for _, other := range file.Names() {
		if other == reader {
			continue
		}
		for _, o := range file.Tasks[other].Outputs {
			if o.Kind != tasks.OutputPaths {
				continue
			}
			for _, pattern := range o.Paths {
				if MayWriteUnder(pattern, dir) {
					out = append(out, tasks.Use{Task: other, Output: o.Name})
					break
				}
			}
		}
	}
	return out
}

// Order returns the file's tasks so that each comes after the tasks it
// uses and the tasks it follows, and by name where the edges leave a
// choice. It refuses an edge to no task and a cycle, which the Tasks
// kind's verification refuses in a schema and a file edited by hand may
// still hold.
func Order(file *tasks.File) ([]string, error) {
	names := file.Names()
	waiting := make(map[string]int, len(names))
	dependents := map[string][]string{}
	for _, name := range names {
		task := file.Tasks[name]
		seen := map[string]bool{}
		edges := append([]string{}, task.After...)
		for _, use := range task.Uses {
			edges = append(edges, use.Task)
			if _, ok := file.Tasks[use.Task]; ok && !hasOutput(file.Tasks[use.Task], use.Output) {
				return nil, fmt.Errorf("task %s uses output %s of task %s, which declares no such output", name, use.Output, use.Task)
			}
		}
		for _, other := range edges {
			if _, ok := file.Tasks[other]; !ok {
				return nil, fmt.Errorf("task %s names task %s, which the task file does not hold", name, other)
			}
			if other == name {
				return nil, fmt.Errorf("task %s names itself", name)
			}
			if seen[other] {
				continue
			}
			seen[other] = true
			waiting[name]++
			dependents[other] = append(dependents[other], name)
		}
	}
	// The ready tasks are a heap by name: the first of them is taken
	// each time, and a file of many tasks is not sorted once per task.
	ready := &nameHeap{}
	for _, name := range names {
		if waiting[name] == 0 {
			heap.Push(ready, name)
		}
	}
	order := make([]string, 0, len(names))
	for ready.Len() > 0 {
		name := heap.Pop(ready).(string)
		order = append(order, name)
		for _, dependent := range dependents[name] {
			if waiting[dependent]--; waiting[dependent] == 0 {
				heap.Push(ready, dependent)
			}
		}
	}
	if len(order) != len(names) {
		var stuck []string
		for _, name := range names {
			if waiting[name] > 0 {
				stuck = append(stuck, name)
			}
		}
		return nil, fmt.Errorf("the tasks %s form a cycle through uses and after, so none of them can start first", strings.Join(stuck, ", "))
	}
	return order, nil
}

// nameHeap is a heap of task names, the first by name on top.
type nameHeap []string

func (h nameHeap) Len() int           { return len(h) }
func (h nameHeap) Less(i, j int) bool { return h[i] < h[j] }
func (h nameHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *nameHeap) Push(x any)        { *h = append(*h, x.(string)) }
func (h *nameHeap) Pop() any {
	old := *h
	name := old[len(old)-1]
	*h = old[:len(old)-1]
	return name
}

func findOutput(task tasks.Task, name string) (tasks.Output, bool) {
	for _, out := range task.Outputs {
		if out.Name == name {
			return out, true
		}
	}
	return tasks.Output{}, false
}

func hasOutput(task tasks.Task, name string) bool {
	_, ok := findOutput(task, name)
	return ok
}
