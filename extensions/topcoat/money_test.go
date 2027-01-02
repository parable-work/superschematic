package topcoat_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/topcoat"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/registry"
)

// formsWithoutViewsOutputs are fixture-forms-api's outputs with its
// display components off: its forms take amounts as decimals, so the
// crate formats money (WritesMoney) and has no component.
func formsWithoutViewsOutputs() map[string]any {
	outputs := rustOutputs()
	outputs["topcoat"] = map[string]any{"enabled": true, "views": false}
	return outputs
}

// TestMoneyTextWithoutViews builds fixture-forms-api with its display
// components off: views::money_text is reachable whenever the crate
// formats money (D44, amended), so views.rs is written holding it alone,
// lib.rs declares the module, and the crate passes cargo clippy with
// warnings denied and formats an amount through crate::views::money_text,
// as a form calls it in a crate whose console has no component.
func TestMoneyTextWithoutViews(t *testing.T) {
	root := testpaths.TempDir(t)
	if _, err := buildService(t, formsService, root, formsWithoutViewsOutputs()); err != nil {
		t.Fatalf("build: %v", err)
	}
	src := filepath.Join(topcoat.Dir(root, formsService), "src")
	views, err := os.ReadFile(filepath.Join(src, "views.rs"))
	if err != nil {
		t.Fatalf("views.rs: %v", err)
	}
	if !strings.Contains(string(views), "pub fn money_text(amount: i64, currency: &str) -> String {") || strings.Contains(string(views), "#[component]") || strings.Contains(string(views), "use crate::") {
		t.Errorf("views.rs is not money_text alone:\n%s", views)
	}
	lib, err := os.ReadFile(filepath.Join(src, "lib.rs"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(lib), "\npub mod views;\n") {
		t.Errorf("lib.rs declares no views module:\n%s", lib)
	}

	cargoTestCrateWith(t, formsService, `use schemas_fixture_forms_api_topcoat::views::money_text;

#[path = "support/enter.rs"]
mod enter;

#[test]
fn money_text_is_reachable_without_components() {
    assert_eq!(money_text(123456, "GBP"), "GBP 1,234.56");
}
`, crateOptions{outputs: formsWithoutViewsOutputs()})
}

// TestSignedMoneyImplicitCurrencyAndForms builds a service with
// Finance.SignedMoney fields: implicit single Finance.Currency sibling renders
// with money_text and reads via minor_amount; literal @display currency reads
// via signed_money_<code>; and missing or ambiguous currencies log
// Finance.SignedMoney in the build log.
func TestSignedMoneyImplicitCurrencyAndForms(t *testing.T) {
	const service = "fixture-signed-money-api"
	dir := filepath.Join(t.TempDir(), service)
	files := map[string]string{
		"schema.config.yaml": "name: " + service + "\nkind: API\noutputs: {}\n",
		"src/ledger.schema.yaml": `name: ` + service + `
kind: API
scalars:
  Finance.SignedMoney:
    name: Finance.SignedMoney
    languagePrimitive: number
  Finance.Currency:
    name: Finance.Currency
    languagePrimitive: string
types:
  LedgerEntry:
    name: LedgerEntry
    role: APIView
    fields:
      - name: id
        typeRef: { name: string }
        required: true
      - name: amount
        typeRef: { name: Finance.SignedMoney }
        required: true
      - name: currency
        typeRef: { name: Finance.Currency }
        required: true
  BareEntry:
    name: BareEntry
    role: APIView
    fields:
      - name: id
        typeRef: { name: string }
        required: true
      - name: amount
        typeRef: { name: Finance.SignedMoney }
        required: true
  TransferEntry:
    name: TransferEntry
    role: APIView
    fields:
      - name: id
        typeRef: { name: string }
        required: true
      - name: amount
        typeRef: { name: Finance.SignedMoney }
        required: true
      - name: fromCurrency
        typeRef: { name: Finance.Currency }
        required: true
      - name: toCurrency
        typeRef: { name: Finance.Currency }
        required: true
  AdjustmentInput:
    name: AdjustmentInput
    role: APIInput
    fields:
      - name: delta
        typeRef: { name: Finance.SignedMoney }
        required: true
      - name: currency
        typeRef: { name: Finance.Currency }
        required: true
      - name: fixedGbp
        typeRef: { name: Finance.SignedMoney }
        display: { currency: GBP }
operationSets:
  - name: Ledger
    operations:
      - name: listEntries
        typeRef: { name: LedgerEntry, isArray: true }
        required: true
        httpMethod: GET
        restPath: entries
      - name: getBare
        typeRef: { name: BareEntry }
        required: true
        httpMethod: GET
        restPath: bare
      - name: getTransfer
        typeRef: { name: TransferEntry }
        required: true
        httpMethod: GET
        restPath: transfer
      - name: postAdjustment
        typeRef: { name: LedgerEntry }
        required: true
        httpMethod: POST
        restPath: adjustments
        arguments:
          - name: input
            typeRef: { name: AdjustmentInput }
            required: true
`,
	}
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	root := testpaths.TempDir(t)
	var log strings.Builder
	if _, err := buildDir(t, registry.DefaultNaming(), dir, root, rustOutputs(), &log); err != nil {
		t.Fatalf("build: %v", err)
	}
	src := filepath.Join(topcoat.Dir(root, service), "src")
	viewsBytes, err := os.ReadFile(filepath.Join(src, "views.rs"))
	if err != nil {
		t.Fatal(err)
	}
	views := string(viewsBytes)
	for _, want := range []string{
		"pub fn money_text(amount: i64, currency: &str) -> String {",
		"(money_text(record.amount, &currency_code))",
	} {
		if !strings.Contains(views, want) {
			t.Errorf("views.rs lacks %q:\n%s", want, views)
		}
	}

	formsBytes, err := os.ReadFile(filepath.Join(src, "forms.rs"))
	if err != nil {
		t.Fatal(err)
	}
	support, err := os.ReadFile(filepath.Join(src, "support.rs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"fn minor_amount(value: Option<&str>) -> Read {",
		"fn signed_money_gbp(value: Option<&str>) -> Read {",
	} {
		if !strings.Contains(string(support), want) {
			t.Errorf("support.rs lacks %q", want)
		}
	}
	forms := string(formsBytes)
	for _, want := range []string{
		`minor_amount(self.delta.as_deref())`,
		`signed_money_gbp(self.fixed_gbp.as_deref())`,
		`decimal_pattern("GBP", true)`,
	} {
		if !strings.Contains(forms, want) {
			t.Errorf("forms.rs lacks %q:\n%s", want, forms)
		}
	}

	gotLog := log.String()
	for _, want := range []string{
		"  - topcoat: BareEntry.amount shows as a number: it is Finance.SignedMoney, and names no currency: @display({ currency }) gives it one\n",
		"  - topcoat: TransferEntry.amount shows as a number: it is Finance.SignedMoney, and its type has 2 Finance.Currency fields (fromCurrency, toCurrency): @display({ currency: { field } }) names one\n",
	} {
		if !strings.Contains(gotLog, want) {
			t.Errorf("build log lacks %q:\n%s", want, gotLog)
		}
	}
	if strings.Contains(gotLog, "LedgerEntry.amount") {
		t.Errorf("LedgerEntry.amount should infer currency without logging:\n%s", gotLog)
	}
}
