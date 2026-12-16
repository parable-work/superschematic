package goutil

import (
	"testing"

	"github.com/parable-work/superschematic/internal/generator/codegen"
)

func TestQualifiedType(t *testing.T) {
	isScalar := func(name string) bool { return name == "Identity.UserID" }
	cases := []struct {
		pkg, typeName, want string
	}{
		{"types", codegen.PrimitiveString, "string"},
		{"types", codegen.PrimitiveNumber, "float64"},
		{"types", codegen.PrimitiveBoolean, "bool"},
		{"types", "Identity.UserID", "types.IdentityUserID"},
		// An object type, enum or union keeps the name typegen declares it
		// under, acronyms and all.
		{"types", "HTTPRequest", "types.HTTPRequest"},
		{"dbtypes", "OrderStatus", "dbtypes.OrderStatus"},
	}
	for _, tc := range cases {
		if got := QualifiedType(tc.pkg, tc.typeName, isScalar); got != tc.want {
			t.Errorf("QualifiedType(%q, %q) = %q, want %q", tc.pkg, tc.typeName, got, tc.want)
		}
	}
}
