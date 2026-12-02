package apigen

import (
	"encoding/json"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestArgumentDigitRulesGeneration(t *testing.T) {
	p5, s2, d3 := 5, 2, 3
	schema := &ir.Schema{
		Name: "digits-api",
		Kind: ir.SchemaKindAPI,
		Scalars: map[string]*ir.ScalarDef{
			ir.DecimalScalarName: {
				Name:              ir.DecimalScalarName,
				LanguagePrimitive: ir.LanguageString,
				TypeMappings:      map[string]string{"go": "GenericDecimal", "json_schema": "string"},
			},
			ir.VectorScalarName: {
				Name:              ir.VectorScalarName,
				LanguagePrimitive: ir.LanguageString,
				TypeMappings:      map[string]string{"go": "EmbeddingVector", "json_schema": "array"},
			},
		},
		OperationSets: []*ir.OperationSet{
			{
				Name: "Ledger",
				Operations: []*ir.FieldDef{
					{
						Name:       "quote",
						TypeRef:    ir.TypeRef{Name: "string"},
						Required:   true,
						HTTPMethod: "POST",
						RestPath:   "/quote",
						Arguments: []*ir.ArgumentDef{
							{Name: "rate", TypeRef: ir.TypeRef{Name: ir.DecimalScalarName}, Required: true, ValueRules: ir.ValueRules{ValidatePrecision: &p5, ValidateScale: &s2}},
							{Name: "embedding", TypeRef: ir.TypeRef{Name: ir.VectorScalarName}, Required: true, ValueRules: ir.ValueRules{ValidateDimensions: &d3}},
							{Name: "minRate", TypeRef: ir.TypeRef{Name: ir.DecimalScalarName}, IsQuery: true, ValueRules: ir.ValueRules{ValidatePrecision: &p5, ValidateScale: &s2}},
						},
					},
				},
			},
		},
	}

	out, err := Generate(schema, Options{
		SchemaName:  "digits-api",
		ModulePath:  "example.com/digits-api/api",
		TypesModule: "example.com/digits-api/types",
		Provider:    stubProvider{},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(out.Endpoints) != 1 {
		t.Fatalf("endpoints = %d, want 1", len(out.Endpoints))
	}
	ep := out.Endpoints[0]
	var gotRate, gotVec string
	for _, ba := range ep.BodyArgs {
		switch ba.Name {
		case "rate":
			gotRate = ba.NewArg()
		case "embedding":
			gotVec = ba.NewArg()
		}
	}
	if !strings.Contains(gotRate, "bodyargs.Precision(3)") || !strings.Contains(gotRate, "bodyargs.Scale(2)") {
		t.Errorf("rate NewArg = %q, want Precision(3) and Scale(2)", gotRate)
	}
	if !strings.Contains(gotVec, "bodyargs.Dimensions(3)") {
		t.Errorf("embedding NewArg = %q, want Dimensions(3)", gotVec)
	}

	jsonSpec, _, err := generateOpenAPISpec(out, schema, nil, nil)
	if err != nil {
		t.Fatalf("generateOpenAPISpec: %v", err)
	}
	var spec map[string]any
	if err := json.Unmarshal([]byte(jsonSpec), &spec); err != nil {
		t.Fatalf("unmarshal OpenAPI: %v", err)
	}
	paths := spec["paths"].(map[string]any)
	post := paths[ep.Path].(map[string]any)["post"].(map[string]any)
	reqProps := post["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)["properties"].(map[string]any)
	embSchema := reqProps["embedding"].(map[string]any)
	if embSchema["minItems"] != float64(3) || embSchema["maxItems"] != float64(3) {
		t.Errorf("OpenAPI embedding schema = %#v, want minItems=3 maxItems=3", embSchema)
	}
}
