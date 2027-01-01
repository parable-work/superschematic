package verify

import (
	"strings"

	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	"github.com/parable-work/superschematic/internal/loader/behaviorops"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The scalars a computed value's schema names beside the IR's builtins: an
// integer's, a number's, and the one that holds any JSON value.
const (
	computedJSON    = "Generic.JSON"
	computedInt64   = "Generic.Int64"
	computedFloat64 = "Generic.Float64"
)

// checkComputedType holds a @computed field's declared type to the type
// the behavior's field narrows to under the use's config (#1008): the
// schema behaviortypes.Narrow gives the field, read as a
// @behaviorOperations set's view types it (behaviorops' typeOf).
//
//   - Generic.JSON holds any value, so it fits every field.
//   - A boolean is boolean, a string string, a number number or
//     Generic.Float64, and an integer Generic.Int64 or a number's type.
//   - A list is a list of what its items are, and an object of no named
//     member whose values are of one schema a Map of it.
//   - An object of named members is a type of the API's own with a field
//     per member and no other, each held to its member's schema; a field
//     of a member a read may leave out is optional.
//   - A value of more than one shape (Rollups' count, which is { over:
//     true } past its bound) is Generic.JSON alone.
//
// A field the read may leave out (Blueprint's children, until the row is
// stamped) is null in the view, so its field is optional or Generic.JSON.
// A field the narrowing gives no type, an extension's behavior's, is the
// author's to type. A config that does not narrow is the behaviors'
// check's to report (verify.checkBehaviors), and types nothing here.
func checkComputedType(schema, owner *ir.Schema, view, table *ir.TypeDef, f *ir.FieldDef, ref ir.BehaviorRef, declaration registry.Behavior, field string, r *Result) {
	if isComputedJSON(f.TypeRef) {
		return
	}
	use := registry.BehaviorUseMember(ref)
	target := behaviortypes.Target{Base: behaviorops.Base(table.Name, use), Document: owner, Instance: table}
	if owner != nil {
		target.Schema = owner.Name
	}
	narrowed, err := behaviortypes.Narrow(declaration, ref.Config, target)
	if err != nil {
		return
	}
	shape, ok := narrowed.Fields[field]
	if !ok {
		return
	}
	typer := &computedTyper{schema: schema, aliases: map[string]any{}}
	for _, alias := range narrowed.Aliases {
		typer.aliases[alias.Name] = alias.Schema
	}
	if typer.untyped(shape.Schema) {
		return
	}
	where := view.Name + "." + f.Name
	computes := view.Source.Target + "'s " + use + ", " + ref.Name + ", computes " + field
	if !typer.fits(shape.Schema, f.TypeRef, map[string]bool{}) {
		expected := typer.label(shape.Schema)
		if expected == computedJSON {
			r.errorOn(view.Name, view.Owner, "%s is @computed(%q) and declares %s, and %s as a value of more than one shape: declare it Generic.JSON, which holds any value (#1008)",
				where, f.Computed, typeRefString(f.TypeRef), computes)
			return
		}
		r.errorOn(view.Name, view.Owner, "%s is @computed(%q) and declares %s, and %s as %s: declare it %s, or Generic.JSON, which holds any value (#1008)",
			where, f.Computed, typeRefString(f.TypeRef), computes, expected, expected)
		return
	}
	if f.Required && (!shape.Present || typer.nullable(shape.Schema)) {
		r.errorOn(view.Name, view.Owner, "%s is @computed(%q) and is required, and %s on some reads alone: a read that leaves it out answers null, so declare the field optional (Nullable<%s>), or Generic.JSON (#1008)",
			where, f.Computed, computes, typeRefString(f.TypeRef))
	}
}

// isComputedJSON reports whether ref is Generic.JSON itself, which holds
// any value: a list or a map of it holds a list or a map alone.
func isComputedJSON(ref ir.TypeRef) bool {
	return ref.Name == computedJSON && !ref.IsArray && !ref.IsMap
}

// computedTyper compares the API's types to the nodes of one narrowed
// field's schema: schema is the API, whose own types a field may name, and
// aliases the narrowing's named schemas, by name, which a node {"$ts":
// name} refers to.
type computedTyper struct {
	schema  *ir.Schema
	aliases map[string]any
}

// resolve follows a node's reference to the alias it names. A node that
// is no schema, or names an alias the narrowing lacks, is nil: a value of
// no known shape.
func (c *computedTyper) resolve(node any) map[string]any {
	for range len(c.aliases) + 1 {
		s, ok := node.(map[string]any)
		if !ok {
			return nil
		}
		name, ok := s[behaviortypes.RefKey].(string)
		if !ok {
			return s
		}
		node = c.aliases[name]
	}
	return nil
}

// computedKeywords are the keywords that give a schema node a type.
var computedKeywords = []string{"type", "properties", "additionalProperties", "items", "enum", "const", "anyOf", "oneOf", "allOf", "not", "nullable", behaviortypes.RefKey, behaviortypes.ScalarKey}

// untyped reports whether node says nothing of its value's type: a schema
// of a description alone, which a behavior without a narrowing gives each
// field.
func (c *computedTyper) untyped(node any) bool {
	s, ok := node.(map[string]any)
	if !ok {
		return false
	}
	for _, keyword := range computedKeywords {
		if _, ok := s[keyword]; ok {
			return false
		}
	}
	return true
}

// kinds reads a node's type, a name or a list of names, without null, and
// whether it admits null.
func computedKinds(s map[string]any) (kinds []string, nullable bool) {
	if flag, ok := s["nullable"].(bool); ok && flag {
		nullable = true
	}
	switch t := s["type"].(type) {
	case string:
		if t == "null" {
			return nil, true
		}
		kinds = append(kinds, t)
	case []any:
		for _, each := range t {
			switch name, _ := each.(string); name {
			case "":
			case "null":
				nullable = true
			default:
				kinds = append(kinds, name)
			}
		}
	}
	return kinds, nullable
}

// nullable reports whether node admits null.
func (c *computedTyper) nullable(node any) bool {
	s := c.resolve(node)
	if s == nil {
		return false
	}
	_, nullable := computedKinds(s)
	return nullable
}

// kind is the one shape a node's values have: string, integer, number,
// boolean, array, object (named members), map (values of one schema), or
// "" for a value of more than one shape or of none the IR's types hold,
// which Generic.JSON alone holds.
func (c *computedTyper) kind(s map[string]any) string {
	if s == nil {
		return ""
	}
	for _, keyword := range []string{"anyOf", "oneOf", "allOf", "not", "const"} {
		if _, ok := s[keyword]; ok {
			return ""
		}
	}
	kinds, _ := computedKinds(s)
	if enum, ok := s["enum"].([]any); ok {
		for _, value := range enum {
			if _, text := value.(string); !text {
				return ""
			}
		}
		if len(kinds) > 1 || (len(kinds) == 1 && kinds[0] != "string") {
			return ""
		}
		return "string"
	}
	if len(kinds) == 0 {
		if _, ok := s["properties"]; !ok {
			return ""
		}
		kinds = []string{"object"}
	}
	if len(kinds) > 1 {
		return ""
	}
	switch kinds[0] {
	case "string", "integer", "number", "boolean", "array":
		return kinds[0]
	case "object":
		if properties, _ := s["properties"].(map[string]any); len(properties) > 0 {
			return "object"
		}
		if _, ok := s["additionalProperties"].(map[string]any); ok {
			return "map"
		}
	}
	return ""
}

// computedRequired are the members an object node requires.
func computedRequired(s map[string]any) map[string]bool {
	required := map[string]bool{}
	list, _ := s["required"].([]any)
	for _, each := range list {
		if name, ok := each.(string); ok {
			required[name] = true
		}
	}
	return required
}

// fits reports whether a field of the type ref holds every value of node.
// seen holds the API's types being compared, so a type that holds itself
// ends.
func (c *computedTyper) fits(node any, ref ir.TypeRef, seen map[string]bool) bool {
	if isComputedJSON(ref) || c.untyped(node) {
		return true
	}
	s := c.resolve(node)
	plain := !ref.IsArray && !ref.IsMap
	kind := c.kind(s)
	if scalar, ok := s[behaviortypes.ScalarKey].(string); ok && scalar != "" && plain && ref.Name == scalar {
		switch kind {
		case "string", "integer", "number", "boolean":
			return true
		}
	}
	switch kind {
	case "string":
		return plain && ref.Name == "string"
	case "integer":
		return plain && (ref.Name == computedInt64 || ref.Name == "number" || ref.Name == computedFloat64)
	case "number":
		return plain && (ref.Name == "number" || ref.Name == computedFloat64)
	case "boolean":
		return plain && ref.Name == "boolean"
	case "array":
		if !ref.IsArray || ref.IsMap {
			return false
		}
		elem := ref
		if elem.IsArrayOfArrays {
			elem.IsArrayOfArrays = false
		} else {
			elem.IsArray = false
		}
		return c.fits(s["items"], elem, seen)
	case "map":
		if !ref.IsMap {
			return false
		}
		value := ref
		value.IsMap = false
		return c.fits(s["additionalProperties"], value, seen)
	case "object":
		td := c.schema.Types[ref.Name]
		if !plain || td == nil {
			return false
		}
		if seen[td.Name] {
			return true
		}
		seen[td.Name] = true
		defer delete(seen, td.Name)
		properties, _ := s["properties"].(map[string]any)
		required := computedRequired(s)
		if len(td.Fields) != len(properties) {
			return false
		}
		for _, member := range td.Fields {
			property, ok := properties[member.Name]
			if !ok || !c.fits(property, member.TypeRef, seen) {
				return false
			}
			if member.Required && !isComputedJSON(member.TypeRef) && !c.untyped(property) && (!required[member.Name] || c.nullable(property)) {
				return false
			}
		}
		return true
	}
	return false
}

// label words the type a field of node's values declares, as a schema
// file writes it: boolean, Generic.Int64, string[], Map<string, number>,
// or the members of a type the API declares for an object.
func (c *computedTyper) label(node any) string {
	if c.untyped(node) {
		return "any type"
	}
	s := c.resolve(node)
	kind := c.kind(s)
	if scalar, ok := s[behaviortypes.ScalarKey].(string); ok && scalar != "" {
		switch kind {
		case "string", "integer", "number", "boolean":
			return scalar
		}
	}
	switch kind {
	case "string", "number", "boolean":
		return kind
	case "integer":
		return computedInt64
	case "array":
		if items := c.label(s["items"]); !strings.ContainsAny(items, " {") {
			return items + "[]"
		}
		return "a list of " + c.label(s["items"])
	case "map":
		return "Map<string, " + c.label(s["additionalProperties"]) + ">"
	case "object":
		properties, _ := s["properties"].(map[string]any)
		required := computedRequired(s)
		names := behaviortypes.SortedKeys(properties)
		members := make([]string, len(names))
		for i, name := range names {
			optional := ""
			if !required[name] || c.nullable(properties[name]) {
				optional = "?"
			}
			members[i] = name + optional + ": " + c.label(properties[name])
		}
		return "a type of the members { " + strings.Join(members, "; ") + " }"
	}
	return computedJSON
}
