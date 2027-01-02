package verify

import (
	"cmp"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	scalars "github.com/parable-work/superscalar/go"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// InheritChecks gives each type the @check declarations it takes from
// another class, in every form, before the pass verifies them:
//
//   - those of the class it extends and of the traits it implements, whose
//     fields it has. A type may add checks to them and drops none;
//   - those of the class its @source names, when the view or input holds
//     every field a check reads. The field that holds a relation's key
//     (approverId) stands for the relation (approver). Such a check names
//     the class it comes from (ir.CheckDef.From): a value of a view may
//     leave out what a write does not change.
//
// A check names a to-one relation by its name or by the field that holds
// its key, and the IR names the relation.
func InheritChecks(schema *ir.Schema, in Input) {
	own := map[string][]*ir.CheckDef{}
	for name, td := range schema.Types {
		if td != nil {
			own[name] = td.Checks
		}
	}
	done := map[string]bool{}
	var extend func(name string)
	extend = func(name string) {
		td := schema.Types[name]
		if td == nil || done[name] {
			return
		}
		done[name] = true
		var bases []string
		if td.Extends != "" {
			bases = append(bases, td.Extends)
		}
		for _, trait := range td.Implements {
			bases = append(bases, trait.Name)
		}
		var inherited []*ir.CheckDef
		for _, base := range bases {
			extend(base)
			if class := schema.Types[base]; class != nil {
				for _, check := range class.Checks {
					if check != nil {
						taken := check.Rename(nil)
						if taken.InheritedFrom == "" {
							taken.InheritedFrom = base
						}
						inherited = append(inherited, taken)
					}
				}
			}
		}
		if len(inherited) > 0 {
			td.Checks = append(inherited, own[name]...)
		}
		for _, check := range td.Checks {
			if check != nil {
				nameCheckRelations(td, check)
			}
		}
	}
	names := sortedTypeNames(schema.Types)
	for _, name := range names {
		extend(name)
	}
	for _, name := range names {
		td := schema.Types[name]
		if td == nil || td.Source == nil {
			continue
		}
		source, ok := resolveSourceType(schema, in, td.Source.Target)
		if !ok {
			continue
		}
		for _, check := range source.Checks {
			if check == nil || check.Require == nil {
				continue
			}
			of := check.Rename(nil)
			nameCheckRelations(source, of)
			if names, holds := viewNames(schema, in, td, source, of); holds {
				taken := of.Rename(names)
				taken.From, taken.InheritedFrom = td.Source.Target, ""
				td.Checks = append(td.Checks, taken)
			}
		}
	}
}

// nameCheckRelations names a to-one relation the check reads by its key's
// field (approverId) by the relation's own name (approver), the way
// behaviorfields.NameRelationKeys reads a behavior's config.
func nameCheckRelations(td *ir.TypeDef, check *ir.CheckDef) {
	names := map[string]string{}
	for _, name := range check.Reads() {
		relation, isKey := strings.CutSuffix(name, "Id")
		if !isKey || fieldNamed(td, name) != nil {
			continue
		}
		if field := fieldNamed(td, relation); field != nil && field.IsRelation() && !field.HasMany && !field.ManyToMany {
			names[name] = relation
		}
	}
	if len(names) > 0 {
		*check = *check.Rename(names)
	}
}

// viewNames maps the fields a check of source reads to the fields of td, a
// view or input made of it, that hold the same value: the field of the same
// name, or the one that holds a relation's key. It reports false when one
// is missing, is @virtual, or holds something a check cannot compare the
// same way, such as the related row itself in place of its id.
func viewNames(schema *ir.Schema, in Input, td, source *ir.TypeDef, check *ir.CheckDef) (map[string]string, bool) {
	names := map[string]string{}
	compared := map[string]bool{}
	check.Compared(compared)
	for _, name := range check.Reads() {
		of := fieldNamed(source, name)
		if of == nil {
			return nil, false
		}
		field := fieldNamed(td, name)
		isRelation := of.IsRelation()
		if isRelation {
			if key := fieldNamed(td, name+"Id"); key != nil && !key.Virtual {
				field = key
			}
		}
		if field == nil || field.Virtual || field.Computed != "" {
			return nil, false
		}
		if compared[name] && field.Name == name {
			// The view may show the related row where the table holds its id,
			// or a secret masked.
			if read := checkFieldKind(schema, in, field); !read.kind.Compares() || isRelation && field.Relation == nil {
				return nil, false
			}
		}
		names[name] = field.Name
	}
	return names, true
}

// checkChecks checks each @check of the schema's types against the fields
// it reads and their types, in every form, and fills what the declaration
// leaves unsaid (ir.CheckDef.Kinds):
//
//   - the type has each field, and one value of it is in reach: a table's
//     field stores a column, so it is no list of another table's rows and
//     no value a behavior computes at a read;
//   - two fields compare when their types say so: a list, a map, an object,
//     a vector, a Secret<T> and an Encrypted<T> only have a value or none;
//     two enums are the same enum, two relations point at the same table,
//     and two scalars are comparable for the scalar library
//     (scalars.ComparableWith), so minutes never compare with seconds;
//   - only numbers, times and days have an order;
//   - a literal is a value of the field's type, and an enum's is a member;
//   - the check says what an empty field means where one decides the answer
//     alone (ir.CheckDef.AsksAbout);
//   - it is no bound and no part of an enum of one field alone, which
//     Validate states on the field;
//   - the type has no field named as one of a check's groups, since a
//     condition would read as either;
//   - no two checks have one name, those of the classes the type extends
//     and is made of among them.
func checkChecks(schema *ir.Schema, in Input, r *Result) {
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td == nil {
			continue
		}
		if len(td.Checks) > 0 {
			for _, group := range ir.CheckGroups {
				if fieldNamed(td, group) != nil {
					r.errorf(td.Owner, "%s has a @check and a field %s, the name of a group in a check's conditions; give the field another name", td.Name, group)
				}
			}
		}
		seen := map[string]*ir.CheckDef{}
		for _, check := range td.Checks {
			if check == nil || check.Require == nil {
				continue // ir.Schema.Validate has refused it.
			}
			if other := seen[check.Name]; other != nil {
				from := cmp.Or(other.From, check.From, other.InheritedFrom, check.InheritedFrom, td.Name)
				r.errorf(td.Owner, "@check %s on %s: %s has a check of that name already; a check cannot be replaced, so give this one a name of its own", check.Name, td.Name, from)
				continue
			}
			seen[check.Name] = check
			checkCheck(schema, in, td, check, r)
		}
	}
}

// checkField is what a check may do with a field.
type checkField struct {
	kind ir.CheckKind
	// class names what the field's values are, and two fields compare when
	// theirs do: "enum Status", "User" for the ids of its rows, a scalar's
	// name, or a primitive's.
	class string
	// key is the scalar or the primitive of the key that a link holds.
	key string
	// enum is the enum that types the field, nil for any other.
	enum *ir.EnumDef
	// problem says why no check can read the field, worded to follow
	// "reads Type.field, ".
	problem string
}

func checkCheck(schema *ir.Schema, in Input, td *ir.TypeDef, check *ir.CheckDef, r *Result) {
	sound := true
	fail := func(format string, args ...any) {
		sound = false
		r.errorf(td.Owner, "@check %s on %s: %s", check.Name, td.Name, fmt.Sprintf(format, args...))
	}
	fields := map[string]checkField{}
	kinds := map[string]ir.CheckKind{}
	nullable := map[string]bool{}
	for _, name := range check.Reads() {
		field := fieldNamed(td, name)
		if field == nil {
			fail("reads %s, and %s has no field of that name", name, td.Name)
			continue
		}
		of := checkFieldKind(schema, in, field)
		if of.problem != "" {
			fail("reads %s.%s, %s", td.Name, name, of.problem)
			continue
		}
		fields[name], kinds[name] = of, of.kind
		if of.kind == ir.CheckJSON && nullIsNone(schema, in, td, field) {
			// of keeps its kind, by which the refusals below name the field.
			kinds[name] = ir.CheckPresence
		}
		nullable[name] = !field.Required
	}
	if !sound {
		return
	}
	check.Tests(func(name string, test *ir.CheckTest) {
		of := fields[name]
		if test.Compares() && !of.kind.Compares() {
			fail("compares %s, and %s; a check may ask whether it has a value, with isNull or hasValue", name, checkUncompared(td, name, of))
			return
		}
		if test.Ordered() && !of.kind.Ordered() {
			fail("asks which comes first, and %s holds %s, which has no order here: languages and databases sort it differently; use eq, ne, in or notIn", name, checkKindNoun(of))
			return
		}
		for _, operand := range test.Operands() {
			if operand.Field == "" {
				if literal, problem := checkLiteralOf(of, operand.Literal); problem != "" {
					fail("compares %s with %s, %s", name, literalText(operand.Literal), problem)
				} else {
					operand.Literal = literal
				}
				continue
			}
			other := fields[operand.Field]
			switch {
			case !other.kind.Compares():
				fail("compares %s with %s, and %s", name, operand.Field, checkUncompared(td, operand.Field, other))
			case !checkCompares(of, other):
				fail("compares %s with %s, and %s is no %s; two fields compare when the scalar library says their types do", name, operand.Field, other.class, of.class)
			}
		}
		for _, list := range [][]any{test.In, test.NotIn} {
			for i, value := range list {
				literal, problem := checkLiteralOf(of, value)
				if problem != "" {
					fail("compares %s with %s, %s", name, literalText(value), problem)
					continue
				}
				list[i] = literal
			}
		}
	})
	if !sound {
		return
	}
	check.Kinds = kinds
	if check.From != "" {
		return // The class it comes from has answered.
	}
	if name, low, high, alone := check.OneRange(nullable); alone {
		var rules []string
		if low != "" {
			rules = append(rules, "min: "+low)
		}
		if high != "" {
			rules = append(rules, "max: "+high)
		}
		fail("only bounds %s, which is a rule of that field alone; write it there, as %s: Validate<T, { %s }>, where a form, an API document and the column read it", name, name, strings.Join(rules, ", "))
		return
	}
	if reads := check.Reads(); len(reads) == 1 && fields[reads[0]].enum != nil {
		enum := fields[reads[0]].enum
		members := make([]string, len(enum.Values))
		for i, value := range enum.Values {
			members[i] = value.Serialized()
		}
		if allowed, alone := check.OnePart(nullable, members); alone {
			names := make([]string, len(allowed))
			for i, value := range allowed {
				names[i] = enum.Name + "." + enum.MemberSerializedAs(value).Name
			}
			fail("only names the members that %s may hold, which is a rule of that field alone; write it there, as %s: Validate<%s, { in: [%s] }>, where a form, an API document and the column read it", reads[0], reads[0], enum.Name, strings.Join(names, ", "))
			return
		}
	}
	asks, sure := check.AsksAbout(nullable)
	if !sure {
		fail("compares so many fields and values that the build cannot go through every case in which one is empty; split it into two checks")
		return
	}
	if len(asks) > 0 {
		tests := make([]string, len(asks))
		for i, name := range asks {
			tests[i] = name + ": { isNull: false }"
		}
		fail("an empty %s decides the answer, and the check does not say what one means; add { %s } to when, if the check does not apply without a value, or to require, if %s must have one", strings.Join(asks, " or "), strings.Join(tests, ", "), strings.Join(asks, " and "))
	}
}

// checkFieldKind is what a check may do with field.
func checkFieldKind(schema *ir.Schema, in Input, field *ir.FieldDef) checkField {
	ref := field.TypeRef
	switch {
	case field.HasMany || field.ManyToMany:
		return checkField{problem: "which stands for rows of " + ref.Name + "; a check sees one value alone"}
	case field.Computed != "":
		return checkField{problem: "which a behavior computes when it is read; no one stores it, so no check holds it"}
	case field.EncryptedAtRest || field.Secret || field.Decrypted:
		return checkField{kind: ir.CheckPresence, class: "secret"}
	case field.Relation != nil && !ref.IsArray && !ref.IsMap && !field.JsonField && field.Relation.Value == "":
		return checkRelationKind(schema, in, field)
	case ref.IsArray || ref.IsMap:
		return checkField{kind: ir.CheckPresence, class: typeLabel(ref)}
	}
	if enum := schema.Enums[ref.Name]; !field.JsonField && (enum != nil || in.ExternalEnums[ref.Name] != nil) {
		if enum == nil {
			enum = in.ExternalEnums[ref.Name]
		}
		return checkField{kind: ir.CheckText, class: "enum " + ref.Name, enum: enum}
	}
	def := schema.Scalars[ref.Name]
	var scalar sqlutil.ScalarClass
	if def != nil {
		scalar = sqlutil.ScalarClasses(schema)[ref.Name]
		if def.IsAnyJSON() {
			return checkField{kind: ir.CheckJSON, class: ref.Name}
		}
	}
	if field.JsonField {
		return checkField{kind: ir.CheckPresence, class: ref.Name}
	}
	if def == nil && !slices.Contains([]string{"string", "number", "boolean"}, ref.Name) {
		// A class, or an enum of a dependency, which a data form cannot read.
		return checkField{kind: ir.CheckPresence, class: ref.Name}
	}
	class := sqlutil.ClassifyColumn(field, schema, scalar, def != nil, false, false)
	of := checkField{class: ref.Name, kind: ir.CheckPresence}
	switch class.FilterKind(false) {
	case sqlutil.FilterUUID:
		of.kind = ir.CheckID
	case sqlutil.FilterString:
		// Only a text column compares letter by letter: a time of day, an
		// address or a path has a type of its own there.
		if def == nil || sqlutil.IsTextType(scalar.SQLType) || scalar.SQLType == "" {
			of.kind = ir.CheckText
		}
	case sqlutil.FilterInt:
		of.kind = ir.CheckWhole
	case sqlutil.FilterFloat:
		of.kind = ir.CheckFloat
	case sqlutil.FilterDecimal:
		of.kind = ir.CheckDecimal
	case sqlutil.FilterBool:
		of.kind = ir.CheckBool
	case sqlutil.FilterDateTime:
		of.kind = ir.CheckTime
	case sqlutil.FilterDate:
		of.kind = ir.CheckDay
	}
	return of
}

// nullIsNone reports whether the null of field, one of td that holds any
// JSON value, is no value rather than the JSON null. A document is never
// null. A column that may be null stores the null as SQL NULL, so the
// table's constraint finds no value there, and a validator of the row or of
// a view of it has to answer the same: an update's null clears the column
// (#1260).
func nullIsNone(schema *ir.Schema, in Input, td *ir.TypeDef, field *ir.FieldDef) bool {
	if field.IsRichText() {
		return true
	}
	// A view may be of another view. seen ends a circle of them, which a
	// data form can write.
	for seen := map[*ir.TypeDef]bool{}; field != nil && !seen[td]; field = fieldNamed(td, field.Name) {
		seen[td] = true
		if td.Source == nil {
			return !field.Required && storesRows(td)
		}
		if field.Virtual {
			return false
		}
		source, _ := resolveSourceType(schema, in, td.Source.Target)
		if _, source = behaviorsOf(schema, in, td.Source.Target, source); source == nil {
			return false
		}
		td = source
	}
	return false
}

// storesRows reports whether td's fields are columns. A type that only a
// @source of another service names has no role (Input.ExternalTypes), and
// a key says that it is a table. One with no key may be a JSON shape: the
// loader reads the database of each that a check needs told apart
// (Input.DependencySchemas), so one that comes here is taken for a shape.
func storesRows(td *ir.TypeDef) bool {
	if td.Role == "" {
		return slices.ContainsFunc(td.Fields, func(f *ir.FieldDef) bool { return f != nil && f.Key })
	}
	return td.Role == ir.RoleDBTable && !td.JsonField
}

// checkRelationKind is that of a field a foreign key holds, a to-one
// relation or a plain ID (ForeignKey): the kind of the key it holds, and the
// related type as its class, so a user's id never compares with a team's.
func checkRelationKind(schema *ir.Schema, in Input, field *ir.FieldDef) checkField {
	name := relationTarget(field)
	target := schema.Types[name]
	of := checkField{kind: ir.CheckID, class: "id of " + name, key: "Identity.UUID"}
	if key := ir.RelatedKeyField(target); key != nil && key.Relation == nil && target != nil {
		if keyed := checkFieldKind(schema, in, key); keyed.kind.Compares() {
			of.kind, of.key = keyed.kind, keyed.class
		}
	}
	return of
}

// checkCompares reports whether values of a and b compare.
func checkCompares(a, b checkField) bool {
	if a.kind != b.kind {
		return false
	}
	if a.class == b.class {
		return true
	}
	// The id of a row compares with a value that names no table and has the
	// type of its key; the ids of two tables do not.
	relationA, relationB := strings.HasPrefix(a.class, "id of "), strings.HasPrefix(b.class, "id of ")
	switch {
	case relationA && relationB:
		return false
	case relationA:
		return a.holdsKeyOf(b.class)
	case relationB:
		return b.holdsKeyOf(a.class)
	}
	return scalars.ComparableWith(a.class, b.class)
}

// holdsKeyOf reports whether the key that a link holds compares with the
// values of a scalar or a primitive.
func (of checkField) holdsKeyOf(class string) bool {
	return class == of.key || scalars.ComparableWith(class, of.key)
}

func checkKindNoun(of checkField) string {
	switch {
	case of.enum != nil:
		return "a member of " + of.enum.Name
	case of.kind == ir.CheckID:
		return "an id"
	case of.kind == ir.CheckBool:
		return "true or false"
	}
	return "text"
}

// checkUncompared says why a field has no value a check compares.
func checkUncompared(td *ir.TypeDef, name string, of checkField) string {
	switch {
	case of.class == "secret":
		return name + " is Secret or Encrypted, and an error would tell what it holds"
	case of.kind == ir.CheckJSON:
		return name + " holds any JSON value, which no two databases compare the same way"
	}
	return name + " holds " + of.class + ", which has no one value to compare"
}

func literalText(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(raw)
}

var checkUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// checkLiteralOf is a literal as the IR holds it for a field: a value of
// the field's kind in its canonical form, so every generator writes the
// same one. problem follows "compares field with literal, ".
func checkLiteralOf(of checkField, value any) (literal any, problem string) {
	text, isText := value.(string)
	number, isNumber := value.(json.Number)
	switch of.kind {
	case ir.CheckWhole:
		if !isNumber || strings.Contains(number.String(), ".") {
			return nil, "and the field holds whole numbers"
		}
		return number, ""
	case ir.CheckDecimal, ir.CheckFloat:
		if isText && of.kind == ir.CheckDecimal {
			// TypeScript writes a decimal as text, which keeps its digits.
			operand, err := ir.CheckOperandOf(json.Number(strings.TrimSpace(text)))
			if err != nil {
				return nil, "which is no number"
			}
			return operand.Literal, ""
		}
		if !isNumber {
			return nil, "and the field holds numbers"
		}
		if of.kind == ir.CheckDecimal {
			return number, ""
		}
		// The field holds floating numbers, and compares with the nearest one.
		float, _ := number.Float64()
		nearest, err := ir.CheckOperandOf(float)
		if err != nil {
			return nil, "which is no number"
		}
		return nearest.Literal, ""
	case ir.CheckTime:
		at, err := time.Parse(time.RFC3339Nano, text)
		if !isText || err != nil {
			return nil, "which is no moment; write it with its offset, as \"2026-12-25T09:00:00Z\""
		}
		return ir.CheckMoment(at.UnixMilli()), ""
	case ir.CheckDay:
		if _, err := time.Parse(time.DateOnly, text); !isText || err != nil {
			return nil, "which is no day; write it as \"2026-12-25\""
		}
		return text, ""
	case ir.CheckBool:
		if _, isBool := value.(bool); !isBool {
			return nil, "and the field holds true or false"
		}
		return value, ""
	case ir.CheckID:
		if !isText || !checkUUID.MatchString(text) {
			return nil, "which is no id"
		}
		return strings.ToLower(text), ""
	}
	if !isText {
		return nil, "and the field holds text"
	}
	if of.enum != nil && of.enum.MemberSerializedAs(text) == nil {
		return nil, "which is no member of " + of.enum.Name + "; a member is one of " + memberValues(of.enum)
	}
	return text, ""
}
