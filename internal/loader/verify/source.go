package verify

import (
	"fmt"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/behaviorops"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// checkSourceProjections runs the full @source structural verification on
// every projection in the schema. For each type V decorated @source(S):
//
//  1. S resolves to its flattened TypeDef: same-service targets resolve from
//     the schema itself, cross-service targets from Input.ExternalTypes (the
//     TypeScript frontend supplies these through compiler resolution).
//  2. A field of V that matches a field of S by name must be type-assignable
//     (hard error otherwise).
//  3. A field of V that matches nothing in S must be marked @virtual (hard
//     error otherwise), unless it is a relation's key: a field <r>Id where
//     S's field r is one Relation<U> reads r's foreign key (D61, amended).
//     A key holds one value of the type of U's id, a written RefersTo on it
//     names a type that is @source(U) or none, and with no RefersTo, two or
//     more of an API's types that are @source(U) draw a warning: the key
//     then refers to nothing (checkRelationKey). A @virtual field <r>Id
//     that does not hold one value of the type of U's id is no key, and is
//     a @virtual field like any other (isRelationKey).
//     A field marked @computed("<use>.<field>") is neither: it holds a
//     value a behavior use of S computes at a read (#812), and
//     checkComputed holds it to S's uses.
//     A field named _version that is not @virtual is neither: it reads the
//     row's version, which a @versioned or @optimistic S keeps in a column
//     no field of S declares (#1054), and checkRowVersion holds it to S.
//  4. Removal is silent: V omitting a field of S is the intended pattern.
//     The exception is opt-in: omitting a field S marks @sourceMustProject
//     draws a warning.
//  5. The derived SourceRef metadata (Virtual, OmittedFromSource) is
//     recomputed and recorded, so the IR generators see is exactly what
//     verification proved.
//
// The data formats have no compiler: a cross-service target outside
// Input.ExternalTypes is structurally unverifiable. When the document's
// imports block declares the target type, the recorded SourceRef stands as
// authored (it round-trips from a verified authoring) and the structural
// checks are skipped; an undeclared target is a hard error -- verification
// is never skipped silently.
//
// This is what makes the "no mirrors of a schema-defined shape" rule
// machine-checked rather than a review-time convention.
func checkSourceProjections(schema *ir.Schema, in Input, r *Result) {
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td.Source == nil {
			continue
		}
		if kind, _ := in.registry().Kind(string(schema.Kind)); kind.SourceProjectionRole == "" {
			r.typeError(td, "%s: @source projections are only allowed in API or General schemas (this service is kind %s)", td.Name, schema.Kind)
			continue
		}

		src, ok := resolveSourceType(schema, in, td.Source.Target)
		if !ok {
			if !importedTypeNames(schema)[td.Source.Target] {
				r.typeError(td, "%s: cannot resolve @source target %q", td.Name, td.Source.Target)
			}
			continue
		}

		sourceByName := make(map[string]*ir.FieldDef, len(src.Fields))
		for _, sf := range src.Fields {
			sourceByName[sf.Name] = sf
		}

		var virtual []string
		viewNames := make(map[string]bool, len(td.Fields))
		for _, f := range td.Fields {
			viewNames[f.Name] = true
			sf, onSource := sourceByName[f.Name]
			if f.Computed != "" {
				// A value a behavior of the table computes at a read
				// (#812): no column holds it.
				checkComputed(schema, in, td, src, f, onSource, r)
				continue
			}
			checkDecrypted(td, f, sf, onSource && !f.Virtual, r)
			if !onSource {
				if f.Name == sqlutil.VersionColumn && !f.Virtual {
					// The row's version (#1054): a @versioned or
					// @optimistic table keeps it in a column no field of
					// the class declares, and a view may read it.
					checkRowVersion(schema, in, td, src, f, r)
					continue
				}
				if behaviorops.IsExpandedCreateBehaviorsField(f, behaviorops.CreateBehaviorsType(src.Name)) {
					// Expanded create behavior parameters (#729): added by
					// behaviorops.ExpandCreateBehaviors to create body views.
					continue
				}
				if relation, ok := ir.RelationKey(src, f); ok && isRelationKey(schema, in, td, f, relation) {
					// The key reads the relation's foreign key; @virtual
					// still makes it a field the implementation fills.
					checkRelationKey(schema, in, td, f, relation, r)
					if f.Virtual {
						virtual = append(virtual, f.Name)
					}
					continue
				}
			}
			if f.Virtual {
				virtual = append(virtual, f.Name)
				continue
			}
			if !onSource {
				r.fieldError(td, f.Name, "%s.%s is not in source type %s and is not marked @virtual",
					td.Name, f.Name, td.Source.Target)
				continue
			}
			if link, ok := ir.ForeignKeyOf(src, f); ok {
				name, related := relatedOf(td, link)
				checkKeyReference(schema, in, td, f, keyReading{
					says:    fmt.Sprintf("%s.%s reads %s.%s", td.Name, f.Name, td.Source.Target, link.Name),
					what:    fmt.Sprintf("the field reads %s.%s, a ForeignKey to %s", td.Source.Target, link.Name, name),
					related: related,
				}, r)
			}
			if !typeRefsCompatible(schema, in, f.TypeRef, sf.TypeRef) {
				r.fieldError(td, f.Name, "%s.%s type %q is not assignable to source type %s.%s %q",
					td.Name, f.Name, typeRefString(f.TypeRef), td.Source.Target, sf.Name, typeRefString(sf.TypeRef))
			}
		}

		var omitted []string
		for _, sf := range src.Fields {
			if viewNames[sf.Name] {
				continue
			}
			omitted = append(omitted, sf.Name)
			if sf.SourceMustProject {
				r.warnOn(td.Name, td.Owner, "%s omits %s.%s, which is marked @sourceMustProject",
					td.Name, td.Source.Target, sf.Name)
			}
		}

		td.Source.Virtual = virtual
		td.Source.OmittedFromSource = omitted
	}
}

// rowVersionType is the type of a row's version, the BIGINT _version of a
// @versioned or @optimistic table.
const rowVersionType = "Generic.Int64"

// checkRowVersion holds a view's _version field to the row version of its
// source, src (#1054). A @versioned or @optimistic table keeps a version
// the database bumps on every update, in a column no field of the class
// declares, and its repositories fence a write on it. A view that lists
// _version reads that column, so a client that read a row holds the version
// to send back with its write (If-Match), and the write is refused when the
// row has moved on. The source must keep a version, and the field holds one
// Generic.Int64. A _version marked @virtual is a @virtual field like any
// other, which the implementation fills.
func checkRowVersion(schema *ir.Schema, in Input, view, src *ir.TypeDef, f *ir.FieldDef, r *Result) {
	_, table := behaviorsOf(schema, in, view.Source.Target, src)
	switch {
	case table == nil || (!table.Versioned && !table.Optimistic):
		r.errorOn(view.Name+"."+f.Name, view.Owner, "%s.%s reads a row's version, which a @versioned or @optimistic table keeps, and %s is neither; mark the table @optimistic, or leave the field out of the view",
			view.Name, f.Name, view.Source.Target)
	case f.TypeRef.Name != rowVersionType || f.TypeRef.IsArray || f.TypeRef.IsArrayOfArrays || f.TypeRef.IsMap:
		r.errorOn(view.Name+"."+f.Name, view.Owner, "%s.%s holds %s; the version of a row of %s is one %s",
			view.Name, f.Name, typeRefString(f.TypeRef), view.Source.Target, rowVersionType)
	}
}

// checkComputed holds a @computed field of a @source view to its source,
// src (#812): it names a use of src's behaviors by its member (its field,
// or the behavior's storage key for a use src implements) and a field of
// the use's behavior the core's read computes (registry.ComputedAtRead:
// Rollups' values, Dependencies' blocked, Comments' unread), which no
// column holds, so the field is no field of src, and neither @virtual nor
// @decrypted. Its type is one that holds what the behavior's field narrows
// to under the use's config (checkComputedType, #1008). A view of a type
// of another service reads the type's uses from the loaded dependency, or
// the API's database, when it has one.
func checkComputed(schema *ir.Schema, in Input, view, src *ir.TypeDef, f *ir.FieldDef, onSource bool, r *Result) {
	owner := view.Name + "." + f.Name
	use, field, _ := strings.Cut(f.Computed, ".")
	switch {
	case f.Virtual:
		r.errorOn(view.Name, view.Owner, "%s is @computed and @virtual: a behavior of %s fills a computed field, and the implementation a virtual one; mark it one of them", owner, view.Source.Target)
		return
	case f.Decrypted:
		r.errorOn(view.Name, view.Owner, "%s is @computed and @decrypted: a computed field reads no Encrypted<T> column", owner)
		return
	case onSource:
		r.errorOn(view.Name+"."+f.Name, view.Owner, "%s is @computed(%q), and %s has a field %s: a computed field holds a value no column holds; name it otherwise", owner, f.Computed, view.Source.Target, f.Name)
		return
	}
	declaring, table := behaviorsOf(schema, in, view.Source.Target, src)
	var members []string
	for _, ref := range table.TableBehaviors() {
		member := registry.BehaviorUseMember(ref)
		members = append(members, member)
		if member != use {
			continue
		}
		declaration, ok := in.registry().Behavior(ref.Name)
		if !ok {
			// verify.checkBehaviors names a behavior the registry lacks.
			return
		}
		var computed []string
		for _, declared := range declaration.Fields {
			if registry.ComputedAtRead(ref.Name, declared) {
				computed = append(computed, declared.Name)
				if declared.Name == field {
					checkComputedType(schema, declaring, view, table, f, ref, declaration, field, r)
					return
				}
			}
		}
		if len(computed) == 0 {
			r.errorOn(view.Name, view.Owner, "%s is @computed(%q), and %s computes no field at a read: a computed field holds one the behaviors' core computes as the caller, as Rollups' values, Dependencies' blocked or Comments' unread", owner, f.Computed, ref.Name)
			return
		}
		r.errorOn(view.Name, view.Owner, "%s is @computed(%q), and %s's %s, %s, computes no field %s at a read; it computes %s", owner, f.Computed, view.Source.Target, use, ref.Name, field, strings.Join(computed, ", "))
		return
	}
	if len(members) == 0 {
		r.errorOn(view.Name, view.Owner, "%s is @computed(%q), and %s composes no behavior: a computed field holds a value a behavior of its table computes at a read", owner, f.Computed, view.Source.Target)
		return
	}
	r.errorOn(view.Name, view.Owner, "%s is @computed(%q), and %s has no behavior use %s; its uses are %s", owner, f.Computed, view.Source.Target, use, strings.Join(members, ", "))
}

// behaviorsOf is the type whose behavior uses a view of target reads, and
// the schema that declares it: the type as its loaded dependency or the
// API's database declares it, which holds its behaviors, or src, the type
// the view's @source resolved to, whose schema is nil when it is another
// service's and neither is at hand.
func behaviorsOf(schema *ir.Schema, in Input, target string, src *ir.TypeDef) (*ir.Schema, *ir.TypeDef) {
	service, name := splitTarget(target)
	if service == "" || service == schema.Name {
		return schema, src
	}
	if dep := in.DependencySchemas[service]; dep != nil && dep.Types[name] != nil {
		return dep, dep.Types[name]
	}
	if in.Database != nil && in.Database.Name == service && in.Database.Types[name] != nil {
		return in.Database, in.Database.Types[name]
	}
	return nil, src
}

// checkDecrypted holds a view's field to its source's Encrypted<T> field
// (D85): a field that reads one carries its plaintext to every response
// the view is in, so it must say so with @decrypted, and @decrypted marks
// such a field alone. reads is a field that reads sf.
func checkDecrypted(view *ir.TypeDef, f, sf *ir.FieldDef, reads bool, r *Result) {
	encrypted := reads && sf != nil && sf.EncryptedAtRest
	switch {
	case encrypted && !f.Decrypted:
		r.errorOn(view.Name+"."+f.Name, view.Owner, "%s.%s reads %s.%s, which is Encrypted<T>: a response of %s would carry its plaintext. Leave the field out of the view, or mark it @decrypted to send it",
			view.Name, f.Name, view.Source.Target, sf.Name, view.Name)
	case f.Decrypted && !encrypted:
		r.errorOn(view.Name+"."+f.Name, view.Owner, "%s.%s is @decrypted, which marks a field that reads an Encrypted<T> field of %s, and it reads none", view.Name, f.Name, view.Source.Target)
	}
}

// relatedOf names the type a relation of view's @source relates to: by its
// name, and as a @source target qualified with the service of view's
// @source.
func relatedOf(view *ir.TypeDef, relation *ir.FieldDef) (name, target string) {
	service, _ := splitTarget(view.Source.Target)
	name = relation.TypeRef.Name
	if relation.Relation.Type != "" {
		name = relation.Relation.Type
	}
	name = unqualifiedName(name)
	if service == "" {
		return name, name
	}
	return name, service + "." + name
}

// isRelationKey reports whether key, which ir.RelationKey names the key of
// relation, is one (D61, amended). A field that is not @virtual is, and
// checkRelationKey holds it to the key's rules. A @virtual one is only
// when it holds one value of the type of the related type's id, or the
// related type is not at hand: a @virtual field of another type is a
// field the implementation fills, as any @virtual field is.
func isRelationKey(schema *ir.Schema, in Input, view *ir.TypeDef, key, relation *ir.FieldDef) bool {
	if !key.Virtual {
		return true
	}
	_, related := relatedOf(view, relation)
	target, _ := resolveSourceType(schema, in, related)
	return ir.RelationKeyFits(target, key)
}

// checkRelationKey holds a relation's key of the projection view to the
// rules of D61, amended: it is one value, of the type of the related type's
// id when that type is at hand (a cross-service one is at hand when the
// reader flattened it into Input.ExternalTypes). In an API, a RefersTo it
// writes names no type that is @source of another table, the schema's own
// or a dependency's, and with none, two or more types that are @source of
// the related type and that an operation lists (ir.ReferenceCandidates)
// draw a warning: ir.FieldReference then derives no reference, and the key
// is a plain value. Views of the table no operation lists, a
// @tableOperation's bodies say (D106), are not ones a key could name.
func checkRelationKey(schema *ir.Schema, in Input, view *ir.TypeDef, key, relation *ir.FieldDef, r *Result) {
	relatedName, related := relatedOf(view, relation)
	reads := fmt.Sprintf("%s.%s reads the key of %s.%s", view.Name, key.Name, view.Source.Target, relation.Name)
	if key.TypeRef.IsArray || key.TypeRef.IsMap {
		r.errorOn(view.Name, view.Owner, "%s, a Relation to %s; a key is one value, not a list or a map", reads, relatedName)
		return
	}
	if target, ok := resolveSourceType(schema, in, related); ok && !ir.RelationKeyFits(target, key) {
		id := ir.RelatedKeyField(target)
		r.errorOn(view.Name, view.Owner, "%s, a Relation to %s, whose id is %s, not %s", reads, relatedName, typeRefString(id.TypeRef), typeRefString(key.TypeRef))
		return
	}
	checkKeyReference(schema, in, view, key, keyReading{
		says:    reads,
		what:    fmt.Sprintf("the field reads the key of %s.%s, a Relation to %s", view.Source.Target, relation.Name, relatedName),
		related: related,
	}, r)
}

// keyReading is what a view's field reads of a table that a foreign key holds:
// says names both for a warning, what for an error, and related is the type
// the key names a row of, as a @source names it.
type keyReading struct {
	says, what, related string
}

// checkKeyReference holds what an API's field that reads a foreign key refers
// to: a RefersTo it writes, and with none, the one type it would refer to.
func checkKeyReference(schema *ir.Schema, in Input, view *ir.TypeDef, key *ir.FieldDef, reading keyReading, r *Result) {
	if schema.Kind != ir.SchemaKindAPI {
		return
	}
	reads, related := reading.says, reading.related
	if key.References != nil {
		if named, owner := referencedType(schema, in, key.References.Type); named != nil && named.Source != nil {
			if source := qualifiedTarget(owner, named.Source.Target); source != qualifiedTarget(schema, related) {
				r.errorOn(view.Name, view.Owner, "%s.%s: RefersTo names %s, which is @source(%s), but %s",
					view.Name, key.Name, key.References.Type, source, reading.what)
			}
		}
		return
	}
	candidates := ir.ReferenceCandidates(schema, in.DependencySchemas, related)
	if len(candidates) > 1 {
		names := make([]string, len(candidates))
		for i, c := range candidates {
			names[i] = c.Name
		}
		all := "all"
		if len(names) == 2 {
			all = "both"
		}
		r.warnOn(view.Name, view.Owner, "%s and refers to nothing: %s are %s @source(%s); name one with RefersTo", reads, joinAnd(names), all, related)
	}
}

// referencedType finds the type a RefersTo names as ir.ResolveReference
// finds it: the schema's own, else a dependency's, from
// Input.DependencySchemas, through the import that names it first
// (ir.LookupScopes). It returns the schema that declares it too; nil when
// none of them declares it.
func referencedType(schema *ir.Schema, in Input, name string) (*ir.TypeDef, *ir.Schema) {
	for _, scope := range ir.LookupScopes(schema, in.DependencySchemas, name) {
		if td := scope.Schema.Types[name]; td != nil {
			return td, scope.Schema
		}
	}
	return nil, nil
}

// qualifiedTarget writes a @source target of one of owner's types with its
// service: owner's own name for an unqualified one, as ir.SourcedBy
// compares them.
func qualifiedTarget(owner *ir.Schema, target string) string {
	if service, _ := splitTarget(target); service == "" {
		return owner.Name + "." + target
	}
	return target
}

// joinAnd writes names as "A", "A and B" or "A, B and C".
func joinAnd(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// resolveSourceType resolves a service-qualified @source target to its
// flattened TypeDef. Unqualified targets and targets qualified with the
// schema's own name resolve locally; anything else resolves through the
// reader-supplied externals.
func resolveSourceType(schema *ir.Schema, in Input, target string) (*ir.TypeDef, bool) {
	service, typeName := splitTarget(target)
	if service == "" || service == schema.Name {
		td, ok := schema.Types[typeName]
		return td, ok
	}
	td, ok := in.ExternalTypes[target]
	return td, ok
}

// splitTarget splits "service.Type" into its parts; an unqualified target
// returns an empty service.
func splitTarget(target string) (service, typeName string) {
	if i := strings.LastIndex(target, "."); i >= 0 {
		return target[:i], target[i+1:]
	}
	return "", target
}

// importedTypeNames collects the service-qualified type names the schema's
// imports blocks declare.
func importedTypeNames(schema *ir.Schema) map[string]bool {
	names := make(map[string]bool)
	for _, imp := range schema.Imports {
		service := serviceNameForPackage(imp.Package)
		for _, t := range imp.Types {
			names[service+"."+t] = true
		}
	}
	return names
}

// typeRefsCompatible is the assignability check between a projection field
// and its source field. Scalars and enums are nominal. Object references may
// either have the same name or be a local @source projection that reaches the
// source field's type. The latter permits an aggregate projection to replace
// Property[] with Perception[] without weakening the field-level source proof.
func typeRefsCompatible(schema *ir.Schema, in Input, view, source ir.TypeRef) bool {
	if view.IsArray != source.IsArray || view.IsArrayOfArrays != source.IsArrayOfArrays || view.IsMap != source.IsMap {
		return false
	}
	if unqualifiedName(view.Name) == unqualifiedName(source.Name) {
		return true
	}
	return sourceProjectionReaches(schema, in, view.Name, source.Name, map[string]bool{})
}

func sourceProjectionReaches(
	schema *ir.Schema,
	in Input,
	viewName string,
	sourceName string,
	visited map[string]bool,
) bool {
	if visited[viewName] {
		return false
	}
	visited[viewName] = true

	viewType, ok := resolveSourceType(schema, in, viewName)
	if !ok || viewType.Source == nil {
		return false
	}
	target := viewType.Source.Target
	if unqualifiedName(target) == unqualifiedName(sourceName) {
		return true
	}
	return sourceProjectionReaches(schema, in, target, sourceName, visited)
}

func unqualifiedName(name string) string {
	if i := strings.LastIndex(name, "."); i >= 0 {
		return name[i+1:]
	}
	return name
}

// typeRefString renders a TypeRef for messages: T, T[], T[][] or
// Map<string, T>.
func typeRefString(ref ir.TypeRef) string {
	s := ref.Name + strings.Repeat("[]", ref.ArrayDepth())
	if ref.IsMap {
		s = "Map<string, " + s + ">"
	}
	return s
}

// sortedTypeNames returns map keys in deterministic order.
func sortedTypeNames[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
