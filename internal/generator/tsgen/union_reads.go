package tsgen

import (
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
)

// UnionReads is the structural predicate every union of the package picks
// its member by (codegen.ReadModel, D31 amended), as validators/unions.ts
// writes it: READ_TYPES and READ_UNIONS, the scalar validators a scalar
// field's check imports, and the source of the two tables. Under
// typescript.tagged_union_decode = "tag" a discriminated union's own
// functions read the member its discriminator names instead; the predicate
// still reads it where another union's member holds it.
type UnionReads struct {
	ScalarImports []ModuleImport
	TypesSource   string
	UnionsSource  string
}

// buildUnionReads renders the read model for TypeScript. A scalar field's
// check is the package's own validate<Scalar>, the scalar's format; a
// scalar of a dependency's type that the package does not generate is
// checked by its JSON kind alone.
func buildUnionReads(model *codegen.ReadModel, scalars []ScalarInfo) *UnionReads {
	byName := make(map[string]ScalarInfo, len(scalars))
	for _, s := range scalars {
		byName[s.Name] = s
	}
	reads := &UnionReads{}
	var imports []NestedImport
	for _, name := range model.ScalarNames() {
		if s, ok := byName[name]; ok && strings.TrimSpace(s.Symbol()) != "" {
			symbol := strings.TrimSpace(s.Symbol())
			imports = append(imports, NestedImport{Name: "validate" + symbol, Module: "./scalars/" + s.Module()})
			if isNormalizableScalar(s) {
				imports = append(imports, NestedImport{Name: "normalize" + symbol, Module: "./scalars/" + s.Module()})
			}
		}
	}
	reads.ScalarImports = groupImports(imports)

	var b strings.Builder
	b.WriteString("{\n")
	for _, t := range model.Types {
		b.WriteString("  " + tsutil.QuoteDouble(t.Name) + ": {\n")
		b.WriteString("    strict: " + strconv.FormatBool(t.Strict) + ",\n")
		b.WriteString("    fields: [\n")
		for _, f := range t.Fields {
			parts := []string{
				"name: " + tsutil.QuoteDouble(f.Name),
				"required: " + strconv.FormatBool(f.Required),
				"depth: " + strconv.Itoa(f.Depth),
				"map: " + strconv.FormatBool(f.Map),
				"kind: " + tsutil.QuoteDouble(f.Kind),
			}
			switch f.Kind {
			case codegen.ReadEnum:
				parts = append(parts, "values: "+tsStringArray(f.Values))
			case codegen.ReadScalar:
				parts = append(parts, "json: "+tsutil.QuoteDouble(f.ScalarJSON))
				if s, ok := byName[f.Scalar]; ok && strings.TrimSpace(s.Symbol()) != "" {
					symbol := strings.TrimSpace(s.Symbol())
					if isNormalizableScalar(s) {
						parts = append(parts, "scalar: (value: unknown) => validate"+symbol+"((typeof value === 'string' && value !== '' ? (normalize"+symbol+"(value) ?? value) : value) as never)[0]")
					} else {
						parts = append(parts, "scalar: (value: unknown) => validate"+symbol+"(value as never)[0]")
					}
				}
			case codegen.ReadObject, codegen.ReadUnionKind:
				parts = append(parts, "ref: "+tsutil.QuoteDouble(f.Ref))
			}
			b.WriteString("      { " + strings.Join(parts, ", ") + " },\n")
		}
		b.WriteString("    ],\n  },\n")
	}
	b.WriteString("}")
	reads.TypesSource = b.String()

	b.Reset()
	b.WriteString("{\n")
	for _, u := range model.Unions {
		b.WriteString("  " + tsutil.QuoteDouble(u.Name) + ": {\n")
		if u.IsDiscriminated() {
			b.WriteString("    discriminator: " + tsutil.QuoteDouble(u.Discriminator) + ",\n")
		}
		b.WriteString("    members: [\n")
		for _, m := range u.Members {
			parts := []string{"type: " + tsutil.QuoteDouble(m.Type)}
			if u.IsDiscriminated() {
				parts = append(parts, "tag: "+tsutil.QuoteDouble(m.Tag))
			} else {
				parts = append(parts, "fields: "+tsStringArray(m.Fields))
				tags := make([]string, len(m.Tags))
				for i, tag := range m.Tags {
					tags[i] = "[" + tsutil.QuoteDouble(tag.Field) + ", " + tsutil.QuoteDouble(tag.Value) + "]"
				}
				parts = append(parts, "tags: ["+strings.Join(tags, ", ")+"]")
			}
			b.WriteString("      { " + strings.Join(parts, ", ") + " },\n")
		}
		b.WriteString("    ],\n  },\n")
	}
	b.WriteString("}")
	reads.UnionsSource = b.String()
	return reads
}

// tsStringArray writes values as a TypeScript array literal of strings.
func tsStringArray(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = tsutil.QuoteDouble(v)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}
