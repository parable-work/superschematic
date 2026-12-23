package uimodel

import ir "github.com/parable-work/superschematic/ir"

// ShapeKind is how a record's display shows a value.
type ShapeKind string

const (
	// ShapeText is text as it is sent.
	ShapeText ShapeKind = "text"
	// ShapeNumber is an integer or a number with no currency.
	ShapeNumber ShapeKind = "number"
	// ShapeBoolean is yes or no.
	ShapeBoolean ShapeKind = "boolean"
	// ShapeEnum is an enum's member, shown by its label (EnumOptions).
	ShapeEnum ShapeKind = "enum"
	// ShapeDate, ShapeTime and ShapeDateTime are a value of a date, a time
	// or a date-time scalar (TemporalControl).
	ShapeDate     ShapeKind = "date"
	ShapeTime     ShapeKind = "time"
	ShapeDateTime ShapeKind = "datetime"
	// ShapeMoney is an amount in its currency's minor units, shown as a
	// decimal of the currency (D44, amended): its Currency is a literal
	// code or a field the record holds.
	ShapeMoney ShapeKind = "money"
	// ShapeJSON is a value a display has no shape for (a union, any JSON
	// value, a JSON object or array scalar), shown as its JSON text.
	ShapeJSON ShapeKind = "json"
	// ShapeRichText is a RichText field's document (#1348), shown as its
	// plain text.
	ShapeRichText ShapeKind = "richText"
	// ShapeObject is a nested object, shown as a record of its own.
	ShapeObject ShapeKind = "object"
	// ShapeList and ShapeMap hold their elements' shape in Elem.
	ShapeList ShapeKind = "list"
	ShapeMap  ShapeKind = "map"
)

// Shape is how a record shows one value of a field.
type Shape struct {
	Kind ShapeKind
	// Options are an enum's members, which label its values; Enum is the
	// enum.
	Options []Option
	Enum    *ir.EnumDef
	// Currency is a money value's: a literal code, or the field of the
	// record that holds it.
	Currency Currency
	// Object is a nested object's record.
	Object *Record
	// Elem is a list's or a map's element.
	Elem *Shape
}

// Record is how a display shows a value of one object type an operation
// returns: the fields it holds and how each shows, its noun, the field
// that titles it and the ones a table's columns show.
type Record struct {
	Type *ir.TypeDef
	// Noun names one record (Noun), Doc is the type's description's first
	// line.
	Noun string
	Doc  string
	// Title is the field that titles a record (TitleField), when the
	// record holds it as a single text value; nil otherwise.
	Title *RecordField
	// Summary are the fields its @display summaryFields name that the
	// record holds, in their order: a table's columns. When the display
	// names none it is every field.
	Summary []*RecordField
	// Fields are the type's fields the record holds (Shown), in the type's
	// order.
	Fields []*RecordField
}

// RecordField is one field a record holds.
type RecordField struct {
	Def   *ir.FieldDef
	Label string
	// Hint is the field's description, its first line.
	Hint  string
	Shape Shape
	// Optional reports whether the API may leave the field out or send it
	// as null.
	Optional bool
	// Why is the build log's reason an amount field shows as a number
	// (CurrencyOf's Why), empty for any other field.
	Why string
	// FormulaState is the state of the row's formulas the field holds,
	// for a member its view computes from its table's Formulas
	// (@computed("formulas.errors"), #1319); empty for any other field.
	FormulaState FormulaState
	// Formula is where the record holds the field's state, for a field
	// that reads a formula field of the record's table when the record
	// holds a member of its state (#1319); nil otherwise.
	Formula *FormulaCell
}

// Records builds the record of each object type a display shows, once per
// type, so a type that nests itself refers to its own record.
type Records struct {
	schemas Schemas
	records map[string]*Record
	order   []*Record
}

// NewRecords is a builder over schemas.
func NewRecords(schemas Schemas) *Records {
	return &Records{schemas: schemas, records: map[string]*Record{}}
}

// All are the records built so far, in the order they were first asked for.
func (b *Records) All() []*Record { return b.order }

// RecordOf is the record of typeDef, built once per type, with the records
// of the object types it nests.
func (b *Records) RecordOf(typeDef *ir.TypeDef) *Record {
	if rec, ok := b.records[typeDef.Name]; ok {
		return rec
	}
	rec := &Record{Type: typeDef, Noun: Noun(typeDef), Doc: FirstLine(typeDef.Description)}
	b.records[typeDef.Name] = rec
	b.order = append(b.order, rec)
	held := map[*ir.FieldDef]*RecordField{}
	for _, field := range typeDef.Fields {
		if field == nil || !Shown(field) || field.RequiredNull {
			continue
		}
		f := &RecordField{
			Def:      field,
			Label:    FieldLabel(field),
			Hint:     FirstLine(field.Description),
			Optional: !field.Required,
		}
		rec.Fields = append(rec.Fields, f)
		held[field] = f
	}
	for _, f := range rec.Fields {
		currency := b.schemas.CurrencyOf(typeDef, f.Def)
		if currency.Field != nil && held[currency.Field] == nil {
			currency = Currency{Why: "its currency field " + currency.Field.Name + " is not in its record"}
		}
		if currency.Code == "" && currency.Field == nil {
			f.Why, currency = currency.Why, Currency{}
		}
		f.Shape = b.shapeOf(f.Def.TypeRef, currency)
		if f.Def.IsRichText() {
			f.Shape = Shape{Kind: ShapeRichText}
		}
	}
	b.formulaCells(typeDef, rec)
	if title := TitleField(typeDef); title != nil {
		if f := held[title]; f != nil && f.Shape.Kind == ShapeText {
			rec.Title = f
		}
	}
	for _, field := range SummaryFields(typeDef) {
		if f := held[field]; f != nil {
			rec.Summary = append(rec.Summary, f)
		}
	}
	if len(rec.Summary) == 0 {
		rec.Summary = rec.Fields
	}
	return rec
}

// shapeOf is how a value of ref shows: its element's shape in as many
// lists as it has levels, in a map when it is one. An integer with a
// currency is money.
func (b *Records) shapeOf(ref ir.TypeRef, currency Currency) Shape {
	shape := b.element(ref.Name)
	if (currency.Code != "" || currency.Field != nil) && b.schemas.Leaf(ref.Name) == LeafInteger {
		shape = Shape{Kind: ShapeMoney, Currency: currency}
	}
	for range ref.ArrayDepth() {
		elem := shape
		shape = Shape{Kind: ShapeList, Elem: &elem}
	}
	if ref.IsMap {
		elem := shape
		shape = Shape{Kind: ShapeMap, Elem: &elem}
	}
	return shape
}

// element is how a single value of the named type shows.
func (b *Records) element(name string) Shape {
	if object := b.schemas.ObjectType(name); object != nil {
		return Shape{Kind: ShapeObject, Object: b.RecordOf(object)}
	}
	if enum := b.schemas.Enum(name); enum != nil {
		return Shape{Kind: ShapeEnum, Options: EnumOptions(enum), Enum: enum}
	}
	switch b.schemas.Leaf(name) {
	case LeafString:
		switch TemporalControl(b.schemas.Scalar(name)) {
		case ControlDate:
			return Shape{Kind: ShapeDate}
		case ControlTime:
			return Shape{Kind: ShapeTime}
		case ControlDateTime:
			return Shape{Kind: ShapeDateTime}
		}
		return Shape{Kind: ShapeText}
	case LeafInteger, LeafNumber:
		return Shape{Kind: ShapeNumber}
	case LeafBoolean:
		return Shape{Kind: ShapeBoolean}
	}
	return Shape{Kind: ShapeJSON}
}
