package verify

import (
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// checkSorts holds each SortBy argument (D60, amended) to its operation,
// in every form:
//
//   - an operation takes one, on a GET returning a list (paged or unpaged),
//     as an optional query parameter of text, which is no search, refers
//     to nothing and has no Validate rules: its values are its fields;
//   - on a @paginated operation, it has no Default<...> (defaultSort carries
//     the default); on an unpaged list, Default<SortBy<...>> is optional and,
//     when set, must be a valid sort expression over its fields;
//   - it names at least one field, each once, of the operation's item, the
//     element of its result, found as ir.LookupScopes finds a type so that
//     a dependency's item works (D66);
//   - each field holds one text, number or time (ir.SortValue), and is
//     not Secret. A Nullable field is one (D112): a page orders its nulls
//     last in either direction, as the repositories' findPage does;
//   - on a @paginated operation, the item declares an id of one required
//     value, which breaks ties;
//   - @paginated's defaultSort is said exactly when a @paginated operation
//     has a sort argument, and is one or more comma-separated terms of its
//     fields (each optionally prefixed with -) with no duplicate fields.
//
// A @computed field (#812) is refused: a behavior computes it at each
// row's read, so neither the table nor one page in memory orders by it.
// A field that is @virtual on an item sourced from a table is a warning:
// no column holds it, so the table cannot order by it, though an
// implementation that sorts in memory can. On a @paginated operation, a
// field of text without a maxLength is a warning too: the ORM's page key is
// the row's id, but an implementation's own key may hold the value, and a
// cursor holds at most 1024 characters. A dependency's item reads from
// Input.DependencySchemas; one the loader did not read is not checked
// field by field.
func checkSorts(schema *ir.Schema, in Input, r *Result) {
	for _, set := range schema.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op != nil {
				checkSort(schema, in, set.Name+"."+op.Name, op, r)
			}
		}
	}
}

// checkSort is checkSorts for one operation; owner is Set.operation.
func checkSort(schema *ir.Schema, in Input, owner string, op *ir.FieldDef, r *Result) {
	var sort *ir.ArgumentDef
	for _, arg := range op.Arguments {
		if arg == nil || arg.Sort == nil {
			continue
		}
		if sort != nil {
			r.errorf("", "%s: has two sort arguments, %s and %s", owner, sort.Name, arg.Name)
			continue
		}
		sort = arg
	}
	if sort == nil {
		if op.Page != nil && op.Page.DefaultSort != "" {
			r.errorf("", "%s: @paginated defaultSort %s orders a sort argument, and the operation declares none (SortBy)", owner, op.Page.DefaultSort)
		}
		return
	}

	paged := op.Page != nil
	if !paged && (!strings.EqualFold(op.HTTPMethod, "GET") || !op.TypeRef.IsArray || op.TypeRef.IsMap || op.TypeRef.IsArrayOfArrays) {
		r.errorf("", "%s: sort argument %s orders a list, and the operation is not a GET whose result is a list", owner, sort.Name)
	}
	if !sort.IsQuery || sort.Required {
		r.errorf("", "%s: sort argument %s must be an optional query parameter", owner, sort.Name)
	}
	if paged && sort.Default != nil {
		r.errorf("", "%s: sort argument %s has a default; @paginated's defaultSort is the order of a request that sends none", owner, sort.Name)
	}
	if sort.TypeRef != (ir.TypeRef{Name: "string"}) {
		r.errorf("", "%s: sort argument %s holds %s; a sort's value is text", owner, sort.Name, typeLabel(sort.TypeRef))
	}
	if len(sort.Sort) == 0 {
		r.errorf("", "%s: sort argument %s names no field", owner, sort.Name)
	}
	if sort.Search {
		r.errorf("", "%s: sort argument %s is also a search (SearchQuery); a page's order and its search are two arguments", owner, sort.Name)
	}
	if sort.References != nil {
		r.errorf("", "%s: sort argument %s refers to %s (RefersTo); a sort's value names a field of its item", owner, sort.Name, sort.References.Type)
	}
	if rules := sort.Names(); len(rules) > 0 {
		r.errorf("", "%s: sort argument %s has Validate's %s; a sort's values are its fields, which the sort checks itself", owner, sort.Name, strings.Join(rules, ", "))
	}

	itemName := op.TypeRef.Name
	item, itemSchema, found := sortItem(schema, in, itemName)
	switch {
	case found:
		checkSortFields(schema, owner, sort, item, itemSchema, paged, r)
	case !importedType(schema, itemName):
		// A primitive, an enum or a union declares no field. A type an
		// import names that the loader did not read is not checked here.
		seen := map[string]bool{}
		for _, field := range sort.Sort {
			if !seen[field] {
				seen[field] = true
				r.errorf("", "%s: sort argument %s names %s, which %s does not declare", owner, sort.Name, field, itemName)
			}
		}
	}

	if !paged {
		if sort.Default != nil && len(sort.Sort) > 0 {
			checkSortExpression(owner, "sort argument "+sort.Name+" default", *sort.Default, sort, r)
		}
		return
	}
	if op.Page.DefaultSort == "" {
		r.errorf("", "%s: sort argument %s needs @paginated's defaultSort, the order of a request that sends none", owner, sort.Name)
		return
	}
	if len(sort.Sort) > 0 {
		checkSortExpression(owner, "@paginated defaultSort", op.Page.DefaultSort, sort, r)
	}
}

// checkSortExpression validates a comma-separated sort expression against
// sort.Sort, reporting empty segments, malformed terms, unknown fields, and
// duplicate field names in one expression.
func checkSortExpression(owner, label, expr string, sort *ir.ArgumentDef, r *Result) {
	values := ir.SortValues(sort.Sort)
	if expr == "" {
		r.errorf("", "%s: %s %s is not one of %s's values: %s", owner, label, expr, sort.Name, strings.Join(values, ", "))
		return
	}
	seen := map[string]bool{}
	for _, part := range strings.Split(expr, ",") {
		terms, ok := ir.ParseSort(part)
		if !ok || len(terms) != 1 || !slices.Contains(sort.Sort, terms[0].Field) {
			r.errorf("", "%s: %s %s is not one of %s's values: %s", owner, label, expr, sort.Name, strings.Join(values, ", "))
			return
		}
		field := terms[0].Field
		if seen[field] {
			r.errorf("", "%s: %s %s names %s twice", owner, label, expr, field)
			return
		}
		seen[field] = true
	}
}

// checkSortFields holds a sort's fields, and on paged operations the id that
// breaks its ties, to the item that declares them. itemSchema declares the
// item, whose scalars type its fields; a field's scalar is read from it, then
// from schema.
func checkSortFields(schema *ir.Schema, owner string, sort *ir.ArgumentDef, item *ir.TypeDef, itemSchema *ir.Schema, paged bool, r *Result) {
	seen := map[string]bool{}
	for _, name := range sort.Sort {
		if seen[name] {
			r.errorf("", "%s: sort argument %s names %s twice", owner, sort.Name, name)
			continue
		}
		seen[name] = true
		field := ownField(item, name)
		switch {
		case field == nil:
			r.errorf("", "%s: sort argument %s names %s, which %s does not declare", owner, sort.Name, name, item.Name)
			continue
		case !ir.SortValue(itemSchema, field.TypeRef) && !ir.SortValue(schema, field.TypeRef):
			r.errorf("", "%s: sort argument %s names %s.%s, which holds %s; a page is sorted by one text, number or time", owner, sort.Name, item.Name, field.Name, typeLabel(field.TypeRef))
		case field.Secret:
			r.errorf("", "%s: sort argument %s names %s.%s, which is Secret; a page's order would show it", owner, sort.Name, item.Name, field.Name)
		case field.Computed != "":
			r.errorf("", "%s: sort argument %s names %s.%s, which is @computed: a behavior computes it at each row's read, and no column holds it, so the table cannot order by it, and an order of one page in memory would answer wrong across pages", owner, sort.Name, item.Name, field.Name)
		case paged && unboundedText(schema, itemSchema, field):
			r.warnf("", "%s: sort argument %s names %s.%s, text without a maxLength: a page key that holds its value, as an implementation's own may, can pass the cursor's limit of 1024 characters with a long one", owner, sort.Name, item.Name, field.Name)
		}
		if field.Virtual && item.Source != nil {
			r.warnf("", "%s: sort argument %s names %s.%s, which is @virtual: no column of %s holds it, so the table cannot order by it", owner, sort.Name, item.Name, field.Name, item.Source.Target)
		}
	}
	if !paged {
		return
	}
	switch id := ownField(item, "id"); {
	case id == nil:
		r.errorf("", "%s: a sort breaks ties by id, and %s declares no id", owner, item.Name)
	case id.TypeRef.IsArray || id.TypeRef.IsMap || !id.Required:
		label := typeLabel(id.TypeRef)
		if !id.Required {
			label = "Nullable<" + label + ">"
		}
		r.errorf("", "%s: a sort breaks ties by id, and %s.id holds %s; it must be one required value", owner, item.Name, label)
	}
}

// unboundedText reports whether a sort field holds text whose length
// nothing bounds: the string primitive, or a text scalar (ir.TextValue)
// the catalog stores as TEXT or CITEXT, without a maxLength of the field's
// (Validate) or of its scalar's. A time, a date and a UUID are text of a
// bounded length, as their SQL types say. The ORM's page key is the row's id
// alone, but an implementation's own key may hold the sort field's value
// (D60, amended). The field's scalar is read from itemSchema, then from
// schema.
func unboundedText(schema, itemSchema *ir.Schema, field *ir.FieldDef) bool {
	if field.ValidateMaxLength != nil || field.TypeRef.IsArray || field.TypeRef.IsMap {
		return false
	}
	if field.TypeRef.Name == "string" {
		return true
	}
	for _, in := range []*ir.Schema{itemSchema, schema} {
		if in == nil || in.Scalars[field.TypeRef.Name] == nil {
			continue
		}
		scalar := in.Scalars[field.TypeRef.Name]
		if !ir.TextValue(in, field.TypeRef) || scalar.MaxLength > 0 {
			return false
		}
		switch strings.ToUpper(strings.TrimSpace(scalar.TypeMappings["sql"])) {
		case "TEXT", "CITEXT":
			return true
		}
		return false
	}
	return false
}

// sortItem finds the object type an operation lists, by its name, as
// ir.LookupScopes finds a type: the schema's own, then its dependencies'.
// It returns the schema that declares it.
func sortItem(schema *ir.Schema, in Input, name string) (*ir.TypeDef, *ir.Schema, bool) {
	for _, scope := range ir.LookupScopes(schema, in.DependencySchemas, name) {
		if td := scope.Schema.Types[name]; td != nil && !td.IsTrait && td.Role != ir.RoleTrait {
			return td, scope.Schema, true
		}
	}
	return nil, nil, false
}

// importedType reports whether one of the schema's imports lists name.
func importedType(schema *ir.Schema, name string) bool {
	for _, imp := range schema.Imports {
		if slices.Contains(imp.Types, name) {
			return true
		}
	}
	return false
}

// ownField finds a type's field by its name, which is its JSON name.
func ownField(td *ir.TypeDef, name string) *ir.FieldDef {
	for _, f := range td.Fields {
		if f != nil && f.Name == name {
			return f
		}
	}
	return nil
}
