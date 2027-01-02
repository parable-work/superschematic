package codegen

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestDefaultNowIsNoDecodersDefault: Default<T, "now"> on a date, time or
// timestamp is the database's (D88), so no generator renders it as a
// literal and a payload still holds the field; on text, "now" is a string.
func TestDefaultNowIsNoDecodersDefault(t *testing.T) {
	now := DefaultNow
	for _, name := range []string{"Temporal.DateTime", "Temporal.Date", "Temporal.Time"} {
		if kind := ClassifyDefault(FieldInfo{Type: name, Default: &now}, nil); kind != DefaultLiteralUnknown {
			t.Errorf("%s: ClassifyDefault = %v, want none", name, kind)
		}
		if !ReadRequired(&ir.FieldDef{Name: "at", TypeRef: ir.TypeRef{Name: name}, Required: true, Default: &now}, nil) {
			t.Errorf("%s: a payload may leave out a field the database defaults", name)
		}
	}
	if kind := ClassifyDefault(FieldInfo{Type: "string", Default: &now}, nil); kind != DefaultLiteralString {
		t.Errorf("string: ClassifyDefault = %v, want a string", kind)
	}
	if ReadRequired(&ir.FieldDef{Name: "label", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Default: &now}, nil) {
		t.Error("a defaulted string is read required")
	}
}

func TestDeclaredScalarNowDefault(t *testing.T) {
	now := DefaultNow
	for _, tc := range []struct {
		name, sql string
		want      DefaultLiteralKind
	}{
		{"Custom.Date", "TEXT", DefaultLiteralString},
		{"Custom.DateTime", "TIMESTAMP", DefaultLiteralString},
		{"Custom.Posted", "TIMESTAMPTZ", DefaultLiteralUnknown},
		{"Custom.Clock", "TIME", DefaultLiteralUnknown},
		{"Custom.Day", "DATE", DefaultLiteralUnknown},
	} {
		def := &ir.ScalarDef{Name: tc.name, LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": tc.sql}}
		field := FieldInfo{Type: tc.name, IsScalar: true, Default: &now, ScalarInfo: &ScalarInfo{Name: tc.name, Primitive: def.LanguagePrimitive, Traits: ScalarTraitsFor(tc.name, def)}}
		if got := ClassifyDefault(field, nil); got != tc.want {
			t.Errorf("%s: literal kind %v, want %v", tc.name, got, tc.want)
		}
		fd := &ir.FieldDef{TypeRef: ir.TypeRef{Name: tc.name}, Required: true, Default: &now}
		if ReadRequired(fd, func(string) *ir.ScalarDef { return def }) != (tc.want == DefaultLiteralUnknown) {
			t.Errorf("%s: payload requiredness disagrees with the decoder", tc.name)
		}
	}
}
