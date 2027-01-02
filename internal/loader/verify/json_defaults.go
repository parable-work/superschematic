package verify

import (
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// checkJSONDefaults holds the Default<T, V> of a list or a map that a
// table's JSON column holds to the kind of JSON its type says and to the
// list's bounds, since V is the column's DEFAULT (sqlutil.ColumnDefault). It
// refuses one on a scalar that is an object or a list itself
// (Generic.StringMap), of any type: V is text, and the generated types would
// give the field the text in place of the value.
func checkJSONDefaults(schema *ir.Schema, r *Result) {
	for _, types := range []map[string]*ir.TypeDef{schema.Types, schema.Inputs} {
		for _, name := range sortedTypeNames(types) {
			td := types[name]
			for _, f := range td.Fields {
				if f.Default == nil || f.TypeRef.IsArray || f.TypeRef.IsMap {
					continue
				}
				if kind := schema.Scalars[f.TypeRef.Name].StructuredJSONType(); kind != "" {
					r.fieldError(td, f.Name, "%s.%s: %s is a JSON %s, and takes no Default<T, V>; a list or a map (Record<string, T>) takes one", td.Name, f.Name, f.TypeRef.Name, kind)
				}
			}
		}
	}
	scalarTypes := sqlutil.ScalarSQLTypes(schema)
	for _, td := range sqlutil.TableTypes(schema) {
		for _, f := range td.Fields {
			if f.Default == nil || !f.TypeRef.IsArray && !f.TypeRef.IsMap {
				continue
			}
			kind := sqlutil.JSONKindIn(schema, f, sqlutil.ColumnType(schema, f, scalarTypes))
			if kind == "" {
				continue
			}
			if _, err := sqlutil.JSONKindDefault(*f.Default, kind, f.ValidateListMin, f.ValidateListMax); err != nil {
				r.fieldError(td, f.Name, "%s.%s: its default %q %v", td.Name, f.Name, *f.Default, err)
			}
		}
	}
}
