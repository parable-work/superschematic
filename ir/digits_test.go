package ir_test

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/ir"
)

func intPtr(v int) *int { return &v }

func TestValidateArgumentDigitRules(t *testing.T) {
	schema := &ir.Schema{
		Name: "test-api",
		Kind: ir.SchemaKindAPI,
		Scalars: map[string]*ir.ScalarDef{
			ir.DecimalScalarName: {Name: ir.DecimalScalarName, LanguagePrimitive: ir.LanguageString},
			ir.VectorScalarName:  {Name: ir.VectorScalarName, LanguagePrimitive: ir.LanguageString},
		},
		Types: map[string]*ir.TypeDef{
			"Query": {
				Name: "Query",
				Role: ir.RoleAPIView,
				Fields: []*ir.FieldDef{
					{
						Name:    "search",
						TypeRef: ir.TypeRef{Name: "string"},
						Arguments: []*ir.ArgumentDef{
							{Name: "okRate", TypeRef: ir.TypeRef{Name: ir.DecimalScalarName}, ValueRules: ir.ValueRules{ValidatePrecision: intPtr(10), ValidateScale: intPtr(2)}},
							{Name: "okVec", TypeRef: ir.TypeRef{Name: ir.VectorScalarName}, ValueRules: ir.ValueRules{ValidateDimensions: intPtr(3)}},
							{Name: "badFieldScale", TypeRef: ir.TypeRef{Name: ir.DecimalScalarName}, ValueRules: ir.ValueRules{ValidateScale: intPtr(2)}},
						},
					},
				},
			},
		},
		OperationSets: []*ir.OperationSet{
			{
				Name: "Search",
				Operations: []*ir.FieldDef{
					{
						Name:       "run",
						TypeRef:    ir.TypeRef{Name: "string"},
						HTTPMethod: "POST",
						Arguments: []*ir.ArgumentDef{
							{Name: "rate", TypeRef: ir.TypeRef{Name: ir.DecimalScalarName}, ValueRules: ir.ValueRules{ValidatePrecision: intPtr(5), ValidateScale: intPtr(2)}},
							{Name: "vec", TypeRef: ir.TypeRef{Name: ir.VectorScalarName}, ValueRules: ir.ValueRules{ValidateDimensions: intPtr(4)}},
							{Name: "badType", TypeRef: ir.TypeRef{Name: "string"}, ValueRules: ir.ValueRules{ValidatePrecision: intPtr(4)}},
							{Name: "badScale", TypeRef: ir.TypeRef{Name: ir.DecimalScalarName}, ValueRules: ir.ValueRules{ValidatePrecision: intPtr(2), ValidateScale: intPtr(3)}},
							{Name: "badDimType", TypeRef: ir.TypeRef{Name: "string"}, ValueRules: ir.ValueRules{ValidateDimensions: intPtr(3)}},
							{Name: "badDimVal", TypeRef: ir.TypeRef{Name: ir.VectorScalarName}, ValueRules: ir.ValueRules{ValidateDimensions: intPtr(0)}},
							{Name: "badMatrix", TypeRef: ir.TypeRef{Name: ir.DecimalScalarName, IsArray: true, IsArrayOfArrays: true}, ValueRules: ir.ValueRules{ValidatePrecision: intPtr(4)}},
						},
					},
				},
			},
		},
	}

	errs := schema.Validate()
	var msgs []string
	for _, err := range errs {
		msgs = append(msgs, err.Error())
	}
	joined := strings.Join(msgs, "\n")

	for _, want := range []string{
		`Query.search argument "badFieldScale": Validate's scale needs a precision`,
		`Search.run argument "badType": Validate's precision and scale bound a Generic.Decimal, not string`,
		`Search.run argument "badScale": Validate's scale 3 is more than its precision 2`,
		`Search.run argument "badDimType": Validate's dimensions bound an Embedding.Vector, not string`,
		`Search.run argument "badDimVal": Validate's dimensions is 0; it must be from 1 to 16000`,
		`Search.run argument "badMatrix": Validate's precision, scale and dimensions bound a single value or a list of them, not a map or a list of lists`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("Validate errors missing %q:\n%s", want, joined)
		}
	}
	for _, good := range []string{"okRate", "okVec", `"rate"`, `"vec"`} {
		if strings.Contains(joined, good) {
			t.Errorf("Validate unexpectedly rejected %s:\n%s", good, joined)
		}
	}
}
