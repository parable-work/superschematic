package verify

import (
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// checkIndexTables refuses an @index on a type that gets no table of its
// own, which sqlgen would leave out of the DDL: a base class, whose fields
// are copied onto each subclass but whose indexes are not; a @jsonField
// type, stored as JSON in its parent's column; a @trait; and any other type
// that is not a DB table. checkProjectionClass refuses one on a @projection
// class. sqlgen fails on the same indexes, as a backstop.
func checkIndexTables(schema *ir.Schema, r *Result) {
	bases := codegen.BaseTypeNames(schema)
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		// A queue whose indexes the loader gave it has a table, which sqlgen
		// writes with them: the deadline queue a table's behaviors keep
		// (D103), and the deliveries of webhook endpoints (#821).
		if len(td.Indexes) == 0 || hasTable(td, bases) || td.Role == ir.RoleProjection || td.BehaviorQueue != nil || (td.Queue != nil && !td.DeclaresIndex()) {
			continue
		}
		var on string
		switch {
		case td.Role == ir.RoleTrait:
			on = "a @trait, which gets no table; declare it on each table that implements " + td.Name
		case td.Role != ir.RoleDBTable:
			on = "a type of role " + string(td.Role) + ", which gets no table"
		case td.JsonField:
			on = "a @jsonField type, which is stored as JSON and gets no table"
		default:
			on = "a base class, which gets no table"
			if tables := extendingTables(schema, td.Name, bases); len(tables) > 0 {
				on += "; declare it on each table that extends " + td.Name + " (" + strings.Join(tables, ", ") + ")"
			}
		}
		for _, idx := range td.Indexes {
			r.typeError(td, "%s: %s is on %s", td.Name, indexLabel(idx), on)
		}
	}
}

// hasTable reports whether td gets a table of its own, as sqlgen decides: a
// DB table type that is not a @jsonField payload and is not a base class
// (bases, from codegen.BaseTypeNames).
func hasTable(td *ir.TypeDef, bases map[string]bool) bool {
	return isDBTable(td) && !bases[td.Name]
}

// extendingTables returns the tables whose chain of base classes reaches
// base, sorted: the tables base's fields are copied onto.
func extendingTables(schema *ir.Schema, base string, bases map[string]bool) []string {
	var tables []string
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if !hasTable(td, bases) {
			continue
		}
		// The bound ends a cyclic chain, which a data form can write.
		cur := td.Extends
		for range len(schema.Types) {
			if cur == "" || cur == base || schema.Types[cur] == nil {
				break
			}
			cur = schema.Types[cur].Extends
		}
		if cur == base {
			tables = append(tables, name)
		}
	}
	return tables
}

// checkIndexKeys refuses an @index of a DB table that the SQL generator
// cannot build: one without keys, or one with a key that resolves to no
// column of the table. sqlgen resolves a key (sqlutil.IndexKeyMatches)
// against the columns the type's own fields become (indexColumns), so a
// relation field is indexed by its name or <name>Id. A list relation has
// no column in the table, and the generated id, the _version column and a
// @hasMany back reference's column are added after the keys are resolved,
// so none of them can be a key. sqlgen fails on the same indexes, as a
// backstop. An @index on a type without a table is left to
// checkIndexTables. What the keys and the options say together is
// tableIndexes' to check.
func checkIndexKeys(schema *ir.Schema, in Input, r *Result) {
	bases := codegen.BaseTypeNames(schema)
	scalarTypes := sqlutil.ScalarSQLTypes(schema)
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if !hasTable(td, bases) || len(td.Indexes) == 0 {
			continue
		}
		t := &tableIndexes{schema: schema, in: in, td: td, scalarTypes: scalarTypes, r: r}
		t.columns, t.lists = indexColumns(schema, td)
		for _, idx := range td.Indexes {
			if len(idx.Keys) == 0 {
				r.typeError(td, "%s: @index requires at least one key", td.Name)
				continue
			}
			t.check(idx)
		}
	}
}

// tableIndexes checks the indexes of one table.
type tableIndexes struct {
	schema      *ir.Schema
	in          Input
	td          *ir.TypeDef
	scalarTypes map[string]string
	// columns are the columns the table's own fields become, and lists its
	// list relations, which become none (indexColumns).
	columns []string
	lists   map[string]*ir.FieldDef
	r       *Result
}

func (t *tableIndexes) fail(idx ir.IndexDef, format string, args ...any) {
	t.r.typeError(t.td, "%s: %s "+format, append([]any{t.td.Name, indexLabel(idx)}, args...)...)
}

// column returns the column that field, which idx names as role, resolves to,
// or "" when it resolves to none, which it reports.
func (t *tableIndexes) column(idx ir.IndexDef, role, field string) string {
	if own := sqlutil.KeyColumnIn(t.schema, t.td, field); slices.Contains(t.columns, own) {
		return own
	}
	if at := slices.IndexFunc(t.columns, func(column string) bool { return sqlutil.IndexKeyMatches(field, column) }); at >= 0 {
		return t.columns[at]
	}
	switch list := t.lists[field]; {
	case list != nil && list.TypeRef.IsArrayOfArrays:
		// checkArraysOfArrays refuses the key.
	case list != nil:
		t.fail(idx, "%s %q is a list relation, which has no column in table %s", role, field, sqlutil.TableName(t.td))
	default:
		t.fail(idx, "%s %q names no field of %s", role, field, t.td.Name)
	}
	return ""
}

// field returns the field that column stores.
func (t *tableIndexes) field(column string) *ir.FieldDef {
	for _, fd := range t.td.Fields {
		if sqlutil.ColumnNameIn(t.schema, fd) == column {
			return fd
		}
	}
	return nil
}

// stored returns the field whose value column holds, the target's key for a
// to-one relation, and the column's type.
func (t *tableIndexes) stored(column string) (*ir.FieldDef, string) {
	fd := t.field(column)
	if fd == nil {
		return nil, ""
	}
	if target := t.schema.Types[fd.TypeRef.Name]; !fd.JsonField && !fd.TypeRef.IsMap && !fd.TypeRef.IsArray && isTable(target) {
		if fd = sqlutil.KeyFieldOf(target); fd == nil {
			return nil, "UUID" // The key the build adds.
		}
	}
	return fd, sqlutil.ColumnType(t.schema, fd, t.scalarTypes)
}

// check checks what an index's keys and options say together.
func (t *tableIndexes) check(idx ir.IndexDef) {
	keys := map[string]string{} // The field of each key that is one, by its column.
	read := map[string]string{} // The field each expression reads, by its column.
	var types []string
	sound, descending := true, false
	for _, key := range idx.Keys {
		descending = descending || key.Desc
		into := read
		if key.Expression == "" {
			into = keys
		} else if !t.checkExpression(idx, key) {
			sound = false
			continue
		}
		for _, field := range key.Reads() {
			column := t.column(idx, "key", field)
			if column == "" {
				sound = false
				continue
			}
			if _, twice := keys[column]; twice && key.Expression == "" {
				t.fail(idx, "names %s twice among its keys; keep one", field)
				sound = false
			}
			into[column] = field
			_, typ := t.stored(column)
			types = append(types, typ)
		}
	}
	if !sound {
		return
	}
	for _, column := range slices.Sorted(maps.Keys(read)) {
		if field, both := keys[column]; both {
			t.fail(idx, "has %s as a key of its own and in an expression; keep one of the two", field)
		}
	}
	method := strings.ToLower(sqlutil.IndexMethod(idx, types))
	if descending && method != ir.IndexMethodBTree {
		t.fail(idx, "has a key in descending order, and its method is %s, which keeps no order; only btree does", method)
	}
	t.checkInclude(idx, method, keys)
	t.checkIncludeDeleted(idx, keys, read)
}

// checkExpression checks the expression of one key against the fields it
// lists, and reports whether both can stand. An expression that the build
// writes itself, as the search index's is, is SQL of its own.
func (t *tableIndexes) checkExpression(idx ir.IndexDef, key ir.IndexKey) bool {
	switch {
	case idx.Origin != "":
		return true
	case key.Ops != "" && idx.Ops != "":
		t.fail(idx, "names the operator class %s for the expression and %s for every key; keep one", key.Ops, idx.Ops)
		return false
	case key.Ops != "" && !sqlutil.ValidOpclass(key.Ops):
		t.fail(idx, "ops %q must name an operator class, a lowercase identifier such as gin_trgm_ops", key.Ops)
		return false
	}
	expression, err := sqlutil.ParseIndexExpression(key.Expression)
	if err != nil {
		t.fail(idx, "expression %q %v. Any other SQL of an index belongs in @rawSql", key.Expression, err)
		return false
	}
	if len(key.Fields) == 0 && len(expression.Columns) == 0 && idx.Name == "" {
		t.fail(idx, "expression %q reads no column, so the index needs a name: { name: \"...\" }", key.Expression)
		return false
	}
	listed := map[string]bool{}
	sound := true
	for _, field := range key.Fields {
		column := t.column(idx, "key", field)
		switch {
		case column == "":
			sound = false
		case listed[column]:
			t.fail(idx, "expression %q lists %s twice in fields; keep one", key.Expression, field)
			sound = false
		case !sqlutil.PlainInExpression(column):
			t.fail(idx, "expression %q reads %s, whose column %s a name with no quotes does not reach; give it another with @column", key.Expression, field, column)
			sound = false
		case !slices.Contains(expression.Columns, column):
			t.fail(idx, "expression %q lists %s in fields and does not read its column %s; leave the field out", key.Expression, field, column)
			sound = false
		}
		listed[column] = true
	}
	if !sound {
		return false
	}
	for _, column := range expression.Columns {
		if listed[column] {
			continue
		}
		sound = false
		if fd := t.field(column); fd != nil && slices.Contains(t.columns, column) {
			t.fail(idx, "expression %q reads the column %s; list its field %s in fields", key.Expression, column, fd.Name)
		} else {
			t.fail(idx, "expression %q names %s, which is the column of no field of %s", key.Expression, column, t.td.Name)
		}
	}
	if sound && expression.Alone {
		written := key.Fields[0]
		if key.Desc {
			written = "-" + written
		}
		t.fail(idx, "expression %q is only a column; write the key as %q", key.Expression, written)
		sound = false
	}
	return sound
}

// checkInclude checks the fields an index keeps beside its keys, keys by
// their column: what an index takes there, and that an entry of the longest
// values fits.
func (t *tableIndexes) checkInclude(idx ir.IndexDef, method string, keys map[string]string) {
	if len(idx.Include) == 0 {
		return
	}
	if method != ir.IndexMethodBTree && method != ir.IndexMethodGIST {
		t.fail(idx, "keeps values beside its keys, which the method %s does not; only btree and gist do", method)
		return
	}
	var values []sqlutil.IndexValue
	if idx.Unique && t.td.TenantScoped && sqlutil.KeyColumnIn(t.schema, t.td, idx.Keys[0].Field) != ir.TenantIDColumn {
		// The build puts the tenant's column before the keys.
		values = append(values, sqlutil.IndexValueOf("UUID", nil, nil, false))
		keys = maps.Clone(keys)
		keys[ir.TenantIDColumn] = ir.TenantIDColumn
	}
	for _, key := range idx.Keys {
		if key.Expression != "" {
			values = append(values, sqlutil.IndexValue{})
			continue
		}
		values = append(values, t.value(sqlutil.KeyColumnIn(t.schema, t.td, key.Field)))
	}
	seen := map[string]bool{}
	for _, field := range idx.Include {
		column := t.column(idx, "include", field)
		if column == "" {
			return
		}
		_, typ := t.stored(column)
		own := t.field(column)
		refuse := func(why string) { t.fail(idx, "include %q %s", field, why) }
		switch {
		case seen[column]:
			refuse("is listed twice; keep one")
			return
		case keys[column] != "":
			refuse("is one of its keys, whose value the index holds already")
			return
		case own != nil && own.EncryptedAtRest:
			refuse("is Encrypted<T>, and an index is no place for a ciphertext")
			return
		case own != nil && own.Secret:
			refuse("is a Secret<T>, and an index is one more place that holds it")
			return
		case own != nil && own.IsRichText():
			refuse("is a document, which is too long for an index")
			return
		case typ == "JSONB" || typ == "JSON" || strings.HasSuffix(typ, "[]") || isVectorColumn(typ):
			refuse("is a list, a map, a JSON value or a vector, which may be too long for an index")
			return
		}
		seen[column] = true
		values = append(values, t.value(column))
	}
	if len(values) > sqlutil.IndexColumnLimit {
		t.fail(idx, "holds %d columns, its keys and the values beside them, and PostgreSQL takes at most %d in one index", len(values), sqlutil.IndexColumnLimit)
		return
	}
	switch bytes, known := sqlutil.IndexEntryBytes(values); {
	case bytes > sqlutil.IndexEntryLimit:
		t.fail(idx, "may hold an entry of %d bytes, and PostgreSQL refuses a row whose entry has more than %d; give a text a smaller maxLength, which counts four bytes a character, or keep one value less", bytes, sqlutil.IndexEntryLimit)
	case !known:
		t.r.warnOn(t.td.Name, t.td.Owner, "%s: %s keeps values beside its keys, and one of its texts has no maxLength or a key is an expression: PostgreSQL refuses a row whose entry in it has more than %d bytes, all of them together", t.td.Name, indexLabel(idx), sqlutil.IndexEntryLimit)
	}
}

// value is the room of a column's longest value in an entry of an index.
func (t *tableIndexes) value(column string) sqlutil.IndexValue {
	own := t.field(column)
	fd, typ := t.stored(column)
	if own == nil {
		return sqlutil.IndexValue{}
	}
	if fd == nil {
		return sqlutil.IndexValueOf(typ, nil, nil, !own.Required)
	}
	enum := t.schema.Enums[fd.TypeRef.Name]
	if enum == nil {
		enum = t.in.ExternalEnums[fd.TypeRef.Name]
	}
	check, _ := sqlutil.ColumnCheck(fd, column, typ, enum, t.schema.Scalars[fd.TypeRef.Name], "")
	return sqlutil.IndexValueOf(typ, check.In, check.MaxLength, !own.Required)
}

// checkIncludeDeleted checks that includeDeleted stands on an index it
// changes: a unique one of a table with deletedAt, over other columns, whose
// where would else leave rows out.
func (t *tableIndexes) checkIncludeDeleted(idx ir.IndexDef, keys, read map[string]string) {
	if !idx.IncludeDeleted {
		return
	}
	deletedAt := sqlutil.FieldNamed(t.td, sqlutil.AuditDeletedAt)
	switch {
	case !idx.Unique:
		t.fail(idx, "sets includeDeleted, which says which rows a unique index holds; any other index holds the deleted rows already")
	case deletedAt == nil:
		t.fail(idx, "sets includeDeleted, and %s has no deletedAt, so no row of it is marked deleted; leave it out", t.td.Name)
	case idx.Where != "":
		t.fail(idx, "sets includeDeleted and where: a deleted row that leaves the condition would give its value free, and its restore could fail; keep one")
	default:
		column := sqlutil.ColumnNameIn(t.schema, deletedAt)
		if keys[column] != "" || read[column] != "" {
			t.fail(idx, "sets includeDeleted and reads deletedAt, so it holds the deleted rows already; leave it out")
		}
	}
}

// indexColumns returns the columns td's own fields become, as sqlgen builds
// them before it resolves the @index keys: a to-one relation to a table of
// this schema is its foreign key column, <field>_id, and any other field
// that is not a list relation is its snake_case name. The list relations,
// which become no column, are returned by field name.
func indexColumns(schema *ir.Schema, td *ir.TypeDef) ([]string, map[string]*ir.FieldDef) {
	var columns []string
	lists := map[string]*ir.FieldDef{}
	for _, fd := range td.Fields {
		relation := !fd.JsonField && !fd.TypeRef.IsMap && isTable(schema.Types[fd.TypeRef.Name])
		switch {
		case relation && fd.TypeRef.IsArray:
			lists[fd.Name] = fd
		case relation:
			columns = append(columns, sqlutil.ForeignKeyColumn(fd))
		default:
			columns = append(columns, sqlutil.ColumnName(fd))
		}
	}
	return columns, lists
}

// indexLabel names an index by its keys, as the TypeScript form writes it.
func indexLabel(idx ir.IndexDef) string {
	return "@index(" + idx.KeyLabel() + ")"
}
