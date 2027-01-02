package behaviorlayout

import (
	"github.com/parable-work/superschematic/internal/behaviorconfig"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// revisionsBehavior is the name of the core's Revisions.
const revisionsBehavior = "Revisions"

// revisionsSpec adds to the core's spec of t, the layout of td, what
// Revisions reads of its fields: the ones a restore leaves as they are and
// the ones that take no null (#1360), and the secret ones, which a revision
// keeps and no operation answers. A table with no Revisions is left as it is.
func revisionsSpec(td *ir.TypeDef, model *sqlutil.TableModel, t *Table) {
	if useOf(td, revisionsBehavior) == nil {
		return
	}
	unrestored := unrestoredFields(td, model)
	required, secret := map[string]bool{}, map[string]bool{}
	for _, c := range model.Columns {
		required[specName(c)] = c.Required
		// The model says it of an Encrypted<T> column too, whose envelope the
		// core holds, and leaves it to the field for a relation's key.
		secret[specName(c)] = c.Secret || c.Def != nil && c.Def.Secret
	}
	for i := range t.Spec.Fields {
		spec := &t.Spec.Fields[i]
		spec.Unrestored = unrestored[spec.Name]
		spec.Required = required[spec.Name] && !spec.Unrestored
		spec.Secret = secret[spec.Name]
	}
}

// specName is the core's name of the field a column holds: a to-one
// relation's key is the relation's name with Id.
func specName(c sqlutil.ColumnModel) string {
	if c.Relation != "" {
		return c.Field + "Id"
	}
	return c.Field
}

// unrestoredFields are the fields of td, whose model is given, that
// restoring an earlier version of a row leaves as they are, by the core's
// names of them (#1360). A restore puts back what the row says, never who
// may read it or where it sits: so the audience's fields, its owner and the
// relation it is inherited through stay, which sharing changes, and a Tree's
// parent, which moveTo does, each under rules of its own. The audit fields,
// which a write stamps, a @fenced counter, which only goes up, and a field a
// Formulas use computes are no caller's to write.
func unrestoredFields(td *ir.TypeDef, model *sqlutil.TableModel) map[string]bool {
	out := map[string]bool{}
	relations := map[string]bool{}
	if td.Audience != nil {
		for _, name := range td.Audience.Fields() {
			out[name] = true
		}
		if owner := ownerField(td); owner != "" {
			out[owner] = true
		}
		relations[td.Audience.InheritFrom] = true
	}
	if use := treeUse(td); use != nil {
		config, read := behaviorconfig.Read[behaviorconfig.Tree](*use)
		if read {
			relations[config.Parent] = true
		}
	}
	for _, c := range model.Columns {
		if c.Key || c.Audit != "" || c.Relation != "" && relations[c.Field] {
			out[specName(c)] = true
		}
	}
	for _, fence := range td.Fences {
		if fence != nil {
			out[fence.Field] = true
		}
	}
	for _, name := range formulaFields(td) {
		out[name] = true
	}
	return out
}
