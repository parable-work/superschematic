package uimodel

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func ptr[T any](v T) *T { return &v }

// formSchema is an input of every kind of field a form holds.
func formSchema() Schemas {
	str := func(name string) *ir.FieldDef {
		return &ir.FieldDef{Name: name, TypeRef: ir.TypeRef{Name: "string"}, Required: true}
	}
	integer := map[string]string{"json_schema": "integer"}
	return Schemas{&ir.Schema{
		Scalars: map[string]*ir.ScalarDef{
			"Temporal.Date":     {Name: "Temporal.Date", LanguagePrimitive: ir.LanguageString},
			"Temporal.DateTime": {Name: "Temporal.DateTime", LanguagePrimitive: ir.LanguageString},
			"Contact.Email":     {Name: "Contact.Email", LanguagePrimitive: ir.LanguageString},
			"Contact.Phone":     {Name: "Contact.Phone", LanguagePrimitive: ir.LanguageString},
			"Code":              {Name: "Code", LanguagePrimitive: ir.LanguageString, MinLength: 2, MaxLength: 8, Pattern: `^[A-Z]+$`},
			"Count":             {Name: "Count", TypeMappings: integer, Minimum: ptr(int64(0))},
			MoneyScalar:         {Name: MoneyScalar, TypeMappings: integer, Minimum: ptr(int64(0))},
			SignedMoneyScalar:   {Name: SignedMoneyScalar, TypeMappings: integer},
			CurrencyScalar:      {Name: CurrencyScalar, TypeMappings: map[string]string{"json_schema": "string"}},
		},
		Enums: map[string]*ir.EnumDef{
			"Color": {Name: "Color", Values: []ir.EnumValueDef{{Name: "Red", SerializedAs: "red"}, {Name: "DeepBlue", Title: "Navy"}}},
		},
		Types: map[string]*ir.TypeDef{
			"Category": {Name: "Category", Fields: []*ir.FieldDef{
				str("name"),
				{Name: "children", TypeRef: ir.TypeRef{Name: "Category", IsArray: true}},
			}},
			"Line": {Name: "Line", Display: &ir.TypeDisplay{Noun: "Line item", CreateLabel: "Add a line"}, Fields: []*ir.FieldDef{str("sku")}},
			"Price": {Name: "Price", Fields: []*ir.FieldDef{
				{Name: "amount", TypeRef: ir.TypeRef{Name: MoneyScalar}, Required: true},
				{Name: "currency", TypeRef: ir.TypeRef{Name: CurrencyScalar}, Required: true},
			}},
			"Input": {Name: "Input", Fields: []*ir.FieldDef{
				{Name: "displayName", TypeRef: ir.TypeRef{Name: "string"}, Required: true, ValidateMinLength: ptr(2), ValidateMaxLength: ptr(80), Description: "Shown to others.\nMore."},
				{Name: "category", TypeRef: ir.TypeRef{Name: "Category"}, Required: true},
				{Name: "lines", TypeRef: ir.TypeRef{Name: "Line", IsArray: true}, ValidateListMin: ptr(2), ValidateListMax: ptr(4)},
				{Name: "notes", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true},
				{Name: "colors", TypeRef: ir.TypeRef{Name: "Color", IsArray: true}},
				{Name: "color", TypeRef: ir.TypeRef{Name: "Color"}, Default: ptr("DeepBlue")},
				{Name: "onlyBlue", TypeRef: ir.TypeRef{Name: "Color"}, ValueRules: ir.ValueRules{ValidateIn: []string{"DeepBlue"}}},
				{Name: "on", TypeRef: ir.TypeRef{Name: "Temporal.Date"}},
				{Name: "at", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}},
				{Name: "email", TypeRef: ir.TypeRef{Name: "Contact.Email"}, Display: &ir.FieldDisplay{Multiline: ptr(true)}},
				{Name: "phone", TypeRef: ir.TypeRef{Name: "Contact.Phone"}},
				{Name: "code", TypeRef: ir.TypeRef{Name: "Code"}, Placeholder: "ABC"},
				{Name: "story", TypeRef: ir.TypeRef{Name: "string"}, Display: &ir.FieldDisplay{Multiline: ptr(true)}},
				{Name: "reason", TypeRef: ir.TypeRef{Name: "string"}, ValidateMaxLength: ptr(LongText)},
				{Name: "pin", TypeRef: ir.TypeRef{Name: "string"}, Secret: true, Default: ptr("0000")},
				{Name: "count", TypeRef: ir.TypeRef{Name: "Count"}, ValidateMax: ptr(9.0), Default: ptr("3")},
				{Name: "ratio", TypeRef: ir.TypeRef{Name: "number"}},
				{Name: "flag", TypeRef: ir.TypeRef{Name: "boolean"}, Default: ptr("true")},
				{Name: "off", TypeRef: ir.TypeRef{Name: "boolean"}, Default: ptr("false")},
				{Name: "labels", TypeRef: ir.TypeRef{Name: "string", IsMap: true}},
				{Name: "either", TypeRef: ir.TypeRef{Name: "Shape"}},
				{Name: "secretNote", TypeRef: ir.TypeRef{Name: "string"}, UIHidden: true},
				{Name: "fee", TypeRef: ir.TypeRef{Name: MoneyScalar}, Display: &ir.FieldDisplay{Currency: &ir.DisplayCurrency{Code: "GBP"}}, Default: ptr("1250")},
				{Name: "refund", TypeRef: ir.TypeRef{Name: SignedMoneyScalar}, Display: &ir.FieldDisplay{Currency: &ir.DisplayCurrency{Code: "EUR"}}},
				{Name: "price", TypeRef: ir.TypeRef{Name: "Price"}},
			}},
		},
	}}
}

// TestAFormHoldsEachKindOfField builds one struct per type, each field of
// its kind, control, reader, rules and default, with the hint a control
// that is not text ignores in the notes.
func TestAFormHoldsEachKindOfField(t *testing.T) {
	schemas := formSchema()
	var notes []string
	forms := NewForms(schemas, func(note string) { notes = append(notes, note) })
	st := forms.StructOf(schemas.ObjectType("Input"))
	if again := forms.StructOf(schemas.ObjectType("Input")); again != st {
		t.Error("a type has one struct wherever it appears")
	}
	fields := map[string]*Field{}
	for _, f := range st.Fields {
		fields[f.Def.Name] = f
	}
	type want struct {
		kind    Kind
		control Control
		read    Read
	}
	for name, w := range map[string]want{
		"displayName": {KindValue, ControlText, ReadText},
		"category":    {KindObject, "", ""},
		"lines":       {KindObjectRows, "", ""},
		"notes":       {KindValueRows, ControlText, ReadText},
		"colors":      {KindGroup, "", ""},
		"color":       {KindValue, ControlSelect, ReadText},
		"on":          {KindValue, ControlDate, ReadText},
		"at":          {KindValue, ControlDateTime, ReadDateTime},
		"email":       {KindValue, ControlEmail, ReadText},
		"phone":       {KindValue, ControlTel, ReadText},
		"code":        {KindValue, ControlText, ReadText},
		"story":       {KindValue, ControlLongText, ReadText},
		"reason":      {KindValue, ControlLongText, ReadText},
		"pin":         {KindValue, ControlPassword, ReadText},
		"count":       {KindValue, ControlNumber, ReadInteger},
		"ratio":       {KindValue, ControlNumber, ReadNumber},
		"flag":        {KindValue, ControlCheckbox, ReadBoolean},
		"labels":      {KindValue, ControlJSON, ReadJSONText},
		"either":      {KindValue, ControlJSON, ReadJSONText},
		"fee":         {KindValue, ControlText, ReadMoney},
		"refund":      {KindValue, ControlText, ReadMoney},
		"price":       {KindObject, "", ""},
	} {
		f := fields[name]
		if got := (want{f.Kind, f.Control, f.Read}); got != w {
			t.Errorf("%s: %+v, want %+v", name, got, w)
		}
	}

	// A field that may hold a part of its enum offers that part.
	if got := fmt.Sprint(fields["onlyBlue"].Options, fields["color"].Options); got != "[{DeepBlue Navy}] [{red Red} {DeepBlue Navy}]" {
		t.Errorf("the options are %s", got)
	}

	// Labels and hints.
	for name, label := range map[string]string{
		"displayName": "Display name", "at": "At (UTC)", "labels": "Labels (JSON)", "fee": "Fee (GBP)", "refund": "Refund (EUR)",
	} {
		if got := fields[name].Label; got != label {
			t.Errorf("%s: label %q, want %q", name, got, label)
		}
	}
	if got := fields["displayName"].Hint; got != "Shown to others." {
		t.Errorf("a hint is the description's first line: %q", got)
	}
	if amount := fields["price"].Child.Fields[0]; amount.Read != ReadMinorAmount || amount.Hint != "In minor units of Currency" || amount.Currency != "" {
		t.Errorf("an amount whose currency is a field is read as minor units: %+v", amount)
	}

	// Rules: lengths and a pattern a browser reads as the server does, a
	// number's step and bounds, and a placeholder.
	if got := fields["displayName"].Rules; *got.MinLength != 2 || *got.MaxLength != 80 || got.Pattern != "" {
		t.Errorf("displayName rules %+v", got)
	}
	if got := fields["code"].Rules; *got.MinLength != 2 || *got.MaxLength != 8 || got.Pattern != `^[A-Z]+$` || got.Placeholder != "ABC" {
		t.Errorf("a scalar's rules are its field's: %+v", got)
	}
	if got := fields["count"].Rules; got.Step != "1" || *got.Min != 0 || *got.Max != 9 {
		t.Errorf("count rules %+v", got)
	}
	if got := fields["ratio"].Rules; got.Step != "any" || got.Min != nil {
		t.Errorf("ratio rules %+v", got)
	}

	// Choices: a shown text or number control takes the app's; a hidden
	// field, a select, an amount in a literal currency and JSON text none.
	for name, want := range map[string]bool{
		"displayName": true, "count": true, "email": true, "secretNote": false, "color": false, "fee": false, "labels": false, "on": false, "flag": false,
	} {
		if got := fields[name].Choosable; got != want {
			t.Errorf("%s: choosable %v, want %v", name, got, want)
		}
	}

	// Money: signed only when the bounds take a negative amount.
	if f := fields["fee"]; f.Currency != "GBP" || f.Signed {
		t.Errorf("fee: %s signed %v", f.Currency, f.Signed)
	}
	if f := fields["refund"]; f.Currency != "EUR" || !f.Signed {
		t.Errorf("refund: %s signed %v", f.Currency, f.Signed)
	}

	// Defaults: an enum's member's serialized value, an amount's minor
	// units, a true boolean; none for a secret or a false boolean.
	if d := fields["color"].Default; d == nil || d.Text != "DeepBlue" {
		t.Errorf("color default %+v", d)
	}
	if d := fields["fee"].Default; d == nil || d.Minor == nil || *d.Minor != 1250 {
		t.Errorf("fee default %+v", d)
	}
	if d := fields["flag"].Default; d == nil || !d.Checked() {
		t.Errorf("flag default %+v", d)
	}
	if d := fields["count"].Default; d == nil || d.Text != "3" || d.Minor != nil {
		t.Errorf("count default %+v", d)
	}
	for _, name := range []string{"pin", "off"} {
		if d := fields[name].Default; d != nil {
			t.Errorf("%s: default %+v, want none", name, d)
		}
	}

	// Rows: bounds, the rows a new form starts with, and their labels.
	if f := fields["lines"]; f.Min != 2 || *f.Max != 4 || f.Start != 2 || f.Limit() != 4 || f.RowLabel != "Line item" || f.AddLabel != "Add a line" {
		t.Errorf("lines: min %d max %d start %d limit %d row %q add %q", f.Min, *f.Max, f.Start, f.Limit(), f.RowLabel, f.AddLabel)
	}
	if f := fields["notes"]; f.Start != 1 || f.Limit() != MaxRows || f.RowLabel != "Notes" || f.AddLabel != "Add" {
		t.Errorf("notes: start %d limit %d row %q add %q", f.Start, f.Limit(), f.RowLabel, f.AddLabel)
	}
	if got := fmt.Sprint(fields["colors"].Options); got != "[{red Red} {DeepBlue Navy}]" {
		t.Errorf("colors options %s", got)
	}
	if !fields["secretNote"].Hidden || fields["pin"].Required || !fields["displayName"].Required {
		t.Error("hidden and required follow the field")
	}

	// A type that nests itself holds the nesting field as JSON text.
	if children := forms.StructOf(schemas.ObjectType("Category")).Fields[1]; children.Control != ControlJSON || children.Child != nil {
		t.Errorf("Category.children: %+v, want JSON text", children)
	}
	if want := []string{"Input.email: @display multiline is ignored: its control is an email input"}; !reflect.DeepEqual(notes, want) {
		t.Errorf("notes %q, want %q", notes, want)
	}
}

// TestTheLabelRules: an enum member by its title, else its name in words;
// two members one label, ignoring case; a type's noun; a label inside a
// sentence.
func TestTheLabelRules(t *testing.T) {
	enum := &ir.EnumDef{Name: "OrderStatus", Values: []ir.EnumValueDef{
		{Name: "OnHold", SerializedAs: "on_hold"},
		{Name: "Paused", Title: "On hold", SerializedAs: "paused"},
		{Name: "InTransit", Title: "On its way"},
		{Name: "ON_HOLD"},
	}}
	if got := fmt.Sprint(EnumOptions(enum)); got != "[{on_hold On hold} {paused On hold} {InTransit On its way} {ON_HOLD ON HOLD}]" {
		t.Errorf("EnumOptions = %s", got)
	}
	want := []SharedLabel{{"OnHold", "Paused", "On hold"}, {"OnHold", "ON_HOLD", "On hold"}}
	if got := SharedLabels(enum); !reflect.DeepEqual(got, want) {
		t.Errorf("SharedLabels = %+v, want %+v", got, want)
	}
	if got := Noun(&ir.TypeDef{Name: "OrderView"}); got != "Order view" {
		t.Errorf("Noun = %q", got)
	}
	if got := Noun(&ir.TypeDef{Name: "OrderView", Display: &ir.TypeDisplay{Noun: "Order"}}); got != "Order" {
		t.Errorf("Noun of a @display noun = %q", got)
	}
	for label, want := range map[string]string{"Project": "project", "API key": "API key", "": ""} {
		if got := LowerFirst(label); got != want {
			t.Errorf("LowerFirst(%q) = %q, want %q", label, got, want)
		}
	}
	if got := FieldLabel(&ir.FieldDef{Name: "postalCode", Title: "ZIP"}); got != "ZIP" {
		t.Errorf("FieldLabel of a titled field = %q", got)
	}
}

// TestTheDisplayRules: a record leaves out a hidden or secret field; a
// type's title and summary are its own fields a @display names, by name or
// JSON key.
func TestTheDisplayRules(t *testing.T) {
	typeDef := &ir.TypeDef{Name: "Order", Display: &ir.TypeDisplay{TitleField: "ref", SummaryFields: []string{"total", "createdBy", "ref"}}, Fields: []*ir.FieldDef{
		{Name: "reference", JSONTag: "ref"},
		{Name: "total"},
		{Name: "token", Secret: true},
		{Name: "internal", UIHidden: true},
	}}
	if got := TitleField(typeDef); got == nil || got.Name != "reference" {
		t.Errorf("TitleField = %+v", got)
	}
	var summary []string
	for _, f := range SummaryFields(typeDef) {
		summary = append(summary, f.Name)
	}
	if got := strings.Join(summary, ","); got != "total,reference" {
		t.Errorf("SummaryFields = %s: createdBy, a behavior's field, is left out", got)
	}
	var shown []string
	for _, f := range typeDef.Fields {
		if Shown(f) {
			shown = append(shown, f.Name)
		}
	}
	if got := strings.Join(shown, ","); got != "reference,total" {
		t.Errorf("Shown = %s", got)
	}
	if TitleField(&ir.TypeDef{Name: "Bare"}) != nil || SummaryFields(&ir.TypeDef{Name: "Bare"}) != nil {
		t.Error("a type without a @display has no title and no summary")
	}
}

// TestALeafIsTheJSONItIsSentAs reads an enum as a string and a scalar by
// its JSON Schema type, else its language primitive.
func TestALeafIsTheJSONItIsSentAs(t *testing.T) {
	schemas := formSchema()
	for name, want := range map[string]Leaf{
		"string": LeafString, "number": LeafNumber, "boolean": LeafBoolean,
		"Color": LeafString, "Count": LeafInteger, "Contact.Email": LeafString,
		"Input": LeafJSON, "Shape": LeafJSON,
	} {
		if got := schemas.Leaf(name); got != want {
			t.Errorf("Leaf(%s) = %v, want %v", name, got, want)
		}
	}
}
