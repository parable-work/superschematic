package topcoat

import (
	"maps"
	"slices"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/uimodel"
)

// The labels a form and a display component share are the shared UI
// model's (uimodel's FieldLabel, EnumOptions and Humanize), which a Site's
// TypeScript forms read too (#699).

// formOption is one member of an enum: an option of a form's select, and
// the label a display component shows for its value.
type formOption = uimodel.Option

// warnSharedLabels logs each enum the crate labels, in a form, an argument
// form or filter, or a display component, two of whose members take one
// label, ignoring case (uimodel's SharedLabels): a select offers the label
// twice, and a table cannot tell the members apart. It is a warning: the
// crate builds, and a @title on either member tells them apart.
func warnSharedLabels(c *crate, logf func(format string, args ...any)) {
	enums := map[string]*ir.EnumDef{}
	for _, st := range c.FormStructs {
		for _, f := range st.Fields {
			if f.enum != nil {
				enums[f.enum.Name] = f.enum
			}
		}
	}
	for _, form := range c.ArgForms {
		for _, f := range form.Fields {
			if f.enum != nil {
				enums[f.enum.Name] = f.enum
			}
		}
	}
	for _, label := range c.EnumLabels {
		if label.enum != nil {
			enums[label.enum.Name] = label.enum
		}
	}
	for _, name := range slices.Sorted(maps.Keys(enums)) {
		for _, shared := range uimodel.SharedLabels(enums[name]) {
			logf("  - topcoat: enum %s: members %s and %s share the label %q, so a select offers it twice; a @title tells them apart\n",
				name, shared.First, shared.Second, shared.Label)
		}
	}
}
