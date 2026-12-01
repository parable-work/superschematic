package tsgen

import (
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// enumTextOn is a naming file with typescript.enum_text_constants = "on".
var enumTextOn = naming.Naming{TypeScript: naming.TypeScriptConfig{EnumTextConstants: naming.TypeScriptOn}}

// enumTextSchema declares UploadError, whose members' comments carry
// `title:` and `action:` lines, one member with both, one with an action
// alone, whose text holds a quote, and one with neither; and Color, whose
// members carry none.
func enumTextSchema() *ir.Schema {
	schema := ir.NewSchema("enum-text", ir.SchemaKindGeneral)
	schema.Enums["UploadError"] = &ir.EnumDef{Name: "UploadError", Values: []ir.EnumValueDef{
		{Name: "TOO_LARGE", SerializedAs: "UP-001", Comment: "title: The upload was refused\naction: Pick a smaller file and try again.\nThe file is larger than the bucket takes."},
		{Name: "WRONG_TYPE", SerializedAs: "UP-002", Comment: "Action: Upload a \"png\" or a 'jpeg'."},
		{Name: "UNKNOWN", SerializedAs: "UP-999", Comment: "Anything else."},
	}}
	schema.Enums["Color"] = &ir.EnumDef{Name: "Color", Values: []ir.EnumValueDef{
		{Name: "RED", SerializedAs: "red", Comment: "The warm one."},
		{Name: "BLUE", SerializedAs: "blue"},
	}}
	return schema
}

// TestEnumTextConstants: with typescript.enum_text_constants = "on" an
// enum whose members' comments carry `title:` or `action:` lines has its
// <Enum>Text constant after it, each member's two lines, and an enum
// without such a line has none. The comments keep the lines. Without the
// key no enum has the constant.
func TestEnumTextConstants(t *testing.T) {
	off, _ := writePackage(t, enumTextSchema(), "enum-text", nil, naming.Naming{})
	if enums := off("types/enums.ts"); strings.Contains(enums, "Text:") {
		t.Errorf("types/enums.ts holds an enum's text with the option off:\n%s", enums)
	}
	read, _ := writePackage(t, enumTextSchema(), "enum-text", nil, enumTextOn)
	enums := read("types/enums.ts")
	const want = `export const UploadErrorText: Readonly<Record<UploadError, { readonly title: string; readonly action: string }>> = {
  [UploadError.TOO_LARGE]: { title: "The upload was refused", action: "Pick a smaller file and try again." },
  [UploadError.WRONG_TYPE]: { title: "", action: "Upload a \"png\" or a 'jpeg'." },
  [UploadError.UNKNOWN]: { title: "", action: "" },
};`
	if !strings.Contains(enums, want) {
		t.Errorf("types/enums.ts lacks:\n%s\ngot:\n%s", want, enums)
	}
	if strings.Contains(enums, "ColorText") {
		t.Errorf("types/enums.ts holds the text of an enum whose members carry none:\n%s", enums)
	}
	if !strings.Contains(enums, "title: The upload was refused") {
		t.Errorf("the member's comment lost its line:\n%s", enums)
	}
	// The enum itself is the one the core writes.
	if strings.Replace(enums, "\n\n/**\n * The `title:` and `action:` lines of each UploadError member's schema comment.\n * A member without a line has \"\" for it.\n */\n"+want, "", 1) != off("types/enums.ts") {
		t.Errorf("the option changes more than the constant:\n%s", enums)
	}
}

// TestEnumTextConstantCollisionIsRefused: an enum's text constant that
// takes the name of a type fails the build. With the option off the schema
// generates.
func TestEnumTextConstantCollisionIsRefused(t *testing.T) {
	schema := enumTextSchema()
	schema.Types["UploadErrorText"] = &ir.TypeDef{Name: "UploadErrorText", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{{Name: "note", TypeRef: ir.TypeRef{Name: "string"}}}}
	opts := Options{SchemaName: "enum-text", Clock: codegen.FixedClock(time.Unix(0, 0).UTC())}
	if _, err := Generate(schema, opts); err != nil {
		t.Errorf("with the option off: %v", err)
	}
	opts.Naming = enumTextOn
	const want = "UploadErrorText, the text of enum UploadError, collides with type UploadErrorText"
	if _, err := Generate(schema, opts); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want it to hold %q", err, want)
	}
}

// TestEnumTextConstantsTypeCheck type-checks the package with
// typescript.enum_text_constants = "on" (tsc) and runs a script that reads
// each member's text through the types entry and the package's root.
func TestEnumTextConstantsTypeCheck(t *testing.T) {
	output, err := Generate(enumTextSchema(), Options{SchemaName: "enum-text", Naming: enumTextOn})
	if err != nil {
		t.Fatal(err)
	}
	runGeneratedPackageScript(t, output, `
import { UploadError, UploadErrorText } from './types';
import { UploadErrorText as fromRoot } from './index';

const text: { readonly title: string; readonly action: string } = UploadErrorText[UploadError.TOO_LARGE];
if (text.title !== 'The upload was refused' || text.action !== 'Pick a smaller file and try again.') throw new Error('TOO_LARGE has the wrong text');
if (UploadErrorText[UploadError.WRONG_TYPE].title !== '' || UploadErrorText[UploadError.UNKNOWN].action !== '') throw new Error('a missing line is not ""');
if (Object.keys(UploadErrorText).length !== Object.keys(UploadError).length) throw new Error('a member has no entry');
if (fromRoot !== UploadErrorText) throw new Error('the root exports another constant');
`)
}
