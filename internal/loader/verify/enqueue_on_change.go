package verify

import (
	"fmt"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/identity"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// checkEnqueueOnChange checks a DB service's @enqueueOnChange declarations
// (D80) in every form: each is on a table of the schema and names a @queue
// class of it; its fields and conditions name fields of the table that
// have a column, which an update compares and a condition reads; and its
// message lines up with the queue's: each mapped field of the message
// takes a field of the table of its type, a required one a value the row
// always has, and every required field the trigger leaves out has its
// column's default, as the naming file's [sql] table gives defaults.
func checkEnqueueOnChange(schema *ir.Schema, in Input, r *Result) {
	scalarTypes := sqlutil.ScalarSQLTypes(schema)
	policy := sqlutil.DDLPolicyOf(in.Naming.OrDefault())
	bases := codegen.BaseTypeNames(schema)
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td == nil || len(td.EnqueueOnChange) == 0 {
			continue
		}
		where := "@enqueueOnChange on " + td.Name
		switch {
		case schema.Kind != ir.SchemaKindDB:
			r.errorf(td.Owner, "%s: only a DB service's table enqueues on a change, and %s is a %s service", where, schema.Name, schema.Kind)
			continue
		case td.Role != ir.RoleDBTable || td.JsonField || td.Queue != nil || bases[td.Name]:
			r.errorf(td.Owner, "%s: %s is not a table of the database; put it on a table, whose rows' writes enqueue", where, td.Name)
			continue
		}
		columns := enqueueColumns(schema, td, scalarTypes)
		var grants *ir.TypeDef
		for _, def := range td.EnqueueOnChange {
			if def.Of == "" {
				checkOneEnqueueOnChange(schema, td, def, columns, scalarTypes, policy, r)
				continue
			}
			// A UserRole table's declaration of its grants (#625): it
			// names the fields of UserRoleGrant, which the expansion adds
			// after this pass, so it is checked against that table.
			user := schema.UserTable()
			if td.UserRole == nil || user == nil {
				r.errorf(td.Owner, "@enqueueOnChange(%s) on %s: of %q is a UserRole table's grants, and %s is no UserRole table of a schema with a User table; leave of out to enqueue on %s's own writes", def.Queue, td.Name, def.Of, td.Name, td.Name)
				continue
			}
			if grants == nil {
				grants = identity.RoleGrantType(user, td)
				grants.Owner = td.Owner
				grants.Role = ir.RoleDBTable
			}
			checkOneEnqueueOnChange(schema, grants, def, enqueueColumns(schema, grants, scalarTypes), scalarTypes, policy, r)
		}
	}
}

// tableColumn is a field of a table and the column it stores.
type tableColumn struct {
	field  *ir.FieldDef // nil for the id sqlgen adds
	column sqlutil.FieldColumn
}

// enqueueColumns are the table's fields that store a column, by field
// name, with the id sqlgen adds to a table with no key.
func enqueueColumns(schema *ir.Schema, td *ir.TypeDef, scalarTypes map[string]string) map[string]tableColumn {
	out := map[string]tableColumn{}
	for _, f := range td.Fields {
		if f == nil {
			continue
		}
		if column, ok := sqlutil.ColumnOf(schema, f, scalarTypes); ok {
			out[f.Name] = tableColumn{field: f, column: column}
		}
	}
	if sqlutil.HasIDColumn(td) {
		out["id"] = tableColumn{column: sqlutil.FieldColumn{Name: "id", Type: "UUID"}}
	}
	return out
}

func checkOneEnqueueOnChange(schema *ir.Schema, td *ir.TypeDef, def *ir.EnqueueOnChange, columns map[string]tableColumn, scalarTypes map[string]string, policy sqlutil.DDLPolicy, r *Result) {
	where := fmt.Sprintf("@enqueueOnChange(%s) on %s", def.Queue, td.Name)
	if err := registry.CheckEnqueueOnChange(def); err != nil {
		r.errorf(td.Owner, "%s: %v", where, err)
		return
	}
	queue := schema.Types[def.Queue]
	if queue == nil || queue.Queue == nil {
		r.errorf(td.Owner, "%s: %s is no @queue class of the schema; name the queue whose message the trigger enqueues", where, def.Queue)
		return
	}
	column := func(name, role string) (tableColumn, bool) {
		c, ok := columns[name]
		if !ok {
			r.errorf(td.Owner, "%s: %s names %q, which is no field of %s with a column", where, role, name, td.Name)
		}
		return c, ok
	}
	notNull := checkChangeFilter(schema, td, where, "enqueue", def.Fields, def.When, columns, r)

	fields := map[string]*ir.FieldDef{}
	for _, f := range queue.Fields {
		if f != nil {
			fields[f.Name] = f
		}
	}
	names := make([]string, 0, len(def.Message))
	for name := range def.Message {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		from := def.Message[name]
		mf := fields[name]
		if mf == nil {
			r.errorf(td.Owner, "%s: message maps %s, which is no field of %s", where, name, queue.Name)
			continue
		}
		c, ok := column(from, "message field "+name)
		if !ok {
			continue
		}
		if encryptedColumn(c) {
			r.errorf(td.Owner, "%s: message field %s takes %s, an Encrypted<T> field, whose ciphertext is bound to %s's row and no worker opens; carry the row's key in the message, and read %s through the repository", where, name, from, td.Name, from)
			continue
		}
		if err := linesUp(schema, mf, c, scalarTypes); err != nil {
			r.errorf(td.Owner, "%s: message field %s takes %s: %v", where, name, from, err)
			continue
		}
		if mf.Required && c.column.Nullable && !notNull[from] {
			r.errorf(td.Owner, "%s: message field %s is required, and %s may be null; add { field: %q, notNull: true } to when, or make %s optional", where, name, from, from, name)
		}
	}
	for _, mf := range queue.Fields {
		if mf == nil || !mf.Required {
			continue
		}
		if _, mapped := def.Message[mf.Name]; mapped || hasColumnDefault(schema, mf, scalarTypes, policy) {
			continue
		}
		r.errorf(td.Owner, "%s: %s's field %s is required and its column has no default, so the message maps it to a field of %s", where, queue.Name, mf.Name, td.Name)
	}
}

// checkChangeFilter checks the fields and conditions of a trigger on td's
// writes, an @enqueueOnChange's or an @event raise's (#824), where names
// the declaration in an error and does what the trigger does (enqueue,
// raise the event): each names a field of the table with a column; a
// field an update compares is no ciphertext and has equality; a condition
// tests a nullable field for null, or a field its literal fits. It
// returns the fields a condition holds to not null.
func checkChangeFilter(schema *ir.Schema, td *ir.TypeDef, where, does string, fields []string, when []*ir.EnqueueCondition, columns map[string]tableColumn, r *Result) map[string]bool {
	column := func(name, role string) (tableColumn, bool) {
		c, ok := columns[name]
		if !ok {
			r.errorf(td.Owner, "%s: %s names %q, which is no field of %s with a column", where, role, name, td.Name)
		}
		return c, ok
	}
	for _, name := range fields {
		c, ok := column(name, "fields")
		switch {
		case ok && encryptedColumn(c):
			r.errorf(td.Owner, "%s: fields names %s, an Encrypted<T> field, whose ciphertext every write and every key rotation changes, so the trigger would %s on each; leave it out, and compare a field that changes with it", where, name, does)
		case ok && !comparable(c.column.Type):
			r.errorf(td.Owner, "%s: fields names %s, a %s column, which IS DISTINCT FROM cannot compare; leave it out", where, name, c.column.Type)
		}
	}
	notNull := map[string]bool{}
	for _, cond := range when {
		c, ok := column(cond.Field, "when")
		if !ok {
			continue
		}
		if cond.Equals != nil && encryptedColumn(c) {
			r.errorf(td.Owner, "%s: when %s equals %v: %s is an Encrypted<T> field, whose column holds a ciphertext no value equals; test whether it is null, or test another field", where, cond.Field, cond.Equals, cond.Field)
			continue
		}
		if (cond.NotEquals != nil || len(cond.In) > 0 || len(cond.NotIn) > 0 ||
			cond.Gt != nil || cond.Gte != nil || cond.Lt != nil || cond.Lte != nil) && encryptedColumn(c) {
			r.errorf(td.Owner, "%s: when on %s: %s is an Encrypted<T> field, whose column holds a ciphertext no predicate can compare; test whether it is null, or test another field", where, cond.Field, cond.Field)
			continue
		}
		switch {
		case (cond.IsNull || cond.NotNull) && !c.column.Nullable:
			r.errorf(td.Owner, "%s: when tests whether %s is null, and it is required, so it never is; leave the condition out", where, cond.Field)
		case cond.Equals != nil:
			if err := equalsFits(schema, c, cond.Equals); err != nil {
				r.errorf(td.Owner, "%s: when %s equals %v: %v", where, cond.Field, cond.Equals, err)
			}
		case cond.NotEquals != nil:
			if err := equalsFits(schema, c, cond.NotEquals); err != nil {
				r.errorf(td.Owner, "%s: when %s notEquals %v: %v", where, cond.Field, cond.NotEquals, err)
			}
		case len(cond.In) > 0:
			for _, item := range cond.In {
				if err := equalsFits(schema, c, item); err != nil {
					r.errorf(td.Owner, "%s: when %s in %v: %v", where, cond.Field, item, err)
					break
				}
			}
		case len(cond.NotIn) > 0:
			for _, item := range cond.NotIn {
				if err := equalsFits(schema, c, item); err != nil {
					r.errorf(td.Owner, "%s: when %s notIn %v: %v", where, cond.Field, item, err)
					break
				}
			}
		case cond.Gt != nil:
			if err := orderFits(schema, c, "gt", cond.Gt); err != nil {
				r.errorf(td.Owner, "%s: when %s gt %v: %v", where, cond.Field, cond.Gt, err)
			}
		case cond.Gte != nil:
			if err := orderFits(schema, c, "gte", cond.Gte); err != nil {
				r.errorf(td.Owner, "%s: when %s gte %v: %v", where, cond.Field, cond.Gte, err)
			}
		case cond.Lt != nil:
			if err := orderFits(schema, c, "lt", cond.Lt); err != nil {
				r.errorf(td.Owner, "%s: when %s lt %v: %v", where, cond.Field, cond.Lt, err)
			}
		case cond.Lte != nil:
			if err := orderFits(schema, c, "lte", cond.Lte); err != nil {
				r.errorf(td.Owner, "%s: when %s lte %v: %v", where, cond.Field, cond.Lte, err)
			}
		}
		if cond.NotNull {
			notNull[cond.Field] = true
		}
	}
	return notNull
}

// encryptedColumn reports whether c is an Encrypted<T> field's column,
// which holds a ciphertext (D85) a trigger cannot open: each write seals
// it with a fresh nonce, so a comparison sees every write, and a message
// would carry a value no worker opens.
func encryptedColumn(c tableColumn) bool {
	return c.field != nil && c.field.EncryptedAtRest
}

// comparable reports whether IS DISTINCT FROM compares a column of type
// sqlType: a POINT and the PostGIS types have no equality operator.
func comparable(sqlType string) bool {
	return sqlutil.HasEquality(sqlType)
}

func asNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}

// equalsFits checks a condition's literal against its field: an enum's
// member, a string for a text column, a number for a numeric one, a whole
// one for an integer column, and a boolean for a BOOLEAN one. Any other
// column, a list, a UUID or a time among them, takes no equals.
func equalsFits(schema *ir.Schema, c tableColumn, literal any) error {
	if c.field == nil || c.column.Relation || c.field.TypeRef.IsArray || c.field.TypeRef.IsMap || c.field.JsonField {
		return fmt.Errorf("equals compares an enum, text, number or boolean field")
	}
	if enum := schema.Enums[c.field.TypeRef.Name]; enum != nil {
		s, ok := literal.(string)
		if !ok {
			return fmt.Errorf("%s is an enum, whose members are strings", c.field.Name)
		}
		for _, v := range enum.Values {
			if v.SerializedAs == s || (v.SerializedAs == "" && v.Name == s) {
				return nil
			}
		}
		return fmt.Errorf("%q is no member of %s", s, enum.Name)
	}
	switch base := strings.ToUpper(c.column.Type); {
	case base == "TEXT" || base == "CITEXT" || strings.HasPrefix(base, "VARCHAR") || strings.HasPrefix(base, "CHAR"):
		if _, ok := literal.(string); !ok {
			return fmt.Errorf("%s is a %s column, which equals compares with a string", c.field.Name, c.column.Type)
		}
	case base == "BOOLEAN" || base == "BOOL":
		if _, ok := literal.(bool); !ok {
			return fmt.Errorf("%s is a BOOLEAN column, which equals compares with true or false", c.field.Name)
		}
	case base == "INTEGER" || base == "BIGINT" || base == "SMALLINT":
		n, ok := asNumber(literal)
		if !ok || n != float64(int64(n)) {
			return fmt.Errorf("%s is an %s column, which equals compares with a whole number", c.field.Name, c.column.Type)
		}
	case base == "REAL" || base == "DOUBLE PRECISION" || strings.HasPrefix(base, "NUMERIC"):
		if _, ok := asNumber(literal); !ok {
			return fmt.Errorf("%s is a %s column, which equals compares with a number", c.field.Name, c.column.Type)
		}
	default:
		return fmt.Errorf("%s is a %s column; equals compares an enum, text, number or boolean field", c.field.Name, c.column.Type)
	}
	return nil
}

// orderFits checks an ordered comparison (gt, gte, lt, lte) literal against
// its field (#659): numeric columns take numbers (whole numbers for integer
// columns), and text or date/time columns take strings. Booleans, enums,
// relations, JSON and arrays cannot be ordered here.
func orderFits(schema *ir.Schema, c tableColumn, op string, literal any) error {
	if c.field == nil || c.column.Relation || c.field.TypeRef.IsArray || c.field.TypeRef.IsMap || c.field.JsonField {
		return fmt.Errorf("%s compares a number, text or temporal field", op)
	}
	if schema.Enums[c.field.TypeRef.Name] != nil {
		return fmt.Errorf("%s is an enum; %s compares a number, text or temporal field", c.field.Name, op)
	}
	switch base := strings.ToUpper(c.column.Type); {
	case base == "INTEGER" || base == "BIGINT" || base == "SMALLINT":
		n, ok := asNumber(literal)
		if !ok || n != float64(int64(n)) {
			return fmt.Errorf("%s is an %s column, which %s compares with a whole number", c.field.Name, c.column.Type, op)
		}
	case base == "REAL" || base == "DOUBLE PRECISION" || strings.HasPrefix(base, "NUMERIC"):
		if _, ok := asNumber(literal); !ok {
			return fmt.Errorf("%s is a %s column, which %s compares with a number", c.field.Name, c.column.Type, op)
		}
	case base == "TEXT" || base == "CITEXT" || strings.HasPrefix(base, "VARCHAR") || strings.HasPrefix(base, "CHAR") ||
		base == "DATE" || base == "TIME" || strings.HasPrefix(base, "TIMESTAMP"):
		if _, ok := literal.(string); !ok {
			return fmt.Errorf("%s is a %s column, which %s compares with a string", c.field.Name, c.column.Type, op)
		}
	default:
		return fmt.Errorf("%s is a %s column; %s compares a number, text or temporal field", c.field.Name, c.column.Type, op)
	}
	return nil
}

// linesUp checks that a message's field takes the column of a table's
// field: the same type, a list for a list, or, from a to-one relation, the
// type of the related table's key; and the same SQL column type, so the
// value copies across as it is.
func linesUp(schema *ir.Schema, mf *ir.FieldDef, c tableColumn, scalarTypes map[string]string) error {
	msgType := sqlutil.ColumnType(schema, mf, scalarTypes)
	if !strings.EqualFold(msgType, c.column.Type) {
		return fmt.Errorf("the message's column is %s and the table's %s", msgType, c.column.Type)
	}
	want := c.field
	if c.column.Relation {
		want = keyField(schema.Types[c.field.TypeRef.Name])
	}
	if want == nil {
		// The id sqlgen adds is a UUID, which the column types compared.
		return nil
	}
	if mf.TypeRef.Name != want.TypeRef.Name || mf.TypeRef.IsArray != want.TypeRef.IsArray || mf.TypeRef.IsMap != want.TypeRef.IsMap {
		return fmt.Errorf("the message's field is %s and the table's %s", typeName(mf.TypeRef), typeName(want.TypeRef))
	}
	return nil
}

// keyField is a table's @key field, else its id field, or nil for one that
// takes the id sqlgen adds.
func keyField(td *ir.TypeDef) *ir.FieldDef {
	if td == nil {
		return nil
	}
	for _, f := range td.Fields {
		if f != nil && f.Key {
			return f
		}
	}
	for _, f := range td.Fields {
		if f != nil && f.Name == "id" {
			return f
		}
	}
	return nil
}

// typeName names a field's type in an error.
func typeName(ref ir.TypeRef) string {
	switch {
	case ref.IsMap:
		return "a map of " + ref.Name
	case ref.IsArray:
		return "a list of " + ref.Name
	}
	return ref.Name
}

// hasColumnDefault reports whether a required field of a queue's message
// has a value when an insert leaves its column out, as sqlgen writes the
// column and the trigger the insert: a list takes the empty list, an enum
// with a schema default the default, which the trigger writes, and a
// Default<T, V> the column carries (sqlutil.ColumnDefault, D83) its
// DEFAULT, the database's clock for Default<T, "now"> (D88). A timestamp,
// a date or a time with no such default has none, unless the naming
// file's now_defaults gives one to every required time (policy).
func hasColumnDefault(schema *ir.Schema, f *ir.FieldDef, scalarTypes map[string]string, policy sqlutil.DDLPolicy) bool {
	if f.AutoGenerated || (f.Default != nil && schema.Enums[f.TypeRef.Name] != nil && !f.TypeRef.IsArray && !f.TypeRef.IsMap) {
		return true
	}
	columnType := sqlutil.ColumnType(schema, f, scalarTypes)
	if _, ok := policy.ColumnDefault(f, columnType, schema.Scalars[f.TypeRef.Name].IsAnyJSON()); ok {
		return true
	}
	if f.JsonField || f.TypeRef.IsMap || f.TypeRef.IsArrayOfArrays {
		return false
	}
	if !f.TypeRef.IsArray && policy.NowOnEveryRequiredTime && sqlutil.NowDefault(columnType, f.TypeRef.Name) != "" {
		return true
	}
	return f.TypeRef.IsArray
}
