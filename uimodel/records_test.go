package uimodel

import (
	"errors"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// recordSchema is an order of every shape a record shows, and a category
// that nests itself.
func recordSchema() Schemas {
	schemas := formSchema()
	schema := schemas[0]
	schema.Types["Address"] = &ir.TypeDef{Name: "Address", Display: &ir.TypeDisplay{TitleField: "city"}, Fields: []*ir.FieldDef{
		{Name: "city", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	schema.Types["Order"] = &ir.TypeDef{
		Name:        "Order",
		Description: "An order.\nPlaced by a customer.",
		Display:     &ir.TypeDisplay{Noun: "Purchase", TitleField: "customer", SummaryFields: []string{"customer", "total", "missing"}},
		Fields: []*ir.FieldDef{
			{Name: "customer", Title: "Customer", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "color", TypeRef: ir.TypeRef{Name: "Color"}, Required: true},
			{Name: "on", TypeRef: ir.TypeRef{Name: "Temporal.Date"}},
			{Name: "at", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}, Required: true},
			{Name: "total", TypeRef: ir.TypeRef{Name: MoneyScalar}, Required: true},
			{Name: "currency", TypeRef: ir.TypeRef{Name: CurrencyScalar}, Required: true},
			{Name: "fee", TypeRef: ir.TypeRef{Name: "Count"}, Display: &ir.FieldDisplay{Currency: &ir.DisplayCurrency{Code: "JPY"}}},
			{Name: "count", TypeRef: ir.TypeRef{Name: "Count"}},
			{Name: "paid", TypeRef: ir.TypeRef{Name: "boolean"}},
			{Name: "address", TypeRef: ir.TypeRef{Name: "Address"}},
			{Name: "tags", TypeRef: ir.TypeRef{Name: "string", IsArray: true}},
			{Name: "grid", TypeRef: ir.TypeRef{Name: "Count", IsArray: true, IsArrayOfArrays: true}},
			{Name: "labels", TypeRef: ir.TypeRef{Name: "string", IsMap: true}},
			{Name: "either", TypeRef: ir.TypeRef{Name: "Shape"}},
			{Name: "token", TypeRef: ir.TypeRef{Name: "string"}, Secret: true},
			{Name: "internal", TypeRef: ir.TypeRef{Name: "string"}, UIHidden: true},
		},
	}
	// A refund whose currency field is secret: the record does not hold
	// it, so the amount shows as a number.
	schema.Types["Refund"] = &ir.TypeDef{Name: "Refund", Fields: []*ir.FieldDef{
		{Name: "amount", TypeRef: ir.TypeRef{Name: MoneyScalar}, Required: true},
		{Name: "currency", TypeRef: ir.TypeRef{Name: CurrencyScalar}, Secret: true},
	}}
	return schemas
}

// TestARecordShowsEachShape builds one record per type: the fields it
// holds, each by its shape, its noun, doc, title and summary.
func TestARecordShowsEachShape(t *testing.T) {
	schemas := recordSchema()
	records := NewRecords(schemas)
	rec := records.RecordOf(schemas.ObjectType("Order"))
	if again := records.RecordOf(schemas.ObjectType("Order")); again != rec {
		t.Error("a type has one record wherever it appears")
	}
	if rec.Noun != "Purchase" || rec.Doc != "An order." {
		t.Errorf("noun %q, doc %q", rec.Noun, rec.Doc)
	}
	fields := map[string]*RecordField{}
	var names []string
	for _, f := range rec.Fields {
		fields[f.Def.Name] = f
		names = append(names, f.Def.Name)
	}
	if got := strings.Join(names, ","); got != "customer,color,on,at,total,currency,fee,count,paid,address,tags,grid,labels,either" {
		t.Errorf("fields %s: a secret or @uiHidden field is left out", got)
	}
	for name, kind := range map[string]ShapeKind{
		"customer": ShapeText, "color": ShapeEnum, "on": ShapeDate, "at": ShapeDateTime,
		"total": ShapeMoney, "currency": ShapeText, "fee": ShapeMoney, "count": ShapeNumber,
		"paid": ShapeBoolean, "address": ShapeObject, "tags": ShapeList, "grid": ShapeList,
		"labels": ShapeMap, "either": ShapeJSON,
	} {
		if got := fields[name].Shape.Kind; got != kind {
			t.Errorf("%s: shape %s, want %s", name, got, kind)
		}
	}
	if c := fields["total"].Shape.Currency; c.Field == nil || c.Field.Name != "currency" {
		t.Errorf("total's currency: %+v, want the currency field", c)
	}
	if c := fields["fee"].Shape.Currency; c.Code != "JPY" {
		t.Errorf("fee's currency: %+v, want JPY", c)
	}
	if grid := fields["grid"].Shape; grid.Elem.Kind != ShapeList || grid.Elem.Elem.Kind != ShapeNumber {
		t.Errorf("grid: a list of lists of numbers, got %+v", grid)
	}
	if labels := fields["labels"].Shape; labels.Elem.Kind != ShapeText {
		t.Errorf("labels: a map of text, got %+v", labels)
	}
	if opts := fields["color"].Shape.Options; len(opts) != 2 || opts[1].Label != "Navy" {
		t.Errorf("color's options: %+v", opts)
	}
	if address := fields["address"].Shape.Object; address == nil || address.Title == nil || address.Title.Def.Name != "city" {
		t.Errorf("address: the record of Address, titled by city, got %+v", address)
	}
	if !fields["on"].Optional || fields["at"].Optional {
		t.Error("an optional field is optional, a required one is not")
	}
	if rec.Title == nil || rec.Title.Def.Name != "customer" {
		t.Errorf("title: %+v, want customer", rec.Title)
	}
	var summary []string
	for _, f := range rec.Summary {
		summary = append(summary, f.Def.Name)
	}
	if got := strings.Join(summary, ","); got != "customer,total" {
		t.Errorf("summary %s, want the summary fields the record holds", got)
	}
	var built []string
	for _, r := range records.All() {
		built = append(built, r.Type.Name)
	}
	if got := strings.Join(built, ","); got != "Order,Address" {
		t.Errorf("records built %s, want Order then the Address it nests", got)
	}

	refund := records.RecordOf(schemas.ObjectType("Refund"))
	amount := refund.Fields[0]
	if amount.Shape.Kind != ShapeNumber || !strings.Contains(amount.Why, "is not in its record") {
		t.Errorf("an amount whose currency field the record does not hold is a number, and says why: %+v", amount)
	}
	if len(refund.Summary) != 1 || refund.Summary[0] != amount {
		t.Error("a record whose display names no summary shows every field")
	}

	// A type that nests itself refers to its own record.
	category := records.RecordOf(schemas.ObjectType("Category"))
	children := category.Fields[1].Shape
	if children.Kind != ShapeList || children.Elem.Object != category {
		t.Errorf("Category.children: a list of Category's own record, got %+v", children)
	}
}

// TestAnArgumentFieldIsAFieldsControl builds the field of each kind of
// argument: an enum's select and a list of an enum's group, a list of
// values' rows, a value no control holds as JSON, the search box, and a
// default.
func TestAnArgumentFieldIsAFieldsControl(t *testing.T) {
	forms := NewForms(formSchema(), nil)
	for _, tc := range []struct {
		arg      *ir.ArgumentDef
		kind     Kind
		control  Control
		read     Read
		label    string
		required bool
		def      string
	}{
		{&ir.ArgumentDef{Name: "orderId", TypeRef: ir.TypeRef{Name: "string"}, Required: true}, KindValue, ControlText, ReadText, "Order id", true, ""},
		{&ir.ArgumentDef{Name: "color", TypeRef: ir.TypeRef{Name: "Color"}, Default: ptr("Red")}, KindValue, ControlSelect, ReadText, "Color", false, "red"},
		{&ir.ArgumentDef{Name: "colors", TypeRef: ir.TypeRef{Name: "Color", IsArray: true}, Required: true}, KindGroup, ControlSelect, ReadText, "Colors", false, ""},
		{&ir.ArgumentDef{Name: "ids", TypeRef: ir.TypeRef{Name: "string", IsArray: true}}, KindValueRows, ControlText, ReadText, "Ids", false, ""},
		{&ir.ArgumentDef{Name: "flags", TypeRef: ir.TypeRef{Name: "boolean", IsArray: true}}, KindValue, ControlJSON, ReadJSONText, "Flags (JSON)", false, ""},
		{&ir.ArgumentDef{Name: "line", TypeRef: ir.TypeRef{Name: "Line"}}, KindValue, ControlJSON, ReadJSONText, "Line (JSON)", false, ""},
		{&ir.ArgumentDef{Name: "q", TypeRef: ir.TypeRef{Name: "string"}, Search: true}, KindValue, ControlSearch, ReadText, "Search", false, ""},
		{&ir.ArgumentDef{Name: "at", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}}, KindValue, ControlDateTime, ReadDateTime, "At (UTC)", false, ""},
		{&ir.ArgumentDef{Name: "on", TypeRef: ir.TypeRef{Name: "boolean"}, Default: ptr("true")}, KindValue, ControlCheckbox, ReadBoolean, "On", false, "true"},
		{&ir.ArgumentDef{Name: "off", TypeRef: ir.TypeRef{Name: "boolean"}, Default: ptr("false")}, KindValue, ControlCheckbox, ReadBoolean, "Off", false, ""},
		{&ir.ArgumentDef{Name: "count", TypeRef: ir.TypeRef{Name: "Count"}, Required: true, Default: ptr("2")}, KindValue, ControlNumber, ReadInteger, "Count", false, "2"},
	} {
		f := forms.ArgumentField(tc.arg)
		def := ""
		if f.Default != nil {
			def = f.Default.Text
		}
		if f.Kind != tc.kind || f.Kind != KindGroup && (f.Control != tc.control || f.Read != tc.read) || f.Label != tc.label || f.Required != tc.required || def != tc.def {
			t.Errorf("%s: (%s, %s, %s, %q, required %t, default %q), want (%s, %s, %s, %q, %t, %q)",
				tc.arg.Name, f.Kind, f.Control, f.Read, f.Label, f.Required, def, tc.kind, tc.control, tc.read, tc.label, tc.required, tc.def)
		}
	}
	q := forms.ArgumentField(&ir.ArgumentDef{Name: "q", TypeRef: ir.TypeRef{Name: "string"}, Search: true})
	if q.Choosable {
		t.Error("the search box takes no choices")
	}
	ids := forms.ArgumentField(&ir.ArgumentDef{Name: "ids", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, ValueRules: ir.ValueRules{ValidateListMax: ptr(3)}})
	if ids.Start != 0 || ids.Limit() != 3 || ids.RowLabel != "Ids" {
		t.Errorf("a list argument starts with no row, up to its listMax: %+v", ids)
	}
}

// TestAFileFieldTakesItsUpload reads a field's upload: its own
// FileUpload<C> or its scalar's, the limit the field sets, and none for a
// field that is no upload.
func TestAFileFieldTakesItsUpload(t *testing.T) {
	schemas := Schemas{&ir.Schema{Scalars: map[string]*ir.ScalarDef{
		"Media.Image": {Name: "Media.Image", LanguagePrimitive: ir.LanguageString, FileUpload: &ir.FileUploadConfig{MaxSize: 2048, AllowedTypes: []string{"image/png"}, Category: "image"}},
	}}}
	image := schemas.FileOf(&ir.FieldDef{Name: "avatar", TypeRef: ir.TypeRef{Name: "Media.Image"}})
	if image == nil || image.Accept != "image/png" || image.MaxBytes != 2048 || image.Category != "image" || image.Multiple {
		t.Errorf("a scalar's upload: %+v", image)
	}
	limit := int64(10)
	own := schemas.FileOf(&ir.FieldDef{Name: "sheet", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, ValidateUploadMaxBytes: &limit,
		FileUpload: &ir.FileUploadConfig{AllowedTypes: []string{"text/csv"}, AllowedExtensions: []string{".csv"}}})
	if own == nil || own.Accept != "text/csv,.csv" || own.MaxBytes != 10 || !own.Multiple {
		t.Errorf("a field's own upload, its limit the field's: %+v", own)
	}
	if none := schemas.FileOf(&ir.FieldDef{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, FileUpload: &ir.FileUploadConfig{}}); none == nil || none.MaxBytes != ir.DefaultUploadMaxBytes {
		t.Errorf("an upload without a limit takes the default: %+v", none)
	}
	if schemas.FileOf(&ir.FieldDef{Name: "name", TypeRef: ir.TypeRef{Name: "string"}}) != nil {
		t.Error("a field that is no upload has no file control")
	}
}

// TestAReferenceIsResolvedByTheCoresRule resolves a field's and an
// argument's RefersTo to the operation that lists the target, its value
// and label fields, its search and its lookup, and reports a reference
// the core cannot resolve.
func TestAReferenceIsResolvedByTheCoresRule(t *testing.T) {
	product := &ir.TypeDef{Name: "Product", Display: &ir.TypeDisplay{Noun: "Item", TitleField: "name"}, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	line := &ir.TypeDef{Name: "Line", Fields: []*ir.FieldDef{
		{Name: "productId", TypeRef: ir.TypeRef{Name: "string"}, Required: true, References: &ir.ReferenceDef{Type: "Product"}},
		{Name: "other", TypeRef: ir.TypeRef{Name: "string"}, References: &ir.ReferenceDef{Type: "Nothing"}},
		{Name: "quantity", TypeRef: ir.TypeRef{Name: "number"}},
	}}
	list := &ir.FieldDef{Name: "listProducts", TypeRef: ir.TypeRef{Name: "Product", IsArray: true}, HTTPMethod: "GET", RestPath: "products", Arguments: []*ir.ArgumentDef{
		{Name: "q", TypeRef: ir.TypeRef{Name: "string"}, IsQuery: true, Search: true},
		{Name: "ids", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, IsQuery: true, References: &ir.ReferenceDef{Type: "Product"}},
	}}
	schema := &ir.Schema{
		Name:          "shop-api",
		Kind:          ir.SchemaKindAPI,
		Types:         map[string]*ir.TypeDef{"Product": product, "Line": line},
		OperationSets: []*ir.OperationSet{{Name: "Catalog", Operations: []*ir.FieldDef{list}}},
	}
	ref, err := FieldReference(schema, nil, line, line.Fields[0])
	if err != nil || ref == nil {
		t.Fatalf("Line.productId: %v, %v", ref, err)
	}
	if ref.Options != list || ref.Value.Name != "id" || ref.Label == nil || ref.Label.Name != "name" || ref.Noun != "Item" || ref.Remote() {
		t.Errorf("Line.productId: %+v", ref)
	}
	if ref.Search == nil || ref.Search.Name != "q" || ref.Lookup == nil || ref.Lookup.Name != "ids" {
		t.Errorf("Line.productId's search and lookup: %+v, %+v", ref.Search, ref.Lookup)
	}
	if ref, err := FieldReference(schema, nil, line, line.Fields[2]); ref != nil || err != nil {
		t.Errorf("a field that refers to nothing: %v, %v", ref, err)
	}
	if _, err := FieldReference(schema, nil, line, line.Fields[1]); err == nil {
		t.Error("a reference to no type the schema declares is the core's error")
	} else if refErr, ok := errors.AsType[*ReferenceError](err); !ok || refErr.Ref.Type != "Nothing" || refErr.Error() != refErr.Err.Error() {
		t.Errorf("the error names the reference, and says the core's reason alone: %#v", err)
	}
	argRef, err := ArgumentReference(schema, nil, list.Arguments[1])
	if err != nil || argRef == nil || argRef.Options != list {
		t.Errorf("the lookup argument refers to Product through listProducts: %+v, %v", argRef, err)
	}
	if ref, err := ArgumentReference(schema, nil, list.Arguments[0]); ref != nil || err != nil {
		t.Errorf("an argument that refers to nothing: %v, %v", ref, err)
	}
}
