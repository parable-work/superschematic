package sqlgen

import (
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

// Owned is the output without what a published service borrows (#1325): the
// tables of schema's borrowed types, which another service's build made,
// and what those types' own declarations hang off them. The cascades and
// the clears the service writes of its own on such a table stay
// (Published), and so does an extension a column of the service's own
// needs. The output of a schema that borrows nothing is returned as it is.
func (o *DDLOutput) Owned(schema *ir.Schema) *DDLOutput {
	borrowed := map[string]bool{}
	for i := range o.Tables {
		if td := schema.Types[o.Tables[i].OriginalName]; td != nil && td.Borrowed != "" {
			borrowed[o.Tables[i].Name] = true
		}
	}
	if len(borrowed) == 0 {
		return o
	}
	owned := *o
	owned.Tables = slices.DeleteFunc(slices.Clone(o.Tables), func(t Table) bool { return borrowed[t.Name] })
	owned.OptimisticTables = slices.DeleteFunc(slices.Clone(o.OptimisticTables), func(t OptimisticTable) bool { return borrowed[t.TableName] })
	owned.AudienceTriggers = slices.DeleteFunc(slices.Clone(o.AudienceTriggers), func(t AudienceTrigger) bool { return borrowed[t.Table] })
	owned.AudienceCascades = slices.DeleteFunc(slices.Clone(o.AudienceCascades), func(c AudienceCascade) bool { return borrowed[c.Table] && !c.Published })
	owned.RowRuleViews = slices.DeleteFunc(slices.Clone(o.RowRuleViews), func(v RowRuleView) bool { return borrowed[v.Table] })
	if len(owned.RowRuleViews) == 0 {
		owned.RowRuleFunctions = nil
	}
	used := map[string]bool{}
	for _, t := range owned.Tables {
		for _, c := range t.Columns {
			used[c.Type] = true
		}
	}
	owned.Extensions = collectExtensions(owned.Tables, owned.HistoryTables, used)
	return &owned
}

// PublishedTriggers are the names of the triggers a published service may
// write on a table it borrows (#1325): the cascade that passes the table's
// audience to its own rows, and the clear of their references.
func PublishedTriggers(table string) []string {
	return []string{"trg_" + table + publishedInfix + cascadeSuffix, "trg_" + table + publishedInfix + referencesClearSuffix}
}
