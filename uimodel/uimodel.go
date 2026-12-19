// Package uimodel is the one reading of a schema a generated UI applies:
// how a field is labeled, which control a form gives it and what rules
// bound it, how a form holds an object type's fields (nested objects,
// rows, groups of an enum's members), the @display rules a record's
// components follow (its noun, its title, its summary, an amount's
// currency), and where a record holds the state of a formula field
// (#1319). It holds no UI library and writes no code: the Topcoat
// extension renders it as a Rust crate, and a Site's build as TypeScript
// (#699), so the two never read @display or a field's rules apart.
package uimodel

import ir "github.com/parable-work/superschematic/ir"

// Schemas is a service's schema and its dependencies', where a type a
// field names is declared. The first schema that declares a name holds
// it.
type Schemas []*ir.Schema

// ObjectType is the object type the schemas declare as name, or nil. A
// trait is none.
func (s Schemas) ObjectType(name string) *ir.TypeDef {
	for _, schema := range s {
		if typeDef := schema.Types[name]; typeDef != nil && !typeDef.IsTrait {
			return typeDef
		}
	}
	return nil
}

// Enum is the enum the schemas declare as name, or nil.
func (s Schemas) Enum(name string) *ir.EnumDef {
	for _, schema := range s {
		if enum := schema.Enums[name]; enum != nil {
			return enum
		}
	}
	return nil
}

// Scalar is the scalar the schemas declare as name, or nil.
func (s Schemas) Scalar(name string) *ir.ScalarDef {
	for _, schema := range s {
		if scalar := schema.Scalars[name]; scalar != nil {
			return scalar
		}
	}
	return nil
}

// Leaf is the JSON a single value of a type that is not an object, a
// list or a map is sent as.
type Leaf int

const (
	// LeafJSON is a value no other leaf holds: a union, any JSON value, a
	// JSON object or array scalar, or an object type's value read as a
	// leaf.
	LeafJSON Leaf = iota
	LeafString
	LeafInteger
	LeafNumber
	LeafBoolean
)

// Leaf is the JSON a value of a primitive, a scalar, an enum or a union
// named name is sent as: an enum is a string, and a scalar is the JSON
// Schema type it maps to, else its language primitive.
func (s Schemas) Leaf(name string) Leaf {
	switch name {
	case "string":
		return LeafString
	case "number":
		return LeafNumber
	case "boolean":
		return LeafBoolean
	}
	for _, schema := range s {
		if _, ok := schema.Enums[name]; ok {
			return LeafString
		}
		if scalar, ok := schema.Scalars[name]; ok {
			switch scalar.TypeMappings["json_schema"] {
			case "string":
				return LeafString
			case "integer":
				return LeafInteger
			case "number":
				return LeafNumber
			case "boolean":
				return LeafBoolean
			case "":
				switch scalar.LanguagePrimitive {
				case ir.LanguageString:
					return LeafString
				case ir.LanguageNumber:
					return LeafNumber
				case ir.LanguageBoolean:
					return LeafBoolean
				}
			}
			return LeafJSON
		}
	}
	return LeafJSON
}
