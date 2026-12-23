// Package agentcatalog writes Markdown references of what a superschematic
// binary knows, for a reader that authors schemas: a person, or a coding
// agent with no copy of this repository. `superschematic catalog` prints
// them, so each matches the binary that prints it, the extensions it links
// included. All but the last are read from their sources:
//
//   - scalars: every scalar of the registry's catalog, from superscalar's
//     metadata (and an extension's, when one replaces the catalog).
//   - decorators: every registered decorator, joined with its TypeScript
//     declaration in the core authoring packages, and the type wrappers.
//   - behaviors: every registered behavior @behavior composes, from its
//     declaration, with the core's config types.
//   - capabilities: the docs' capability map, with links to the docs site.
//   - runtime: what a handler calls, by language: the one catalog written
//     here, since the runtimes are modules and packages of their own. A test
//     holds each signature to the file that declares it.
//
// A decorator's entry joins two sources. The registry says where it may
// sit, which kinds may use it and the JSON Schema its argument is checked
// against; the authoring package's TypeScript declaration says how it is
// written, with the declaration's comment and the exported types its
// signature names. A core decorator its packages do not declare is an
// error, so a reference cannot list a decorator a schema cannot import. An
// extension's decorators have no declaration here; their entries give the
// argument's JSON Schema instead.
//
// A registry with a capability profile (registry.CapabilityProfile) prints
// the profile's subset: every catalog leaves out what the profile
// prohibits (profile.go), so a page teaches nothing the loader refuses.
// Without a profile every page is written as before.
package agentcatalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"sort"
	"strings"

	scalars "github.com/parable-work/superscalar/go"

	"github.com/parable-work/superschematic/registry"
)

// The names `superschematic catalog` takes, in the order its help lists
// them.
const (
	Scalars      = "scalars"
	Decorators   = "decorators"
	Behaviors    = "behaviors"
	Capabilities = "capabilities"
)

// Names lists every catalog.
func Names() []string { return []string{Scalars, Decorators, Behaviors, Capabilities, Runtime} }

// Sources are the files a catalog reads besides the registry.
type Sources struct {
	// Packages holds the core authoring packages' sources as packages/
	// does: api/src/*.ts, db/src/*.ts and the others.
	Packages fs.FS
	// CapabilityMap is the docs' capability map page, frontmatter and all.
	CapabilityMap []byte
	// Language is the runtime catalog's: one of RuntimeLanguages, or ""
	// for the first.
	Language string
}

// Render returns the named catalog as Markdown, narrowed to the registry's
// capability profile when it has one.
func Render(name string, reg *registry.Registry, src Sources) ([]byte, error) {
	page, err := renderPage(name, reg, src)
	if err != nil {
		return nil, err
	}
	if p := prohibitionsOf(reg); p != nil {
		page = scrub(page, p)
	}
	return page, nil
}

func renderPage(name string, reg *registry.Registry, src Sources) ([]byte, error) {
	switch name {
	case Scalars:
		return []byte("# Scalars\n\n" + ScalarBody(reg)), nil
	case Decorators, Behaviors:
		decls, err := readPackages(src.Packages)
		if err != nil {
			return nil, err
		}
		if name == Decorators {
			return renderDecorators(decls, reg)
		}
		return renderBehaviors(decls[schemaPackage], reg)
	case Capabilities:
		return renderCapabilities(src.CapabilityMap)
	case Runtime:
		return renderRuntime(src.Language)
	}
	return nil, fmt.Errorf("no catalog named %q; the catalogs are %s", name, strings.Join(Names(), ", "))
}

// packageDirs maps each core authoring package to the directory under
// Sources.Packages holding its TypeScript sources.
var packageDirs = map[string]string{
	"@superschematic/schema":        "schema/src",
	"@superschematic/db":            "db/src",
	"@superschematic/api":           "api/src",
	"@superschematic/schema-config": "schema-config/src",
	"@superschematic/stack":         "stack/src",
	"@superschematic/memory-store":  "memory-store/src",
	"@superschematic/tasks":         "tasks/src",
}

// schemaPackage declares @behavior and the config type of each core
// behavior (BehaviorConfigs).
const schemaPackage = "@superschematic/schema"

// packageOrder is the order the decorator catalog lists the core packages
// in: the one every kind imports first, then by kind. An extension's
// packages follow, sorted.
var packageOrder = []string{
	"@superschematic/schema",
	"@superschematic/db",
	"@superschematic/api",
	"@superschematic/schema-config",
	"@superschematic/stack",
	"@superschematic/memory-store",
	"@superschematic/tasks",
}

// wrapperFiles are the files whose exports are type wrappers and base
// classes, which the registry does not know: the loader reads them from a
// field's type or a class's heritage.
var wrapperFiles = map[string][]string{
	"@superschematic/schema": {"wrappers.ts"},
	"@superschematic/db":     {"wrappers.ts"},
	"@superschematic/api":    {"wrappers.ts", "bases.ts"},
}

func readPackages(fsys fs.FS) (map[string][]export, error) {
	if fsys == nil {
		return nil, fmt.Errorf("no authoring package sources to read declarations from")
	}
	decls := map[string][]export{}
	for _, pkg := range packageOrder {
		dir := packageDirs[pkg]
		exports, err := readPackage(fsys, dir)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", pkg, err)
		}
		decls[pkg] = exports
	}
	return decls, nil
}

// docsSite is where the docs are published; a docs page links another
// under its base, /superschematic/.
const docsSite = "https://parable-work.github.io"

// renderCapabilities is the docs' capability map outside the site: its
// title as a heading in place of the frontmatter, and each link into the
// docs made absolute.
func renderCapabilities(page []byte) ([]byte, error) {
	rest, ok := strings.CutPrefix(string(page), "---\n")
	if !ok {
		return nil, fmt.Errorf("capability map: no frontmatter")
	}
	front, body, ok := strings.Cut(rest, "\n---\n")
	if !ok {
		return nil, fmt.Errorf("capability map: unterminated frontmatter")
	}
	title := ""
	for _, line := range strings.Split(front, "\n") {
		if t, ok := strings.CutPrefix(line, "title: "); ok {
			title = t
		}
	}
	if title == "" {
		return nil, fmt.Errorf("capability map: no title in the frontmatter")
	}
	body = strings.ReplaceAll(body, "](/superschematic/", "]("+docsSite+"/superschematic/")
	return []byte("# " + title + "\n" + body), nil
}

// ScalarBody is the scalar catalog below its title: one table per
// namespace, one row per scalar of the registry's catalog. The docs'
// scalar page is this body under its frontmatter.
func ScalarBody(reg *registry.Registry) string {
	catalog := reg.Scalars()
	var b strings.Builder
	b.WriteString("A field's type is a scalar from superscalar, imported in a schema file as\n")
	b.WriteString("`import { Contact, Generic, Identity } from \"superscalar\"` and written\n")
	b.WriteString("`Contact.Email`. Every generated decoder, in Go, TypeScript, Python and\n")
	b.WriteString("Rust, holds the value to the same checks, and a DB column gets the\n")
	b.WriteString("SQL type below. Pick the narrowest scalar that fits before reaching for\n")
	b.WriteString("`Validate<T, { ... }>`: the scalar's checks come with it everywhere.\n\n")
	b.WriteString("Generated code names the scalar without its dot: `ContactEmail` in Go\n")
	b.WriteString("and TypeScript, over the base type in the table. The base types are\n")
	b.WriteString("Go / TypeScript / Python / Rust.\n\n")
	b.WriteString("*Normalizes* means the scalar has a canonical form, which superscalar's\n")
	b.WriteString("normalize rewrites a value to (trimmed, lowercased, canonicalized):\n")
	b.WriteString("`normalize<Scalar>Strict` in a TypeScript types package and\n")
	b.WriteString("`Normalize<Scalar>` in Go. The generated Go, TypeScript, Python and Rust\n")
	b.WriteString("decoders normalize string-backed scalars before checking them, leaving\n")
	b.WriteString("an unnormalizable value unchanged for validation to report, so\n")
	b.WriteString("`Design.Color` takes `#ff8800` and stores `#FF8800FF`. Standalone\n")
	b.WriteString("validators (`validate<Type>`, `validate_<type>`) check a value as passed\n")
	b.WriteString("without mutating it.\n\n")
	b.WriteString("`Generic.Text`, `Generic.Float64` and `Generic.Boolean` name a plain\n")
	b.WriteString("text, number and yes-or-no field. A TypeScript schema writes them\n")
	b.WriteString("`string`, `number` and `boolean`: superscalar's `Generic` namespace has\n")
	b.WriteString("no member for them.\n\n")
	b.WriteString("Common distinctions when picking a scalar: `Network.Url` requires\n")
	b.WriteString("`http://` or `https://` with a dot in the host (refusing `localhost`,\n")
	b.WriteString("single-label service names, and non-HTTP schemes), so use `Network.Uri`\n")
	b.WriteString("for local endpoints or connection strings (`postgres://`, `redis://`,\n")
	b.WriteString("`s3://`). `Crypto.SHA256` accepts bare 64-character lowercase hex with\n")
	b.WriteString("no `sha256:` prefix. `Temporal.Seconds`, `Temporal.Milliseconds`,\n")
	b.WriteString("`Temporal.Minutes`, `Temporal.Hours` and `Temporal.Days` are signed\n")
	b.WriteString("integers with no built-in range; pair them with `Validate<T, { min, max }>`\n")
	b.WriteString("when negative or unbounded values are invalid. Any scalar composes with\n")
	b.WriteString("`Validate<T, { ... }>` to tighten its bounds. Prefer `@jsonField` classes,\n")
	b.WriteString("`Variant<By, Arms>`, or bounded `Record<string, T>` over `Generic.JSON`\n")
	b.WriteString("whenever keys are known.\n")

	namespace := ""
	for _, name := range catalog.Names() {
		meta, ok := catalog.Scalar(name)
		if !ok {
			continue
		}
		ns, _, _ := strings.Cut(name, ".")
		if ns != namespace {
			namespace = ns
			fmt.Fprintf(&b, "\n## %s\n\n", ns)
			b.WriteString("| Scalar | What it holds | SQL | Base types | Checks | Example |\n")
			b.WriteString("| --- | --- | --- | --- | --- | --- |\n")
		}
		example := ""
		if len(meta.Examples) > 0 {
			example = code(meta.Examples[0])
		}
		fmt.Fprintf(&b, "| `%s` | %s | %s | %s | %s | %s |\n",
			name,
			cell(meta.Description),
			code(meta.SQLType),
			cell(strings.Join([]string{meta.GoType, meta.TypeScriptType, meta.PythonType, meta.RustType}, " / ")),
			scalarChecks(meta),
			example,
		)
	}
	return b.String()
}

// scalarChecks lists what a scalar's decoders check beyond its base type.
func scalarChecks(meta *scalars.ScalarMetadata) string {
	minLength, maxLength, minimum, maximum := meta.MinLength, meta.MaxLength, meta.Minimum, meta.Maximum
	var checks []string
	switch {
	case minLength > 0 && maxLength > 0:
		checks = append(checks, fmt.Sprintf("length %d to %d", minLength, maxLength))
	case maxLength > 0:
		checks = append(checks, fmt.Sprintf("at most %d characters", maxLength))
	case minLength > 0:
		checks = append(checks, fmt.Sprintf("at least %d characters", minLength))
	}
	switch {
	case minimum != nil && maximum != nil:
		checks = append(checks, fmt.Sprintf("%d to %d", *minimum, *maximum))
	case minimum != nil:
		checks = append(checks, fmt.Sprintf("at least %d", *minimum))
	case maximum != nil:
		checks = append(checks, fmt.Sprintf("at most %d", *maximum))
	}
	if meta.Format != "" {
		checks = append(checks, "format "+code(meta.Format))
	}
	if meta.Pattern != "" {
		checks = append(checks, "pattern "+code(meta.Pattern))
	}
	if meta.HasCustomValidate {
		checks = append(checks, "its own validator")
	}
	if meta.CaseInsensitive {
		checks = append(checks, "case-insensitive")
	}
	if meta.HasCustomNormalize {
		checks = append(checks, "normalizes")
	}
	if len(meta.ReservedWords) > 0 {
		words := make([]string, len(meta.ReservedWords))
		for i, w := range meta.ReservedWords {
			words[i] = code(w)
		}
		checks = append(checks, "refuses "+strings.Join(words, ", "))
	}
	return strings.Join(checks, "; ")
}

// code is s as a Markdown code span inside a table cell: a pipe is
// escaped, which GitHub's tables and Starlight both read inside a span,
// and a backtick widens the fence.
func code(s string) string {
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "|", `\|`)
	if strings.Contains(s, "`") {
		return "`` " + s + " ``"
	}
	return "`" + s + "`"
}

// cell is s as plain text inside a table cell.
func cell(s string) string {
	s = strings.ReplaceAll(s, "|", `\|`)
	return strings.Join(strings.Fields(s), " ")
}

// renderDecorators is the decorator catalog: per authoring package, its
// decorators as the registry knows them beside their declarations, then
// its type wrappers, then the exported types those name. The behaviors'
// config types are left to the behavior catalog.
func renderDecorators(decls map[string][]export, reg *registry.Registry) ([]byte, error) {
	type entry struct {
		name  string
		specs []registry.DecoratorSpec
	}
	// What the registry's capability profile prohibits is left out: a
	// decorator, a kind, a type wrapper, and a behavior written as a
	// field's type.
	prohibited := prohibitionsOf(reg)
	byPackage := map[string][]*entry{}
	index := map[string]*entry{}
	var extensionPackages []string
	for _, spec := range reg.Decorators() {
		if !reg.AllowsDecorator(spec) {
			continue
		}
		if len(spec.Packages) == 0 {
			return nil, fmt.Errorf("decorator @%s names no authoring package", spec.Name)
		}
		home := spec.Packages[0]
		key := home + " " + spec.Name
		e := index[key]
		if e == nil {
			e = &entry{name: spec.Name}
			index[key] = e
			if _, core := packageDirs[home]; !core && len(byPackage[home]) == 0 {
				extensionPackages = append(extensionPackages, home)
			}
			byPackage[home] = append(byPackage[home], e)
		}
		e.specs = append(e.specs, spec)
	}
	sort.Strings(extensionPackages)
	packages := append(append([]string{}, packageOrder...), extensionPackages...)

	var b bytes.Buffer
	b.WriteString("# Decorators and type wrappers\n\n")
	b.WriteString("Every decorator this binary registers, grouped by the authoring package\n")
	b.WriteString("a schema file imports it from, and the core's type wrappers beside them.\n\n")
	b.WriteString("Each entry of a core package gives the TypeScript declaration `tsc`\n")
	b.WriteString("checks a schema file against, its comment, the nodes it may sit on (a\n")
	b.WriteString("type is a class with fields, an operation set a class with methods, an\n")
	b.WriteString("operation a method) and the kinds it is limited to when it is. An\n")
	b.WriteString("extension's entry gives the JSON Schema its argument is checked against,\n")
	b.WriteString("as the JSON and YAML forms write it; `superschematic json-schema` prints\n")
	b.WriteString("that schema for every decorator.\n\n")
	b.WriteString("## Which kinds may import a package\n\n")
	b.WriteString("Operation sets and operations exist only in API schemas. Every kind may\n")
	b.WriteString("import `superscalar` and the packages not listed here.\n\n")
	b.WriteString("| Package | Kinds that may import it |\n| --- | --- |\n")
	listed := packages
	packages = nil
	for _, pkg := range listed {
		var kinds []string
		for _, kind := range reg.Kinds() {
			spec, _ := reg.Kind(kind)
			if !spec.ForbiddenPackages[pkg] && reg.PackageAllowsKind(pkg, kind) && reg.AllowsKind(kind) {
				kinds = append(kinds, kind)
			}
		}
		// Under a profile, a package no allowed kind may import has no row
		// and no section.
		if prohibited != nil && len(kinds) == 0 {
			continue
		}
		packages = append(packages, pkg)
		fmt.Fprintf(&b, "| `%s` | %s |\n", pkg, strings.Join(kinds, ", "))
	}

	for _, pkg := range packages {
		entries := byPackage[pkg]
		sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
		fmt.Fprintf(&b, "\n## `%s`\n", pkg)
		refs, printed := map[string]bool{}, map[string]bool{}
		if pkg == schemaPackage {
			printed = closure(decls[pkg], []string{behaviorConfigs})
		}
		for _, e := range entries {
			spec := e.specs[0]
			found := declarationsOf(decls, spec.Packages, e.name)
			if len(found) == 0 && spec.Extension == "" {
				return nil, fmt.Errorf("decorator @%s: no export named %s in %s", e.name, e.name, strings.Join(spec.Packages, ", "))
			}
			fmt.Fprintf(&b, "\n### `@%s`\n\n", e.name)
			if len(found) > 0 {
				b.WriteString("```ts\n")
				for _, d := range found {
					b.WriteString(d.signature() + "\n")
					for _, name := range d.names() {
						refs[name] = true
					}
				}
				b.WriteString("```\n\n")
			}
			seen := map[string]bool{}
			for _, d := range found {
				if d.comment != "" && !seen[d.comment] {
					seen[d.comment] = true
					b.WriteString(d.comment + "\n\n")
				}
			}
			if spec.Extension != "" {
				fmt.Fprintf(&b, "Registered by the `%s` extension.\n\n", spec.Extension)
			}
			// One line per kind restriction, naming every target it holds on.
			var limits []string
			targets := map[string][]string{}
			for _, s := range e.specs {
				limit := strings.Join(s.Kinds, " or ")
				if _, ok := targets[limit]; !ok {
					limits = append(limits, limit)
				}
				targets[limit] = append(targets[limit], s.Target.String())
			}
			for _, limit := range limits {
				fmt.Fprintf(&b, "- On %s", strings.Join(targets[limit], " or "))
				if limit != "" {
					fmt.Fprintf(&b, ", only in %s schemas", limit)
				}
				b.WriteString(".\n")
			}
			if len(found) == 0 {
				for _, s := range e.specs {
					if len(s.Args) == 0 {
						continue
					}
					arg, err := compactJSON(s.Args)
					if err != nil {
						return nil, fmt.Errorf("decorator @%s: %w", e.name, err)
					}
					fmt.Fprintf(&b, "- Argument on %s: %s\n", s.Target, arg)
				}
			}
			if pkg == schemaPackage && e.name == "behavior" {
				b.WriteString("- Each behavior, its config and what it adds to a type: `superschematic catalog behaviors`.\n")
			}
			if len(spec.Packages) > 1 {
				fmt.Fprintf(&b, "- Also exported by %s.\n", codeList(spec.Packages[1:]))
			}
		}

		var wrappers []export
		for _, file := range wrapperFiles[pkg] {
			for _, d := range decls[pkg] {
				if d.file == file && (d.kind == "type" || strings.HasSuffix(d.kind, "class")) && !prohibited.name(d.name) {
					wrappers = append(wrappers, d)
				}
			}
		}
		if prohibited != nil {
			wrappers = usedWrappers(wrappers, reg)
		}
		if len(wrappers) > 0 {
			b.WriteString("\n### Type wrappers and bases\n")
			for _, d := range wrappers {
				fmt.Fprintf(&b, "\n```ts\n%s\n```\n", d.signature())
				if d.comment != "" {
					b.WriteString("\n" + d.comment + "\n")
				}
				printed[d.name] = true
				for _, name := range d.names() {
					refs[name] = true
				}
			}
		}

		types := slices.DeleteFunc(namedTypes(decls[pkg], refs, printed), func(d export) bool { return prohibited.name(d.name) })
		if len(types) > 0 {
			b.WriteString("\n### Types the declarations name\n")
			for _, d := range types {
				fmt.Fprintf(&b, "\n```ts\n%s\n```\n", d.signature())
				if d.comment != "" {
					b.WriteString("\n" + d.comment + "\n")
				}
			}
		}
	}
	return b.Bytes(), nil
}

// usedWrappers is wrappers under a capability profile: the type wrappers,
// the behaviors written as a field's type and the base classes, and of the
// other types of the wrapper files, which are the types of their
// arguments, only those one of these names. So a prohibited wrapper's
// config type goes with it.
func usedWrappers(wrappers []export, reg *registry.Registry) []export {
	byName := map[string]export{}
	for _, d := range wrappers {
		byName[d.name] = d
	}
	used := map[string]bool{}
	var visit func(d export)
	visit = func(d export) {
		if used[d.name] {
			return
		}
		used[d.name] = true
		for _, name := range d.names() {
			if helper, ok := byName[name]; ok {
				visit(helper)
			}
		}
	}
	for _, d := range wrappers {
		_, behavior := reg.Behavior(d.name)
		_, bundle := reg.Bundle(d.name)
		if reg.IsTypeWrapper(d.name) || behavior || bundle || strings.HasSuffix(d.kind, "class") {
			visit(d)
		}
	}
	return slices.DeleteFunc(wrappers, func(d export) bool { return !used[d.name] })
}

// declarationsOf is the declarations of name in the first of packages that
// exports it: its overloads when it has any, else its one declaration.
func declarationsOf(decls map[string][]export, packages []string, name string) []export {
	for _, pkg := range packages {
		var all, overloads []export
		for _, d := range decls[pkg] {
			if d.name != name || (d.kind != "function" && d.kind != "const") {
				continue
			}
			all = append(all, d)
			if d.overload {
				overloads = append(overloads, d)
			}
		}
		if len(overloads) > 0 {
			return overloads
		}
		if len(all) > 0 {
			return all[:1]
		}
	}
	return nil
}

// namedTypes is the package's exported types, interfaces and enums that
// refs names, and those their declarations name in turn, in file order,
// leaving out those printed holds.
func namedTypes(exports []export, refs, printed map[string]bool) []export {
	roots := slices.Sorted(maps.Keys(refs))
	include := closure(exports, roots)
	var out []export
	for _, d := range typeDecls(exports) {
		if include[d.name] && !printed[d.name] {
			out = append(out, d)
		}
	}
	return out
}

// typeDecls is the package's exported types, interfaces and enums, in file
// order, the last declaration of a name standing for it.
func typeDecls(exports []export) []export {
	last := map[string]int{}
	for i, d := range exports {
		if d.kind == "type" || d.kind == "interface" || d.kind == "enum" {
			last[d.name] = i
		}
	}
	var out []export
	for i, d := range exports {
		if j, ok := last[d.name]; ok && j == i {
			out = append(out, d)
		}
	}
	return out
}

// closure is the names of the package's types, interfaces and enums that
// roots names, and those their declarations name in turn.
func closure(exports []export, roots []string) map[string]bool {
	byName := map[string]export{}
	for _, d := range typeDecls(exports) {
		byName[d.name] = d
	}
	include := map[string]bool{}
	var visit func(name string)
	visit = func(name string) {
		d, ok := byName[name]
		if !ok || include[name] {
			return
		}
		include[name] = true
		for _, n := range d.names() {
			visit(n)
		}
	}
	for _, name := range roots {
		visit(name)
	}
	return include
}

func codeList(items []string) string {
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = "`" + s + "`"
	}
	return strings.Join(quoted, ", ")
}

// compactJSON is raw on one line as a code span, its fence widened when
// the JSON holds a backtick.
func compactJSON(raw json.RawMessage) (string, error) {
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		return "", err
	}
	if strings.Contains(b.String(), "`") {
		return "`` " + b.String() + " ``", nil
	}
	return "`" + b.String() + "`", nil
}
