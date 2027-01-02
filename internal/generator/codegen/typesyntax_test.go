package codegen

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// testSyntax spells every type distinctly, so a test can tell which rule
// gave a type.
var testSyntax = TypeSyntax{
	Language:     "test",
	String:       "str",
	Number:       "num",
	Boolean:      "bool",
	Integer:      "int",
	UUID:         "uuid",
	DateTime:     "time",
	JSON:         "json",
	Location:     "loc",
	List:         func(elem string) string { return "list<" + elem + ">" },
	Map:          func(value string) string { return "map<" + value + ">" },
	Optional:     func(t string) string { return t + "?" },
	OptionalElem: func(elem string) string { return "(" + elem + ")?" },
}

func TestTypeSyntaxFieldType(t *testing.T) {
	scalars := ScalarMap{"Contact.Email": {Name: "Contact.Email", Tokens: BuildScalarTokens("Contact.Email")}}
	pointers := testSyntax
	pointers.OptionalNamed = true
	pointers.OptionalElem = nil
	custom := testSyntax
	custom.Scalar = func(scalar *ScalarInfo, _ string) string { return "custom:" + scalar.Name }

	cases := []struct {
		name     string
		syntax   TypeSyntax
		typeName string
		depth    int
		isMap    bool
		required bool
		want     string
	}{
		{"primitive", testSyntax, PrimitiveString, 0, false, true, "str"},
		{"optional primitive", testSyntax, PrimitiveNumber, 0, false, false, "num"},
		{"scalar symbol", testSyntax, "Contact.Email", 0, false, true, "ContactEmail"},
		{"named type", testSyntax, "Order", 0, false, false, "Order"},
		{"nested list", testSyntax, PrimitiveBoolean, 2, false, false, "list<list<bool>>"},
		{"map value", testSyntax, "Order", 0, true, true, "map<Order>"},
		{"optional map value", testSyntax, "Order", 0, true, false, "map<Order?>"},
		{"optional map list value", testSyntax, "Order", 1, true, false, "map<list<(Order)?>>"},
		{"pointer named", pointers, "Order", 0, false, false, "Order?"},
		{"pointer scalar", pointers, "Contact.Email", 0, false, false, "ContactEmail?"},
		{"pointer primitive", pointers, PrimitiveString, 0, false, false, "str"},
		{"pointer list", pointers, "Order", 1, false, false, "list<Order>"},
		{"pointer optional map list value", pointers, PrimitiveString, 1, true, false, "map<list<str?>>"},
		{"custom scalar", custom, "Contact.Email", 0, false, true, "custom:Contact.Email"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.syntax.FieldType(tc.typeName, tc.depth, tc.isMap, tc.required, scalars); got != tc.want {
				t.Errorf("FieldType(%q, %d, %v, %v) = %q, want %q", tc.typeName, tc.depth, tc.isMap, tc.required, got, tc.want)
			}
		})
	}
}

func TestTypeSyntaxInferType(t *testing.T) {
	sparse := TypeSyntax{String: "str", Number: "num", Boolean: "bool", JSON: "json"}
	cases := []struct {
		syntax    TypeSyntax
		primitive ir.LanguagePrimitive
		scalar    string
		want      string
	}{
		{testSyntax, ir.LanguageString, "Contact.Email", "str"},
		{testSyntax, ir.LanguageString, "Identity.UUID", "uuid"},
		{testSyntax, ir.LanguageString, "Temporal.DateTime", "time"},
		{testSyntax, ir.LanguageString, "Generic.JSON", "json"},
		// Geo.Location's name is object-like too, and that wins.
		{testSyntax, ir.LanguageString, "Geo.Location", "json"},
		{testSyntax, ir.LanguageNumber, "Count.Int", "int"},
		{testSyntax, ir.LanguageNumber, "Money.Amount", "num"},
		{testSyntax, ir.LanguageBoolean, "Flag.On", "bool"},
		{testSyntax, ir.LanguageObject, "Thing.Blob", "json"},
		{sparse, ir.LanguageString, "Identity.UUID", "str"},
		{sparse, ir.LanguageString, "Temporal.DateTime", "str"},
		{sparse, ir.LanguageNumber, "Count.Int", "num"},
	}
	for _, tc := range cases {
		if got := tc.syntax.InferType(tc.primitive, GuessScalarTraits(tc.scalar)); got != tc.want {
			t.Errorf("InferType(%q, %q) = %q, want %q", tc.primitive, tc.scalar, got, tc.want)
		}
	}
}

func TestIntegerValidatorMatchesRefinedType(t *testing.T) {
	for _, def := range []*ir.ScalarDef{
		{Primitive: "Int64", LanguagePrimitive: ir.LanguageNumber},
		{LanguagePrimitive: ir.LanguageNumber, TypeMappings: map[string]string{"rust": "i64"}},
	} {
		scalar := ScalarInfo{TargetType: "num", Traits: ScalarTraitsFor("Custom.Count", def)}
		testSyntax.RefineScalarType(&scalar, def)
		if scalar.TargetType != "int" || !scalar.Traits.IsIntegerLike {
			t.Errorf("integer field lost type or constraint: %+v", scalar)
		}
	}
}

func TestTypeSyntaxRefineScalarType(t *testing.T) {
	refine := func(syntax TypeSyntax, def *ir.ScalarDef, traits ScalarTraits) string {
		scalar := ScalarInfo{TargetType: "num", Traits: traits}
		syntax.RefineScalarType(&scalar, def)
		return scalar.TargetType
	}
	if got := refine(testSyntax, &ir.ScalarDef{Primitive: " Int64 "}, ScalarTraits{}); got != "int" {
		t.Errorf("int64 primitive: got %q, want int", got)
	}
	if got := refine(testSyntax, &ir.ScalarDef{}, ScalarTraits{IsIntegerLike: true}); got != "int" {
		t.Errorf("integer-like traits: got %q, want int", got)
	}
	if got := refine(testSyntax, &ir.ScalarDef{Primitive: "float"}, ScalarTraits{}); got != "num" {
		t.Errorf("float primitive: got %q, want num", got)
	}
	for _, mapping := range []map[string]string{{"sql": "DOUBLE PRECISION"}, {"json_schema": "number"}} {
		def := &ir.ScalarDef{Primitive: "int", LanguagePrimitive: ir.LanguageNumber, TypeMappings: mapping}
		if got := refine(testSyntax, def, ScalarTraitsFor("Custom.Int", def)); got != "num" {
			t.Errorf("mapping %v lost precedence over primitive: got %q, want num", mapping, got)
		}
	}
	mapped := &ir.ScalarDef{Primitive: "int", TypeMappings: map[string]string{"test": "num"}}
	if got := refine(testSyntax, mapped, ScalarTraits{IsIntegerLike: true}); got != "num" {
		t.Errorf("mapped scalar: got %q, want num kept", got)
	}
	if got := refine(TypeSyntax{}, &ir.ScalarDef{Primitive: "int"}, ScalarTraits{}); got != "num" {
		t.Errorf("no Integer: got %q, want num kept", got)
	}
}

func TestScalarSymbol(t *testing.T) {
	for name, want := range map[string]string{
		"Identity.UserID": "IdentityUserID",
		"Contact.Email":   "ContactEmail",
		"":                "",
	} {
		if got := ScalarSymbol(name); got != want {
			t.Errorf("ScalarSymbol(%q) = %q, want %q", name, got, want)
		}
	}
}
