package rustrestgen

import (
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	ir "github.com/parable-work/superschematic/ir"
)

func TestArgumentMetadata(t *testing.T) {
	b := newBuilder(&ir.Schema{Types: map[string]*ir.TypeDef{"SignupInput": {Name: "SignupInput", Role: ir.RoleAPIInput}}}, Options{})
	for _, required := range []bool{false, true} {
		input, err := b.input("SignupInput", required, false)
		if err != nil || input.TypeName != "SignupInput" || input.Optional == required || input.Required != required {
			t.Fatalf("input required %v: %+v, %v", required, input, err)
		}
	}
	for _, tc := range []struct {
		arg      apigen.Param
		place    paramPlace
		optional bool
	}{
		{apigen.Param{Name: "path", Type: "string", IsString: true}, inPath, false},
		{apigen.Param{Name: "ids", Type: "Identity.UUID", IsUUID: true, IsArray: true}, inQuery, true},
		{apigen.Param{Name: "byUser", Type: "SignupInput", IsMap: true, IsArray: true}, inBody, true},
		{apigen.Param{Name: "required", Type: "boolean", IsBool: true, Required: true}, inQuery, false},
	} {
		p, err := b.param(tc.arg, tc.place, "example")
		if err != nil || p.TypeName != tc.arg.Type || p.Optional != tc.optional {
			t.Errorf("%s: %+v, %v", tc.arg.Name, p, err)
		}
	}
}
