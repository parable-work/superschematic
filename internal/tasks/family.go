package tasks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/parable-work/superschematic/ir"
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
	Family     string
	Unit       string
	Dir        string
	File       string
	SourceTask string
	Platform   string
	Image      string
	Toolchain  string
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

// substitutePlaceholders expands unit ({unit}, {unit.dir}, {unit.file}) and/or
// platform ({platform}, {platform.os}, {platform.arch}) placeholders in s,
// leaving ${VAR} shell parameter expansions and non-identifier braces intact,
// and refusing any unknown {ident} placeholder.
func substitutePlaceholders(s string, u ExpandedUnit, platform string, allowUnit, allowPlatform bool) (string, error) {
	locs := placeholderIdentPattern.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s, nil
	}
	osName, arch := tasks.SplitPlatform(platform)
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		start, end := loc[0], loc[1]
		if start > 0 && s[start-1] == '$' {
			continue
		}
		b.WriteString(s[last:start])
		tok := s[start:end]
		switch {
		case allowUnit && tok == "{unit}":
			b.WriteString(u.Unit)
		case allowUnit && tok == "{unit.dir}":
			b.WriteString(showDir(u.Dir))
		case allowUnit && tok == "{unit.file}":
			if u.File == "" {
				return "", fmt.Errorf("placeholder %q requires a unit file, which unit %q does not have", tok, u.Unit)
			}
			b.WriteString(u.File)
		case allowPlatform && tok == "{platform}":
			b.WriteString(platform)
		case allowPlatform && tok == "{platform.os}":
			b.WriteString(osName)
		case allowPlatform && tok == "{platform.arch}":
			b.WriteString(arch)
		default:
			return "", fmt.Errorf("unknown placeholder %q", tok)
		}
		last = end
	}
	b.WriteString(s[last:])
	return b.String(), nil
}

func needsExpansion(file *tasks.File) bool {
	if len(file.Families) > 0 || len(file.Platforms) > 0 {
		return true
	}
	for _, t := range file.Tasks {
		if len(t.Platforms) > 0 || hasCoveringUse(t.Uses) {
			return true
		}
	}
	return false
}

// ExpandFile expands all task families and multi-platform tasks in file into
// concrete tasks, applies per-platform profile defaults, resolves inputs
// needed for by:"covering" edges, and rewrites all family and multi-platform
// uses and after edges into concrete task edges. When strict is false (used
// for BaseFile), families whose unit discovery or expansion fails against the
// current tree are skipped gracefully rather than aborting the plan.
func ExpandFile(in *PlanInput, file *tasks.File, strict bool) (*expandedFile, error) {
	if in.resolved == nil {
		in.resolved = map[string]*resolvedInput{}
	}
	if in.unitsCache == nil {
		in.unitsCache = map[string]*unitsResult{}
	}
	if !needsExpansion(file) {
		for _, name := range file.Names() {
			for _, use := range file.Tasks[name].Uses {
				if use.Family != "" {
					if !strict {
						continue
					}
					return nil, fmt.Errorf("task %s uses family %s, which the task file does not hold", name, use.Family)
				}
				if use.Platform != "" && strict {
					return nil, fmt.Errorf("task %s uses task %s with platform %q, which does not declare platforms", name, use.Task, use.Platform)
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
		Platforms: file.Platforms,
		Tasks:     make(map[string]tasks.Task, len(file.Tasks)),
		Sections:  file.Sections,
	}

	members := map[string]memberMeta{}
	memberOwner := map[string]string{}
	taskPlatformMembers := map[string]map[string]string{}
	taskPlatformOrder := map[string][]string{}
	familyConcreteByPlat := map[string]map[string][]string{}
	familyUnitByPlat := map[string]map[string]map[string]string{}
	familyAllConcrete := map[string][]string{}

	registerExpanded := func(concreteName, owner string) error {
		if _, exists := file.Tasks[concreteName]; exists {
			return fmt.Errorf("%s: expanded task %s collides with task %s", owner, concreteName, concreteName)
		}
		if _, exists := file.Families[concreteName]; exists {
			return fmt.Errorf("%s: expanded task %s collides with task family %s", owner, concreteName, concreteName)
		}
		if prevOwner, exists := memberOwner[concreteName]; exists {
			return fmt.Errorf("%s: expanded task %s collides with expanded task %s from %s", owner, concreteName, concreteName, prevOwner)
		}
		memberOwner[concreteName] = owner
		return nil
	}

	// Expand plain tasks (single-platform or multi-platform).
	for _, name := range file.Names() {
		t := file.Tasks[name]
		if len(t.Platforms) == 0 {
			effPlat := file.PlatformOf(name)
			if prof, ok := file.Platforms[effPlat]; ok && len(prof.Sections) > 0 {
				merged, err := mergeMemberSections("task "+name, effPlat, prof.Sections, t.Sections)
				if err != nil {
					return nil, err
				}
				t.Sections = merged
			}
			outFile.Tasks[name] = t
			continue
		}
		plats := append([]string(nil), t.Platforms...)
		sort.Strings(plats)
		platMap := make(map[string]string, len(plats))
		var concreteList []string
		for _, p := range plats {
			concreteName := name + "-" + tasks.PlatformSlug(p)
			if err := registerExpanded(concreteName, "task "+name); err != nil {
				if !strict {
					continue
				}
				return nil, err
			}
			concrete, effImg, effTc, err := buildPlatformTask(file, name, t, p)
			if err != nil {
				if !strict {
					continue
				}
				return nil, err
			}
			platMap[p] = concreteName
			concreteList = append(concreteList, concreteName)
			members[concreteName] = memberMeta{
				SourceTask: name,
				Platform:   p,
				Image:      effImg,
				Toolchain:  effTc,
			}
			outFile.Tasks[concreteName] = concrete
		}
		taskPlatformMembers[name] = platMap
		taskPlatformOrder[name] = concreteList
	}

	for _, famName := range familyNames {
		if failedFamilies[famName] {
			continue
		}
		fam := file.Families[famName]
		units := familyUnits[famName]
		idx := familyUnitIndex[famName]

		if strict && len(fam.UnitSections) > 0 {
			overrideUnits := slices.Sorted(maps.Keys(fam.UnitSections))
			for _, unitName := range overrideUnits {
				if _, ok := idx[unitName]; !ok {
					return nil, fmt.Errorf("family %s: unitSections names unit %q, which is not among the expanded units (%s)", famName, unitName, unitNamesSummary(units))
				}
			}
		}
		if strict && len(fam.UnitOverrides) > 0 {
			overrideUnits := slices.Sorted(maps.Keys(fam.UnitOverrides))
			for _, unitName := range overrideUnits {
				if _, ok := idx[unitName]; !ok {
					return nil, fmt.Errorf("family %s: unitOverrides names unit %q, which is not among the expanded units (%s)", famName, unitName, unitNamesSummary(units))
				}
			}
		}

		var plats []string
		if len(fam.Platforms) > 0 {
			plats = append([]string(nil), fam.Platforms...)
			sort.Strings(plats)
		} else {
			plats = []string{""}
		}

		familyConcreteByPlat[famName] = map[string][]string{}
		familyUnitByPlat[famName] = map[string]map[string]string{}

		for _, u := range units {
			familyUnitByPlat[famName][u.Unit] = map[string]string{}
			for _, p := range plats {
				concreteName := u.Member
				if p != "" {
					concreteName = u.Member + "-" + tasks.PlatformSlug(p)
				}
				if err := registerExpanded(concreteName, "family "+famName); err != nil {
					if !strict {
						continue
					}
					return nil, err
				}
				concrete, effImg, effTc, err := buildMemberTask(file, famName, fam, u, p)
				if err != nil {
					if !strict {
						continue
					}
					return nil, err
				}
				meta := memberMeta{Family: famName, Unit: u.Unit, Dir: u.Dir, File: u.File}
				if p != "" {
					meta.Platform = p
					meta.Image = effImg
					meta.Toolchain = effTc
				}
				members[concreteName] = meta
				outFile.Tasks[concreteName] = concrete
				familyConcreteByPlat[famName][p] = append(familyConcreteByPlat[famName][p], concreteName)
				familyUnitByPlat[famName][u.Unit][p] = concreteName
				familyAllConcrete[famName] = append(familyAllConcrete[famName], concreteName)
			}
		}
	}

	// Expand uses and after on every concrete task (regular tasks, multi-platform
	// tasks, and family members). For tasks using a family by "covering", resolve
	// their inputs first (memoized in in.resolved) so res.generated is available
	// before WorkHash and Order run.
	schemaDeps := newSchemaDepsCache(in.Tree, file, familyUnits)
	allNames := outFile.Names()
	for _, name := range allNames {
		task := outFile.Tasks[name]
		meta := members[name]
		isFamilyMember := meta.Family != ""

		var rawUses []tasks.Use
		if isFamilyMember {
			fam := file.Families[meta.Family]
			rawUses = fam.Uses
			if ov, ok := fam.UnitOverrides[meta.Unit]; ok && len(ov.Uses) > 0 {
				rawUses = append(append([]tasks.Use(nil), fam.Uses...), ov.Uses...)
			}
		} else if meta.SourceTask != "" {
			rawUses = file.Tasks[meta.SourceTask].Uses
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

		expandedUses, err := expandTaskUses(
			file, outFile, name, isFamilyMember, meta, rawUses,
			members, taskPlatformMembers, taskPlatformOrder,
			familyAllConcrete, familyConcreteByPlat, familyUnitByPlat,
			failedFamilies, generated, schemaDeps, strict,
		)
		if err != nil {
			return nil, err
		}
		task.Uses = expandedUses

		var expandedAfter []string
		if isFamilyMember {
			fam := file.Families[meta.Family]
			rawAfter := fam.After
			if ov, ok := fam.UnitOverrides[meta.Unit]; ok && len(ov.After) > 0 {
				rawAfter = append(append([]tasks.FamilyAfter(nil), fam.After...), ov.After...)
			}
			expandedAfter, err = expandFamilyMemberAfter(
				file, meta, name, rawAfter,
				taskPlatformMembers, taskPlatformOrder,
				familyAllConcrete, familyConcreteByPlat, familyUnitByPlat,
				failedFamilies, strict,
			)
		} else {
			rawAfter := task.After
			if meta.SourceTask != "" {
				rawAfter = file.Tasks[meta.SourceTask].After
			}
			expandedAfter, err = expandRegularTaskAfter(
				file, name, meta.Platform, rawAfter,
				taskPlatformMembers, taskPlatformOrder,
				familyAllConcrete, familyConcreteByPlat,
				failedFamilies, strict,
			)
		}
		if err != nil {
			return nil, err
		}
		task.After = expandedAfter
		outFile.Tasks[name] = task
	}

	bundles := schemaDeps.addPackageOutputs(outFile)
	if strict {
		in.packageBundles = bundles
	}
	return &expandedFile{
		file:          outFile,
		members:       members,
		familyMembers: familyUnits,
	}, nil
}

func buildPlatformTask(file *tasks.File, origName string, t tasks.Task, platform string) (tasks.Task, string, string, error) {
	concreteName := origName + "-" + tasks.PlatformSlug(platform)
	run := make([]string, len(t.Run))
	for i, arg := range t.Run {
		s, err := substitutePlaceholders(arg, ExpandedUnit{}, platform, false, true)
		if err != nil {
			return tasks.Task{}, "", "", fmt.Errorf("task %s: member %s: run[%d]: %w", origName, concreteName, i, err)
		}
		run[i] = s
	}
	var env map[string]string
	if len(t.Env) > 0 {
		env = make(map[string]string, len(t.Env))
		keys := slices.Sorted(maps.Keys(t.Env))
		for _, k := range keys {
			v, err := substitutePlaceholders(t.Env[k], ExpandedUnit{}, platform, false, true)
			if err != nil {
				return tasks.Task{}, "", "", fmt.Errorf("task %s: member %s: env[%q]: %w", origName, concreteName, k, err)
			}
			env[k] = v
		}
	}
	var outputs []tasks.Output
	if len(t.Outputs) > 0 {
		outputs = make([]tasks.Output, len(t.Outputs))
		for i, out := range t.Outputs {
			rendered := tasks.Output{Name: out.Name, Kind: out.Kind, KeyBy: out.KeyBy}
			if len(out.Paths) > 0 {
				paths := make([]string, len(out.Paths))
				for j, p := range out.Paths {
					subst, err := substitutePlaceholders(p, ExpandedUnit{}, platform, false, true)
					if err != nil {
						return tasks.Task{}, "", "", fmt.Errorf("task %s: member %s: output %s: path %q: %w", origName, concreteName, out.Name, p, err)
					}
					if strings.Contains(subst, `\`) {
						return tasks.Task{}, "", "", fmt.Errorf("task %s: member %s: output %s: path %q (from %q): holds a backslash; a path is slash-separated", origName, concreteName, out.Name, subst, p)
					}
					cleaned := path.Clean(subst)
					if err := CheckPattern(cleaned); err != nil {
						return tasks.Task{}, "", "", fmt.Errorf("task %s: member %s: output %s: path %q (from %q): %w", origName, concreteName, out.Name, cleaned, p, err)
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

	var testReports []tasks.TestReport
	if len(t.TestReports) > 0 {
		var err error
		testReports, err = expandTestReports(t.TestReports, ExpandedUnit{}, platform, false, true, fmt.Sprintf("task %s: member %s", origName, concreteName))
		if err != nil {
			return tasks.Task{}, "", "", err
		}
	}

	effImg, effTc := file.ResolveEnv(platform, t.Image, t.Toolchain)
	sections := t.Sections
	if prof, ok := file.Platforms[platform]; ok && len(prof.Sections) > 0 {
		var err error
		sections, err = mergeMemberSections("task "+origName, platform, prof.Sections, t.Sections)
		if err != nil {
			return tasks.Task{}, "", "", err
		}
	}

	return tasks.Task{
		Run:         run,
		Inputs:      append([]tasks.Input(nil), t.Inputs...),
		Outputs:     outputs,
		TestReports: testReports,
		Services:    append([]tasks.Service(nil), t.Services...),
		Env:         env,
		Image:       effImg,
		Toolchain:   effTc,
		Platform:    platform,
		Hermetic:    t.Hermetic,
		Sections:    sections,
	}, effImg, effTc, nil
}

func buildMemberTask(file *tasks.File, famName string, fam tasks.Family, u ExpandedUnit, platform string) (tasks.Task, string, string, error) {
	allowPlatform := platform != ""
	memberName := u.Member
	if allowPlatform {
		memberName = u.Member + "-" + tasks.PlatformSlug(platform)
	}
	ov := fam.UnitOverrides[u.Unit]
	runTmpl := fam.Run
	if len(ov.Run) > 0 {
		runTmpl = ov.Run
	}
	run := make([]string, len(runTmpl))
	for i, arg := range runTmpl {
		s, err := substitutePlaceholders(arg, u, platform, true, allowPlatform)
		if err != nil {
			return tasks.Task{}, "", "", fmt.Errorf("family %s: member %s: run[%d]: %w", famName, memberName, i, err)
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
		keys := slices.Sorted(maps.Keys(mergedEnv))
		for _, k := range keys {
			v, err := substitutePlaceholders(mergedEnv[k], u, platform, true, allowPlatform)
			if err != nil {
				return tasks.Task{}, "", "", fmt.Errorf("family %s: member %s: env[%q]: %w", famName, memberName, k, err)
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
					subst, err := substitutePlaceholders(p, u, platform, true, allowPlatform)
					if err != nil {
						return tasks.Task{}, "", "", fmt.Errorf("family %s: member %s: output %s: path %q: %w", famName, memberName, out.Name, p, err)
					}
					if strings.Contains(subst, `\`) {
						return tasks.Task{}, "", "", fmt.Errorf("family %s: member %s: output %s: path %q (from %q): holds a backslash; a path is slash-separated", famName, memberName, out.Name, subst, p)
					}
					cleaned := path.Clean(subst)
					if err := CheckPattern(cleaned); err != nil {
						return tasks.Task{}, "", "", fmt.Errorf("family %s: member %s: output %s: path %q (from %q): %w", famName, memberName, out.Name, cleaned, p, err)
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
			return tasks.Task{}, "", "", fmt.Errorf("family %s: inputs[%d]: %w", famName, i, err)
		}
		inputs = append(inputs, tasks.Input{Kind: input.Kind, Spec: spec})
	}
	for i, input := range ov.Inputs {
		spec, err := canonicalSpec(input.Spec)
		if err != nil {
			return tasks.Task{}, "", "", fmt.Errorf("family %s: unitOverrides[%q].inputs[%d]: %w", famName, u.Unit, i, err)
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

	effPlat := platform
	if effPlat == "" {
		effPlat = fam.Platform
		if effPlat == "" {
			effPlat = file.Platform
		}
	}
	baseSections := fam.Sections
	if prof, ok := file.Platforms[effPlat]; ok && len(prof.Sections) > 0 {
		var err error
		baseSections, err = mergeMemberSections(famName, effPlat, prof.Sections, fam.Sections)
		if err != nil {
			return tasks.Task{}, "", "", err
		}
	}

	unitSec := fam.UnitSections[u.Unit]
	if len(ov.Sections) > 0 {
		if len(unitSec) > 0 {
			return tasks.Task{}, "", "", fmt.Errorf("family %s: unit %q sets sections in both unitSections and unitOverrides; use one", famName, u.Unit)
		}
		unitSec = ov.Sections
	}
	sections, err := mergeMemberSections(famName, u.Unit, baseSections, unitSec)
	if err != nil {
		return tasks.Task{}, "", "", err
	}

	effImg, effTc := file.ResolveEnv(effPlat, fam.Image, fam.Toolchain)
	taskImg, taskTc, taskPlat := fam.Image, fam.Toolchain, fam.Platform
	if allowPlatform {
		taskImg, taskTc, taskPlat = effImg, effTc, platform
	}

	var testReports []tasks.TestReport
	if len(fam.TestReports) > 0 {
		var err error
		testReports, err = expandTestReports(fam.TestReports, u, platform, true, allowPlatform, fmt.Sprintf("family %s: member %s", famName, memberName))
		if err != nil {
			return tasks.Task{}, "", "", err
		}
	}

	return tasks.Task{
		Run:         run,
		Inputs:      inputs,
		Outputs:     outputs,
		TestReports: testReports,
		Services:    services,
		Env:         env,
		Image:       taskImg,
		Toolchain:   taskTc,
		Platform:    taskPlat,
		Hermetic:    fam.Hermetic,
		Sections:    sections,
	}, effImg, effTc, nil
}

func expandTestReports(
	reports []tasks.TestReport,
	u ExpandedUnit,
	platform string,
	allowUnit, allowPlatform bool,
	owner string,
) ([]tasks.TestReport, error) {
	out := make([]tasks.TestReport, len(reports))
	for i, rep := range reports {
		rendered := tasks.TestReport{
			Format:             rep.Format,
			MinTests:           rep.MinTests,
			MinPassed:          rep.MinPassed,
			ForbidSkipPatterns: append([]string(nil), rep.ForbidSkipPatterns...),
		}
		if len(rep.Paths) > 0 {
			paths := make([]string, len(rep.Paths))
			for j, p := range rep.Paths {
				subst, err := substitutePlaceholders(p, u, platform, allowUnit, allowPlatform)
				if err != nil {
					return nil, fmt.Errorf("%s: testReports[%d]: path %q: %w", owner, i, p, err)
				}
				if strings.Contains(subst, `\`) {
					return nil, fmt.Errorf("%s: testReports[%d]: path %q (from %q): holds a backslash; a path is slash-separated", owner, i, subst, p)
				}
				cleaned := path.Clean(subst)
				if err := CheckPattern(cleaned); err != nil {
					return nil, fmt.Errorf("%s: testReports[%d]: path %q (from %q): %w", owner, i, cleaned, p, err)
				}
				paths[j] = cleaned
			}
			sort.Strings(paths)
			rendered.Paths = paths
		}
		out[i] = rendered
	}
	return out, nil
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
	sorted := slices.Sorted(maps.Keys(names))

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
		if u.By == tasks.EdgeByCovering || u.By == tasks.EdgeByPackage {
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

func resolveTaskTargets(
	consumerName, consumerPlatform, targetTask, explicitPlatform string,
	taskPlatformMembers map[string]map[string]string,
	taskPlatformOrder map[string][]string,
	strict bool,
) ([]string, error) {
	platMap, isMulti := taskPlatformMembers[targetTask]
	if !isMulti {
		if explicitPlatform != "" && strict {
			return nil, fmt.Errorf("task %s references task %s with platform %q, which does not declare platforms", consumerName, targetTask, explicitPlatform)
		}
		return []string{targetTask}, nil
	}
	if explicitPlatform != "" {
		concrete, ok := platMap[explicitPlatform]
		if !ok {
			if !strict {
				return nil, nil
			}
			return nil, fmt.Errorf("task %s references task %s with platform %q, which %s does not declare", consumerName, targetTask, explicitPlatform, targetTask)
		}
		return []string{concrete}, nil
	}
	if consumerPlatform != "" {
		concrete, ok := platMap[consumerPlatform]
		if !ok {
			if !strict {
				return nil, nil
			}
			return nil, fmt.Errorf("task %s on platform %s references multi-platform task %s, which does not declare platform %s", consumerName, consumerPlatform, targetTask, consumerPlatform)
		}
		return []string{concrete}, nil
	}
	return taskPlatformOrder[targetTask], nil
}

func resolveFamilyPlatformFilter(
	consumerName, consumerPlatform, targetFamily string,
	targetFam tasks.Family,
	explicitPlatform string,
	strict bool,
) (string, bool, error) {
	isMulti := len(targetFam.Platforms) > 0
	if explicitPlatform != "" {
		if !isMulti {
			if !strict {
				return "", false, nil
			}
			return "", false, fmt.Errorf("task %s references family %s with platform %q, which does not declare platforms", consumerName, targetFamily, explicitPlatform)
		}
		found := false
		for _, p := range targetFam.Platforms {
			if p == explicitPlatform {
				found = true
				break
			}
		}
		if !found {
			if !strict {
				return "", false, nil
			}
			return "", false, fmt.Errorf("task %s references family %s with platform %q, which %s does not declare", consumerName, targetFamily, explicitPlatform, targetFamily)
		}
		return explicitPlatform, true, nil
	}
	if consumerPlatform != "" && isMulti {
		found := false
		for _, p := range targetFam.Platforms {
			if p == consumerPlatform {
				found = true
				break
			}
		}
		if !found {
			if !strict {
				return "", false, nil
			}
			return "", false, fmt.Errorf("task %s on platform %s references multi-platform family %s, which does not declare platform %s", consumerName, consumerPlatform, targetFamily, consumerPlatform)
		}
		return consumerPlatform, true, nil
	}
	return "", false, nil
}

func expandTaskUses(
	origFile *tasks.File,
	outFile *tasks.File,
	taskName string,
	isMember bool,
	meta memberMeta,
	rawUses []tasks.Use,
	members map[string]memberMeta,
	taskPlatformMembers map[string]map[string]string,
	taskPlatformOrder map[string][]string,
	familyAllConcrete map[string][]string,
	familyConcreteByPlat map[string]map[string][]string,
	familyUnitByPlat map[string]map[string]map[string]string,
	failedFamilies map[string]bool,
	generated []registry.TaskGeneratedPath,
	schemaDeps *schemaDepsCache,
	strict bool,
) ([]tasks.Use, error) {
	if len(rawUses) == 0 {
		return nil, nil
	}
	var out []tasks.Use
	for _, use := range rawUses {
		if use.Task != "" {
			targets, err := resolveTaskTargets(taskName, meta.Platform, use.Task, use.Platform, taskPlatformMembers, taskPlatformOrder, strict)
			if err != nil {
				return nil, err
			}
			switch use.By {
			case "":
				for _, target := range targets {
					out = append(out, tasks.Use{Task: target, Output: use.Output})
				}
			case tasks.EdgeByCovering:
				origTarget, ok := origFile.Tasks[use.Task]
				if !ok {
					return nil, fmt.Errorf("task %s uses task %s, which the task file does not hold", taskName, use.Task)
				}
				targetOut, hasOut := findTaskOutput(origTarget, use.Output)
				if !hasOut {
					return nil, fmt.Errorf("task %s uses output %s of task %s, which declares no such output", taskName, use.Output, use.Task)
				}
				if targetOut.Kind != tasks.OutputPaths {
					return nil, fmt.Errorf("task %s uses output %s of task %s with by %q, which requires an output of kind paths (output %s is %s)", taskName, use.Output, use.Task, tasks.EdgeByCovering, use.Output, targetOut.Kind)
				}
				covering, err := expandCoveringUses(outFile, taskName, "task "+use.Task, use.Output, targets, generated, nil, nil)
				if err != nil {
					if !strict {
						continue
					}
					return nil, err
				}
				out = append(out, covering...)
			default:
				return nil, fmt.Errorf("task %s uses task %s with unknown by %q", taskName, use.Task, use.By)
			}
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
		wantPlat, filterPlat, err := resolveFamilyPlatformFilter(taskName, meta.Platform, use.Family, targetFam, use.Platform, strict)
		if err != nil {
			return nil, err
		}

		candidateMembers := familyAllConcrete[use.Family]
		if filterPlat {
			candidateMembers = familyConcreteByPlat[use.Family][wantPlat]
		}

		switch use.By {
		case "":
			for _, member := range candidateMembers {
				out = append(out, tasks.Use{Task: member, Output: use.Output})
			}
		case tasks.EdgeByUnit:
			if !isMember {
				return nil, fmt.Errorf("task %s uses family %s with by %q; a task may only use a family with no by or by %q", taskName, use.Family, use.By, tasks.EdgeByCovering)
			}
			byPlat, ok := familyUnitByPlat[use.Family][meta.Unit]
			if !ok || len(byPlat) == 0 {
				if !use.Optional && strict {
					return nil, fmt.Errorf("family %s: member %s uses output %s of family %s by unit, which has no unit %q (set optional: true if not every unit is present)", meta.Family, taskName, use.Output, use.Family, meta.Unit)
				}
				continue
			}
			if filterPlat {
				if member, found := byPlat[wantPlat]; found {
					out = append(out, tasks.Use{Task: member, Output: use.Output})
				} else if !use.Optional && strict {
					return nil, fmt.Errorf("family %s: member %s uses output %s of family %s by unit on platform %s, which is missing", meta.Family, taskName, use.Output, use.Family, wantPlat)
				}
			} else {
				plats := slices.Sorted(maps.Keys(byPlat))
				for _, p := range plats {
					out = append(out, tasks.Use{Task: byPlat[p], Output: use.Output})
				}
			}
		case tasks.EdgeByCovering, tasks.EdgeByPackage:
			var matches map[string]packageMatch
			if use.By == tasks.EdgeByPackage {
				if targetFam.Over.Kind != ir.TaskSchemaInput || targetOut.Kind != tasks.OutputPaths || targetOut.OutputKeyBy() != tasks.OutputKeyByContent {
					return nil, fmt.Errorf("task %s: by %q requires a schema family with a content-keyed paths output, got %s.%s", taskName, use.By, use.Family, use.Output)
				}
				matches = map[string]packageMatch{}
			}
			if targetOut.Kind != tasks.OutputPaths {
				return nil, fmt.Errorf("task %s uses output %s of family %s with by %q, which requires an output of kind paths (output %s is %s)", taskName, use.Output, use.Family, tasks.EdgeByCovering, use.Output, targetOut.Kind)
			}
			owners := schemaDeps.familyOwners(use.Family, use.Output, wantPlat)
			covering, err := expandCoveringUses(outFile, taskName, "family "+use.Family, use.Output, candidateMembers, generated, matches, owners)
			if err != nil {
				if !strict {
					continue
				}
				return nil, err
			}
			if len(covering) > 0 && targetFam.Over.Kind == ir.TaskSchemaInput && schemaDeps != nil {
				closed, err := expandCoveringSchemaDeps(
					schemaDeps, taskName, use.Family, use.Output,
					dedupeAndSortUses(covering), candidateMembers, members, familyUnitByPlat[use.Family],
				)
				if err == nil && use.By == tasks.EdgeByPackage {
					closed, err = schemaDeps.packageUses(outFile, use, matches, closed, members, familyUnitByPlat[use.Family])
				}
				if err != nil {
					if !strict {
						continue
					}
					return nil, err
				}
				covering = closed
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
	targetLabel string,
	outputName string,
	targetMembers []string,
	generated []registry.TaskGeneratedPath,
	matches map[string]packageMatch,
	owners map[string]string,
) ([]tasks.Use, error) {
	var out []tasks.Use
	for _, gen := range generated {
		owner := owners[gen.Path]
		if owner == "" {
			var matched []string
			for _, member := range targetMembers {
				if t, ok := outFile.Tasks[member]; ok && taskOutputCovers(t, outputName, gen.Path) {
					matched = append(matched, member)
				}
			}
			switch len(matched) {
			case 0:
				continue
			case 1:
				owner = matched[0]
				if owners != nil {
					owners[gen.Path] = owner
				}
			default:
				sort.Strings(matched)
				return nil, fmt.Errorf("task %s: %s names %s, which is covered by output %s of multiple members of %s (%s)", consumer, gen.From, gen.Path, outputName, targetLabel, strings.Join(matched, ", "))
			}
		}
		if matches != nil {
			access := gen.Access
			if prev, ok := matches[gen.Path]; ok && prev.access != access {
				access = "" // Different reads of one path require full coverage.
			}
			matches[gen.Path] = packageMatch{producer: owner, access: access}
		}
		out = append(out, tasks.Use{Task: owner, Output: outputName})
	}
	return out, nil
}

type schemaUnitInfo struct {
	rootDir string
	service string
}

// Family members and their declared outputs are fixed before expanding uses.
// Share only unique producers for this exact candidate set. The empty platform
// selects all members. Access strength always belongs to the current consumer.
type familyOutput struct{ family, output, platform string }

func (c *schemaDepsCache) familyOwners(family, output, platform string) map[string]string {
	if c == nil {
		return nil
	}
	key := familyOutput{family, output, platform}
	if c.owners[key] == nil {
		c.owners[key] = map[string]string{}
	}
	return c.owners[key]
}

type schemaDepsCache struct {
	owners         map[familyOutput]map[string]string
	checked        map[packageOwner]bool
	packages       map[string]*packageGraph
	packageOutputs map[string]map[string]packageOutput
	tree           registry.TaskTree
	rootsLoaded    bool
	rootsByDir     map[string]SchemaRoot
	preparedByDir  map[string]*preparedSchemaRoot
	reachedByKey   map[string][]string
	unitInfo       map[string]map[string]schemaUnitInfo // family -> unit -> info
	serviceToUnit  map[string]map[string]string         // family -> service -> unit
}

func newSchemaDepsCache(tree registry.TaskTree, file *tasks.File, familyUnits map[string][]ExpandedUnit) *schemaDepsCache {
	c := &schemaDepsCache{
		owners:         map[familyOutput]map[string]string{},
		checked:        map[packageOwner]bool{},
		packages:       map[string]*packageGraph{},
		packageOutputs: map[string]map[string]packageOutput{},
		tree:           tree,
		preparedByDir:  map[string]*preparedSchemaRoot{},
		reachedByKey:   map[string][]string{},
		unitInfo:       map[string]map[string]schemaUnitInfo{},
		serviceToUnit:  map[string]map[string]string{},
	}
	for _, famName := range file.FamilyNames() {
		if file.Families[famName].Over.Kind != ir.TaskSchemaInput {
			continue
		}
		infoByUnit := map[string]schemaUnitInfo{}
		unitBySvc := map[string]string{}
		for _, u := range familyUnits[famName] {
			var spec SchemaSpec
			if len(u.Spec) == 0 || json.Unmarshal(u.Spec, &spec) != nil || spec.Service == "" {
				continue
			}
			infoByUnit[u.Unit] = schemaUnitInfo{
				rootDir: strings.TrimSuffix(spec.Root, "/"),
				service: spec.Service,
			}
			unitBySvc[spec.Service] = u.Unit
		}
		c.unitInfo[famName] = infoByUnit
		c.serviceToUnit[famName] = unitBySvc
	}
	return c
}

func (c *schemaDepsCache) reachedServices(rootDir, service string) ([]string, error) {
	key := rootDir + "\x00" + service
	if cached, ok := c.reachedByKey[key]; ok {
		return cached, nil
	}
	if !c.rootsLoaded {
		c.rootsLoaded = true
		c.rootsByDir = map[string]SchemaRoot{}
		for _, r := range SchemaRoots(c.tree) {
			c.rootsByDir[strings.TrimSuffix(r.Dir, "/")] = r
		}
	}
	root, ok := c.rootsByDir[rootDir]
	if !ok {
		return []string{service}, nil
	}
	prep, ok := c.preparedByDir[rootDir]
	if !ok {
		var err error
		prep, err = prepareSchemaRoot(c.tree, root)
		if err != nil {
			return nil, err
		}
		c.preparedByDir[rootDir] = prep
	}
	reached, err := prep.reachSchemaDeps(c.tree, service)
	if err != nil {
		return nil, err
	}
	services := make([]string, 0, len(reached))
	for svc := range reached {
		services = append(services, svc)
	}
	sort.Strings(services)
	c.reachedByKey[key] = services
	return services, nil
}

// expandCoveringSchemaDeps closes directly matched members of a schema family
// under the schema service dependency graph so generated packages that import
// other generated schema packages (whose manifests are untracked) receive the
// outputs of their transitive schema dependencies on the matching platform.
func expandCoveringSchemaDeps(
	cache *schemaDepsCache,
	consumerName, famName, outputName string,
	direct []tasks.Use,
	candidateMembers []string,
	members map[string]memberMeta,
	unitByPlat map[string]map[string]string,
) ([]tasks.Use, error) {
	infoByUnit := cache.unitInfo[famName]
	unitBySvc := cache.serviceToUnit[famName]
	if len(infoByUnit) == 0 || len(unitBySvc) == 0 {
		return direct, nil
	}
	candidateSet := make(map[string]bool, len(candidateMembers))
	for _, m := range candidateMembers {
		candidateSet[m] = true
	}
	out := make([]tasks.Use, 0, len(direct))
	out = append(out, direct...)
	for _, u := range direct {
		meta, ok := members[u.Task]
		if !ok {
			continue
		}
		info, ok := infoByUnit[meta.Unit]
		if !ok {
			continue
		}
		services, err := cache.reachedServices(info.rootDir, info.service)
		if err != nil {
			return nil, err
		}
		for _, depSvc := range services {
			depUnit, ok := unitBySvc[depSvc]
			if !ok {
				continue
			}
			depMember, ok := unitByPlat[depUnit][meta.Platform]
			if !ok || depMember == consumerName || !candidateSet[depMember] {
				continue
			}
			out = append(out, tasks.Use{Task: depMember, Output: outputName})
		}
	}
	return out, nil
}

func findTaskOutput(task tasks.Task, outputName string) (tasks.Output, bool) {
	for _, o := range task.Outputs {
		if o.Name == outputName {
			return o, true
		}
	}
	return tasks.Output{}, false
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

func expandRegularTaskAfter(
	origFile *tasks.File,
	taskName, consumerPlatform string,
	after []string,
	taskPlatformMembers map[string]map[string]string,
	taskPlatformOrder map[string][]string,
	familyAllConcrete map[string][]string,
	familyConcreteByPlat map[string]map[string][]string,
	failedFamilies map[string]bool,
	strict bool,
) ([]string, error) {
	if len(after) == 0 {
		return nil, nil
	}
	var out []string
	for _, ref := range after {
		if failedFamilies[ref] {
			continue
		}
		if targetFam, isFam := origFile.Families[ref]; isFam {
			wantPlat, filterPlat, err := resolveFamilyPlatformFilter(taskName, consumerPlatform, ref, targetFam, "", strict)
			if err != nil {
				return nil, err
			}
			if filterPlat {
				out = append(out, familyConcreteByPlat[ref][wantPlat]...)
			} else {
				out = append(out, familyAllConcrete[ref]...)
			}
			continue
		}
		targets, err := resolveTaskTargets(taskName, consumerPlatform, ref, "", taskPlatformMembers, taskPlatformOrder, strict)
		if err != nil {
			return nil, err
		}
		out = append(out, targets...)
	}
	return dedupeAndSortStrings(out), nil
}

func expandFamilyMemberAfter(
	origFile *tasks.File,
	meta memberMeta,
	memberName string,
	after []tasks.FamilyAfter,
	taskPlatformMembers map[string]map[string]string,
	taskPlatformOrder map[string][]string,
	familyAllConcrete map[string][]string,
	familyConcreteByPlat map[string]map[string][]string,
	familyUnitByPlat map[string]map[string]map[string]string,
	failedFamilies map[string]bool,
	strict bool,
) ([]string, error) {
	if len(after) == 0 {
		return nil, nil
	}
	var out []string
	for _, edge := range after {
		if edge.Task != "" {
			targets, err := resolveTaskTargets(memberName, meta.Platform, edge.Task, edge.Platform, taskPlatformMembers, taskPlatformOrder, strict)
			if err != nil {
				return nil, err
			}
			out = append(out, targets...)
			continue
		}
		if edge.Family == "" {
			return nil, fmt.Errorf("family %s: after entry names neither task nor family", meta.Family)
		}
		if failedFamilies[edge.Family] {
			continue
		}
		targetFam, ok := origFile.Families[edge.Family]
		if !ok {
			return nil, fmt.Errorf("family %s: comes after family %s, which the task file does not hold", meta.Family, edge.Family)
		}
		wantPlat, filterPlat, err := resolveFamilyPlatformFilter(memberName, meta.Platform, edge.Family, targetFam, edge.Platform, strict)
		if err != nil {
			return nil, err
		}
		switch edge.By {
		case "":
			if filterPlat {
				out = append(out, familyConcreteByPlat[edge.Family][wantPlat]...)
			} else {
				out = append(out, familyAllConcrete[edge.Family]...)
			}
		case tasks.EdgeByUnit:
			byPlat, found := familyUnitByPlat[edge.Family][meta.Unit]
			if !found || len(byPlat) == 0 {
				if !edge.Optional && strict {
					return nil, fmt.Errorf("family %s: member %s comes after family %s by unit, which has no unit %q (set optional: true if not every unit is present)", meta.Family, memberName, edge.Family, meta.Unit)
				}
				continue
			}
			if filterPlat {
				if member, ok := byPlat[wantPlat]; ok {
					out = append(out, member)
				} else if !edge.Optional && strict {
					return nil, fmt.Errorf("family %s: member %s comes after family %s by unit on platform %s, which is missing", meta.Family, memberName, edge.Family, wantPlat)
				}
			} else {
				plats := slices.Sorted(maps.Keys(byPlat))
				for _, p := range plats {
					out = append(out, byPlat[p])
				}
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
