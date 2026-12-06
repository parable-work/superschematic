package apigen

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// ScalarJSONSchemaInfo contains JSON Schema metadata for a scalar type.
// SDK tool bindings use this when describing parameter shapes to LLMs.
type ScalarJSONSchemaInfo struct {
	// CanonicalName is the scalar's name in the schema ("Identity.UUID");
	// empty for the language primitives.
	CanonicalName string
	Type          string
	Format        string
	Description   string
	Pattern       string
	MinLength     *int
	MaxLength     *int
	Minimum       *int64
	Maximum       *int64
}

// scalarJSONSchemaInfoOf returns the JSON Schema metadata of every scalar a
// tool argument or return can reach: the schema's own, and each scalar only
// a dependency declares, which a field of a type the schema takes from that
// dependency holds (TypeFields). The schema's own definition of a name
// wins. Among dependencies the definition with the most constraints does,
// then the first in name order, as applyOpenAPIScalarConstraints chooses. A
// dependency's scalar that shares its name with a type, enum or union of
// the schema is left out, so the name still reads as the schema's.
func scalarJSONSchemaInfoOf(schema *ir.Schema, dependencies map[string]*ir.Schema) map[string]ScalarJSONSchemaInfo {
	scalars := extractScalarJSONSchemaInfo(schema)
	scores := make(map[string]int)
	for _, name := range sortedSchemaNames(dependencies) {
		dependency := dependencies[name]
		if dependency == nil {
			continue
		}
		for scalar, info := range extractScalarJSONSchemaInfo(dependency) {
			if info.CanonicalName == "" || schema.Scalars[scalar] != nil {
				continue
			}
			if schema.Types[scalar] != nil || schema.Enums[scalar] != nil || schema.Unions[scalar] != nil {
				continue
			}
			score := info.constraints()
			if held, ok := scores[scalar]; ok && held >= score {
				continue
			}
			scalars[scalar], scores[scalar] = info, score
		}
	}
	return scalars
}

// constraints counts the format, pattern, length and range bounds info
// carries.
func (info ScalarJSONSchemaInfo) constraints() int {
	count := 0
	for _, set := range []bool{
		info.Pattern != "", info.Format != "",
		info.MinLength != nil, info.MaxLength != nil,
		info.Minimum != nil, info.Maximum != nil,
	} {
		if set {
			count++
		}
	}
	return count
}

func extractScalarJSONSchemaInfo(schema *ir.Schema) map[string]ScalarJSONSchemaInfo {
	scalars := map[string]ScalarJSONSchemaInfo{
		codegen.PrimitiveString:  {Type: "string", Description: "A string value"},
		codegen.PrimitiveNumber:  {Type: "number", Description: "A numeric value"},
		codegen.PrimitiveBoolean: {Type: "boolean", Description: "A boolean value (true or false)"},
	}

	for name, scalarDef := range schema.Scalars {
		info := ScalarJSONSchemaInfo{
			CanonicalName: name,
			Description:   codegen.DocText(scalarDef.Description, scalarDef.Comment),
			Pattern:       scalarDef.Pattern,
		}

		if jsType, ok := scalarDef.TypeMappings["json_schema"]; ok {
			info.Type = jsType
		}

		if scalarDef.MaxLength > 0 {
			v := scalarDef.MaxLength
			info.MaxLength = &v
		}
		if scalarDef.MinLength > 0 {
			v := scalarDef.MinLength
			info.MinLength = &v
		}
		info.Minimum = scalarDef.Minimum
		info.Maximum = scalarDef.Maximum

		tokens := codegen.BuildScalarTokens(name)
		traits := codegen.BuildScalarTraits(scalarDef, tokens, "")

		if info.Type == "" {
			switch scalarDef.LanguagePrimitive {
			case ir.LanguageNumber:
				if traits.IsIntegerLike {
					info.Type = "integer"
				} else {
					info.Type = "number"
				}
			case ir.LanguageBoolean:
				info.Type = "boolean"
			default:
				info.Type = "string"
			}
		}

		if info.Description == "" {
			info.Description = fmt.Sprintf("A %s value", name)
		}

		if scalarDef.Format != "" {
			info.Format = scalarDef.Format
		} else {
			switch {
			case traits.IsEmailLike:
				info.Format = "email"
			case traits.IsDateTimeLike:
				info.Format = "date-time"
			case traits.IsDateLike:
				info.Format = "date"
			case traits.IsURLLike:
				info.Format = "uri"
			}
		}

		scalars[name] = info
	}

	return scalars
}
