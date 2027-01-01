package tasks

import (
	"cmp"
	"fmt"
	"go/parser"
	"go/token"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/tasks/impact"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/schemadeps"
	"github.com/parable-work/superschematic/tasks"
)

// Consumers describes evidence for one revision. A missing edge never
// permits skipping work. Each revision has its own package and input graph.
type Consumers struct {
	Commit   string                   `json:"commit"`
	Packages map[string]PackageReason `json:"packages"`
	Sources  []string                 `json:"sources"`
	Calls    map[string][]string      `json:"calls"`
	Declared []string                 `json:"declared"`
	Tasks    map[string]TaskReason    `json:"tasks"`
	Unknowns []string                 `json:"unknowns"`
}

// PackageReason follows one shortest path back to a changed file. Only
// when none exists does it fall back to service-wide operation impact.
type PackageReason struct {
	File    string `json:"file,omitempty"`
	Service string `json:"service,omitempty"`
	Via     string `json:"via,omitempty"`
}

// TaskReason identifies direct reads or the upstream outputs a task uses.
type TaskReason struct {
	Reads []ConsumerRead `json:"reads,omitempty"`
	Via   []tasks.Use    `json:"via,omitempty"`
}

// ConsumerRead is one reference from the tracked inputs of a task.
type ConsumerRead struct {
	Package string `json:"package,omitempty"`
	File    string `json:"file,omitempty"`
	From    string `json:"from"`
	Kind    string `json:"kind"`
}

type consumerTrace struct {
	report   *Consumers
	graph    *packageGraph
	byName   map[string]string
	sources  map[string]bool
	unknowns map[string]bool
	scanned  map[string][]ConsumerRead
	changed  map[string]bool
	names    map[string][]string
}

// TraceConsumers runs the normal planner with optional evidence collection.
// Changed files are repository paths under the schema root's dist directory.
// A changed operation adds the API service even when no bytes changed.
func TraceConsumers(in PlanInput, root string, changed []string, diff *impact.Report) (*Consumers, error) {
	if root == "." {
		root = ""
	} else if tasks.CheckPath(root) != nil || tasks.HasWildcard(root) {
		return nil, fmt.Errorf("invalid schema root %q", root)
	}
	file := path.Join(root, naming.FileName)
	data, err := in.Tree.Read(file)
	if err != nil {
		return nil, err
	}
	names, _, err := readNaming(data, file, nil)
	if err != nil {
		return nil, err
	}
	if names.Deps.Copy == "" {
		return nil, fmt.Errorf("%s needs a tracked [deps] copy from build-all", file)
	}
	g, err := readPackageGraph(in.Tree, root, path.Join(path.Dir(root), names.Deps.Copy))
	if err != nil {
		return nil, err
	}
	t := &consumerTrace{
		report: &Consumers{
			Commit:   in.Commit,
			Packages: map[string]PackageReason{},
			Tasks:    map[string]TaskReason{},
			Calls:    map[string][]string{},
			Declared: []string{},
		},
		graph:    g,
		byName:   map[string]string{},
		sources:  map[string]bool{},
		unknowns: map[string]bool{},
		scanned:  map[string][]ConsumerRead{},
		names:    map[string][]string{},
		changed:  map[string]bool{},
	}
	service := ""
	if diff != nil && len(diff.Operations) > 0 {
		service = diff.Service
		for _, op := range diff.Operations {
			t.names[op.Name] = append(t.names[op.Name], op.Set+"."+op.Name)
		}
	}
	if err := t.packages(root, changed, service); err != nil {
		return nil, err
	}
	in.trace = t
	plan, err := Plan(in)
	if err != nil {
		return nil, err
	}
	// Order is topological. A scheduling constraint (after) consumes
	// nothing, while uses passes bytes even to a task without a resolver.
	matches := map[tasks.Use]bool{}
	for _, name := range plan.Order {
		if usesChangedOutput(in.File, plan, name, changed, matches) {
			t.report.Declared = append(t.report.Declared, name)
		}
		if _, direct := t.report.Tasks[name]; direct {
			continue
		}
		var via []tasks.Use
		for _, u := range plan.Tasks[name].Uses {
			if _, reached := t.report.Tasks[u.Task]; reached {
				via = append(via, u)
			}
		}
		if len(via) > 0 {
			t.report.Tasks[name] = TaskReason{Via: via}
		}
	}
	slices.Sort(t.report.Declared)
	for key, sites := range t.report.Calls {
		slices.Sort(sites)
		t.report.Calls[key] = slices.Compact(sites)
	}
	t.report.Sources = append([]string{}, slices.Sorted(maps.Keys(t.sources))...)
	t.report.Unknowns = append([]string{}, slices.Sorted(maps.Keys(t.unknowns))...)
	return t.report, nil
}

// The existing plan restores some entire outputs even when a resolver
// only needs one package. Report these declared reads separately.
func usesChangedOutput(file *tasks.File, plan *tasks.Plan, name string, changed []string, matches map[tasks.Use]bool) bool {
	for _, u := range plan.Tasks[name].Uses {
		if _, ok := matches[u]; !ok {
			writer := file.Tasks[u.Task]
			if outputs := plan.Tasks[u.Task].Outputs; outputs != nil {
				writer.Outputs = outputs
			}
			matches[u] = slices.ContainsFunc(changed, func(p string) bool { return taskOutputCovers(writer, u.Output, p) })
		}
		if matches[u] {
			return true
		}
	}
	return false
}

func (t *consumerTrace) packages(root string, changed []string, service string) error {
	reasons := t.report.Packages
	for _, file := range slices.Sorted(slices.Values(changed)) {
		if tasks.CheckPath(file) != nil || tasks.HasWildcard(file) || !strings.HasPrefix(file, path.Join(root, "dist")+"/") {
			return fmt.Errorf("expected a literal file under %s, got %q", path.Join(root, "dist"), file)
		}
		t.changed[file] = true
		_, p, ok := t.graph.containing(file)
		if !ok {
			t.unknowns["no generated package owns "+file] = true
			continue
		}
		if _, ok := reasons[p.Key()]; !ok {
			reasons[p.Key()] = PackageReason{File: file}
		}
	}
	reverse := map[string][]string{}
	known := map[string]bool{}
	var candidates []string
	for _, p := range t.graph.graph.Packages {
		known[p.Key()] = true
		if p.Kind == schemadeps.ProviderKind {
			continue
		}
		if service != "" && p.Service == service {
			candidates = append(candidates, p.Key())
		}
		for _, d := range p.Deps {
			key := p.Language + "/" + d
			reverse[key] = append(reverse[key], p.Key())
		}
	}
	for _, key := range slices.Sorted(maps.Keys(reverse)) {
		if !known[key] {
			return fmt.Errorf("unknown generated dependency %q", key)
		}
	}
	traceDependents(reasons, reverse, slices.Sorted(maps.Keys(reasons)))
	if service != "" && len(candidates) == 0 {
		t.unknowns["no generated packages for service "+service] = true
	}
	slices.Sort(candidates)
	for _, key := range candidates {
		if _, ok := reasons[key]; !ok {
			reasons[key] = PackageReason{Service: service}
		}
	}
	traceDependents(reasons, reverse, candidates)
	for _, p := range t.graph.graph.Packages {
		if _, ok := reasons[p.Key()]; !ok {
			continue
		}
		if p.Language != "typescript" && p.Language != "go" {
			t.unknowns["no source import scan for "+p.Language] = true
			continue
		}
		if p.Name == "" {
			t.unknowns["missing import name for "+p.Key()] = true
			continue
		}
		key := p.Language + "/" + p.Name
		if t.byName[key] != "" {
			return fmt.Errorf("ambiguous generated import %q", key)
		}
		t.byName[key] = p.Key()
	}
	return nil
}

func traceDependents(reasons map[string]PackageReason, reverse map[string][]string, queue []string) {
	for len(queue) > 0 {
		key := queue[0]
		queue = queue[1:]
		slices.Sort(reverse[key])
		for _, consumer := range reverse[key] {
			if _, seen := reasons[consumer]; !seen {
				reasons[consumer] = PackageReason{Via: key}
				queue = append(queue, consumer)
			}
		}
	}
}

// Read the files a resolver actually selected, including dependencies
// outside the unit directory. Keep manifest evidence for languages without
// source import support and direct file reads without a source import.
func (t *consumerTrace) reads(tree registry.TaskTree, res registry.TaskResolution) []ConsumerRead {
	var reads []ConsumerRead
	for _, ref := range res.Generated {
		dir, p, ok := t.graph.containing(ref.Path)
		if !ok {
			if t.changed[ref.Path] {
				reads = append(reads, ConsumerRead{File: ref.Path, From: ref.From, Kind: "resolver"})
			}
			continue
		}
		if _, ok := t.report.Packages[p.Key()]; !ok {
			continue
		}
		// A sibling Cargo manifest does not compile that crate. Its
		// target entry point and manifest are the only observed reads.
		if ref.Access == registry.TaskCargoManifest && dir == ref.Path {
			_, paths := packagePaths("", p, dir, true)
			if !slices.ContainsFunc(paths, func(file string) bool { return file == dir || t.changed[file] }) {
				continue
			}
		}
		if ref.Access == registry.TaskLiteralFile && !t.changed[ref.Path] {
			continue
		}
		kind := string(ref.Access)
		if kind == "" {
			kind = "resolver"
		}
		reads = append(reads, ConsumerRead{Package: p.Key(), From: ref.From, Kind: kind})
	}
	if len(t.byName) == 0 && len(t.names) == 0 {
		return reads
	}
	for _, file := range res.Paths {
		if !isJSSourceFile(file) && path.Ext(file) != ".go" {
			continue
		}
		refs, ok := t.scanned[file]
		if !ok {
			refs = t.imports(tree, file)
			t.scanned[file] = refs
		}
		reads = append(reads, refs...)
	}
	return reads
}

func (t *consumerTrace) imports(tree registry.TaskTree, file string) []ConsumerRead {
	data, err := tree.Read(file)
	if err != nil {
		t.unknowns["cannot read source "+file] = true
		return nil
	}
	lang := "typescript"
	var specs []string
	if path.Ext(file) == ".go" {
		lang = "go"
		parsed, err := parser.ParseFile(token.NewFileSet(), file, data, parser.ImportsOnly)
		if err != nil {
			t.unknowns["cannot parse imports in "+file] = true
			return nil
		}
		for _, imp := range parsed.Imports {
			if value, err := strconv.Unquote(imp.Path.Value); err == nil {
				specs = append(specs, value)
			}
		}
	} else if len(t.names) > 0 {
		tokens, refs := tokenizeJS(data)
		specs, _ = extractJSRefTokens(tokens, refs)
		t.calls(file, tokens)
	} else {
		specs, _ = schemaJSRefs(tree, file, data)
	}
	var refs []ConsumerRead
	for _, spec := range specs {
		for name := spec; name != ""; {
			if pkg := t.byName[lang+"/"+name]; pkg != "" {
				t.sources[file] = true
				refs = append(refs, ConsumerRead{Package: pkg, From: file, Kind: "import"})
				break
			}
			slash := strings.LastIndexByte(name, '/')
			if slash < 0 {
				break
			}
			name = name[:slash]
		}
	}
	return refs
}

// A literal method name locates candidate call sites even when a context
// supplies the client. It cannot establish the receiver type or test coverage.
func (t *consumerTrace) calls(file string, tokens []jsToken) {
	for i := 1; i+1 < len(tokens); i++ {
		tok := tokens[i]
		if tok.kind != jsTokIdent || tokens[i-1] != (jsToken{jsTokPunct, "."}) || tokens[i+1] != (jsToken{jsTokPunct, "("}) {
			continue
		}
		for _, key := range t.names[tok.val] {
			t.report.Calls[key] = append(t.report.Calls[key], file)
		}
	}
}

// A task that reads hundreds of files in one package needs one witness
// per type of read. The source list retains every matched import.
func (t *consumerTrace) record(name string, reads []ConsumerRead) {
	if len(reads) == 0 {
		return
	}
	all := append(t.report.Tasks[name].Reads, reads...)
	slices.SortFunc(all, func(a, b ConsumerRead) int {
		return cmp.Or(cmp.Compare(a.Package, b.Package), cmp.Compare(a.File, b.File), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.From, b.From))
	})
	t.report.Tasks[name] = TaskReason{Reads: slices.CompactFunc(all, func(a, b ConsumerRead) bool { return a.Package == b.Package && a.File == b.File && a.Kind == b.Kind })}
}
