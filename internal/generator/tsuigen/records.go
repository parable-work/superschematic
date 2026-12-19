package tsuigen

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/tsutil"
	"github.com/parable-work/superschematic/uimodel"
)

// Record is the record model of one object type an operation returns, or
// one such a type nests.
type Record struct {
	// Const is the model's name, <Type>Record, and TSType the type's name
	// in the types package.
	Const  string
	Type   string
	TSType string
	Noun   string
	Doc    string
	// Title is the field that titles a record, empty for none; Summary the
	// table's columns.
	Title   string
	Summary []string
	// Fields are the TypeScript literals of its fields.
	Fields []string
}

// recordName is the record model's name of the type named name, claimed
// once.
func (g *generator) recordName(name string) string {
	return typeIdent(name) + "Record"
}

// recordOf writes the record model of rec, once per type.
func (g *generator) recordOf(rec *uimodel.Record) *Record {
	if r, ok := g.records[rec.Type.Name]; ok {
		return r
	}
	r := &Record{
		Const:  g.recordName(rec.Type.Name),
		Type:   rec.Type.Name,
		TSType: typeIdent(rec.Type.Name),
		Noun:   rec.Noun,
		Doc:    rec.Doc,
	}
	if err := g.claim(r.Const, "the record of "+rec.Type.Name); err != nil {
		// A form and a record never share a suffix, and two types never
		// share a name, so this is a type named as another's record.
		g.note(err.Error())
	}
	g.records[rec.Type.Name] = r
	if rec.Title != nil {
		r.Title = rec.Title.Def.Name
	}
	for _, f := range rec.Summary {
		r.Summary = append(r.Summary, f.Def.Name)
	}
	for _, f := range rec.Fields {
		var props []string
		add := func(key, value string) { props = append(props, key+": "+value) }
		add("name", tsutil.Quote(f.Def.Name))
		add("label", tsutil.Quote(f.Label))
		if f.Hint != "" {
			add("hint", tsutil.Quote(f.Hint))
		}
		add("optional", strconv.FormatBool(f.Optional))
		add("shape", g.shapeLiteral(f.Shape))
		if f.Why != "" {
			g.note(fmt.Sprintf("%s.%s shows as a number: %s", rec.Type.Name, f.Def.Name, f.Why))
		}
		if labelled(f.Shape) {
			ref, err := uimodel.FieldReference(g.opts.Schema, g.opts.Dependencies, rec.Type, f.Def)
			if err != nil {
				g.note(fmt.Sprintf("%s.%s refers to an item the models ignore: %v", rec.Type.Name, f.Def.Name, err))
			} else if ref != nil {
				if c := g.choiceOf(rec.Type.Name+"."+f.Def.Name, ref); c != nil {
					add("reference", c.Const)
				}
			}
		}
		// A view of a table with Formulas (#1319): the member that holds
		// a state of the row's formulas says which, and a formula field
		// names the members that hold its own.
		if f.FormulaState != "" {
			add("formulaState", tsutil.Quote(string(f.FormulaState)))
		}
		if f.Formula != nil {
			var members []string
			for _, state := range uimodel.FormulaStates {
				if member := f.Formula.Member(state); member != nil {
					members = append(members, string(state)+": "+tsutil.Quote(member.Def.Name))
				}
			}
			add("formula", "{ "+strings.Join(members, ", ")+" }")
		}
		r.Fields = append(r.Fields, "{ "+strings.Join(props, ", ")+" }")
	}
	g.pkg.Records = append(g.pkg.Records, r)
	return r
}

// labelled reports whether a display shows a value of shape as text or a
// number, which a reference's items label, alone or in a list.
func labelled(shape uimodel.Shape) bool {
	switch shape.Kind {
	case uimodel.ShapeText, uimodel.ShapeNumber:
		return true
	case uimodel.ShapeList:
		return labelled(*shape.Elem)
	}
	return false
}

// shapeLiteral is shape as its TypeScript literal.
func (g *generator) shapeLiteral(shape uimodel.Shape) string {
	switch shape.Kind {
	case uimodel.ShapeEnum:
		return "{ kind: 'enum', options: " + g.enum(shape.Enum).Const + " }"
	case uimodel.ShapeMoney:
		if shape.Currency.Code != "" {
			return "{ kind: 'money', currency: " + tsutil.Quote(shape.Currency.Code) + " }"
		}
		return "{ kind: 'money', currencyField: " + tsutil.Quote(shape.Currency.Field.Name) + " }"
	case uimodel.ShapeObject:
		return "{ kind: 'object', record: () => " + g.recordName(shape.Object.Type.Name) + " }"
	case uimodel.ShapeList, uimodel.ShapeMap:
		return "{ kind: " + tsutil.Quote(string(shape.Kind)) + ", elem: " + g.shapeLiteral(*shape.Elem) + " }"
	}
	return "{ kind: " + tsutil.Quote(string(shape.Kind)) + " }"
}
