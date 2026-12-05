package uimodel

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestHTMLPattern keeps a pattern rule off an input when a browser, which
// reads the attribute with the v flag, would read it otherwise or refuse
// it.
func TestHTMLPattern(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		ok      bool
	}{
		{`^[a-z0-9]+$`, true},
		{`^[0-9]{5}$`, true},
		{`^\d{3}-\d{4}$`, true},
		{`^[A-Z][a-z]*( [A-Z][a-z]*)*$`, true},
		{`^[a-z\-]+$`, true},
		{"", false},
		// A class with a trailing or leading hyphen, which the v flag refuses.
		{`^[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+$`, false},
		{`^[-a-z]+$`, false},
		// Characters the v flag reserves in a class, and a doubled
		// punctuator.
		{`^[a-z(]+$`, false},
		{`^[a-z|]+$`, false},
		{`^[a-z&&]+$`, false},
		// Group syntax and an escape the v flag refuses outside a class.
		{`^(?:ab)+$`, false},
		{`^a\-b$`, false},
		{`^\p{L}+$`, false},
		// An unclosed class.
		{`^[a-z`, false},
	} {
		got, ok := HTMLPattern(tc.pattern)
		if ok != tc.ok || (ok && got != tc.pattern) {
			t.Errorf("HTMLPattern(%q) = %q, %v; want ok %v", tc.pattern, got, ok, tc.ok)
		}
	}
}

// TestHumanize writes a name in words, the label of a field without a
// title.
func TestHumanize(t *testing.T) {
	for name, want := range map[string]string{
		"displayName": "Display name",
		"email":       "Email",
		"userID":      "User ID",
		"postal_code": "Postal code",
		"Free":        "Free",
		// A number that ends a word is a word of its own, unless an
		// acronym or a single letter holds it or letters follow it.
		"line1":        "Line 1",
		"addressLine2": "Address line 2",
		"line1Text":    "Line 1 text",
		"Tier10":       "Tier 10",
		"step_2":       "Step 2",
		"awsS3Bucket":  "Aws S3 bucket",
		"HTTP2Enabled": "HTTP2 enabled",
		"userID2":      "User ID2",
		"v2":           "V2",
		"x509Cert":     "X509 cert",
		"md5sum":       "Md5sum",
		"2faCode":      "2fa code",
	} {
		if got := Humanize(name); got != want {
			t.Errorf("Humanize(%q) = %q, want %q", name, got, want)
		}
	}
}

// TestSignedMoneyCurrencyOf checks that Finance.SignedMoney infers a single
// Finance.Currency sibling and names Finance.SignedMoney in its build-log
// reasons when 0 or 2+ currency fields are present.
func TestSignedMoneyCurrencyOf(t *testing.T) {
	integer := map[string]string{"json_schema": "integer"}
	text := map[string]string{"json_schema": "string"}
	schemas := Schemas{&ir.Schema{
		Scalars: map[string]*ir.ScalarDef{
			SignedMoneyScalar: {Name: SignedMoneyScalar, TypeMappings: integer},
			CurrencyScalar:    {Name: CurrencyScalar, TypeMappings: text},
		},
	}}

	// Literal currency via @display.
	explicit := &ir.FieldDef{
		Name:    "adjustment",
		TypeRef: ir.TypeRef{Name: SignedMoneyScalar},
		Display: &ir.FieldDisplay{Currency: &ir.DisplayCurrency{Code: "USD"}},
	}
	if got := schemas.CurrencyOf(&ir.TypeDef{Name: "Entry", Fields: []*ir.FieldDef{explicit}}, explicit); got.Code != "USD" || got.Why != "" {
		t.Errorf("explicit currency = %+v, want code USD", got)
	}

	// Implicit single sibling Finance.Currency.
	amount := &ir.FieldDef{Name: "amount", TypeRef: ir.TypeRef{Name: SignedMoneyScalar}}
	currency := &ir.FieldDef{Name: "currency", TypeRef: ir.TypeRef{Name: CurrencyScalar}}
	if got := schemas.CurrencyOf(&ir.TypeDef{Name: "LineItem", Fields: []*ir.FieldDef{amount, currency}}, amount); got.Field != currency || got.Why != "" {
		t.Errorf("implicit sibling = %+v, want sibling currency", got)
	}

	// Zero Finance.Currency fields.
	gotZero := schemas.CurrencyOf(&ir.TypeDef{Name: "Bare", Fields: []*ir.FieldDef{amount}}, amount)
	wantZero := "it is Finance.SignedMoney, and names no currency: @display({ currency }) gives it one"
	if gotZero.Why != wantZero {
		t.Errorf("zero currencies why = %q, want %q", gotZero.Why, wantZero)
	}

	// Two Finance.Currency fields.
	billedIn := &ir.FieldDef{Name: "billedIn", TypeRef: ir.TypeRef{Name: CurrencyScalar}}
	settledIn := &ir.FieldDef{Name: "settledIn", TypeRef: ir.TypeRef{Name: CurrencyScalar}}
	gotTwo := schemas.CurrencyOf(&ir.TypeDef{Name: "Transfer", Fields: []*ir.FieldDef{amount, billedIn, settledIn}}, amount)
	wantTwo := "it is Finance.SignedMoney, and its type has 2 Finance.Currency fields (billedIn, settledIn): @display({ currency: { field } }) names one"
	if gotTwo.Why != wantTwo {
		t.Errorf("two currencies why = %q, want %q", gotTwo.Why, wantTwo)
	}
}
