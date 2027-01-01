package typegen

import (
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
)

// TestAMemberThatTakesNullKeepsItsDefault: a member of an update's body
// whose null is a value of its own (ir.FieldDef.TakesNull) is an
// InputField[T], which holds the member's default as its value: the
// constructor and a key left out give it, and a null is null. A value Go
// has no literal of gives none, whatever go.optional_zero says.
func TestAMemberThatTakesNullKeepsItsDefault(t *testing.T) {
	for _, zero := range []string{naming.GoOptionalOmit, naming.GoOptionalKeep} {
		t.Run(zero, func(t *testing.T) {
			schema := loadJSONService(t, "takes-null-default", map[string]any{
				"scalars": map[string]any{
					"Generic.JSON":  map[string]any{"name": "Generic.JSON", "languagePrimitive": "string"},
					"Generic.Int64": map[string]any{"name": "Generic.Int64", "languagePrimitive": "number"},
					"Identity.Name": map[string]any{"name": "Identity.Name", "languagePrimitive": "string"},
					"Identity.UUID": map[string]any{"name": "Identity.UUID", "languagePrimitive": "string"},
				},
				"enums": map[string]any{
					"Stage": map[string]any{"name": "Stage", "values": []any{
						map[string]any{"name": "Draft", "serializedAs": "draft"},
						map[string]any{"name": "Final", "serializedAs": "final"},
					}},
				},
				"types": map[string]any{
					"UpdateCard": map[string]any{"name": "UpdateCard", "role": "EmbeddedStruct", "jsonField": true, "fields": []any{
						map[string]any{"name": "note", "typeRef": map[string]any{"name": "string"}, "default": "b"},
						map[string]any{"name": "pinned", "typeRef": map[string]any{"name": "boolean"}, "default": "true"},
						map[string]any{"name": "points", "typeRef": map[string]any{"name": "number"}, "default": "1.5"},
						map[string]any{"name": "count", "typeRef": map[string]any{"name": "Generic.Int64"}, "default": "3"},
						map[string]any{"name": "owner", "typeRef": map[string]any{"name": "Identity.Name"}, "default": "Ada"},
						map[string]any{"name": "stage", "typeRef": map[string]any{"name": "Stage"}, "default": "final"},
						map[string]any{"name": "data", "typeRef": map[string]any{"name": "Generic.JSON"}, "default": `{"a":1}`},
						map[string]any{"name": "tags", "typeRef": map[string]any{"name": "string", "isArray": true}, "default": "[]"},
						map[string]any{"name": "parentId", "typeRef": map[string]any{"name": "Identity.UUID"}, "default": "018f0000-0000-7000-8000-000000000001"},
						map[string]any{"name": "plain", "typeRef": map[string]any{"name": "string"}},
					}},
				},
			})
			for _, f := range schema.Types["UpdateCard"].Fields {
				f.TakesNull = true
			}
			n := naming.Default()
			n.Go.OptionalZero = zero
			output, err := Generate(schema, Options{
				SchemaName: "takes-null-default",
				ModulePath: "example.com/schemas/types/go/takes-null-default",
				Naming:     n,
				Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
			})
			if err != nil {
				t.Fatal(err)
			}
			runGeneratedModuleTest(t, output, "takes_null_default", takesNullDefaultProgram)
		})
	}
}

// takesNullDefaultProgram reads each member of UpdateCard back as the JSON
// of a value the constructor made, and of one decoded with the member left
// out, null and set.
const takesNullDefaultProgram = `package types

import (
	"encoding/json"
	"testing"
)

func TestDefaults(t *testing.T) {
	read := func(name string, card *UpdateCard) string {
		t.Helper()
		text, err := json.Marshal(card)
		if err != nil {
			t.Fatal(err)
		}
		var members map[string]json.RawMessage
		if err := json.Unmarshal(text, &members); err != nil {
			t.Fatal(err)
		}
		if member, ok := members[name]; ok {
			return string(member)
		}
		return "left out"
	}
	for name, test := range map[string]struct{ unset, sent string }{
		"note":     {` + "`\"b\"`, `\"c\"`" + `},
		"pinned":   {"true", "false"},
		"points":   {"1.5", "0"},
		"count":    {"3", "0"},
		"owner":    {` + "`\"Ada\"`, `\"Grace\"`" + `},
		"stage":    {` + "`\"final\"`, `\"draft\"`" + `},
		"data":     {` + "`{\"a\":1}`, `[2]`" + `},
		"tags":     {"[]", ` + "`[\"x\"]`" + `},
		"parentId": {"left out", ` + "`\"2wLIRxqmq3AUo6vl2OW38\"`" + `},
		"plain":    {"left out", ` + "`\"\"`" + `},
	} {
		if got := read(name, NewUpdateCard()); got != test.unset {
			t.Errorf("%s of the constructor is %s, want %s", name, got, test.unset)
		}
		for body, want := range map[string]string{
			"{}": test.unset,
			` + "`{\"` + name + `\":null}`" + `: "null",
			` + "`{\"` + name + `\":` + test.sent + `}`" + `: test.sent,
		} {
			var card UpdateCard
			if err := json.Unmarshal([]byte(body), &card); err != nil {
				t.Errorf("%s: %v", body, err)
				continue
			}
			if got := read(name, &card); got != want {
				t.Errorf("%s of %s is %s, want %s", name, body, got, want)
			}
		}
	}
}
`
