package verify

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// displaySchema is a General schema whose Ticket type composes Workflow
// and Comments and declares the display change gives it, with a field of
// each kind a title may or may not be.
func displaySchema(change func(*ir.TypeDef)) *ir.Schema {
	schema := ir.NewSchema("tickets", ir.SchemaKindGeneral)
	schema.Scalars["Identity.Name"] = &ir.ScalarDef{Name: "Identity.Name", LanguagePrimitive: ir.LanguageString}
	schema.Scalars["Generic.JSON"] = &ir.ScalarDef{Name: "Generic.JSON", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"json_schema": "any"}}
	schema.Scalars["Embedding.Vector"] = &ir.ScalarDef{Name: "Embedding.Vector", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"json_schema": "array"}}
	schema.Scalars["Generic.Int64"] = &ir.ScalarDef{Name: "Generic.Int64", LanguagePrimitive: ir.LanguageNumber}
	td := &ir.TypeDef{
		Name:  "Ticket",
		Owner: "src/ticket.schema.json",
		Role:  ir.RoleEmbeddedStruct,
		Behaviors: []ir.BehaviorRef{
			{Name: "Workflow", Config: json.RawMessage(`{"states":["todo","doing","done"],"transitions":[{"from":"todo","to":"doing"},{"from":"doing","to":"done","permission":"tickets.close"}]}`)},
			{Name: "Comments"},
		},
		Fields: []*ir.FieldDef{
			{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "owner", TypeRef: ir.TypeRef{Name: "Identity.Name"}},
			{Name: "legacy", JSONTag: "legacyTitle", TypeRef: ir.TypeRef{Name: "string"}},
			{Name: "tags", TypeRef: ir.TypeRef{Name: "string", IsArray: true}},
			{Name: "labels", TypeRef: ir.TypeRef{Name: "string", IsMap: true}},
			{Name: "points", TypeRef: ir.TypeRef{Name: "Generic.Int64"}},
			{Name: "payload", TypeRef: ir.TypeRef{Name: "Generic.JSON"}},
			{Name: "vector", TypeRef: ir.TypeRef{Name: "Embedding.Vector"}},
			{Name: "token", TypeRef: ir.TypeRef{Name: "string"}, Secret: true},
			{Name: "internal", TypeRef: ir.TypeRef{Name: "string"}, UIHidden: true},
		},
		Display: &ir.TypeDisplay{
			Noun:          "Ticket",
			TitleField:    "title",
			SummaryFields: []string{"Workflow.status", "Comments.messages", "owner"},
			States:        map[string]ir.DisplayState{"todo": {Label: "To do"}, "doing": {Label: "Do", ActiveForm: "Doing", Tone: ir.DisplayToneActive}},
			Transitions:   map[string]map[string]string{"todo": {"doing": "Start"}, "doing": {"done": "Finish"}},
		},
	}
	if change != nil {
		change(td)
	}
	schema.Types["Ticket"] = td
	return schema
}

// D48: the loader holds a display to its type in every form: its title to
// one of the type's own single text fields, its summary fields to the
// type's own and its behaviors', both to fields a reader is shown, and its
// states and transitions to its Workflow's config.
func TestDisplaysVerify(t *testing.T) {
	reg := registry.New(naming.Naming{})
	title := func(name string) func(*ir.TypeDef) {
		return func(td *ir.TypeDef) { td.Display.TitleField = name }
	}
	const prefix = "src/ticket.schema.json: type Ticket: @display "
	const fields = " (fields: title, owner, legacy, tags, labels, points, payload, vector, token, internal)"
	const text = "; a title is a single text value: a string, or a scalar whose values are strings"
	for _, test := range []struct {
		name   string
		change func(*ir.TypeDef)
		want   []string
	}{
		{"accepted", nil, nil},
		{"a scalar title whose values are strings", title("owner"), nil},
		{"a title by its JSON key", title("legacyTitle"), nil},
		{"no display", func(td *ir.TypeDef) { td.Display = nil }, nil},
		{"a title that is no field", title("ghost"), []string{prefix + `titleField "ghost" is not a field of the type` + fields}},
		{"a title a behavior adds", title("Workflow.status"), []string{prefix + `titleField "Workflow.status" is a field behavior Workflow adds; a title is one of the type's own fields` + fields}},
		{"a list title", title("tags"), []string{prefix + "titleField tags has type string[]" + text}},
		{"a map title", title("labels"), []string{prefix + "titleField labels has type a map of string" + text}},
		{"a number title", title("points"), []string{prefix + "titleField points has type Generic.Int64" + text}},
		{"a JSON title", title("payload"), []string{prefix + "titleField payload has type Generic.JSON" + text}},
		{"an array scalar title", title("vector"), []string{prefix + "titleField vector has type Embedding.Vector" + text}},
		{"a secret title", title("token"), []string{prefix + "titleField names field token, which is secret"}},
		{"a hidden title", title("internal"), []string{prefix + "titleField names field internal, which is @uiHidden"}},
		{"summary fields that are no fields", func(td *ir.TypeDef) { td.Display.SummaryFields = []string{"owner", "ghost", "Workflow.status"} },
			[]string{prefix + `summaryFields lists "ghost", which is not a field of the type or of its behaviors` + fields}},
		// A behavior's field is named by its qualified name: its bare name
		// is no field of the type's.
		{"a behavior's field by its bare name", func(td *ir.TypeDef) { td.Display.SummaryFields = []string{"status"} },
			[]string{prefix + `summaryFields lists "status", which is not a field of the type or of its behaviors` + fields + `; a behavior's field is named by its qualified name: Workflow.status`}},
		{"a secret summary field", func(td *ir.TypeDef) { td.Display.SummaryFields = []string{"token"} },
			[]string{prefix + "summaryFields names field token, which is secret"}},
		{"unknown states and transitions", func(td *ir.TypeDef) {
			td.Display.States["lost"] = ir.DisplayState{Label: "Lost"}
			td.Display.Transitions["done"] = map[string]string{"todo": "Reopen"}
			td.Display.Transitions["todo"]["done"] = "Skip"
		}, []string{
			prefix + `states labels "lost", which is not a state of its Workflow (todo, doing, done)`,
			prefix + "transitions labels the move from done to todo, which is not a transition of its Workflow",
			prefix + "transitions labels the move from todo to done, which is not a transition of its Workflow",
		}},
		{"states without Workflow", func(td *ir.TypeDef) {
			td.Behaviors = td.Behaviors[1:]
			td.Display.SummaryFields = []string{"Comments.messages"}
		}, []string{prefix + "states and transitions label a Workflow's; the type does not compose Workflow"}},
		{"transitions alone without Workflow", func(td *ir.TypeDef) {
			td.Behaviors = nil
			td.Display.SummaryFields = nil
			td.Display.States = nil
		}, []string{prefix + "states and transitions label a Workflow's; the type does not compose Workflow"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var got []string
			for _, d := range Run(displaySchema(test.change), Input{Registry: reg}).Errors {
				got = append(got, d.Error())
			}
			if strings.Join(got, "\n") != strings.Join(test.want, "\n") {
				t.Fatalf("errors:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(test.want, "\n"))
			}
		})
	}
}

// TestDisplayFieldAnchoredWorkflow verifies that @display states, transitions,
// and qualified summaryFields entries such as Workflow.status pass on a DB
// table after lowering Workflow to a field anchor and other behaviors to
// implements.
func TestDisplayFieldAnchoredWorkflow(t *testing.T) {
	reg := registry.New(naming.Naming{})
	makeDB := func(change func(*ir.TypeDef)) *ir.Schema {
		schema := ir.NewSchema("tickets-db", ir.SchemaKindDB)
		td := &ir.TypeDef{
			Name:  "Ticket",
			Owner: "src/ticket.schema.json",
			Role:  ir.RoleDBTable,
			Behaviors: []ir.BehaviorRef{
				{Name: "Workflow", Field: "status", Config: json.RawMessage(`{"states":["todo","doing","done"],"transitions":[{"from":"todo","to":"doing"},{"from":"doing","to":"done"}]}`)},
				{Name: "Comments", Implements: true},
			},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Key: true},
				{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				{Name: "status", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Behavior: &ir.FieldBehavior{Use: "status", Behavior: "Workflow", Field: "status"}},
			},
			Display: &ir.TypeDisplay{
				Noun:          "Ticket",
				TitleField:    "title",
				SummaryFields: []string{"Workflow.status", "status", "Comments.messages"},
				States:        map[string]ir.DisplayState{"todo": {Label: "To do"}, "doing": {Label: "Do", ActiveForm: "Doing", Tone: ir.DisplayToneActive}},
				Transitions:   map[string]map[string]string{"todo": {"doing": "Start"}, "doing": {"done": "Finish"}},
			},
		}
		if change != nil {
			change(td)
		}
		schema.Types["Ticket"] = td
		return schema
	}
	const prefix = "src/ticket.schema.json: type Ticket: @display "
	for _, tc := range []struct {
		name   string
		change func(*ir.TypeDef)
		want   []string
	}{
		{"accepted", nil, nil},
		{"unknown state and transition", func(td *ir.TypeDef) {
			td.Display.States["lost"] = ir.DisplayState{Label: "Lost"}
			td.Display.Transitions["done"] = map[string]string{"todo": "Reopen"}
		}, []string{
			prefix + `states labels "lost", which is not a state of its Workflow (todo, doing, done)`,
			prefix + "transitions labels the move from done to todo, which is not a transition of its Workflow",
		}},
		{"qualified behavior field as titleField refused", func(td *ir.TypeDef) {
			td.Display.TitleField = "Workflow.status"
		}, []string{prefix + `titleField "Workflow.status" is a field behavior Workflow adds; a title is one of the type's own fields (fields: id, title, status)`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, d := range Run(makeDB(tc.change), Input{Registry: reg}).Errors {
				got = append(got, d.Error())
			}
			if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Fatalf("errors:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// D48, amended: a field's @display multiline is for a field that holds
// text, or a list of text, and is not secret, in every form.
func TestFieldDisplaysVerify(t *testing.T) {
	reg := registry.New(naming.Naming{})
	yes, no := true, false
	const prefix = "src/ticket.schema.json: type Ticket: field "
	for _, test := range []struct {
		name      string
		field     string
		multiline *bool
		want      []string
	}{
		{"a string", "title", &yes, nil},
		{"a string on one line", "title", &no, nil},
		{"a scalar whose values are strings", "owner", &yes, nil},
		{"a list of text", "tags", &yes, nil},
		{"a field that is hidden", "internal", &yes, nil},
		{"a map", "labels", &yes, []string{prefix + "labels takes @display multiline, which is for text, but it is a map of string"}},
		{"a number", "points", &no, []string{prefix + "points takes @display multiline, which is for text, but it is Generic.Int64"}},
		{"any JSON", "payload", &yes, []string{prefix + "payload takes @display multiline, which is for text, but it is Generic.JSON"}},
		{"an array scalar", "vector", &yes, []string{prefix + "vector takes @display multiline, which is for text, but it is Embedding.Vector"}},
		{"a secret", "token", &yes, []string{prefix + "token takes @display multiline, but it is secret, a password input"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			schema := displaySchema(func(td *ir.TypeDef) {
				for _, f := range td.Fields {
					if f.Name == test.field {
						f.Display = &ir.FieldDisplay{Multiline: test.multiline}
					}
				}
			})
			var got []string
			for _, d := range Run(schema, Input{Registry: reg}).Errors {
				got = append(got, d.Error())
			}
			if strings.Join(got, "\n") != strings.Join(test.want, "\n") {
				t.Fatalf("errors:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(test.want, "\n"))
			}
		})
	}

	// An input type's fields are held to the same rule.
	schema := displaySchema(nil)
	schema.Inputs["LoginInput"] = &ir.TypeDef{Name: "LoginInput", Owner: "src/login.schema.json", Role: ir.RoleAPIInput, Fields: []*ir.FieldDef{
		{Name: "password", TypeRef: ir.TypeRef{Name: "string"}, Secret: true, Display: &ir.FieldDisplay{Multiline: &yes}},
	}}
	var got []string
	for _, d := range Run(schema, Input{Registry: reg}).Errors {
		got = append(got, d.Error())
	}
	if want := "src/login.schema.json: type LoginInput: field password takes @display multiline, but it is secret, a password input"; strings.Join(got, "\n") != want {
		t.Fatalf("errors:\n%s\nwant:\n%s", strings.Join(got, "\n"), want)
	}

	// So are a configurable trait's config fields, which Schema.Validate
	// holds to a field display's shape.
	schema = displaySchema(nil)
	schema.Types["Auditable"] = &ir.TypeDef{Name: "Auditable", Owner: "src/auditable.schema.json", Role: ir.RoleTrait, TraitConfig: &ir.TraitConfigSchema{Fields: []*ir.FieldDef{
		{Name: "note", TypeRef: ir.TypeRef{Name: "string"}, Display: &ir.FieldDisplay{Multiline: &yes}},
		{Name: "level", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Display: &ir.FieldDisplay{Multiline: &yes}},
		{Name: "secret", TypeRef: ir.TypeRef{Name: "string"}, Secret: true, Display: &ir.FieldDisplay{Multiline: &no}},
	}}}
	got = nil
	for _, d := range Run(schema, Input{Registry: reg}).Errors {
		got = append(got, d.Error())
	}
	want := []string{
		"src/auditable.schema.json: type Auditable: trait config field level takes @display multiline, which is for text, but it is Generic.Int64",
		"src/auditable.schema.json: type Auditable: trait config field secret takes @display multiline, but it is secret, a password input",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("errors:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// D48, amended: a field's @display currency is for a field that holds an
// amount in minor units, an integer scalar or a list of them, and names
// an active ISO 4217 code in capitals or a field of the same type that
// holds a single text value, in every form.
func TestFieldDisplayCurrenciesVerify(t *testing.T) {
	reg := registry.New(naming.Naming{})
	const prefix = "src/price.schema.json: type Price: field "
	integer := map[string]string{"json_schema": "integer"}
	schema := func(currency ir.DisplayCurrency, field string) *ir.Schema {
		schema := ir.NewSchema("prices", ir.SchemaKindGeneral)
		schema.Scalars["Finance.Money"] = &ir.ScalarDef{Name: "Finance.Money", LanguagePrimitive: ir.LanguageNumber, TypeMappings: integer}
		schema.Scalars["Generic.Int64"] = &ir.ScalarDef{Name: "Generic.Int64", LanguagePrimitive: ir.LanguageNumber, TypeMappings: integer}
		schema.Scalars["Generic.Float64"] = &ir.ScalarDef{Name: "Generic.Float64", LanguagePrimitive: ir.LanguageNumber, TypeMappings: map[string]string{"json_schema": "number"}}
		schema.Scalars["Finance.Currency"] = &ir.ScalarDef{Name: "Finance.Currency", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"json_schema": "string"}}
		td := &ir.TypeDef{Name: "Price", Owner: "src/price.schema.json", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
			{Name: "amount", TypeRef: ir.TypeRef{Name: "Finance.Money"}, Required: true},
			{Name: "cents", TypeRef: ir.TypeRef{Name: "Generic.Int64"}},
			{Name: "fee", JSONTag: "currency", TypeRef: ir.TypeRef{Name: "Generic.Int64"}},
			{Name: "tiers", TypeRef: ir.TypeRef{Name: "Finance.Money", IsArray: true}},
			{Name: "byRegion", TypeRef: ir.TypeRef{Name: "Finance.Money", IsMap: true}},
			{Name: "rate", TypeRef: ir.TypeRef{Name: "Generic.Float64"}},
			{Name: "note", TypeRef: ir.TypeRef{Name: "string"}},
			{Name: "currency", TypeRef: ir.TypeRef{Name: "Finance.Currency"}},
			{Name: "code", JSONTag: "currencyCode", TypeRef: ir.TypeRef{Name: "string"}},
			{Name: "codes", TypeRef: ir.TypeRef{Name: "Finance.Currency", IsArray: true}},
		}}
		for _, f := range td.Fields {
			if f.Name == field {
				f.Display = &ir.FieldDisplay{Currency: &currency}
			}
		}
		schema.Types["Price"] = td
		return schema
	}
	for _, test := range []struct {
		name     string
		field    string
		currency ir.DisplayCurrency
		want     []string
	}{
		{"money in a code", "amount", ir.DisplayCurrency{Code: "GBP"}, nil},
		{"an integer in a code without minor units", "cents", ir.DisplayCurrency{Code: "XAU"}, nil},
		{"a list of money in a field", "tiers", ir.DisplayCurrency{Field: "currency"}, nil},
		{"money in a text field by its JSON key", "amount", ir.DisplayCurrency{Field: "currencyCode"}, nil},
		{"money in a text field by its name", "amount", ir.DisplayCurrency{Field: "code"}, nil},
		{"a name before another field's JSON key", "amount", ir.DisplayCurrency{Field: "currency"}, nil},
		{"a map of money", "byRegion", ir.DisplayCurrency{Code: "GBP"}, []string{prefix + "byRegion takes @display currency, which is for an amount in minor units, but it is a map of Finance.Money"}},
		{"a number", "rate", ir.DisplayCurrency{Code: "GBP"}, []string{prefix + "rate takes @display currency, which is for an amount in minor units, but it is Generic.Float64"}},
		{"text", "note", ir.DisplayCurrency{Code: "GBP"}, []string{prefix + "note takes @display currency, which is for an amount in minor units, but it is string"}},
		{"a code no list carries", "amount", ir.DisplayCurrency{Code: "XYZ"}, []string{prefix + `amount takes @display currency "XYZ", which is not an active ISO 4217 currency code`}},
		{"a withdrawn code", "amount", ir.DisplayCurrency{Code: "HRK"}, []string{prefix + `amount takes @display currency "HRK", which is not an active ISO 4217 currency code`}},
		{"a field the type lacks", "amount", ir.DisplayCurrency{Field: "money"}, []string{prefix + `amount takes @display currency { field: "money" }, which is not a field of the type (fields: cents, fee, tiers, byRegion, rate, note, currency, code, codes)`}},
		{"the amount itself", "cents", ir.DisplayCurrency{Field: "cents"}, []string{prefix + `cents takes @display currency { field: "cents" }, which is the amount itself; the currency is another field of the type`}},
		{"a field that holds no text", "amount", ir.DisplayCurrency{Field: "cents"}, []string{prefix + `amount takes @display currency { field: "cents" }, which is Generic.Int64; a currency field holds a single Finance.Currency or text value`}},
		{"a list of currencies", "amount", ir.DisplayCurrency{Field: "codes"}, []string{prefix + `amount takes @display currency { field: "codes" }, which is Finance.Currency[]; a currency field holds a single Finance.Currency or text value`}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var got []string
			for _, d := range Run(schema(test.currency, test.field), Input{Registry: reg}).Errors {
				got = append(got, d.Error())
			}
			if strings.Join(got, "\n") != strings.Join(test.want, "\n") {
				t.Fatalf("errors:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(test.want, "\n"))
			}
		})
	}
}
