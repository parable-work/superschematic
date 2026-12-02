package topcoat

import (
	"bytes"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestMoneyWithoutViewsWritesMoneyText: a crate whose form reads money and
// which has no display component writes views.rs, holding money_text
// alone, which the forms call as crate::views::money_text, and lib.rs
// declares it; a crate without either writes no views.rs.
func TestMoneyWithoutViewsWritesMoneyText(t *testing.T) {
	if (&crate{}).HasViews() {
		t.Fatal("a crate without components or money writes views.rs")
	}
	c := &crate{SchemaName: "shop-db", Money: true, ScalarCrate: "superscalar"}
	if !c.HasViews() {
		t.Fatal("a crate whose forms read money writes no views.rs")
	}
	tmpl, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	var views bytes.Buffer
	if err := tmpl.ExecuteTemplate(&views, "views.tmpl", c); err != nil {
		t.Fatal(err)
	}
	got := views.String()
	for _, want := range []string{
		"//! The views of shop-db, which has no display component",
		"pub fn money_text(amount: i64, currency: &str) -> String {",
		"superscalar::scalars::finance_currency::lookup(currency)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("views.rs lacks %s:\n%s", want, got)
		}
	}
	if strings.Contains(got, "use crate::") || strings.Contains(got, "#[component]") {
		t.Errorf("views.rs of money alone imports or renders a component:\n%s", got)
	}
}

// TestSignedMoneyCurrencyOf checks that Finance.SignedMoney infers a single
// Finance.Currency sibling and names Finance.SignedMoney in its build-log
// reasons when 0 or 2+ currency fields are present.
func TestSignedMoneyCurrencyOf(t *testing.T) {
	integer := map[string]string{"json_schema": "integer"}
	text := map[string]string{"json_schema": "string"}
	schemas := schemaSet{&ir.Schema{
		Scalars: map[string]*ir.ScalarDef{
			signedMoneyScalar: {Name: signedMoneyScalar, TypeMappings: integer},
			currencyScalar:    {Name: currencyScalar, TypeMappings: text},
		},
	}}

	// Literal currency via @display.
	explicit := &ir.FieldDef{
		Name:    "adjustment",
		TypeRef: ir.TypeRef{Name: signedMoneyScalar},
		Display: &ir.FieldDisplay{Currency: &ir.DisplayCurrency{Code: "USD"}},
	}
	if got := currencyOf(schemas, &ir.TypeDef{Name: "Entry", Fields: []*ir.FieldDef{explicit}}, explicit); got.code != "USD" || got.why != "" {
		t.Errorf("explicit currency = %+v, want code USD", got)
	}

	// Implicit single sibling Finance.Currency.
	amount := &ir.FieldDef{Name: "amount", TypeRef: ir.TypeRef{Name: signedMoneyScalar}}
	currency := &ir.FieldDef{Name: "currency", TypeRef: ir.TypeRef{Name: currencyScalar}}
	if got := currencyOf(schemas, &ir.TypeDef{Name: "LineItem", Fields: []*ir.FieldDef{amount, currency}}, amount); got.sibling != currency || got.why != "" {
		t.Errorf("implicit sibling = %+v, want sibling currency", got)
	}

	// Zero Finance.Currency fields.
	gotZero := currencyOf(schemas, &ir.TypeDef{Name: "Bare", Fields: []*ir.FieldDef{amount}}, amount)
	wantZero := "it is Finance.SignedMoney, and names no currency: @display({ currency }) gives it one"
	if gotZero.why != wantZero {
		t.Errorf("zero currencies why = %q, want %q", gotZero.why, wantZero)
	}

	// Two Finance.Currency fields.
	billedIn := &ir.FieldDef{Name: "billedIn", TypeRef: ir.TypeRef{Name: currencyScalar}}
	settledIn := &ir.FieldDef{Name: "settledIn", TypeRef: ir.TypeRef{Name: currencyScalar}}
	gotTwo := currencyOf(schemas, &ir.TypeDef{Name: "Transfer", Fields: []*ir.FieldDef{amount, billedIn, settledIn}}, amount)
	wantTwo := "it is Finance.SignedMoney, and its type has 2 Finance.Currency fields (billedIn, settledIn): @display({ currency: { field } }) names one"
	if gotTwo.why != wantTwo {
		t.Errorf("two currencies why = %q, want %q", gotTwo.why, wantTwo)
	}
}
