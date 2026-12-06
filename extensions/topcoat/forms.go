package topcoat

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/uimodel"
)

// form is a form over an operation's input type: the struct of its fields
// (formStruct) and the component that renders them.
type form struct {
	Name      string // BookingInputForm
	TypeName  string // BookingInput
	Component string // booking_input_fields
	Parse     string // types::validators::parse_booking_input
	// Rows reports whether the form holds a list rendered as rows, so a
	// row button submits it: it then has row_action and apply_action.
	// Picks reports whether a control is a search picker (D61, amended),
	// whose "Find" submits it as a row button does.
	Rows  bool
	Picks bool
	// Choosable reports whether a field takes the app's choices.
	Choosable bool
	// UsesForm reports whether the component's view reads the form: a
	// form whose fields are hidden or secret renders none of its values.
	UsesForm bool
	// Body is the component's view, the fields rendered at their names.
	Body string
	// Struct is the input type's struct.
	Struct *formStruct
}

// formStruct is the struct of one object type's fields as a form holds
// them: an input type's, or one an input nests. A type has one struct
// wherever it appears.
type formStruct struct {
	Name     string // GuestForm
	TypeName string // Guest
	Fields   []*formField
	// Input marks an operation's input type: its struct decodes a post and
	// parses into the input.
	Input bool
	// Rows reports whether it or a struct it nests holds rows, so a row
	// button can act on it. Picks marks an input's whose form holds a
	// search picker (D61, amended): it holds the pickers' texts, finds, and
	// its "Find" buttons act on it as a row button does.
	Rows  bool
	Picks bool
	// Sent reports whether a form asks it whether any of its fields was
	// sent: it is an optional nested object, or nested in one.
	Sent bool
	// Shown marks a struct the component renders: an input's, or one a
	// rendered field nests. Only it says which errors it shows.
	Shown bool
	// IDBase is an input's ids' prefix, booking-input, and Parse its
	// generated parse.
	IDBase string
	Parse  string
}

// The kinds of field a form holds, the shared UI model's.
const (
	// kindValue is one control: an input, a select or a JSON textarea.
	kindValue = string(uimodel.KindValue)
	// kindObject is a nested object, a fieldset of its own fields.
	kindObject = string(uimodel.KindObject)
	// kindObjectRows is a list of objects, a fieldset per row.
	kindObjectRows = string(uimodel.KindObjectRows)
	// kindValueRows is a list of single values, a control per row.
	kindValueRows = string(uimodel.KindValueRows)
	// kindGroup is a list of enum members, a checkbox per member.
	kindGroup = string(uimodel.KindGroup)
)

// formField is one field of a form struct.
type formField struct {
	Name     string // the struct's field: display_name
	JSONName string // the input's and the form's: displayName
	Label    string
	// Hint is the field's description, its first line, shown under its
	// label.
	Hint string
	Kind string
	// Hidden marks an @uiHidden field: in the struct and its parse, not in
	// the rendered fields.
	Hidden bool
	// Required reports whether the type requires the field and has no
	// default for it.
	Required bool

	// Control is a value's or a row's control (uimodel's Control): text,
	// longtext (a textarea of text, from a maxLength of uimodel.LongText or
	// a multiline hint), email, url, tel, number, checkbox, select (an
	// enum), password (a secret), date, time, datetime-local, or textarea
	// (JSON text); an argument form's also hidden and search.
	Control string
	// Read is the helper that reads the control's value as the input's
	// JSON: text, integer, number, boolean, date_time or json_text; for an
	// amount, minor_amount (its currency a field) or money_<code> and
	// signed_money_<code> (its currency a literal).
	Read string
	// Attrs are the control's static attributes from the field's rules,
	// `required` aside: ` minlength="2"`.
	Attrs string
	// Options are an enum's members: a select's options, or a group's
	// checkboxes; enum is the enum, for the build log's word on two members
	// one label (warnSharedLabels).
	Options []formOption
	enum    *ir.EnumDef
	// Choosable marks a control the app's choices turn into a select.
	Choosable bool
	// Currency is the literal currency of an amount a decimal control
	// holds (D44, amended): its control is text, read as the currency's
	// minor units by money_<code>, or signed_money_<code> when its bounds
	// take a negative amount; empty for any other control.
	Currency string
	// Signed reports whether an amount's decimal control takes a sign.
	Signed bool
	// Default is the Rust expression of the field's value in a new form.
	Default string

	// Child is a nested object's or an object row's struct.
	Child *formStruct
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

// formsOf is a form per input type an operation of inProcess takes and the
// service itself declares, sorted by name, and the structs of the types
// they hold. A type declared elsewhere gets none, and log says why. A form
// submits through the operation's in-process call, so an operation
// without one, a webhook's or one the service mounts, gives its input
// none, as it gives its result no record.
func formsOf(schemas schemaSet, inProcess []declared, log func(format string, args ...any)) ([]form, []*formStruct, error) {
	b := &formBuilder{schemaSet: schemas, structs: map[string]*formStruct{}, log: log}
	seen := map[string]bool{}
	var roots []*formStruct
	var forms []form
	for _, d := range inProcess {
		input := d.endpoint.Input
		if input == nil {
			continue
		}
		// One form per type, whether an operation takes it as a required
		// input or an optional one.
		name := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(input.RustType, "Option<"), "types::"), ">")
		if seen[name] {
			continue
		}
		seen[name] = true
		parse, ok := strings.CutPrefix(input.Parse, "types::validators::")
		if !ok {
			log("  - topcoat: no form for %s: the service's own types crate does not declare it\n", name)
			continue
		}
		typeDef := schemas.objectType(name)
		if typeDef == nil {
			continue
		}
		st, err := b.structOf(typeDef)
		if err != nil {
			return nil, nil, err
		}
		st.Input = true
		st.IDBase = kebabCase(typeDef.Name)
		st.Parse = "types::validators::" + parse
		st.markShown()
		roots = append(roots, st)
		forms = append(forms, form{
			Name:      st.Name,
			TypeName:  typeDef.Name,
			Component: registry.RustIdentifier(typeDef.Name, "input") + "_fields",
			Parse:     "types::validators::" + parse,
			Struct:    st,
		})
	}
	structs := b.sorted()
	for _, st := range structs {
		st.Rows = st.rows()
	}
	for _, st := range structs {
		for _, f := range st.Fields {
			if f.Kind == kindObject && !f.Required {
				f.Child.markSent()
			}
		}
	}
	for i, st := range roots {
		if err := reserved(st); err != nil {
			return nil, nil, err
		}
		r := newFormRenderer()
		r.fields(scope{form: "form", idBase: st.IDBase}, st, 2)
		forms[i].Rows = st.Rows
		forms[i].Choosable = r.choosable
		forms[i].UsesForm = r.used["form"]
		forms[i].Body = r.String()
	}
	sort.Slice(forms, func(i, j int) bool { return forms[i].Name < forms[j].Name })
	return forms, structs, nil
}

// reserved refuses an input whose form would hold a field under a name the
// form keeps for itself: overflow, which says the post sent more than the
// form reads, and, in a form with rows, row_action, the row button
// pressed, and the JSON name _action, which the row buttons send.
func reserved(st *formStruct) error {
	for _, f := range st.Fields {
		switch {
		case f.Name == "overflow":
			return fmt.Errorf("topcoat: input %s: field %s is the form's overflow", st.TypeName, f.JSONName)
		case st.Rows && f.Name == "row_action":
			return fmt.Errorf("topcoat: input %s: field %s is the form's row_action", st.TypeName, f.JSONName)
		case st.Rows && f.JSONName == rowActionName:
			return fmt.Errorf("topcoat: input %s: field %s has the name of the form's row buttons", st.TypeName, f.JSONName)
		}
	}
	return nil
}

// rowActionName is the name of a form's row buttons, whose value is the
// row action (add:rooms, remove:rooms[1]), and of a picker's buttons
// (find:lines[0].productId, pick-next:lines[0].productId,
// pick-prev:lines[0].productId, pick-first:lines[0].productId).
const rowActionName = "_action"

// findName and its paging companions are the form field prefixes a
// picker's controls are under: `_find.`, `_find_cursor.`, `_find_back.`,
// `_find_next.`, and `_find_page.` before its control's name (D61, amended).
const (
	findName       = "_find"
	findCursorName = "_find_cursor"
	findBackName   = "_find_back"
	findNextName   = "_find_next"
	findPageName   = "_find_page"
)

// reservedPicks refuses a form with a picker whose field would be named as
// what the form keeps for its pickers: finds, their texts and paging state,
// which the JSON names _find, _find_cursor, _find_back, _find_next and
// _find_page hold, and row_action, the button pressed, which the JSON name
// _action holds.
func reservedPicks(form string, fields []*formField) error {
	for _, f := range fields {
		switch {
		case f.Name == "finds":
			return fmt.Errorf("topcoat: form %s: field %s is the form's finds, its pickers' texts (D61, amended)", form, f.JSONName)
		case f.JSONName == findName || f.JSONName == findCursorName || f.JSONName == findBackName || f.JSONName == findNextName || f.JSONName == findPageName:
			return fmt.Errorf("topcoat: form %s: field %s has the name of the form's search boxes", form, f.JSONName)
		case f.Name == "row_action":
			return fmt.Errorf("topcoat: form %s: field %s is the form's row_action, the picker whose Find is pressed", form, f.JSONName)
		case f.JSONName == rowActionName:
			return fmt.Errorf("topcoat: form %s: field %s has the name of the form's Find buttons", form, f.JSONName)
		}
	}
	return nil
}

// Acts reports whether a button other than the submit acts on the form, a
// row button or a picker's "Find": it then has row_action and
// apply_action.
func (st *formStruct) Acts() bool { return st.Rows || st.Picks }

// maxRows is the most rows a form holds of a list without a listMax, or
// with one above it, the crate's MAX_ROWS (uimodel's MaxRows).
const maxRows = uimodel.MaxRows

// formBuilder builds the struct of each object type a form holds: the
// shared UI model's (uimodel's Forms), under its Rust names. It writes to
// log why the model leaves a hint out.
type formBuilder struct {
	schemaSet
	structs map[string]*formStruct
	log     func(format string, args ...any)
	model   *uimodel.Forms
}

func (b *formBuilder) sorted() []*formStruct {
	out := make([]*formStruct, 0, len(b.structs))
	for _, name := range slices.Sorted(maps.Keys(b.structs)) {
		out = append(out, b.structs[name])
	}
	return out
}

// structOf is the struct of typeDef's fields, built once per type.
func (b *formBuilder) structOf(typeDef *ir.TypeDef) (*formStruct, error) {
	if b.model == nil {
		b.model = uimodel.NewForms(b.ui(), func(note string) {
			if b.log != nil {
				b.log("  - topcoat: %s\n", note)
			}
		})
	}
	return b.structFrom(b.model.StructOf(typeDef))
}

// structFrom is the crate's struct of model: each field under its Rust
// name, its reader, its attributes and its default as Rust writes them.
func (b *formBuilder) structFrom(model *uimodel.Struct) (*formStruct, error) {
	typeDef := model.Type
	if st, ok := b.structs[typeDef.Name]; ok {
		return st, nil
	}
	st := &formStruct{Name: typeDef.Name + "Form", TypeName: typeDef.Name}
	b.structs[typeDef.Name] = st
	seen := map[string]string{}
	for _, mf := range model.Fields {
		field := mf.Def
		rustName := registry.RustIdentifier(field.Name, "value")
		if other, taken := seen[rustName]; taken {
			return nil, fmt.Errorf("topcoat: input %s: fields %s and %s are both the form field %s", typeDef.Name, other, field.Name, rustName)
		}
		seen[rustName] = field.Name
		f := &formField{
			Name:      rustName,
			JSONName:  field.Name,
			Label:     mf.Label,
			Hint:      mf.Hint,
			Kind:      string(mf.Kind),
			Hidden:    mf.Hidden,
			Required:  mf.Required,
			Control:   string(mf.Control),
			Read:      readerOf(mf),
			Attrs:     attrsOf(mf.Rules),
			Options:   mf.Options,
			enum:      mf.Enum,
			Choosable: mf.Choosable,
			Currency:  mf.Currency,
			Signed:    mf.Signed,
			Default:   rustDefault(mf),
			Min:       mf.Min,
			Max:       mf.Max,
			Start:     mf.Start,
			RowLabel:  mf.RowLabel,
			AddLabel:  mf.AddLabel,
		}
		if mf.Currency != "" {
			// A decimal control is patterned by its currency's decimals,
			// which money_<code> reads as minor units.
			attrs := []string{`inputmode="decimal"`, fmt.Sprintf("pattern=(decimal_pattern(%s, %t))", rustString(mf.Currency), mf.Signed)}
			if mf.Rules.Placeholder != "" {
				attrs = append(attrs, "placeholder="+rustString(mf.Rules.Placeholder))
			}
			f.Attrs = joinAttrs(attrs)
		}
		if mf.Child != nil {
			child, err := b.structFrom(mf.Child)
			if err != nil {
				return nil, err
			}
			f.Child = child
		}
		st.Fields = append(st.Fields, f)
	}
	return st, nil
}

// readerOf is the forms.rs helper that reads f's control: the model's
// reader, or for an amount in a literal currency money_<code>, or
// signed_money_<code> when it takes a sign.
func readerOf(f *uimodel.Field) string {
	if f.Read != uimodel.ReadMoney {
		return string(f.Read)
	}
	read := "money_" + strings.ToLower(f.Currency)
	if f.Signed {
		read = "signed_" + read
	}
	return read
}

// HoldsForms reports whether the crate has a form of either kind, an
// input form or an argument form. forms.rs is written without one when
// the crate has pages, which read Refusal and FormErrors from it; it then
// holds neither a post's reader nor a component's helpers, which nothing
// would call.
func (c *crate) HoldsForms() bool { return len(c.Forms) > 0 || len(c.ArgForms) > 0 }

// FormCurrencies are the readers of the amounts the forms take as
// decimals (D44, amended), sorted by reader: forms.rs writes money_<code>
// for each literal currency of an amount without a sign and
// signed_money_<code> for each of one with, and the decimal helpers once.
func (c *crate) FormCurrencies() []formCurrency {
	seen := map[string]bool{}
	var out []formCurrency
	for _, st := range c.FormStructs {
		for _, f := range st.Fields {
			if f.Currency != "" && !seen[f.Read] {
				seen[f.Read] = true
				out = append(out, formCurrency{Code: f.Currency, Read: f.Read, Signed: f.Signed})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Read < out[j].Read })
	return out
}

// formCurrency is a reader of an amount in a literal currency: its code,
// its reader, money_<code> or signed_money_<code>, and whether it takes a
// sign.
type formCurrency struct {
	Code   string
	Read   string
	Signed bool
}

// rows reports whether st, or a struct it nests, holds rows.
func (st *formStruct) rows() bool {
	for _, f := range st.Fields {
		switch f.Kind {
		case kindObjectRows, kindValueRows:
			return true
		case kindObject:
			if f.Child.rows() {
				return true
			}
		}
	}
	return false
}

// markSent marks st, and each object it nests, as asked whether a field was
// sent.
func (st *formStruct) markSent() {
	if st.Sent {
		return
	}
	st.Sent = true
	for _, f := range st.Fields {
		if f.Kind == kindObject {
			f.Child.markSent()
		}
	}
}

// markShown marks st, and each struct a field it renders nests, as
// rendered.
func (st *formStruct) markShown() {
	if st.Shown {
		return
	}
	st.Shown = true
	for _, f := range st.Fields {
		if f.Child != nil && !f.Hidden {
			f.Child.markShown()
		}
	}
}

// WritesErrors reports whether writing st's JSON names a control or adds
// an error: every field but a group does.
func (st *formStruct) WritesErrors() bool {
	for _, f := range st.Fields {
		if f.Kind != kindGroup {
			return true
		}
	}
	return false
}

// SentExpr is the Rust expression that is true when a field of st was
// sent: a value, a row, a group's member or a nested object's field.
func (st *formStruct) SentExpr() string {
	terms := make([]string, 0, len(st.Fields))
	for _, f := range st.Fields {
		switch f.Kind {
		case kindObject:
			terms = append(terms, "self."+f.Name+".is_sent()")
		case kindObjectRows, kindValueRows, kindGroup:
			terms = append(terms, "!self."+f.Name+".is_empty()")
		default:
			terms = append(terms, "self."+f.Name+".is_some()")
		}
	}
	return strings.Join(terms, " || ")
}

// Visible reports whether the component renders a field of st.
func (st *formStruct) Visible() bool {
	for _, f := range st.Fields {
		if !f.Hidden {
			return true
		}
	}
	return false
}

// IsValue and the other kind tests are for the template.
func (f *formField) IsValue() bool      { return f.Kind == kindValue }
func (f *formField) IsObject() bool     { return f.Kind == kindObject }
func (f *formField) IsObjectRows() bool { return f.Kind == kindObjectRows }
func (f *formField) IsValueRows() bool  { return f.Kind == kindValueRows }
func (f *formField) IsGroup() bool      { return f.Kind == kindGroup }

// RustType is the field's type in its struct.
func (f *formField) RustType() string {
	switch f.Kind {
	case kindObject:
		return f.Child.Name
	case kindObjectRows:
		return "Vec<" + f.Child.Name + ">"
	case kindValueRows:
		return "Vec<Option<String>>"
	case kindGroup:
		return "Vec<String>"
	}
	return "Option<String>"
}

// New is the field's value in a new form: its default, a required nested
// object's new form, and a list's starting rows. An optional nested object
// starts empty, since a value in it would send it.
func (f *formField) New() string {
	switch f.Kind {
	case kindObject:
		if f.Required {
			return f.Child.Name + "::new()"
		}
		return f.Child.Name + "::default()"
	case kindObjectRows:
		if f.Start == 0 {
			return "Vec::new()"
		}
		return fmt.Sprintf("vec![%s::new(); %d]", f.Child.Name, f.Start)
	case kindValueRows:
		if f.Start == 0 {
			return "Vec::new()"
		}
		return fmt.Sprintf("vec![None; %d]", f.Start)
	case kindGroup:
		return "Vec::new()"
	}
	if f.Default != "" {
		return f.Default
	}
	return "None"
}

// Limit is the Rust expression of the most rows a form holds of a list:
// its listMax, or MAX_ROWS for a list without one or with one above it.
func (f *formField) Limit() string {
	if f.Max != nil && *f.Max <= maxRows {
		return strconv.Itoa(*f.Max)
	}
	return "MAX_ROWS"
}

// Bounds is the Rust `Bounds` of a list's rows.
func (f *formField) Bounds() string {
	return fmt.Sprintf("Bounds { min: %d, max: %s }", f.Min, f.Limit())
}

// rustDefault is the Rust expression of f's default as its control holds
// it, or empty: a string, a number or JSON text as written, an amount as
// its currency's decimal, and a true boolean as a checked checkbox. An
// enum's is its member's serialized value.
func rustDefault(f *uimodel.Field) string {
	d := f.Default
	switch {
	case d == nil:
		return ""
	case d.Minor != nil:
		return fmt.Sprintf("Some(decimal_text(%d, %s))", *d.Minor, rustString(f.Currency))
	case f.Read == uimodel.ReadBoolean:
		return `Some("on".to_owned())`
	}
	return "Some(" + rustString(d.Text) + ".to_owned())"
}

// control sets a value's control, its reader and its attributes from its
// type, its rules and its multiline hint (uimodel's ValueControlOf);
// false for a type no control holds but JSON text.
func (s schemaSet) control(f *formField, field *ir.FieldDef) bool {
	c, ok := s.ui().ValueControlOf(field)
	if !ok {
		return false
	}
	f.Control, f.Read, f.Attrs = string(c.Control), string(c.Read), attrsOf(c.Rules)
	f.Label += c.LabelSuffix
	if c.Choosable {
		f.Choosable = !f.Hidden
	}
	return true
}

// attrsOf is a control's static attributes from its rules, `required`
// aside: ` minlength="2"`.
func attrsOf(r uimodel.Rules) string {
	var attrs []string
	if r.MinLength != nil {
		attrs = append(attrs, fmt.Sprintf("minlength=%q", strconv.Itoa(*r.MinLength)))
	}
	if r.MaxLength != nil {
		attrs = append(attrs, fmt.Sprintf("maxlength=%q", strconv.Itoa(*r.MaxLength)))
	}
	if r.Pattern != "" {
		attrs = append(attrs, "pattern="+rustString(r.Pattern))
	}
	if r.Step != "" {
		attrs = append(attrs, fmt.Sprintf("step=%q", r.Step))
	}
	if r.Min != nil {
		attrs = append(attrs, fmt.Sprintf("min=%q", strconv.FormatFloat(*r.Min, 'f', -1, 64)))
	}
	if r.Max != nil {
		attrs = append(attrs, fmt.Sprintf("max=%q", strconv.FormatFloat(*r.Max, 'f', -1, 64)))
	}
	if r.Placeholder != "" {
		attrs = append(attrs, "placeholder="+rustString(r.Placeholder))
	}
	return joinAttrs(attrs)
}

// kebabCase is a name in lower-case words joined by hyphens, for an id.
func kebabCase(name string) string {
	id := strings.TrimSuffix(strings.TrimPrefix(registry.RustIdentifier(name, "field"), "r#"), "_")
	return strings.ReplaceAll(id, "_", "-")
}

func joinAttrs(attrs []string) string {
	if len(attrs) == 0 {
		return ""
	}
	return " " + strings.Join(attrs, " ")
}
