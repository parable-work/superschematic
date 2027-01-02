package tswriter

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// languagePrimitives are the host-language keywords usable directly.
var languagePrimitives = map[string]bool{"string": true, "number": true, "boolean": true}

// renderTypeName resolves a TypeRef base name into a TypeScript type
// expression, recording whatever import it needs: a superscalar namespace, a
// cross-service named import, a sibling-file relative import, or nothing for
// local and primitive names.
func (e *emitter) renderTypeName(name, owner string) string {
	if languagePrimitives[name] {
		return name
	}

	if _, ok := e.doc.Scalars[name]; ok {
		return e.renderScalar(name, owner)
	}

	if i := strings.LastIndex(name, "."); i >= 0 {
		service, local := name[:i], name[i+1:]
		for _, imp := range e.doc.Imports {
			if serviceNameForPackage(imp.Package) != service {
				continue
			}
			for _, t := range imp.Types {
				if t == local {
					e.importSymbol(imp.Package, local)
					return local
				}
			}
		}
		// Not a declared cross-service import: assume a superscalar brand the
		// document does not redeclare (single-file conversions reference
		// scalars declared in sibling files).
		return e.renderScalar(name, owner)
	}

	if _, local := e.doc.Types[name]; local {
		return name
	}
	if _, local := e.doc.Enums[name]; local {
		return name
	}
	if base, ok := e.ctx.DefLocations[name]; ok && base != e.ctx.Base {
		e.importRelative(relativeModule(e.ctx.Base, base), name)
		return name
	}
	// An enum of a dependency, which a field names as the dependency does.
	for _, imp := range e.doc.Imports {
		if slices.Contains(imp.Types, name) {
			e.importSymbol(imp.Package, name)
			break
		}
	}
	return name
}

// renderScalar emits a namespaced scalar reference, importing its namespace
// from the package that exports it (scalarPackage).
func (e *emitter) renderScalar(name, owner string) string {
	i := strings.Index(name, ".")
	if i <= 0 {
		e.failf("%s: scalar %q is not namespaced; TypeScript schemas can only reference %s scalars", owner, name, naming.Active().ScalarNpmPackage)
		return name
	}
	namespace := name[:i]
	pkg := e.scalarPackage(name, namespace, owner)
	if !e.declares(namespace) {
		e.importSymbol(pkg, namespace)
		return name
	}
	// A class of the schema shares the namespace's name, as a @party table
	// named Contact does (D157): the namespace is imported under an alias,
	// which the reader knows it by.
	alias := namespace + "Scalars"
	for n := 2; e.declares(alias); n++ {
		alias = fmt.Sprintf("%sScalars%d", namespace, n)
	}
	e.importSymbol(pkg, namespace+" as "+alias)
	return alias + name[i:]
}

// scalarPackage returns the npm package a scalar's namespace is imported
// from: the one the scalar catalog names for the namespace
// (registry.NpmPackageCatalog), as an extension names the package its
// brands live in, else the scalar library's. The writer has no options
// path, so the library's name is the process-wide value the CLI set
// (naming.Active). The library exports the core table's scalars and no
// other, so a scalar outside it, in a namespace the catalog names no
// package for, fails: an import from the library would not load.
func (e *emitter) scalarPackage(name, namespace, owner string) string {
	if pkg, ok := registry.NpmPackageOf(e.ctx.Scalars, namespace); ok {
		return pkg
	}
	scalarPkg := naming.Active().ScalarNpmPackage
	if _, core := registry.CoreScalars().Scalar(name); !core {
		e.failf("%s: scalar %s is not one of %s's, and the scalar catalog names no npm package for its namespace %s; the extension that defines it names one with registry.ScalarCatalogWithNpmPackages", owner, name, scalarPkg, namespace)
	}
	return scalarPkg
}

// serviceNameForPackage derives the schema service name from a package name:
// the scope prefix is stripped ("@schemas/web-db" -> "web-db").
func serviceNameForPackage(pkg string) string {
	if i := strings.LastIndex(pkg, "/"); i >= 0 {
		return pkg[i+1:]
	}
	return pkg
}

// relativeModule computes the relative import specifier from one
// extension-free schema base to another (both slash paths).
func relativeModule(from, to string) string {
	fromParts := strings.Split(from, "/")
	toParts := strings.Split(to, "/")
	common := 0
	for common < len(fromParts)-1 && common < len(toParts)-1 && fromParts[common] == toParts[common] {
		common++
	}
	var b strings.Builder
	ups := len(fromParts) - 1 - common
	if ups == 0 {
		b.WriteString("./")
	}
	for range ups {
		b.WriteString("../")
	}
	b.WriteString(strings.Join(toParts[common:], "/"))
	return b.String()
}

// fieldKind classifies which FieldDef surface is being rendered, since the
// legal decorator metadata differs per surface.
type fieldKind int

const (
	structField fieldKind = iota
	aliasField
	operationField
)

// fieldTypeExpr renders a field's full type expression: the base reference
// wrapped in the @superschematic generic forms its IR metadata encodes. The wrapper
// nesting order keeps Default innermost (its value argument must extend the
// unwrapped base type) and Nullable outermost.
func (e *emitter) fieldTypeExpr(fd *ir.FieldDef, owner string, kind fieldKind) string {
	if fd.TypeRef.IsMap {
		e.failf("%s: map-typed fields have no TypeScript authoring form", owner)
		return "never"
	}
	if fd.RequiredNull {
		// RequiredNull (D130) has no value type and takes no wrapper.
		return e.use("RequiredNull")
	}

	var expr string
	if fd.RichText == nil {
		expr = e.refersTo(e.renderTypeName(fd.TypeRef.Name, owner), fd.References, owner)
	}
	if fd.FileUpload != nil {
		// FileUpload<C> (D81) is the string field it marks.
		if fd.TypeRef != (ir.TypeRef{Name: "string"}) {
			e.failf("%s: a FileUpload on a field that is not a single string has no TypeScript authoring form", owner)
		}
		expr = e.fileUploadExpr(fd.FileUpload)
	}
	if fd.RichText != nil {
		// RichText<{ blocks }> (#1348) is the JSON field it marks.
		if fd.TypeRef != (ir.TypeRef{Name: ir.RichTextScalarName}) {
			e.failf("%s: a richText field whose type is not a single %s has no TypeScript authoring form", owner, ir.RichTextScalarName)
		}
		expr = e.use("RichText")
		if len(fd.RichText.Blocks) > 0 {
			blocks := make([]string, len(fd.RichText.Blocks))
			for i, name := range fd.RichText.Blocks {
				blocks[i] = e.renderTypeName(name, owner)
			}
			expr += "<{ blocks: [" + strings.Join(blocks, ", ") + "] }>"
		}
	}

	// A list's one default is the empty list, which wraps the list, not its
	// element: Default<T[], "[]">. A relation's default wraps Relation<T, ...>.
	emptyList := fd.Default != nil && fd.TypeRef.IsArray && *fd.Default == "[]"
	if fd.Default != nil && !emptyList && fd.Relation == nil {
		expr = fmt.Sprintf("%s<%s, %s>", e.use("Default"), expr, e.defaultLiteral(fd, owner))
	}
	if cfg := e.validateConfigExpr(fd, owner); cfg != "" {
		expr = fmt.Sprintf("%s<%s, %s>", e.use("Validate"), expr, cfg)
	}
	switch {
	case fd.EncryptedAtRest:
		// Encrypted<T> implies Secret<T> (D85). The name is @superschematic/db's;
		// @superschematic/api's Encrypted, an operation set's base, never
		// meets it in one file.
		e.importSymbol(naming.Active().Specifier("@superschematic/db"), "Encrypted")
		expr = fmt.Sprintf("Encrypted<%s>", expr)
	case fd.Secret:
		expr = fmt.Sprintf("%s<%s>", e.use("Secret"), expr)
	}
	if fd.Runtime {
		expr = fmt.Sprintf("%s<%s>", e.use("Runtime"), expr)
	}

	wrapsArray := false
	if fd.JsonField {
		expr = fmt.Sprintf("%s<%s>", e.use("JsonField"), expr)
	}
	switch {
	case fd.Relation != nil:
		if fd.Relation.Field != "" {
			e.failf("%s: an explicit relation foreign-key field has no TypeScript authoring form", owner)
		}
		options := linkOptions(fd.Relation)
		switch {
		case fd.IsForeignKey():
			target := e.renderTypeName(fd.Relation.Type, owner)
			if options == "" {
				e.failf("%s: a plain ID with a relation says what a delete of the %s does, and this one has no onDelete", owner, fd.Relation.Type)
			}
			expr = fmt.Sprintf("%s<%s, %s, %s>", e.use("ForeignKey"), expr, target, options)
		case options != "":
			expr = fmt.Sprintf("%s<%s, %s>", e.use("Relation"), expr, options)
		default:
			expr = fmt.Sprintf("%s<%s>", e.use("Relation"), expr)
		}
		if fd.Default != nil && !emptyList {
			expr = fmt.Sprintf("%s<%s, %s>", e.use("Default"), expr, e.relationDefaultLiteral(fd))
		}
	case fd.HasMany && fd.ManyToMany:
		e.failf("%s: a field cannot be both hasMany and manyToMany", owner)
	case fd.HasMany:
		expr = fmt.Sprintf("%s<%s>", e.use("HasMany"), expr)
		wrapsArray = true
	case fd.ManyToMany:
		expr = fmt.Sprintf("%s<%s>", e.use("ManyToMany"), expr)
		wrapsArray = true
	}
	switch {
	case !wrapsArray:
		expr += arraySuffix(fd.TypeRef)
		if emptyList {
			expr = fmt.Sprintf("%s<%s, %s>", e.use("Default"), expr, quote("[]"))
		}
	case emptyList:
		e.failf("%s: an empty-list default on a hasMany or manyToMany field has no TypeScript authoring form", owner)
	case fd.TypeRef.IsArray:
		// HasMany<T> / ManyToMany<T> already denote T[].
		expr += strings.Repeat("[]", fd.TypeRef.ArrayDepth()-1)
	default:
		e.failf("%s: hasMany/manyToMany fields must have an array type reference", owner)
	}

	if fd.AutoGenerated {
		if fd.UUIDVersion != 0 {
			expr = fmt.Sprintf("%s, { version: %d }", expr, fd.UUIDVersion)
		}
		expr = fmt.Sprintf("%s<%s>", e.use("AutoGenerate"), expr)
	}
	if fd.Encrypted {
		expr = fmt.Sprintf("%s<%s>", e.use("EncryptedField"), expr)
	}
	if !fd.Required && kind != aliasField {
		expr = fmt.Sprintf("%s<%s>", e.use("Nullable"), expr)
	}
	return expr
}

// argumentTypeExpr renders an operation argument's type expression. item
// is the operation's item type, as the TypeScript form names it, which a
// sort argument names as SortBy's Item.
func (e *emitter) argumentTypeExpr(arg *ir.ArgumentDef, item string, paged bool, owner string) string {
	if arg.Sort != nil {
		return e.sortByExpr(arg, item, paged, owner)
	}
	if arg.TypeRef.IsMap {
		e.failf("%s: map-typed arguments have no TypeScript authoring form", owner)
		return "never"
	}
	expr := e.refersTo(e.renderTypeName(arg.TypeRef.Name, owner), arg.References, owner)
	if arg.Default != nil {
		fd := &ir.FieldDef{TypeRef: arg.TypeRef, Default: arg.Default}
		expr = fmt.Sprintf("%s<%s, %s>", e.use("Default"), expr, e.defaultLiteral(fd, owner))
	}
	if cfg := e.validateConfigExpr(&ir.FieldDef{
		TypeRef:    arg.TypeRef,
		ValueRules: arg.ValueRules,
	}, owner); cfg != "" {
		expr = fmt.Sprintf("%s<%s, %s>", e.use("Validate"), expr, cfg)
	}
	expr += arraySuffix(arg.TypeRef)
	if arg.Search {
		// SearchQuery<T> is QueryParam<Nullable<T>> that marks the search.
		if !arg.IsQuery || arg.Required || arg.Encrypted {
			e.failf("%s: a search argument that is not an optional query parameter has no TypeScript authoring form", owner)
		}
		return fmt.Sprintf("%s<%s>", e.use("SearchQuery"), expr)
	}
	if arg.Encrypted {
		expr = fmt.Sprintf("%s<%s>", e.use("EncryptedField"), expr)
	}
	if !arg.Required {
		expr = fmt.Sprintf("%s<%s>", e.use("Nullable"), expr)
	}
	if arg.IsQuery {
		expr = fmt.Sprintf("%s<%s>", e.use("QueryParam"), expr)
	}
	return expr
}

// sortByExpr renders a sort argument as SortBy<Item, ["placedAt", ...]>
// (D60, amended), optionally wrapped in Default<..., "..."> for an unpaged
// list with a default sort. SortBy is QueryParam<Nullable<string>> that names
// its fields, so a sort that is not an optional text query parameter, or one
// with anything else the form cannot write on it, has no TypeScript authoring
// form.
func (e *emitter) sortByExpr(arg *ir.ArgumentDef, item string, paged bool, owner string) string {
	if !arg.IsQuery || arg.Required || arg.Encrypted {
		e.failf("%s: a sort argument that is not an optional query parameter has no TypeScript authoring form", owner)
	}
	if arg.TypeRef != (ir.TypeRef{Name: "string"}) || (paged && arg.Default != nil) || arg.References != nil || arg.Search ||
		arg.Any() {
		e.failf("%s: a sort argument is SortBy's text alone; one of another type, or with a default, a reference, a search or a rule, has no TypeScript authoring form", owner)
	}
	fields := make([]string, len(arg.Sort))
	for i, field := range arg.Sort {
		fields[i] = quote(field)
	}
	expr := fmt.Sprintf("%s<%s, [%s]>", e.use("SortBy"), item, strings.Join(fields, ", "))
	if arg.Default != nil {
		expr = fmt.Sprintf("%s<%s, %s>", e.use("Default"), expr, quote(*arg.Default))
	}
	return expr
}

// refersTo wraps a value's base type in RefersTo<T, Target, C> (D61), with
// only the config members the reference writes, or returns it as it is.
// A list refers element by element, so the wrapper sits on the base and
// the list suffix goes outside it.
func (e *emitter) refersTo(base string, ref *ir.ReferenceDef, owner string) string {
	if ref == nil {
		return base
	}
	var config []string
	for _, member := range []struct{ key, value string }{
		{"options", ref.Options}, {"value", ref.Value}, {"label", ref.Label},
	} {
		if member.value != "" {
			config = append(config, member.key+": "+quote(member.value))
		}
	}
	target := e.renderTypeName(ref.Type, owner)
	if len(config) == 0 {
		return fmt.Sprintf("%s<%s, %s>", e.use("RefersTo"), base, target)
	}
	return fmt.Sprintf("%s<%s, %s, { %s }>", e.use("RefersTo"), base, target, strings.Join(config, ", "))
}

// arraySuffix renders a reference's list depth: "" for T, "[]" for T[] and
// "[][]" for T[][].
func arraySuffix(ref ir.TypeRef) string {
	return strings.Repeat("[]", ref.ArrayDepth())
}

// defaultLiteral renders the V in Default<T, V>. The literal form follows
// the base type: enum members render as member references, number and
// boolean primitives as bare literals, strings as string literals. Scalar
// and object bases cannot satisfy Default's V extends T constraint with a
// literal, so they are not expressible.
func (e *emitter) defaultLiteral(fd *ir.FieldDef, owner string) string {
	value := *fd.Default
	base := fd.TypeRef.Name

	if e.lookupEnum(base) != nil {
		return e.enumMember(base, value, owner, "default")
	}

	switch base {
	case "number":
		if _, err := strconv.ParseFloat(value, 64); err != nil {
			e.failf("%s: default %q is not a numeric literal", owner, value)
		}
		return value
	case "boolean":
		if value != "true" && value != "false" {
			e.failf("%s: default %q is not a boolean literal", owner, value)
		}
		return value
	case "string":
		return quote(value)
	}
	// "now" on a date or time is the time of the insert (D88).
	if !fd.TypeRef.IsArray && !fd.TypeRef.IsMap && codegen.IsDefaultNow(base, fd.Default, e.doc.Scalars[base]) {
		return quote(value)
	}

	e.failf("%s: a default on type %q has no TypeScript authoring form (Default's value must be a literal of the base type)", owner, base)
	return quote(value)
}

// enumMember renders the member of the enum named base that value serializes
// to, as a reference: Kind.Album. role names what holds it, for a refusal.
func (e *emitter) enumMember(base, value, owner, role string) string {
	if enum := e.lookupEnum(base); enum != nil {
		if member := enum.MemberSerializedAs(value); member != nil {
			return base + "." + member.Name
		}
	}
	e.failf("%s: %s %q is not a member of enum %s", owner, role, value, base)
	return quote(value)
}

// linkOptions renders the config object of a Relation or a ForeignKey, or ""
// for a link that says nothing beyond its target.
func linkOptions(link *ir.RelationDef) string {
	var options []string
	if link.OnDelete != "" {
		options = append(options, "onDelete: "+quote(link.OnDelete))
	}
	if link.Value != "" {
		options = append(options, "value: "+quote(link.Value))
	}
	if link.Within != nil {
		pairs := make([]string, 0, len(link.Within))
		for _, mine := range link.Partners() {
			pairs = append(pairs, mine+": "+quote(link.Within[mine]))
		}
		options = append(options, "within: { "+strings.Join(pairs, ", ")+" }")
	}
	if len(options) == 0 {
		return ""
	}
	return "{ " + strings.Join(options, ", ") + " }"
}

// relationDefaultLiteral renders the V in Default<Relation<T, ...>, V> and in
// Default<ForeignKey<T, ...>, V>: bare numeric literal when the ID, the target
// table's key field for a relation, is numeric and V parses as a number,
// otherwise a quoted string literal (UUID or text key).
func (e *emitter) relationDefaultLiteral(fd *ir.FieldDef) string {
	value := *fd.Default
	held := fd
	if !fd.IsForeignKey() {
		held = sqlutil.KeyFieldOf(e.doc.Types[fd.TypeRef.Name])
	}
	if held != nil {
		switch held.TypeRef.Name {
		case "number", "int", "float", "Generic.Int64", "Generic.Float64":
			if _, err := strconv.ParseFloat(value, 64); err == nil {
				return value
			}
		}
	}
	return quote(value)
}

// lookupEnum resolves an enum by name from the document or the service-level
// context.
func (e *emitter) lookupEnum(name string) *ir.EnumDef {
	if def, ok := e.doc.Enums[name]; ok {
		return def
	}
	if def, ok := e.ctx.Enums[name]; ok {
		return def
	}
	return nil
}

// validateConfigExpr renders the C in Validate<T, C> from the FieldDef
// validation metadata, or "" when the field carries none.
func (e *emitter) validateConfigExpr(fd *ir.FieldDef, owner string) string {
	var parts []string
	add := func(key, value string) {
		parts = append(parts, key+": "+value)
	}
	if fd.ValidateMin != nil {
		add("min", formatFloat(*fd.ValidateMin))
	}
	if fd.ValidateMax != nil {
		add("max", formatFloat(*fd.ValidateMax))
	}
	if fd.ValidateUploadMaxBytes != nil {
		add("uploadMaxBytes", strconv.FormatInt(*fd.ValidateUploadMaxBytes, 10))
	}
	if fd.ValidateMinLength != nil {
		add("minLength", strconv.Itoa(*fd.ValidateMinLength))
	}
	if fd.ValidateMaxLength != nil {
		add("maxLength", strconv.Itoa(*fd.ValidateMaxLength))
	}
	if fd.ValidateListMin != nil {
		add("listMin", strconv.Itoa(*fd.ValidateListMin))
	}
	if fd.ValidateListMax != nil {
		add("listMax", strconv.Itoa(*fd.ValidateListMax))
	}
	if fd.ValidatePattern != "" {
		add("pattern", quote(fd.ValidatePattern))
	}
	if fd.ValidatePrecision != nil {
		add("precision", strconv.Itoa(*fd.ValidatePrecision))
	}
	if fd.ValidateScale != nil {
		add("scale", strconv.Itoa(*fd.ValidateScale))
	}
	if fd.ValidateDimensions != nil {
		add("dimensions", strconv.Itoa(*fd.ValidateDimensions))
	}
	if fd.HasIn() {
		members := make([]string, len(fd.ValidateIn))
		for i, value := range fd.ValidateIn {
			members[i] = e.enumMember(fd.TypeRef.Name, value, owner, "in")
		}
		add("in", "["+strings.Join(members, ", ")+"]")
	}
	if len(parts) == 0 {
		return ""
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}
