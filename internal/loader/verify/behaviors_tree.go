package verify

import (
	"encoding/json"
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// treeBehavior is the name of the core's Tree, which a table implements
// (#1360).
const treeBehavior = "Tree"

// checkTreeConfig holds the config of a Tree use the table td implements to
// the table (#1360): parent is a to-one relation of td to itself, order an
// Ordered field of td within that relation and label an own field, in the
// core's words (superschematic_rules_behaviors::tree). What only the IR
// shows is the build's: a parent every row must have, which leaves no row to
// be the first; a parent whose delete for good takes live rows; a label
// that is no readable text; a trash on a table that keeps no deleted row; and a key tree.copy can draw none of. The problem is
// `type <T>: behavior Tree config: <reason>`. A config the configSchema
// refuses is reported by checkTypeBehaviors and left alone here.
func checkTreeConfig(schema *ir.Schema, td *ir.TypeDef, ref ir.BehaviorRef, r *Result) {
	var config struct {
		Parent string    `json:"parent"`
		Order  *string   `json:"order"`
		Label  *string   `json:"label"`
		Trash  *struct{} `json:"trash"`
	}
	if len(ref.Config) == 0 || json.Unmarshal(ref.Config, &config) != nil {
		return
	}
	fail := func(format string, args ...any) {
		r.errorf(td.Owner, "type %s: behavior %s config: %s", td.Name, ref.Name, fmt.Sprintf(format, args...))
	}
	parent := treeParent(schema, td, config.Parent)
	kept := ownFieldNamed(td, sqlutil.AuditDeletedAt) != nil
	declare := fmt.Sprintf("%s: Nullable<Relation<%s>>", config.Parent, td.Name)
	if kept {
		declare = fmt.Sprintf("%s: Nullable<Relation<%s, { onDelete: \"SET NULL\" }>>", config.Parent, td.Name)
	}
	switch {
	case parent == nil:
		fail("parent %s is no to-one relation of %s to itself, so its rows have no tree", config.Parent, td.Name)
	case parent.Required:
		fail("parent %s is required, and a row at the top of the tree has none: write %s", config.Parent, declare)
	// Deleting a row for good must not take a live one: rows deleted before
	// the table was a tree, or around the core, may have live rows below.
	case kept && (parent.Relation == nil || parent.Relation.OnDelete != "SET NULL"):
		fail("deleting a row of %s for good would delete the live rows still under it: write %s, which leaves them at the top", td.Name, declare)
	}
	if why := blueprintKey(td); why != "" {
		fail("%s %s, and tree.copy draws each new row's key, a UUID: key the table by an Identity.UUID or a string", td.Name, why)
	}
	if config.Order != nil {
		if why := treeOrderProblem(td, *config.Order, config.Parent); why != "" {
			fail("%s", why)
		}
	}
	if config.Label != nil {
		if why := treeLabelProblem(schema, td, *config.Label); why != "" {
			fail("%s", why)
		}
	}
	if config.Trash != nil && !kept {
		fail("trash purges the deleted rows a table keeps, and %s has no deletedAt, so its deletes keep none", td.Name)
	}
}

// ownFieldNamed is the field name of td no behavior owns, or nil.
func ownFieldNamed(td *ir.TypeDef, name string) *ir.FieldDef {
	for _, fd := range td.Fields {
		if fd != nil && !fd.Owned() && fd.Name == name {
			return fd
		}
	}
	return nil
}

// treeParent is td's to-one relation name to td itself, or nil.
func treeParent(schema *ir.Schema, td *ir.TypeDef, name string) *ir.FieldDef {
	fd := ownFieldNamed(td, name)
	if fd == nil || fd.TypeRef.IsArray || fd.TypeRef.Name != td.Name || !sqlutil.IsTableRelation(schema, fd) {
		return nil
	}
	return fd
}

// treeOrderProblem is the problem of a table's Tree order, or "": a field
// that carries no Ordered, or one whose rows are ordered within something
// other than the parent.
func treeOrderProblem(td *ir.TypeDef, order, parent string) string {
	for _, use := range td.TableBehaviors() {
		if use.Name != orderedBehavior || use.Field != order {
			continue
		}
		var config struct {
			Within string `json:"within"`
		}
		if len(use.Config) > 0 && json.Unmarshal(use.Config, &config) != nil {
			return ""
		}
		if config.Within == parent || config.Within == parent+"Id" {
			return ""
		}
		within := config.Within
		if within == "" {
			within = "the whole table"
		}
		return fmt.Sprintf("order %s is ordered within %s, not within %s: the rows under one parent have no order of their own", order, within, parent)
	}
	return fmt.Sprintf("order %s is no Ordered field of %s", order, td.Name)
}

// treeLabelProblem is the problem of a table's Tree label, or "":
// tree.ancestors and tree.subtree answer it to whoever may read the row, so
// it is one text its readers may read.
func treeLabelProblem(schema *ir.Schema, td *ir.TypeDef, label string) string {
	fd := ownFieldNamed(td, label)
	switch {
	case fd == nil:
		return fmt.Sprintf("label %s is no own field of %s", label, td.Name)
	case fd.EncryptedAtRest:
		return fmt.Sprintf("label %s is encrypted at rest, and the behaviors' core reads its ciphertext alone", label)
	case fd.Secret:
		return fmt.Sprintf("label %s is secret, and tree.ancestors and tree.subtree answer the label", label)
	case sqlutil.IsTableRelation(schema, fd), behaviorlayout.CollaborativeFieldKind(schema, fd) != "text":
		return fmt.Sprintf("label %s holds no text: name a string field of %s", label, td.Name)
	}
	return ""
}
