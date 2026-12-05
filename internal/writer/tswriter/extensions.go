package tswriter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// importBinding identifies an imported symbol by its resolved module specifier
// and exported name, so emitter can reuse the same local binding for repeated
// uses and alias collisions across packages or with local declarations.
type importBinding struct {
	source string
	symbol string
}

// parseImportEntry splits an import specifier entry ("foo" or "foo as bar")
// into its exported name and local binding name.
func parseImportEntry(entry string) (exported, local string) {
	if orig, alias, ok := strings.Cut(entry, " as "); ok {
		return orig, alias
	}
	return entry, entry
}

// emitExtensionDecorators writes every extension decorator in exts for target,
// one per line at indent.
func (e *emitter) emitExtensionDecorators(indent string, exts map[string]json.RawMessage, target registry.DecoratorTarget, owner string) {
	for _, dec := range e.extensionDecorators(exts, target, owner) {
		fmt.Fprintf(&e.body, "%s@%s\n", indent, dec)
	}
}

// extensionDecorators renders every node-level extension decorator in exts for
// target as decorator expressions without leading "@", sorted by extension name
// and then decorator name. It fails closed when no registry is supplied, when
// an extension or decorator is unknown or disallowed on target/kind, when a
// marker decorator's value is not true, or when an argument's ClassRef names an
// undeclared or unimported class.
func (e *emitter) extensionDecorators(exts map[string]json.RawMessage, target registry.DecoratorTarget, owner string) []string {
	if len(exts) == 0 {
		return nil
	}
	extNames := slices.Sorted(maps.Keys(exts))
	if e.ctx.Registry == nil {
		e.failf("%s: extension data (%s) has no TypeScript authoring form without a registry", owner, strings.Join(extNames, ", "))
		return nil
	}

	registered := e.ctx.Registry.Extensions()
	var out []string
	for _, ext := range extNames {
		if ext == "" || !slices.Contains(registered, ext) {
			e.failf("%s: extension %q is not registered in this registry", owner, ext)
			continue
		}
		var decorators map[string]json.RawMessage
		if err := json.Unmarshal(exts[ext], &decorators); err != nil {
			e.failf("%s: extension %q: %v", owner, ext, err)
			continue
		}
		if decorators == nil {
			e.failf("%s: extension %q: expected a JSON object of decorator values", owner, ext)
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(decorators)) {
			spec, ok := e.ctx.Registry.Decorator(name, target)
			if !ok || spec.Extension != ext {
				e.failf("%s: extension %q has no decorator %q for %s", owner, ext, name, target)
				continue
			}
			if len(spec.Packages) == 0 {
				e.failf("%s: extension %q decorator %q has no authoring package", owner, ext, name)
				continue
			}
			if !identifierPattern.MatchString(spec.Name) {
				e.failf("%s: extension %q decorator %q is not a valid TypeScript identifier", owner, ext, name)
				continue
			}
			if e.doc.Kind != "" && !spec.AllowsKind(string(e.doc.Kind)) {
				e.failf("%s: %s", owner, spec.KindError(string(e.doc.Kind)))
				continue
			}

			raw := decorators[name]
			if spec.Args == nil {
				var flag bool
				if err := json.Unmarshal(raw, &flag); err != nil || !flag {
					e.failf("%s: extension %q decorator @%s takes no argument and requires value true", owner, ext, name)
					continue
				}
				ident := e.importExtensionDecorator(ext, spec.Packages[0], spec.Name)
				out = append(out, ident)
				continue
			}

			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			var value any
			if err := dec.Decode(&value); err != nil {
				e.failf("%s: extension %q decorator @%s: %v", owner, ext, name, err)
				continue
			}
			if len(bytes.TrimLeft(raw[dec.InputOffset():], " \t\r\n")) > 0 {
				e.failf("%s: extension %q decorator @%s: trailing data after JSON value", owner, ext, name)
				continue
			}
			argOwner := fmt.Sprintf("%s: @%s", owner, name)
			expr := e.extensionValueLiteral(value, argOwner)
			ident := e.importExtensionDecorator(ext, spec.Packages[0], spec.Name)
			out = append(out, fmt.Sprintf("%s(%s)", ident, expr))
		}
	}
	return out
}

// importExtensionDecorator records the import of an extension decorator from
// rawPkg and returns the local identifier to emit, using an alias via useAs
// when the bare name collides with a local declaration, core symbol, document
// import, or another package's imported identifier.
func (e *emitter) importExtensionDecorator(ext, rawPkg, name string) string {
	resolvedPkg := naming.Active().Specifier(rawPkg)
	binding := importBinding{source: resolvedPkg, symbol: name}
	if local, ok := e.extAliases[binding]; ok {
		return local
	}
	if !e.localNameTaken(name, binding) {
		e.importSymbol(resolvedPkg, name)
		e.extAliases[binding] = name
		return name
	}
	base := extAliasBase(ext, name)
	alias := base
	for i := 2; e.localNameTaken(alias, binding); i++ {
		alias = fmt.Sprintf("%s%d", base, i)
	}
	e.useAs(rawPkg, name, alias)
	e.extAliases[binding] = alias
	return alias
}

// localNameTaken reports whether candidate cannot be used as the local binding
// name for binding without colliding with a local declaration, a reserved core
// symbol, another imported symbol, or a document-level imported type or scalar
// namespace.
func (e *emitter) localNameTaken(candidate string, binding importBinding) bool {
	if e.declaresAny(candidate) {
		return true
	}
	if existing, ok := e.localNames[candidate]; ok && existing != binding {
		return true
	}
	if corePkg, ok := symbolPackages[candidate]; ok && naming.Active().Specifier(corePkg) != binding.source {
		return true
	}
	switch candidate {
	case "schemaDocs", "schemaIcon", "apiDocs", "apiIcon":
		return true
	}
	return e.reservedByDoc(candidate, binding)
}

// declaresAny reports whether the document or service declares any top-level
// class, enum, or union named name.
func (e *emitter) declaresAny(name string) bool {
	if e.declares(name) {
		return true
	}
	for _, set := range e.doc.OperationSets {
		if set != nil && set.Name == name {
			return true
		}
	}
	for _, job := range e.doc.Jobs {
		if job != nil && job.Name == name {
			return true
		}
	}
	for _, worker := range e.doc.Workers {
		if worker != nil && worker.Name == name {
			return true
		}
	}
	for _, deriver := range e.doc.Derivers {
		if deriver != nil && deriver.Name == name {
			return true
		}
	}
	for _, app := range e.doc.Apps {
		if app != nil && app.Name == name {
			return true
		}
	}
	for _, policy := range e.doc.ClassificationPolicies {
		if policy != nil && (policy.ClassName == name || (policy.ClassName == "" && policy.Name == name)) {
			return true
		}
	}
	for _, decl := range e.doc.MemoryStoreDeclarations {
		if decl != nil && decl.Name == name {
			return true
		}
	}
	return false
}

// reservedByDoc reports whether candidate matches a cross-service imported
// type (from another package) or a scalar namespace declared in this document.
func (e *emitter) reservedByDoc(candidate string, binding importBinding) bool {
	for _, imp := range e.doc.Imports {
		if imp.Package != binding.source && slices.Contains(imp.Types, candidate) {
			return true
		}
	}
	for scalar := range e.doc.Scalars {
		if ns, _, ok := strings.Cut(scalar, "."); ok && ns == candidate {
			return true
		}
	}
	return false
}

// extAliasBase builds a readable TypeScript identifier base for an aliased
// extension decorator, e.g. ("acme", "key") -> "acmeKey".
func extAliasBase(ext, name string) string {
	var b strings.Builder
	upperNext := false
	for _, r := range ext {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '$':
			if b.Len() == 0 && r >= '0' && r <= '9' {
				return name + "Ext"
			}
			if upperNext && r >= 'a' && r <= 'z' {
				r -= 'a' - 'A'
			}
			b.WriteRune(r)
			upperNext = false
		default:
			if b.Len() > 0 {
				upperNext = true
			}
		}
	}
	if b.Len() == 0 {
		return name + "Ext"
	}
	if name != "" && name[0] >= 'a' && name[0] <= 'z' {
		b.WriteByte(name[0] - ('a' - 'A'))
		b.WriteString(name[1:])
	} else {
		b.WriteString(name)
	}
	candidate := b.String()
	if !identifierPattern.MatchString(candidate) {
		return name + "Ext"
	}
	return candidate
}

// extensionValueLiteral renders a decoded JSON value (using json.Number) as a
// TypeScript expression. Any ir.ClassRef object ({"class": name}) anywhere in
// the value is rendered as the bare class identifier with its required import
// recorded rather than an object literal, because tsreader rejects
// { class: "..." } in decorator arguments.
func (e *emitter) extensionValueLiteral(value any, owner string) string {
	if ref, ok := ir.AsClassRef(value); ok {
		return e.resolveClassRef(ref.Class, owner)
	}
	switch v := value.(type) {
	case map[string]any:
		if len(v) == 0 {
			return "{}"
		}
		keys := slices.Sorted(maps.Keys(v))
		parts := make([]string, len(keys))
		for i, key := range keys {
			parts[i] = propertyName(key) + ": " + e.extensionValueLiteral(v[key], owner)
		}
		return "{ " + strings.Join(parts, ", ") + " }"
	case []any:
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = e.extensionValueLiteral(item, owner)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case string:
		return quote(v)
	case json.Number:
		return v.String()
	case float64:
		return formatFloat(v)
	case bool:
		return strconv.FormatBool(v)
	case nil:
		return "null"
	default:
		e.failf("%s: unsupported JSON value %T", owner, value)
		return "null"
	}
}

// resolveClassRef resolves a ClassRef's class name to a bare TypeScript
// identifier, recording a sibling relative import or a cross-service package
// import when needed. It fails closed when the class is neither local nor
// covered by DefLocations or doc.Imports.
func (e *emitter) resolveClassRef(name, owner string) string {
	if !identifierPattern.MatchString(name) {
		e.failf("%s: class reference %q is not a valid TypeScript identifier", owner, name)
		return name
	}
	if _, local := e.doc.Types[name]; local {
		return name
	}
	if base, ok := e.ctx.DefLocations[name]; ok && base != e.ctx.Base {
		if _, isEnum := e.ctx.Enums[name]; !isEnum {
			e.recordHeritageImports(name)
			return name
		}
	}
	for _, imp := range e.doc.Imports {
		if slices.Contains(imp.Types, name) {
			e.importSymbol(imp.Package, name)
			return name
		}
	}
	e.failf("%s: class reference %q is neither declared in this service nor covered by the document's imports", owner, name)
	return name
}

// extensionClassRefs returns the class names referenced by ir.ClassRef objects
// anywhere inside def's type-level and non-inherited, non-behavior-owned
// field-level extension slots.
func extensionClassRefs(def *ir.TypeDef) []string {
	var refs []string
	collectSlotClassRefs(def.Extensions, &refs)
	for _, fd := range def.Fields {
		if fd != nil && fd.InheritedFrom == "" && !fd.Owned() {
			collectSlotClassRefs(fd.Extensions, &refs)
		}
	}
	return refs
}

func collectSlotClassRefs(exts map[string]json.RawMessage, out *[]string) {
	for _, ext := range slices.Sorted(maps.Keys(exts)) {
		var decorators map[string]any
		if err := json.Unmarshal(exts[ext], &decorators); err != nil {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(decorators)) {
			collectValueClassRefs(decorators[name], out)
		}
	}
}

func collectValueClassRefs(v any, out *[]string) {
	if ref, ok := ir.AsClassRef(v); ok {
		if ref.Class != "" {
			*out = append(*out, ref.Class)
		}
		return
	}
	switch v := v.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			collectValueClassRefs(v[key], out)
		}
	case []any:
		for _, item := range v {
			collectValueClassRefs(item, out)
		}
	}
}
