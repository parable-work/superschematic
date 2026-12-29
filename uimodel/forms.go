package uimodel

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// Kind is how a form holds a field.
type Kind string

const (
	// KindValue is one control: an input, a select or a JSON textarea.
	KindValue Kind = "value"
	// KindObject is a nested object, a fieldset of its own fields.
	KindObject Kind = "object"
	// KindObjectRows is a list of objects, a fieldset per row.
	KindObjectRows Kind = "objectRows"
	// KindValueRows is a list of single values, a control per row.
	KindValueRows Kind = "valueRows"
	// KindGroup is a list of enum members, a checkbox per member.
	KindGroup Kind = "group"
)

// Struct is the fields of one object type as a form holds them: an
// operation's input type's, or one an input nests. A type has one struct
// wherever it appears.
type Struct struct {
	Type   *ir.TypeDef
	Fields []*Field
}

// Field is one field of a form's struct.
type Field struct {
	// Def is the schema's field; its name is the form's and the input's.
	Def   *ir.FieldDef
	Label string
	// Hint is the field's description, its first line, shown under its
	// label.
	Hint string
	Kind Kind
	// Hidden marks a @uiHidden field: in the form's value and its parse,
	// not in its rendered fields.
	Hidden bool
	// Required reports whether the type requires the field and has no
	// default for it.
	Required bool

	// Control is a value's or a row's control, and Read how its text is
	// read as the input's JSON.
	Control Control
	Read    Read
	Rules   Rules
	// Options are an enum's members: a select's options, or a group's
	// checkboxes; Enum is the enum.
	Options []Option
	Enum    *ir.EnumDef
	// Choosable marks a shown control the app's choices turn into a
	// select.
	Choosable bool
	// Currency is the literal currency of an amount a decimal control
	// holds (D44, amended), read as the currency's minor units (ReadMoney);
	// Signed reports whether it takes a sign, which its bounds allow. Both
	// are empty for any other control.
	Currency string
	Signed   bool
	// Default is the field's value in a new form, or nil.
	Default *Default

	// Child is a nested object's or an object row's struct.
	Child *Struct
	// Min and Max bound a list's rows (listMin, listMax); Start is how
	// many a new form has.
	Min   int
	Max   *int
	Start int
	// RowLabel names a row, with its number: the row type's @display noun,
	// else the list's label. AddLabel is the add button's text.
	RowLabel string
	AddLabel string
}

// Limit is the most rows a form holds of a list: its listMax, or MaxRows
// for a list without one or with one above it.
func (f *Field) Limit() int {
	if f.Max != nil && *f.Max <= MaxRows {
		return *f.Max
	}
	return MaxRows
}

// Default is a field's @default as its control holds it in a new form.
type Default struct {
	// Text is the default as written; an enum's is its member's serialized
	// value.
	Text string
	// Minor is an amount's default in minor units, which its decimal
	// control shows as a decimal of its currency, when Text is a whole
	// number.
	Minor *int64
}

// Checked reports whether a boolean's default checks its checkbox.
func (d *Default) Checked() bool {
	return strings.EqualFold(strings.TrimSpace(d.Text), "true")
}

// Forms builds the struct of each object type a form holds, once per type.
type Forms struct {
	schemas Schemas
	structs map[string]*Struct
	note    func(string)
}

// NewForms is a builder over schemas. note, when not nil, is told why a
// hint is left out: "Input.email: @display multiline is ignored: its
// control is an email input".
func NewForms(schemas Schemas, note func(string)) *Forms {
	return &Forms{schemas: schemas, structs: map[string]*Struct{}, note: note}
}

// StructOf is the struct of typeDef's fields, built once per type. A
// value a control cannot hold (a union, any JSON value, a map, a list of
// lists, a type that nests the type holding it) is its JSON text, so no
// struct nests itself. A form has no editor for a RichText field's document
// (#1348): an optional one is left out of it, and a required one, without
// which nothing could be sent, is its JSON text, an empty document to start.
func (b *Forms) StructOf(typeDef *ir.TypeDef) *Struct {
	if st, ok := b.structs[typeDef.Name]; ok {
		return st
	}
	st := &Struct{Type: typeDef}
	b.structs[typeDef.Name] = st
	for _, field := range typeDef.Fields {
		if field.IsRichText() && !field.Required {
			if b.note != nil {
				b.note(fmt.Sprintf("%s.%s is left out of its form: a form has no rich text editor", typeDef.Name, field.Name))
			}
			continue
		}
		f := &Field{
			Def:      field,
			Label:    FieldLabel(field),
			Hint:     FirstLine(field.Description),
			Hidden:   field.UIHidden,
			Required: field.Required && field.Default == nil,
		}
		b.kindOf(f, typeDef, field)
		if field.IsRichText() {
			f.Default = &Default{Text: `{"type":"doc"}`}
		}
		st.Fields = append(st.Fields, f)
	}
	return st
}

// kindOf sets how the form holds field of owner: a nested object or rows
// of them, rows of values, a group of an enum's members, or one control.
func (b *Forms) kindOf(f *Field, owner *ir.TypeDef, field *ir.FieldDef) {
	ref := field.TypeRef
	if ref.IsMap || ref.IsArrayOfArrays || field.TemporalFormat != "" {
		b.jsonText(f, field)
		return
	}
	if object := b.schemas.ObjectType(ref.Name); object != nil {
		if b.reaches(ref.Name, owner.Name, map[string]bool{}) {
			b.jsonText(f, field)
			return
		}
		f.Child = b.StructOf(object)
		if !ref.IsArray {
			f.Kind = KindObject
			return
		}
		f.Kind = KindObjectRows
		bound(f, field)
		f.RowLabel, f.AddLabel = f.Label, "Add"
		if display := object.Display; display != nil {
			if display.Noun != "" {
				f.RowLabel = display.Noun
			}
			if display.CreateLabel != "" {
				f.AddLabel = display.CreateLabel
			}
		}
		return
	}
	if enum := b.schemas.Enum(ref.Name); enum != nil {
		f.Options, f.Enum = EnumOptions(enum), enum
		if field.HasIn() {
			f.Options = slices.DeleteFunc(f.Options, func(option Option) bool { return !slices.Contains(field.ValidateIn, option.Value) })
		}
		if ref.IsArray {
			f.Kind = KindGroup
			return
		}
		f.Kind, f.Control, f.Read = KindValue, ControlSelect, ReadText
		if field.Default != nil {
			for _, value := range enum.Values {
				if value.Name == *field.Default || value.SerializedAs == *field.Default {
					f.Default = &Default{Text: SerializedValue(value)}
				}
			}
		}
		return
	}
	control, ok := b.schemas.ValueControlOf(field)
	if !ok {
		b.jsonText(f, field)
		return
	}
	f.Control, f.Read, f.Rules = control.Control, control.Read, control.Rules
	f.Label += control.LabelSuffix
	f.Choosable = control.Choosable && !f.Hidden
	b.money(f, owner, field)
	if multiline := Multiline(field); multiline != nil && *multiline && f.Control != ControlLongText && b.note != nil {
		b.note(fmt.Sprintf("%s.%s: @display multiline is ignored: its control is %s", owner.Name, field.Name, ControlNoun(f.Control)))
	}
	if ref.IsArray {
		f.Kind = KindValueRows
		bound(f, field)
		f.RowLabel, f.AddLabel = f.Label, "Add"
		return
	}
	f.Kind = KindValue
	if !field.Secret {
		f.Default = defaultOf(field, f)
	}
}

// money makes the control of an amount in a literal currency a decimal
// one (D44, amended): text labeled with its code, read as the currency's
// minor units, and which takes none of the app's choices, whose values
// are minor units as the API sends them. An amount whose currency is a
// field keeps its whole-number input, since the field may be unset or
// changed in the same form, and its hint names that field; it is read as
// digits alone, refusing the decimal a number input would take for a
// whole number (12.00).
func (b *Forms) money(f *Field, owner *ir.TypeDef, field *ir.FieldDef) {
	if f.Read != ReadInteger {
		return
	}
	currency := b.schemas.CurrencyOf(owner, field)
	switch {
	case currency.Code != "":
		minimum := field.ValidateMin
		if scalar := b.schemas.Scalar(field.TypeRef.Name); scalar != nil {
			minimum = orFloat(minimum, scalar.Minimum)
		}
		f.Currency, f.Signed, f.Choosable = currency.Code, minimum == nil || *minimum < 0, false
		f.Control, f.Read = ControlText, ReadMoney
		f.Label += " (" + currency.Code + ")"
		f.Rules = Rules{Placeholder: field.Placeholder}
	case currency.Field != nil:
		f.Read = ReadMinorAmount
		hint := "In minor units of " + FieldLabel(currency.Field)
		if f.Hint == "" {
			f.Hint = hint
		} else {
			f.Hint = strings.TrimSuffix(f.Hint, ".") + ". " + hint
		}
	}
}

// jsonText makes f a textarea holding its value's JSON text.
func (b *Forms) jsonText(f *Field, field *ir.FieldDef) {
	f.Kind, f.Control, f.Read, f.Rules, f.Choosable = KindValue, ControlJSON, ReadJSONText, Rules{}, false
	f.Label = FieldLabel(field) + " (JSON)"
	f.Default = defaultOf(field, f)
}

// bound sets a list's bounds and the rows a new form starts with:
// listMin, or one for a required list.
func bound(f *Field, field *ir.FieldDef) {
	if field.ValidateListMin != nil && *field.ValidateListMin > 0 {
		f.Min = *field.ValidateListMin
	}
	if field.ValidateListMax != nil {
		limit := *field.ValidateListMax
		f.Max = &limit
	}
	f.Start = f.Min
	if field.Required && f.Start == 0 {
		f.Start = 1
	}
	if f.Max != nil && f.Start > *f.Max {
		f.Start = *f.Max
	}
}

// reaches reports whether the object type from nests the type to, itself
// included, through the fields a form nests as objects or rows of them.
func (b *Forms) reaches(from, to string, visited map[string]bool) bool {
	if from == to {
		return true
	}
	if visited[from] {
		return false
	}
	visited[from] = true
	typeDef := b.schemas.ObjectType(from)
	if typeDef == nil {
		return false
	}
	for _, field := range typeDef.Fields {
		ref := field.TypeRef
		if ref.IsMap || ref.IsArrayOfArrays || field.TemporalFormat != "" || b.schemas.ObjectType(ref.Name) == nil {
			continue
		}
		if b.reaches(ref.Name, to, visited) {
			return true
		}
	}
	return false
}

// defaultOf is field's @default as f's control holds it, or nil: an
// amount's in minor units too, and a boolean's only when true, as a
// checked checkbox.
func defaultOf(field *ir.FieldDef, f *Field) *Default {
	if field.Default == nil {
		return nil
	}
	d := &Default{Text: *field.Default}
	if f.Currency != "" {
		if amount, err := strconv.ParseInt(strings.TrimSpace(d.Text), 10, 64); err == nil {
			d.Minor = &amount
		}
	}
	if f.Read == ReadBoolean && !d.Checked() {
		return nil
	}
	return d
}
