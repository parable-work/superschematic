package apigen

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
)

// WebhookInputShape holds one package-level bodyargs.InputShape declaration
// rendered in routes.go for a @webhook input that drops undeclared keys
// recursively (D87).
type WebhookInputShape struct {
	VarName string
	Literal string
}

// InputShapeVar is the package-level Go variable name in routes.go that holds
// the recursive bodyargs.InputShape for this endpoint's input type.
func (e EndpointInfo) InputShapeVar() string {
	return "webhookInputShape" + e.InputType
}

// webhookInputShapes returns the distinct WebhookInputShape variables used by
// handler factories in routes.go, sorted by variable name. Upload endpoints
// whose body reading is replaced by an auth provider's routeUploadBody snippet
// are excluded so routes.go never emits an unused variable.
func webhookInputShapes(output *APIOutput, snippet func(name string, data any) (string, error)) ([]WebhookInputShape, error) {
	seen := map[string]*codegen.InputShape{}
	for _, ep := range output.HandlerEndpoints() {
		if !ep.HasInput || ep.InputShape == nil {
			continue
		}
		if ep.HasFileUpload && snippet != nil {
			rendered, err := snippet("routeUploadBody", ep)
			if err != nil {
				return nil, err
			}
			if strings.TrimSpace(rendered) != "" {
				continue
			}
		}
		varName := ep.InputShapeVar()
		if _, ok := seen[varName]; !ok {
			seen[varName] = ep.InputShape
		}
	}
	if len(seen) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]WebhookInputShape, 0, len(names))
	for _, name := range names {
		out = append(out, WebhookInputShape{
			VarName: name,
			Literal: renderInputShapeGo(seen[name]),
		})
	}
	return out, nil
}

// renderInputShapeGo renders shape as a Go bodyargs.InputShape literal.
func renderInputShapeGo(shape *codegen.InputShape) string {
	var b strings.Builder
	b.WriteString("bodyargs.InputShape{\n")
	fmt.Fprintf(&b, "\tRoot: %s,\n", strconv.Quote(shape.Root))
	b.WriteString("\tTypes: map[string]bodyargs.ObjectShape{\n")
	for _, obj := range shape.Types {
		fmt.Fprintf(&b, "\t\t%s: {\n", strconv.Quote(obj.Name))
		if len(obj.Keys) > 0 {
			fmt.Fprintf(&b, "\t\t\tFields: []string{%s},\n", quoteGoStrings(obj.Keys))
		}
		if obj.Closed {
			b.WriteString("\t\t\tClosed: true,\n")
		}
		if obj.StrictJSON {
			b.WriteString("\t\t\tStrictJSON: true,\n")
		}
		if len(obj.Fields) > 0 {
			b.WriteString("\t\t\tNested: map[string]bodyargs.FieldShape{\n")
			for _, f := range obj.Fields {
				fmt.Fprintf(&b, "\t\t\t\t%s: %s,\n", strconv.Quote(f.Name), renderFieldShapeGo(f))
			}
			b.WriteString("\t\t\t},\n")
		}
		if obj.UnionMember {
			if len(obj.Required) > 0 {
				fmt.Fprintf(&b, "\t\t\tRequired: []string{%s},\n", quoteGoStrings(obj.Required))
			}
			if len(obj.Kinds) > 0 {
				b.WriteString("\t\t\tKinds: map[string]string{\n")
				for _, k := range obj.Kinds {
					fmt.Fprintf(&b, "\t\t\t\t%s: %s,\n", strconv.Quote(k.Name), strconv.Quote(k.Kind))
				}
				b.WriteString("\t\t\t},\n")
			}
			if len(obj.Enums) > 0 {
				b.WriteString("\t\t\tEnums: map[string][]string{\n")
				for _, e := range obj.Enums {
					fmt.Fprintf(&b, "\t\t\t\t%s: {%s},\n", strconv.Quote(e.Name), quoteGoStrings(e.Values))
				}
				b.WriteString("\t\t\t},\n")
			}
		}
		b.WriteString("\t\t},\n")
	}
	b.WriteString("\t},\n")
	if len(shape.Unions) > 0 {
		b.WriteString("\tUnions: map[string]bodyargs.UnionShape{\n")
		for _, u := range shape.Unions {
			fmt.Fprintf(&b, "\t\t%s: {\n", strconv.Quote(u.Name))
			if u.Discriminator != "" {
				fmt.Fprintf(&b, "\t\t\tDiscriminator: %s,\n", strconv.Quote(u.Discriminator))
			}
			b.WriteString("\t\t\tMembers: []bodyargs.UnionMemberShape{\n")
			for _, m := range u.Members {
				var parts []string
				parts = append(parts, "Type: "+strconv.Quote(m.Type))
				if m.Tag != "" {
					parts = append(parts, "Tag: "+strconv.Quote(m.Tag))
				}
				if len(m.Tags) > 0 {
					tags := make([]string, len(m.Tags))
					for i, tag := range m.Tags {
						tags[i] = "{" + strconv.Quote(tag.Field) + ", " + strconv.Quote(tag.Value) + "}"
					}
					parts = append(parts, "Tags: [][2]string{"+strings.Join(tags, ", ")+"}")
				}
				fmt.Fprintf(&b, "\t\t\t\t{%s},\n", strings.Join(parts, ", "))
			}
			b.WriteString("\t\t\t},\n")
			b.WriteString("\t\t},\n")
		}
		b.WriteString("\t},\n")
	}
	b.WriteString("}")
	return b.String()
}

func renderFieldShapeGo(f codegen.InputFieldShape) string {
	var parts []string
	if f.Ref != "" {
		parts = append(parts, "Ref: "+strconv.Quote(f.Ref))
	}
	if f.Union != "" {
		parts = append(parts, "Union: "+strconv.Quote(f.Union))
	}
	if f.VariantBy != "" {
		parts = append(parts, "VariantBy: "+strconv.Quote(f.VariantBy))
		if f.VariantDefault != "" {
			parts = append(parts, "VariantDefault: "+strconv.Quote(f.VariantDefault))
		}
		arms := make([]string, len(f.VariantArms))
		for i, arm := range f.VariantArms {
			arms[i] = strconv.Quote(arm.Value) + ": " + strconv.Quote(arm.Type)
		}
		parts = append(parts, "VariantArms: map[string]string{"+strings.Join(arms, ", ")+"}")
	}
	if f.Depth > 0 {
		parts = append(parts, fmt.Sprintf("Depth: %d", f.Depth))
	}
	if f.Map {
		parts = append(parts, "IsMap: true")
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

func quoteGoStrings(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = strconv.Quote(v)
	}
	return strings.Join(quoted, ", ")
}
