package pygen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// docText is schema text a docstring must carry as it is: a regular
// expression's backslashes, a run of three quotes, non-ASCII letters and a
// quote at the end.
const docText = `Matches \p{L}+ and \d, holds """three""" quotes, café 日本, and ends with a "quote"`

// TestPythonDocstring: the text pythonDocstring writes inside a """
// literal is the doc text with a backslash, a quote that would end the
// literal and a control character escaped, and nothing else.
func TestPythonDocstring(t *testing.T) {
	for in, want := range map[string]string{
		`plain`:            `plain`,
		`\p{L}`:            `\\p{L}`,
		`a """ b`:          `a ""\" b`,
		`a """" b`:         `a ""\"" b`,
		`ends with "`:      `ends with \"`,
		`ends with \`:      `ends with \\`,
		"café 日本":          "café 日本",
		"cr\r\nlf\rx":      "cr\n# lf\n# x",
		"nul\x00bell\x07":  `nul\x00bell\x07`,
		"tab\tkept":        "tab\tkept",
		"one\ntwo\n\nfour": "one\n# two\n\n# four",
	} {
		if got := pythonDocstring(in); got != want {
			t.Errorf("pythonDocstring(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		`\p{L} """`:   `\p{L} """`,
		"a\rimport x": "a\n# import x",
		"nul\x00":     `nul\x00`,
	} {
		if got := pythonComment(in); got != want {
			t.Errorf("pythonComment(%q) = %q, want %q", in, got, want)
		}
	}
}

// docstringSchema carries docText in every place pygen writes schema text
// into the module: a model's docstring, an enum's, a union's, a scalar's
// description, and the comments above a field and an enum member, one of
// them with a carriage return and a NUL; and an enum value with a
// backslash and a quote.
func docstringSchema() *ir.Schema {
	schema := ir.NewSchema("docs", ir.SchemaKindGeneral)
	schema.Scalars["Text.Letters"] = &ir.ScalarDef{Name: "Text.Letters", LanguagePrimitive: ir.LanguageString, Description: docText}
	schema.Enums["Mode"] = &ir.EnumDef{Name: "Mode", Description: docText, Values: []ir.EnumValueDef{
		{Name: "Plain", Description: docText},
		{Name: "Escaped", SerializedAs: `back\slash "quoted"`},
	}}
	schema.Types["Letters"] = &ir.TypeDef{Name: "Letters", Role: ir.RoleEmbeddedStruct, Description: docText, Fields: []*ir.FieldDef{
		{Name: "text", TypeRef: ir.TypeRef{Name: "Text.Letters"}, Required: true, Description: docText},
		{Name: "mode", TypeRef: ir.TypeRef{Name: "Mode"}, Description: "carriage\rraise SystemExit(1)\x00"},
	}}
	schema.Types["Other"] = &ir.TypeDef{Name: "Other", Role: ir.RoleEmbeddedStruct, Description: `ends with a backslash \`, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	schema.Unions["Either"] = &ir.UnionDef{Name: "Either", Description: docText, Types: []string{"Letters", "Other"}}
	return schema
}

// docstringScript imports the package under python3 -W error, so an invalid
// escape sequence fails it, and checks that each docstring and the
// scalar's description are the schema's text and the enum value is the
// schema's.
const docstringScript = `
import ast
import importlib
import inspect
import sys
import typing

text, module_name = sys.argv[1], sys.argv[2]
module = importlib.import_module(module_name)
types = importlib.import_module(module_name + ".types")
scalars = importlib.import_module(module_name + ".scalars")
enums = importlib.import_module(module_name + ".enums")
unions = importlib.import_module(module_name + ".unions")

assert inspect.cleandoc(types.Letters.__doc__) == text, repr(types.Letters.__doc__)
assert inspect.cleandoc(types.Other.__doc__) == "ends with a backslash \\", repr(types.Other.__doc__)
assert inspect.cleandoc(enums.Mode.__doc__) == text, repr(enums.Mode.__doc__)
assert enums.Mode.Escaped.value == 'back\\slash "quoted"', repr(enums.Mode.Escaped.value)
assert enums.Mode.Plain.value == "Plain", repr(enums.Mode.Plain.value)
description = typing.get_args(scalars.TextLetters)[1].description
assert description == text, repr(description)

with open(unions.__file__, encoding="utf-8") as source:
    body = ast.parse(source.read()).body
for index, node in enumerate(body):
    if isinstance(node, ast.Assign) and node.targets[0].id == "Either":
        doc = body[index + 1].value.value
        break
else:
    raise AssertionError("no Either alias")
assert doc.startswith("\n" + text + "\n\n"), repr(doc)

letters = types.Letters.from_dict({"text": text, "mode": "back\\slash \"quoted\""})
assert letters.mode == 'back\\slash "quoted"', letters
`

// TestDocstringsWithAnyText runs the generated package under
// python3 -W error: docstrings, comments and literals hold schema text
// with backslashes, triple quotes, a trailing quote, non-ASCII letters, a
// carriage return and a NUL, and the module compiles with their values.
func TestDocstringsWithAnyText(t *testing.T) {
	output, err := Generate(docstringSchema(), Options{SchemaName: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "docs")
	if err := WriteTypes(output, dir); err != nil {
		t.Fatal(err)
	}
	types, err := os.ReadFile(filepath.Join(dir, output.PythonModuleName, "types.py"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`Matches \\p{L}+ and \\d, holds ""\"three""\" quotes, café 日本, and ends with a "quote\"`,
		`# Matches \p{L}+ and \d, holds """three""" quotes`,
		`# carriage` + "\n" + `# raise SystemExit(1)\x00`,
	} {
		if !strings.Contains(string(types), want) {
			t.Errorf("types.py lacks %s", want)
		}
	}

	if testing.Short() {
		t.Skip("skipping generated-package run in -short mode")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 unavailable")
	}
	if err := exec.Command(python, "-c", "import pydantic").Run(); err != nil {
		t.Skip("pydantic unavailable")
	}
	command := exec.Command(python, "-B", "-W", "error", "-c", docstringScript, docText, output.PythonModuleName)
	command.Env = append(os.Environ(), "PYTHONPATH="+dir)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("generated package under -W error: %v\n%s", err, out)
	}
}
