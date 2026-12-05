package uimodel

import (
	"fmt"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// The scalars of money (D48, amended): an amount in a currency's minor
// units, and the currency's ISO 4217 code.
const (
	MoneyScalar       = "Finance.Money"
	SignedMoneyScalar = "Finance.SignedMoney"
	CurrencyScalar    = "Finance.Currency"
)

// Shown reports whether a record holds field: a @uiHidden or secret field
// is left out, since everything in a record reaches the browser.
func Shown(field *ir.FieldDef) bool { return !field.UIHidden && !field.Secret }

// FieldNamed is the type's own field a @display names, by its name or its
// JSON key, or nil.
func FieldNamed(typeDef *ir.TypeDef, name string) *ir.FieldDef {
	for _, field := range typeDef.Fields {
		if field.Name == name {
			return field
		}
	}
	for _, field := range typeDef.Fields {
		if field.JSONTag != "" && field.JSONTag == name {
			return field
		}
	}
	return nil
}

// TitleField is the field the type's @display titleField names, or nil.
// A component titles a record by it only when the record holds it as a
// single text value.
func TitleField(typeDef *ir.TypeDef) *ir.FieldDef {
	if typeDef.Display == nil || typeDef.Display.TitleField == "" {
		return nil
	}
	return FieldNamed(typeDef, typeDef.Display.TitleField)
}

// SummaryFields are the type's own fields its @display summaryFields name,
// in their order: a table's columns. A behavior's field is not the type's
// own, since a type that composes a behavior builds no record (D16), and
// is left out. None when the display names none, and a table then shows
// every field the record holds.
func SummaryFields(typeDef *ir.TypeDef) []*ir.FieldDef {
	if typeDef.Display == nil {
		return nil
	}
	var out []*ir.FieldDef
	for _, name := range typeDef.Display.SummaryFields {
		if field := FieldNamed(typeDef, name); field != nil {
			out = append(out, field)
		}
	}
	return out
}

// Currency is the currency of an amount field: a literal code, or the
// field of the same type that holds it. Both are empty when it names none,
// and Why is then the build log's reason, or empty for an amount nobody
// would read as money.
type Currency struct {
	Code  string
	Field *ir.FieldDef
	Why   string
}

// CurrencyOf is the currency of field, an amount of owner, by its @display
// currency (D48, amended): a code, or a sibling field, which must be one
// of owner's own that holds a single text value. A Finance.Money or
// Finance.SignedMoney field without one takes owner's one Finance.Currency
// field, when owner has exactly one. Without either, a Finance.Money or
// Finance.SignedMoney field says why it shows as a number; any other
// integer is a number with no word.
func (s Schemas) CurrencyOf(owner *ir.TypeDef, field *ir.FieldDef) Currency {
	if field.TypeRef.IsMap || s.Leaf(field.TypeRef.Name) != LeafInteger {
		return Currency{}
	}
	if field.Display != nil && field.Display.Currency != nil {
		c := field.Display.Currency
		if c.Code != "" {
			return Currency{Code: c.Code}
		}
		sibling := FieldNamed(owner, c.Field)
		if sibling == nil || sibling == field || sibling.TypeRef.IsArray || sibling.TypeRef.IsMap || s.Leaf(sibling.TypeRef.Name) != LeafString {
			return Currency{Why: fmt.Sprintf("its @display currency field %s holds no currency", c.Field)}
		}
		return Currency{Field: sibling}
	}
	if field.TypeRef.Name != MoneyScalar && field.TypeRef.Name != SignedMoneyScalar {
		return Currency{}
	}
	var currencies []*ir.FieldDef
	for _, other := range owner.Fields {
		if other != nil && other.TypeRef.Name == CurrencyScalar && !other.TypeRef.IsArray && !other.TypeRef.IsMap {
			currencies = append(currencies, other)
		}
	}
	switch len(currencies) {
	case 1:
		return Currency{Field: currencies[0]}
	case 0:
		return Currency{Why: fmt.Sprintf("it is %s, and names no currency: @display({ currency }) gives it one", field.TypeRef.Name)}
	}
	names := make([]string, len(currencies))
	for i, other := range currencies {
		names[i] = other.Name
	}
	return Currency{Why: fmt.Sprintf("it is %s, and its type has %d Finance.Currency fields (%s): @display({ currency: { field } }) names one", field.TypeRef.Name, len(currencies), strings.Join(names, ", "))}
}
