package typegen

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// hostileTexts are schema strings that would close or bend a Go literal
// or comment written raw (#1223): quotes, backslashes, line breaks, the
// JavaScript line terminators, comment closers, backquotes, template and
// format syntax, control characters, and a line of Go that would run if it
// escaped its literal.
var hostileTexts = []string{
	`a "quoted" value`,
	`back\slash \n`,
	"line\nbreak",
	"carriage\rreturn",
	"tab\there",
	"sep\u2028arator\u2029s",
	"*/ closes /*",
	"back`quote",
	"${x} %s %%",
	`it's`,
	`"""triple"""`,
	"bell\a del\x7f",
	"\"\nfunc init() { panic(\"injected\") }\nvar _ = \"",
}

// hostileOutput is fixture-general with an enum whose wire values,
// description and member comments are hostileTexts, and a struct whose
// description, field description and field pattern are too. The schema
// is built after the loader, so no loader check stands in the way.
func hostileOutput(t *testing.T) *ModuleOutput {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-general"))
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(hostileTexts, "\n")
	enum := &ir.EnumDef{Name: "Hostile", Description: joined}
	for i, text := range hostileTexts {
		enum.Values = append(enum.Values, ir.EnumValueDef{
			Name:         fmt.Sprintf("V%d", i),
			SerializedAs: text,
			Comment:      "action: " + strings.ReplaceAll(text, "\n", " ") + "\n" + text,
		})
	}
	schema.Enums["Hostile"] = enum
	fields := []*ir.FieldDef{
		{Name: "mood", TypeRef: ir.TypeRef{Name: "Hostile"}, Required: true, Description: joined},
		{Name: "note", TypeRef: ir.TypeRef{Name: "string"}, Comment: joined, ValueRules: ir.ValueRules{ValidatePattern: "^[^\"\\\\`\n]*\"?$"}},
	}
	schema.Types["HostileDoc"] = &ir.TypeDef{Name: "HostileDoc", Role: ir.RoleEmbeddedStruct, Description: joined, Fields: fields}
	output, err := Generate(schema, Options{
		SchemaName: "fixture-general",
		ModulePath: "example.com/schemas/types/go/hostile",
		Naming:     naming.Naming{Go: naming.GoConfig{EnumTextMethods: naming.GoOn}},
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatal(err)
	}
	return output
}

// TestHostileSchemaStringsStayInTheirLiterals (#1223): enum wire values
// are Go string literals that hold them exactly, and descriptions and
// comments stay in their // comments, so the module vets and its test
// finds each value as the schema wrote it; a value that escaped its
// literal would not compile, or would panic in init.
func TestHostileSchemaStringsStayInTheirLiterals(t *testing.T) {
	output := hostileOutput(t)
	var want strings.Builder
	for i, text := range hostileTexts {
		fmt.Fprintf(&want, "\t\t{Hostile_V%d, %s},\n", i, strconv.Quote(text))
	}
	code := `package types

import (
	"encoding/json"
	"testing"
)

func TestHostileValues(t *testing.T) {
	for _, c := range []struct {
		member Hostile
		want   string
	}{
` + want.String() + `	} {
		if string(c.member) != c.want {
			t.Errorf("member %q, want %q", string(c.member), c.want)
		}
		if !Hostile(c.want).IsValid() {
			t.Errorf("%q is not valid", c.want)
		}
		data, err := json.Marshal(c.member)
		if err != nil {
			t.Fatal(err)
		}
		var back Hostile
		if err := json.Unmarshal(data, &back); err != nil || back != c.member {
			t.Errorf("%q reads back as %q, %v", c.want, back, err)
		}
	}
	if got := len(Hostile("").Values()); got != ` + strconv.Itoa(len(hostileTexts)) + ` {
		t.Errorf("Values has %d members", got)
	}
	doc := HostileDoc{Mood: Hostile_V0, Note: "no quote here"}
	if errs := doc.Validate(); errs.HasErrors() {
		t.Errorf("a note the pattern matches was refused: %v", errs)
	}
	doc.Note = "a \"quote\" inside"
	if errs := doc.Validate(); !errs.HasErrors() {
		t.Error("a note the pattern refuses was accepted")
	}
}
`
	runGeneratedModuleTest(t, output, "hostile", code)
}

// TestHostileEnumsWriteQuotedLiterals pins the text of enums.go: each wire
// value is a %q literal, and every line of the hostile description is a
// comment line.
func TestHostileEnumsWriteQuotedLiterals(t *testing.T) {
	dir := t.TempDir()
	if err := WriteTypes(hostileOutput(t), dir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "enums.go"))
	if err != nil {
		t.Fatal(err)
	}
	enums := string(data)
	for i, text := range hostileTexts {
		if want := fmt.Sprintf("Hostile_V%d Hostile = %s", i, strconv.Quote(text)); !strings.Contains(enums, want) {
			t.Errorf("enums.go lacks %s", want)
		}
	}
	if strings.Contains(enums, "\nfunc init()") {
		t.Error("a hostile description left its comment")
	}
}

// TestDescriptorGoLiteral: a descriptor's Go literal reads back as its
// text, a backquote and a carriage return among it.
func TestDescriptorGoLiteral(t *testing.T) {
	for _, text := range []string{`{"a":"b"}`, "{\"a\":\"`\"}", "{\"a\":\"\r\"}"} {
		d := DescriptorFile{JSON: []byte(text + "\n")}
		literal := d.GoLiteral()
		var got string
		if strings.HasPrefix(literal, `"`) {
			got, _ = strconv.Unquote(literal)
		} else {
			got = strings.ReplaceAll(strings.Trim(literal, "`"), "` + \"`\" + `", "`")
		}
		if got != text {
			t.Errorf("GoLiteral of %q = %s", text, literal)
		}
	}
}
