package topcoat

import (
	"strings"

	"github.com/parable-work/superschematic/registry"
)

// moneyOf reports whether the crate formats an amount by its currency
// (D44, amended): a display component shows one with views::money_text, or
// a form takes one as a decimal, so Cargo.toml depends on the scalar crate
// for each currency's minor units (WritesMoney). It writes to the build
// log each amount a component shows as a number because it names no
// currency the component can read.
func moneyOf(c registry.GenerateContext, schemas schemaSet, out *crate) (bool, error) {
	seen := map[string]bool{}
	for _, v := range out.Views {
		for _, note := range v.moneyNotes {
			if !seen[note] {
				seen[note] = true
				c.Logf("  - topcoat: %s\n", note)
			}
		}
	}
	return out.ViewsUse("money_text") || len(out.FormCurrencies()) > 0, nil
}

// ScalarIdent is the scalar crate as a Rust path names it.
func (c *crate) ScalarIdent() string { return strings.ReplaceAll(c.ScalarCrate, "-", "_") }
