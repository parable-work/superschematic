package sqlutil

import (
	"maps"
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

// Link is what a column that a foreign key holds names: a row of Type.
type Link struct {
	Type string
	// Field is the field of Type whose value the column holds, "" for its key.
	Field string
	// Pairs are the fields that hold the same value on both rows (within), in
	// the order the constraint has them.
	Pairs []LinkPair
}

// LinkPair is a field of the row that holds the link with one of the row it
// names.
type LinkPair struct {
	Mine, Theirs string
}

// Names is the type a column's link names a row of, "" for a column with none.
func (c *ColumnModel) Names() string {
	if c.Link == nil {
		return ""
	}
	return c.Link.Type
}

// ColumnOfField is the column that stores the schema field, or nil.
func (t *TableModel) ColumnOfField(field string) *ColumnModel { return t.columnOfField(field) }

// Member is the member of a row in TypeScript and in Rust that holds the
// column: its field, or <field>Id for a to-one relation's foreign key.
func (c *ColumnModel) Member() string {
	if c.Relation != "" {
		return c.Field + "Id"
	}
	return c.Field
}

// LinkMembers is a link by the members of the two rows: Value is the member
// of the row it names that the column holds, "" for its key, Within a member of
// this row by name with the other row's, and Constraint the foreign key's name,
// for a link whose refusal the columns alone do not tell: one that says within,
// and one whose own column another link names (LinkedFields).
type LinkMembers struct {
	Type       string            `json:"type"`
	Value      string            `json:"value,omitempty"`
	Within     map[string]string `json:"within,omitempty"`
	Constraint string            `json:"constraint,omitempty"`
}

// LinkMembersOf is what a runtime is told of the link of a column of table:
// nil for a column with none, and for a relation that says no more than its
// target, which the column names already.
func LinkMembersOf(tables []TableModel, table *TableModel, column *ColumnModel) *LinkMembers {
	link := column.Link
	if link == nil {
		return nil
	}
	told := len(link.Pairs) > 0 || slices.Contains(LinkedFields(tables, table.Type), column.Field)
	if column.Relation != "" && !told {
		return nil
	}
	out := &LinkMembers{Type: link.Type}
	if told {
		out.Constraint = ServerConstraintName("fk_" + table.Name + "_" + column.Name)
	}
	at := slices.IndexFunc(tables, func(t TableModel) bool { return t.Type == link.Type })
	if at < 0 {
		return out
	}
	if link.Field != "" {
		if value := tables[at].columnOfField(link.Field); value != nil {
			out.Value = value.Member()
		}
	}
	for _, pair := range link.Pairs {
		mine, theirs := table.columnOfField(pair.Mine), tables[at].columnOfField(pair.Theirs)
		if mine == nil || theirs == nil {
			continue
		}
		if out.Within == nil {
			out.Within = map[string]string{}
		}
		out.Within[mine.Member()] = theirs.Member()
	}
	return out
}

// LinkedMembers are LinkedFields by the members of the table's rows.
func LinkedMembers(tables []TableModel, table *TableModel) []string {
	var out []string
	for _, field := range LinkedFields(tables, table.Type) {
		if column := table.columnOfField(field); column != nil {
			out = append(out, column.Member())
		}
	}
	return out
}

// LinkedFields are the fields of the table type of name that a link of another
// row holds the value of, sorted: the one that a ForeignKey refers to (value),
// and those that a link holds equal on both rows (within). A write that changes
// one while such a row is there is refused.
func LinkedFields(tables []TableModel, name string) []string {
	linked := map[string]bool{}
	for i := range tables {
		for c := range tables[i].Columns {
			link := tables[i].Columns[c].Link
			if link == nil || link.Type != name {
				continue
			}
			if link.Field != "" {
				linked[link.Field] = true
			}
			for _, pair := range link.Pairs {
				linked[pair.Theirs] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(linked))
}

// HasPairs reports whether a link of tables holds fields equal on both rows.
func HasPairs(tables []TableModel) bool {
	return slices.ContainsFunc(tables, func(t TableModel) bool {
		return slices.ContainsFunc(t.Columns, func(c ColumnModel) bool { return c.Link != nil && len(c.Link.Pairs) > 0 })
	})
}

// MergesPart reports whether the merge of a Mergeable table of schema could
// part the fields a link holds equal on both rows, or a value a ForeignKey
// refers to (MergePlan.Parts).
func MergesPart(schema *ir.Schema, tables []TableModel) (bool, error) {
	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		if td := schema.Types[name]; td == nil || !td.Mergeable {
			continue
		}
		plan, err := MergePlanOf(schema, tables, name)
		if err != nil {
			return false, err
		}
		if len(plan.Parts) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// HoldsOnce reports whether the table type td says itself that one of its rows
// alone, deleted ones counted, holds a value of fields: its key, a @unique
// field, or a unique @index over them and no other.
func HoldsOnce(td *ir.TypeDef, fields ...string) bool {
	if len(fields) == 1 {
		if f := FieldNamed(td, fields[0]); f != nil && (f.Unique || f.Key) {
			return true
		}
	}
	return slices.ContainsFunc(td.Indexes, func(idx ir.IndexDef) bool {
		keys, all := idx.FieldKeys()
		if !all || !idx.Unique || idx.Where != "" || len(keys) != len(fields) || idx.Method != "" && idx.Method != ir.IndexMethodBTree {
			return false
		}
		if FieldNamed(td, AuditDeletedAt) != nil && !idx.IncludeDeleted {
			return false
		}
		return !slices.ContainsFunc(fields, func(field string) bool { return !slices.Contains(keys, field) })
	})
}

// HoldsOnceInAll reports whether one row of the table type td alone holds a
// value of field, whichever tenant it is of: the unique keys of a @tenantScoped
// table hold for one tenant.
func HoldsOnceInAll(td *ir.TypeDef, field string) bool {
	return !td.TenantScoped && HoldsOnce(td, field)
}

// linkOf is the link of a field that one column holds, or nil. A relation
// that says nothing of its foreign key has one as well.
func linkOf(f *ir.FieldDef) *Link {
	if f.TypeRef.IsArray || f.TypeRef.IsMap || f.JsonField {
		return nil
	}
	if f.Relation == nil {
		return nil
	}
	link := &Link{Type: f.Relation.Type, Field: f.Relation.Value}
	if link.Type == "" {
		link.Type = f.TypeRef.Name
	}
	for _, mine := range f.Relation.Partners() {
		link.Pairs = append(link.Pairs, LinkPair{Mine: mine, Theirs: f.Relation.Within[mine]})
	}
	return link
}
