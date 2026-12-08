package apigen

import (
	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// The defaults of an operation's input type (#1055). A decoder fills a
// field's Default<T, V> in a document that leaves its key out, so a caller
// may leave such a field out of a request, and an SDK that checks an input
// before it sends it checks the input as the server reads it, with its
// defaults filled in.

// inputDefaults reads the defaults of the input type named name: defaulted
// are its required fields a decoder fills from the schema's default, in
// field order, and fills says whether a decoder fills any default in a
// value of the type, one of its own fields' or one of a value it holds.
func (m *typeMapper) inputDefaults(name string) (defaulted []string, fills bool) {
	typeDef, ok := m.findTypeDef(name)
	if !ok {
		return nil, false
	}
	for _, field := range typeDef.Fields {
		if field.Required && m.decodesDefault(field) {
			defaulted = append(defaulted, field.Name)
		}
	}
	return defaulted, m.holdsDefault(name, map[string]bool{})
}

// holdsDefault reports whether a decoder fills a default in a value of the
// type or union named name: a field of the type declares one, or a value
// its fields hold does, in a list or a map as alone. seen holds the names
// a chain of fields already passed, since a chain may loop.
func (m *typeMapper) holdsDefault(name string, seen map[string]bool) bool {
	if seen[name] {
		return false
	}
	seen[name] = true
	if typeDef, ok := m.findTypeDef(name); ok {
		for _, field := range typeDef.Fields {
			if m.decodesDefault(field) || m.holdsDefault(field.TypeRef.Name, seen) {
				return true
			}
		}
		return false
	}
	for _, scope := range ir.LookupScopes(m.schema, m.dependencies, name) {
		union, ok := scope.Schema.Unions[name]
		if !ok {
			continue
		}
		for _, member := range union.Types {
			if m.holdsDefault(member, seen) {
				return true
			}
		}
		return false
	}
	return false
}

// decodesDefault reports whether the decoders fill field's Default<T, V>:
// a default with a literal (codegen.ClassifyDefault), read from the IR.
func (m *typeMapper) decodesDefault(field *ir.FieldDef) bool {
	if field.Default == nil {
		return false
	}
	name := field.TypeRef.Name
	info := codegen.FieldInfo{
		Name:     field.Name,
		Type:     name,
		Required: field.Required,
		IsArray:  field.TypeRef.IsArray,
		IsMap:    field.TypeRef.IsMap,
		Default:  field.Default,
	}
	if scalarDef, ok := m.findScalarDef(name); ok {
		info.IsScalar = true
		info.ScalarInfo = &codegen.ScalarInfo{
			Name:      name,
			Primitive: scalarDef.LanguagePrimitive,
			Traits:    codegen.BuildScalarTraits(scalarDef, codegen.BuildScalarTokens(name), ""),
		}
	}
	isEnum := func(typeName string) bool {
		for _, scope := range ir.LookupScopes(m.schema, m.dependencies, typeName) {
			if _, ok := scope.Schema.Enums[typeName]; ok {
				return true
			}
		}
		return false
	}
	for _, scope := range ir.LookupScopes(m.schema, m.dependencies, name) {
		if _, ok := scope.Schema.Unions[name]; ok {
			info.IsUnion = true
		}
	}
	return codegen.ClassifyDefault(info, isEnum) != codegen.DefaultLiteralUnknown
}
