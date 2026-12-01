package tsrestgen

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
)

// InputShapeLiteral renders the endpoint's recursive InputShape as a TypeScript
// InputShapeSpec literal for declaredKeysOnly in router.ts (D87).
func (e EndpointInfo) InputShapeLiteral() string {
	if e.InputShape == nil {
		return ""
	}
	return renderInputShapeTS(e.InputShape)
}

func renderInputShapeTS(shape *codegen.InputShape) string {
	types := make([]string, 0, len(shape.Types))
	for _, obj := range shape.Types {
		types = append(types, tsObjectKey(obj.Name)+": "+renderObjectShapeTS(obj))
	}
	parts := []string{
		"root: " + tsString(shape.Root),
		"types: { " + strings.Join(types, ", ") + " }",
	}
	if len(shape.Unions) > 0 {
		unions := make([]string, 0, len(shape.Unions))
		for _, u := range shape.Unions {
			unions = append(unions, tsObjectKey(u.Name)+": "+renderUnionShapeTS(u))
		}
		parts = append(parts, "unions: { "+strings.Join(unions, ", ")+" }")
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

func renderObjectShapeTS(obj codegen.InputObjectShape) string {
	parts := []string{"keys: " + tsStringList(obj.Keys)}
	if obj.StrictJSON {
		parts = append(parts, "closed: 'strict'")
	} else if obj.Closed {
		parts = append(parts, "closed: 'deny'")
	}
	if len(obj.Fields) > 0 {
		fields := make([]string, 0, len(obj.Fields))
		for _, f := range obj.Fields {
			fields = append(fields, tsObjectKey(f.Name)+": "+renderFieldShapeTS(f))
		}
		parts = append(parts, "fields: { "+strings.Join(fields, ", ")+" }")
	}
	if obj.UnionMember {
		if len(obj.Required) > 0 {
			parts = append(parts, "required: "+tsStringList(obj.Required))
		}
		if len(obj.Kinds) > 0 {
			kinds := make([]string, 0, len(obj.Kinds))
			for _, k := range obj.Kinds {
				kinds = append(kinds, tsObjectKey(k.Name)+": "+tsString(k.Kind))
			}
			parts = append(parts, "kinds: { "+strings.Join(kinds, ", ")+" }")
		}
		if len(obj.Enums) > 0 {
			enums := make([]string, 0, len(obj.Enums))
			for _, e := range obj.Enums {
				enums = append(enums, tsObjectKey(e.Name)+": "+tsStringList(e.Values))
			}
			parts = append(parts, "enums: { "+strings.Join(enums, ", ")+" }")
		}
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

func renderFieldShapeTS(f codegen.InputFieldShape) string {
	if f.VariantBy != "" {
		arms := make([]string, 0, len(f.VariantArms))
		for _, arm := range f.VariantArms {
			arms = append(arms, tsObjectKey(arm.Value)+": "+tsString(arm.Type))
		}
		parts := []string{
			"by: " + tsString(f.VariantBy),
			"variant: { " + strings.Join(arms, ", ") + " }",
		}
		if f.VariantDefault != "" {
			parts = append(parts, "defaultBy: "+tsString(f.VariantDefault))
		}
		return "{ " + strings.Join(parts, ", ") + " }"
	}
	var parts []string
	if f.Ref != "" {
		parts = append(parts, "ref: "+tsString(f.Ref))
	} else if f.Union != "" {
		parts = append(parts, "union: "+tsString(f.Union))
	}
	if f.Depth > 0 {
		parts = append(parts, fmt.Sprintf("depth: %d", f.Depth))
	}
	if f.Map {
		parts = append(parts, "map: true")
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

func renderUnionShapeTS(u codegen.InputUnionShape) string {
	var parts []string
	if u.Discriminator != "" {
		parts = append(parts, "discriminator: "+tsString(u.Discriminator))
	}
	members := make([]string, 0, len(u.Members))
	for _, m := range u.Members {
		mParts := []string{"type: " + tsString(m.Type)}
		if m.Tag != "" {
			mParts = append(mParts, "tag: "+tsString(m.Tag))
		}
		if len(m.Tags) > 0 {
			tags := make([]string, len(m.Tags))
			for i, tag := range m.Tags {
				tags[i] = "[" + tsString(tag.Field) + ", " + tsString(tag.Value) + "]"
			}
			mParts = append(mParts, "tags: ["+strings.Join(tags, ", ")+"]")
		}
		members = append(members, "{ "+strings.Join(mParts, ", ")+" }")
	}
	parts = append(parts, "members: ["+strings.Join(members, ", ")+"]")
	return "{ " + strings.Join(parts, ", ") + " }"
}

func tsObjectKey(key string) string {
	if identifierPattern.MatchString(key) {
		return key
	}
	return tsString(key)
}
