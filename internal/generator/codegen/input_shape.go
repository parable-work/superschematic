package codegen

import (
	"sort"

	ir "github.com/parable-work/superschematic/ir"
)

// InputShape describes the reachable object and union graph of a @webhook
// input type for recursive unknown-field stripping (D87).
//
// Types and Unions are stored as flat, name-keyed tables rather than an
// inlined tree so cyclic type graphs (self-referential or mutually recursive
// types) terminate at codegen time without infinite recursion and shared
// subgraphs are emitted once.
type InputShape struct {
	Root   string
	Types  []InputObjectShape
	Unions []InputUnionShape
}

// InputObjectShape describes one object type reachable from an InputShape's root.
type InputObjectShape struct {
	Name string
	// Keys lists every declared JSON key of the type in declaration order.
	Keys []string
	// Closed is true when the type is @strictJSON or @denyUnknownFields:
	// undeclared keys on this object must be rejected rather than dropped.
	Closed bool
	// StrictJSON is true specifically for @strictJSON types (as opposed to
	// @denyUnknownFields alone).
	StrictJSON bool
	// Fields lists declared fields whose values hold nested object types,
	// lists/maps of object types, unions, or variants, in declaration order.
	Fields []InputFieldShape
	// UnionMember is true when this type is reachable as a member of an
	// untagged union; Required, Kinds, and Enums are populated for member
	// matching.
	UnionMember bool
	// Required lists JSON keys that must be present and non-null for an
	// untagged union to pick this member (or present with null for a
	// RequiredNull field).
	Required []string
	// Kinds lists expected top-level JSON kinds of declared fields for
	// untagged union matching ("string", "number", "integer", "boolean",
	// "array", "object", "null").
	Kinds []InputFieldKind
	// Enums lists allowed serialized values for single enum fields on an
	// untagged union member.
	Enums []InputFieldEnum
}

// InputFieldKind pairs a field's JSON key with its expected JSON kind.
type InputFieldKind struct {
	Name string
	Kind string
}

// InputFieldEnum pairs a single enum field's JSON key with its allowed wire values.
type InputFieldEnum struct {
	Name   string
	Values []string
}

// InputFieldShape describes how one nested field's value is traversed.
type InputFieldShape struct {
	// Name is the field's JSON key.
	Name string
	// Ref names an InputObjectShape in InputShape.Types.
	Ref string
	// Union names an InputUnionShape in InputShape.Unions.
	Union string
	// VariantBy names the sibling JSON key for a Variant<By, Arms> field
	// (D149); VariantArms lists the sibling-value-to-type arms in
	// ir.UnionDef.ArmList order; VariantDefault holds the sibling's wire
	// @default value when declared.
	VariantBy      string
	VariantDefault string
	VariantArms    []ir.UnionArm
	// Depth is the array nesting depth (0 for T, 1 for T[], 2 for T[][]).
	Depth int
	// Map is true for Record<string, T> (and Record<string, T[]> with Depth > 0).
	Map bool
}

// InputUnionShape describes one union reachable from an InputShape's root.
type InputUnionShape struct {
	Name string
	// Discriminator is the discriminator JSON key for a discriminated union,
	// or empty for an untagged union.
	Discriminator string
	Members       []InputUnionMember
}

// InputUnionMember is one member of an InputUnionShape.
type InputUnionMember struct {
	Type string
	Tag  string
	Tags []UnionTag
}

// BuildInputShape walks the type graph rooted at root in schema and deps and
// returns the recursive InputShape for stripping undeclared keys on a @webhook
// input. Returns nil if root cannot be resolved to an object type.
func BuildInputShape(root string, schema *ir.Schema, deps map[string]*ir.Schema) *InputShape {
	if schema == nil || root == "" {
		return nil
	}
	b := &inputShapeBuilder{
		schema: schema,
		deps:   deps,
		types:  map[string]*InputObjectShape{},
		unions: map[string]*InputUnionShape{},
	}
	if b.findType(root) == nil {
		return nil
	}
	b.visitType(root, false)

	types := make([]InputObjectShape, 0, len(b.types))
	for _, t := range b.types {
		types = append(types, *t)
	}
	sort.Slice(types, func(i, j int) bool { return types[i].Name < types[j].Name })

	unions := make([]InputUnionShape, 0, len(b.unions))
	for _, u := range b.unions {
		unions = append(unions, *u)
	}
	sort.Slice(unions, func(i, j int) bool { return unions[i].Name < unions[j].Name })

	return &InputShape{
		Root:   root,
		Types:  types,
		Unions: unions,
	}
}

type inputShapeBuilder struct {
	schema *ir.Schema
	deps   map[string]*ir.Schema
	types  map[string]*InputObjectShape
	unions map[string]*InputUnionShape
}

func (b *inputShapeBuilder) findType(name string) *ir.TypeDef {
	for _, scope := range ir.LookupScopes(b.schema, b.deps, name) {
		if td := scope.Schema.Types[name]; td != nil {
			return td
		}
		if td := scope.Schema.Inputs[name]; td != nil {
			return td
		}
	}
	return nil
}

func (b *inputShapeBuilder) findUnion(name string) (*ir.UnionDef, *ir.Schema) {
	for _, scope := range ir.LookupScopes(b.schema, b.deps, name) {
		if u := scope.Schema.Unions[name]; u != nil {
			return u, scope.Schema
		}
	}
	return nil, nil
}

func (b *inputShapeBuilder) findEnum(name string) *ir.EnumDef {
	for _, scope := range ir.LookupScopes(b.schema, b.deps, name) {
		if e := scope.Schema.Enums[name]; e != nil {
			return e
		}
	}
	return nil
}

func (b *inputShapeBuilder) findScalar(name string) *ir.ScalarDef {
	for _, scope := range ir.LookupScopes(b.schema, b.deps, name) {
		if s := scope.Schema.Scalars[name]; s != nil {
			return s
		}
	}
	return nil
}

func (b *inputShapeBuilder) visitType(name string, unionMember bool) {
	if existing, seen := b.types[name]; seen {
		if unionMember && !existing.UnionMember {
			existing.UnionMember = true
			if def := b.findType(name); def != nil {
				b.fillUnionMemberMeta(existing, def)
			}
		}
		return
	}
	def := b.findType(name)
	if def == nil {
		return
	}
	obj := &InputObjectShape{
		Name:        name,
		Closed:      def.StrictJSON || def.DenyUnknownFields,
		StrictJSON:  def.StrictJSON,
		UnionMember: unionMember,
	}
	// Record before recursing so self-referential and mutually recursive cycles
	// terminate immediately.
	b.types[name] = obj

	for _, field := range def.Fields {
		if field == nil {
			continue
		}
		key := JSONKey(field)
		obj.Keys = append(obj.Keys, key)

		if v := VariantFieldOf(def, field, b.schema, b.deps); v != nil {
			defaultBy := ""
			if v.By != nil && v.By.Default != nil {
				defaultBy = resolveDefaultWireString(*v.By.Default, v.Enum)
			}
			obj.Fields = append(obj.Fields, InputFieldShape{
				Name:           key,
				VariantBy:      v.ByKey(),
				VariantDefault: defaultBy,
				VariantArms:    append([]ir.UnionArm(nil), v.Arms...),
			})
			for _, arm := range v.Arms {
				b.visitType(arm.Type, false)
			}
			continue
		}
		if field.RequiredNull {
			continue
		}
		if uDef, _ := b.findUnion(field.TypeRef.Name); uDef != nil {
			obj.Fields = append(obj.Fields, InputFieldShape{
				Name:  key,
				Union: uDef.Name,
				Depth: field.TypeRef.ArrayDepth(),
				Map:   field.TypeRef.IsMap,
			})
			b.visitUnion(uDef.Name)
			continue
		}
		if b.findType(field.TypeRef.Name) != nil {
			obj.Fields = append(obj.Fields, InputFieldShape{
				Name:  key,
				Ref:   field.TypeRef.Name,
				Depth: field.TypeRef.ArrayDepth(),
				Map:   field.TypeRef.IsMap,
			})
			b.visitType(field.TypeRef.Name, false)
		}
	}

	if unionMember {
		b.fillUnionMemberMeta(obj, def)
	}
}

func (b *inputShapeBuilder) visitUnion(name string) {
	if _, seen := b.unions[name]; seen {
		return
	}
	uDef, owner := b.findUnion(name)
	if uDef == nil {
		return
	}
	us := &InputUnionShape{Name: name}
	b.unions[name] = us

	discriminator := ""
	for _, info := range ExtractUnions(owner) {
		if info.Name != name {
			continue
		}
		discriminator = info.Discriminator
		for _, m := range info.Members {
			us.Members = append(us.Members, InputUnionMember{Type: m.Name, Tag: m.DiscriminatorValue})
			if m.DiscriminatorValue == "" {
				discriminator = ""
			}
		}
	}
	if len(us.Members) != len(uDef.Types) {
		us.Members = us.Members[:0]
		for _, member := range uDef.Types {
			us.Members = append(us.Members, InputUnionMember{Type: member})
		}
		discriminator = ""
	}
	us.Discriminator = discriminator

	isEnum := func(typeName string) bool { return b.findEnum(typeName) != nil }
	memberFields := make([][]FieldInfo, len(uDef.Types))
	for i, member := range uDef.Types {
		td := b.findType(member)
		if td != nil {
			for _, field := range td.Fields {
				if field == nil {
					continue
				}
				var defVal *string
				if field.Default != nil {
					wire := resolveDefaultWireString(*field.Default, b.findEnum(field.TypeRef.Name))
					defVal = &wire
				}
				memberFields[i] = append(memberFields[i], FieldInfo{
					Name:    JSONKey(field),
					Type:    field.TypeRef.Name,
					IsArray: field.TypeRef.IsArray,
					IsMap:   field.TypeRef.IsMap,
					Default: defVal,
				})
			}
		}
		b.visitType(member, discriminator == "")
	}
	if discriminator == "" {
		for i, shape := range UnionShapes(memberFields, isEnum) {
			us.Members[i].Tags = shape.Tags
		}
	}
}

func (b *inputShapeBuilder) fillUnionMemberMeta(obj *InputObjectShape, def *ir.TypeDef) {
	obj.Required = nil
	obj.Kinds = nil
	obj.Enums = nil
	for _, field := range def.Fields {
		if field == nil {
			continue
		}
		key := JSONKey(field)
		if field.RequiredNull {
			obj.Required = append(obj.Required, key)
			obj.Kinds = append(obj.Kinds, InputFieldKind{Name: key, Kind: ReadNull})
			continue
		}
		if ReadRequired(field, b.findScalar) {
			obj.Required = append(obj.Required, key)
		}
		switch {
		case field.TypeRef.IsMap:
			obj.Kinds = append(obj.Kinds, InputFieldKind{Name: key, Kind: "object"})
		case field.TypeRef.IsArray:
			obj.Kinds = append(obj.Kinds, InputFieldKind{Name: key, Kind: "array"})
		default:
			kind, enumVals := b.scalarValueKind(field.TypeRef.Name)
			if kind != "" && kind != ReadAny {
				obj.Kinds = append(obj.Kinds, InputFieldKind{Name: key, Kind: kind})
			}
			if len(enumVals) > 0 {
				obj.Enums = append(obj.Enums, InputFieldEnum{Name: key, Values: enumVals})
			}
		}
	}
}

func (b *inputShapeBuilder) scalarValueKind(typeName string) (string, []string) {
	switch typeName {
	case PrimitiveString:
		return ReadString, nil
	case PrimitiveNumber:
		return ReadNumber, nil
	case PrimitiveBoolean:
		return ReadBoolean, nil
	}
	if enumDef := b.findEnum(typeName); enumDef != nil {
		vals := make([]string, 0, len(enumDef.Values))
		for _, v := range enumDef.Values {
			if v.SerializedAs != "" {
				vals = append(vals, v.SerializedAs)
			} else {
				vals = append(vals, v.Name)
			}
		}
		return ReadString, vals
	}
	if scalarDef := b.findScalar(typeName); scalarDef != nil {
		switch sj := scalarReadJSON(scalarDef); sj {
		case ReadJSONObject:
			return "object", nil
		case ReadJSONArray:
			return "array", nil
		default:
			return sj, nil
		}
	}
	if uDef, _ := b.findUnion(typeName); uDef != nil {
		return "object", nil
	}
	if b.findType(typeName) != nil {
		return "object", nil
	}
	return ReadAny, nil
}

func resolveDefaultWireString(raw string, enumDef *ir.EnumDef) string {
	if enumDef == nil {
		return raw
	}
	for _, v := range enumDef.Values {
		if v.Name == raw || v.SerializedAs == raw {
			if v.SerializedAs != "" {
				return v.SerializedAs
			}
			return v.Name
		}
	}
	return raw
}
