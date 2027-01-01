package opsexpand

import (
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// Builder records the definitions of one operation set in first-use order.
type Builder struct {
	Plan   *Plan
	Origin string
	named  map[string]string

	// Use and Operation identify the behavior that first needed a name.
	Use, Operation string
	// Conflict reports two different uses of a name within a graph.
	Conflict func(name, first, second string)
	// NumberScalar keeps number as a named scalar for webhook endpoints.
	NumberScalar bool
	EnumMember   func(string) string
}

// NewBuilder starts a set with Pascal case enum members by default.
func NewBuilder(plan *Plan, origin string) Builder {
	return Builder{Plan: plan, Origin: origin, named: map[string]string{}, EnumMember: codegen.ToPascalCase}
}

// Claim records a generated name and reports whether it was new.
func (b *Builder) Claim(kind, name string) bool {
	return b.ClaimFor(kind, name, "")
}

// ClaimFor also records which part of a graph the definition describes.
func (b *Builder) ClaimFor(kind, name, what string) bool {
	if first, exists := b.named[name]; exists {
		if first != what && b.Conflict != nil {
			b.Conflict(name, first, what)
		}
		return false
	}
	b.named[name] = what
	b.Plan.Added = append(b.Plan.Added, Added{Kind: kind, Name: name, For: what, Use: b.Use, Operation: b.Operation})
	return true
}

func (b *Builder) claimDefinition(kind, name, comment string) bool {
	if b.Conflict != nil {
		return b.ClaimFor(kind, name, strings.TrimSuffix(comment, "."))
	}
	return b.Claim(kind, name)
}

// UseScalar records a scalar reference, excluding primitives.
func (b *Builder) UseScalar(name string) {
	if name == "string" || name == "boolean" || (name == "number" && !b.NumberScalar) {
		return
	}
	b.Plan.Scalars = AppendScalars(b.Plan.Scalars, name)
}

// Field makes a member that holds a scalar or primitive.
func (b *Builder) Field(name, typeName string, required bool, comment string) *ir.FieldDef {
	b.UseScalar(typeName)
	return b.FieldOf(name, ir.TypeRef{Name: typeName}, required, comment)
}

// FieldOf makes a member that holds another type or an enum.
func (b *Builder) FieldOf(name string, ref ir.TypeRef, required bool, comment string) *ir.FieldDef {
	return &ir.FieldDef{Name: name, Comment: comment, TypeRef: ref, Required: required, Origin: b.Origin}
}

// AddType defines a type once and returns a reference to it.
func (b *Builder) AddType(name, comment string, role ir.Role, fields ...*ir.FieldDef) ir.TypeRef {
	return b.DefineType(&ir.TypeDef{Name: name, Comment: comment, Role: role, Fields: fields})
}

// DefineType accepts a definition with family-specific metadata.
func (b *Builder) DefineType(td *ir.TypeDef) ir.TypeRef {
	if b.claimDefinition("type", td.Name, td.Comment) {
		td.Origin = b.Origin
		b.Plan.Types = append(b.Plan.Types, td)
	}
	return ir.TypeRef{Name: td.Name}
}

// AddEnum defines an enum of string values and returns a reference to it.
func (b *Builder) AddEnum(name, comment string, values ...string) ir.TypeRef {
	ed := &ir.EnumDef{Name: name, Comment: comment}
	for _, value := range values {
		ed.Values = append(ed.Values, ir.EnumValueDef{Name: b.EnumMember(value), SerializedAs: value})
	}
	return b.DefineEnum(ed)
}

// DefineEnum accepts a definition with family-specific metadata.
func (b *Builder) DefineEnum(ed *ir.EnumDef) ir.TypeRef {
	if b.claimDefinition("enum", ed.Name, ed.Comment) {
		ed.Origin = b.Origin
		b.Plan.Enums = append(b.Plan.Enums, ed)
	}
	return ir.TypeRef{Name: ed.Name}
}
