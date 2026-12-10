package tasks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/tasks"
)

// ExpandedUnit is one discovered, filtered, and named unit of a task family.
type ExpandedUnit struct {
	Member    string // <family>-<unit>
	Family    string
	Unit      string // normalized unit name
	Dir       string // "" for repo root (displayed as "." in {unit.dir} / UnitDir)
	File      string // manifest or Dockerfile path, "" if none
	FileBased bool
	Spec      json.RawMessage
}

// unitsResult caches one (kind, canonicalSpec) Units call for a plan.
type unitsResult struct {
	units []registry.TaskUnit
	err   error
}

type memberMeta struct {
	Family string
	Unit   string
	Dir    string
	File   string
}

type expandedFile struct {
	file          *tasks.File
	members       map[string]memberMeta
	familyMembers map[string][]ExpandedUnit
}

var (
	unitNamePattern         = regexp.MustCompile(tasks.NamePattern)
	placeholderIdentPattern = regexp.MustCompile(`\{[a-zA-Z][a-zA-Z0-9_.-]*\}`)
)

// ExpandFamilyUnits discovers, filters, names, and validates the units of one
// task family against tree. Calls to the resolver's Units function are memoized
// in cache by (kind, canonicalSpec) and timed into timings.Units when provided.
func ExpandFamilyUnits(
	reg *registry.Registry,
	tree registry.TaskTree,
	familyName string,
	over tasks.FamilyOver,
	cache map[string]*unitsResult,
	timings *Timings,
) ([]ExpandedUnit, error) {
	if err := reg.CheckTaskUnits(over.Kind, over.Spec); err != nil {
		return nil, fmt.Errorf("family %s: over: %w", familyName, err)
	}
	switch over.Name {
	case "", tasks.FamilyNameDir, tasks.FamilyNameManifest:
	default:
		return nil, fmt.Errorf("family %s: over.name is %q; name is %q or %q", familyName, over.Name, tasks.FamilyNameDir, tasks.FamilyNameManifest)
	}
	for i, p := range over.Include {
		if p == "." {
			continue
		}
		if err := CheckPattern(p); err != nil {
			return nil, fmt.Errorf("family %s: over.include[%d]: %w", familyName, i, err)
		}
	}
	for i, p := range over.Exclude {
		if p == "." {
			continue
		}
		if err := CheckPattern(p); err != nil {
			return nil, fmt.Errorf("family %s: over.exclude[%d]: %w", familyName, i, err)
		}
	}
	for i, p := range over.Holds {
		if err := CheckPattern(p); err != nil {
			return nil, fmt.Errorf("family %s: over.holds[%d]: %w", familyName, i, err)
		}
	}

	canonOverSpec, err := canonicalSpec(over.Spec)
	if err != nil {
		return nil, fmt.Errorf("family %s: over.spec: %w", familyName, err)
	}
	cacheKey := over.Kind + "\x00" + string(canonOverSpec)
	var res *unitsResult
	if cache != nil {
		res = cache[cacheKey]
	}
	if res == nil {
		resolver, _ := reg.TaskResolver(over.Kind)
		start := time.Now()
		rawUnits, err := resolver.Units(registry.TaskUnitsRequest{
			Tree:   tree,
			Family: familyName,
			Spec:   canonOverSpec,
		})
		res = &unitsResult{units: rawUnits, err: err}
		if cache != nil {
			cache[cacheKey] = res
		}
		if timings != nil {
			t := timings.unitTiming(over.Kind)
			t.Resolved++
			t.Units += len(rawUnits)
			t.Duration += time.Since(start)
		}
	}
	if timings != nil {
		timings.unitTiming(over.Kind).Families++
	}
	if res.err != nil {
		return nil, fmt.Errorf("family %s: over (%s): %w", familyName, over.Kind, res.err)
	}

	expanded := make([]ExpandedUnit, 0, len(res.units))
	seen := make(map[string]string, len(res.units))
	for _, u := range res.units {
		target := u.Dir
		if u.FileBased {
			target = u.File
		}
		if len(over.Include) > 0 && !matchesAnyTarget(over.Include, target) {
			continue
		}
		if len(over.Exclude) > 0 && matchesAnyTarget(over.Exclude, target) {
			continue
		}
		if len(over.Holds) > 0 && !unitHolds(tree, u, over.Holds) {
			continue
		}
		unitName, err := deriveUnitName(familyName, over, u)
		if err != nil {
			return nil, err
		}
		if !unitNamePattern.MatchString(unitName) {
			return nil, fmt.Errorf("family %s: unit at %q derived invalid unit name %q; a unit's name must be lowercase words joined by hyphens", familyName, unitLocation(u), unitName)
		}
		member := familyName + "-" + unitName
		if !unitNamePattern.MatchString(member) {
			return nil, fmt.Errorf("family %s: unit %q forms invalid task name %q; a task's name must be lowercase words joined by hyphens", familyName, unitName, member)
		}
		loc := unitLocation(u)
		if prev, dup := seen[unitName]; dup {
			return nil, fmt.Errorf("family %s: duplicate unit name %q from %q and %q", familyName, unitName, prev, loc)
		}
		seen[unitName] = loc
		spec, err := canonicalSpec(u.Spec)
		if err != nil {
			return nil, fmt.Errorf("family %s: unit %s spec: %w", familyName, unitName, err)
		}
		expanded = append(expanded, ExpandedUnit{
			Member:    member,
			Family:    familyName,
			Unit:      unitName,
			Dir:       u.Dir,
			File:      u.File,
			FileBased: u.FileBased,
			Spec:      spec,
		})
	}
	if len(expanded) == 0 && !over.AllowEmpty {
		return nil, fmt.Errorf("family %s: over %q matched no units; set allowEmpty: true if an empty expansion is intentional", familyName, over.Kind)
	}
	sort.Slice(expanded, func(i, j int) bool { return expanded[i].Unit < expanded[j].Unit })
	return expanded, nil
}

// ExpandFamilies expands the named families (or all families in file when
// familyNames is empty) using a shared unit-discovery cache.
func ExpandFamilies(
	reg *registry.Registry,
	tree registry.TaskTree,
	file *tasks.File,
	familyNames []string,
) (map[string][]ExpandedUnit, error) {
	if len(familyNames) == 0 {
		familyNames = file.FamilyNames()
	}
	cache := map[string]*unitsResult{}
	out := make(map[string][]ExpandedUnit, len(familyNames))
	for _, famName := range familyNames {
		fam, ok := file.Families[famName]
		if !ok {
			return nil, fmt.Errorf("task file holds no task family %q", famName)
		}
		units, err := ExpandFamilyUnits(reg, tree, famName, fam.Over, cache, nil)
		if err != nil {
			return nil, err
		}
		out[famName] = units
	}
	return out, nil
}

// normalizeUnitName normalizes a raw unit name: strips a leading @scope/
// prefix, replaces / and _ with -, and trims leading and trailing -.
func normalizeUnitName(raw string) string {
	if strings.HasPrefix(raw, "@") {
		if _, rest, ok := strings.Cut(raw, "/"); ok {
			raw = rest
		}
	}
	raw = strings.NewReplacer("/", "-", "_", "-").Replace(raw)
	return strings.Trim(raw, "-")
}

func deriveUnitName(familyName string, over tasks.FamilyOver, u registry.TaskUnit) (string, error) {
	switch over.Name {
	case tasks.FamilyNameManifest:
		if u.Name == "" {
			return "", fmt.Errorf("family %s: unit at %q has no manifest name for over.name %q", familyName, unitLocation(u), over.Name)
		}
		return normalizeUnitName(u.Name), nil
	case tasks.FamilyNameDir:
		return dirUnitName(familyName, u)
	default:
		if u.Name != "" {
			return normalizeUnitName(u.Name), nil
		}
		if u.FileBased {
			return fileBasedUnitName(familyName, u)
		}
		return dirUnitName(familyName, u)
	}
}

func dirUnitName(familyName string, u registry.TaskUnit) (string, error) {
	if u.Dir == "" {
		return "", fmt.Errorf("family %s: root unit \".\" cannot use name %q; use name %q or exclude it", familyName, tasks.FamilyNameDir, tasks.FamilyNameManifest)
	}
	rel := u.Dir
	if u.Root != "" {
		if rel == u.Root {
			rel = path.Base(u.Dir)
		} else if trimmed, ok := strings.CutPrefix(rel, u.Root+"/"); ok {
			rel = trimmed
		}
	}
	return normalizeUnitName(rel), nil
}

func fileBasedUnitName(familyName string, u registry.TaskUnit) (string, error) {
	p := u.File
	if u.Root != "" {
		p = strings.TrimPrefix(p, u.Root+"/")
	}
	dir, base := path.Split(p)
	dir = strings.TrimSuffix(dir, "/")
	var raw string
	switch {
	case base == "Dockerfile" || base == "dockerfile":
		if dir != "" {
			raw = dir
		} else if u.Dir != "" {
			raw = path.Base(u.Dir)
		} else {
			return "", fmt.Errorf("family %s: root Dockerfile %q has no directory name; exclude it or place it in a subdirectory", familyName, u.File)
		}
	case strings.HasSuffix(base, ".Dockerfile"):
		raw = joinNamePart(dir, strings.TrimSuffix(base, ".Dockerfile"))
	case strings.HasSuffix(base, ".dockerfile"):
		raw = joinNamePart(dir, strings.TrimSuffix(base, ".dockerfile"))
	case strings.HasPrefix(base, "Dockerfile."):
		raw = joinNamePart(dir, strings.TrimPrefix(base, "Dockerfile."))
	case strings.HasPrefix(base, "dockerfile."):
		raw = joinNamePart(dir, strings.TrimPrefix(base, "dockerfile."))
	default:
		raw = p
	}
	return normalizeUnitName(raw), nil
}

func joinNamePart(dir, stem string) string {
	if dir == "" {
		return stem
	}
	return dir + "/" + stem
}

func showDir(dir string) string {
	if dir == "" {
		return "."
	}
	return dir
}

func unitLocation(u registry.TaskUnit) string {
	if u.FileBased && u.File != "" {
		return u.File
	}
	return showDir(u.Dir)
}

func matchesAnyTarget(patterns []string, target string) bool {
	for _, pat := range patterns {
		if matchesTarget(pat, target) {
			return true
		}
	}
	return false
}

func matchesTarget(pattern, target string) bool {
	if pattern == "." {
		return target == ""
	}
	if target == "" {
		for _, seg := range strings.Split(pattern, "/") {
			if seg != "**" {
				return false
			}
		}
		return true
	}
	return tasks.MatchExact(pattern, target)
}

// unitHolds reports whether any of the unit's own tracked files (under u.Dir,
// excluding any path under u.Nested) matches at least one pattern in holds
// relative to u.Dir.
func unitHolds(tree registry.TaskTree, u registry.TaskUnit, holds []string) bool {
	type nestedDir struct {
		dir    string
		prefix string
	}
	nested := make([]nestedDir, 0, len(u.Nested))
	for _, n := range u.Nested {
		if n != "" {
			nested = append(nested, nestedDir{dir: n, prefix: n + "/"})
		}
	}
	entries := under(tree.Entries(), u.Dir)
	for _, entry := range entries {
		inNested := false
		for _, n := range nested {
			if entry.Path == n.dir || strings.HasPrefix(entry.Path, n.prefix) {
				inNested = true
				break
			}
		}
		if inNested {
			continue
		}
		rel := entry.Path
		if u.Dir != "" {
			var ok bool
			rel, ok = strings.CutPrefix(entry.Path, u.Dir+"/")
			if !ok {
				continue
			}
		}
		for _, pat := range holds {
			if Covers(pat, rel) {
				return true
			}
		}
	}
	return false
}

// substitutePlaceholders expands {unit}, {unit.dir}, and {unit.file} in s,
// leaving ${VAR} shell parameter expansions and non-identifier braces intact,
// and refusing any unknown {ident} placeholder.
func substitutePlaceholders(s string, u ExpandedUnit) (string, error) {
	locs := placeholderIdentPattern.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s, nil
	}
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		start, end := loc[0], loc[1]
		if start > 0 && s[start-1] == '$' {
			continue
		}
		b.WriteString(s[last:start])
		tok := s[start:end]
		switch tok {
		case "{unit}":
			b.WriteString(u.Unit)
		case "{unit.dir}":
			b.WriteString(showDir(u.Dir))
		case "{unit.file}":
			if u.File == "" {
				return "", fmt.Errorf("placeholder %q requires a unit file, which unit %q does not have", tok, u.Unit)
			}
			b.WriteString(u.File)
		default:
			return "", fmt.Errorf("unknown placeholder %q; only {unit}, {unit.dir} and {unit.file} are supported", tok)
		}
		last = end
	}
	b.WriteString(s[last:])
	return b.String(), nil
}

// ExpandFile expands all task families in file into concrete tasks, resolves
// inputs needed for by:"covering" edges, and rewrites all family uses and after
// edges into concrete task edges. When strict is false (used for BaseFile),
// families whose unit discovery or expansion fails against the current tree are
// skipped gracefully rather than aborting the plan.
func ExpandFile(in *PlanInput, file *tasks.File, strict bool) (*expandedFile, error) {
	if in.resolved == nil {
		in.resolved = map[string]*resolvedInput{}
	}
	if in.unitsCache == nil {
		in.unitsCache = map[string]*unitsResult{}
	}
	if len(file.Families) == 0 {
		for _, name := range file.Names() {
			for _, use := range file.Tasks[name].Uses {
				if use.Family != "" {
					if !strict {
						continue
					}
					return nil, fmt.Errorf("task %s uses family %s, which the task file does not hold", name, use.Family)
				}
			}
		}
		return &expandedFile{file: file}, nil
	}

	familyNames := file.FamilyNames()
	for _, famName := range familyNames {
		if _, exists := file.Tasks[famName]; exists {
			return nil, fmt.Errorf("task file has both a task and a task family named %s", famName)
		}
	}

	timings := in.Timings
	if !strict {
		timings = nil
	}
	familyUnits := make(map[string][]ExpandedUnit, len(familyNames))
	familyUnitIndex := make(map[string]map[string]ExpandedUnit, len(familyNames))
	failedFamilies := map[string]bool{}
	for _, famName := range familyNames {
		fam := file.Families[famName]
		units, err := ExpandFamilyUnits(in.Registry, in.Tree, famName, fam.Over, in.unitsCache, timings)
		if err != nil {
			if !strict {
				failedFamilies[famName] = true
				continue
			}
			return nil, err
		}
		familyUnits[famName] = units
		idx := make(map[string]ExpandedUnit, len(units))
		for _, u := range units {
			idx[u.Unit] = u
		}
		familyUnitIndex[famName] = idx
	}

	outFile := &tasks.File{
		Version:   file.Version,
		Image:     file.Image,
		Toolchain: file.Toolchain,
		Platform:  file.Platform,
		Tasks:     make(map[string]tasks.Task, len(file.Tasks)),
		Sections:  file.Sections,
	}
	for name, t := range file.Tasks {
		outFile.Tasks[name] = t
	}

	members := map[string]memberMeta{}
	memberOwner := map[string]string{}

	for _, famName := range familyNames {
		if failedFamilies[famName] {
			continue
		}
		fam := file.Families[famName]
		units := familyUnits[famName]
		idx := familyUnitIndex[famName]

		if strict && len(fam.UnitSections) > 0 {
			overrideUnits := make([]string, 0, len(fam.UnitSections))
			for unitName := range fam.UnitSections {
				overrideUnits = append(overrideUnits, unitName)
			}
			sort.Strings(overrideUnits)
			for _, unitName := range overrideUnits {
				if _, ok := idx[unitName]; !ok {
					return nil, fmt.Errorf("family %s: unitSections names unit %q, which is not among the expanded units (%s)", famName, unitName, unitNamesSummary(units))
				}
			}
		}
		if strict && len(fam.UnitOverrides) > 0 {
			overrideUnits := make([]string, 0, len(fam.UnitOverrides))
			for unitName := range fam.UnitOverrides {
				overrideUnits = append(overrideUnits, unitName)
			}
			sort.Strings(overrideUnits)
			for _, unitName := range overrideUnits {
				if _, ok := idx[unitName]; !ok {
					return nil, fmt.Errorf("family %s: unitOverrides names unit %q, which is not among the expanded units (%s)", famName, unitName, unitNamesSummary(units))
				}
			}
		}

		for _, u := range units {
			if _, exists := file.Tasks[u.Member]; exists {
				if !strict {
					continue
				}
				return nil, fmt.Errorf("family %s: expanded task %s collides with task %s", famName, u.Member, u.Member)
			}
			if _, exists := file.Families[u.Member]; exists {
				if !strict {
					continue
				}
				return nil, fmt.Errorf("family %s: expanded task %s collides with task family %s", famName, u.Member, u.Member)
			}
			if otherFam, exists := memberOwner[u.Member]; exists {
				if !strict {
					continue
				}
				return nil, fmt.Errorf("family %s: expanded task %s collides with expanded task %s from family %s", famName, u.Member, u.Member, otherFam)
			}

			concrete, err := buildMemberTask(famName, fam, u)
			if err != nil {
				if !strict {
					continue
				}
				return nil, err
			}
			memberOwner[u.Member] = famName
			members[u.Member] = memberMeta{Family: famName, Unit: u.Unit, Dir: u.Dir, File: u.File}
			outFile.Tasks[u.Member] = concrete
		}
	}

	// Expand uses and after on every concrete task (regular tasks and family
	// members). For tasks using a family by "covering", resolve their inputs
	// first (memoized in in.resolved) so res.generated is available before
	// WorkHash and Order run.
	allNames := outFile.Names()
	for _, name := range allNames {
		task := outFile.Tasks[name]
		meta, isMember := members[name]

		var rawUses []tasks.Use
		if isMember {
			fam := file.Families[meta.Family]
			rawUses = fam.Uses
			if ov, ok := fam.UnitOverrides[meta.Unit]; ok && len(ov.Uses) > 0 {
				rawUses = append(append([]tasks.Use(nil), fam.Uses...), ov.Uses...)
			}
		} else {
			rawUses = task.Uses
		}

		var generated []registry.TaskGeneratedPath
		if hasCoveringUse(rawUses) {
			var err error
			generated, err = resolveTaskGenerated(in, name, task, strict)
			if err != nil {
				return nil, err
			}
		}

		expandedUses, err := expandTaskUses(file, outFile, name, isMember, meta, rawUses, familyUnits, familyUnitIndex, failedFamilies, generated, strict)
		if err != nil {
			return nil, err
		}
		task.Uses = expandedUses

		var expandedAfter []string
		if isMember {
			fam := file.Families[meta.Family]
			rawAfter := fam.After
			if ov, ok := fam.UnitOverrides[meta.Unit]; ok && len(ov.After) > 0 {
				rawAfter = append(append([]tasks.FamilyAfter(nil), fam.After...), ov.After...)
			}
			expandedAfter, err = expandFamilyMemberAfter(meta, name, rawAfter, familyUnits, familyUnitIndex, failedFamilies, strict)
		} else {
			expandedAfter = expandRegularTaskAfter(task.After, familyUnits, failedFamilies)
		}
		if err != nil {
			return nil, err
		}
		task.After = expandedAfter
		outFile.Tasks[name] = task
	}

	return &expandedFile{
		file:          outFile,
		members:       members,
		familyMembers: familyUnits,
	}, nil
}

func buildMemberTask(famName string, fam tasks.Family, u ExpandedUnit) (tasks.Task, error) {
	ov := fam.UnitOverrides[u.Unit]
	runTmpl := fam.Run
	if len(ov.Run) > 0 {
		runTmpl = ov.Run
	}
	run := make([]string, len(runTmpl))
	for i, arg := range runTmpl {
		s, err := substitutePlaceholders(arg, u)
		if err != nil {
			return tasks.Task{}, fmt.Errorf("family %s: member %s: run[%d]: %w", famName, u.Member, i, err)
		}
		run[i] = s
	}

	var env map[string]string
	if len(fam.Env) > 0 || len(ov.Env) > 0 {
		env = make(map[string]string, len(fam.Env)+len(ov.Env))
		mergedEnv := make(map[string]string, len(fam.Env)+len(ov.Env))
		for k, v := range fam.Env {
			mergedEnv[k] = v
		}
		for k, v := range ov.Env {
			mergedEnv[k] = v
		}
		keys := make([]string, 0, len(mergedEnv))
		for k := range mergedEnv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v, err := substitutePlaceholders(mergedEnv[k], u)
			if err != nil {
				return tasks.Task{}, fmt.Errorf("family %s: member %s: env[%q]: %w", famName, u.Member, k, err)
			}
			env[k] = v
		}
	}

	var outputs []tasks.Output
	if len(fam.Outputs) > 0 {
		outputs = make([]tasks.Output, len(fam.Outputs))
		for i, out := range fam.Outputs {
			rendered := tasks.Output{
				Name:  out.Name,
				Kind:  out.Kind,
				KeyBy: out.KeyBy,
			}
			if len(out.Paths) > 0 {
				paths := make([]string, len(out.Paths))
				for j, p := range out.Paths {
					subst, err := substitutePlaceholders(p, u)
					if err != nil {
						return tasks.Task{}, fmt.Errorf("family %s: member %s: output %s: path %q: %w", famName, u.Member, out.Name, p, err)
					}
					if strings.Contains(subst, `\`) {
						return tasks.Task{}, fmt.Errorf("family %s: member %s: output %s: path %q (from %q): holds a backslash; a path is slash-separated", famName, u.Member, out.Name, subst, p)
					}
					cleaned := path.Clean(subst)
					if err := CheckPattern(cleaned); err != nil {
						return tasks.Task{}, fmt.Errorf("family %s: member %s: output %s: path %q (from %q): %w", famName, u.Member, out.Name, cleaned, p, err)
					}
					paths[j] = cleaned
				}
				sort.Strings(paths)
				rendered.Paths = paths
			}
			outputs[i] = rendered
		}
		sort.Slice(outputs, func(i, j int) bool { return outputs[i].Name < outputs[j].Name })
	}

	inputs := make([]tasks.Input, 0, 1+len(fam.Inputs)+len(ov.Inputs))
	inputs = append(inputs, tasks.Input{Kind: fam.Over.Kind, Spec: u.Spec})
	for i, input := range fam.Inputs {
		spec, err := canonicalSpec(input.Spec)
		if err != nil {
			return tasks.Task{}, fmt.Errorf("family %s: inputs[%d]: %w", famName, i, err)
		}
		inputs = append(inputs, tasks.Input{Kind: input.Kind, Spec: spec})
	}
	for i, input := range ov.Inputs {
		spec, err := canonicalSpec(input.Spec)
		if err != nil {
			return tasks.Task{}, fmt.Errorf("family %s: unitOverrides[%q].inputs[%d]: %w", famName, u.Unit, i, err)
		}
		inputs = append(inputs, tasks.Input{Kind: input.Kind, Spec: spec})
	}
	sort.SliceStable(inputs, func(i, j int) bool {
		a, b := inputs[i], inputs[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return bytes.Compare(a.Spec, b.Spec) < 0
	})

	var services []tasks.Service
	if len(fam.Services) > 0 {
		services = append([]tasks.Service(nil), fam.Services...)
		sort.Slice(services, func(i, j int) bool { return services[i].Name < services[j].Name })
	}

	unitSec := fam.UnitSections[u.Unit]
	if len(ov.Sections) > 0 {
		if len(unitSec) > 0 {
			return tasks.Task{}, fmt.Errorf("family %s: unit %q sets sections in both unitSections and unitOverrides; use one", famName, u.Unit)
		}
		unitSec = ov.Sections
	}
	sections, err := mergeMemberSections(famName, u.Unit, fam.Sections, unitSec)
	if err != nil {
		return tasks.Task{}, err
	}

	return tasks.Task{
		Run:       run,
		Inputs:    inputs,
		Outputs:   outputs,
		Services:  services,
		Env:       env,
		Image:     fam.Image,
		Toolchain: fam.Toolchain,
		Platform:  fam.Platform,
		Hermetic:  fam.Hermetic,
		Sections:  sections,
	}, nil
}

func mergeMemberSections(famName, unitName string, base, override map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	if len(base) == 0 && len(override) == 0 {
		return nil, nil
	}
	names := make(map[string]bool, len(base)+len(override))
	for k := range base {
		names[k] = true
	}
	for k := range override {
		names[k] = true
	}
	sorted := make([]string, 0, len(names))
	for k := range names {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)

	out := make(map[string]json.RawMessage, len(sorted))
	for _, sec := range sorted {
		bRaw, hasBase := base[sec]
		oRaw, hasOver := override[sec]
		switch {
		case hasBase && !hasOver:
			canon, err := canonicalJSON(bRaw)
			if err != nil {
				return nil, fmt.Errorf("family %s: section %s: %w", famName, sec, err)
			}
			out[sec] = canon
		case !hasBase && hasOver:
			canon, err := canonicalJSON(oRaw)
			if err != nil {
				return nil, fmt.Errorf("family %s: unitSections[%q].%s: %w", famName, unitName, sec, err)
			}
			out[sec] = canon
		default:
			baseMap, err := decodeJSONObject(bRaw)
			if err != nil {
				return nil, fmt.Errorf("family %s: section %s: %w", famName, sec, err)
			}
			overMap, err := decodeJSONObject(oRaw)
			if err != nil {
				return nil, fmt.Errorf("family %s: unitSections[%q].%s: %w", famName, unitName, sec, err)
			}
			merged := make(map[string]any, len(baseMap)+len(overMap))
			for k, v := range baseMap {
				merged[k] = v
			}
			for k, v := range overMap {
				merged[k] = v
			}
			canon, err := tasks.Canonical(merged)
			if err != nil {
				return nil, fmt.Errorf("family %s: unitSections[%q].%s: %w", famName, unitName, sec, err)
			}
			out[sec] = canon
		}
	}
	return out, nil
}

func hasCoveringUse(uses []tasks.Use) bool {
	for _, u := range uses {
		if u.Family != "" && u.By == tasks.EdgeByCovering {
			return true
		}
	}
	return false
}

func resolveTaskGenerated(in *PlanInput, name string, task tasks.Task, strict bool) ([]registry.TaskGeneratedPath, error) {
	resolveIn := *in
	if !strict {
		resolveIn.Timings = nil
	}
	var generated []registry.TaskGeneratedPath
	for i, input := range task.Inputs {
		res, err := resolveOneInput(resolveIn, name, i, input, false)
		if err != nil {
			if !strict {
				continue
			}
			return nil, err
		}
		if res.err != nil {
			if !strict {
				continue
			}
			return nil, fmt.Errorf("task %s: inputs[%d] (%s): %w", name, i, input.Kind, res.err)
		}
		generated = append(generated, res.generated...)
	}
	return generated, nil
}

func expandTaskUses(
	origFile *tasks.File,
	outFile *tasks.File,
	taskName string,
	isMember bool,
	meta memberMeta,
	rawUses []tasks.Use,
	familyUnits map[string][]ExpandedUnit,
	familyUnitIndex map[string]map[string]ExpandedUnit,
	failedFamilies map[string]bool,
	generated []registry.TaskGeneratedPath,
	strict bool,
) ([]tasks.Use, error) {
	if len(rawUses) == 0 {
		return nil, nil
	}
	var out []tasks.Use
	for _, use := range rawUses {
		if use.Task != "" {
			out = append(out, tasks.Use{Task: use.Task, Output: use.Output})
			continue
		}
		if use.Family == "" {
			return nil, fmt.Errorf("task %s: uses entry names neither task nor family", taskName)
		}
		targetFam, famDeclared := origFile.Families[use.Family]
		if !famDeclared {
			return nil, fmt.Errorf("task %s uses family %s, which the task file does not hold", taskName, use.Family)
		}
		if failedFamilies[use.Family] {
			continue
		}
		targetOut, hasOut := findFamilyOutput(targetFam, use.Output)
		if !hasOut {
			return nil, fmt.Errorf("task %s uses output %s of family %s, which declares no such output", taskName, use.Output, use.Family)
		}
		targetUnits := familyUnits[use.Family]

		switch use.By {
		case "":
			for _, tu := range targetUnits {
				out = append(out, tasks.Use{Task: tu.Member, Output: use.Output})
			}
		case tasks.EdgeByUnit:
			if !isMember {
				return nil, fmt.Errorf("task %s uses family %s with by %q; a task may only use a family with no by or by %q", taskName, use.Family, use.By, tasks.EdgeByCovering)
			}
			if tu, ok := familyUnitIndex[use.Family][meta.Unit]; ok {
				out = append(out, tasks.Use{Task: tu.Member, Output: use.Output})
			} else if !use.Optional && strict {
				return nil, fmt.Errorf("family %s: member %s uses output %s of family %s by unit, which has no unit %q (set optional: true if not every unit is present)", meta.Family, taskName, use.Output, use.Family, meta.Unit)
			}
		case tasks.EdgeByCovering:
			if targetOut.Kind != tasks.OutputPaths {
				return nil, fmt.Errorf("task %s uses output %s of family %s with by %q, which requires an output of kind paths (output %s is %s)", taskName, use.Output, use.Family, tasks.EdgeByCovering, use.Output, targetOut.Kind)
			}
			covering, err := expandCoveringUses(outFile, taskName, use.Family, use.Output, targetUnits, generated)
			if err != nil {
				if !strict {
					continue
				}
				return nil, err
			}
			out = append(out, covering...)
		default:
			return nil, fmt.Errorf("task %s uses family %s with unknown by %q", taskName, use.Family, use.By)
		}
	}
	return dedupeAndSortUses(out), nil
}

func expandCoveringUses(
	outFile *tasks.File,
	consumer string,
	targetFamily string,
	outputName string,
	targetUnits []ExpandedUnit,
	generated []registry.TaskGeneratedPath,
) ([]tasks.Use, error) {
	var out []tasks.Use
	for _, gen := range generated {
		var matched []string
		for _, tu := range targetUnits {
			t, ok := outFile.Tasks[tu.Member]
			if !ok {
				continue
			}
			if taskOutputCovers(t, outputName, gen.Path) {
				matched = append(matched, tu.Member)
			}
		}
		switch len(matched) {
		case 0:
		case 1:
			out = append(out, tasks.Use{Task: matched[0], Output: outputName})
		default:
			sort.Strings(matched)
			return nil, fmt.Errorf("task %s: %s names %s, which is covered by output %s of multiple members of family %s (%s)", consumer, gen.From, gen.Path, outputName, targetFamily, strings.Join(matched, ", "))
		}
	}
	return out, nil
}

func taskOutputCovers(task tasks.Task, outputName, targetPath string) bool {
	for _, out := range task.Outputs {
		if out.Name != outputName || out.Kind != tasks.OutputPaths {
			continue
		}
		for _, pat := range out.Paths {
			if Covers(pat, targetPath) {
				return true
			}
		}
	}
	return false
}

func expandRegularTaskAfter(after []string, familyUnits map[string][]ExpandedUnit, failedFamilies map[string]bool) []string {
	if len(after) == 0 {
		return nil
	}
	var out []string
	for _, ref := range after {
		if failedFamilies[ref] {
			continue
		}
		if units, ok := familyUnits[ref]; ok {
			for _, u := range units {
				out = append(out, u.Member)
			}
			continue
		}
		out = append(out, ref)
	}
	return dedupeAndSortStrings(out)
}

func expandFamilyMemberAfter(
	meta memberMeta,
	memberName string,
	after []tasks.FamilyAfter,
	familyUnits map[string][]ExpandedUnit,
	familyUnitIndex map[string]map[string]ExpandedUnit,
	failedFamilies map[string]bool,
	strict bool,
) ([]string, error) {
	if len(after) == 0 {
		return nil, nil
	}
	var out []string
	for _, edge := range after {
		if edge.Task != "" {
			out = append(out, edge.Task)
			continue
		}
		if edge.Family == "" {
			return nil, fmt.Errorf("family %s: after entry names neither task nor family", meta.Family)
		}
		if failedFamilies[edge.Family] {
			continue
		}
		targetUnits, ok := familyUnits[edge.Family]
		if !ok {
			return nil, fmt.Errorf("family %s: comes after family %s, which the task file does not hold", meta.Family, edge.Family)
		}
		switch edge.By {
		case "":
			for _, tu := range targetUnits {
				out = append(out, tu.Member)
			}
		case tasks.EdgeByUnit:
			if tu, found := familyUnitIndex[edge.Family][meta.Unit]; found {
				out = append(out, tu.Member)
			} else if !edge.Optional && strict {
				return nil, fmt.Errorf("family %s: member %s comes after family %s by unit, which has no unit %q (set optional: true if not every unit is present)", meta.Family, memberName, edge.Family, meta.Unit)
			}
		default:
			return nil, fmt.Errorf("family %s: after family %s has unsupported by %q", meta.Family, edge.Family, edge.By)
		}
	}
	return dedupeAndSortStrings(out), nil
}

func dedupeAndSortUses(uses []tasks.Use) []tasks.Use {
	if len(uses) == 0 {
		return nil
	}
	sort.Slice(uses, func(i, j int) bool {
		if uses[i].Task != uses[j].Task {
			return uses[i].Task < uses[j].Task
		}
		return uses[i].Output < uses[j].Output
	})
	out := uses[:0]
	for i, u := range uses {
		if i == 0 || u.Task != uses[i-1].Task || u.Output != uses[i-1].Output {
			out = append(out, u)
		}
	}
	return out
}

func dedupeAndSortStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	sort.Strings(items)
	out := items[:0]
	for i, s := range items {
		if i == 0 || s != items[i-1] {
			out = append(out, s)
		}
	}
	return out
}

func findFamilyOutput(fam tasks.Family, name string) (tasks.Output, bool) {
	for _, out := range fam.Outputs {
		if out.Name == name {
			return out, true
		}
	}
	return tasks.Output{}, false
}

func unitNamesSummary(units []ExpandedUnit) string {
	if len(units) == 0 {
		return "none"
	}
	names := make([]string, len(units))
	for i, u := range units {
		names[i] = u.Unit
	}
	return strings.Join(names, ", ")
}

func canonicalSpec(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	return canonicalJSON(trimmed)
}

func canonicalJSON(raw json.RawMessage) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, err
	}
	return tasks.Canonical(val)
}

func decodeJSONObject(raw json.RawMessage) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, fmt.Errorf("expected a JSON object")
	}
	return obj, nil
}
