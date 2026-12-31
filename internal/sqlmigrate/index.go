package sqlmigrate

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// Index is an index CREATE INDEX creates.
type Index struct {
	Name string `json:"name"`
	// Columns are the columns the index's keys read, each once, in the keys'
	// order: the keys themselves, unless Expression or Keys says more.
	Columns []string `json:"columns"`
	// Method is the access method: "BTREE", "GIN", "GIST".
	Method string `json:"method"`
	// Opclass is the operator class every column is indexed with
	// ("gin_trgm_ops"); empty means the default.
	Opclass string `json:"opclass,omitempty"`
	Unique  bool   `json:"unique,omitempty"`
	// NullsNotDistinct makes nulls collide in a unique index (D125).
	NullsNotDistinct bool `json:"nullsNotDistinct,omitempty"`
	// Where is a partial index's predicate, without WHERE.
	Where string `json:"where,omitempty"`
	// Expression is the expression that is the index's one key, or its one
	// key after the tenant's id (D83).
	Expression string `json:"expression,omitempty"`
	// InTransaction builds the index, on a table the plan does not create,
	// inside its step's transaction rather than concurrently (D83).
	InTransaction bool `json:"inTransaction,omitempty"`
	// With are a vector index's storage parameters, "m = 16,
	// ef_construction = 64" (D84); empty for the method's defaults.
	With string `json:"with,omitempty"`
	// LeadTenant is set when a tenant-scoped unique expression index leads
	// with tenant_id before the expression (#923).
	LeadTenant bool `json:"leadTenant,omitempty"`
	// Keys are the index's keys, in order, when Columns and Expression do
	// not say them: a key in descending order, or an expression beside
	// another key. The models of earlier versions hold none.
	Keys []IndexKey `json:"keys,omitempty"`
	// Include are the columns the index keeps beside its keys (INCLUDE).
	Include []string `json:"include,omitempty"`
}

// IndexKey is one key of an index: a column, or an expression over the
// table's columns.
type IndexKey struct {
	Column     string `json:"column,omitempty"`
	Expression string `json:"expression,omitempty"`
	// Opclass is the key's operator class; empty means the default.
	Opclass string `json:"opclass,omitempty"`
	// Desc orders the key from its highest value to its lowest, and
	// NullsLast puts the rows that have none at the end, where Postgres
	// begins with them. SQLite ends a descending key with them by itself, so
	// its model holds no NullsLast.
	Desc      bool `json:"desc,omitempty"`
	NullsLast bool `json:"nullsLast,omitempty"`
}

// indexOf is the index of the model that idx, of the DDL, is. unquote returns
// the names of its table's columns from their quoted ones.
func indexOf(idx sqlgen.Index, unquote func(quoted []string) ([]string, error)) (*Index, error) {
	columns, err := unquote(idx.Columns)
	if err != nil {
		return nil, err
	}
	out := &Index{
		Name: idx.Name, Columns: columns, Method: idx.Type, Opclass: idx.Opclass, Unique: idx.Unique,
		NullsNotDistinct: idx.NullsNotDistinct, Where: idx.Where, InTransaction: idx.InTransaction, With: idx.With,
	}
	if len(idx.Include) > 0 {
		if out.Include, err = unquote(idx.Include); err != nil {
			return nil, err
		}
	}
	if len(idx.Keys) == 0 {
		return out, nil
	}
	keys := make([]IndexKey, len(idx.Keys))
	for i, key := range idx.Keys {
		keys[i] = IndexKey{Expression: key.Expression, Opclass: key.Opclass, Desc: key.Desc, NullsLast: key.NullsLast}
		if key.Column != "" {
			column, err := unquote([]string{key.Column})
			if err != nil {
				return nil, err
			}
			keys[i].Column = column[0]
		}
	}
	out.setKeys(keys)
	return out, nil
}

// setKeys gives the index its keys, as Expression where that says them all:
// the form every earlier model has, so one index has one form.
func (idx *Index) setKeys(keys []IndexKey) {
	last := keys[len(keys)-1]
	lead := len(keys) == 2 && keys[0] == IndexKey{Column: ir.TenantIDColumn}
	if last.Expression != "" && !last.Desc && (len(keys) == 1 || lead) {
		idx.Expression, idx.Opclass, idx.LeadTenant = last.Expression, last.Opclass, lead
		return
	}
	idx.Keys = keys
}

// keyList is the index's keys, in order, whichever way the model holds them.
func (idx *Index) keyList() []IndexKey {
	switch {
	case len(idx.Keys) > 0:
		return idx.Keys
	case idx.Expression != "":
		keys := []IndexKey{{Expression: idx.Expression, Opclass: idx.Opclass}}
		if idx.LeadTenant {
			keys = append([]IndexKey{{Column: ir.TenantIDColumn}}, keys...)
		}
		return keys
	}
	keys := make([]IndexKey, len(idx.Columns))
	for i, column := range idx.Columns {
		keys[i] = IndexKey{Column: column, Opclass: idx.Opclass}
	}
	return keys
}

// overColumns reports whether each of the index's keys is a column, in either
// order.
func (idx *Index) overColumns() bool {
	return !slices.ContainsFunc(idx.keyList(), func(key IndexKey) bool { return key.Expression != "" })
}

// keysSQL lists the index's keys inside CREATE INDEX's parentheses, each
// column quoted by quote.
func (idx *Index) keysSQL(quote func(string) string) string {
	keys := idx.keyList()
	elements := make([]string, len(keys))
	for i, key := range keys {
		column := ""
		if key.Column != "" {
			column = quote(key.Column)
		}
		elements[i] = sqlutil.IndexElement(column, key.Expression, key.Opclass, key.Desc, key.NullsLast)
	}
	return strings.Join(elements, ", ")
}

// holds are the columns whose drop takes the index with it: those its keys
// read and those it keeps beside them.
func (idx *Index) holds() []string {
	return slices.Concat(idx.Columns, idx.Include)
}

// renamed is the index with its columns renamed by rename, which the database
// does by itself when the columns are: in its keys, in an expression, whose
// column references the build can read, and among the columns it includes.
func (idx *Index) renamed(rename func([]string) []string) *Index {
	one := func(column string) string { return rename([]string{column})[0] }
	out := *idx
	out.Columns = rename(idx.Columns)
	out.Expression = sqlutil.RenameInIndexExpression(idx.Expression, one)
	if len(idx.Keys) > 0 {
		out.Keys = make([]IndexKey, len(idx.Keys))
		for i, key := range idx.Keys {
			if key.Column != "" {
				key.Column = one(key.Column)
			}
			key.Expression = sqlutil.RenameInIndexExpression(key.Expression, one)
			out.Keys[i] = key
		}
	}
	if len(idx.Include) > 0 {
		out.Include = rename(idx.Include)
	}
	return &out
}

// definition says everything of the index but its name and how it is built:
// two indexes of one definition are one index.
func (idx *Index) definition() string {
	of := *idx
	of.Name, of.InTransaction = "", false
	of.Columns, of.Expression, of.Opclass, of.LeadTenant = nil, "", "", false
	of.Keys = idx.keyList()
	said, err := json.Marshal(of)
	if err != nil {
		return idx.Name // No index of a model fails to encode.
	}
	return string(said)
}

// holdsLiveRows reports that the index, a unique one of t, holds the rows that
// are not marked deleted alone, and hasDeleted whether t marks any.
func (idx *Index) holdsLiveRows(t *Table) (live, hasDeleted bool) {
	for _, c := range t.Columns {
		if strings.HasSuffix(c.Origin, "."+sqlutil.AuditDeletedAt) {
			return idx.Where == sqlutil.QuoteIdentifier(c.Name)+" IS NULL", true
		}
	}
	return false, false
}

// countsDeleted reports that the index, a unique one of t, holds the rows
// marked deleted too, which before, the index of ft it replaces, left out.
func (idx *Index) countsDeleted(ft, t *Table, before *Index) bool {
	if before == nil || !before.Unique || idx.Where != "" {
		return false
	}
	live, _ := before.holdsLiveRows(ft)
	return live
}

// leavesOutDeleted reports that the index, a unique one of t, is before, the
// index of ft it replaces, without the rows marked deleted: it allows every
// row before did, so its build cannot fail on one.
func (idx *Index) leavesOutDeleted(ft, t *Table, before *Index, renamed func([]string) []string) bool {
	if before == nil || !before.Unique || before.Where != "" {
		return false
	}
	live, _ := idx.holdsLiveRows(t)
	_, marked := before.holdsLiveRows(ft)
	full := *idx
	full.Where = ""
	return live && marked && full.definition() == before.renamed(renamed).definition()
}

// uniqueOver is what a unique index holds apart, as a hazard names it: a
// field, or the table with the index's keys.
func (idx *Index) uniqueOver(t *Table) string {
	if len(idx.Keys) == 0 {
		return uniqueWhat(t, idx.Columns)
	}
	names := make([]string, len(idx.Keys))
	for i, key := range idx.Keys {
		names[i] = key.Column + key.Expression
	}
	return t.Name + " (" + strings.Join(names, ", ") + ")"
}
